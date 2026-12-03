// Copyright 2026 Redpanda Data, Inc.

package pure_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"

	_ "github.com/redpanda-data/benthos/v4/internal/impl/pure"
)

func sourceContextProc(t *testing.T, conf string) processor.V1 {
	t.Helper()
	pConf, err := testutil.ProcessorFromYAML(conf)
	require.NoError(t, err)
	p, err := mock.NewManager().NewProcessor(pConf)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close(t.Context()) })
	return p
}

// runWithSources runs processors over a tagged batch and returns, for each
// resulting message, its content and the index of the source message that its
// context identifies.
func runWithSources(t *testing.T, procs []processor.V1, contents ...string) ([][]string, []message.Batch) {
	t.Helper()
	parts := make([][]byte, len(contents))
	for i, c := range contents {
		parts[i] = []byte(c)
	}
	group, in := message.NewSortGroup(message.QuickBatch(parts))

	res, err := processor.ExecuteAll(t.Context(), procs, in)
	require.NoError(t, err)

	out := make([][]string, len(res))
	for i, b := range res {
		for _, p := range b {
			out[i] = append(out[i], fmt.Sprintf("%s=%d", p.AsBytes(), group.GetIndex(p)))
		}
	}
	return out, res
}

// A message keeps the identity of its source through processors that remove
// or regroup the messages of a batch. A failure of a message later on is
// attributed to its source by this identity, so a mismatch causes the wrong
// message to be retried and the failed one to be acknowledged.
func TestProcessorsKeepSourceIdentity(t *testing.T) {
	tests := []struct {
		name   string
		procs  []string
		expect [][]string
	}{
		{
			name: "mapping that deletes the first message",
			procs: []string{`
mapping: 'root = if content().string() == "a" { deleted() } else { content().string() }'
`},
			expect: [][]string{{"b=1", "c=2", "d=3"}},
		},
		{
			name: "mapping that deletes a middle message",
			procs: []string{`
mapping: 'root = if content().string() == "b" { deleted() } else { content().uppercase() }'
`},
			expect: [][]string{{"A=0", "C=2", "D=3"}},
		},
		{
			name: "mutation that deletes",
			procs: []string{`
mutation: 'root = if content().string() == "c" { deleted() }'
`},
			expect: [][]string{{"a=0", "b=1", "d=3"}},
		},
		{
			name: "split",
			procs: []string{`
split:
  size: 2
`},
			expect: [][]string{{"a=0", "b=1"}, {"c=2", "d=3"}},
		},
		{
			name: "split to single messages then a mapping",
			procs: []string{`
split:
  size: 1
`, `
mapping: 'root = content().uppercase()'
`},
			expect: [][]string{{"A=0"}, {"B=1"}, {"C=2"}, {"D=3"}},
		},
		{
			name: "group_by_value",
			procs: []string{`
group_by_value:
  value: ${! if ["a","c"].contains(content().string()) { "x" } else { "y" } }
`},
			expect: [][]string{{"a=0", "c=2"}, {"b=1", "d=3"}},
		},
		{
			name: "delete then split then delete",
			procs: []string{`
mapping: 'root = if content().string() == "a" { deleted() } else { content().string() }'
`, `
split:
  size: 2
`, `
mapping: 'root = if content().string() == "c" { deleted() } else { content().string() }'
`},
			expect: [][]string{{"b=1"}, {"d=3"}},
		},
		{
			name: "select_parts",
			procs: []string{`
select_parts:
  parts: [ 3, 1 ]
`},
			expect: [][]string{{"d=3", "b=1"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var procs []processor.V1
			for _, conf := range test.procs {
				procs = append(procs, sourceContextProc(t, conf))
			}
			out, _ := runWithSources(t, procs, "a", "b", "c", "d")
			assert.Equal(t, test.expect, out)
		})
	}
}

// The number of messages an archive was made from is carried in the context
// of the archive and is used to count the messages an output has sent.
func TestArchiveKeepsCollapsedCount(t *testing.T) {
	_, res := runWithSources(t, []processor.V1{sourceContextProc(t, `
archive:
  format: lines
`)}, "a", "b", "c")

	require.Len(t, res, 1)
	require.Len(t, res[0], 1)
	assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
}

// Expanding an archive again gives messages that each count for one.
func TestArchiveThenUnarchiveCollapsedCount(t *testing.T) {
	_, res := runWithSources(t, []processor.V1{
		sourceContextProc(t, `
archive:
  format: json_array
`),
		sourceContextProc(t, `
unarchive:
  format: json_array
`),
	}, `"a"`, `"b"`, `"c"`)

	require.Len(t, res, 1)
	require.Len(t, res[0], 3)
	assert.Equal(t, 3, batch.MessageCollapsedCount(res[0]))
}
