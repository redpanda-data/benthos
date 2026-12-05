// Copyright 2026 Redpanda Data, Inc.

package pipeline

import (
	"context"
	"errors"
	"sync"

	"github.com/Jeffail/shutdown"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

// Processor is a pipeline that supports both Consumer and Producer interfaces.
// The processor will read from a source, perform some processing, and then
// either propagate a new message or drop it.
type Processor struct {
	noCloseProcs  bool
	strict        bool
	msgProcessors []processor.V1

	messagesOut chan message.Transaction
	responsesIn chan error

	messagesIn <-chan message.Transaction

	shutSig *shutdown.Signaller
}

// NewProcessor returns a new message processing pipeline. When strict is true
// the pipeline applies strict error handling: a message that fails a processor
// skips the remaining processors and is rejected at the output.
func NewProcessor(strict bool, msgProcessors ...processor.V1) *Processor {
	return &Processor{
		strict:        strict,
		msgProcessors: msgProcessors,
		messagesOut:   make(chan message.Transaction),
		responsesIn:   make(chan error),
		shutSig:       shutdown.NewSignaller(),
	}
}

//------------------------------------------------------------------------------

// loop is the processing loop of this pipeline.
func (p *Processor) loop() {
	closeNowCtx, cnDone := p.shutSig.HardStopCtx(context.Background())
	defer cnDone()

	if p.strict {
		closeNowCtx = processor.WithStrict(closeNowCtx)
	}

	defer func() {
		if !p.noCloseProcs {
			for _, c := range p.msgProcessors {
				if err := c.Close(closeNowCtx); err != nil {
					break
				}
			}
		}

		close(p.messagesOut)
		p.shutSig.TriggerHasStopped()
	}()

	var open bool
	for !p.shutSig.IsSoftStopSignalled() {
		var tran message.Transaction
		select {
		case tran, open = <-p.messagesIn:
			if !open {
				return
			}
		case <-p.shutSig.HardStopChan():
			return
		}

		sorter, sortBatch := message.NewSortGroup(tran.Payload)

		resultBatches, err := processor.ExecuteAll(closeNowCtx, p.msgProcessors, sortBatch)
		if len(resultBatches) == 0 || err != nil {
			if _ = tran.Ack(closeNowCtx, err); closeNowCtx.Err() != nil {
				return
			}
			continue
		}

		if len(resultBatches) == 1 {
			select {
			case p.messagesOut <- message.NewTransactionFunc(resultBatches[0], tran.Ack):
			case <-p.shutSig.HardStopChan():
				return
			}
			continue
		}

		var (
			errMut     sync.Mutex
			batchErr   *batch.Error
			generalErr error
			batchWG    sync.WaitGroup
		)

		for _, b := range resultBatches {
			var wgOnce sync.Once
			batchWG.Add(1)
			tmpBatch := b.ShallowCopy()

			select {
			case p.messagesOut <- message.NewTransactionFunc(tmpBatch, func(ctx context.Context, err error) error {
				if err != nil {
					errMut.Lock()
					defer errMut.Unlock()

					if batchErr == nil {
						batchErr = batch.NewError(sortBatch, err)
					}

					// An error that identifies which messages of the batch
					// failed is applied to those messages alone. A message that
					// it does not account for is treated as failed.
					//
					// A source message can be behind several messages of the
					// batch when a processor has expanded it, so it is only
					// accounted for when the error covers each of them.
					var accounted map[int]int
					var partialErr *batch.Error
					if errors.As(err, &partialErr) && partialErr.IndexedErrors() > 0 {
						accounted = map[int]int{}
						attributed := false
						partialErr.WalkPartsBySource(sorter, sortBatch, func(i int, _ *message.Part, perr error) bool {
							accounted[i]++
							if perr != nil {
								attributed = true
								batchErr.Failed(i, perr)
							}
							return true
						})
						if !attributed {
							// None of the failures could be traced to a
							// message of this batch, so every message of it
							// is treated as failed.
							accounted = nil
						}
					}

					expanded := map[int]int{}
					for _, m := range tmpBatch {
						if bIndex := sorter.GetIndex(m); bIndex >= 0 {
							expanded[bIndex]++
						} else {
							// We are unable to link this message with an origin
							// and therefore we must provide a general
							// batch-wide error instead. An error that
							// identifies individual messages is reduced to its
							// cause, as it would otherwise limit the failure to
							// the messages it names.
							generalErr = err
							if partialErr != nil {
								generalErr = errors.Unwrap(partialErr)
							}
						}
					}
					// A message that is not accounted for is failed with the
					// cause of the error, as the error itself would limit the
					// failure to the messages it names.
					cause := err
					if partialErr != nil {
						if c := errors.Unwrap(partialErr); c != nil {
							cause = c
						}
					}
					for bIndex, n := range expanded {
						if accounted[bIndex] < n {
							batchErr.Failed(bIndex, cause)
						}
					}
				}

				wgOnce.Do(func() {
					batchWG.Done()
				})
				return nil
			}):
			case <-p.shutSig.HardStopChan():
				return
			}
		}

		batchWG.Wait()

		if generalErr != nil {
			_ = tran.Ack(closeNowCtx, generalErr)
		} else if batchErr != nil {
			_ = tran.Ack(closeNowCtx, batchErr)
		} else {
			_ = tran.Ack(closeNowCtx, nil)
		}
	}
}

//------------------------------------------------------------------------------

// Consume assigns a messages channel for the pipeline to read.
func (p *Processor) Consume(msgs <-chan message.Transaction) error {
	if p.messagesIn != nil {
		return component.ErrAlreadyStarted
	}
	p.messagesIn = msgs
	go p.loop()
	return nil
}

// TransactionChan returns the channel used for consuming messages from this
// pipeline.
func (p *Processor) TransactionChan() <-chan message.Transaction {
	return p.messagesOut
}

// TriggerCloseNow signals that the processor pipeline should close immediately.
func (p *Processor) TriggerCloseNow() {
	p.shutSig.TriggerHardStop()
}

// WaitForClose blocks until the component has closed down or the context is
// cancelled. Closing occurs either when the input transaction channel is closed
// and messages are flushed (and acked), or when CloseNowAsync is called.
func (p *Processor) WaitForClose(ctx context.Context) error {
	select {
	case <-p.shutSig.HasStoppedChan():
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}
