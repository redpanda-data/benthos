// Copyright 2026 Redpanda Data, Inc.

package transaction_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/transaction"
)

func trackedOf(contents ...string) *transaction.Tracked {
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = message.NewPart([]byte(c))
	}
	return transaction.NewTracked(b, func(context.Context, error) error { return nil })
}

// flushed gathers the tracked messages of transactions into one batch, as a
// batch policy does.
func flushed(trans ...*transaction.Tracked) message.Batch {
	var b message.Batch
	for _, t := range trans {
		b = append(b, t.Message()...)
	}
	return b
}

func TestUnattributableFailureNoFailedMessages(t *testing.T) {
	a, b := trackedOf("a1", "a2"), trackedOf("b1")

	assert.NoError(t, transaction.UnattributableFailure(flushed(a, b), []*transaction.Tracked{a, b}))

	// With nothing failed it does not matter that a transaction is no
	// longer represented.
	assert.NoError(t, transaction.UnattributableFailure(flushed(a), []*transaction.Tracked{a, b}))
	assert.NoError(t, transaction.UnattributableFailure(nil, []*transaction.Tracked{a, b}))
}

// A failed message in a batch where every transaction can still be traced is
// left for the output to reject precisely.
func TestUnattributableFailureAllTraceable(t *testing.T) {
	a, b := trackedOf("a1", "a2"), trackedOf("b1")
	batch := flushed(a, b)
	batch[1].ErrorSet(errors.New("a2 failed"))

	assert.NoError(t, transaction.UnattributableFailure(batch, []*transaction.Tracked{a, b}))

	// Copies and reordering keep a message traceable.
	reordered := message.Batch{batch[2].ShallowCopy(), batch[1], batch[0].ShallowCopy()}
	assert.NoError(t, transaction.UnattributableFailure(reordered, []*transaction.Tracked{a, b}))
}

// Once messages have been combined, a failed message makes the batch
// unattributable.
func TestUnattributableFailureCombined(t *testing.T) {
	a, b, c := trackedOf("a1"), trackedOf("b1"), trackedOf("c1")
	flush := flushed(a, b, c)
	flush[1].ErrorSet(errors.New("b1 failed"))

	// The first and last messages are combined into one, which carries the
	// identity of the first alone.
	combined := flush[0].ShallowCopy()
	combined.SetBytes([]byte("a1+c1"))

	err := transaction.UnattributableFailure(message.Batch{combined, flush[1]}, []*transaction.Tracked{a, b, c})
	require.Error(t, err)
	assert.ErrorContains(t, err, "1 message(s) failed a processing step")
	assert.ErrorContains(t, err, "b1 failed")
}

// A message that was removed is not traceable either.
func TestUnattributableFailureRemoved(t *testing.T) {
	a, b := trackedOf("a1", "a2"), trackedOf("b1")
	batch := flushed(a, b)
	batch[2].ErrorSet(errors.New("b1 failed"))

	// The second message of the first transaction is missing.
	err := transaction.UnattributableFailure(message.Batch{batch[0], batch[2]}, []*transaction.Tracked{a, b})
	require.Error(t, err)

	// A message that has no connection to any transaction does not stand in
	// for one that is missing.
	orphan := message.NewPart([]byte("orphan"))
	err = transaction.UnattributableFailure(message.Batch{batch[0], orphan, batch[2]}, []*transaction.Tracked{a, b})
	require.Error(t, err)
}

// A batch that has only been rearranged is still traceable, which is
// established without the single pass that covers an untouched batch.
func TestUnattributableFailureRearranged(t *testing.T) {
	a, b, c := trackedOf("a1", "a2"), trackedOf("b1"), trackedOf("c1")
	batch := flushed(a, b, c)
	batch[3].ErrorSet(errors.New("c1 failed"))

	rearranged := message.Batch{batch[3], batch[1], batch[0], batch[2]}
	assert.NoError(t, transaction.UnattributableFailure(rearranged, []*transaction.Tracked{a, b, c}))

	// An extra message does not make the batch unattributable.
	extra := append(message.Batch{}, batch...)
	extra = append(extra, message.NewPart([]byte("extra")))
	assert.NoError(t, transaction.UnattributableFailure(extra, []*transaction.Tracked{a, b, c}))
}

// A message that was expanded into several is failed when any of them failed,
// including one that follows a successful one in the errored batch.
func TestTrackedExpandedMessageFailsWhenLaterSiblingFails(t *testing.T) {
	var acked error
	source := message.Batch{message.NewPart([]byte("source"))}
	tracked := transaction.NewTracked(source, func(_ context.Context, err error) error {
		acked = err
		return nil
	})

	first := tracked.Message()[0].ShallowCopy()
	first.SetBytes([]byte("first"))
	second := tracked.Message()[0].ShallowCopy()
	second.SetBytes([]byte("second"))

	failure := errors.New("second failed")
	bErr := batch.NewError(message.Batch{first, second}, errors.New("rejected")).Failed(1, failure)

	require.NoError(t, tracked.Ack(t.Context(), bErr))
	require.ErrorIs(t, acked, failure)
}

// A transaction whose messages all succeeded within an errored batch is still
// acknowledged.
func TestTrackedSucceedsWhenOwnMessagesSucceeded(t *testing.T) {
	var acked error
	called := false
	source := message.Batch{message.NewPart([]byte("a")), message.NewPart([]byte("b"))}
	tracked := transaction.NewTracked(source, func(_ context.Context, err error) error {
		acked, called = err, true
		return nil
	})

	other := message.NewPart([]byte("other"))
	errored := append(message.Batch{}, tracked.Message()...)
	errored = append(errored, other)
	bErr := batch.NewError(errored, errors.New("rejected")).Failed(2, errors.New("other failed"))

	require.NoError(t, tracked.Ack(t.Context(), bErr))
	require.True(t, called)
	require.NoError(t, acked)
}
