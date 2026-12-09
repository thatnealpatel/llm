package yfs

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestProjectionPolicyCadenceAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		policies := make(chan policy, 1)
		policies <- policy{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			new(Replica).runProjections(ctx, policies)
		}()
		synctest.Wait()
		if got := len(policies); got != 0 {
			t.Errorf("initial queued policies = %d, want 0", got)
		}
		policies <- policy{}
		time.Sleep(14 * time.Second)
		if got := len(policies); got != 1 {
			t.Errorf("queued policies at 14s = %d, want 1", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := len(policies); got != 0 {
			t.Errorf("queued policies at 15s = %d, want 0", got)
		}
		cancel()
		<-done
	})
}
