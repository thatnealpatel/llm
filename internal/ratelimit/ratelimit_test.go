package ratelimit

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWindowCounterRecordReturnsLinearizedRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := NewWindowCounter(30 * time.Second)
		for i := range 61 {
			got := counter.Record()
			want := float64(i+1) / 30
			if got != want {
				t.Errorf("record %d rate = %v, want %v", i+1, got, want)
			}
		}
	})
}

func TestWindowCounterExpiresEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		counter := NewWindowCounter(30 * time.Second)
		counter.Record()
		time.Sleep(30 * time.Second)
		if got, want := counter.Record(), 1.0/30; got != want {
			t.Errorf("rate after expiration = %v, want %v", got, want)
		}
	})
}

func TestLimiterCanceledReadyReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := New(time.Second)
		first, err := limiter.Reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("first reservation error = %v, want nil", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- limiter.Wait(ctx)
		}()
		synctest.Wait()

		cancel()
		first.Complete()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("wait error = %v, want context.Canceled", err)
		}
	})
}

func TestLimiterDelayedAdmissionRetainsSpacingAndTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := New(500 * time.Millisecond)
		first, err := limiter.Reserve(t.Context(), nil)
		if err != nil {
			t.Fatalf("reserve first permit error = %v, want nil", err)
		}

		start := time.Now()
		assigned := make(chan time.Duration, 1)
		done := make(chan error, 1)
		go func() {
			permit, err := limiter.Reserve(t.Context(), func(delay time.Duration) {
				assigned <- delay
			})
			if err == nil {
				permit.Complete()
			}
			done <- err
		}()
		time.Sleep(2 * time.Second)
		first.Complete()
		if err := <-done; err != nil {
			t.Errorf("reserve delayed permit error = %v, want nil", err)
		}
		if got, want := <-assigned, 500*time.Millisecond; got != want {
			t.Errorf("assigned delay = %v, want %v", got, want)
		}
		if got, want := time.Since(start), 2500*time.Millisecond; got != want {
			t.Errorf("elapsed = %v, want %v", got, want)
		}
	})
}

func TestLimiterReportsDelayAndBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := New(500 * time.Millisecond)
		if err := lim.Wait(t.Context()); err != nil {
			t.Fatalf("first wait: got %v, want nil", err)
		}
		if got, want := lim.Backlogged(), true; got != want {
			t.Errorf("backlogged after first reservation = %v, want %v", got, want)
		}

		ctx, cancel := context.WithCancel(t.Context())
		var assigned time.Duration
		errCh := make(chan error, 1)
		go func() {
			permit, err := lim.Reserve(ctx, func(delay time.Duration) {
				assigned = delay
				cancel()
			})
			if err == nil {
				permit.Complete()
			}
			errCh <- err
		}()
		synctest.Wait()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Errorf("canceled reservation = %v, want context.Canceled", err)
		}
		if got, want := assigned, 500*time.Millisecond; got != want {
			t.Errorf("assigned delay = %v, want %v", got, want)
		}
		var retained time.Duration
		go func() {
			permit, err := lim.Reserve(t.Context(), func(delay time.Duration) {
				retained = delay
			})
			if err == nil {
				permit.Complete()
			}
			errCh <- err
		}()
		time.Sleep(time.Second)
		if err := <-errCh; err != nil {
			t.Errorf("reservation after canceled waiter = %v, want nil", err)
		}
		if got, want := retained, time.Second; got != want {
			t.Errorf("delay after canceled waiter = %v, want %v", got, want)
		}
		time.Sleep(time.Second)
		if got, want := lim.Backlogged(), false; got != want {
			t.Errorf("backlogged after reservations elapsed = %v, want %v", got, want)
		}
	})
}

func TestLimiterSpacesSequentialWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := New(time.Second)
		start := time.Now()

		for i := range 3 {
			if err := lim.Wait(t.Context()); err != nil {
				t.Fatalf("wait %d: got %v, want nil", i+1, err)
			}
			if got, want := time.Since(start), time.Duration(i)*time.Second; got != want {
				t.Errorf("wait %d elapsed: got %v, want %v", i+1, got, want)
			}
		}
	})
}

func TestLimiterConcurrentWaitersSpaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := New(time.Second)
		start := time.Now()
		const n = 3
		got := make([]time.Duration, n)
		type result struct {
			id  int
			err error
		}
		done := make(chan result, n)

		for i := range n {
			go func() {
				err := lim.Wait(t.Context())
				if err == nil {
					got[i] = time.Since(start)
				}
				done <- result{id: i, err: err}
			}()
		}
		for range n {
			result := <-done
			if result.err != nil {
				t.Errorf("wait %d: got %v, want nil", result.id+1, result.err)
			}
		}

		seen := make(map[time.Duration]bool)
		for _, d := range got {
			seen[d] = true
		}
		for want := time.Duration(0); want < n*time.Second; want += time.Second {
			if !seen[want] {
				t.Errorf("no waiter released at %v; releases were %v", want, got)
			}
		}
	})
}

func TestLimiterZeroIntervalNeverBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := New(0)
		start := time.Now()
		for range 5 {
			if err := lim.Wait(t.Context()); err != nil {
				t.Fatalf("wait: got %v, want nil", err)
			}
		}
		if got, want := time.Since(start), time.Duration(0); got != want {
			t.Errorf("elapsed: got %v, want %v", got, want)
		}
	})
}
