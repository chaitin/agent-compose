package events

import (
	"math/rand/v2"
	"time"
)

// DefaultEventMaxAttempts is how many times a topic event is offered to the
// scheduler bus before it is dead-lettered. A failed delivery retries with
// exponential backoff until this budget is spent; the budget is persisted as
// attempt_count, so it survives a daemon restart.
const DefaultEventMaxAttempts = 10

const (
	// eventRetryBaseDelay is the backoff after the first failed attempt. Each
	// further attempt doubles it.
	eventRetryBaseDelay = time.Second
	// eventRetryMaxDelay caps the exponential growth so a long outage does not
	// park an event for hours before its last attempt.
	eventRetryMaxDelay = 5 * time.Minute
)

// EventRetryPolicy is the delivery attempt budget for topic events and the
// exponential backoff between attempts. The event store applies it where
// claim, retry, and dead-letter transitions happen, so the schedule is
// computed and persisted in one place. The zero value is valid: MaxAttempts
// falls back to DefaultEventMaxAttempts and Jitter to the process random
// source.
type EventRetryPolicy struct {
	// MaxAttempts is how many deliveries an event may attempt. It counts the
	// claims that increment attempt_count, so the attempt that spends the
	// budget is the last one. A permanent failure skips the budget and is
	// dead-lettered on its first attempt.
	MaxAttempts int
	// Jitter returns a value in [0,1) used to spread retries. It defaults to
	// the process random source; tests pin it to make the schedule
	// deterministic.
	Jitter func() float64
}

// DefaultEventRetryPolicy is the delivery retry policy in effect when the
// daemon sets no override.
func DefaultEventRetryPolicy() EventRetryPolicy {
	return EventRetryPolicy{MaxAttempts: DefaultEventMaxAttempts}
}

// Normalized returns the policy with its defaults filled in.
func (p EventRetryPolicy) Normalized() EventRetryPolicy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultEventMaxAttempts
	}
	if p.Jitter == nil {
		p.Jitter = rand.Float64
	}
	return p
}

// AttemptsExhausted reports whether an event that has already made attempts
// claims has spent its budget and must be dead-lettered instead of retried.
func (p EventRetryPolicy) AttemptsExhausted(attempts int) bool {
	maxAttempts := p.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultEventMaxAttempts
	}
	return attempts >= maxAttempts
}

// RetryDelay is how long the dispatcher waits after the given failed attempt
// before offering the event again: 1s, 2s, 4s, ... capped at 5m. Equal jitter
// keeps at least half and at most all of that delay, so a bus restart does not
// retry every event at the same instant. attempts is the number of claims
// already made; a non-positive value means no attempt failed yet.
func (p EventRetryPolicy) RetryDelay(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	delay := eventRetryBaseDelay
	for attempt := 1; attempt < attempts && delay < eventRetryMaxDelay; attempt++ {
		delay *= 2
	}
	if delay > eventRetryMaxDelay {
		delay = eventRetryMaxDelay
	}
	half := delay / 2
	return half + time.Duration(float64(half)*p.jitterValue())
}

// NextAttemptAt is when the event becomes eligible for the next claim after
// the given failed attempt.
func (p EventRetryPolicy) NextAttemptAt(attempts int, now time.Time) time.Time {
	return now.Add(p.RetryDelay(attempts))
}

func (p EventRetryPolicy) jitterValue() float64 {
	jitter := rand.Float64
	if p.Jitter != nil {
		jitter = p.Jitter
	}
	value := jitter()
	if value < 0 {
		return 0
	}
	if value >= 1 {
		return 1
	}
	return value
}
