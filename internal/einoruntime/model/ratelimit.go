package model

import (
	"context"
	"sync"
	"time"
)

// rateLimiter enforces optional per-second and per-minute request caps across
// all goroutines sharing a ChatModel.
type rateLimiter struct {
	mu      sync.Mutex
	perSec  float64
	perMin  float64
	secNext time.Time
	minHist []time.Time
}

func newRateLimiter(rl *RateLimit) *rateLimiter {
	if rl == nil || (rl.PerSecond <= 0 && rl.PerMinute <= 0) {
		return nil
	}
	return &rateLimiter{perSec: rl.PerSecond, perMin: rl.PerMinute}
}

func (r *rateLimiter) Wait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	for {
		wait := r.reserve(time.Now())
		if wait <= 0 {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *rateLimiter) reserve(now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	var wait time.Duration
	if r.perSec > 0 && now.Before(r.secNext) {
		wait = r.secNext.Sub(now)
	}
	if r.perMin > 0 {
		cutoff := now.Add(-time.Minute)
		keep := r.minHist[:0]
		for _, ts := range r.minHist {
			if ts.After(cutoff) {
				keep = append(keep, ts)
			}
		}
		r.minHist = keep
		capPerMin := int(r.perMin)
		if capPerMin < 1 {
			capPerMin = 1
		}
		if len(r.minHist) >= capPerMin {
			minWait := r.minHist[0].Add(time.Minute).Sub(now)
			if minWait > wait {
				wait = minWait
			}
		}
	}
	if wait > 0 {
		return wait
	}
	if r.perSec > 0 {
		gap := time.Duration(float64(time.Second) / r.perSec)
		if gap < time.Millisecond {
			gap = time.Millisecond
		}
		r.secNext = now.Add(gap)
	}
	if r.perMin > 0 {
		r.minHist = append(r.minHist, now)
	}
	return 0
}
