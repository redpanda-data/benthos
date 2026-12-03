// Copyright 2026 Redpanda Data, Inc.

package service_test

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/public/service"

	_ "github.com/redpanda-data/benthos/v4/public/components/pure"
)

type recordingOutput struct {
	mut    sync.Mutex
	writes []string
}

func (*recordingOutput) Connect(context.Context) error { return nil }

func (*recordingOutput) Close(context.Context) error { return nil }

func (r *recordingOutput) WriteBatch(_ context.Context, b service.MessageBatch) error {
	r.mut.Lock()
	defer r.mut.Unlock()
	for _, m := range b {
		raw, err := m.AsBytes()
		if err != nil {
			return err
		}
		r.writes = append(r.writes, string(raw))
	}
	return nil
}

// pushAndCollect sends one batch through a stream built from the config, with
// a `recording` output registered, and returns what was written along with
// the indexes of the source messages that were reported as failed.
func pushAndCollect(t *testing.T, conf string, contents ...string) (writes []string, failed []int) {
	t.Helper()

	out := &recordingOutput{}
	env := service.GlobalEnvironment().Clone()
	require.NoError(t, env.RegisterBatchOutput("recording", service.NewConfigSpec(),
		func(*service.ParsedConfig, *service.Resources) (service.BatchOutput, service.BatchPolicy, int, error) {
			return out, service.BatchPolicy{}, 1, nil
		}))

	sb := env.NewStreamBuilder()
	require.NoError(t, sb.SetYAML(conf))
	require.NoError(t, sb.SetLoggerYAML("level: NONE"))
	pushFn, err := sb.AddBatchProducerFunc()
	require.NoError(t, err)
	strm, err := sb.Build()
	require.NoError(t, err)

	in := make(service.MessageBatch, len(contents))
	for i, c := range contents {
		in[i] = service.NewMessage([]byte(c))
	}
	indexer := in.Index()

	done := make(chan error, 1)
	go func() {
		done <- strm.Run(context.Background())
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pushErr := pushFn(ctx, in)

	require.NoError(t, strm.StopWithin(10*time.Second))
	require.NoError(t, <-done)

	if pushErr != nil {
		var bErr *batch.Error
		require.ErrorAs(t, pushErr, &bErr, "the failure identifies individual messages")
		seen := map[int]bool{}
		bErr.WalkPartsNaively(func(_ int, p *message.Part, err error) bool {
			if err != nil {
				if i := indexer.IndexOf(service.NewInternalMessage(p)); i >= 0 && !seen[i] {
					seen[i] = true
					failed = append(failed, i)
				} else if i < 0 {
					failed = append(failed, -1)
				}
			}
			return true
		})
		sort.Ints(failed)
	}

	out.mut.Lock()
	defer out.mut.Unlock()
	return append([]string{}, out.writes...), failed
}

// A message that fails after an earlier processor has removed or regrouped
// messages is the one that is reported as failed. When processors return
// several batches, a failure is reported for every message of the batch that
// held it, so the message that shared a batch with the failed one is reported
// too. Messages of the other batches are not.
func TestRejectedMessageIsAttributedToItsSource(t *testing.T) {
	tests := []struct {
		name       string
		processors string
		contents   []string
		writes     []string
		failed     []int
	}{
		{
			name: "after a mapping that deletes",
			processors: `
    - mapping: |
        root = if content().string() == "drop" { deleted() } else { content().string() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { content().string() }
`,
			contents: []string{"drop", "b", "bad", "d"},
			writes:   []string{"b", "d"},
			failed:   []int{2},
		},
		{
			name: "after a split",
			processors: `
    - split:
        size: 2
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { content().string() }
`,
			contents: []string{"a", "b", "c", "bad"},
			writes:   []string{"a", "b", "c"},
			failed:   []int{2, 3},
		},
		{
			name: "after a group_by_value",
			processors: `
    - group_by_value:
        value: ${! content().string().length() }
    - mapping: |
        root = if content().string() == "bad" { throw("boom") } else { content().string() }
`,
			contents: []string{"a", "bad", "b", "xyz"},
			writes:   []string{"a", "b", "xyz"},
			failed:   []int{1, 3},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writes, failed := pushAndCollect(t, `
pipeline:
  processors:`+test.processors+`
output:
  reject_errored:
    recording: {}
`, test.contents...)

			sort.Strings(writes)
			expectWrites := append([]string{}, test.writes...)
			sort.Strings(expectWrites)
			assert.Equal(t, expectWrites, writes)
			assert.Equal(t, test.failed, failed)
		})
	}
}
