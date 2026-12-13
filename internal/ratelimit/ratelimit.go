// Package ratelimit provides a minimal
// minimum-interval limiter for tools
// that must not hammer a remote
// endpoint. It is intentionally general
// so any tool can adopt it; Fetch is
// the first caller.
package ratelimit

import (
	"context"
	"time"
)

// Limiter spaces admission turns. Its
// zero value is invalid. Safe for
// concurrent use.
type Limiter struct {
	interval time.Duration
	turn     chan struct{}
	next     time.Time
}

// New returns a [Limiter] admitting at
// most one [Limiter.Wait] per interval. A
// non-positive interval yields a limiter
// that never blocks.
func New(interval time.Duration) *Limiter {
	turn := make(chan struct{}, 1)
	turn <- struct{}{}
	return &Limiter{interval: interval, turn: turn}
}

// Wait blocks until the caller's reserved slot
// arrives or `ctx` is cancelled, returning
// [context.Context.Err] on cancellation. The
// first call returns immediately.
//
// A cancelled Wait keeps its reservation, so the
// limiter never admits faster than the configured
// rate even when callers come and go.
func (l *Limiter) Wait(ctx context.Context) error {
	select {
	case <-l.turn:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		l.turn <- struct{}{}
		return err
	}

	slot := l.next
	if delay := time.Until(slot); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	if now := time.Now(); now.After(slot) {
		slot = now
	}
	l.next = slot.Add(l.interval)
	l.turn <- struct{}{}
	return ctx.Err()
}
