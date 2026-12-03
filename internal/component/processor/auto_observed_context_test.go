// Copyright 2026 Redpanda Data, Inc.

package processor

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/component"
	"github.com/redpanda-data/benthos/v4/internal/message"
	"github.com/redpanda-data/benthos/v4/internal/tracing/tracingtest"
)

// These tests cover what a batched processor's messages carry in their
// context once it has returned. A message must keep the context of the
// message it was derived from, as that is how a later failure is attributed
// to its source.

type batchFuncProcessor struct {
	fn func(message.Batch) []message.Batch
}

func (p batchFuncProcessor) ProcessBatch(_ *BatchProcContext, b message.Batch) ([]message.Batch, error) {
	return p.fn(b), nil
}

func (batchFuncProcessor) Close(context.Context) error { return nil }

func newBatchFuncProcessor(obs component.Observability, fn func(message.Batch) []message.Batch) V1 {
	return NewAutoObservedBatchedProcessor("test", batchFuncProcessor{fn: fn}, obs)
}

func sourceBatch(contents ...string) (*message.SortGroup, message.Batch) {
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = message.NewPart([]byte(c))
	}
	return message.NewSortGroup(b)
}

// sourceIndexes returns, for each message of each batch, its content and the
// index of the source message its context identifies.
func sourceIndexes(group *message.SortGroup, batches []message.Batch) [][]string {
	out := make([][]string, len(batches))
	for i, b := range batches {
		for _, p := range b {
			index := "none"
			if i := group.GetIndex(p); i >= 0 {
				index = string(rune('0' + i))
			}
			out[i] = append(out[i], string(p.AsBytes())+"="+index)
		}
	}
	return out
}

func derivedPart(p *message.Part, content string) *message.Part {
	np := p.ShallowCopy()
	np.SetBytes([]byte(content))
	return np
}

func TestBatchedProcessorContextFollowsSource(t *testing.T) {
	tests := []struct {
		name   string
		fn     func(message.Batch) []message.Batch
		expect [][]string
	}{
		{
			name:   "unchanged",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{b} },
			expect: [][]string{{"a=0", "b=1", "c=2", "d=3"}},
		},
		{
			name:   "first removed",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{b[1:]} },
			expect: [][]string{{"b=1", "c=2", "d=3"}},
		},
		{
			name:   "middle removed",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{{b[0], b[2], b[3]}} },
			expect: [][]string{{"a=0", "c=2", "d=3"}},
		},
		{
			name:   "reordered",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{{b[3], b[2], b[1], b[0]}} },
			expect: [][]string{{"d=3", "c=2", "b=1", "a=0"}},
		},
		{
			name:   "split into batches",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{b[:2], b[2:]} },
			expect: [][]string{{"a=0", "b=1"}, {"c=2", "d=3"}},
		},
		{
			name: "regrouped",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{b[0], b[2]}, {b[1], b[3]}}
			},
			expect: [][]string{{"a=0", "c=2"}, {"b=1", "d=3"}},
		},
		{
			name: "expanded",
			fn: func(b message.Batch) []message.Batch {
				var out message.Batch
				for _, p := range b[:2] {
					out = append(out, derivedPart(p, string(p.AsBytes())+"1"), derivedPart(p, string(p.AsBytes())+"2"))
				}
				return []message.Batch{out}
			},
			expect: [][]string{{"a1=0", "a2=0", "b1=1", "b2=1"}},
		},
		{
			name: "combined",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{derivedPart(b[1], "b+c+d")}}
			},
			expect: [][]string{{"b+c+d=1"}},
		},
		{
			name: "replaced one for one",
			fn: func(b message.Batch) []message.Batch {
				out := make(message.Batch, len(b))
				for i, p := range b {
					out[i] = message.NewPart([]byte("new-" + string(p.AsBytes())))
				}
				return []message.Batch{out}
			},
			expect: [][]string{{"new-a=0", "new-b=1", "new-c=2", "new-d=3"}},
		},
		{
			// A message with nothing to identify its source takes the context
			// at its position.
			name: "replaced with fewer",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{message.NewPart([]byte("x")), message.NewPart([]byte("y"))}}
			},
			expect: [][]string{{"x=0", "y=1"}},
		},
		{
			// A new message past the end of what was given has no position
			// to take, and is attributed to the first message so that a
			// failure of it is not lost.
			name: "replaced with one more",
			fn: func(b message.Batch) []message.Batch {
				out := make(message.Batch, 0, len(b)+1)
				for _, p := range b {
					out = append(out, message.NewPart([]byte("new-"+string(p.AsBytes()))))
				}
				return []message.Batch{append(out, message.NewPart([]byte("trailer")))}
			},
			expect: [][]string{{"new-a=0", "new-b=1", "new-c=2", "new-d=3", "trailer=0"}},
		},
		{
			// Positions are counted across the batches returned.
			name: "replaced one for one in several batches",
			fn: func(b message.Batch) []message.Batch {
				out := make(message.Batch, len(b))
				for i, p := range b {
					out[i] = message.NewPart([]byte("new-" + string(p.AsBytes())))
				}
				return []message.Batch{out[:2], out[2:]}
			},
			expect: [][]string{{"new-a=0", "new-b=1"}, {"new-c=2", "new-d=3"}},
		},
		{
			name: "same batch returned twice",
			fn:   func(b message.Batch) []message.Batch { return []message.Batch{b, b} },
			expect: [][]string{
				{"a=0", "b=1", "c=2", "d=3"},
				{"a=0", "b=1", "c=2", "d=3"},
			},
		},
		{
			name:   "overlapping batches",
			fn:     func(b message.Batch) []message.Batch { return []message.Batch{b[:3], b[1:]} },
			expect: [][]string{{"a=0", "b=1", "c=2"}, {"b=1", "c=2", "d=3"}},
		},
		{
			name: "derived and new messages together",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{b[2], message.NewPart([]byte("x"))}}
			},
			expect: [][]string{{"c=2", "x=1"}},
		},
		{
			// A new message stands in for the message at its position when
			// nothing else was derived from that message.
			name: "derived and new messages in their original places",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{b[0], message.NewPart([]byte("x")), message.NewPart([]byte("y")), b[3]}}
			},
			expect: [][]string{{"a=0", "x=1", "y=2", "d=3"}},
		},
		{
			// Position says nothing about a new message when the batch also
			// holds messages that have moved.
			name: "derived and new messages in a batch of the same size",
			fn: func(b message.Batch) []message.Batch {
				return []message.Batch{{b[1], b[2], b[3], message.NewPart([]byte("x"))}}
			},
			expect: [][]string{{"b=1", "c=2", "d=3", "x=0"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			group, in := sourceBatch("a", "b", "c", "d")
			proc := newBatchFuncProcessor(component.NoopObservability(), test.fn)

			res, err := proc.ProcessBatch(t.Context(), in)
			require.NoError(t, err)
			assert.Equal(t, test.expect, sourceIndexes(group, res))
		})
	}
}

// The context of the source is followed through a chain of processors.
func TestBatchedProcessorContextFollowsSourceThroughChain(t *testing.T) {
	obs := component.NoopObservability()
	group, in := sourceBatch("a", "b", "c", "d", "e")

	procs := []V1{
		newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch { return []message.Batch{b[1:]} }),
		newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch { return []message.Batch{{b[3], b[0], b[2]}} }),
		newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch { return []message.Batch{b[:1], b[1:]} }),
	}
	res, err := ExecuteAll(t.Context(), procs, in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"e=4"}, {"b=1", "d=3"}}, sourceIndexes(group, res))
}

type ctxValueKey struct{}

// The number of messages combined into a message is carried over from the
// context the processor returned. Other values are not, as the message is
// given back the context of its source.
func TestBatchedProcessorCarriesCollapsedCount(t *testing.T) {
	group, in := sourceBatch("a", "b", "c")
	proc := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		combined := derivedPart(b[1], "a+b+c")
		ctx := batch.CtxWithCollapsedCount(message.GetContext(combined), 3)
		ctx = context.WithValue(ctx, ctxValueKey{}, "added")
		return []message.Batch{{message.WithContext(ctx, combined)}}
	})

	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 1)

	assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
	assert.Equal(t, 1, group.GetIndex(res[0][0]))
	assert.Nil(t, message.GetContext(res[0][0]).Value(ctxValueKey{}))
}

// A message that already stands for several keeps that count through a
// processor that leaves it alone, and through one that combines it further.
func TestBatchedProcessorCollapsedCountAccumulates(t *testing.T) {
	in := message.Batch{
		message.WithContext(batch.CtxWithCollapsedCount(context.Background(), 4), message.NewPart([]byte("a"))),
		message.NewPart([]byte("b")),
	}

	passThrough := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		return []message.Batch{b}
	})
	res, err := passThrough.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 5, batch.MessageCollapsedCount(res[0]))

	combine := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		combined := derivedPart(b[0], "a+b")
		return []message.Batch{{message.WithContext(batch.CtxWithCollapsedCount(message.GetContext(combined), 2), combined)}}
	})
	res, err = combine.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 5, batch.MessageCollapsedCount(res[0]))
}

// A message that stands for several and is expanded into several no longer
// counts for more than itself, in either kind of processor.
func TestProcessorExpansionResetsCollapsedCount(t *testing.T) {
	collapsed := func() message.Batch {
		return message.Batch{
			message.WithContext(batch.CtxWithCollapsedCount(context.Background(), 3), message.NewPart([]byte("a,b,c"))),
		}
	}

	t.Run("batched", func(t *testing.T) {
		proc := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
			return []message.Batch{{derivedPart(b[0], "a"), derivedPart(b[0], "b"), derivedPart(b[0], "c")}}
		})
		res, err := proc.ProcessBatch(t.Context(), collapsed())
		require.NoError(t, err)
		assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
	})

	t.Run("single", func(t *testing.T) {
		proc := NewAutoObservedProcessor("test", expandingProcessor{}, component.NoopObservability())
		res, err := proc.ProcessBatch(t.Context(), collapsed())
		require.NoError(t, err)
		require.Len(t, res[0], 3)
		assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
	})

	t.Run("single without expansion", func(t *testing.T) {
		proc := NewAutoObservedProcessor("test", &passThroughProcessor{name: "pass"}, component.NoopObservability())
		res, err := proc.ProcessBatch(t.Context(), collapsed())
		require.NoError(t, err)
		assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
	})
}

type expandingProcessor struct{}

func (expandingProcessor) Process(_ context.Context, p *message.Part) ([]*message.Part, error) {
	return []*message.Part{derivedPart(p, "a"), derivedPart(p, "b"), derivedPart(p, "c")}, nil
}

func (expandingProcessor) Close(context.Context) error { return nil }

// A message that a processor holds back and returns from a later invocation
// is attributed to the batch it is returned with, as its own source has been
// resolved by then, and does not carry the span of the earlier invocation.
func TestBatchedProcessorHeldMessageJoinsLaterBatch(t *testing.T) {
	var held message.Batch
	proc := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		if held == nil {
			held = b
			return nil
		}
		out := append(message.Batch{}, held...)
		held = nil
		return []message.Batch{append(out, b...)}
	})

	firstGroup, first := sourceBatch("a", "b")
	res, err := proc.ProcessBatch(t.Context(), first)
	require.NoError(t, err)
	require.Empty(t, res)

	secondGroup, second := sourceBatch("c")
	res, err = proc.ProcessBatch(t.Context(), second)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 3)

	for i, p := range res[0] {
		assert.Equal(t, -1, firstGroup.GetIndex(p), "message %v", i)
		assert.Equal(t, 0, secondGroup.GetIndex(p), "message %v", i)
		assert.Nil(t, message.GetContext(p).Value(sourceContextKey{}), "message %v", i)
	}
}

// New messages made from one that stands for several each count for one, as
// messages derived from it do.
func TestBatchedProcessorNewMessagesFromCollapsedSource(t *testing.T) {
	in := message.Batch{
		message.WithContext(batch.CtxWithCollapsedCount(context.Background(), 5), message.NewPart([]byte("archive"))),
	}
	proc := newBatchFuncProcessor(component.NoopObservability(), func(message.Batch) []message.Batch {
		return []message.Batch{{
			message.NewPart([]byte("x")), message.NewPart([]byte("y")), message.NewPart([]byte("z")),
		}}
	})
	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
}

// A new message that is given a source does not change what the message
// derived from that source stands for.
func TestBatchedProcessorAdoptedMessageKeepsSourceCount(t *testing.T) {
	in := message.Batch{
		message.WithContext(batch.CtxWithCollapsedCount(context.Background(), 5), message.NewPart([]byte("archive"))),
	}
	proc := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		return []message.Batch{{b[0], message.NewPart([]byte("trailer"))}}
	})
	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	require.Len(t, res[0], 2)
	assert.Equal(t, 5, batch.CtxCollapsedCount(message.GetContext(res[0][0])))
	assert.Equal(t, 1, batch.CtxCollapsedCount(message.GetContext(res[0][1])))
}

// A processor that fails after returning the batch it was given results in
// that batch twice, each with its own contexts.
func TestBatchedProcessorErrorWithReturnedBatch(t *testing.T) {
	group, in := sourceBatch("a", "b", "c")
	proc := NewAutoObservedBatchedProcessor("test", returnAndFailBatchProcessor{}, component.NoopObservability())

	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a=0", "b=1", "c=2"}, {"a=0", "b=1", "c=2"}}, sourceIndexes(group, res))
}

type returnAndFailBatchProcessor struct{}

func (returnAndFailBatchProcessor) ProcessBatch(_ *BatchProcContext, b message.Batch) ([]message.Batch, error) {
	return []message.Batch{b}, assert.AnError
}

func (returnAndFailBatchProcessor) Close(context.Context) error { return nil }

// A processor that replaces a message that stands for several with a new one
// does not change how many it stands for.
func TestBatchedProcessorNewMessageKeepsCollapsedCount(t *testing.T) {
	in := message.Batch{
		message.WithContext(batch.CtxWithCollapsedCount(context.Background(), 5), message.NewPart([]byte("archive"))),
	}
	proc := newBatchFuncProcessor(component.NoopObservability(), func(message.Batch) []message.Batch {
		return []message.Batch{{message.NewPart([]byte("replaced"))}}
	})
	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 5, batch.MessageCollapsedCount(res[0]))

	single := NewAutoObservedProcessor("test", replacingProcessor{}, component.NoopObservability())
	res, err = single.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, 5, batch.MessageCollapsedCount(res[0]))
}

type replacingProcessor struct{}

func (replacingProcessor) Process(context.Context, *message.Part) ([]*message.Part, error) {
	return []*message.Part{message.NewPart([]byte("replaced"))}, nil
}

func (replacingProcessor) Close(context.Context) error { return nil }

// An empty slot in a batch is given to the processor as an empty message, and
// is handled when the processor fails.
func TestBatchedProcessorNilPart(t *testing.T) {
	in := message.Batch{message.NewPart([]byte("a")), nil, message.NewPart([]byte("c"))}

	proc := NewAutoObservedBatchedProcessor("test", failingBatchProcessor{}, component.NoopObservability())
	_, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)

	pass := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		for i, p := range b {
			require.NotNil(t, p, "message %v", i)
		}
		return []message.Batch{{b[2], b[0]}}
	})
	res, err := pass.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	require.Len(t, res[0], 2)
	assert.Equal(t, "c", string(res[0][0].AsBytes()))
}

// A message returned with no context at all is treated as a new message.
func TestProcessorReturnsMessageWithNilContext(t *testing.T) {
	group, in := sourceBatch("a", "b")

	//nolint:staticcheck // A nil context is what is under test.
	withoutContext := func(p *message.Part) *message.Part { return message.WithContext(nil, p) }

	batched := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		return []message.Batch{{withoutContext(b[0]), b[1]}}
	})
	res, err := batched.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a=0", "b=1"}}, sourceIndexes(group, res))

	single := NewAutoObservedProcessor("test", nilContextProcessor{}, component.NoopObservability())
	res, err = single.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a=0", "b=1"}}, sourceIndexes(group, res))
}

type nilContextProcessor struct{}

func (nilContextProcessor) Process(_ context.Context, p *message.Part) ([]*message.Part, error) {
	//nolint:staticcheck // A nil context is what is under test.
	return []*message.Part{message.WithContext(nil, p)}, nil
}

func (nilContextProcessor) Close(context.Context) error { return nil }

// The span of the processor is removed from the messages it returns, whether
// or not the processor added to their context, and the span the message
// arrived with is back in place.
func TestBatchedProcessorRemovesItsSpan(t *testing.T) {
	tp := tracingtest.NewInMemoryRecordingTracerProvider()
	obs := component.MockObservabilityWithTracerProvider(tp)

	parentCtx, parent := tp.Tracer("test").Start(t.Context(), "parent")
	defer parent.End()

	in := message.Batch{
		message.WithContext(parentCtx, message.NewPart([]byte("a"))),
		message.WithContext(parentCtx, message.NewPart([]byte("b"))),
		message.WithContext(parentCtx, message.NewPart([]byte("c"))),
	}

	var during []trace.Span
	proc := newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch {
		for _, p := range b {
			during = append(during, trace.SpanFromContext(message.GetContext(p)))
		}
		withValue := message.WithContext(context.WithValue(message.GetContext(b[2]), ctxValueKey{}, "added"), b[2])
		return []message.Batch{{b[1], withValue}}
	})

	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 2)

	for i, p := range res[0] {
		after := trace.SpanFromContext(message.GetContext(p))
		assert.Same(t, parent, after, "message %v carries the span it arrived with", i)
	}
	require.Len(t, during, 3)
	for _, span := range during {
		assert.NotSame(t, parent, span, "the processor sees its own span")
	}
}

// A processor that runs within another restores the contexts it was given,
// and the outer one then restores its own.
func TestBatchedProcessorNestedRestore(t *testing.T) {
	obs := component.NoopObservability()
	group, in := sourceBatch("a", "b", "c")

	inner := newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch {
		kept := message.WithContext(context.WithValue(message.GetContext(b[1]), ctxValueKey{}, "inner"), b[1])
		return []message.Batch{{kept}}
	})
	outer := newBatchFuncProcessor(obs, func(b message.Batch) []message.Batch {
		res, err := inner.ProcessBatch(t.Context(), b[1:])
		require.NoError(t, err)
		return res
	})

	res, err := outer.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 1)

	assert.Equal(t, [][]string{{"c=2"}}, sourceIndexes(group, res))
	assert.Nil(t, message.GetContext(res[0][0]).Value(sourceContextKey{}))
}

// A processor that fails with an error returns the messages it was given,
// each with its own context.
func TestBatchedProcessorErrorKeepsContexts(t *testing.T) {
	group, in := sourceBatch("a", "b")
	proc := NewAutoObservedBatchedProcessor("test", failingBatchProcessor{}, component.NoopObservability())

	res, err := proc.ProcessBatch(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a=0", "b=1"}}, sourceIndexes(group, res))
	for _, p := range res[0] {
		assert.Error(t, p.ErrorGet())
	}
}

type failingBatchProcessor struct{}

func (failingBatchProcessor) ProcessBatch(*BatchProcContext, message.Batch) ([]message.Batch, error) {
	return nil, assert.AnError
}

func (failingBatchProcessor) Close(context.Context) error { return nil }

func TestBatchedProcessorEmptyBatch(t *testing.T) {
	proc := newBatchFuncProcessor(component.NoopObservability(), func(b message.Batch) []message.Batch {
		return []message.Batch{b}
	})
	res, err := proc.ProcessBatch(t.Context(), message.Batch{})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Empty(t, res[0])
}
