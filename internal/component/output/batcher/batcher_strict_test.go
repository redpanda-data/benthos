// Copyright 2026 Redpanda Data, Inc.

package batcher_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy/batchconfig"
	"github.com/redpanda-data/benthos/v4/internal/component/output/batcher"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"

	_ "github.com/redpanda-data/benthos/v4/internal/impl/pure"
)

type strictBatcherHarness struct {
	t   *testing.T
	in  chan message.Transaction
	out *mock.OutputChanneled
}

// newStrictBatcher creates an output batcher that archives each batch of the
// given count into a single message.
func newStrictBatcher(t *testing.T, strict bool, count int) *strictBatcherHarness {
	t.Helper()

	mgr := mock.NewManager()
	mgr.StrictMode = strict

	procConf, err := testutil.ProcessorFromYAML(`
archive:
  format: lines
`)
	require.NoError(t, err)

	policyConf := batchconfig.NewConfig()
	policyConf.Count = count
	policyConf.Processors = append(policyConf.Processors, procConf)
	batchPol, err := policy.New(policyConf, mgr)
	require.NoError(t, err)

	h := &strictBatcherHarness{
		t:   t,
		in:  make(chan message.Transaction),
		out: &mock.OutputChanneled{},
	}
	b := batcher.New(batchPol, h.out, mgr)
	require.NoError(t, b.Consume(h.in))
	b.TriggerStartConsuming()

	t.Cleanup(func() {
		b.TriggerCloseNow()
		ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		require.NoError(t, b.WaitForClose(ctx))
	})
	return h
}

// send gives a batch to the batcher and returns the channel its
// acknowledgement arrives on. A true value in failed marks the message at
// that index as having failed a processing step.
func (h *strictBatcherHarness) send(failed map[int]bool, contents ...string) (message.Batch, chan error) {
	h.t.Helper()
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = message.NewPart([]byte(c))
		if failed[i] {
			b[i].ErrorSet(errors.New("failed " + c))
		}
	}
	res := make(chan error, 1)
	select {
	case h.in <- message.NewTransaction(b, res):
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out sending to the batcher")
	}
	return b, res
}

// receive returns the next batch the batcher passes to its child output.
func (h *strictBatcherHarness) receive() message.Transaction {
	h.t.Helper()
	select {
	case tran := <-h.out.TChan:
		return tran
	case <-time.After(5 * time.Second):
		h.t.Fatal("timed out waiting for a batch")
	}
	return message.Transaction{}
}

func (h *strictBatcherHarness) noBatch() {
	h.t.Helper()
	select {
	case tran := <-h.out.TChan:
		h.t.Fatalf("unexpected batch: %s", message.GetAllBytes(tran.Payload))
	case <-time.After(100 * time.Millisecond):
	}
}

func awaitAck(t *testing.T, res chan error) error {
	t.Helper()
	select {
	case err := <-res:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an acknowledgement")
	}
	return nil
}

func contentsOf(b message.Batch) []string {
	out := make([]string, len(b))
	for i, p := range b {
		out[i] = string(p.AsBytes())
	}
	return out
}

func naivelyFailed(t *testing.T, err error) []int {
	t.Helper()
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

// A message that has failed is rejected as it arrives and is not buffered. It
// does not count towards the batch, and the messages that are batched are
// acknowledged with the result of their own batch.
func TestBatcherStrictRejectsFailedBeforeBatching(t *testing.T) {
	h := newStrictBatcher(t, true, 2)

	_, resA := h.send(nil, "a")
	_, resBad := h.send(map[int]bool{0: true}, "bad")

	err := awaitAck(t, resBad)
	require.Error(t, err, "the failed message is rejected without waiting for a batch")
	assert.ErrorContains(t, err, "rejected due to failed processing")
	h.noBatch()

	_, resB := h.send(nil, "b")

	tran := h.receive()
	assert.Equal(t, []string{"a\nb"}, contentsOf(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	assert.NoError(t, awaitAck(t, resA))
	assert.NoError(t, awaitAck(t, resB))
}

// A batch with both healthy and failed messages has its healthy messages
// buffered, and is acknowledged with an error that identifies the failed
// messages alone.
func TestBatcherStrictMixedTransaction(t *testing.T) {
	h := newStrictBatcher(t, true, 2)

	_, res := h.send(map[int]bool{1: true}, "a", "bad", "b")

	tran := h.receive()
	assert.Equal(t, []string{"a\nb"}, contentsOf(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	err := awaitAck(t, res)
	require.Error(t, err)
	assert.Equal(t, []int{1}, naivelyFailed(t, err))
}

// When the batch is not written, the healthy messages of a mixed batch are
// reported as failed along with the rejected one.
func TestBatcherStrictMixedTransactionWriteFails(t *testing.T) {
	h := newStrictBatcher(t, true, 2)

	_, res := h.send(map[int]bool{1: true}, "a", "bad", "b")

	tran := h.receive()
	require.NoError(t, tran.Ack(t.Context(), errors.New("write failed")))

	err := awaitAck(t, res)
	require.EqualError(t, err, "write failed")
}

// A batch of only failed messages is rejected whole and nothing is buffered.
func TestBatcherStrictAllFailedTransaction(t *testing.T) {
	h := newStrictBatcher(t, true, 2)

	_, res := h.send(map[int]bool{0: true, 1: true}, "bad1", "bad2")

	err := awaitAck(t, res)
	require.Error(t, err)
	assert.Equal(t, []int{0, 1}, naivelyFailed(t, err))
	h.noBatch()
}

// Without strict error handling a failed message is batched as it always has
// been.
func TestBatcherNonStrictBatchesFailedMessages(t *testing.T) {
	h := newStrictBatcher(t, false, 2)

	_, resA := h.send(nil, "a")
	_, resBad := h.send(map[int]bool{0: true}, "bad")

	tran := h.receive()
	assert.Equal(t, []string{"a\nbad"}, contentsOf(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	assert.NoError(t, awaitAck(t, resA))
	assert.NoError(t, awaitAck(t, resBad))
}

// A message that is rejected ahead of the batch has its ordering settled when
// the child writes in order, so that an input holding messages back behind it
// is not left waiting for the rest of its transaction to flush.
func TestBatcherStrictSettlesOrderingOfRejectedMessages(t *testing.T) {
	mgr := mock.NewManager()
	mgr.StrictMode = true

	policyConf := batchconfig.NewConfig()
	policyConf.Count = 10
	batchPol, err := policy.New(policyConf, mgr)
	require.NoError(t, err)

	in := make(chan message.Transaction)
	out := &mock.OutputChanneled{}
	b := batcher.New(batchPol, out, mgr, batcher.OptChildWritesInOrder())
	require.NoError(t, b.Consume(in))
	b.TriggerStartConsuming()
	t.Cleanup(func() {
		b.TriggerCloseNow()
		ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		require.NoError(t, b.WaitForClose(ctx))
	})

	payload, fired := orderedBatch("a", "bad", "b")
	payload[1].ErrorSet(errors.New("failed bad"))

	select {
	case in <- message.NewTransaction(payload, make(chan error, 1)):
	case <-time.After(5 * time.Second):
		t.Fatal("timed out sending to the batcher")
	}

	// The batch of ten has not been reached, so nothing has flushed, yet
	// every message of the transaction is settled.
	requireFired(t, fired)
}
