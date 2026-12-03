// Copyright 2026 Redpanda Data, Inc.

package service_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/public/service"

	_ "github.com/redpanda-data/benthos/v4/public/components/pure"
)

// These tests run whole streams under strict error handling with batches of
// several messages, and observe both what is written and how each source
// message is acknowledged. A rejected message is delivered again by the test
// input, as a real input would, so that a message which is written more than
// once is visible.

// strictBatchHarness provides an input that replays rejected messages and an
// output that records what it is asked to write.
type strictBatchHarness struct {
	mut sync.Mutex

	queue    []service.MessageBatch
	inFlight int
	wake     chan struct{}

	// maxDeliveries bounds how often a message is delivered, so that a
	// message which can never succeed does not keep a test running.
	maxDeliveries int

	deliveries map[string]int
	acked      map[string]int
	nacked     map[string]int

	writes [][]string

	// failWrites is the number of writes still to fail before they succeed.
	failWrites int
}

func newStrictBatchHarness(batches ...[]string) *strictBatchHarness {
	h := &strictBatchHarness{
		wake:          make(chan struct{}, 1),
		maxDeliveries: 3,
		deliveries:    map[string]int{},
		acked:         map[string]int{},
		nacked:        map[string]int{},
	}
	for _, contents := range batches {
		h.queue = append(h.queue, newBatchOf(contents...))
	}
	return h
}

func newBatchOf(contents ...string) service.MessageBatch {
	b := make(service.MessageBatch, len(contents))
	for i, c := range contents {
		b[i] = service.NewMessage([]byte(c))
		b[i].MetaSetMut("source", c)
	}
	return b
}

func (h *strictBatchHarness) Connect(context.Context) error { return nil }

func (h *strictBatchHarness) Close(context.Context) error { return nil }

func (h *strictBatchHarness) ReadBatch(ctx context.Context) (service.MessageBatch, service.AckFunc, error) {
	for {
		h.mut.Lock()
		if len(h.queue) > 0 {
			batch := h.queue[0]
			h.queue = h.queue[1:]
			h.inFlight++
			contents := make([]string, len(batch))
			for i, m := range batch {
				b, _ := m.AsBytes()
				contents[i] = string(b)
				h.deliveries[contents[i]]++
			}
			h.mut.Unlock()

			indexer := batch.Index()
			return batch, func(_ context.Context, err error) error {
				h.resolve(contents, indexer, err)
				return nil
			}, nil
		}
		h.mut.Unlock()

		select {
		case <-h.wake:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// resolve records the outcome of a delivered batch. A batch error that
// identifies the messages that failed results in those messages alone being
// delivered again, which is how inputs that retry rejected messages behave.
func (h *strictBatchHarness) resolve(contents []string, indexer *service.Indexer, err error) {
	failed := map[int]bool{}
	if err != nil {
		var bErr *service.BatchError
		if errors.As(err, &bErr) && bErr.IndexedErrors() > 0 {
			bErr.WalkMessagesIndexedBy(indexer, func(i int, _ *service.Message, merr error) bool {
				if merr != nil && i >= 0 {
					failed[i] = true
				}
				return true
			})
		}
		if len(failed) == 0 {
			for i := range contents {
				failed[i] = true
			}
		}
	}

	h.mut.Lock()
	defer h.mut.Unlock()

	var redeliver []string
	for i, c := range contents {
		if failed[i] {
			h.nacked[c]++
			if h.deliveries[c] < h.maxDeliveries {
				redeliver = append(redeliver, c)
			}
		} else {
			h.acked[c]++
		}
	}
	if len(redeliver) > 0 {
		h.queue = append(h.queue, newBatchOf(redeliver...))
	}
	h.inFlight--
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *strictBatchHarness) settled() bool {
	h.mut.Lock()
	defer h.mut.Unlock()
	return len(h.queue) == 0 && h.inFlight == 0
}

func (h *strictBatchHarness) WriteBatch(_ context.Context, batch service.MessageBatch) error {
	contents := make([]string, len(batch))
	for i, m := range batch {
		b, _ := m.AsBytes()
		contents[i] = string(b)
	}
	h.mut.Lock()
	defer h.mut.Unlock()
	if h.failWrites > 0 {
		h.failWrites--
		return errors.New("write failed")
	}
	h.writes = append(h.writes, contents)
	return nil
}

// written returns how many times a value was written, either as a message of
// its own or as a line of a combined message.
func (h *strictBatchHarness) written(value string) int {
	h.mut.Lock()
	defer h.mut.Unlock()
	n := 0
	for _, batch := range h.writes {
		for _, content := range batch {
			for _, line := range strings.Split(content, "\n") {
				if line == value {
					n++
				}
			}
		}
	}
	return n
}

func (h *strictBatchHarness) allWrites() [][]string {
	h.mut.Lock()
	defer h.mut.Unlock()
	return append([][]string{}, h.writes...)
}

// run executes a stream built from the config, with the `replay` input and
// `capture` output of the harness registered, until every message has either
// been acknowledged or has used up its deliveries.
func (h *strictBatchHarness) run(t *testing.T, strict bool, conf string) {
	t.Helper()

	env := service.GlobalEnvironment().Clone()
	require.NoError(t, env.RegisterBatchInput("replay", service.NewConfigSpec(),
		func(*service.ParsedConfig, *service.Resources) (service.BatchInput, error) {
			return h, nil
		}))
	require.NoError(t, env.RegisterBatchOutput("capture",
		service.NewConfigSpec().Field(service.NewBatchPolicyField("batching")),
		func(conf *service.ParsedConfig, _ *service.Resources) (service.BatchOutput, service.BatchPolicy, int, error) {
			policy, err := conf.FieldBatchPolicy("batching")
			return h, policy, 1, err
		}))

	sb := env.NewStreamBuilder()
	require.NoError(t, sb.SetYAML(conf))
	require.NoError(t, sb.SetLoggerYAML("level: NONE"))
	sb.SetStrict(strict)

	strm, err := sb.Build()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- strm.Run(context.Background())
	}()

	require.Eventually(t, h.settled, 10*time.Second, 5*time.Millisecond, "messages were not all resolved")

	require.NoError(t, strm.StopWithin(10*time.Second))
	require.NoError(t, <-done)
}

// assertRejected checks that a source message was never written or
// acknowledged, and was delivered again until its deliveries ran out.
func (h *strictBatchHarness) assertRejected(t *testing.T, source string) {
	t.Helper()
	h.mut.Lock()
	defer h.mut.Unlock()
	assert.Equal(t, h.maxDeliveries, h.deliveries[source], "deliveries of rejected message %q", source)
	assert.Equal(t, h.maxDeliveries, h.nacked[source], "nacks of rejected message %q", source)
	assert.Zero(t, h.acked[source], "rejected message %q must not be acknowledged", source)
}

// assertDeliveredOnce checks that a source message was acknowledged on its
// first delivery.
func (h *strictBatchHarness) assertDeliveredOnce(t *testing.T, sources ...string) {
	t.Helper()
	h.mut.Lock()
	defer h.mut.Unlock()
	for _, source := range sources {
		assert.Equal(t, 1, h.deliveries[source], "deliveries of %q", source)
		assert.Equal(t, 1, h.acked[source], "acks of %q", source)
		assert.Zero(t, h.nacked[source], "nacks of %q", source)
	}
}

const strictBatchFailTwo = `
    - mapping: |
        root = if content().string() == "2" { throw("boom") } else { "ok-" + content().string() }
`

//------------------------------------------------------------------------------

// A failed message in the middle of a batch is not combined into the archive
// that a later pipeline processor creates. It is rejected alone, and the
// messages around it are written once.
func TestStrictBatchPipelineArchive(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
    - archive:
        format: lines
output:
  capture: {}
`)

	assert.Equal(t, [][]string{{"ok-1\nok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// When the write of an archive fails, every message that went into it is
// delivered again, and not only the one the archive can be traced to.
func TestStrictBatchPipelineArchiveWriteFails(t *testing.T) {
	configs := map[string]string{
		"pipeline archive": `
input:
  replay: {}
pipeline:
  processors:` + strictBatchFailTwo + `
    - archive:
        format: lines
output:
  capture: {}
`,
		"output processors archive": `
input:
  replay: {}
pipeline:
  processors:` + strictBatchFailTwo + `
output:
  capture: {}
  processors:
    - archive:
        format: lines
`,
	}
	for name, conf := range configs {
		t.Run(name, func(t *testing.T) {
			h := newStrictBatchHarness([]string{"1", "2", "3"})
			h.failWrites = 1
			h.run(t, true, conf)

			assert.Equal(t, [][]string{{"ok-1\nok-3"}}, h.allWrites())
			assert.Equal(t, 2, h.deliveries["1"])
			assert.Equal(t, 2, h.deliveries["3"])
			assert.Equal(t, 1, h.acked["1"])
			assert.Equal(t, 1, h.acked["3"])
			h.assertRejected(t, "2")
		})
	}
}

// The same config without strict error handling behaves as it always has: the
// failed message is combined into the archive and everything is acknowledged.
func TestNonStrictBatchPipelineArchiveUnchanged(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, false, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
    - archive:
        format: lines
output:
  capture: {}
`)

	assert.Equal(t, [][]string{{"ok-1\n2\nok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "2", "3")
}

// A failed message is not rewritten by a later mapping and expanded into
// nothing, which acknowledged it without it ever being written or rejected.
func TestStrictBatchPipelineFailedMessageNotLost(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - mapping: |
        root = if content().string() == "2" { throw("boom") } else { {"items": ["a-" + content().string(), "b-" + content().string()]} }
    - mapping: |
        root = this.items.or([])
    - unarchive:
        format: json_array
output:
  capture: {}
`)

	assert.Equal(t, [][]string{{`"a-1"`, `"b-1"`, `"a-3"`, `"b-3"`}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// When the first message of a batch fails, the messages behind it are still
// processed before they are written.
func TestStrictBatchPipelineFirstMessageFails(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - mapping: |
        root = if content().string() == "1" { throw("boom") } else { content().string() }
    - mapping: |
        root = "processed-" + content().string()
output:
  capture: {}
`)

	assert.Equal(t, [][]string{{"processed-2", "processed-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "2", "3")
	h.assertRejected(t, "1")
}

// A failed message does not cause its batch to leave the pipeline as several
// batches. A pipeline thread waits for every batch a transaction produced
// before it takes the next, so with a single thread a healthy message held in
// an output batch would otherwise never be joined by the messages behind it.
func TestStrictBatchPipelineDoesNotStallBehindOutputBatch(t *testing.T) {
	h := newStrictBatchHarness([]string{"drop", "bad", "a"}, []string{"b"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  threads: 1
  processors:
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { content().string() }
    - mapping: |
        root = if content().string() == "drop" { deleted() } else { content().string() }
output:
  capture:
    batching:
      count: 2
`)

	assert.Equal(t, [][]string{{"a", "b"}}, h.allWrites())
	h.assertDeliveredOnce(t, "drop", "a", "b")
	h.assertRejected(t, "bad")
}

// When processors return several batches, a rejection is attributed to the
// failed message alone, and the healthy message that shares its batch is not
// delivered again.
func TestStrictBatchPipelineSeveralResultBatches(t *testing.T) {
	h := newStrictBatchHarness([]string{"bad", "b", "c", "d"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
    - split:
        size: 2
output:
  capture: {}
`)

	for _, healthy := range []string{"ok-b", "ok-c", "ok-d"} {
		assert.Equal(t, 1, h.written(healthy), "writes of %v", healthy)
	}
	assert.Zero(t, h.written("bad"))
	h.assertDeliveredOnce(t, "b", "c", "d")
	h.assertRejected(t, "bad")
}

// A message that fails after an earlier processor has removed or regrouped
// the messages of its batch is the one that is rejected and delivered again.
// The messages around it are written once and acknowledged.
func TestStrictBatchFailureAfterBatchIsReshaped(t *testing.T) {
	tests := map[string]struct {
		processors string
		batch      []string
		rejected   string
		filtered   []string
		written    map[string]string
	}{
		"after a mapping that deletes": {
			processors: `
    - mapping: |
        root = if content().string() == "drop" { deleted() } else { content().string() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
`,
			batch:    []string{"drop", "b", "bad", "d"},
			rejected: "bad",
			filtered: []string{"drop"},
			written:  map[string]string{"b": "ok-b", "d": "ok-d"},
		},
		"deleted message is last": {
			processors: `
    - mapping: |
        root = if content().string() == "drop" { deleted() } else { content().string() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
`,
			batch:    []string{"bad", "b", "drop"},
			rejected: "bad",
			filtered: []string{"drop"},
			written:  map[string]string{"b": "ok-b"},
		},
		"after a split": {
			processors: `
    - split:
        size: 2
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
`,
			batch:    []string{"a", "b", "c", "bad"},
			rejected: "bad",
			written:  map[string]string{"a": "ok-a", "b": "ok-b", "c": "ok-c"},
		},
		"after a group_by_value": {
			processors: `
    - group_by_value:
        value: ${! content().string().length() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
`,
			batch:    []string{"a", "bad", "b", "xyz"},
			rejected: "bad",
			written:  map[string]string{"a": "ok-a", "b": "ok-b", "xyz": "ok-xyz"},
		},
		"failure before and after a deletion": {
			processors: `
    - mapping: |
        root = if content().string() == "bad1" { throw("boom") } else { content().string() }
    - mapping: |
        root = if content().string() == "drop" { deleted() } else { content().string() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { "ok-" + content().string() }
`,
			batch:    []string{"drop", "bad1", "b", "bad"},
			rejected: "bad",
			filtered: []string{"drop"},
			written:  map[string]string{"b": "ok-b"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newStrictBatchHarness(test.batch)
			h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+test.processors+`
output:
  capture: {}
`)

			for source, content := range test.written {
				assert.Equal(t, 1, h.written(content), "writes of %v", content)
				h.assertDeliveredOnce(t, source)
			}
			for _, source := range test.filtered {
				h.assertDeliveredOnce(t, source)
			}
			assert.Zero(t, h.written(test.rejected))
			assert.Zero(t, h.written("ok-"+test.rejected))
			h.assertRejected(t, test.rejected)
			if name == "failure before and after a deletion" {
				h.assertRejected(t, "bad1")
			}
		})
	}
}

// Every message of a batch failing results in nothing being written.
func TestStrictBatchPipelineAllFail(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - mapping: 'root = throw("boom")'
    - archive:
        format: lines
output:
  capture: {}
`)

	assert.Empty(t, h.allWrites())
	h.assertRejected(t, "1")
	h.assertRejected(t, "2")
	h.assertRejected(t, "3")
}

// Failures spread over several batches are each attributed to their own
// source message.
func TestStrictBatchPipelineSeveralBatches(t *testing.T) {
	h := newStrictBatchHarness([]string{"a1", "bad1", "a2"}, []string{"bad2"}, []string{"b1", "b2", "bad3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - mapping: |
        root = if content().has_prefix("bad") { throw("boom") } else { content().uppercase() }
output:
  capture: {}
`)

	for _, healthy := range []string{"A1", "A2", "B1", "B2"} {
		assert.Equal(t, 1, h.written(healthy), "writes of %v", healthy)
	}
	for _, bad := range []string{"bad1", "bad2", "bad3", "BAD1", "BAD2", "BAD3"} {
		assert.Zero(t, h.written(bad), "writes of %v", bad)
	}
	h.assertDeliveredOnce(t, "a1", "a2", "b1", "b2")
	h.assertRejected(t, "bad1")
	h.assertRejected(t, "bad2")
	h.assertRejected(t, "bad3")
}

// A message that is expanded into several is one source message. When one of
// the expanded messages fails the source is rejected as a whole, so the
// expanded messages that did not fail are written again each time the source
// is delivered. The failed one is never written.
func TestStrictBatchExpansionRejectsSource(t *testing.T) {
	h := newStrictBatchHarness([]string{`["a","bad"]`, `["c","d"]`})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - unarchive:
        format: json_array
    - mapping: |
        root = if this == "bad" { throw("boom") } else { "ok-" + this }
output:
  capture: {}
`)

	assert.Zero(t, h.written(`"bad"`))
	assert.Zero(t, h.written("ok-bad"))
	assert.Equal(t, 1, h.written("ok-c"))
	assert.Equal(t, 1, h.written("ok-d"))
	h.assertDeliveredOnce(t, `["c","d"]`)

	assert.Equal(t, h.maxDeliveries, h.written("ok-a"), "the healthy sibling is written on every delivery of its source")
	h.assertRejected(t, `["a","bad"]`)
}

// Processors attached to an output are subject to the same rule: a message
// that failed in the pipeline skips them.
func TestStrictBatchOutputProcessors(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
output:
  capture: {}
  processors:
    - archive:
        format: lines
`)

	assert.Equal(t, [][]string{{"ok-1\nok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// A message that failed in the pipeline is rejected before it joins an output
// batch, so the batch processors never combine it with other messages. The
// messages that are batched are written and acknowledged once, even though the
// rejected message keeps being delivered.
func TestStrictBatchOutputBatchingProcessors(t *testing.T) {
	outputs := map[string]string{
		"output batching": `
output:
  capture:
    batching:
      count: 2
      period: 1m
      processors:
        - archive:
            format: lines
`,
		"broker batching": `
output:
  broker:
    outputs:
      - capture: {}
    batching:
      count: 2
      period: 1m
      processors:
        - archive:
            format: lines
`,
	}
	inputs := map[string][][]string{
		"one message per batch": {{"1"}, {"2"}, {"3"}},
		"one batch":             {{"1", "2", "3"}},
		"failed first":          {{"2", "1", "3"}},
		"failed last":           {{"1", "3", "2"}},
	}
	for outputName, outputConf := range outputs {
		for inputName, batches := range inputs {
			t.Run(outputName+"/"+inputName, func(t *testing.T) {
				h := newStrictBatchHarness(batches...)
				h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+outputConf)

				// Batches of one message reach the output in no fixed order.
				writes := h.allWrites()
				require.Len(t, writes, 1)
				require.Len(t, writes[0], 1, "the batch is combined into one message")
				assert.Equal(t, 1, h.written("ok-1"))
				assert.Equal(t, 1, h.written("ok-3"))
				assert.Zero(t, h.written("2"))
				h.assertDeliveredOnce(t, "1", "3")
				h.assertRejected(t, "2")
			})
		}
	}
}

// A batch processor that fails the whole batch, as an encoder does when it
// cannot encode, results in nothing being written.
func TestStrictBatchOutputBatchingProcessorFailsBatch(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  replay: {}
output:
  capture:
    batching:
      count: 3
      period: 1m
      processors:
        - mapping: 'root = throw("cannot encode")'
`)

	assert.Empty(t, h.allWrites())
	h.assertRejected(t, "1")
	h.assertRejected(t, "2")
	h.assertRejected(t, "3")
}

// When a batch processor fails one message of the batch and a later batch
// processor combines the rest, the combined message can no longer be
// attributed to the source messages it came from. Rejecting the failed message
// alone would leave some of the others to be delivered and written again, so
// the whole batch is rejected and nothing is written.
func TestStrictBatchOutputBatchingProcessorFailsOneMessageThenCombines(t *testing.T) {
	outputs := map[string]string{
		"output batching": `
output:
  capture:
    batching:
      count: 3
      period: 1m
      processors:` + strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ") + `
        - archive:
            format: lines
`,
		"broker batching": `
output:
  broker:
    outputs:
      - capture: {}
    batching:
      count: 3
      period: 1m
      processors:` + strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ") + `
        - archive:
            format: lines
`,
	}
	for name, outputConf := range outputs {
		t.Run(name, func(t *testing.T) {
			h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
			h.run(t, true, `
input:
  replay: {}
`+outputConf)

			assert.Empty(t, h.allWrites(), "nothing is written while a message of the batch keeps failing")
			h.assertRejected(t, "1")
			h.assertRejected(t, "2")
			h.assertRejected(t, "3")
		})
	}
}

// When a batch processor fails one message and the batch is otherwise left as
// it was, each message can still be attributed to its source. The failed
// message alone is rejected and the others are written once.
func TestStrictBatchOutputBatchingProcessorFailsOneMessage(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  replay: {}
output:
  capture:
    batching:
      count: 3
      period: 100ms
      processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ")+`
`)

	assert.Equal(t, 1, h.written("ok-1"))
	assert.Equal(t, 1, h.written("ok-3"))
	assert.Zero(t, h.written("2"))
	assert.Zero(t, h.written("ok-2"))
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// A batch processor that removes a message while another fails also leaves the
// batch unattributable, so it is rejected whole rather than acknowledging a
// message that may not have been handled.
func TestStrictBatchOutputBatchingProcessorFailsAndFilters(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  replay: {}
output:
  capture:
    batching:
      count: 3
      period: 1m
      processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ")+`
        - mapping: |
            root = if content().string() == "ok-1" { deleted() } else { content().string() }
`)

	assert.Empty(t, h.allWrites())
	h.assertRejected(t, "1")
	h.assertRejected(t, "2")
	h.assertRejected(t, "3")
}

// A batch policy on an input applies the same rules as one on an output. A
// message that failed in the processors of a child input is rejected before it
// joins the batch, and the rest of the batch is combined and written once.
func TestStrictBatchInputBatchingProcessorsCombine(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  broker:
    inputs:
      - replay: {}
        processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ")+`
    batching:
      count: 2
      period: 1m
      processors:
        - archive:
            format: lines
output:
  capture: {}
`)

	writes := h.allWrites()
	require.Len(t, writes, 1)
	require.Len(t, writes[0], 1, "the batch is combined into one message")
	assert.Equal(t, 1, h.written("ok-1"))
	assert.Equal(t, 1, h.written("ok-3"))
	assert.Zero(t, h.written("2"))
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// When the batch processors of an input fail one message and combine the
// rest, the batch can no longer be attributed to its source messages, so it is
// rejected whole at the input and nothing is written.
func TestStrictBatchInputBatchingProcessorFailsOneMessageThenCombines(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  broker:
    inputs:
      - replay: {}
    batching:
      count: 3
      period: 1m
      processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ")+`
        - archive:
            format: lines
output:
  capture: {}
`)

	assert.Empty(t, h.allWrites(), "nothing is written while a message of the batch keeps failing")
	h.assertRejected(t, "1")
	h.assertRejected(t, "2")
	h.assertRejected(t, "3")
}

// A batch policy on an input with no processors leaves each message
// attributable, so a failed message is rejected alone at the output.
func TestStrictBatchInputBatchingWithoutProcessors(t *testing.T) {
	h := newStrictBatchHarness([]string{"1"}, []string{"2"}, []string{"3"})
	h.run(t, true, `
input:
  broker:
    inputs:
      - replay: {}
        processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n        ")+`
    batching:
      count: 3
      period: 100ms
output:
  capture: {}
`)

	assert.Equal(t, 1, h.written("ok-1"))
	assert.Equal(t, 1, h.written("ok-3"))
	assert.Zero(t, h.written("2"))
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// A fan out broker that fails fast passes the rejection it is given upstream
// as it is. It identifies the rejected message alone, so the healthy messages,
// which every output has written, are not delivered again.
func TestStrictBatchFanOutFailFast(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
output:
  broker:
    pattern: fan_out_fail_fast
    outputs:
      - capture: {}
      - capture: {}
`)

	assert.Equal(t, 2, h.written("ok-1"), "once to each output")
	assert.Equal(t, 2, h.written("ok-3"), "once to each output")
	assert.Zero(t, h.written("2"))
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// The drop_on output is the documented way to discard rejected messages. With
// a batch it discards the failed message and writes the rest.
func TestStrictBatchDropOnError(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
output:
  drop_on:
    error: true
    output:
      capture: {}
`)

	assert.Equal(t, [][]string{{"ok-1", "ok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "2", "3")
}

// A message that failed in the pipeline is rejected by every tier of a
// fallback, while the rest of its batch is written by the first tier.
func TestStrictBatchFallback(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:`+strictBatchFailTwo+`
output:
  fallback:
    - capture: {}
    - capture: {}
`)

	assert.Equal(t, [][]string{{"ok-1", "ok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "3")
	h.assertRejected(t, "2")
}

// A try_catch recovers the failed message of a batch, after which it is
// processed and written with the others.
func TestStrictBatchTryCatchRecovers(t *testing.T) {
	h := newStrictBatchHarness([]string{"1", "2", "3"})
	h.run(t, true, `
input:
  replay: {}
pipeline:
  processors:
    - try_catch:
        processors:`+strings.ReplaceAll(strictBatchFailTwo, "\n    ", "\n          ")+`
        catch:
          - mapping: 'root = "recovered-" + content().string()'
    - archive:
        format: lines
output:
  capture: {}
`)

	assert.Equal(t, [][]string{{"ok-1\nrecovered-2\nok-3"}}, h.allWrites())
	h.assertDeliveredOnce(t, "1", "2", "3")
}

// The test below builds pipelines at random from processors that fail, remove,
// regroup and rewrite messages, and checks what must hold for any of them
// under strict error handling: a message that fails is never written and is
// delivered again, a message that is removed is acknowledged and never
// written, and every other message is written and delivered exactly once.
func TestStrictBatchRandomPipelines(t *testing.T) {
	steps := []string{
		`
    - mapping: |
        root = if content().string().lowercase().has_prefix("bad") { throw("boom") } else { content().string() }
`,
		`
    - mapping: |
        root = if content().string().lowercase().has_prefix("drop") { deleted() } else { content().string() }
`,
		`
    - split:
        size: 2
`,
		`
    - group_by_value:
        value: ${! content().string().length() % 2 }
`,
		`
    - mapping: 'root = content().uppercase()'
`,
		`
    - mutation: 'meta seen = "yes"'
`,
	}
	outputs := []string{
		`
output:
  capture: {}
`,
		`
output:
  capture:
    batching:
      count: 3
      period: 20ms
`,
		`
output:
  capture: {}
  processors:
    - archive:
        format: lines
`,
	}

	r := rand.New(rand.NewSource(705))
	for n := 0; n < 120; n++ {
		var conf strings.Builder
		failSeen := false
		for i, count := 0, 1+r.Intn(5); i < count; i++ {
			step := r.Intn(len(steps))
			failSeen = failSeen || step == 0
			conf.WriteString(steps[step])
		}
		if !failSeen {
			conf.WriteString(steps[0])
		}
		output := outputs[r.Intn(len(outputs))]
		inputBatching := r.Intn(3) == 0

		var batches [][]string
		id := 0
		for i, count := 0, 1+r.Intn(3); i < count; i++ {
			var batch []string
			for j, size := 0, 1+r.Intn(5); j < size; j++ {
				kind := "msg"
				switch r.Intn(6) {
				case 0:
					kind = "bad"
				case 1:
					kind = "drop"
				}
				batch = append(batch, fmt.Sprintf("%v%v", kind, id))
				id++
			}
			batches = append(batches, batch)
		}

		name := fmt.Sprintf("%v", n)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newStrictBatchHarness(batches...)
			input := `
input:
  replay: {}
`
			if inputBatching {
				input = `
input:
  broker:
    inputs:
      - replay: {}
    batching:
      count: 3
      period: 20ms
`
			}
			fullConf := input + `pipeline:
  processors:` + conf.String() + output
			h.run(t, true, fullConf)

			dropRuns := strings.Contains(conf.String(), `has_prefix("drop")`)
			// A healthy message can be written more than once in two cases.
			// Behind an input batch policy, a source batch is resolved as a
			// whole, so its healthy messages are delivered again with the
			// rejected one. And once the output has combined the messages of
			// a batch, a rejection can only be traced to the first of them,
			// which matters when the pipeline returned several batches.
			severalBatches := strings.Contains(conf.String(), "split") || strings.Contains(conf.String(), "group_by_value")
			retraceable := !inputBatching && (!strings.Contains(output, "archive") || !severalBatches)
			for _, batch := range batches {
				for _, source := range batch {
					written := h.written(source) + h.written(strings.ToUpper(source))
					switch {
					case strings.HasPrefix(source, "bad"):
						assert.Zero(t, written, "failed message %v was written\n%v\n%v", source, fullConf, batches)
						h.assertRejected(t, source)
					case strings.HasPrefix(source, "drop") && dropRuns:
						assert.Zero(t, written, "removed message %v was written\n%v\n%v", source, fullConf, batches)
						// Behind a batch policy a removed message cannot be
						// told from one that went missing, so it is delivered
						// again while a message of its batch keeps failing.
						if !inputBatching {
							h.assertDeliveredOnce(t, source)
						}
					case !retraceable:
						assert.GreaterOrEqual(t, written, 1, "writes of %v\n%v\n%v", source, fullConf, batches)
					default:
						assert.Equal(t, 1, written, "writes of %v\n%v\n%v", source, fullConf, batches)
						h.assertDeliveredOnce(t, source)
					}
				}
			}
		})
	}
}
