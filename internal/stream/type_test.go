// Copyright 2025 Redpanda Data, Inc.

package stream_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/manager"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/stream"
	"github.com/redpanda-data/benthos/v4/public/service"

	_ "github.com/redpanda-data/benthos/v4/public/components/pure"
)

func TestTypeConstruction(t *testing.T) {
	conf, err := testutil.StreamFromYAML(`
input:
  generate:
    mapping: 'root = {}'
buffer:
  memory: {}
output:
  drop: {}
`)
	require.NoError(t, err)

	newMgr, err := manager.New(manager.NewResourceConfig())
	require.NoError(t, err)

	strm, err := stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	ctx, done := context.WithTimeout(t.Context(), time.Minute)
	defer done()

	assert.NoError(t, strm.Stop(ctx))

	newMgr, err = manager.New(manager.NewResourceConfig())
	require.NoError(t, err)

	strm, err = stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	require.NoError(t, strm.Stop(ctx))
}

func TestStreamCloseUngraceful(t *testing.T) {
	t.Parallel()

	conf, err := testutil.StreamFromYAML(`
input:
  generate:
    interval: ""
    mapping: 'root = "hello world"'
output:
  inproc: foo
`)
	require.NoError(t, err)

	newMgr, err := manager.New(manager.NewResourceConfig())
	require.NoError(t, err)

	strm, err := stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	tChan, err := newMgr.GetPipe("foo")
	require.NoError(t, err)

	ctx, done := context.WithTimeout(t.Context(), time.Second)
	defer done()

	var tTmp message.Transaction
	select {
	case tTmp = <-tChan:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Len(t, tTmp.Payload, 1)

	pBytes := tTmp.Payload[0].AsBytes()
	assert.Equal(t, "hello world", string(pBytes))

	assert.Error(t, strm.Stop(ctx))
}

func TestTypeCloseGracefully(t *testing.T) {
	conf, err := testutil.StreamFromYAML(`
input:
  generate:
    interval: ""
    mapping: 'root = {}'
buffer:
  memory: {}
output:
  drop: {}
`)
	require.NoError(t, err)

	newMgr, err := manager.New(manager.NewResourceConfig())
	require.NoError(t, err)

	ctx, done := context.WithTimeout(t.Context(), time.Minute)
	defer done()

	strm, err := stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopGracefully(ctx))

	strm, err = stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopGracefully(ctx))

	conf.Pipeline.Processors = []processor.Config{
		processor.NewConfig(),
	}

	strm, err = stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopGracefully(ctx))
}

func TestTypeCloseUnordered(t *testing.T) {
	conf, err := testutil.StreamFromYAML(`
input:
  generate:
    mapping: 'root = {}'
buffer:
  memory: {}
output:
  drop: {}
`)
	require.NoError(t, err)

	newMgr, err := manager.New(manager.NewResourceConfig())
	require.NoError(t, err)

	ctx, done := context.WithTimeout(t.Context(), time.Minute)
	defer done()

	strm, err := stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopUnordered(ctx))

	strm, err = stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopUnordered(ctx))

	conf.Pipeline.Processors = []processor.Config{
		processor.NewConfig(),
	}

	strm, err = stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	assert.NoError(t, strm.StopUnordered(ctx))
}

type mockAPIReg struct {
	server *httptest.Server
}

func (ar mockAPIReg) RegisterEndpoint(path, desc string, h http.HandlerFunc) {
	ar.server.Config.Handler = h
}

func (ar mockAPIReg) Close() {
	ar.server.Close()
}

func newMockAPIReg() mockAPIReg {
	return mockAPIReg{
		server: httptest.NewServer(nil),
	}
}

func validateHealthCheckResponse(t *testing.T, serverURL string, expectedCode int, expectedResponse string) {
	t.Helper()

	res, err := http.Get(serverURL + "/ready")
	require.NoError(t, err)
	defer res.Body.Close()

	assert.Equal(t, expectedCode, res.StatusCode)

	data, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.Equal(t, expectedResponse, string(data))
}

func TestHealthCheck(t *testing.T) {
	conf, err := testutil.StreamFromYAML(`
input:
  generate:
    mapping: 'root = {}'

output:
  drop: {}
`)
	require.NoError(t, err)

	mockAPIReg := newMockAPIReg()
	defer mockAPIReg.Close()

	newMgr, err := manager.New(manager.NewResourceConfig(), manager.OptSetAPIReg(&mockAPIReg))
	require.NoError(t, err)

	strm, err := stream.New(conf, newMgr)
	require.NoError(t, err)

	strm.TriggerStartConsuming()

	ctx, done := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer done()
	for !strm.IsReady() {
		select {
		case <-ctx.Done():
			t.Fatalf("Failed to start stream")
		case <-time.After(10 * time.Millisecond):
		}
	}

	exp := `{"statuses":[{"label":"","path":"input","connected":true},{"label":"","path":"output","connected":true}]}
`
	validateHealthCheckResponse(t, mockAPIReg.server.URL, 200, exp)

	stopCtx, stopDone := context.WithTimeout(t.Context(), time.Minute)
	defer stopDone()

	assert.NoError(t, strm.StopUnordered(stopCtx))

	exp = `{"error":"stream terminated","statuses":[{"label":"","path":"input","connected":false},{"label":"","path":"output","connected":false}]}
`
	validateHealthCheckResponse(t, mockAPIReg.server.URL, http.StatusServiceUnavailable, exp)
}

// initFailInput is a public batch input. stream.New wraps it in AsyncReader,
// which calls Close only from the consume loop.
type initFailInput struct {
	closed chan struct{}
	once   sync.Once
}

func (i *initFailInput) Connect(context.Context) error { return nil }

func (i *initFailInput) ReadBatch(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	<-ctx.Done()
	// component.ErrTypeClosed makes the async reader leave its loop and Close.
	return nil, nil, component.ErrTypeClosed
}

func (i *initFailInput) Close(context.Context) error {
	i.once.Do(func() { close(i.closed) })
	return nil
}

// initFailProc is a public processor. The pipeline closes it from the consume
// loop, after that loop has been started.
type initFailProc struct {
	closed chan struct{}
	once   sync.Once
}

func (p *initFailProc) Process(context.Context, *service.Message) (service.MessageBatch, error) {
	return nil, nil
}

func (p *initFailProc) Close(context.Context) error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

// initFailBuffer is a public buffer. buffer.Stream calls Close from its output
// loop after Consume starts that loop.
type initFailBuffer struct {
	closed    chan struct{}
	ended     chan struct{}
	closeOnce sync.Once
	endOnce   sync.Once
}

func (b *initFailBuffer) WriteBatch(context.Context, service.MessageBatch, service.AckFunc) error {
	return nil
}

func (b *initFailBuffer) ReadBatch(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-b.ended:
		return nil, nil, service.ErrEndOfBuffer
	}
}

func (b *initFailBuffer) EndOfInput() {
	b.endOnce.Do(func() { close(b.ended) })
}

func (b *initFailBuffer) Close(context.Context) error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

var (
	initFailMu       sync.Mutex
	initFailInputSig atomic.Pointer[initFailInput]
	initFailProcSig  atomic.Pointer[initFailProc]
	initFailBufSig   atomic.Pointer[initFailBuffer]
)

func init() {
	service.MustRegisterBatchInput(
		"stream_init_fail_probe",
		service.NewConfigSpec(),
		func(*service.ParsedConfig, *service.Resources) (service.BatchInput, error) {
			in := &initFailInput{closed: make(chan struct{})}
			initFailInputSig.Store(in)
			return in, nil
		},
	)
	service.MustRegisterProcessor(
		"stream_init_fail_proc",
		service.NewConfigSpec(),
		func(*service.ParsedConfig, *service.Resources) (service.Processor, error) {
			proc := &initFailProc{closed: make(chan struct{})}
			initFailProcSig.Store(proc)
			return proc, nil
		},
	)
	service.MustRegisterBatchBuffer(
		"stream_init_fail_buffer",
		service.NewConfigSpec(),
		func(*service.ParsedConfig, *service.Resources) (service.BatchBuffer, error) {
			buf := &initFailBuffer{
				closed: make(chan struct{}),
				ended:  make(chan struct{}),
			}
			initFailBufSig.Store(buf)
			return buf, nil
		},
	)
}

func waitForCloseSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("%s was not closed after construction failure", what)
	}
}

func TestTypeConstructionFailureClosesLayers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		yaml     string
		wantErr  string
		wantProc bool
		wantBuf  bool
	}{
		{
			name: "output",
			yaml: `
input:
  stream_init_fail_probe: {}
output:
  resource: stream_init_missing_output
`,
			wantErr: "output resource 'stream_init_missing_output' was not found",
		},
		{
			name: "pipeline",
			yaml: `
input:
  stream_init_fail_probe: {}
pipeline:
  processors:
    - mapping: 'this is not bloblang'
output:
  drop: {}
`,
			wantErr: "failed to parse bloblang",
		},
		{
			name: "buffer",
			yaml: `
input:
  stream_init_fail_probe: {}
buffer:
  system_window:
    size: 1s
    slide: 2s
output:
  drop: {}
`,
			wantErr: "invalid window slide",
		},
		{
			name: "processor",
			yaml: `
input:
  stream_init_fail_probe: {}
pipeline:
  processors:
    - stream_init_fail_proc: {}
output:
  resource: stream_init_missing_output
`,
			wantErr:  "output resource 'stream_init_missing_output' was not found",
			wantProc: true,
		},
		{
			name: "processor_threads_1",
			yaml: `
input:
  stream_init_fail_probe: {}
pipeline:
  threads: 1
  processors:
    - stream_init_fail_proc: {}
output:
  resource: stream_init_missing_output
`,
			wantErr:  "output resource 'stream_init_missing_output' was not found",
			wantProc: true,
		},
		{
			name: "buffer_plugin",
			yaml: `
input:
  stream_init_fail_probe: {}
buffer:
  stream_init_fail_buffer: {}
output:
  resource: stream_init_missing_output
`,
			wantErr: "output resource 'stream_init_missing_output' was not found",
			wantBuf: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			initFailMu.Lock()
			defer initFailMu.Unlock()
			initFailInputSig.Store(nil)
			initFailProcSig.Store(nil)
			initFailBufSig.Store(nil)

			conf, err := testutil.StreamFromYAML(tc.yaml)
			require.NoError(t, err)

			mgr, err := manager.New(manager.NewResourceConfig())
			require.NoError(t, err)

			strm, err := stream.New(conf, mgr)
			require.Nil(t, strm)
			require.ErrorContains(t, err, tc.wantErr)

			in := initFailInputSig.Load()
			require.NotNil(t, in, "probe input was not constructed")
			waitForCloseSignal(t, in.closed, "input")

			if tc.wantProc {
				proc := initFailProcSig.Load()
				require.NotNil(t, proc, "probe processor was not constructed")
				waitForCloseSignal(t, proc.closed, "processor")
			}
			if tc.wantBuf {
				buf := initFailBufSig.Load()
				require.NotNil(t, buf, "probe buffer was not constructed")
				waitForCloseSignal(t, buf.closed, "buffer")
			}
		})
	}
}
