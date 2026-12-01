// Copyright 2026 Redpanda Data, Inc.

package processor

import (
	"context"

	"github.com/redpanda-data/benthos/v4/internal/message"
)

type strictCtxKey struct{}

// WithStrict returns a child context that signals strict error handling to
// ExecuteAll: a message that has failed a processing step skips the remaining
// processors in the chain (rather than continuing through them with the error
// flag set). This applies to each message individually, including within a
// batch of several. The signal propagates to all nested ExecuteAll calls.
func WithStrict(ctx context.Context) context.Context {
	return context.WithValue(ctx, strictCtxKey{}, true)
}

// IsStrict returns true if the context carries the strict error handling signal.
func IsStrict(ctx context.Context) bool {
	v, _ := ctx.Value(strictCtxKey{}).(bool)
	return v
}

// ExecuteAll attempts to execute a slice of processors to a message. Returns
// N resulting messages or a response. The response may indicate either a NoAck
// in the event of the message being buffered or an unrecoverable error.
//
// When the context carries the strict error handling signal (see WithStrict) a
// message that has failed a processing step skips the remaining processors.
// This is decided for each message individually, see ExecuteAllSkippingFailed.
func ExecuteAll(ctx context.Context, procs []V1, msgs ...message.Batch) ([]message.Batch, error) {
	if IsStrict(ctx) {
		return ExecuteAllSkippingFailed(ctx, procs, msgs...)
	}

	resultMsgs := make([]message.Batch, len(msgs))
	copy(resultMsgs, msgs)

	for i := 0; len(resultMsgs) > 0 && i < len(procs); i++ {
		var nextResultMsgs []message.Batch
		for _, m := range resultMsgs {
			rMsgs, err := procs[i].ProcessBatch(ctx, m)
			if err != nil {
				// We immediately return if a processor hits an unrecoverable
				// error on a message.
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			nextResultMsgs = append(nextResultMsgs, rMsgs...)
		}
		resultMsgs = nextResultMsgs
	}

	return resultMsgs, nil
}

// ExecuteAllSkippingFailed attempts to execute a slice of processors to
// messages, where a message that has failed a processing step is prevented
// from being sent to subsequent processors. Unlike ExecuteTryAll the failure
// state is evaluated for each message of a batch rather than for the batch as
// a whole.
//
// Before each processor a batch is partitioned: the processor is given only
// the messages that have not failed, and the failed messages are carried
// through untouched. A processor that operates across a batch (archiving,
// grouping, windowed mappings) therefore sees only the messages that have not
// failed.
//
// The failed messages are then placed back among the results of the processor
// without adding a batch, see ExecuteOnParts. When the processor returns one
// message for each message it was given, each failed message keeps its place
// relative to the others, which preserves the batch for components that
// correlate messages by position.
func ExecuteAllSkippingFailed(ctx context.Context, procs []V1, msgs ...message.Batch) ([]message.Batch, error) {
	resultMsgs := make([]message.Batch, len(msgs))
	copy(resultMsgs, msgs)

	for i := 0; len(resultMsgs) > 0 && i < len(procs); i++ {
		var nextResultMsgs []message.Batch
		for _, m := range resultMsgs {
			rMsgs, err := ExecuteOnParts(m, partIsHealthy, func(healthy message.Batch) ([]message.Batch, error) {
				return procs[i].ProcessBatch(ctx, healthy)
			})
			if err != nil {
				// We immediately return if a processor hits an unrecoverable
				// error on a message.
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			nextResultMsgs = append(nextResultMsgs, rMsgs...)
		}
		resultMsgs = nextResultMsgs
	}

	return resultMsgs, nil
}

func partIsHealthy(p *message.Part) bool {
	return p == nil || p.ErrorGet() == nil
}

// ExecuteOnParts calls fn with the messages of a batch that are selected, in
// their original order, and combines the result with the messages that were
// not selected, which are left untouched.
//
// The selection is made before fn is called. When every message is selected
// (which includes an empty batch) fn is given the batch as is, and when none
// are selected fn is not called.
//
// The unselected messages are placed within the batches that fn returns, so
// that the number of batches is that of fn:
//
//   - When fn returns as many messages as it was given, across one or more
//     batches, each unselected message is placed so that the messages keep
//     their original order when the batches are read one after another. An
//     unselected message joins the batch of the message that precedes it.
//   - Otherwise the unselected messages are added to the end of the last batch
//     that fn returns.
//   - When fn returns no messages the unselected messages are returned as a
//     batch of their own.
func ExecuteOnParts(b message.Batch, selected func(*message.Part) bool, fn func(message.Batch) ([]message.Batch, error)) ([]message.Batch, error) {
	nSelected := 0
	for _, p := range b {
		if selected(p) {
			nSelected++
		}
	}
	if nSelected == len(b) {
		return fn(b)
	}
	if nSelected == 0 {
		return []message.Batch{b}, nil
	}

	// The selection is recorded up front as fn is allowed to change the state
	// of the messages it is given.
	isSelected := make([]bool, len(b))
	selectedBatch := make(message.Batch, 0, nSelected)
	for i, p := range b {
		if selected(p) {
			isSelected[i] = true
			selectedBatch = append(selectedBatch, p)
		}
	}

	results, err := fn(selectedBatch)
	if err != nil {
		return nil, err
	}

	nResults, lastNonEmpty := 0, -1
	for i, r := range results {
		nResults += len(r)
		if len(r) > 0 {
			lastNonEmpty = i
		}
	}

	if nResults == 0 {
		rest := make(message.Batch, 0, len(b)-nSelected)
		for i, p := range b {
			if !isSelected[i] {
				rest = append(rest, p)
			}
		}
		return []message.Batch{rest}, nil
	}

	// The batches of fn are copied rather than added to in place, as fn may
	// have retained them.
	merged := make([]message.Batch, len(results))

	if nResults != nSelected {
		copy(merged, results)
		last := make(message.Batch, 0, len(results[lastNonEmpty])+len(b)-nSelected)
		last = append(last, results[lastNonEmpty]...)
		for i, p := range b {
			if !isSelected[i] {
				last = append(last, p)
			}
		}
		merged[lastNonEmpty] = last
		return merged, nil
	}

	// One message was returned for each selected message. Walk the original
	// batch and take the next result for each selected message, leaving each
	// unselected message in the batch of the result that precedes it.
	batchIndex, partIndex := 0, 0
	for len(results[batchIndex]) == 0 {
		batchIndex++
	}
	current := batchIndex
	if len(results) == 1 {
		merged[0] = make(message.Batch, 0, len(b))
	}
	for i, p := range b {
		if !isSelected[i] {
			merged[current] = append(merged[current], p)
			continue
		}
		for partIndex >= len(results[batchIndex]) {
			batchIndex++
			partIndex = 0
		}
		current = batchIndex
		merged[current] = append(merged[current], results[batchIndex][partIndex])
		partIndex++
	}
	return merged, nil
}

// ExecuteTryAll attempts to execute a slice of processors to messages, if a
// message has failed a processing step it is prevented from being sent to
// subsequent processors. Returns N resulting messages or a response. The
// response may indicate either a NoAck in the event of the message being
// buffered or an unrecoverable error.
//
// The failure state of a batch is taken from its first message, and so callers
// are expected to provide batches of a single message. When the context
// carries the strict error handling signal (see WithStrict) the failure state
// is instead evaluated for each message, see ExecuteAllSkippingFailed.
func ExecuteTryAll(ctx context.Context, procs []V1, msgs ...message.Batch) ([]message.Batch, error) {
	if IsStrict(ctx) {
		return ExecuteAllSkippingFailed(ctx, procs, msgs...)
	}

	resultMsgs := make([]message.Batch, len(msgs))
	copy(resultMsgs, msgs)

	for i := 0; len(resultMsgs) > 0 && i < len(procs); i++ {
		var nextResultMsgs []message.Batch
		for _, m := range resultMsgs {
			// Skip messages that failed a prior stage.
			if m.Get(0).ErrorGet() != nil {
				nextResultMsgs = append(nextResultMsgs, m)
				continue
			}
			rMsgs, err := procs[i].ProcessBatch(ctx, m)
			if err != nil {
				// We immediately return if a processor hits an unrecoverable
				// error on a message.
				return nil, err
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			nextResultMsgs = append(nextResultMsgs, rMsgs...)
		}
		resultMsgs = nextResultMsgs
	}

	return resultMsgs, nil
}

type catchMessage struct {
	batches []message.Batch
	caught  bool
}

// ExecuteCatchAll attempts to execute a slice of processors to only messages
// that have failed a processing step. Returns N resulting messages or a
// response.
func ExecuteCatchAll(ctx context.Context, procs []V1, msgs ...message.Batch) ([]message.Batch, error) {
	// Preserves the original order of messages before entering the catch block.
	// Only processors that have failed a previous stage are "caught", and will
	// remain caught until all catch processors are executed.
	catchBatches := make([]catchMessage, len(msgs))
	for i, m := range msgs {
		catchBatches[i] = catchMessage{
			batches: []message.Batch{m},
			caught:  m.Get(0).ErrorGet() != nil,
		}
	}

	for i := range procs {
		for j := range catchBatches {
			if !catchBatches[j].caught || len(catchBatches[j].batches) == 0 {
				continue
			}

			var nextResultBatches []message.Batch
			for _, m := range catchBatches[j].batches {
				rMsgs, resultRes := procs[i].ProcessBatch(ctx, m)
				if resultRes != nil {
					// We immediately return if a processor hits an unrecoverable
					// error on a message.
					return nil, resultRes
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				nextResultBatches = append(nextResultBatches, rMsgs...)
			}
			catchBatches[j].batches = nextResultBatches
		}
	}

	var resultBatches []message.Batch
	for _, b := range catchBatches {
		resultBatches = append(resultBatches, b.batches...)
	}
	return resultBatches, nil
}
