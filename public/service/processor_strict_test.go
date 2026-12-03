// Copyright 2026 Redpanda Data, Inc.

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

type ownedTestProc struct {
	fn func(message.Batch) []message.Batch
}

func (p ownedTestProc) ProcessBatch(_ context.Context, b message.Batch) ([]message.Batch, error) {
	return p.fn(b), nil
}

func (ownedTestProc) Close(context.Context) error { return nil }

func executeProcessorsFixture() []*OwnedProcessor {
	failB := ownedTestProc{fn: func(b message.Batch) []message.Batch {
		for _, p := range b {
			if string(p.AsBytes()) == "b" {
				p.ErrorSet(errors.New("b failed"))
			}
		}
		return []message.Batch{b}
	}}
	suffix := ownedTestProc{fn: func(b message.Batch) []message.Batch {
		out := make(message.Batch, len(b))
		for i, p := range b {
			np := p.ShallowCopy()
			np.SetBytes([]byte(string(p.AsBytes()) + "!"))
			out[i] = np
		}
		return []message.Batch{out}
	}}
	return []*OwnedProcessor{{p: failB}, {p: suffix}}
}

func describePublicBatches(t *testing.T, batches []MessageBatch) [][]string {
	t.Helper()
	out := make([][]string, len(batches))
	for i, b := range batches {
		for _, m := range b {
			raw, err := m.AsBytes()
			require.NoError(t, err)
			content := string(raw)
			if m.GetError() != nil {
				content = "!" + content
			}
			out[i] = append(out[i], content)
		}
	}
	return out
}

func executeProcessorsInput() MessageBatch {
	return MessageBatch{NewMessage([]byte("a")), NewMessage([]byte("b")), NewMessage([]byte("c"))}
}

// By default ExecuteProcessors continues to run processors on a message that
// has failed.
func TestExecuteProcessorsDefaultContinuesAfterFailure(t *testing.T) {
	res, err := ExecuteProcessors(t.Context(), executeProcessorsFixture(), executeProcessorsInput())
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a!", "!b!", "c!"}}, describePublicBatches(t, res))
}

// When the context comes from a stream with strict error handling a failed
// message skips the remaining processors, wherever it is in the batch.
func TestExecuteProcessorsStrictSkipsFailedMessages(t *testing.T) {
	res, err := ExecuteProcessors(processor.WithStrict(t.Context()), executeProcessorsFixture(), executeProcessorsInput())
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"a!", "!b", "c!"}}, describePublicBatches(t, res))
}

func TestExecuteProcessorsStrictNoProcessors(t *testing.T) {
	in := executeProcessorsInput()
	res, err := ExecuteProcessors(processor.WithStrict(t.Context()), nil, in)
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Same(t, in[0], res[0][0])
}
