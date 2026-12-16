// Copyright 2026 Redpanda Data, Inc.

package policy_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/batch/policy"
	"github.com/redpanda-data/benthos/v4/internal/batch/policy/batchconfig"
	"github.com/redpanda-data/benthos/v4/internal/component/testutil"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"

	_ "github.com/redpanda-data/benthos/v4/internal/impl/pure"
)

func flushArchived(t *testing.T, strict bool, failed map[int]bool, contents ...string) []string {
	t.Helper()

	mgr := mock.NewManager()
	mgr.StrictMode = strict

	conf := batchconfig.NewConfig()
	conf.Count = len(contents)
	for _, procYAML := range []string{`
mapping: 'root = content().uppercase()'
`, `
archive:
  format: lines
`} {
		procConf, err := testutil.ProcessorFromYAML(procYAML)
		require.NoError(t, err)
		conf.Processors = append(conf.Processors, procConf)
	}

	pol, err := policy.New(conf, mgr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pol.Close(t.Context())) })

	for i, c := range contents {
		p := message.NewPart([]byte(c))
		if failed[i] {
			p.ErrorSet(errors.New("failed " + c))
		}
		pol.Add(p)
	}

	// The context given to Flush carries no strict signal, as is the case
	// for every caller: the policy applies it from its manager.
	res, err := pol.Flush(t.Context())
	require.NoError(t, err)

	out := make([]string, len(res))
	for i, p := range res {
		out[i] = string(p.AsBytes())
		if p.ErrorGet() != nil {
			out[i] = "!" + out[i]
		}
	}
	return out
}

// Under strict error handling the batch processors of a policy are not given
// a message that has failed, which is flushed untouched alongside the result.
func TestPolicyStrictProcessorsSkipFailedMessages(t *testing.T) {
	assert.Equal(t, []string{"A\nC", "!b"}, flushArchived(t, true, map[int]bool{1: true}, "a", "b", "c"))
	assert.Equal(t, []string{"B\nC", "!a"}, flushArchived(t, true, map[int]bool{0: true}, "a", "b", "c"))
	assert.Equal(t, []string{"!a", "!b"}, flushArchived(t, true, map[int]bool{0: true, 1: true}, "a", "b"))
	assert.Equal(t, []string{"A\nB"}, flushArchived(t, true, nil, "a", "b"))
}

// By default the batch processors run on every message.
func TestPolicyNonStrictProcessorsUnchanged(t *testing.T) {
	assert.Equal(t, []string{"A\nB\nC"}, flushArchived(t, false, map[int]bool{1: true}, "a", "b", "c"))
}
