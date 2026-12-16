// Copyright 2026 Redpanda Data, Inc.

package batcher_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy/batchconfig"
	"github.com/redpanda-data/benthos/v4/internal/component/input"
	"github.com/redpanda-data/benthos/v4/internal/component/input/batcher"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/log"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"

	_ "github.com/redpanda-data/benthos/v4/internal/impl/pure"
)

// newStrictInputBatcher creates an input batcher with the given batch
// processors and a batch size of count.
func newStrictInputBatcher(t *testing.T, strict bool, count int, processors ...string) (*mock.Input, input.Streamed) {
	t.Helper()

	mgr := mock.NewManager()
	mgr.StrictMode = strict

	policyConf := batchconfig.NewConfig()
	policyConf.Count = count
	for _, procYAML := range processors {
		procConf, err := testutil.ProcessorFromYAML(procYAML)
		require.NoError(t, err)
		policyConf.Processors = append(policyConf.Processors, procConf)
	}
	batchPol, err := policy.New(policyConf, mgr)
	require.NoError(t, err)

	mockInput := &mock.Input{TChan: make(chan message.Transaction)}
	b := batcher.New(batchPol, mockInput, log.Noop())
	b.TriggerStartConsuming()

	t.Cleanup(func() {
		b.TriggerStopConsuming()
		b.TriggerCloseNow()
	})
	return mockInput, b
}

const archiveLines = `
archive:
  format: lines
`

func sendToInputBatcher(t *testing.T, in *mock.Input, failed map[int]bool, contents ...string) chan error {
	t.Helper()
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = message.NewPart([]byte(c))
		if failed[i] {
			b[i].ErrorSet(errors.New("failed " + c))
		}
	}
	res := make(chan error, 1)
	select {
	case in.TChan <- message.NewTransaction(b, res):
	case <-time.After(5 * time.Second):
		t.Fatal("timed out sending to the batcher")
	}
	return res
}

func receiveFromInputBatcher(t *testing.T, b input.Streamed) message.Transaction {
	t.Helper()
	select {
	case tran := <-b.TransactionChan():
		return tran
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a batch")
	}
	return message.Transaction{}
}

func awaitInputAck(t *testing.T, res chan error) error {
	t.Helper()
	select {
	case err := <-res:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an acknowledgement")
	}
	return nil
}

func inputBatchContents(b message.Batch) []string {
	out := make([]string, len(b))
	for i, p := range b {
		out[i] = string(p.AsBytes())
	}
	return out
}

// A message that has failed before it reaches the batcher is rejected as it
// arrives. It does not join the batch, and the messages that do are
// acknowledged with the result of their own batch.
func TestInputBatcherStrictRejectsFailedBeforeBatching(t *testing.T) {
	in, b := newStrictInputBatcher(t, true, 2, archiveLines)

	resA := sendToInputBatcher(t, in, nil, "a")
	resBad := sendToInputBatcher(t, in, map[int]bool{0: true}, "bad")

	err := awaitInputAck(t, resBad)
	require.Error(t, err, "the failed message is rejected without waiting for a batch")
	assert.ErrorContains(t, err, "rejected due to failed processing")

	resB := sendToInputBatcher(t, in, nil, "b")

	tran := receiveFromInputBatcher(t, b)
	assert.Equal(t, []string{"a\nb"}, inputBatchContents(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	assert.NoError(t, awaitInputAck(t, resA))
	assert.NoError(t, awaitInputAck(t, resB))
}

// A batch with both healthy and failed messages is acknowledged with an error
// that identifies the failed messages alone.
func TestInputBatcherStrictMixedTransaction(t *testing.T) {
	in, b := newStrictInputBatcher(t, true, 2, archiveLines)

	res := sendToInputBatcher(t, in, map[int]bool{1: true}, "a", "bad", "b")

	tran := receiveFromInputBatcher(t, b)
	assert.Equal(t, []string{"a\nb"}, inputBatchContents(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	err := awaitInputAck(t, res)
	var bErr *batch.Error
	require.ErrorAs(t, err, &bErr)
	var failed []int
	bErr.WalkPartsNaively(func(i int, _ *message.Part, err error) bool {
		if err != nil {
			failed = append(failed, i)
		}
		return true
	})
	assert.Equal(t, []int{1}, failed)
}

// When the batch processors fail a message and also combine the rest, the
// batch is dropped and every transaction is rejected.
func TestInputBatcherStrictDropsUnattributableBatch(t *testing.T) {
	in, b := newStrictInputBatcher(t, true, 3, `
mapping: |
  root = if content().string() == "bad" { throw("boom") } else { content().string() }
`, archiveLines)

	resA := sendToInputBatcher(t, in, nil, "a")
	resBad := sendToInputBatcher(t, in, nil, "bad")
	resB := sendToInputBatcher(t, in, nil, "b")

	for _, res := range []chan error{resA, resBad, resB} {
		err := awaitInputAck(t, res)
		require.Error(t, err)
		assert.ErrorContains(t, err, "can no longer be attributed to their source")
	}

	select {
	case tran := <-b.TransactionChan():
		t.Fatalf("unexpected batch: %s", message.GetAllBytes(tran.Payload))
	case <-time.After(100 * time.Millisecond):
	}
}

// When the batch processors fail a message and leave the batch otherwise as
// it was, the batch is passed on for the failed message to be rejected alone.
func TestInputBatcherStrictPassesAttributableBatch(t *testing.T) {
	in, b := newStrictInputBatcher(t, true, 3, `
mapping: |
  root = if content().string() == "bad" { throw("boom") } else { content().uppercase() }
`)

	resA := sendToInputBatcher(t, in, nil, "a")
	resBad := sendToInputBatcher(t, in, nil, "bad")
	resB := sendToInputBatcher(t, in, nil, "b")

	tran := receiveFromInputBatcher(t, b)
	require.Len(t, tran.Payload, 3)
	assert.Equal(t, []string{"A", "bad", "B"}, inputBatchContents(tran.Payload))
	require.Error(t, tran.Payload[1].ErrorGet())

	// The output rejects the failed message alone.
	rejection := batch.RejectFailedMessages(tran.Payload)
	require.NotNil(t, rejection)
	require.NoError(t, rejection.Ack(t.Context(), tran.Ack, nil))

	assert.NoError(t, awaitInputAck(t, resA))
	assert.Error(t, awaitInputAck(t, resBad))
	assert.NoError(t, awaitInputAck(t, resB))
}

// Without strict error handling a failed message is batched as it always has
// been.
func TestInputBatcherNonStrictBatchesFailedMessages(t *testing.T) {
	in, b := newStrictInputBatcher(t, false, 2, archiveLines)

	resA := sendToInputBatcher(t, in, nil, "a")
	resBad := sendToInputBatcher(t, in, map[int]bool{0: true}, "bad")

	tran := receiveFromInputBatcher(t, b)
	assert.Equal(t, []string{"a\nbad"}, inputBatchContents(tran.Payload))
	require.NoError(t, tran.Ack(t.Context(), nil))

	assert.NoError(t, awaitInputAck(t, resA))
	assert.NoError(t, awaitInputAck(t, resBad))
}
