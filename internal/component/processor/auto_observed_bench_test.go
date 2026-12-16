// Copyright 2026 Redpanda Data, Inc.

package processor_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/redpanda-data/benthos/v4/internal/component/processor"
	"github.com/redpanda-data/benthos/v4/internal/manager/mock"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

type passThroughBatched struct{}

func (passThroughBatched) ProcessBatch(_ *processor.BatchProcContext, b message.Batch) ([]message.Batch, error) {
	return []message.Batch{b}, nil
}

func (passThroughBatched) Close(context.Context) error { return nil }

func BenchmarkAutoObservedBatched(b *testing.B) {
	for _, size := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("n=%d", size), func(b *testing.B) {
			proc := processor.NewAutoObservedBatchedProcessor("foo", passThroughBatched{}, mock.NewManager())
			parts := make([][]byte, size)
			for i := range parts {
				parts[i] = []byte("hello world")
			}
			batch := message.QuickBatch(parts)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := proc.ProcessBatch(ctx, batch); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
