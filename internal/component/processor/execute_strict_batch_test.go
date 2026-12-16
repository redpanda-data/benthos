// Copyright 2026 Redpanda Data, Inc.

package processor_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

// The processors below model the shapes a real processor can take. Each one
// reports a violation when it is handed a message that has already failed,
// which is the property strict error handling exists to guarantee.

// procHarness collects what the model processors observe during a run.
type procHarness struct {
	// violations lists messages that reached a processor after failing.
	violations []string
	// failedAt maps the content a message had when it failed to the number of
	// messages that failed with that content.
	failedAt map[string]int
	// calls lists the content of each batch a processor was given, in order.
	calls [][]string
}

func newProcHarness() *procHarness {
	return &procHarness{failedAt: map[string]int{}}
}

func (h *procHarness) observe(name string, b message.Batch) {
	contents := make([]string, len(b))
	for i, p := range b {
		contents[i] = string(p.AsBytes())
		if p.ErrorGet() != nil {
			h.violations = append(h.violations, fmt.Sprintf("%v received failed message %q", name, contents[i]))
		}
	}
	h.calls = append(h.calls, contents)
}

type modelProc struct {
	name string
	h    *procHarness
	fn   func(message.Batch) []message.Batch
}

func (p modelProc) ProcessBatch(_ context.Context, b message.Batch) ([]message.Batch, error) {
	p.h.observe(p.name, b)
	return p.fn(b), nil
}

func (modelProc) Close(context.Context) error { return nil }

func newPart(content string) *message.Part {
	return message.NewPart([]byte(content))
}

// mapProc appends a suffix to each message, one for one.
func mapProc(h *procHarness, suffix string) processor.V1 {
	return modelProc{name: "map" + suffix, h: h, fn: func(b message.Batch) []message.Batch {
		out := make(message.Batch, len(b))
		for i, p := range b {
			np := p.ShallowCopy()
			np.SetBytes([]byte(string(p.AsBytes()) + suffix))
			out[i] = np
		}
		return []message.Batch{out}
	}}
}

// failProc flags the messages matching a predicate as failed, in place and
// with the content untouched, which is how a processor wrapper reports a
// failure.
func failProc(h *procHarness, name string, match func(i int, content string) bool) processor.V1 {
	return modelProc{name: name, h: h, fn: func(b message.Batch) []message.Batch {
		for i, p := range b {
			if c := string(p.AsBytes()); match(i, c) {
				p.ErrorSet(errors.New(name + " failed " + c))
				h.failedAt[c]++
			}
		}
		return []message.Batch{b}
	}}
}

// filterProc removes the messages matching a predicate.
func filterProc(h *procHarness, name string, match func(i int, content string) bool) processor.V1 {
	return modelProc{name: name, h: h, fn: func(b message.Batch) []message.Batch {
		var out message.Batch
		for i, p := range b {
			if !match(i, string(p.AsBytes())) {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return []message.Batch{out}
	}}
}

// mergeProc combines a batch into a single message, as archive does.
func mergeProc(h *procHarness) processor.V1 {
	return modelProc{name: "merge", h: h, fn: func(b message.Batch) []message.Batch {
		if len(b) == 0 {
			return nil
		}
		contents := make([]string, len(b))
		for i, p := range b {
			contents[i] = string(p.AsBytes())
		}
		np := b[0].ShallowCopy()
		np.SetBytes([]byte("[" + strings.Join(contents, "+") + "]"))
		return []message.Batch{{np}}
	}}
}

// expandProc turns each message into two within the same batch, as unarchive
// does.
func expandProc(h *procHarness) processor.V1 {
	return modelProc{name: "expand", h: h, fn: func(b message.Batch) []message.Batch {
		var out message.Batch
		for _, p := range b {
			for _, suffix := range []string{".x", ".y"} {
				np := p.ShallowCopy()
				np.SetBytes([]byte(string(p.AsBytes()) + suffix))
				out = append(out, np)
			}
		}
		return []message.Batch{out}
	}}
}

// splitProc gives each message a batch of its own, as split does.
func splitProc(h *procHarness) processor.V1 {
	return modelProc{name: "split", h: h, fn: func(b message.Batch) []message.Batch {
		out := make([]message.Batch, len(b))
		for i, p := range b {
			out[i] = message.Batch{p}
		}
		return out
	}}
}

// swapProc removes one message and duplicates another, so that the result has
// the same length as the input without being one for one.
func swapProc(h *procHarness) processor.V1 {
	return modelProc{name: "swap", h: h, fn: func(b message.Batch) []message.Batch {
		if len(b) < 2 {
			return []message.Batch{b}
		}
		out := make(message.Batch, 0, len(b))
		out = append(out, b[1:]...)
		dup := b[len(b)-1].ShallowCopy()
		dup.SetBytes([]byte(string(dup.AsBytes()) + ".dup"))
		out = append(out, dup)
		return []message.Batch{out}
	}}
}

func contentIs(targets ...string) func(int, string) bool {
	return func(_ int, c string) bool {
		for _, t := range targets {
			if c == t {
				return true
			}
		}
		return false
	}
}

func batchOf(contents ...string) message.Batch {
	b := make(message.Batch, len(contents))
	for i, c := range contents {
		b[i] = newPart(c)
	}
	return b
}

// describe renders batches as content, with failed messages marked by a
// leading exclamation mark.
func describe(batches []message.Batch) [][]string {
	out := make([][]string, len(batches))
	for i, b := range batches {
		out[i] = make([]string, len(b))
		for j, p := range b {
			out[i][j] = string(p.AsBytes())
			if p.ErrorGet() != nil {
				out[i][j] = "!" + out[i][j]
			}
		}
	}
	return out
}

func strictCtx(t testing.TB) context.Context {
	return processor.WithStrict(t.Context())
}

//------------------------------------------------------------------------------

// A failed message skips the remaining processors wherever it sits in its
// batch, and the messages around it are still processed.
func TestExecuteAllStrictFailurePositions(t *testing.T) {
	tests := []struct {
		name   string
		fail   []string
		expect []string
	}{
		{name: "none", expect: []string{"a.1.2", "b.1.2", "c.1.2"}},
		{name: "first", fail: []string{"a.1"}, expect: []string{"!a.1", "b.1.2", "c.1.2"}},
		{name: "middle", fail: []string{"b.1"}, expect: []string{"a.1.2", "!b.1", "c.1.2"}},
		{name: "last", fail: []string{"c.1"}, expect: []string{"a.1.2", "b.1.2", "!c.1"}},
		{name: "first and last", fail: []string{"a.1", "c.1"}, expect: []string{"!a.1", "b.1.2", "!c.1"}},
		{name: "first two", fail: []string{"a.1", "b.1"}, expect: []string{"!a.1", "!b.1", "c.1.2"}},
		{name: "all", fail: []string{"a.1", "b.1", "c.1"}, expect: []string{"!a.1", "!b.1", "!c.1"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newProcHarness()
			procs := []processor.V1{
				mapProc(h, ".1"),
				failProc(h, "fail", contentIs(test.fail...)),
				mapProc(h, ".2"),
			}
			res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
			require.NoError(t, err)

			assert.Equal(t, [][]string{test.expect}, describe(res), "a one for one chain keeps the batch and its order")
			assert.Empty(t, h.violations)
		})
	}
}

// When every message of a batch has failed the remaining processors are not
// called at all.
func TestExecuteAllStrictAllFailedSkipsProcessorCall(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", func(int, string) bool { return true }),
		mapProc(h, ".1"),
		mergeProc(h),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b"))
	require.NoError(t, err)

	assert.Equal(t, [][]string{{"!a", "!b"}}, describe(res))
	assert.Len(t, h.calls, 1, "only the failing processor is called")
}

// A processor that combines a batch is given the messages that have not
// failed, and the failed message is neither combined nor lost. It follows the
// combined message in the same batch.
func TestExecuteAllStrictMergeExcludesFailed(t *testing.T) {
	for _, position := range []string{"a", "b", "c"} {
		t.Run("fail "+position, func(t *testing.T) {
			h := newProcHarness()
			procs := []processor.V1{
				failProc(h, "fail", contentIs(position)),
				mergeProc(h),
			}
			res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
			require.NoError(t, err)

			var healthy []string
			for _, c := range []string{"a", "b", "c"} {
				if c != position {
					healthy = append(healthy, c)
				}
			}
			assert.Equal(t, [][]string{
				{"[" + strings.Join(healthy, "+") + "]", "!" + position},
			}, describe(res))
			assert.Empty(t, h.violations)
		})
	}
}

// A processor that expands messages is not given the failed message, which is
// carried through without being expanded or lost.
func TestExecuteAllStrictExpandExcludesFailed(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", contentIs("b")),
		mapProc(h, ".1"),
		expandProc(h),
		mapProc(h, ".2"),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
	require.NoError(t, err)

	assert.Equal(t, [][]string{
		{"a.1.x.2", "a.1.y.2", "c.1.x.2", "c.1.y.2", "!b"},
	}, describe(res))
	assert.Empty(t, h.violations)
}

// A failure after an expansion applies to the expanded message alone.
func TestExecuteAllStrictFailureAfterExpand(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		expandProc(h),
		failProc(h, "fail", contentIs("a.y", "b.x")),
		mapProc(h, ".1"),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b"))
	require.NoError(t, err)

	assert.Equal(t, [][]string{{"a.x.1", "!a.y", "!b.x", "b.y.1"}}, describe(res))
	assert.Empty(t, h.violations)
}

// A processor that filters messages does not cause a failed message to be
// dropped, even when it removes every message it is given.
func TestExecuteAllStrictFilterKeepsFailed(t *testing.T) {
	t.Run("filter some", func(t *testing.T) {
		h := newProcHarness()
		procs := []processor.V1{
			failProc(h, "fail", contentIs("b")),
			filterProc(h, "filter", contentIs("a")),
			mapProc(h, ".1"),
		}
		res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"c.1", "!b"}}, describe(res))
		assert.Empty(t, h.violations)
	})

	t.Run("filter all", func(t *testing.T) {
		h := newProcHarness()
		procs := []processor.V1{
			failProc(h, "fail", contentIs("b")),
			filterProc(h, "filter", func(int, string) bool { return true }),
			mapProc(h, ".1"),
		}
		res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"!b"}}, describe(res), "the failed message survives a filter that removes everything else")
		assert.Empty(t, h.violations)
	})
}

// A processor that splits a batch into several keeps the failed messages in
// their original order among the batches it returns, and later processors keep
// skipping them.
func TestExecuteAllStrictSplitKeepsFailed(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", contentIs("a", "c")),
		splitProc(h),
		mapProc(h, ".1"),
		failProc(h, "fail again", contentIs("d.1")),
		mapProc(h, ".2"),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c", "d"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"!a", "b.1.2", "!c"}, {"!d.1"}}, describe(res))
	assert.Empty(t, h.violations)
}

// A healthy message behind a failed first message is still processed. This is
// the inverse of the first-message check, where the whole batch was skipped.
func TestExecuteAllStrictHealthyBehindFailedFirst(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", func(i int, _ string) bool { return i == 0 }),
		mapProc(h, ".processed"),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("1", "2", "3"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"!1", "2.processed", "3.processed"}}, describe(res))
}

// An empty slot in a batch is passed to the processors with the messages that
// have not failed.
func TestExecuteAllStrictNilPart(t *testing.T) {
	in := batchOf("a", "b", "c")
	in[1] = nil
	in[2].ErrorSet(errors.New("failed upstream"))

	counter := &lengthProc{}
	res, err := processor.ExecuteAll(strictCtx(t), []processor.V1{counter}, in)
	require.NoError(t, err)
	assert.Equal(t, 2, counter.got)
	require.Len(t, res, 1)
	assert.Len(t, res[0], 3)
}

// lengthProc records the size of the batch it is given.
type lengthProc struct{ got int }

func (p *lengthProc) ProcessBatch(_ context.Context, b message.Batch) ([]message.Batch, error) {
	p.got = len(b)
	return []message.Batch{b}, nil
}

func (*lengthProc) Close(context.Context) error { return nil }

// Several input batches are handled independently of each other.
func TestExecuteAllStrictMultipleInputBatches(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", contentIs("a", "d", "e")),
		mergeProc(h),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"), batchOf("d", "e"), batchOf("f"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"[b+c]", "!a"}, {"!d", "!e"}, {"[f]"}}, describe(res))
	assert.Empty(t, h.violations)
}

// Messages that arrive already failed skip every processor.
func TestExecuteAllStrictFailedOnArrival(t *testing.T) {
	h := newProcHarness()
	in := batchOf("a", "b", "c")
	in[1].ErrorSet(errors.New("failed upstream"))

	res, err := processor.ExecuteAll(strictCtx(t), []processor.V1{mapProc(h, ".1"), mergeProc(h)}, in)
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"[a.1+c.1]", "!b"}}, describe(res))
	assert.Empty(t, h.violations)
}

// The failed message that is carried through is the same message, with its
// error, content and metadata as they were when it failed.
func TestExecuteAllStrictFailedMessageUntouched(t *testing.T) {
	h := newProcHarness()
	in := batchOf("a", "b", "c")
	in[1].MetaSetMut("key", "value")
	failErr := errors.New("the failure")
	in[1].ErrorSet(failErr)
	failedPart := in[1]

	res, err := processor.ExecuteAll(strictCtx(t), []processor.V1{mapProc(h, ".1"), expandProc(h), mergeProc(h)}, in)
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 2)

	carried := res[0][1]
	assert.Same(t, failedPart, carried)
	assert.Equal(t, failErr, carried.ErrorGet())
	assert.Equal(t, "b", string(carried.AsBytes()))
	v, _ := carried.MetaGetMut("key")
	assert.Equal(t, "value", v)
}

// The batch given to ExecuteAll is not rearranged in place, as the caller may
// still hold it.
func TestExecuteAllStrictDoesNotReorderInput(t *testing.T) {
	h := newProcHarness()
	in := batchOf("a", "b", "c")
	held := make(message.Batch, len(in))
	copy(held, in)

	_, err := processor.ExecuteAll(strictCtx(t), []processor.V1{
		failProc(h, "fail", contentIs("a")),
		mergeProc(h),
	}, in)
	require.NoError(t, err)

	for i := range in {
		assert.Same(t, held[i], in[i], "index %v", i)
	}
}

// An unrecoverable processor error is still returned when part of the batch
// has failed.
func TestExecuteAllStrictPropagatesProcessorError(t *testing.T) {
	h := newProcHarness()
	fatal := errors.New("unrecoverable")
	procs := []processor.V1{
		failProc(h, "fail", contentIs("a")),
		fatalProc{err: fatal},
		mapProc(h, ".1"),
	}
	_, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b"))
	require.ErrorIs(t, err, fatal)
}

type fatalProc struct{ err error }

func (p fatalProc) ProcessBatch(context.Context, message.Batch) ([]message.Batch, error) {
	return nil, p.err
}
func (fatalProc) Close(context.Context) error { return nil }

// A cancelled context is reported when part of the batch has failed.
func TestExecuteAllStrictContextCancelled(t *testing.T) {
	h := newProcHarness()
	ctx, cancel := context.WithCancel(strictCtx(t))
	procs := []processor.V1{
		failProc(h, "fail", contentIs("a")),
		modelProc{name: "cancel", h: h, fn: func(b message.Batch) []message.Batch {
			cancel()
			return []message.Batch{b}
		}},
		mapProc(h, ".1"),
	}
	_, err := processor.ExecuteAll(ctx, procs, batchOf("a", "b"))
	require.ErrorIs(t, err, context.Canceled)
}

// An empty batch is handed to the processors as before.
func TestExecuteAllStrictEmptyBatch(t *testing.T) {
	h := newProcHarness()
	res, err := processor.ExecuteAll(strictCtx(t), []processor.V1{mapProc(h, ".1")}, message.Batch{})
	require.NoError(t, err)
	assert.Equal(t, [][]string{{}}, describe(res))
	assert.Len(t, h.calls, 1)
}

// A result with the same length as the input that is not one for one keeps
// every message, even though positions can no longer be attributed.
func TestExecuteAllStrictSameLengthNotOneForOne(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", contentIs("b")),
		swapProc(h),
	}
	res, err := processor.ExecuteAll(strictCtx(t), procs, batchOf("a", "b", "c"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"c", "!b", "c.dup"}}, describe(res))
	assert.Empty(t, h.violations)
}

// Without the strict signal a batch with a failed message is processed as it
// always has been: every processor runs on every message.
func TestExecuteAllNonStrictBatchUnchanged(t *testing.T) {
	h := newProcHarness()
	procs := []processor.V1{
		failProc(h, "fail", contentIs("b")),
		mapProc(h, ".1"),
		mergeProc(h),
	}
	res, err := processor.ExecuteAll(t.Context(), procs, batchOf("a", "b", "c"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"[a.1+b.1+c.1]"}}, describe(res))
	assert.NotEmpty(t, h.violations, "the failed message is still handed to later processors by default")
}

// ExecuteTryAll keeps its first-message check by default and evaluates each
// message under strict.
func TestExecuteTryAllBatchSemantics(t *testing.T) {
	run := func(ctx context.Context) ([][]string, *procHarness) {
		h := newProcHarness()
		procs := []processor.V1{
			failProc(h, "fail", contentIs("b")),
			mapProc(h, ".1"),
		}
		res, err := processor.ExecuteTryAll(ctx, procs, batchOf("a", "b", "c"))
		require.NoError(t, err)
		return describe(res), h
	}

	res, h := run(t.Context())
	assert.Equal(t, [][]string{{"a.1", "!b.1", "c.1"}}, res, "default behaviour is unchanged")
	assert.NotEmpty(t, h.violations)

	res, h = run(strictCtx(t))
	assert.Equal(t, [][]string{{"a.1", "!b", "c.1"}}, res)
	assert.Empty(t, h.violations)
}

// ExecuteAllSkippingFailed applies with or without the strict signal.
func TestExecuteAllSkippingFailedWithoutStrictSignal(t *testing.T) {
	h := newProcHarness()
	res, err := processor.ExecuteAllSkippingFailed(t.Context(), []processor.V1{
		failProc(h, "fail", contentIs("b")),
		mapProc(h, ".1"),
	}, batchOf("a", "b", "c"))
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a.1", "!b", "c.1"}}, describe(res))
	assert.Empty(t, h.violations)
}

//------------------------------------------------------------------------------

func TestExecuteOnParts(t *testing.T) {
	isUpper := func(p *message.Part) bool {
		c := string(p.AsBytes())
		return c == strings.ToUpper(c)
	}
	suffix := func(b message.Batch) message.Batch {
		out := make(message.Batch, len(b))
		for i, p := range b {
			out[i] = newPart(string(p.AsBytes()) + "!")
		}
		return out
	}

	t.Run("all selected passes the batch as is", func(t *testing.T) {
		in := batchOf("A", "B")
		var got message.Batch
		res, err := processor.ExecuteOnParts(in, isUpper, func(b message.Batch) ([]message.Batch, error) {
			got = b
			return []message.Batch{b}, nil
		})
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Same(t, in[0], got[0])
		assert.Equal(t, [][]string{{"A", "B"}}, describe(res))
	})

	t.Run("none selected does not call fn", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("a", "b"), isUpper, func(message.Batch) ([]message.Batch, error) {
			t.Fatal("fn must not be called")
			return nil, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"a", "b"}}, describe(res))
	})

	t.Run("empty batch calls fn", func(t *testing.T) {
		called := false
		_, err := processor.ExecuteOnParts(message.Batch{}, isUpper, func(b message.Batch) ([]message.Batch, error) {
			called = true
			return []message.Batch{b}, nil
		})
		require.NoError(t, err)
		assert.True(t, called)
	})

	t.Run("one for one result is placed back in position", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("a", "B", "c", "D", "e"), isUpper, func(b message.Batch) ([]message.Batch, error) {
			return []message.Batch{suffix(b)}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"a", "B!", "c", "D!", "e"}}, describe(res))
	})

	t.Run("smaller result has the rest added to it", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("a", "B", "c", "D"), isUpper, func(b message.Batch) ([]message.Batch, error) {
			return []message.Batch{b[:1]}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"B", "a", "c"}}, describe(res))
	})

	t.Run("no result leaves the rest", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("a", "B"), isUpper, func(message.Batch) ([]message.Batch, error) {
			return nil, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"a"}}, describe(res))
	})

	t.Run("several result batches keep the original order", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("x", "A", "b", "C", "d"), isUpper, func(b message.Batch) ([]message.Batch, error) {
			return []message.Batch{{b[0]}, {}, {b[1]}}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"x", "A", "b"}, {}, {"C", "d"}}, describe(res))
	})

	t.Run("several result batches of a different size have the rest added to the last", func(t *testing.T) {
		res, err := processor.ExecuteOnParts(batchOf("A", "b", "C", "D"), isUpper, func(b message.Batch) ([]message.Batch, error) {
			return []message.Batch{{b[0]}, {b[1]}, {}}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"A"}, {"C", "b"}, {}}, describe(res))
	})

	t.Run("selection is fixed before fn runs", func(t *testing.T) {
		in := batchOf("A", "b", "C")
		res, err := processor.ExecuteOnParts(in, isUpper, func(b message.Batch) ([]message.Batch, error) {
			// Changing a message so that it no longer matches must not
			// change where it is placed.
			b[0].SetBytes([]byte("was-upper"))
			return []message.Batch{b}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"was-upper", "b", "C"}}, describe(res))
	})

	t.Run("the batches of fn are not added to in place", func(t *testing.T) {
		in := batchOf("A", "b", "C", "D")
		var retained message.Batch
		res, err := processor.ExecuteOnParts(in, isUpper, func(b message.Batch) ([]message.Batch, error) {
			// A batch with spare capacity would be written to by an append.
			retained = make(message.Batch, 2, 8)
			copy(retained, b[:2])
			return []message.Batch{retained}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, [][]string{{"A", "C", "b"}}, describe(res))
		assert.Len(t, retained, 2)
		assert.Nil(t, retained[:3][2], "the batch returned by fn keeps its own backing array")
	})

	t.Run("error is returned", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := processor.ExecuteOnParts(batchOf("A", "b"), isUpper, func(message.Batch) ([]message.Batch, error) {
			return nil, boom
		})
		require.ErrorIs(t, err, boom)
	})
}

//------------------------------------------------------------------------------

// The randomised tests below run arbitrary chains of processor shapes over
// arbitrary batches and check properties that must hold for any of them,
// rather than expected output for chosen cases.

type chainStep byte

const (
	stepMap chainStep = iota
	stepFail
	stepFilter
	stepMerge
	stepExpand
	stepSplit
	stepSwap
	stepKinds
)

func (s chainStep) oneForOne() bool {
	return s == stepMap || s == stepFail
}

// buildChain creates the processors of a chain. The pick function decides, for
// a step and a message content, whether a failing or filtering step applies to
// that message. It is deterministic so that the reference model agrees.
func buildChain(h *procHarness, steps []chainStep, pick func(step int, content string) bool) []processor.V1 {
	procs := make([]processor.V1, len(steps))
	for i, s := range steps {
		match := func(_ int, c string) bool { return pick(i, c) }
		switch s {
		case stepMap:
			procs[i] = mapProc(h, fmt.Sprintf(".m%v", i))
		case stepFail:
			procs[i] = failProc(h, fmt.Sprintf("fail%v", i), match)
		case stepFilter:
			procs[i] = filterProc(h, fmt.Sprintf("filter%v", i), match)
		case stepMerge:
			procs[i] = mergeProc(h)
		case stepExpand:
			procs[i] = expandProc(h)
		case stepSplit:
			procs[i] = splitProc(h)
		case stepSwap:
			procs[i] = swapProc(h)
		}
	}
	return procs
}

// referenceRun computes what a chain must produce by following only the
// messages that have not failed: at each step a batch of healthy messages is
// transformed, and any message the step fails leaves the flow for good. Where
// failed messages are placed between steps has no effect on this, so it is
// independent of how ExecuteAllSkippingFailed arranges its results.
func referenceRun(steps []chainStep, pick func(step int, content string) bool, batches [][]string) (healthy, failed []string) {
	for i, s := range steps {
		var next [][]string
		for _, b := range batches {
			if len(b) == 0 {
				continue
			}
			switch s {
			case stepMap:
				out := make([]string, len(b))
				for j, c := range b {
					out[j] = c + fmt.Sprintf(".m%v", i)
				}
				next = append(next, out)
			case stepFail:
				var out []string
				for _, c := range b {
					if pick(i, c) {
						failed = append(failed, c)
					} else {
						out = append(out, c)
					}
				}
				next = append(next, out)
			case stepFilter:
				var out []string
				for _, c := range b {
					if !pick(i, c) {
						out = append(out, c)
					}
				}
				next = append(next, out)
			case stepMerge:
				next = append(next, []string{"[" + strings.Join(b, "+") + "]"})
			case stepExpand:
				var out []string
				for _, c := range b {
					out = append(out, c+".x", c+".y")
				}
				next = append(next, out)
			case stepSplit:
				for _, c := range b {
					next = append(next, []string{c})
				}
			case stepSwap:
				if len(b) < 2 {
					next = append(next, b)
					continue
				}
				out := append([]string{}, b[1:]...)
				out = append(out, b[len(b)-1]+".dup")
				next = append(next, out)
			}
		}
		batches = next
	}
	for _, b := range batches {
		healthy = append(healthy, b...)
	}
	return healthy, failed
}

type chainCase struct {
	steps   []chainStep
	batches [][]string
	// preFailed holds the contents of messages that have failed on arrival.
	preFailed map[string]bool
	seed      uint64
}

// pick is a deterministic pseudo-random choice for a step and content.
func (c chainCase) pick(step int, content string) bool {
	hash := c.seed + uint64(step)*1099511628211
	for i := 0; i < len(content); i++ {
		hash ^= uint64(content[i])
		hash *= 1099511628211
	}
	return hash%3 == 0
}

// checkChainProperties runs a case and asserts the properties that must hold
// for any chain.
func checkChainProperties(t testing.TB, c chainCase) {
	t.Helper()

	h := newProcHarness()
	procs := buildChain(h, c.steps, c.pick)

	var in []message.Batch
	var healthyIn [][]string
	var preFailed []string
	for _, contents := range c.batches {
		b := batchOf(contents...)
		var healthy []string
		for i, content := range contents {
			if c.preFailed[content] {
				b[i].ErrorSet(errors.New("failed on arrival"))
				preFailed = append(preFailed, content)
			} else {
				healthy = append(healthy, content)
			}
		}
		in = append(in, b)
		healthyIn = append(healthyIn, healthy)
	}

	res, err := processor.ExecuteAllSkippingFailed(t.Context(), procs, in...)
	require.NoError(t, err)

	// Property: no processor is ever given a message that has failed.
	require.Empty(t, h.violations, "case %+v", c)

	var gotHealthy, gotFailed []string
	for _, b := range res {
		for _, p := range b {
			if p.ErrorGet() != nil {
				gotFailed = append(gotFailed, string(p.AsBytes()))
			} else {
				gotHealthy = append(gotHealthy, string(p.AsBytes()))
			}
		}
	}

	// Property: the result is exactly what following the healthy messages
	// alone produces, and every failed message is present exactly once with
	// the content it had when it failed.
	wantHealthy, wantFailed := referenceRun(c.steps, c.pick, healthyIn)
	wantFailed = append(wantFailed, preFailed...)
	sort.Strings(gotHealthy)
	sort.Strings(gotFailed)
	sort.Strings(wantHealthy)
	sort.Strings(wantFailed)
	if len(wantHealthy) == 0 {
		wantHealthy = nil
	}
	if len(wantFailed) == 0 {
		wantFailed = nil
	}
	require.Equal(t, wantHealthy, gotHealthy, "healthy messages, case %+v", c)
	require.Equal(t, wantFailed, gotFailed, "failed messages, case %+v", c)

	// Property: a chain of one for one processors keeps each batch whole and
	// in its original order.
	oneForOne := true
	for _, s := range c.steps {
		oneForOne = oneForOne && s.oneForOne()
	}
	if oneForOne {
		nonEmpty := c.batches
		require.Len(t, res, len(nonEmpty), "case %+v", c)
		for i, b := range res {
			require.Len(t, b, len(nonEmpty[i]), "case %+v", c)
			for j, p := range b {
				require.True(t, strings.HasPrefix(string(p.AsBytes()), nonEmpty[i][j]), "batch %v index %v holds %q, case %+v", i, j, p.AsBytes(), c)
			}
		}
	}
}

func randomChainCase(r *rand.Rand) chainCase {
	c := chainCase{seed: r.Uint64(), preFailed: map[string]bool{}}
	for i, n := 0, r.Intn(7); i < n; i++ {
		c.steps = append(c.steps, chainStep(r.Intn(int(stepKinds))))
	}
	id := 0
	for i, n := 0, 1+r.Intn(3); i < n; i++ {
		var b []string
		for j, m := 0, 1+r.Intn(6); j < m; j++ {
			content := fmt.Sprintf("m%v", id)
			id++
			if r.Intn(6) == 0 {
				c.preFailed[content] = true
			}
			b = append(b, content)
		}
		c.batches = append(c.batches, b)
	}
	return c
}

func TestExecuteAllSkippingFailedRandomChains(t *testing.T) {
	r := rand.New(rand.NewSource(705))
	for i := 0; i < 5000; i++ {
		checkChainProperties(t, randomChainCase(r))
	}
}

// One for one chains are generated separately so that the ordering property
// is exercised often.
func TestExecuteAllSkippingFailedRandomOneForOneChains(t *testing.T) {
	r := rand.New(rand.NewSource(461))
	for i := 0; i < 2000; i++ {
		c := randomChainCase(r)
		for j := range c.steps {
			c.steps[j] = chainStep(r.Intn(2))
		}
		checkChainProperties(t, c)
	}
}

func FuzzExecuteAllSkippingFailed(f *testing.F) {
	f.Add([]byte{1, 3}, []byte{3}, uint64(1), uint16(2))
	f.Add([]byte{1, 0, 1, 4, 3}, []byte{2, 5, 1}, uint64(7), uint16(0))
	f.Add([]byte{4, 1, 5, 1, 3, 6}, []byte{6, 6}, uint64(99), uint16(0xffff))
	f.Add([]byte{2, 2, 2}, []byte{1, 1, 1}, uint64(3), uint16(5))

	f.Fuzz(func(t *testing.T, steps, batchSizes []byte, seed uint64, preFailedMask uint16) {
		if len(steps) > 10 || len(batchSizes) == 0 || len(batchSizes) > 4 {
			t.Skip()
		}
		c := chainCase{seed: seed, preFailed: map[string]bool{}}
		expansions := 0
		for _, s := range steps {
			step := chainStep(s % byte(stepKinds))
			if step == stepExpand {
				// Bound the growth of the batch.
				if expansions++; expansions > 4 {
					step = stepMap
				}
			}
			c.steps = append(c.steps, step)
		}
		id := 0
		for _, size := range batchSizes {
			var b []string
			for j := 0; j < 1+int(size%8); j++ {
				content := fmt.Sprintf("m%v", id)
				if preFailedMask&(1<<(id%16)) != 0 && id < 16 {
					c.preFailed[content] = true
				}
				id++
				b = append(b, content)
			}
			c.batches = append(c.batches, b)
		}
		checkChainProperties(t, c)
	})
}

//------------------------------------------------------------------------------

func benchExecuteAllBatch(b *testing.B, ctx context.Context, size, failed int) {
	b.Helper()
	procs := []processor.V1{noopProc{}, noopProc{}, noopProc{}}
	msg := make(message.Batch, size)
	for i := range msg {
		msg[i] = newPart("hello world")
		if i < failed {
			msg[i].ErrorSet(errors.New("failed"))
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := processor.ExecuteAll(ctx, procs, msg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecuteAllBatch100NonStrict(b *testing.B) {
	benchExecuteAllBatch(b, b.Context(), 100, 0)
}

// A strict batch with no failures pays for one pass over the batch for each
// processor and allocates nothing more than the default path.
func BenchmarkExecuteAllBatch100StrictNoFailures(b *testing.B) {
	benchExecuteAllBatch(b, processor.WithStrict(b.Context()), 100, 0)
}

func BenchmarkExecuteAllBatch100StrictOneFailure(b *testing.B) {
	benchExecuteAllBatch(b, processor.WithStrict(b.Context()), 100, 1)
}
