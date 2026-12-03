// Copyright 2026 Redpanda Data, Inc.

package pure

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

// duplicatingFailProc fails a message and returns it twice, as copies that
// share their underlying data.
type duplicatingFailProc struct{}

func (duplicatingFailProc) ProcessBatch(_ context.Context, b message.Batch) ([]message.Batch, error) {
	out := make(message.Batch, 0, len(b)*2)
	for _, p := range b {
		p.ErrorSet(errors.New("boom"))
		out = append(out, p, message.WithContext(message.GetContext(p), p))
	}
	return []message.Batch{out}, nil
}

func (duplicatingFailProc) Close(context.Context) error { return nil }

// Failed messages that share their underlying data have their failure moved
// into metadata once, and the catch stage handles each of them.
func TestTryCatchFailedMessagesSharingData(t *testing.T) {
	tc := newTryCatchProc([]processor.V1{duplicatingFailProc{}}, nil, tcDefaultErrorMeta)

	res, err := tc.ProcessBatch(processor.TestBatchProcContext(t.Context(), nil, nil), message.QuickBatch([][]byte{[]byte("a")}))
	require.NoError(t, err)
	require.Len(t, res, 1)
	require.Len(t, res[0], 2)

	for _, p := range res[0] {
		assert.NoError(t, p.ErrorGet())
		v, ok := p.MetaGetMut(tcDefaultErrorMeta)
		require.True(t, ok)
		assert.Equal(t, map[string]any{"what": "boom"}, v)
	}
}
