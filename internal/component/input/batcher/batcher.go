// Copyright 2026 Redpanda Data, Inc.

package batcher

import (
	"context"
	"sync"
	"time"

	"github.com/Jeffail/shutdown"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy"
	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/input"
	"github.com/redpanda-data/benthos/v4/internal/log"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/transaction"
)

// Impl wraps an input with a batch policy.
type Impl struct {
	log log.Modular

	child   input.Streamed
	batcher *policy.Batcher

	messagesOut chan message.Transaction

	startOnce sync.Once
	shutSig   *shutdown.Signaller
}

// New creates a new Batcher around an input.
func New(batcher *policy.Batcher, child input.Streamed, log log.Modular) input.Streamed {
	b := Impl{
		log:         log,
		child:       child,
		batcher:     batcher,
		messagesOut: make(chan message.Transaction),
		shutSig:     shutdown.NewSignaller(),
	}
	return &b
}

//------------------------------------------------------------------------------

func (m *Impl) loop() {
	closeNowCtx, cnDone := m.shutSig.HardStopCtx(context.Background())
	defer cnDone()

	defer func() {
		m.child.TriggerCloseNow()
		_ = m.child.WaitForClose(context.Background())

		_ = m.batcher.Close(context.Background())

		close(m.messagesOut)
		m.shutSig.TriggerHasStopped()
	}()

	var nextTimedBatchChan <-chan time.Time
	if tNext := m.batcher.UntilNext(); tNext > 0 {
		nextTimedBatchChan = time.After(tNext)
	}

	pendingTrans := []*transaction.Tracked{}
	pendingAcks := sync.WaitGroup{}

	// resolvePending acknowledges every accumulated transaction with the given
	// result and clears the slice. Used when a flush yields no batch to send, so
	// those transactions are resolved immediately rather than lingering and
	// inheriting a future batch's result.
	resolvePending := func(ackErr error) {
		for _, t := range pendingTrans {
			if err := t.Ack(closeNowCtx, ackErr); err != nil {
				break
			}
		}
		pendingTrans = nil
	}

	flushBatchFn := func() {
		sendMsg, err := m.batcher.Flush(closeNowCtx)
		if err != nil {
			// The batching processors failed and the batch has been dropped.
			// Nack the accumulated transactions so the source can retry them.
			resolvePending(err)
			return
		}
		if sendMsg == nil {
			// No batch produced (the policy was empty or every message was
			// intentionally filtered away); the data was consumed successfully.
			resolvePending(nil)
			return
		}
		if m.batcher.Strict() {
			// Under strict error handling a failed message is rejected by the
			// output. When the batch processors have combined or removed
			// messages that rejection could not be attributed to its source,
			// so the whole batch is rejected here, see UnattributableFailure.
			if err := transaction.UnattributableFailure(sendMsg, pendingTrans); err != nil {
				m.log.Error("Batch holds failed messages that can no longer be attributed to their source, the batch has been dropped: %v\n", err)
				resolvePending(err)
				return
			}
		}

		resChan := make(chan error)
		select {
		case m.messagesOut <- message.NewTransaction(sendMsg, resChan):
		case <-m.shutSig.HardStopChan():
			return
		}

		pendingAcks.Add(1)
		go func(rChan <-chan error, aggregatedTransactions []*transaction.Tracked) {
			defer pendingAcks.Done()

			select {
			case <-m.shutSig.HardStopChan():
				return
			case res, open := <-rChan:
				if !open {
					return
				}
				for _, c := range aggregatedTransactions {
					if err := c.Ack(closeNowCtx, res); err != nil {
						return
					}
				}
			}
		}(resChan, pendingTrans)
		pendingTrans = nil
	}

	defer func() {
		// Final flush of remaining documents.
		m.log.Debug("Flushing remaining messages of batch.")
		flushBatchFn()

		// Wait for all pending acks to resolve.
		m.log.Debug("Waiting for pending acks to resolve before shutting down.")
		pendingAcks.Wait()
		m.log.Debug("Pending acks resolved.")
	}()

	for {
		if nextTimedBatchChan == nil {
			if tNext := m.batcher.UntilNext(); tNext > 0 {
				nextTimedBatchChan = time.After(tNext)
			}
		}

		var flushBatch bool
		select {
		case tran, open := <-m.child.TransactionChan():
			if !open {
				// If we're waiting for a timed batch then we will respect it.
				if nextTimedBatchChan != nil {
					select {
					case <-nextTimedBatchChan:
					case <-m.shutSig.SoftStopChan():
					}
				}
				flushBatchFn()
				return
			}

			payload, ackFn := tran.Payload, tran.Ack
			if m.batcher.Strict() {
				// Under strict error handling a message that has already
				// failed a processing step, as within the processors of a
				// child input, cannot be recovered further on. It is rejected
				// here, individually, rather than joining a batch: once batch
				// processors have combined messages a rejection can no longer
				// be attributed to the transactions it came from.
				if rejection := batch.RejectFailedMessages(payload); rejection != nil {
					m.log.Warn("%s", rejection.LogMessage("ahead of input batching"))
					if len(rejection.Forward) == 0 {
						_ = rejection.Ack(closeNowCtx, tran.Ack, nil)
						continue
					}
					payload = rejection.Forward
					ackFn = func(ctx context.Context, werr error) error {
						return rejection.Ack(ctx, tran.Ack, werr)
					}
				}
			}

			trackedTran := transaction.NewTracked(payload, ackFn)
			_ = trackedTran.Message().Iter(func(i int, p *message.Part) error {
				if m.batcher.Add(p) {
					flushBatch = true
				}
				return nil
			})
			pendingTrans = append(pendingTrans, trackedTran)
		case <-nextTimedBatchChan:
			flushBatch = true
			nextTimedBatchChan = nil
		case <-m.shutSig.HardStopChan():
			return
		}

		if flushBatch {
			flushBatchFn()
		}
	}
}

// TriggerStartConsuming kicks off the consumption of data.
func (m *Impl) TriggerStartConsuming() {
	m.startOnce.Do(func() {
		go m.loop()
		m.child.TriggerStartConsuming()
	})
}

// ConnectionTest attempts to establish whether the component is capable of
// creating a connection. This will potentially require and test network
// connectivity, but does not require the component to be initialized.
func (m *Impl) ConnectionTest(ctx context.Context) component.ConnectionTestResults {
	return m.child.ConnectionTest(ctx)
}

// ConnectionStatus returns the current status of the given component
// connection. The result is a slice in order to accommodate higher order
// components that wrap several others.
func (m *Impl) ConnectionStatus() component.ConnectionStatuses {
	return m.child.ConnectionStatus()
}

// TransactionChan returns the channel used for consuming messages from this
// buffer.
func (m *Impl) TransactionChan() <-chan message.Transaction {
	return m.messagesOut
}

// TriggerStopConsuming instructs the input to start shutting down resources
// once all pending messages are delivered and acknowledged. This call does
// not block.
func (m *Impl) TriggerStopConsuming() {
	m.shutSig.TriggerSoftStop()
	m.child.TriggerStopConsuming()
}

// TriggerCloseNow triggers the shut down of this component but should not block
// the calling goroutine.
func (m *Impl) TriggerCloseNow() {
	m.shutSig.TriggerHardStop()
}

// WaitForClose is a blocking call to wait until the component has finished
// shutting down and cleaning up resources.
func (m *Impl) WaitForClose(ctx context.Context) error {
	select {
	case <-m.shutSig.HasStoppedChan():
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}
