package readlimit

import (
	"context"
	"testing"
	"testing/synctest"
)

func TestLeafGlobalFIFOAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var held []func()
		for range globalLimit {
			release, err := Acquire(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, release)
		}
		order := make(chan int, 3)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i, c := range []context.Context{WithLimit(t.Context(), 1), ctx, t.Context()} {
			go func() {
				release, err := Acquire(c)
				if err != nil {
					if i != 1 || err != context.Canceled {
						t.Errorf("waiter %d: %v", i, err)
					}
					return
				}
				defer release()
				order <- i
			}()
			synctest.Wait()
		}
		cancel()
		synctest.Wait()
		if len(order) != 0 || pool.active != globalLimit || pool.queue.Len() != 2 {
			t.Fatal("unexpected grants or canceled waiter retained")
		}
		for _, release := range held {
			release()
			synctest.Wait()
		}
		if len(order) != 2 || <-order != 0 || <-order != 2 || pool.active != 0 || pool.queue.Len() != 0 {
			t.Fatal("FIFO order or permit accounting failed")
		}
	})
}

func TestLeafSaturatedReviewDoesNotBlockOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithLimit(t.Context(), 1)
		release, err := Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			free, err := Acquire(WithLimit(ctx, 4))
			if err != nil {
				t.Error(err)
				return
			}
			free()
		}()
		synctest.Wait()
		other, err := Acquire(WithLimit(t.Context(), 1))
		if err != nil {
			t.Fatal(err)
		}
		if pool.active != 2 || pool.queue.Len() != 1 {
			t.Error("nested limit replaced or independent review blocked")
		}
		other()
		release()
		<-done
		if pool.active != 0 || ctx.Value(reviewKey{}).(*review).active != 0 {
			t.Error("leaked capacity")
		}
	})
}
