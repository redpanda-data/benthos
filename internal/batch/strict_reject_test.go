// Copyright 2026 Redpanda Data, Inc.

package batch_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

func rejectionBatch(failed map[int]bool, contents ...string) message.Batch {
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = message.NewPart([]byte(c))
		if failed[i] {
			b[i].ErrorSet(errors.New("failed " + c))
		}
	}
	return b
}

// failedIndexes resolves an acknowledgement into the indexes of the batch that
// it reports as failed.
func failedIndexes(t *testing.T, _ message.Batch, err error) []int {
	t.Helper()
	if err == nil {
		return nil
	}
	var bErr *batch.Error
	require.ErrorAs(t, err, &bErr)

	var failed []int
	bErr.WalkPartsNaively(func(i int, _ *message.Part, err error) bool {
		if err != nil {
			failed = append(failed, i)
		}
		return true
	})
	return failed
}

func TestRejectFailedMessagesNoneFailed(t *testing.T) {
	assert.Nil(t, batch.RejectFailedMessages(rejectionBatch(nil, "a", "b")))
	assert.Nil(t, batch.RejectFailedMessages(message.Batch{}))
}

func TestRejectFailedMessagesAllFailed(t *testing.T) {
	payload := rejectionBatch(map[int]bool{0: true, 1: true}, "a", "b")
	r := batch.RejectFailedMessages(payload)
	require.NotNil(t, r)

	assert.Empty(t, r.Forward)
	assert.Equal(t, 2, r.Rejected)
	assert.EqualError(t, r.SampleErr, "failed a")

	var acked error
	require.NoError(t, r.Ack(t.Context(), func(_ context.Context, err error) error {
		acked = err
		return nil
	}, nil))
	assert.Equal(t, []int{0, 1}, failedIndexes(t, payload, acked))
}

func TestRejectFailedMessagesMixed(t *testing.T) {
	positions := map[string]map[int]bool{
		"first":  {0: true},
		"middle": {1: true},
		"last":   {2: true},
		"two":    {0: true, 2: true},
	}
	for name, failed := range positions {
		t.Run(name, func(t *testing.T) {
			payload := rejectionBatch(failed, "a", "b", "c")
			r := batch.RejectFailedMessages(payload)
			require.NotNil(t, r)

			var forward, expectForward []string
			var expectFailed []int
			for _, p := range r.Forward {
				forward = append(forward, string(p.AsBytes()))
				assert.NoError(t, p.ErrorGet())
			}
			for i, c := range []string{"a", "b", "c"} {
				if failed[i] {
					expectFailed = append(expectFailed, i)
				} else {
					expectForward = append(expectForward, c)
				}
			}
			assert.Equal(t, expectForward, forward)
			assert.Equal(t, len(expectFailed), r.Rejected)

			var acked error
			require.NoError(t, r.Ack(t.Context(), func(_ context.Context, err error) error {
				acked = err
				return nil
			}, nil))
			assert.Equal(t, expectFailed, failedIndexes(t, payload, acked), "only the rejected messages are reported as failed")
		})
	}
}

// A failure to handle the forwarded messages fails the whole batch. A partial
// error would be read as the unnamed messages having been delivered, and a
// forwarded message can stand for more messages than it can be traced to.
func TestRejectFailedMessagesForwardFails(t *testing.T) {
	payload := rejectionBatch(map[int]bool{1: true}, "a", "b", "c")
	r := batch.RejectFailedMessages(payload)
	require.NotNil(t, r)

	var acked error
	require.NoError(t, r.Ack(t.Context(), func(_ context.Context, err error) error {
		acked = err
		return nil
	}, errors.New("write failed")))
	require.EqualError(t, acked, "write failed")
	var bErr *batch.Error
	assert.NotErrorAs(t, acked, &bErr)
}

// A failure of part of the forwarded messages is attributed to the messages
// it applies to.
func TestRejectFailedMessagesForwardPartiallyFails(t *testing.T) {
	payload := rejectionBatch(map[int]bool{1: true}, "a", "b", "c", "d")
	r := batch.RejectFailedMessages(payload)
	require.NotNil(t, r)
	require.Len(t, r.Forward, 3)

	// The write fails for the last of the forwarded messages, which is the
	// message at index three of the original batch.
	writeErr := batch.NewError(r.Forward, errors.New("write failed")).Failed(2, errors.New("write failed for d"))

	var acked error
	require.NoError(t, r.Ack(t.Context(), func(_ context.Context, err error) error {
		acked = err
		return nil
	}, writeErr))
	assert.Equal(t, []int{1, 3}, failedIndexes(t, payload, acked))
}

// A batch error that does not account for a forwarded message, as when the
// handler reports its failures against messages of its own making, cannot show
// that the message was handled, so it is reported as failed.
func TestRejectFailedMessagesForwardErrorUnaccounted(t *testing.T) {
	payload := rejectionBatch(map[int]bool{1: true}, "a", "b", "c")
	r := batch.RejectFailedMessages(payload)
	require.NotNil(t, r)

	foreign := message.Batch{message.NewPart([]byte("x")), message.NewPart([]byte("y"))}
	writeErr := batch.NewError(foreign, errors.New("write failed")).Failed(0, errors.New("write failed for x"))

	var acked error
	require.NoError(t, r.Ack(t.Context(), func(_ context.Context, err error) error {
		acked = err
		return nil
	}, writeErr))
	assert.Equal(t, []int{0, 1, 2}, failedIndexes(t, payload, acked))
}

// A batch can be resolved more than once and from several goroutines, as a
// broker does when more than one of its outputs fails. Each acknowledgement
// reports the rejection along with its own failures.
func TestRejectFailedMessagesConcurrentAcks(t *testing.T) {
	payload := rejectionBatch(map[int]bool{1: true}, "a", "b", "c")
	r := batch.RejectFailedMessages(payload)
	require.NotNil(t, r)

	results := make(chan error, 8)
	var wg sync.WaitGroup
	for n := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var werr error
			if n%2 == 0 {
				werr = errors.New("write failed")
			}
			_ = r.Ack(t.Context(), func(_ context.Context, err error) error {
				results <- err
				return nil
			}, werr)
		}()
	}
	wg.Wait()
	close(results)

	whole, partial := 0, 0
	for err := range results {
		var bErr *batch.Error
		if !errors.As(err, &bErr) {
			whole++
		} else if len(failedIndexes(t, payload, err)) == 1 {
			partial++
		}
	}
	assert.Equal(t, 4, whole)
	assert.Equal(t, 4, partial)
}

func TestRejectFailedMessagesLogMessage(t *testing.T) {
	r := batch.RejectFailedMessages(rejectionBatch(map[int]bool{1: true}, "a", "b", "c"))
	require.NotNil(t, r)
	msg := r.LogMessage("for output 'foo'")
	assert.Contains(t, msg, "Rejecting 1 of 3 message(s) for output 'foo' because they failed a processing step")
	assert.Contains(t, msg, "example error: failed b")
	assert.Contains(t, msg, "try_catch")
}
