// Copyright 2026 Redpanda Data, Inc.

package transaction

import (
	"context"
	"errors"
	"fmt"

	"github.com/redpanda-data/benthos/v4/internal/batch"
	"github.com/redpanda-data/benthos/v4/internal/message"
)

// Tracked is a transaction type that adds identifying tags to messages such
// that an error returned resulting from multiple transaction messages can be
// reduced.
type Tracked struct {
	msg   message.Batch
	group *message.SortGroup
	ackFn func(context.Context, error) error
}

// NewTracked creates a transaction from a message batch and a response channel.
// The message is tagged with an identifier for the transaction, and if an error
// is returned from a downstream component that merged messages from other
// transactions the tag can be used in order to determine whether the message
// owned by this transaction succeeded.
func NewTracked(msg message.Batch, ackFn func(context.Context, error) error) *Tracked {
	group, trackedMsg := message.NewSortGroup(msg)
	return &Tracked{
		msg:   trackedMsg,
		group: group,
		ackFn: ackFn,
	}
}

// Message returns the message owned by this transaction.
func (t *Tracked) Message() message.Batch {
	return t.msg
}

func (t *Tracked) getResFromGroup(walkable *batch.Error) error {
	// We're faced with a batch error. However, there's a chance that the
	// messages failed in the batch were not sourced from this transaction due
	// to batching, archiving, etc.
	//
	// Therefore, we can be cheeky, poke around, and if we both can verify that
	// all of our messages are represented in this batch error and also that
	// they are all nil within it then we can safely say that the parts making
	// up this transaction are safe to acknowledge.
	remainingIndexes := make(map[int]struct{}, t.msg.Len())
	for i := 0; i < t.msg.Len(); i++ {
		remainingIndexes[i] = struct{}{}
	}

	// The whole of the errored batch is walked, as a message of this
	// transaction can be behind several of its messages when a processor has
	// expanded it, and any one of those may have failed.
	var res error
	walkable.WalkPartsBySource(t.group, t.msg, func(index int, p *message.Part, err error) bool {
		if err != nil {
			res = err
			return false
		}
		delete(remainingIndexes, index)
		return true
	})
	if res != nil {
		return res
	}

	if len(remainingIndexes) > 0 {
		return errors.Unwrap(walkable)
	}
	return nil
}

func (t *Tracked) resFromError(err error) error {
	if err != nil {
		var walkable *batch.Error
		if errors.As(err, &walkable) {
			err = t.getResFromGroup(walkable)
		}
	}
	return err
}

// Ack provides a response to the upstream service from an error.
func (t *Tracked) Ack(ctx context.Context, err error) error {
	return t.ackFn(ctx, t.resFromError(err))
}

// UnattributableFailure inspects a batch that was formed from the messages of
// the given transactions, for use under strict error handling where a message
// that has failed a processing step is rejected rather than written.
//
// A non-nil error is returned when the batch holds a failed message and one or
// more of the transactions can no longer be traced to the messages of the
// batch, as is the case once batch processors have combined or removed
// messages. A rejection of the failed message further downstream could not
// then be attributed to the transactions it applies to: those that cannot be
// traced would be treated as failed after their messages had been written,
// and be written again each time they are delivered. The batch is instead to
// be dropped and every transaction rejected with the error.
//
// When every transaction can still be traced the rejection can be attributed
// precisely, and nil is returned.
func UnattributableFailure(b message.Batch, pending []*Tracked) error {
	var sampleErr error
	failed := 0
	for _, p := range b {
		if err := p.ErrorGet(); err != nil {
			if sampleErr == nil {
				sampleErr = err
			}
			failed++
		}
	}
	if failed == 0 {
		return nil
	}
	// Record, in a single pass over the batch, which messages of each
	// transaction it can be traced to.
	seen := make(map[*message.SortGroup][]bool, len(pending))
	remaining := 0
	for _, t := range pending {
		seen[t.group] = make([]bool, t.msg.Len())
		remaining += t.msg.Len()
	}
	for _, p := range b {
		message.WalkSortGroups(p, func(g *message.SortGroup, index int) {
			if s, ok := seen[g]; ok && index >= 0 && index < len(s) && !s[index] {
				s[index] = true
				remaining--
			}
		})
	}
	if remaining > 0 {
		return fmt.Errorf("rejected a batch in which %v message(s) failed a processing step and the remaining messages can no longer be attributed to their source: %w", failed, sampleErr)
	}
	return nil
}
