// Copyright 2026 Redpanda Data, Inc.

package processor

import (
	"context"
	"time"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/bloblang/query"
	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/component/metrics"
	"github.com/redpanda-data/benthos/v4/internal/log"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/tracing"
)

// AutoObserved is a simpler processor interface to implement than V1 as it is
// not required to emit observability information within the implementation
// itself.
type AutoObserved interface {
	// Process a message into one or more resulting messages, or return an error
	// if one occurred during processing, in which case the message will
	// continue unchanged except for having that error now affiliated with it.
	//
	// If zero messages are returned and the error is nil then the message is
	// filtered.
	Process(ctx context.Context, p *message.Part) ([]*message.Part, error)

	// Close the component, blocks until either the underlying resources are
	// cleaned up or the context is cancelled. Returns an error if the context
	// is cancelled.
	Close(ctx context.Context) error
}

// AutoObservedBatched is a simpler processor interface to implement than V1 as
// it is not required to emit observability information within the
// implementation itself.
type AutoObservedBatched interface {
	// Process a batch of messages into one or more resulting batches, or return
	// an error if one occurred during processing, in which case all messages
	// will continue unchanged except for having that error now affiliated with
	// them.
	//
	// In order to associate individual messages with an error please use
	// ctx.OnError instead of msg.ErrorSet. They are similar, but using
	// ctx.OnError ensures observability data is updated as well as the message
	// being affiliated with the error.
	//
	// If zero message batches are returned and the error is nil then all
	// messages are filtered.
	ProcessBatch(ctx *BatchProcContext, b message.Batch) ([]message.Batch, error)

	// Close the component, blocks until either the underlying resources are
	// cleaned up or the context is cancelled. Returns an error if the context
	// is cancelled.
	Close(ctx context.Context) error
}

//------------------------------------------------------------------------------

// Implements V1.
type v2ToV1Processor struct {
	typeStr string
	p       AutoObserved
	mgr     component.Observability

	mReceived      metrics.StatCounter
	mBatchReceived metrics.StatCounter
	mSent          metrics.StatCounter
	mBatchSent     metrics.StatCounter
	mError         metrics.StatCounter
	mLatency       metrics.StatTimer
}

// NewAutoObservedProcessor wraps an AutoObserved processor with an
// implementation of V1 which handles observability information.
func NewAutoObservedProcessor(typeStr string, p AutoObserved, mgr component.Observability) V1 {
	return &v2ToV1Processor{
		typeStr: typeStr, p: p, mgr: mgr,

		mReceived:      mgr.Metrics().GetCounter("processor_received"),
		mBatchReceived: mgr.Metrics().GetCounter("processor_batch_received"),
		mSent:          mgr.Metrics().GetCounter("processor_sent"),
		mBatchSent:     mgr.Metrics().GetCounter("processor_batch_sent"),
		mError:         mgr.Metrics().GetCounter("processor_error"),
		mLatency:       mgr.Metrics().GetTimer("processor_latency_ns"),
	}
}

func (a *v2ToV1Processor) ProcessBatch(ctx context.Context, msg message.Batch) ([]message.Batch, error) {
	a.mReceived.Incr(int64(msg.Len()))
	a.mBatchReceived.Incr(1)

	tStarted := time.Now()

	newParts := make([]*message.Part, 0, msg.Len())
	_ = msg.Iter(func(i int, part *message.Part) error {
		origCtx := message.GetContext(part) // save original context before adding span
		part, span := tracing.WithChildSpan(a.mgr.Tracer(), a.typeStr, part)

		nextParts, err := a.p.Process(ctx, part)
		if err != nil {
			a.mError.Incr(1)
			a.mgr.Logger().Debug("Processor failed: %v", err)
			MarkErr(part, span, err)
			nextParts = append(nextParts, part)
		}

		span.Finish()
		// Restore original context to output parts so they don't inherit this
		// processor's span.
		for j, p := range nextParts {
			nextParts[j] = message.WithContext(restoredContext(origCtx, message.GetContext(p), len(nextParts) > 1), p)
		}
		if len(nextParts) > 0 {
			newParts = append(newParts, nextParts...)
		}
		return nil
	})

	a.mLatency.Timing(time.Since(tStarted).Nanoseconds())
	if len(newParts) == 0 {
		return nil, nil
	}

	a.mSent.Incr(int64(len(newParts)))
	a.mBatchSent.Incr(1)
	return []message.Batch{newParts}, nil
}

func (a *v2ToV1Processor) Close(ctx context.Context) error {
	return a.p.Close(ctx)
}

//------------------------------------------------------------------------------

// TestBatchProcContext creates a context for batch processors. It's safe to
// provide nil spans and parts functions for testing purposes.
func TestBatchProcContext(ctx context.Context, spans []*tracing.Span, parts []*message.Part) *BatchProcContext {
	return &BatchProcContext{
		ctx:   ctx,
		spans: spans,
		parts: parts,
	}
}

// BatchProcContext provides methods for triggering observability updates and
// accessing processor specific spans.
type BatchProcContext struct {
	ctx   context.Context
	name  string
	label string
	path  []string
	spans []*tracing.Span
	parts []*message.Part

	mError metrics.StatCounter
	logger log.Modular
}

// Context returns the underlying processor context.Context.
func (b *BatchProcContext) Context() context.Context {
	return b.ctx
}

// Span returns a span created specifically for the invocation of the processor.
// This can be used in order to add context to what the processor did.
func (b *BatchProcContext) Span(index int) *tracing.Span {
	if len(b.spans) <= index {
		return nil
	}
	return b.spans[index]
}

// OnError should be called when an individual message has encountered an error,
// this should be used instead of .ErrorSet() as it includes observability
// updates.
//
// This method can be called with index -1 in order to set generalised
// observability information without marking specific message errors.
func (b *BatchProcContext) OnError(err error, index int, p *message.Part) {
	if b.mError != nil {
		b.mError.Incr(1)
	}
	if b.logger != nil {
		b.logger.Debug("Processor failed: %v", err)
	}

	var span *tracing.Span
	if len(b.spans) > index && index >= 0 {
		span = b.spans[index]
	}
	if p == nil && len(b.parts) > index && index >= 0 {
		p = b.parts[index]
	}

	if err != nil {
		err = &query.ComponentError{
			Err:   err,
			Name:  b.name,
			Label: b.label,
			Path:  b.path,
		}
	}
	MarkErr(p, span, err)
}

// Implements types.Processor.
type v2BatchedToV1Processor struct {
	typeStr string
	p       AutoObservedBatched
	mgr     component.Observability

	mReceived      metrics.StatCounter
	mBatchReceived metrics.StatCounter
	mSent          metrics.StatCounter
	mBatchSent     metrics.StatCounter
	mError         metrics.StatCounter
	mLatency       metrics.StatTimer
}

// NewAutoObservedBatchedProcessor wraps an AutoObservedBatched processor with an
// implementation of V1 which handles observability information.
func NewAutoObservedBatchedProcessor(typeStr string, p AutoObservedBatched, mgr component.Observability) V1 {
	return &v2BatchedToV1Processor{
		typeStr: typeStr, p: p, mgr: mgr,

		mReceived:      mgr.Metrics().GetCounter("processor_received"),
		mBatchReceived: mgr.Metrics().GetCounter("processor_batch_received"),
		mSent:          mgr.Metrics().GetCounter("processor_sent"),
		mBatchSent:     mgr.Metrics().GetCounter("processor_batch_sent"),
		mError:         mgr.Metrics().GetCounter("processor_error"),
		mLatency:       mgr.Metrics().GetTimer("processor_latency_ns"),
	}
}

func (a *v2BatchedToV1Processor) ProcessBatch(ctx context.Context, msg message.Batch) ([]message.Batch, error) {
	a.mReceived.Incr(int64(msg.Len()))
	a.mBatchReceived.Incr(1)

	// Each message is given a context that carries a span for this processor
	// and remembers the context the message arrived with, so that the latter
	// can be restored to whichever messages the processor derives from it.
	tStarted := time.Now()
	spans := make([]*tracing.Span, msg.Len())
	sources := make([]sourceContext, msg.Len())
	tracedMsg := make(message.Batch, msg.Len())
	for i, p := range msg {
		if p == nil {
			// An empty slot is given to the processor as an empty message.
			p = message.NewPart(nil)
		}
		spans[i] = tracing.ChildSpan(a.mgr.Tracer(), a.typeStr, p)
		sources[i] = sourceContext{Context: spans[i].Context(), original: message.GetContext(p), first: &sources[0]}
		tracedMsg[i] = message.WithContext(&sources[i], p)
	}
	msg = tracedMsg

	outputBatches, err := a.p.ProcessBatch(&BatchProcContext{
		ctx:    ctx,
		name:   a.typeStr,
		label:  a.mgr.Label(),
		path:   a.mgr.Path(),
		spans:  spans,
		parts:  msg,
		mError: a.mError,
		logger: a.mgr.Logger(),
	}, msg)
	if err != nil {
		a.mError.Incr(int64(msg.Len()))
		a.mgr.Logger().Debug("Processor failed: %v", err)
		_ = msg.Iter(func(i int, p *message.Part) error {
			MarkErr(p, spans[i], err)
			return nil
		})
		outputBatches = append(outputBatches, msg)
	}

	for _, s := range spans {
		s.Finish()
	}

	a.mLatency.Timing(time.Since(tStarted).Nanoseconds())
	if len(outputBatches) == 0 {
		return nil, nil
	}

	restoreSourceContexts(sources, outputBatches)

	for _, m := range outputBatches {
		a.mSent.Incr(int64(m.Len()))
	}
	a.mBatchSent.Incr(int64(len(outputBatches)))
	return outputBatches, nil
}

// sourceContext is the context given to a message for the duration of a
// batched processor. It wraps the context that carries the span of the
// processor, and records the context the message arrived with.
type sourceContext struct {
	context.Context
	original context.Context
	// first is the first entry of the slice this entry belongs to, which
	// identifies the processor invocation that created it.
	first *sourceContext
	// returned is the number of messages the processor returned that were
	// derived from this one, and adopted is the number it returned that have
	// no source of their own and were given this one.
	returned int
	adopted  int
}

type sourceContextKey struct{}

func (c *sourceContext) Value(key any) any {
	if _, ok := key.(sourceContextKey); ok {
		return c
	}
	return c.Context.Value(key)
}

// restoredContext returns the context a message is given once a processor has
// returned it: the context its source arrived with, so that later components
// do not inherit the span of the processor.
//
// The number of messages that were combined into the message is the one value
// carried over from the context the processor returned, as it is set by
// processors and read by outputs. A message that is one of several made from
// a single source no longer stands for the messages that were combined into
// that source.
func restoredContext(original, returned context.Context, expanded bool) context.Context {
	had := batch.CtxCollapsedCount(original)
	// A context that records no count, as that of a newly made message, says
	// nothing about how many messages its source stood for.
	has := had
	if returned != nil {
		if v, ok := batch.CtxCollapsedCountIfSet(returned); ok {
			has = v
		}
	}
	if expanded && has == had {
		has = 1
	}
	if has == had {
		return original
	}
	return batch.CtxWithCollapsedCount(original, has-had+1)
}

// restoreSourceContexts removes the span of a batched processor from the
// messages it returned, by giving each one back the context of the message it
// was derived from, wherever it now sits in the batches. That keeps what the
// context carries (such as the means of attributing a failure to a source
// message) with the right message when the processor has removed, reordered
// or regrouped messages.
//
// A message with nothing to identify its source, which includes one held back
// from an earlier invocation, takes the context at its own position, counted
// across the batches returned, provided no other message was derived from the
// message that was there. Otherwise it takes the context of the first message,
// so that it remains attributable to the batch.
//
// Batches are copied when there is more than one, as they can share messages.
func restoreSourceContexts(sources []sourceContext, batches []message.Batch) {
	if len(sources) == 0 {
		return
	}

	// sourceOf returns the entry of this invocation that a message was derived
	// from.
	sourceOf := func(ctx context.Context) *sourceContext {
		if ctx == nil {
			return nil
		}
		src, ok := ctx.(*sourceContext)
		if !ok {
			src, _ = ctx.Value(sourceContextKey{}).(*sourceContext)
		}
		if src == nil || src.first != &sources[0] {
			return nil
		}
		return src
	}

	// Count how many messages each source is behind, and the messages that
	// have no source.
	unlinked := 0
	for _, b := range batches {
		for _, p := range b {
			if p == nil {
				continue
			}
			if src := sourceOf(message.GetContext(p)); src != nil {
				src.returned++
			} else {
				unlinked++
			}
		}
	}

	var fallback *sourceContext
	for i := range sources {
		if sources[i].original != nil {
			fallback = &sources[i]
			break
		}
	}

	// adopter returns the source that a message with none is given.
	adopter := func(position int) *sourceContext {
		if position < len(sources) && sources[position].original != nil && sources[position].returned == 0 {
			return &sources[position]
		}
		return fallback
	}
	if unlinked > 0 {
		position := 0
		for _, b := range batches {
			for _, p := range b {
				position++
				if p == nil || sourceOf(message.GetContext(p)) != nil {
					continue
				}
				if src := adopter(position - 1); src != nil {
					src.adopted++
				}
			}
		}
	}

	position := 0
	for n, b := range batches {
		restored := b
		if len(batches) > 1 {
			restored = make(message.Batch, len(b))
		}
		for i, p := range b {
			position++
			if p == nil {
				continue
			}
			ctx := message.GetContext(p)
			src := sourceOf(ctx)
			if src != nil && src.returned == 1 && ctx == context.Context(src) {
				// The common case: nothing to carry over.
				restored[i] = message.WithContext(src.original, p)
				continue
			}
			// A message given a source does not make the one derived from
			// that source count as expanded.
			var expanded bool
			if src != nil {
				expanded = src.returned > 1
			} else if src = adopter(position - 1); src != nil {
				expanded = src.returned+src.adopted > 1
			} else {
				restored[i] = p
				continue
			}
			restored[i] = message.WithContext(restoredContext(src.original, ctx, expanded), p)
		}
		batches[n] = restored
	}
}

func (a *v2BatchedToV1Processor) Close(ctx context.Context) error {
	return a.p.Close(ctx)
}
