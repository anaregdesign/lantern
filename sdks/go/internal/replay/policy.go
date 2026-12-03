// Package replay owns Connect retry scheduling and wire request eligibility.
package replay

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"connectrpc.com/connect"
)

// Policy holds the Connect error policy and backoff settings for a retry loop.
type Policy struct {
	MaxAttempts    int
	BaseDelay      time.Duration
	MaxDelay       time.Duration
	RetryableCodes []connect.Code
	Sleep          func(context.Context, time.Duration) error
	Random         func() float64
}

// Normalized returns a copy with defaults applied.
func (p Policy) Normalized() Policy {
	if p.MaxAttempts < 1 {
		p.MaxAttempts = 3
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = 100 * time.Millisecond
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = 2 * time.Second
	}
	if len(p.RetryableCodes) == 0 {
		p.RetryableCodes = []connect.Code{connect.CodeUnavailable}
	}
	if p.Sleep == nil {
		p.Sleep = ctxSleep
	}
	if p.Random == nil {
		p.Random = rand.Float64
	}
	return p
}

// retryableErr reports whether err is worth another attempt under the
// policy. nil is never retryable (success); DeadlineExceeded/Canceled are
// excluded structurally because the caller's ctx is already dead.
func (p Policy) retryableErr(err error) bool {
	if err == nil {
		return false
	}
	code := connect.CodeOf(err)
	if code == connect.CodeDeadlineExceeded || code == connect.CodeCanceled {
		return false
	}
	for _, c := range p.RetryableCodes {
		if code == c {
			return true
		}
	}
	return false
}

// delay computes the full-jitter backoff before attempt number `attempt`
// (0-based count of completed attempts): rand(0, min(MaxDelay, Base·2^n)].
func (p Policy) delay(attempt int) time.Duration {
	ceil := p.BaseDelay << attempt
	if ceil <= 0 || ceil > p.MaxDelay { // <<-overflow guards land on MaxDelay
		ceil = p.MaxDelay
	}
	return time.Duration(p.Random() * float64(ceil))
}

// Run drives attempt() under the policy: first try immediately, then up to
// MaxAttempts-1 retries with jittered backoff. A non-retryable error (or
// success) returns immediately. Backoff sleeps honour ctx; cancellation
// mid-backoff aborts with the last attempt's error joined with ctx.Err().
func (p Policy) Run(ctx context.Context, attempt func() error) error {
	var lastErr error
	for i := 0; i < p.MaxAttempts; i++ {
		if i > 0 {
			if err := p.Sleep(ctx, p.delay(i-1)); err != nil {
				return errors.Join(lastErr, err)
			}
		}
		lastErr = attempt()
		if !p.retryableErr(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

// ctxSleep sleeps for d or until ctx is done, whichever comes first.
func ctxSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
