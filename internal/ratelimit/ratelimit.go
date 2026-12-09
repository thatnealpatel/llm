// Package ratelimit provides a minimal
// minimum-interval limiter for tools
// that must not hammer a remote
// endpoint. It is intentionally general
// so any tool can adopt it; Fetch is
// the first caller.
package ratelimit

import (
	"context"
	"sync"
	"time"
)

// Limiter spaces admission turns. Its
// zero value is invalid. Safe for
// concurrent use.
type Limiter struct {
	mu       sync.Mutex
	interval time.Duration
	turn     chan struct{}
	next     time.Time
	pending  bool
}

// Permit retains an admission until [Permit.Complete].
type Permit struct {
	limiter *Limiter
	once    sync.Once
}

// WindowCounter records events in a
// rolling window. Safe for concurrent
// use.
type WindowCounter struct {
	mu     sync.Mutex
	window time.Duration
	events []time.Time
}

// NewWindowCounter returns a counter for events in `window`.
func NewWindowCounter(window time.Duration) *WindowCounter {
	return &WindowCounter{window: window}
}

// Record adds an event at the current time
// and returns its post-record rate.
func (c *WindowCounter) Record() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-c.window)
	first := 0
	for first < len(c.events) && !c.events[first].After(cutoff) {
		first++
	}
	if first != 0 {
		c.events = append(c.events[:0], c.events[first:]...)
	}
	c.events = append(c.events, now)
	return float64(len(c.events)) / c.window.Seconds()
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
	permit, err := l.Reserve(ctx, nil)
	if err != nil {
		return err
	}
	permit.Complete()
	return nil
}

// Reserve waits for a reservation while retaining admission ownership. The
// caller must call [Permit.Complete], including when later work is canceled.
func (l *Limiter) Reserve(ctx context.Context, notify func(time.Duration)) (*Permit, error) {
	select {
	case <-l.turn:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		l.turn <- struct{}{}
		return nil, err
	}

	l.mu.Lock()
	now := time.Now()
	slot := l.next
	if slot.Before(now) {
		slot = now
	}
	l.next = slot.Add(l.interval)
	l.pending = true
	l.mu.Unlock()

	delay := slot.Sub(now)
	if delay > 0 && notify != nil {
		notify(delay)
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			l.complete()
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		l.complete()
		return nil, err
	}
	return &Permit{limiter: l}, nil
}

// Complete transfers this reservation
// through its admission boundary.
func (p *Permit) Complete() {
	p.once.Do(p.limiter.complete)
}

func (l *Limiter) complete() {
	l.mu.Lock()
	next := time.Now().Add(l.interval)
	if l.next.Before(next) {
		l.next = next
	}
	l.pending = false
	l.mu.Unlock()
	l.turn <- struct{}{}
}

// Backlogged reports whether an earlier
// reservation still owns admission or
// a new reservation would receive a
// future slot.
func (l *Limiter) Backlogged() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pending || l.next.After(time.Now())
}
