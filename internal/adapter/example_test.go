package adapter

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestWaitDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := waitInput{pullInput: pullInput{PullRequest: 1}, After: 1, TimeoutMS: 30000}
		start := time.Now()
		got, err := waitEvent(t.Context(), in)
		if err != nil || time.Since(start) != 30*time.Second || got.Event != "timeout" || got.Cursor != 1 {
			t.Fatalf("after %v: got %+v, %v", time.Since(start), got, err)
		}
	})
}

func TestCancelWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		in := waitInput{pullInput: pullInput{PullRequest: 1}, After: 1, TimeoutMS: 30000}
		done := make(chan error, 1)
		go func() {
			_, err := waitEvent(ctx, in)
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
			t.Fatalf("after %v: %v", time.Since(start), err)
		}
	})
}
