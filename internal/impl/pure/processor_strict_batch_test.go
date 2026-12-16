// Copyright 2026 Redpanda Data, Inc.

package pure_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

// These tests run real processors over batches of several messages under
// strict error handling, where the failed message is not always the first of
// its batch.

func strictExecBatch(t *testing.T, procs []processor.V1, in ...string) [][]string {
	t.Helper()
	return execBatch(t, processor.WithStrict(t.Context()), procs, in...)
}

func execBatch(t *testing.T, ctx context.Context, procs []processor.V1, in ...string) [][]string {
	t.Helper()
	parts := make([][]byte, len(in))
	for i, s := range in {
		parts[i] = []byte(s)
	}
	msgs, err := processor.ExecuteAll(ctx, procs, message.QuickBatch(parts))
	require.NoError(t, err)
	return describeBatches(msgs)
}

// describeBatches renders batches as content, with failed messages marked by
// a leading exclamation mark.
func describeBatches(msgs []message.Batch) [][]string {
	out := make([][]string, len(msgs))
	for i, b := range msgs {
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

// failOn returns a mapping that fails the given values and prefixes the rest.
func failOn(t *testing.T, value, prefix string) processor.V1 {
	t.Helper()
	return mustProc(t, `
mapping: |
  root = if content().string() == "`+value+`" { throw("boom") } else { "`+prefix+`" + content().string() }
`)
}

// A failed message in the middle of a batch is not folded into an archive by a
// later processor.
func TestStrictBatchFailedMessageNotArchived(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		failOn(t, "2", "ok-"),
		mustProc(t, `
archive:
  format: lines
`),
	}, "1", "2", "3")

	assert.Equal(t, [][]string{{"ok-1\nok-3", "!2"}}, out)
}

// A failed message is not rewritten by a later mapping and then expanded into
// nothing, which previously lost it without a rejection.
func TestStrictBatchFailedMessageNotDropped(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
mapping: |
  root = if content().string() == "2" { throw("boom") } else { {"items": ["a-" + content().string(), "b-" + content().string()]} }
`),
		mustProc(t, `
mapping: |
  root = this.items.or([])
`),
		mustProc(t, `
unarchive:
  format: json_array
`),
	}, "1", "2", "3")

	assert.Equal(t, [][]string{{`"a-1"`, `"b-1"`, `"a-3"`, `"b-3"`, "!2"}}, out)
}

// When the first message of a batch fails the messages behind it are still
// processed.
func TestStrictBatchHealthyMessagesBehindFailedFirst(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		failOn(t, "1", ""),
		mustProc(t, `
mapping: |
  root = "processed-" + content().string()
`),
	}, "1", "2", "3")

	assert.Equal(t, [][]string{{"!1", "processed-2", "processed-3"}}, out)
}

// A standalone catch is not given a failed message, wherever that message sits
// in its batch.
func TestStrictBatchCatchNeverReceivesFailed(t *testing.T) {
	for _, target := range []string{"1", "2", "3"} {
		t.Run("fail "+target, func(t *testing.T) {
			out := strictExecBatch(t, []processor.V1{
				failOn(t, target, ""),
				mustProc(t, `
catch:
  - mapping: 'root = "caught"'
`),
			}, "1", "2", "3")

			require.Len(t, out, 1)
			for _, c := range out[0] {
				assert.NotEqual(t, "caught", c)
			}
			assert.Contains(t, out[0], "!"+target)
		})
	}
}

// Functions that describe the batch count only the messages that have not
// failed.
func TestStrictBatchBloblangBatchFunctionsSeeHealthyOnly(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		failOn(t, "2", ""),
		mustProc(t, `
mapping: |
  root = "%s:index=%d:size=%d".format(content().string(), batch_index(), batch_size())
`),
	}, "1", "2", "3")

	assert.Equal(t, [][]string{{"1:index=0:size=2", "!2", "3:index=1:size=2"}}, out)
}

// Grouping forms groups from the messages that have not failed.
func TestStrictBatchGroupByValue(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		failOn(t, "b1", ""),
		mustProc(t, `
group_by_value:
  value: ${! content().slice(0, 1) }
`),
		mustProc(t, `
archive:
  format: lines
`),
	}, "a1", "b1", "a2", "b2", "b3")

	assert.Equal(t, [][]string{{"a1\na2", "!b1"}, {"b2\nb3"}}, out)
}

// A failure inside one group of a group_by leaves the rest of that group and
// the other groups processed.
func TestStrictBatchGroupByChildFailure(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
group_by:
  - check: content().has_prefix("a")
    processors:
      - mapping: |
          root = if content().string() == "a2" { throw("boom") } else { content().string() + "-A" }
      - archive:
          format: lines
  - check: content().has_prefix("b")
    processors:
      - archive:
          format: lines
`),
	}, "a1", "b1", "a2", "b2", "a3")

	assert.Equal(t, [][]string{{"a1-A\na3-A", "!a2"}, {"b1\nb2"}}, out)
}

// A branch maps each result back onto the message it came from, including
// when a child processor fails a message in the middle of the batch.
func TestStrictBatchBranchStaysAligned(t *testing.T) {
	for _, target := range []string{"1", "2", "3"} {
		t.Run("fail "+target, func(t *testing.T) {
			out := strictExecBatch(t, []processor.V1{
				mustProc(t, `
mapping: 'root = {"id": content().string()}'
`),
				mustProc(t, `
branch:
  request_map: 'root = this.id'
  processors:
    - mapping: |
        root = if content().string() == "`+target+`" { throw("boom") } else { content().string() }
    - mapping: 'root = "enriched-" + content().string()'
  result_map: 'root.result = content().string()'
`),
			}, "1", "2", "3")

			require.Len(t, out, 1)
			require.Len(t, out[0], 3)
			for i, id := range []string{"1", "2", "3"} {
				if id == target {
					assert.Equal(t, `!{"id":"`+id+`"}`, out[0][i], "the failed message is flagged and not enriched")
				} else {
					assert.JSONEq(t, `{"id":"`+id+`","result":"enriched-`+id+`"}`, out[0][i], "each message receives its own result")
				}
			}
		})
	}
}

// A branch stays aligned when a child processor returns each message as a
// batch of its own, which keeps the number of messages but not the batch.
func TestStrictBatchBranchStaysAlignedAfterSplit(t *testing.T) {
	for _, target := range []string{"1", "2", "3"} {
		t.Run("fail "+target, func(t *testing.T) {
			out := strictExecBatch(t, []processor.V1{
				mustProc(t, `
mapping: 'root = {"id": content().string()}'
`),
				mustProc(t, `
branch:
  request_map: 'root = this.id'
  processors:
    - mapping: |
        root = if content().string() == "`+target+`" { throw("boom") } else { content().string() }
    - split:
        size: 1
    - mapping: 'root = "enriched-" + content().string()'
  result_map: 'root.result = content().string()'
`),
			}, "1", "2", "3")

			require.Len(t, out, 1)
			require.Len(t, out[0], 3)
			for i, id := range []string{"1", "2", "3"} {
				if id == target {
					assert.Equal(t, `!{"id":"`+id+`"}`, out[0][i], "the failed message is flagged and not enriched")
				} else {
					assert.JSONEq(t, `{"id":"`+id+`","result":"enriched-`+id+`"}`, out[0][i], "each message receives its own result")
				}
			}
		})
	}
}

// Child processors that change the number of messages and then restore it
// leave a failed message out of position. The branch reports that as an
// alignment error rather than mapping results onto the wrong messages.
func TestStrictBatchBranchRejectsMovedFailedMessage(t *testing.T) {
	for _, target := range []string{"1", "2"} {
		t.Run("fail "+target, func(t *testing.T) {
			out := strictExecBatch(t, []processor.V1{
				mustProc(t, `
mapping: 'root = {"id": content().string()}'
`),
				mustProc(t, `
branch:
  request_map: 'root = this.id'
  processors:
    - mapping: |
        root = if content().string() == "`+target+`" { throw("boom") } else { content().string() }
    - archive:
        format: lines
    - unarchive:
        format: lines
    - mapping: 'root = "enriched-" + content().string()'
  result_map: 'root.result = content().string()'
`),
			}, "1", "2", "3")

			require.Len(t, out, 1)
			assert.Equal(t, []string{`!{"id":"1"}`, `!{"id":"2"}`, `!{"id":"3"}`}, out[0], "no message is given a result and all are flagged")
		})
	}
}

// When the failed message is the last of the batch it stays in position
// through the same processors, so the branch succeeds for the others.
func TestStrictBatchBranchFailedMessageLastStaysAligned(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
mapping: 'root = {"id": content().string()}'
`),
		mustProc(t, `
branch:
  request_map: 'root = this.id'
  processors:
    - mapping: |
        root = if content().string() == "3" { throw("boom") } else { content().string() }
    - archive:
        format: lines
    - unarchive:
        format: lines
    - mapping: 'root = "enriched-" + content().string()'
  result_map: 'root.result = content().string()'
`),
	}, "1", "2", "3")

	require.Len(t, out, 1)
	require.Len(t, out[0], 3)
	assert.JSONEq(t, `{"id":"1","result":"enriched-1"}`, out[0][0])
	assert.JSONEq(t, `{"id":"2","result":"enriched-2"}`, out[0][1])
	assert.Equal(t, `!{"id":"3"}`, out[0][2])
}

// A workflow is built on branches and keeps results aligned in the same way.
func TestStrictBatchWorkflowStaysAligned(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
mapping: 'root = {"id": content().string()}'
`),
		mustProc(t, `
workflow:
  meta_path: ""
  branches:
    first:
      request_map: 'root = this.id'
      processors:
        - mapping: |
            root = if content().string() == "2" { throw("boom") } else { "first-" + content().string() }
      result_map: 'root.first = content().string()'
    second:
      request_map: 'root = this.id'
      processors:
        - mapping: 'root = "second-" + content().string()'
      result_map: 'root.second = content().string()'
`),
	}, "1", "2", "3")

	require.Len(t, out, 1)
	require.Len(t, out[0], 3)
	assert.JSONEq(t, `{"id":"1","first":"first-1","second":"second-1"}`, out[0][0])
	assert.JSONEq(t, `{"id":"3","first":"first-3","second":"second-3"}`, out[0][2])
	assert.Contains(t, out[0][1], `"id":"2"`)
	assert.NotContains(t, out[0][1], "first-")
}

// A switch case runs its processors on the messages that have not failed.
func TestStrictBatchSwitch(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
switch:
  - check: content().has_prefix("a")
    processors:
      - mapping: |
          root = if content().string() == "a2" { throw("boom") } else { content().string() }
      - mapping: 'root = content().uppercase()'
  - processors:
      - mapping: 'root = content().string() + "-default"'
`),
	}, "a1", "b1", "a2", "a3")

	assert.Equal(t, [][]string{{"A1", "b1-default", "!a2", "A3"}}, out)
}

// The processors, for_each, while and parallel processors all pass the strict
// signal on to their children.
func TestStrictBatchNestedExecution(t *testing.T) {
	children := `
    - mapping: |
        root = if content().string() == "2" { throw("boom") } else { content().string() }
    - mapping: 'root = "done-" + content().string()'
`
	tests := map[string]string{
		"processors": `
processors:` + children,
		"for_each": `
for_each:` + children,
		"parallel": `
parallel:
  cap: 2
  processors:` + children,
		"while": `
while:
  check: 'false'
  at_least_once: true
  processors:` + children,
	}
	for name, conf := range tests {
		t.Run(name, func(t *testing.T) {
			out := strictExecBatch(t, []processor.V1{mustProc(t, conf)}, "1", "2", "3")
			assert.Equal(t, [][]string{{"done-1", "!2", "done-3"}}, out)
		})
	}
}

// A while loop makes its check against the messages that have not failed, as
// a failed message skips the child processors and can no longer change. The
// healthy messages complete the loop, whichever message fails and whenever.
func TestStrictBatchWhileIgnoresFailedMessagesInCheck(t *testing.T) {
	loop := func(failOn string) processor.V1 {
		return mustProc(t, `
while:
  check: '!content().string().has_suffix("!!!")'
  processors:
    - mapping: |
        root = if content().string() == "`+failOn+`" { throw("boom") } else { content().string() + "!" }
`)
	}

	t.Run("first message fails on the first pass", func(t *testing.T) {
		out := strictExecBatch(t, []processor.V1{loop("1")}, "1", "2", "3")
		assert.Equal(t, [][]string{{"!1", "2!!!", "3!!!"}}, out)
	})
	t.Run("first message fails on a later pass", func(t *testing.T) {
		out := strictExecBatch(t, []processor.V1{loop("1!")}, "1", "2", "3")
		assert.Equal(t, [][]string{{"!1!", "2!!!", "3!!!"}}, out)
	})
	t.Run("a later message fails", func(t *testing.T) {
		out := strictExecBatch(t, []processor.V1{loop("2!!")}, "1", "2", "3")
		assert.Equal(t, [][]string{{"1!!!", "!2!!", "3!!!"}}, out)
	})
}

// A while loop ends when every message has failed, rather than looping on
// messages that can no longer change.
func TestStrictBatchWhileEndsWhenAllMessagesFail(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
while:
  check: 'true'
  processors:
    - mapping: 'root = throw("boom")'
`),
	}, "1", "2")

	assert.Equal(t, [][]string{{"!1", "!2"}}, out)
}

// A message expanded inside a try block is followed per message, so one failed
// child neither stops its siblings nor continues through the block itself.
func TestStrictBatchTryWithExpansion(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
try:
  - unarchive:
      format: json_array
  - mapping: |
      root = if this == "b" { throw("boom") } else { this }
  - mapping: 'root = "done-" + content().string()'
`),
	}, `["a","b","c"]`, `["b","d"]`)

	assert.Equal(t, [][]string{{`done-a`, `!"b"`, `done-c`, `!"b"`, `done-d`}}, out)
}

// The catch processors of a try_catch are given only the messages that
// failed, and not the healthy messages that share a batch with them after an
// expansion.
func TestTryCatchWithExpansionCatchesOnlyFailed(t *testing.T) {
	conf := `
try_catch:
  processors:
    - unarchive:
        format: json_array
    - mapping: |
        root = if this == "b" { throw("boom") } else { this }
    - mapping: 'root = "done-" + content().string()'
  catch:
    - mapping: 'root = "caught: " + @error.what'
`
	expect := [][]string{{"done-a", "caught: failed assignment (line 1): boom", "done-c", "caught: failed assignment (line 1): boom", "done-d"}}

	t.Run("strict", func(t *testing.T) {
		assert.Equal(t, expect, strictExecBatch(t, []processor.V1{mustProc(t, conf)}, `["a","b","c"]`, `["b","d"]`))
	})
	t.Run("default", func(t *testing.T) {
		assert.Equal(t, expect, execBatch(t, t.Context(), []processor.V1{mustProc(t, conf)}, `["a","b","c"]`, `["b","d"]`))
	})
}

// With no catch processors a try_catch clears the failure of the failed
// messages alone and records the error in their metadata.
func TestTryCatchWithExpansionEmptyCatch(t *testing.T) {
	procs := []processor.V1{
		mustProc(t, `
try_catch:
  processors:
    - unarchive:
        format: json_array
    - mapping: |
        root = if this == "b" { throw("boom") } else { this }
`),
		mustProc(t, `
mapping: 'root = content().string() + "|" + (@error.what | "no error")'
`),
	}
	out := strictExecBatch(t, procs, `["a","b"]`)
	assert.Equal(t, [][]string{{`a|no error`, `"b"|failed assignment (line 1): boom`}}, out)
}

// A message that fails inside the catch processors of a try_catch stays
// failed, and its siblings are unaffected.
func TestTryCatchWithExpansionFailingCatch(t *testing.T) {
	out := strictExecBatch(t, []processor.V1{
		mustProc(t, `
try_catch:
  processors:
    - unarchive:
        format: json_array
    - mapping: |
        root = if this == "b" || this == "c" { throw("boom") } else { this }
  catch:
    - mapping: |
        root = if this == "c" { throw("catch failed") } else { "recovered-" + this }
    - mapping: 'root = content().string() + "!"'
`),
	}, `["a","b","c"]`)

	assert.Equal(t, [][]string{{`a`, `recovered-b!`, `!"c"`}}, out)
}

// The cached processor executes its children through the public
// ExecuteProcessors function, which also honours strict error handling.
func TestStrictBatchCachedProcessor(t *testing.T) {
	pConf, err := testutil.ProcessorFromYAML(`
cached:
  cache: foocache
  key: ${! content() }
  processors:
    - mapping: |
        root = if content().string() == "2" { throw("boom") } else { content().string() }
    - mapping: 'root = "done-" + content().string()'
`)
	require.NoError(t, err)

	mgr := mock.NewManager()
	mgr.Caches["foocache"] = map[string]mock.CacheItem{}
	proc, err := mgr.NewProcessor(pConf)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proc.Close(t.Context()) })

	out := strictExecBatch(t, []processor.V1{proc}, "1", "2", "3")
	assert.Equal(t, [][]string{{"done-1", "!2", "done-3"}}, out)
}

// Under strict error handling the cached processor does not store the result
// of a message that failed, so that it is processed again when it is next
// delivered rather than being served from the cache as a healthy message.
func TestStrictBatchCachedProcessorDoesNotCacheFailures(t *testing.T) {
	pConf, err := testutil.ProcessorFromYAML(`
cached:
  cache: foocache
  key: ${! content() }
  processors:
    - mapping: |
        root = if content().string() == "2" { throw("boom") } else { content().string() }
    - mapping: 'root = "done-" + content().string()'
`)
	require.NoError(t, err)

	mgr := mock.NewManager()
	mgr.Caches["foocache"] = map[string]mock.CacheItem{}
	proc, err := mgr.NewProcessor(pConf)
	require.NoError(t, err)
	t.Cleanup(func() { _ = proc.Close(t.Context()) })

	for range 2 {
		out := strictExecBatch(t, []processor.V1{proc}, "1", "2")
		assert.Equal(t, [][]string{{"done-1", "!2"}}, out, "the failed message fails again on its next delivery")
	}
	assert.Contains(t, mgr.Caches["foocache"], "1")
	assert.NotContains(t, mgr.Caches["foocache"], "2")
}

// Without strict error handling a batch with a failed message behaves as it
// always has: later processors still run on the failed message.
func TestNonStrictBatchUnchanged(t *testing.T) {
	out := execBatch(t, t.Context(), []processor.V1{
		failOn(t, "2", "ok-"),
		mustProc(t, `
archive:
  format: lines
`),
	}, "1", "2", "3")

	assert.Equal(t, [][]string{{"ok-1\n2\nok-3"}}, out)
}
