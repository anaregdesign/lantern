package replay

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// noSleep is a Policy.Sleep seam that returns instantly so tests never
// wait real backoff. It still honours a cancelled ctx so ctx-abort tests stay
// meaningful.
func noSleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

// fixedRand returns a Policy.Random seam that always yields v — used to
// pin the full-jitter draw to a known point in [0,1).
func fixedRand(v float64) func() float64 { return func() float64 { return v } }

func TestRetryPolicy_Normalized(t *testing.T) {
	t.Run("zero value gets defaults", func(t *testing.T) {
		p := Policy{}.Normalized()
		if p.MaxAttempts != 3 {
			t.Errorf("MaxAttempts = %d, want 3", p.MaxAttempts)
		}
		if p.BaseDelay != 100*time.Millisecond {
			t.Errorf("BaseDelay = %v, want 100ms", p.BaseDelay)
		}
		if p.MaxDelay != 2*time.Second {
			t.Errorf("MaxDelay = %v, want 2s", p.MaxDelay)
		}
		if len(p.RetryableCodes) != 1 || p.RetryableCodes[0] != connect.CodeUnavailable {
			t.Errorf("RetryableCodes = %v, want {Unavailable}", p.RetryableCodes)
		}
		if p.Sleep == nil || p.Random == nil {
			t.Error("normalized must install default Sleep/Random")
		}
	})

	t.Run("negative MaxAttempts normalises to 3", func(t *testing.T) {
		if got := (Policy{MaxAttempts: -5}).Normalized().MaxAttempts; got != 3 {
			t.Errorf("MaxAttempts = %d, want 3", got)
		}
	})

	t.Run("explicit values are preserved", func(t *testing.T) {
		p := Policy{
			MaxAttempts:    7,
			BaseDelay:      5 * time.Millisecond,
			MaxDelay:       time.Minute,
			RetryableCodes: []connect.Code{connect.CodeResourceExhausted},
		}.Normalized()
		if p.MaxAttempts != 7 || p.BaseDelay != 5*time.Millisecond || p.MaxDelay != time.Minute {
			t.Errorf("explicit knobs mutated: %+v", p)
		}
		if len(p.RetryableCodes) != 1 || p.RetryableCodes[0] != connect.CodeResourceExhausted {
			t.Errorf("RetryableCodes = %v, want {ResourceExhausted}", p.RetryableCodes)
		}
	})
}

func TestRetryPolicy_RetryableErr(t *testing.T) {
	def := Policy{}.Normalized()
	tests := []struct {
		name string
		p    Policy
		err  error
		want bool
	}{
		{"nil is never retryable", def, nil, false},
		{"unavailable retryable by default", def, connect.NewError(connect.CodeUnavailable, errors.New("x")), true},
		{"wrapped unavailable retryable", def, errors.Join(errors.New("unavailable"), connect.NewError(connect.CodeUnavailable, errors.New("x"))), true},
		{"notfound not retryable", def, connect.NewError(connect.CodeNotFound, errors.New("x")), false},
		{"invalid argument not retryable", def, connect.NewError(connect.CodeInvalidArgument, errors.New("x")), false},
		{"deadline exceeded never retryable", def, connect.NewError(connect.CodeDeadlineExceeded, errors.New("x")), false},
		{"canceled never retryable", def, connect.NewError(connect.CodeCanceled, errors.New("x")), false},
		{"resource exhausted opt-out by default", def, connect.NewError(connect.CodeResourceExhausted, errors.New("x")), false},
		{
			"resource exhausted opt-in",
			Policy{RetryableCodes: []connect.Code{connect.CodeUnavailable, connect.CodeResourceExhausted}}.Normalized(),
			connect.NewError(connect.CodeResourceExhausted, errors.New("x")),
			true,
		},
		{
			"deadline stays excluded even if listed",
			Policy{RetryableCodes: []connect.Code{connect.CodeDeadlineExceeded}}.Normalized(),
			connect.NewError(connect.CodeDeadlineExceeded, errors.New("x")),
			false,
		},
		{"plain error not retryable", def, errors.New("not a connect error"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.p.retryableErr(tt.err); got != tt.want {
				t.Errorf("retryableErr(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRetryPolicy_Delay(t *testing.T) {
	base := 100 * time.Millisecond
	max := 2 * time.Second

	t.Run("full-jitter draws in (0, ceil]", func(t *testing.T) {
		// Random=1 lands on the ceiling; Random=0 lands on 0. The ceiling
		// is BaseDelay<<attempt until it saturates at MaxDelay.
		wantCeil := []time.Duration{base, 2 * base, 4 * base, 8 * base, 16 * base}
		for attempt, ceil := range wantCeil {
			p := Policy{BaseDelay: base, MaxDelay: max, Random: fixedRand(1)}.Normalized()
			if got := p.delay(attempt); got != ceil {
				t.Errorf("delay(%d) at rand=1 = %v, want ceil %v", attempt, got, ceil)
			}
			pz := Policy{BaseDelay: base, MaxDelay: max, Random: fixedRand(0)}.Normalized()
			if got := pz.delay(attempt); got != 0 {
				t.Errorf("delay(%d) at rand=0 = %v, want 0", attempt, got)
			}
		}
	})

	t.Run("ceiling saturates at MaxDelay", func(t *testing.T) {
		p := Policy{BaseDelay: base, MaxDelay: max, Random: fixedRand(1)}.Normalized()
		// 100ms<<5 = 3.2s > 2s cap.
		if got := p.delay(5); got != max {
			t.Errorf("delay(5) = %v, want capped %v", got, max)
		}
	})

	t.Run("huge attempt overflow guards to MaxDelay", func(t *testing.T) {
		p := Policy{BaseDelay: base, MaxDelay: max, Random: fixedRand(1)}.Normalized()
		if got := p.delay(100); got != max {
			t.Errorf("delay(100) overflow = %v, want %v", got, max)
		}
	})
}

func TestRetryPolicy_Run(t *testing.T) {
	unavailable := func() error { return connect.NewError(connect.CodeUnavailable, errors.New("down")) }

	t.Run("succeeds on first attempt", func(t *testing.T) {
		p := Policy{MaxAttempts: 3, Sleep: noSleep, Random: fixedRand(0)}.Normalized()
		calls := 0
		err := p.Run(context.Background(), func() error { calls++; return nil })
		if err != nil || calls != 1 {
			t.Fatalf("calls=%d err=%v, want 1/nil", calls, err)
		}
	})

	t.Run("fail-N-then-succeed retries then wins", func(t *testing.T) {
		p := Policy{MaxAttempts: 4, Sleep: noSleep, Random: fixedRand(0)}.Normalized()
		calls := 0
		err := p.Run(context.Background(), func() error {
			calls++
			if calls < 3 {
				return unavailable()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if calls != 3 {
			t.Fatalf("calls = %d, want 3 (2 failures + success)", calls)
		}
	})

	t.Run("always-fail exhausts MaxAttempts and returns last error", func(t *testing.T) {
		p := Policy{MaxAttempts: 3, Sleep: noSleep, Random: fixedRand(0)}.Normalized()
		calls := 0
		err := p.Run(context.Background(), func() error { calls++; return unavailable() })
		if calls != 3 {
			t.Fatalf("calls = %d, want 3", calls)
		}
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("final err code = %v, want Unavailable", connect.CodeOf(err))
		}
	})

	t.Run("non-retryable error stops immediately", func(t *testing.T) {
		p := Policy{MaxAttempts: 5, Sleep: noSleep, Random: fixedRand(0)}.Normalized()
		calls := 0
		err := p.Run(context.Background(), func() error {
			calls++
			return connect.NewError(connect.CodeNotFound, errors.New("nope"))
		})
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (no retry on NotFound)", calls)
		}
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("err code = %v, want NotFound", connect.CodeOf(err))
		}
	})

	t.Run("ctx cancel mid-backoff aborts and joins ctx error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		sleepCalls := 0
		p := Policy{
			MaxAttempts: 5,
			Random:      fixedRand(1),
			Sleep: func(c context.Context, _ time.Duration) error {
				sleepCalls++
				cancel()
				return c.Err()
			},
		}.Normalized()
		calls := 0
		err := p.Run(ctx, func() error { calls++; return unavailable() })
		if calls != 1 || sleepCalls != 1 {
			t.Fatalf("calls=%d sleepCalls=%d, want 1/1 (abort during first backoff)", calls, sleepCalls)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want joined context.Canceled", err)
		}
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("err must retain the last attempt's Unavailable; code = %v", connect.CodeOf(err))
		}
	})
}

func TestCtxSleep(t *testing.T) {
	t.Run("non-positive duration returns immediately", func(t *testing.T) {
		if err := ctxSleep(context.Background(), 0); err != nil {
			t.Fatalf("ctxSleep(bg, 0) = %v, want nil", err)
		}
		if err := ctxSleep(context.Background(), -time.Second); err != nil {
			t.Fatalf("ctxSleep(bg, -1s) = %v, want nil", err)
		}
	})

	t.Run("positive duration elapses", func(t *testing.T) {
		if err := ctxSleep(context.Background(), time.Millisecond); err != nil {
			t.Fatalf("ctxSleep(bg, 1ms) = %v, want nil", err)
		}
	})

	t.Run("cancelled ctx aborts before the timer fires", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := ctxSleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("ctxSleep(cancelled, 1h) = %v, want context.Canceled", err)
		}
	})
}
