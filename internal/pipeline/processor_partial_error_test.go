// Copyright 2026 Redpanda Data, Inc.

package pipeline_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/pipeline"
)

// reshapeProcessor returns whatever batches its function makes of a batch.
type reshapeProcessor struct {
	fn func(message.Batch) []message.Batch
}

func (p reshapeProcessor) ProcessBatch(_ context.Context, b message.Batch) ([]message.Batch, error) {
	return p.fn(b), nil
}

func (reshapeProcessor) Close(context.Context) error { return nil }

func derived(p *message.Part, content string) *message.Part {
	np := p.ShallowCopy()
	np.SetBytes([]byte(content))
	return np
}

// runReshaped sends a batch through a pipeline whose processor returns several
// batches, acknowledges each resulting batch with the error that respond
// returns for it, and reports which messages of the source batch the pipeline
// acknowledged as failed.
func runReshaped(
	t *testing.T,
	source []string,
	reshape func(message.Batch) []message.Batch,
	nResults int,
	respond func(payload message.Batch) error,
) (failed []int, ackErr error) {
	t.Helper()
	ctx, done := context.WithTimeout(t.Context(), 30*time.Second)
	defer done()

	proc := pipeline.NewProcessor(false, reshapeProcessor{fn: reshape})
	tChan, resChan := make(chan message.Transaction), make(chan error)
	require.NoError(t, proc.Consume(tChan))

	in := make(message.Batch, len(source))
	for i, c := range source {
		in[i] = message.NewPart([]byte(c))
	}
	group, in := message.NewSortGroup(in)

	select {
	case tChan <- message.NewTransaction(in, resChan):
	case <-time.After(5 * time.Second):
		t.Fatal("timed out sending")
	}

	var results []message.Transaction
	for range nResults {
		select {
		case tran := <-proc.TransactionChan():
			results = append(results, tran)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out receiving")
		}
	}
	for _, tran := range results {
		require.NoError(t, tran.Ack(ctx, respond(tran.Payload)))
	}

	select {
	case ackErr = <-resChan:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the acknowledgement")
	}

	var bErr *batch.Error
	if errors.As(ackErr, &bErr) {
		seen := map[int]bool{}
		bErr.WalkPartsBySource(group, in, func(i int, _ *message.Part, err error) bool {
			if err != nil && !seen[i] {
				seen[i] = true
				failed = append(failed, i)
			}
			return true
		})
		sort.Ints(failed)
	}

	proc.TriggerCloseNow()
	require.NoError(t, proc.WaitForClose(ctx))
	return failed, ackErr
}

func contentOf(b message.Batch) []string {
	out := make([]string, len(b))
	for i, p := range b {
		out[i] = string(p.AsBytes())
	}
	return out
}

func pairs(b message.Batch) []message.Batch {
	return []message.Batch{b[:2], b[2:]}
}

// An error that identifies the message of a result batch that failed is
// applied to that message alone, and the message it shared a batch with is
// acknowledged.
func TestProcessorMultiBatchPartialErrorAppliedPerMessage(t *testing.T) {
	failed, ackErr := runReshaped(t, []string{"a", "b", "c", "d"}, pairs, 2, func(payload message.Batch) error {
		if string(payload[0].AsBytes()) != "a" {
			return nil
		}
		return batch.NewError(payload, errors.New("rejected")).Failed(0, errors.New("a rejected"))
	})
	require.Error(t, ackErr)
	assert.Equal(t, []int{0}, failed)
}

// An error with no detail still fails every message of its result batch.
func TestProcessorMultiBatchPlainErrorFailsWholeBatch(t *testing.T) {
	failed, ackErr := runReshaped(t, []string{"a", "b", "c", "d"}, pairs, 2, func(payload message.Batch) error {
		if string(payload[0].AsBytes()) != "a" {
			return nil
		}
		return errors.New("write failed")
	})
	require.Error(t, ackErr)
	assert.Equal(t, []int{0, 1}, failed)
}

// A source message that was expanded is only acknowledged when the error
// covers every message it was expanded into. Here the error accounts for one
// of the two, so the source is treated as failed.
func TestProcessorMultiBatchPartialErrorMissingExpandedMessage(t *testing.T) {
	reshape := func(b message.Batch) []message.Batch {
		return []message.Batch{
			{derived(b[0], "x1"), derived(b[0], "x2"), b[1]},
			{b[2]},
		}
	}
	failed, ackErr := runReshaped(t, []string{"x", "y", "w"}, reshape, 2, func(payload message.Batch) error {
		if len(payload) != 3 {
			return nil
		}
		require.Equal(t, []string{"x1", "x2", "y"}, contentOf(payload))
		// Only x1 and y were attempted: x1 was written and y failed.
		attempted := message.Batch{payload[0], payload[2]}
		return batch.NewError(attempted, errors.New("write failed")).Failed(1, errors.New("y failed"))
	})
	require.Error(t, ackErr)
	assert.Equal(t, []int{0, 1}, failed, "x is failed as x2 is not accounted for, and w is acknowledged")

	// The message that is not accounted for is failed with the cause of the
	// error and not the error itself, which names y alone.
	var bErr *batch.Error
	require.ErrorAs(t, ackErr, &bErr)
	bErr.WalkPartsNaively(func(i int, _ *message.Part, err error) bool {
		if i == 0 {
			var nested *batch.Error
			assert.NotErrorAs(t, err, &nested)
			assert.EqualError(t, err, "write failed")
		}
		return true
	})
}

// When every message a source was expanded into is covered and written, the
// source is acknowledged.
func TestProcessorMultiBatchPartialErrorCoversExpandedMessages(t *testing.T) {
	reshape := func(b message.Batch) []message.Batch {
		return []message.Batch{
			{derived(b[0], "x1"), derived(b[0], "x2"), b[1]},
			{b[2]},
		}
	}
	failed, ackErr := runReshaped(t, []string{"x", "y", "w"}, reshape, 2, func(payload message.Batch) error {
		if len(payload) != 3 {
			return nil
		}
		return batch.NewError(payload, errors.New("write failed")).Failed(2, errors.New("y failed"))
	})
	require.Error(t, ackErr)
	assert.Equal(t, []int{1}, failed)
}

// An error whose failures cannot be traced to the result batch fails every
// message of that batch.
func TestProcessorMultiBatchPartialErrorUntraceable(t *testing.T) {
	failed, ackErr := runReshaped(t, []string{"a", "b", "c", "d"}, pairs, 2, func(payload message.Batch) error {
		if string(payload[0].AsBytes()) != "a" {
			return nil
		}
		foreign := message.Batch{message.NewPart([]byte("foreign"))}
		return batch.NewError(foreign, errors.New("write failed")).Failed(0, errors.New("foreign failed"))
	})
	require.Error(t, ackErr)
	assert.Equal(t, []int{0, 1}, failed)
}

// A result batch holding a message with no link to the source causes the whole
// transaction to fail with the cause of the error, rather than with an error
// that would limit the failure to the messages it names.
func TestProcessorMultiBatchUntaggedMessageFailsTransaction(t *testing.T) {
	reshape := func(b message.Batch) []message.Batch {
		return []message.Batch{
			{b[0], b[1]},
			{b[2], message.NewPart([]byte("orphan"))},
		}
	}
	cause := errors.New("write failed")
	_, ackErr := runReshaped(t, []string{"a", "b", "c"}, reshape, 2, func(payload message.Batch) error {
		if len(payload) != 2 || string(payload[1].AsBytes()) != "orphan" {
			return errors.New("first batch failed")
		}
		return batch.NewError(payload, cause).Failed(0, errors.New("c failed"))
	})
	require.Error(t, ackErr)
	var bErr *batch.Error
	assert.NotErrorAs(t, ackErr, &bErr, "the transaction fails as a whole")
	assert.ErrorIs(t, ackErr, cause)
}
