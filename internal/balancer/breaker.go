package balancer

import (
	"sync"
	"time"
)

// Breaker is a per-replica passive circuit breaker for one pool member.
//
// Closed: traffic flows; consecutive failures are counted.
// Open:   after Threshold consecutive failures the member is ejected for a
//
//	cooldown that doubles on each re-ejection (Base..Max).
//
// Half-open: when the cooldown ends ONE trial request is allowed; success
//
//	closes the breaker and resets the cooldown, failure re-opens it.
//
// Only failures that say the member is broken count (connection errors,
// 502/503/504, timeouts) — never a 4xx the caller caused.
type Breaker struct {
	Threshold int
	Base, Max time.Duration

	mu        sync.Mutex
	failures  int
	openUntil time.Time
	cooldown  time.Duration
	trial     bool   // a half-open trial is in flight
	trialID   uint64 // names the latest trial, so only its holder can release it
}

// NewBreaker returns a breaker with the default thresholds: 3 consecutive
// failures, 5s first cooldown, capped at 2 minutes.
func NewBreaker() *Breaker {
	return &Breaker{Threshold: 3, Base: 5 * time.Second, Max: 2 * time.Minute}
}

// Allow reports whether a request may be sent now. While open it returns
// false; at the end of the cooldown it returns true exactly once (the
// half-open trial) until that trial reports back.
func (b *Breaker) Allow(now time.Time) bool {
	_, ok := b.Claim(now)
	return ok
}

// Claim is Allow for a caller that may end without a verdict: trial is not
// zero when this request took the half-open trial, and must then be handed
// to Release if neither Success nor Failure was reported. Claim only for the
// member about to be sent to; to list members, use Healthy.
func (b *Breaker) Claim(now time.Time) (trial uint64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return 0, true
	}
	if now.Before(b.openUntil) || b.trial {
		return 0, false
	}
	b.trial = true
	b.trialID++
	return b.trialID, true
}

// Release gives back a trial that ended without a verdict (the caller hung
// up, a 429, a plain 500), so the next request can try the member. It does
// nothing when that trial was already decided.
func (b *Breaker) Release(trial uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.trial && trial == b.trialID {
		b.trial = false
	}
}

// Healthy reports the state without claiming the half-open trial.
func (b *Breaker) Healthy(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openUntil.IsZero() || (!now.Before(b.openUntil) && !b.trial)
}

// Success records a good response.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.trial, b.openUntil, b.cooldown = 0, false, time.Time{}, 0
}

// Failure is FailureOf for a caller that does not keep its trial: a trial in
// flight is taken to be its own.
func (b *Breaker) Failure(now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure(b.trialID, now)
}

// FailureOf records a member fault seen by a request that holds trial (0:
// none, as Claim returned it). It returns the ejection deadline when this
// failure opened (or re-opened) the breaker, so the caller can publish it to
// the other replicas; zero otherwise.
func (b *Breaker) FailureOf(trial uint64, now time.Time) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure(trial, now)
}

func (b *Breaker) failure(trial uint64, now time.Time) time.Time {
	if !b.openUntil.IsZero() && (!b.trial || trial != b.trialID) {
		// Sent before the member was taken out: the same outage, already
		// counted. Only the trial says whether it is still down.
		return time.Time{}
	}
	b.failures++
	if b.trial || b.failures >= b.Threshold {
		switch {
		case b.cooldown == 0:
			b.cooldown = b.Base
		default:
			b.cooldown = min(b.cooldown*2, b.Max)
		}
		b.trial = false
		b.failures = 0
		b.openUntil = now.Add(b.cooldown)
		return b.openUntil
	}
	return time.Time{}
}

// OpenUntil returns the current ejection deadline (zero when closed).
func (b *Breaker) OpenUntil() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openUntil
}
