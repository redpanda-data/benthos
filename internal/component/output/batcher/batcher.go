// Copyright 2026 Redpanda Data, Inc.

package batcher

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Jeffail/shutdown"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy/batchconfig"
	"github.com/redpanda-data/benthos/v4/internal/bundle"
	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/metrics"
	"github.com/redpanda-data/benthos/v4/internal/component/output"
	"github.com/redpanda-data/benthos/v4/internal/log"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/transaction"
)

// Impl wraps an output with a batching policy.
type Impl struct {
	stats metrics.Type
	log   log.Modular

	child   output.Streamed
	batcher *policy.Batcher

	childWritesInOrder bool
	strict             bool

	messagesIn  <-chan message.Transaction
	messagesOut chan message.Transaction

	startOnce sync.Once
	shutSig   *shutdown.Signaller
}

// OptFunc changes how a batcher behaves.
type OptFunc func(*Impl)

// OptChildWritesInOrder declares that the child writes the batches it is given
// one at a time, in the order it is given them, as an output with a single
// writer does. The batcher then settles the ordering of each message as it
// joins a batch, see the ordering package, as nothing that joins later can be
// written ahead of it.
func OptChildWritesInOrder() OptFunc {
	return func(m *Impl) {
		m.childWritesInOrder = true
	}
}

// NewFromConfig creates a new output preceded by a batching mechanism that
// enforces a given batching policy configuration.
func NewFromConfig(conf batchconfig.Config, child output.Streamed, mgr bundle.NewManagement, opts ...OptFunc) (output.Streamed, error) {
	if !conf.IsNoop() {
		policy, err := policy.New(conf, mgr.IntoPath("batching"))
		if err != nil {
			return nil, fmt.Errorf("failed to construct batch policy: %v", err)
		}
		child = New(policy, child, mgr, opts...)
	}
	return child, nil
}

// New creates a new output preceded by a batching mechanism that enforces a
// given batching policy.
func New(batcher *policy.Batcher, child output.Streamed, mgr bundle.NewManagement, opts ...OptFunc) output.Streamed {
	m := Impl{
		stats:       mgr.Metrics(),
		log:         mgr.Logger(),
		child:       child,
		batcher:     batcher,
		strict:      mgr.Strict(),
		messagesOut: make(chan message.Transaction),
		shutSig:     shutdown.NewSignaller(),
	}
	for _, opt := range opts {
		opt(&m)
	}
	return &m
}

//------------------------------------------------------------------------------

func (m *Impl) loop() {
	closeNowCtx, cnDone := m.shutSig.HardStopCtx(context.Background())
	defer cnDone()

	defer func() {
		close(m.messagesOut)

		m.child.TriggerCloseNow()
		_ = m.child.WaitForClose(context.Background())

		_ = m.batcher.Close(context.Background())

		m.shutSig.TriggerHasStopped()
	}()

	var nextTimedBatchChan <-chan time.Time
	if tNext := m.batcher.UntilNext(); tNext > 0 {
		nextTimedBatchChan = time.After(tNext)
	}

	// resolvePending acknowledges every accumulated transaction with the given
	// result and clears the slice. It is used when a flush does not yield a
	// batch to send onwards, so that those transactions are resolved
	// immediately rather than lingering and inheriting a future batch's result.
	resolvePending := func(pendingTrans []*transaction.Tracked, ackErr error) {
		if len(pendingTrans) == 0 {
			return
		}
		closeLeisureCtx, done := m.shutSig.SoftStopCtx(context.Background())
		defer done()
		for _, t := range pendingTrans {
			if err := t.Ack(closeLeisureCtx, ackErr); err != nil {
				return
			}
		}
	}

	mRejected := m.stats.GetCounter("output_rejected")

	// rejectFailed applies strict error handling to a transaction before it
	// joins the batch. Messages that have already failed a processing step are
	// rejected (nacked) here, individually, rather than being buffered: once
	// messages have been combined by the batch processors a rejection further
	// downstream can no longer be attributed to the transactions it came from,
	// which would cause messages that were written to be delivered again.
	//
	// Returns the messages to buffer along with the acknowledgement to resolve
	// them with, or false when nothing remains to be buffered.
	rejectFailed := func(tran message.Transaction) (message.Batch, func(context.Context, error) error, bool) {
		rejection := batch.RejectFailedMessages(tran.Payload)
		if rejection == nil {
			return tran.Payload, tran.Ack, true
		}
		mRejected.Incr(int64(rejection.Rejected))
		m.log.Warn("%s", rejection.LogMessage("ahead of output batching"))

		if m.childWritesInOrder {
			// A rejected message will not be written as part of this
			// delivery, so nothing behind it needs to be held back for it.
			for _, p := range tran.Payload {
				if p.ErrorGet() != nil {
					message.OrderingSettled(p)
				}
			}
		}

		if len(rejection.Forward) == 0 {
			closeLeisureCtx, done := m.shutSig.SoftStopCtx(context.Background())
			defer done()
			_ = rejection.Ack(closeLeisureCtx, tran.Ack, nil)
			return nil, nil, false
		}
		return rejection.Forward, func(ctx context.Context, werr error) error {
			return rejection.Ack(ctx, tran.Ack, werr)
		}, true
	}

	var pendingTrans []*transaction.Tracked
	for !m.shutSig.IsSoftStopSignalled() {
		if nextTimedBatchChan == nil {
			if tNext := m.batcher.UntilNext(); tNext > 0 {
				nextTimedBatchChan = time.After(tNext)
			}
		}

		var flushBatch bool
		select {
		case tran, open := <-m.messagesIn:
			if !open {
				if flushBatch = m.batcher.Count() > 0; !flushBatch {
					return
				}

				// If we're waiting for a timed batch then we will respect it.
				if nextTimedBatchChan != nil {
					select {
					case <-nextTimedBatchChan:
					case <-m.shutSig.SoftStopChan():
					}
				}
			} else {
				payload, ackFn := tran.Payload, tran.Ack
				if m.strict {
					var remaining bool
					if payload, ackFn, remaining = rejectFailed(tran); !remaining {
						continue
					}
				}
				trackedTran := transaction.NewTracked(payload, ackFn)
				_ = trackedTran.Message().Iter(func(i int, p *message.Part) error {
					if m.batcher.Add(p) {
						flushBatch = true
					}
					if m.childWritesInOrder {
						message.OrderingSettled(p)
					}
					return nil
				})
				pendingTrans = append(pendingTrans, trackedTran)
			}
		case <-nextTimedBatchChan:
			flushBatch = true
			nextTimedBatchChan = nil
		case <-m.shutSig.SoftStopChan():
			flushBatch = true
		}

		if !flushBatch {
			continue
		}

		sendMsg, err := m.batcher.Flush(closeNowCtx)
		// Every flush resets the policy's period (Flush sets lastBatch), so disarm the
		// timer and let the top of the loop re-arm it from the new lastBatch. Without this a
		// count-triggered flush leaves the old deadline armed, and it fires early to flush a
		// partial batch that no batch_created mechanism counts.
		nextTimedBatchChan = nil
		if err != nil {
			// The batching processors failed and the batch has been dropped.
			// Nack the accumulated transactions so the input can retry them,
			// rather than letting them be acked by a later, unrelated batch.
			resolvePending(pendingTrans, err)
			pendingTrans = nil
			continue
		}
		if sendMsg == nil {
			// The flush produced no batch, either because the policy was empty
			// or because the batching processors intentionally filtered every
			// message away. Either way the data was successfully consumed, so
			// ack the accumulated transactions.
			resolvePending(pendingTrans, nil)
			pendingTrans = nil
			continue
		}
		if m.strict {
			// A message can also fail within the batch processors. When they
			// have combined or removed messages as well, nothing is written and
			// the whole batch is rejected, see UnattributableFailure.
			if err := transaction.UnattributableFailure(sendMsg, pendingTrans); err != nil {
				m.log.Error("Batch processors resulted in failed messages, the batch has been dropped: %v\n", err)
				for _, p := range sendMsg {
					if p.ErrorGet() != nil {
						mRejected.Incr(1)
					}
				}
				resolvePending(pendingTrans, err)
				pendingTrans = nil
				continue
			}
		}

		resChan := make(chan error)
		select {
		case m.messagesOut <- message.NewTransaction(sendMsg, resChan):
		case <-m.shutSig.SoftStopChan():
			return
		}

		go func(rChan chan error, upstreamTrans []*transaction.Tracked) {
			select {
			case <-m.shutSig.SoftStopChan():
				return
			case res, open := <-rChan:
				if !open {
					return
				}
				closeLeisureCtx, done := m.shutSig.SoftStopCtx(context.Background())
				for _, t := range upstreamTrans {
					if err := t.Ack(closeLeisureCtx, res); err != nil {
						done()
						return
					}
				}
				done()
			}
		}(resChan, pendingTrans)
		pendingTrans = nil
	}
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

// Consume assigns a messages channel for the output to read.
func (m *Impl) Consume(msgs <-chan message.Transaction) error {
	if m.messagesIn != nil {
		return component.ErrAlreadyStarted
	}
	if err := m.child.Consume(m.messagesOut); err != nil {
		return err
	}
	m.messagesIn = msgs
	return nil
}

// TriggerStartConsuming initiates async connection and consumption.
func (m *Impl) TriggerStartConsuming() {
	m.startOnce.Do(func() {
		go m.loop()
		m.child.TriggerStartConsuming()
	})
}

// TriggerCloseNow shuts down the Batcher and stops processing messages.
func (m *Impl) TriggerCloseNow() {
	m.shutSig.TriggerHardStop()
}

// WaitForClose blocks until the Batcher output has closed down.
func (m *Impl) WaitForClose(ctx context.Context) error {
	select {
	case <-m.shutSig.HasStoppedChan():
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}
