package ratelimit

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestLimiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lim := New(time.Second)
		start := time.Now()
		if err := lim.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- lim.Wait(ctx) }()
		}
		synctest.Wait()
		cancel()
		for range 2 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("wait error = %v, want context.Canceled", err)
			}
		}
		if err := lim.Wait(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got, want := time.Since(start), 2*time.Second; got != want {
			t.Errorf("elapsed after canceling one reserved and one queued waiter = %v, want %v", got, want)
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
