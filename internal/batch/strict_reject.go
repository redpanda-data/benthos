// Copyright 2026 Redpanda Data, Inc.

package batch

import (
	"context"
	"errors"
	"fmt"

	"github.com/redpanda-data/benthos/v4/internal/message"
)

// StrictRejection describes the messages of a batch that are rejected under
// strict error handling because they have failed a processing step.
type StrictRejection struct {
	// Forward holds the messages that have not failed, in their original
	// order. It is empty when every message of the batch was rejected.
	Forward message.Batch

	// Rejected is the number of messages that were rejected.
	Rejected int

	// SampleErr is the processing error of the first rejected message.
	SampleErr error

	payload   message.Batch
	rejected  []error
	total     int
	sortGroup *message.SortGroup
	sorted    message.Batch
}

// RejectFailedMessages inspects a batch for messages that have failed a
// processing step. It returns nil when there are none, in which case the batch
// is to be handled as is.
//
// Otherwise the messages of Forward, if any, are to be handled in place of the
// batch, and the result is to be given to Ack rather than directly to the
// acknowledgement of the batch, so that the rejected messages are reported as
// failed (nacked) individually.
func RejectFailedMessages(payload message.Batch) *StrictRejection {
	var r *StrictRejection
	for i, m := range payload {
		mErr := m.ErrorGet()
		if mErr == nil {
			continue
		}
		if r == nil {
			r = &StrictRejection{
				SampleErr: mErr,
				payload:   payload,
				rejected:  make([]error, len(payload)),
				total:     len(payload),
			}
		}
		r.rejected[i] = fmt.Errorf("rejected due to failed processing: %w", mErr)
		r.Rejected++
	}
	if r == nil || r.Rejected == len(payload) {
		return r
	}

	r.sortGroup, r.sorted = message.NewSortGroup(payload)
	r.Forward = make(message.Batch, 0, len(payload)-r.Rejected)
	for i, rejected := range r.rejected {
		if rejected == nil {
			r.Forward = append(r.Forward, r.sorted[i])
		}
	}
	return r
}

// rejectionError returns a new error marking each rejected message as failed,
// as a batch can be resolved more than once and from several goroutines.
func (r *StrictRejection) rejectionError() *Error {
	var err *Error
	for i, rejected := range r.rejected {
		if rejected == nil {
			continue
		}
		if err == nil {
			err = NewError(r.payload, rejected)
		}
		err.Failed(i, rejected)
	}
	return err
}

// LogMessage returns a warning for the rejection. The where argument describes
// the point at which the messages were rejected and completes the phrase
// "Rejecting N of M message(s)".
func (r *StrictRejection) LogMessage(where string) string {
	return fmt.Sprintf("Rejecting %v of %v message(s) %v because they failed a processing step and strict error handling is enabled (example error: %v). To recover from expected errors and allow these messages through, wrap the failing step within a try_catch (or retry) processor; otherwise they will be nacked and retried by the input.\n", r.Rejected, r.total, where, r.SampleErr)
}

// Ack acknowledges the batch that was inspected by calling ackFn with an error
// that marks each rejected message as failed. The error argument is the result
// of handling the Forward messages, and any failure it reports is merged in
// against the messages it applies to.
func (r *StrictRejection) Ack(ctx context.Context, ackFn func(context.Context, error) error, werr error) error {
	rejectErr := r.rejectionError()
	if werr == nil || len(r.Forward) == 0 {
		return ackFn(ctx, rejectErr)
	}
	var tmpBatchErr *Error
	if errors.As(werr, &tmpBatchErr) {
		seen := make(map[int]struct{}, len(r.Forward))
		attributed := false
		tmpBatchErr.WalkPartsBySource(r.sortGroup, r.sorted, func(i int, _ *message.Part, err error) bool {
			seen[i] = struct{}{}
			if err != nil {
				attributed = true
				rejectErr.Failed(i, err)
			}
			return true
		})
		if !attributed {
			// None of the failures could be traced to a forwarded message,
			// so every forwarded message is treated as failed.
			seen = nil
		}
		// A forwarded message that the error does not account for cannot be
		// shown to have been handled, so it is reported as failed.
		for _, p := range r.Forward {
			if i := r.sortGroup.GetIndex(p); i >= 0 {
				if _, ok := seen[i]; !ok {
					rejectErr.Failed(i, errors.Unwrap(tmpBatchErr))
				}
			}
		}
		return ackFn(ctx, rejectErr)
	}
	// The forwarded messages failed as a whole. They may stand for more
	// source messages than they can be traced to, as when they were combined,
	// so the whole batch is failed rather than the messages they identify.
	return ackFn(ctx, werr)
}
