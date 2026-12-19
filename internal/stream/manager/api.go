// Copyright 2025 Redpanda Data, Inc.

package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Jeffail/gabs/v2"
	"github.com/gorilla/mux"
	"gopkg.in/yaml.v3"

	"github.com/redpanda-data/benthos/v4/internal/component/cache"
	"github.com/redpanda-data/benthos/v4/internal/component/input"
	"github.com/redpanda-data/benthos/v4/internal/component/output"
	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/component/ratelimit"
	"github.com/redpanda-data/benthos/v4/internal/config"
	"github.com/redpanda-data/benthos/v4/internal/docs"
	"github.com/redpanda-data/benthos/v4/internal/stream"
	"github.com/redpanda-data/benthos/v4/internal/value"
	"github.com/redpanda-data/benthos/v4/public/bloblang"
)

func (m *Type) registerEndpoints(enableCrud bool) {
	m.manager.RegisterEndpoint(
		"/ready",
		"Returns 200 OK if the inputs and outputs of all running streams are connected, otherwise a 503 is returned. If there are no active streams 200 is returned.",
		m.HandleStreamReady,
	)
	if !enableCrud {
		return
	}
	m.manager.RegisterEndpoint(
		"/resources/{type}/{id}",
		"POST: Create or replace a given resource configuration of a specified type. Types supported are `cache`, `input`, `output`, `processor` and `rate_limit`.",
		m.HandleResourceCRUD,
	)
	m.manager.RegisterEndpoint(
		"/streams/{id}/stats",
		"GET a structured JSON object containing metrics for the stream.",
		m.HandleStreamStats,
	)
	m.manager.RegisterEndpoint(
		"/streams/{id}",
		"Perform CRUD operations on streams, supporting POST (Create),"+
			" GET (Read), PUT (Update), PATCH (Patch update)"+
			" and DELETE (Delete). The config returned by GET has its"+
			" secrets replaced with a placeholder, which is rejected by"+
			" POST, PUT and PATCH.",
		m.HandleStreamCRUD,
	)
	m.manager.RegisterEndpoint(
		"/streams",
		"GET: List all streams along with their status and uptimes."+
			" POST: Post an object of stream ids to stream configs, all"+
			" streams will be replaced by this new set.",
		m.HandleStreamsCRUD,
	)
	// Register the legacy per-stream readiness path after the explicit streams
	// API routes so IDs such as "ready" retain their existing CRUD routing.
	m.manager.RegisterEndpoint(
		"/{id}/ready",
		"Returns 200 OK if the specified stream inputs and outputs are connected, otherwise a 503 is returned.",
		m.HandleStreamReadyByID,
	)
}

// HandleStreamReadyByID reports readiness for a single stream without
// registering a per-stream HTTP handler. Keeping this route stable prevents
// deleted streams from being retained by the API router.
func (m *Type) HandleStreamReadyByID(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]

	m.lock.Lock()
	streamStatus, exists := m.streams[id]
	m.lock.Unlock()
	if !exists {
		http.Error(w, "stream not found", http.StatusNotFound)
		return
	}

	streamStatus.strm.HandleReady(w, r)
}

// scrubbedSecretValue is the placeholder that replaces secret values in the
// stream configs returned by this API.
const scrubbedSecretValue = "!!!SECRET_SCRUBBED!!!"

// errScrubbedSecret is returned when a submitted config still carries the
// placeholder of a scrubbed secret, which would otherwise replace the real
// secret of the stream.
var errScrubbedSecret = fmt.Errorf(
	"config contains the placeholder %q that replaces secrets in configs returned by this API, set the real value instead, or use PATCH and omit the field in order to keep its current value",
	scrubbedSecretValue,
)

// scrubStreamConfig returns a copy of the raw source of a stream config where
// the values of secret fields are replaced with a placeholder.
func (m *Type) scrubStreamConfig(rawSource any) (any, error) {
	if rawSource == nil {
		return nil, nil
	}

	var node yaml.Node
	if err := node.Encode(rawSource); err != nil {
		return nil, fmt.Errorf("encoding stream config: %w", err)
	}

	sanitConf := docs.NewSanitiseConfig(m.manager.Environment())
	sanitConf.ScrubSecrets = true
	if err := stream.Spec().SanitiseYAML(&node, sanitConf); err != nil {
		return nil, fmt.Errorf("scrubbing stream config secrets: %w", err)
	}

	var scrubbed any
	if err := node.Decode(&scrubbed); err != nil {
		return nil, fmt.Errorf("decoding scrubbed stream config: %w", err)
	}
	return scrubbed, nil
}

// replaceEnvVariables replaces the environment variable interpolations of a
// config. When bestAttempt is true, missing environment variables are replaced
// with an empty string rather than returning an error.
func replaceEnvVariables(confBytes []byte, bestAttempt bool) ([]byte, error) {
	replaced, err := config.NewReader("", nil).ReplaceEnvVariables(context.TODO(), confBytes)
	if err != nil {
		var errEnvMissing *config.ErrMissingEnvVars
		if bestAttempt && errors.As(err, &errEnvMissing) {
			return errEnvMissing.BestAttempt, nil
		}
		return nil, err
	}
	return replaced, nil
}

// containsScrubbedSecret reports whether any value within a config is the
// placeholder of a scrubbed secret.
func containsScrubbedSecret(v any) bool {
	switch t := v.(type) {
	case string:
		return t == scrubbedSecretValue
	case map[string]any:
		for _, e := range t {
			if containsScrubbedSecret(e) {
				return true
			}
		}
	case map[any]any:
		for _, e := range t {
			if containsScrubbedSecret(e) {
				return true
			}
		}
	case []any:
		for _, e := range t {
			if containsScrubbedSecret(e) {
				return true
			}
		}
	}
	return false
}

type lintErrors struct {
	LintErrs []string `json:"lint_errors"`
}

func (m *Type) lintCtx() docs.LintContext {
	lConf := docs.NewLintConfig(m.manager.Environment())
	lConf.BloblangEnv = bloblang.XWrapEnvironment(m.manager.BloblEnvironment()).Deactivated()
	return docs.NewLintContext(lConf)
}

func (m *Type) lintStreamConfigNode(node *yaml.Node) (lints []string) {
	for _, dLint := range stream.Spec().LintYAML(m.lintCtx(), node) {
		lints = append(lints, dLint.Error())
	}
	return
}

// HandleStreamsCRUD is an http.HandleFunc for returning maps of active benthos
// streams by their id, status and uptime or overwriting the entire set of
// streams.
func (m *Type) HandleStreamsCRUD(w http.ResponseWriter, r *http.Request) {
	var serverErr, requestErr error
	defer func() {
		if r.Body != nil {
			r.Body.Close()
		}
		if serverErr != nil {
			m.manager.Logger().Error("Streams CRUD Error: %v\n", serverErr)
			http.Error(w, fmt.Sprintf("Error: %v", serverErr), http.StatusBadGateway)
			return
		}
		if requestErr != nil {
			m.manager.Logger().Debug("Streams request CRUD Error: %v\n", requestErr)
			http.Error(w, fmt.Sprintf("Error: %v", requestErr), http.StatusBadRequest)
			return
		}
	}()

	type confInfo struct {
		Active    bool    `json:"active"`
		Uptime    float64 `json:"uptime"`
		UptimeStr string  `json:"uptime_str"`
	}
	infos := map[string]confInfo{}

	m.lock.Lock()
	for id, strInfo := range m.streams {
		infos[id] = confInfo{
			Active:    strInfo.IsRunning(),
			Uptime:    strInfo.Uptime().Seconds(),
			UptimeStr: strInfo.Uptime().String(),
		}
	}
	m.lock.Unlock()

	switch r.Method {
	case "GET":
		var resBytes []byte
		if resBytes, serverErr = json.Marshal(infos); serverErr == nil {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(resBytes)
		}
		return
	case "POST":
	default:
		requestErr = errors.New("method not supported")
		return
	}

	var setBytes []byte
	if setBytes, requestErr = io.ReadAll(r.Body); requestErr != nil {
		return
	}

	nodeSet := map[string]yaml.Node{}
	if requestErr = yaml.Unmarshal(setBytes, &nodeSet); requestErr != nil {
		return
	}

	if r.URL.Query().Get("chilled") != "true" {
		var lints []string
		for k, n := range nodeSet {
			for _, l := range m.lintStreamConfigNode(&n) {
				keyLint := fmt.Sprintf("stream '%v': %v", k, l)
				lints = append(lints, keyLint)
				m.manager.Logger().Debug("Streams request linting error: %v\n", keyLint)
			}
		}
		if len(lints) > 0 {
			errBytes, _ := json.Marshal(lintErrors{
				LintErrs: lints,
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(errBytes)
			return
		}
	}

	toDelete := []string{}
	toUpdate := map[string]stream.Config{}
	toCreate := map[string]stream.Config{}

	spec := stream.Spec()

	for id := range infos {
		newConf, exists := nodeSet[id]
		if !exists {
			toDelete = append(toDelete, id)
		} else {
			var rawSource any
			if requestErr = newConf.Decode(&rawSource); requestErr != nil {
				return
			}
			if containsScrubbedSecret(rawSource) {
				requestErr = fmt.Errorf("stream '%v': %w", id, errScrubbedSecret)
				return
			}
			var pConf *docs.ParsedConfig
			if pConf, requestErr = spec.ParsedConfigFromAny(&newConf); requestErr != nil {
				return
			}
			if toUpdate[id], requestErr = stream.FromParsed(m.manager.Environment(), pConf, rawSource); requestErr != nil {
				return
			}
		}
	}
	for id, conf := range nodeSet {
		if _, exists := infos[id]; !exists {
			var rawSource any
			if requestErr = conf.Decode(&rawSource); requestErr != nil {
				return
			}
			if containsScrubbedSecret(rawSource) {
				requestErr = fmt.Errorf("stream '%v': %w", id, errScrubbedSecret)
				return
			}
			var pConf *docs.ParsedConfig
			if pConf, requestErr = spec.ParsedConfigFromAny(&conf); requestErr != nil {
				return
			}
			if toCreate[id], requestErr = stream.FromParsed(m.manager.Environment(), pConf, rawSource); requestErr != nil {
				return
			}
		}
	}

	wg := sync.WaitGroup{}
	wg.Add(len(toDelete))
	wg.Add(len(toUpdate))
	wg.Add(len(toCreate))

	errDelete := make([]error, len(toDelete))
	errUpdate := make([]error, len(toUpdate))
	errCreate := make([]error, len(toCreate))

	for i, id := range toDelete {
		go func(sid string, j int) {
			errDelete[j] = m.Delete(r.Context(), sid)
			wg.Done()
		}(id, i)
	}
	i := 0
	for id, conf := range toUpdate {
		newConf := conf
		go func(sid string, sconf *stream.Config, j int) {
			errUpdate[j] = m.Update(r.Context(), sid, *sconf)
			wg.Done()
		}(id, &newConf, i)
		i++
	}
	i = 0
	for id, conf := range toCreate {
		newConf := conf
		go func(sid string, sconf *stream.Config, j int) {
			errCreate[j] = m.Create(sid, *sconf)
			wg.Done()
		}(id, &newConf, i)
		i++
	}

	wg.Wait()

	errs := []string{}
	for _, err := range errDelete {
		if err != nil {
			errs = append(errs, fmt.Sprintf("failed to delete stream: %v", err))
		}
	}
	for _, err := range errUpdate {
		if err != nil {
			errs = append(errs, fmt.Sprintf("failed to update stream: %v", err))
		}
	}
	for _, err := range errCreate {
		if err != nil {
			errs = append(errs, fmt.Sprintf("failed to create stream: %v", err))
		}
	}

	if len(errs) > 0 {
		requestErr = errors.New(strings.Join(errs, "\n"))
	}
}

// HandleStreamCRUD is an http.HandleFunc for performing CRUD operations on
// individual streams.
func (m *Type) HandleStreamCRUD(w http.ResponseWriter, r *http.Request) {
	var serverErr, requestErr error
	defer func() {
		if r.Body != nil {
			r.Body.Close()
		}
		if serverErr != nil {
			m.manager.Logger().Error("Streams CRUD Error: %v\n", serverErr)
			http.Error(w, fmt.Sprintf("Error: %v", serverErr), http.StatusBadGateway)
			return
		}
		if requestErr != nil {
			m.manager.Logger().Debug("Streams request CRUD Error: %v\n", requestErr)
			http.Error(w, fmt.Sprintf("Error: %v", requestErr), http.StatusBadRequest)
			return
		}
	}()

	id := mux.Vars(r)["id"]
	if id == "" {
		http.Error(w, "Var `id` must be set", http.StatusBadRequest)
		return
	}

	readConfig := func() (confOut stream.Config, lints []string, err error) {
		var confBytes []byte
		if confBytes, err = io.ReadAll(r.Body); err != nil {
			return
		}

		ignoreLints := r.URL.Query().Get("chilled") == "true"

		rawBytes := confBytes
		if confBytes, err = replaceEnvVariables(confBytes, ignoreLints); err != nil {
			return
		}

		var node *yaml.Node
		if node, err = docs.UnmarshalYAML(confBytes); err != nil {
			return
		}

		if !ignoreLints {
			lints = m.lintStreamConfigNode(node)
			for _, l := range lints {
				m.manager.Logger().Info("Stream '%v' config: %v\n", id, l)
			}
		}

		var rawSource any
		_ = node.Decode(&rawSource)
		if containsScrubbedSecret(rawSource) {
			err = errScrubbedSecret
			return
		}

		var pConf *docs.ParsedConfig
		if pConf, err = stream.Spec().ParsedConfigFromAny(node); err != nil {
			return
		}

		if confOut, err = stream.FromParsed(m.manager.Environment(), pConf, rawSource); err != nil {
			return
		}
		// The raw source is returned by GET, so it keeps the environment
		// variable interpolations rather than their values.
		confOut.SetUnresolvedRawSource(config.UnresolvedRawSource(rawBytes, rawSource))
		return
	}
	patchConfig := func(confIn stream.Config) (confOut stream.Config, err error) {
		var patchBytes []byte
		if patchBytes, err = io.ReadAll(r.Body); err != nil {
			return
		}

		ignoreLints := r.URL.Query().Get("chilled") == "true"

		// The patch is merged into both sources of the stream: the raw
		// source, which keeps the environment variable interpolations and is
		// returned by GET, and the resolved source, which the stream runs
		// with. The patch merged into the resolved source has its environment
		// variables replaced in its bytes, as POST and PUT do for a config, so
		// fields that the patch does not change keep the values they ran with.
		var pRoot any
		if err = yaml.Unmarshal(patchBytes, &pRoot); err != nil {
			return
		}
		if containsScrubbedSecret(pRoot) {
			err = errScrubbedSecret
			return
		}

		var resolvedPatchBytes []byte
		if resolvedPatchBytes, err = replaceEnvVariables(patchBytes, ignoreLints); err != nil {
			return
		}
		var pResolved any
		if err = yaml.Unmarshal(resolvedPatchBytes, &pResolved); err != nil {
			return
		}
		if containsScrubbedSecret(pResolved) {
			err = errScrubbedSecret
			return
		}

		merge := func(root, patch any) (any, error) {
			gObj := gabs.Wrap(value.IClone(root))
			if err := gObj.MergeFn(gabs.Wrap(patch), func(destination, source any) any {
				return source
			}); err != nil {
				return nil, err
			}
			return gObj.Data(), nil
		}

		var rawSource, resolvedSource any
		if rawSource, err = merge(confIn.GetRawSource(), pRoot); err != nil {
			return
		}
		if resolvedSource, err = merge(confIn.GetResolvedSource(), pResolved); err != nil {
			return
		}

		var confNode yaml.Node
		if err = confNode.Encode(resolvedSource); err != nil {
			return
		}

		var pConf *docs.ParsedConfig
		if pConf, err = stream.Spec().ParsedConfigFromAny(&confNode); err != nil {
			return
		}
		if confOut, err = stream.FromParsed(m.manager.Environment(), pConf, resolvedSource); err != nil {
			return
		}
		confOut.SetUnresolvedRawSource(rawSource)
		return
	}

	var conf stream.Config
	var lints []string

	ctx := r.Context()
	if timeout := r.URL.Query().Get("timeout"); timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err == nil { // ignore bad timeout query
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, d)
			defer cancel()
		}
	}

	switch r.Method {
	case "POST":
		if conf, lints, requestErr = readConfig(); requestErr != nil {
			return
		}
		if len(lints) > 0 {
			errBytes, _ := json.Marshal(lintErrors{
				LintErrs: lints,
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(errBytes)
			return
		}
		serverErr = m.Create(id, conf)
	case "GET":
		var info *StreamStatus
		if info, serverErr = m.Read(id); serverErr == nil {
			conf := info.Config()

			// The raw source holds secrets in plain text, including those
			// that were set with environment variables.
			var sanit any
			if sanit, serverErr = m.scrubStreamConfig(conf.GetRawSource()); serverErr != nil {
				return
			}

			var bodyBytes []byte
			if bodyBytes, serverErr = json.Marshal(struct {
				Active    bool    `json:"active"`
				Uptime    float64 `json:"uptime"`
				UptimeStr string  `json:"uptime_str"`
				Config    any     `json:"config"`
			}{
				Active:    info.IsRunning(),
				Uptime:    info.Uptime().Seconds(),
				UptimeStr: info.Uptime().String(),
				Config:    sanit,
			}); serverErr != nil {
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bodyBytes)
		}
	case "PUT":
		if conf, lints, requestErr = readConfig(); requestErr != nil {
			return
		}
		if len(lints) > 0 {
			errBytes, _ := json.Marshal(lintErrors{
				LintErrs: lints,
			})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(errBytes)
			return
		}
		serverErr = m.Update(ctx, id, conf)
	case "DELETE":
		serverErr = m.Delete(ctx, id)
	case "PATCH":
		var info *StreamStatus
		if info, serverErr = m.Read(id); serverErr == nil {
			if conf, requestErr = patchConfig(info.Config()); requestErr != nil {
				return
			}
			serverErr = m.Update(ctx, id, conf)
		}
	default:
		requestErr = fmt.Errorf("verb not supported: %v", r.Method)
	}

	if serverErr == ErrStreamDoesNotExist {
		serverErr = nil
		http.Error(w, "Stream not found", http.StatusNotFound)
		return
	}
	if serverErr == ErrStreamExists {
		serverErr = nil
		http.Error(w, "Stream already exists", http.StatusBadRequest)
		return
	}
}

// HandleResourceCRUD is an http.HandleFunc for performing CRUD operations on
// resource components.
func (m *Type) HandleResourceCRUD(w http.ResponseWriter, r *http.Request) {
	var serverErr, requestErr error
	defer func() {
		if r.Body != nil {
			r.Body.Close()
		}
		if serverErr != nil {
			m.manager.Logger().Error("Resource CRUD Error: %v\n", serverErr)
			http.Error(w, fmt.Sprintf("Error: %v", serverErr), http.StatusBadGateway)
			return
		}
		if requestErr != nil {
			m.manager.Logger().Debug("Resource request CRUD Error: %v\n", requestErr)
			http.Error(w, fmt.Sprintf("Error: %v", requestErr), http.StatusBadRequest)
			return
		}
	}()

	if r.Method != "POST" {
		requestErr = fmt.Errorf("verb not supported: %v", r.Method)
		return
	}

	id := mux.Vars(r)["id"]
	if id == "" {
		http.Error(w, "Var `id` must be set", http.StatusBadRequest)
		return
	}

	ctx := r.Context()

	var storeFn func(*yaml.Node)

	docType := docs.Type(mux.Vars(r)["type"])
	switch docType {
	case docs.TypeCache:
		storeFn = func(n *yaml.Node) {
			var cacheConf cache.Config
			if cacheConf, requestErr = cache.FromAny(m.manager.Environment(), n); requestErr != nil {
				return
			}
			serverErr = m.manager.StoreCache(ctx, id, cacheConf)
		}
	case docs.TypeInput:
		storeFn = func(n *yaml.Node) {
			var inputConf input.Config
			if inputConf, requestErr = input.FromAny(m.manager.Environment(), n); requestErr != nil {
				return
			}
			serverErr = m.manager.StoreInput(ctx, id, inputConf)
		}
	case docs.TypeOutput:
		storeFn = func(n *yaml.Node) {
			var outputConf output.Config
			if outputConf, requestErr = output.FromAny(m.manager.Environment(), n); requestErr != nil {
				return
			}
			serverErr = m.manager.StoreOutput(ctx, id, outputConf)
		}
	case docs.TypeProcessor:
		storeFn = func(n *yaml.Node) {
			var procConf processor.Config
			if procConf, requestErr = processor.FromAny(m.manager.Environment(), n); requestErr != nil {
				return
			}
			serverErr = m.manager.StoreProcessor(ctx, id, procConf)
		}
	case docs.TypeRateLimit:
		storeFn = func(n *yaml.Node) {
			var rlConf ratelimit.Config
			if rlConf, requestErr = ratelimit.FromAny(m.manager.Environment(), n); requestErr != nil {
				return
			}
			serverErr = m.manager.StoreRateLimit(ctx, id, rlConf)
		}
	default:
		http.Error(w, "Var `type` must be set to one of `cache`, `input`, `output`, `processor` or `rate_limit`", http.StatusBadRequest)
		return
	}

	var confNode *yaml.Node
	var lints []string
	{
		var confBytes []byte
		if confBytes, requestErr = io.ReadAll(r.Body); requestErr != nil {
			return
		}

		ignoreLints := r.URL.Query().Get("chilled") == "true"

		if confBytes, requestErr = config.NewReader("", nil).ReplaceEnvVariables(r.Context(), confBytes); requestErr != nil {
			var errEnvMissing *config.ErrMissingEnvVars
			if ignoreLints && errors.As(requestErr, &errEnvMissing) {
				confBytes = errEnvMissing.BestAttempt
				requestErr = nil
			} else {
				return
			}
		}

		var node yaml.Node
		if requestErr = yaml.Unmarshal(confBytes, &node); requestErr != nil {
			return
		}
		confNode = &node

		if !ignoreLints {
			for _, l := range docs.LintYAML(m.lintCtx(), docType, &node) {
				lints = append(lints, l.Error())
				m.manager.Logger().Info("Resource '%v' config: %v\n", id, l)
			}
		}
	}
	if len(lints) > 0 {
		errBytes, _ := json.Marshal(lintErrors{
			LintErrs: lints,
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(errBytes)
		return
	}

	storeFn(confNode)
}

// HandleStreamStats is an http.HandleFunc for obtaining metrics for a stream.
func (m *Type) HandleStreamStats(w http.ResponseWriter, r *http.Request) {
	var serverErr, requestErr error
	defer func() {
		if r.Body != nil {
			r.Body.Close()
		}
		if serverErr != nil {
			m.manager.Logger().Error("Stream stats Error: %v\n", serverErr)
			http.Error(w, fmt.Sprintf("Error: %v", serverErr), http.StatusBadGateway)
			return
		}
		if requestErr != nil {
			m.manager.Logger().Debug("Stream request stats Error: %v\n", requestErr)
			http.Error(w, fmt.Sprintf("Error: %v", requestErr), http.StatusBadRequest)
			return
		}
	}()

	id := mux.Vars(r)["id"]
	if id == "" {
		http.Error(w, "Var `id` must be set", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case "GET":
		var info *StreamStatus
		if info, serverErr = m.Read(id); serverErr == nil {
			values := map[string]any{}
			for k, v := range info.metrics.GetCounters() {
				values[k] = v
			}
			for k, v := range info.metrics.GetTimings() {
				ps := v.Percentiles([]float64{0.5, 0.9, 0.99})
				values[k] = struct {
					P50 float64 `json:"p50"`
					P90 float64 `json:"p90"`
					P99 float64 `json:"p99"`
				}{
					P50: ps[0],
					P90: ps[1],
					P99: ps[2],
				}
			}
			values["uptime_ns"] = info.Uptime().Nanoseconds()

			jBytes, err := json.Marshal(values)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(jBytes)
		}
	default:
		requestErr = fmt.Errorf("verb not supported: %v", r.Method)
	}
	if serverErr == ErrStreamDoesNotExist {
		serverErr = nil
		http.Error(w, "Stream not found", http.StatusNotFound)
		return
	}
}

// HandleStreamReady is an http.HandleFunc for providing a ready check across
// all streams.
func (m *Type) HandleStreamReady(w http.ResponseWriter, r *http.Request) {
	var notReady []string

	m.lock.Lock()
	for k, v := range m.streams {
		if !v.IsReady() && v.IsRunning() {
			notReady = append(notReady, k)
		}
	}
	m.lock.Unlock()

	if len(notReady) == 0 {
		_, _ = w.Write([]byte("OK"))
		return
	}

	w.WriteHeader(http.StatusServiceUnavailable)
	fmt.Fprintf(w, "streams %v are not connected\n", strings.Join(notReady, ", "))
}
