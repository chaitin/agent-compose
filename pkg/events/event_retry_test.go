package events

import (
	"testing"
	"time"
)

func fixedJitter(value float64) func() float64 {
	return func() float64 { return value }
}

func TestEventRetryPolicyBackoffSchedule(t *testing.T) {
	policy := EventRetryPolicy{MaxAttempts: 10, Jitter: fixedJitter(0.5)}
	for _, test := range []struct {
		attempts int
		want     time.Duration
	}{
		// Equal jitter at 0.5 is half the deterministic delay plus half of it.
		{attempts: 0, want: 0},
		{attempts: 1, want: 750 * time.Millisecond},
		{attempts: 2, want: 1500 * time.Millisecond},
		{attempts: 3, want: 3 * time.Second},
		{attempts: 4, want: 6 * time.Second},
		{attempts: 5, want: 12 * time.Second},
		{attempts: 9, want: 192 * time.Second},
		// The deterministic delay is capped at 5m before jitter is applied.
		{attempts: 10, want: 225 * time.Second},
		{attempts: 100, want: 225 * time.Second},
	} {
		if got := policy.RetryDelay(test.attempts); got != test.want {
			t.Fatalf("RetryDelay(%d) = %v, want %v", test.attempts, got, test.want)
		}
	}

	for _, test := range []struct {
		name   string
		jitter float64
		want   time.Duration
	}{
		{name: "floor", jitter: 0, want: time.Second / 2},
		{name: "full", jitter: 1, want: time.Second},
		{name: "clamped-high", jitter: 1.5, want: time.Second},
		{name: "clamped-low", jitter: -1, want: time.Second / 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := EventRetryPolicy{MaxAttempts: 3, Jitter: fixedJitter(test.jitter)}
			if got := policy.RetryDelay(1); got != test.want {
				t.Fatalf("RetryDelay(1) with jitter %v = %v, want %v", test.jitter, got, test.want)
			}
		})
	}

	now := time.UnixMilli(1_700_000_000_000).UTC()
	if got, want := policy.NextAttemptAt(1, now), now.Add(750*time.Millisecond); !got.Equal(want) {
		t.Fatalf("NextAttemptAt(1) = %v, want %v", got, want)
	}
}

func TestEventRetryPolicyAttemptBudget(t *testing.T) {
	for _, test := range []struct {
		name     string
		policy   EventRetryPolicy
		attempts int
		want     bool
	}{
		{name: "under configured budget", policy: EventRetryPolicy{MaxAttempts: 3}, attempts: 2, want: false},
		{name: "at configured budget", policy: EventRetryPolicy{MaxAttempts: 3}, attempts: 3, want: true},
		{name: "over configured budget", policy: EventRetryPolicy{MaxAttempts: 3}, attempts: 9, want: true},
		{name: "under default budget", policy: EventRetryPolicy{}, attempts: DefaultEventMaxAttempts - 1, want: false},
		{name: "at default budget", policy: EventRetryPolicy{}, attempts: DefaultEventMaxAttempts, want: true},
		{name: "non-positive max uses default", policy: EventRetryPolicy{MaxAttempts: -2}, attempts: DefaultEventMaxAttempts, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.policy.AttemptsExhausted(test.attempts); got != test.want {
				t.Fatalf("AttemptsExhausted(%d) = %v, want %v", test.attempts, got, test.want)
			}
		})
	}
}

func TestEventRetryPolicyNormalizedFillsDefaults(t *testing.T) {
	normalized := EventRetryPolicy{}.Normalized()
	if normalized.MaxAttempts != DefaultEventMaxAttempts {
		t.Fatalf("MaxAttempts = %d, want %d", normalized.MaxAttempts, DefaultEventMaxAttempts)
	}
	if normalized.Jitter == nil {
		t.Fatal("Jitter was not defaulted")
	}
	pinned := EventRetryPolicy{MaxAttempts: 2, Jitter: fixedJitter(0.25)}
	if got := pinned.Normalized(); got.MaxAttempts != 2 || got.Jitter() != 0.25 {
		t.Fatalf("Normalized() = %#v, want the caller values", got)
	}
}
