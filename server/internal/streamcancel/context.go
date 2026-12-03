// Package streamcancel carries a request owner's interruption capability to
// synchronous stream senders. It can withdraw a request, never extend admission.
package streamcancel

import (
	"context"
	"time"
)

type requestKey struct{}

// WithInterrupt preserves ctx's deadline and cancellation and attaches the
// request owner's existing cancellation function.
func WithInterrupt(ctx context.Context, interrupt context.CancelFunc) context.Context {
	return context.WithValue(ctx, requestKey{}, interrupt)
}

// Interrupt asks the request owner to stop blocked I/O. False means this
// transport did not provide an interruption capability.
func Interrupt(ctx context.Context) bool {
	interrupt, _ := ctx.Value(requestKey{}).(context.CancelFunc)
	if interrupt == nil {
		return false
	}
	interrupt()
	return true
}

type writeDeadlineKey struct{}

type writeDeadline struct {
	readCutoff, writeCutoff time.Time
	set                     func(time.Time) error
}

// WithWriteDeadline attaches the transport owner's deadlines for processing
// and writes. The latter can be later to allow authorized terminal output.
func WithWriteDeadline(ctx context.Context, readCutoff, writeCutoff time.Time, set func(time.Time) error) context.Context {
	return context.WithValue(ctx, writeDeadlineKey{}, writeDeadline{readCutoff: readCutoff, writeCutoff: writeCutoff, set: set})
}

// BoundReadAndWrite applies any earlier protocol deadline to the transport
// and bounds processing without shortening the outer output owner's context.
// The caller must release a non-nil cancel when processing returns.
func BoundReadAndWrite(ctx context.Context) (context.Context, context.CancelFunc, error) {
	owner, ok := ctx.Value(writeDeadlineKey{}).(writeDeadline)
	if !ok {
		return ctx, nil, nil
	}
	if deadline, bounded := ctx.Deadline(); bounded && deadline.Before(owner.writeCutoff) {
		if err := owner.set(deadline); err != nil {
			return ctx, nil, err
		}
	}
	bounded, cancel := context.WithDeadline(ctx, owner.readCutoff)
	return bounded, cancel, nil
}
