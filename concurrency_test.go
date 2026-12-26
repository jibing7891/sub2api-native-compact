package main

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type continuationConcurrencyAcquisition struct {
	release func()
	ok      bool
}

func TestContinuationConcurrencyWaitsForAvailableSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newContinuationConcurrencyGate(2)
		first, firstOK := gate.acquire(context.Background())
		second, secondOK := gate.acquire(context.Background())
		if !firstOK || !secondOK {
			t.Fatal("available slots were refused")
		}
		defer second()

		result := make(chan continuationConcurrencyAcquisition, 1)
		go func() {
			release, ok := gate.acquire(context.Background())
			result <- continuationConcurrencyAcquisition{release, ok}
		}()
		synctest.Wait()
		if active, waiting := gate.snapshot(); active != 2 || waiting != 1 {
			t.Fatalf("active=%d waiting=%d", active, waiting)
		}
		select {
		case <-result:
			t.Fatal("third operation entered before a slot was released")
		default:
		}

		first()
		third := <-result
		if !third.ok || third.release == nil {
			t.Fatal("waiting operation did not acquire the released slot")
		}
		if active, waiting := gate.snapshot(); active != 2 || waiting != 0 {
			t.Fatalf("active=%d waiting=%d after acquisition", active, waiting)
		}
		third.release()
		second()
		if active, waiting := gate.snapshot(); active != 0 || waiting != 0 {
			t.Fatalf("unreleased capacity, active=%d waiting=%d", active, waiting)
		}
	})
}

func TestContinuationConcurrencyCancellationRemovesWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newContinuationConcurrencyGate(2)
		first, _ := gate.acquire(context.Background())
		second, _ := gate.acquire(context.Background())
		defer first()
		defer second()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan continuationConcurrencyAcquisition, 1)
		go func() {
			release, ok := gate.acquire(ctx)
			result <- continuationConcurrencyAcquisition{release, ok}
		}()
		synctest.Wait()
		if active, waiting := gate.snapshot(); active != 2 || waiting != 1 {
			t.Fatalf("waiter did not queue, active=%d waiting=%d", active, waiting)
		}
		cancel()
		got := <-result
		if got.ok || got.release != nil {
			t.Fatal("cancelled waiter acquired a slot")
		}
		if active, waiting := gate.snapshot(); active != 2 || waiting != 0 {
			t.Fatalf("cancelled waiter leaked, active=%d waiting=%d", active, waiting)
		}
		first()
		second()
		if active, waiting := gate.snapshot(); active != 0 || waiting != 0 {
			t.Fatalf("capacity leaked after cancellation, active=%d waiting=%d", active, waiting)
		}
	})
}

func TestContinuationConcurrencyAlreadyCancelledDoesNotReserve(t *testing.T) {
	gate := newContinuationConcurrencyGate(2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, ok := gate.acquire(ctx)
	if ok || release != nil {
		t.Fatal("already-cancelled request reserved capacity")
	}
	if active, waiting := gate.snapshot(); active != 0 || waiting != 0 {
		t.Fatalf("cancelled request leaked, active=%d waiting=%d", active, waiting)
	}
}

func TestContinuationConcurrencyReleaseIsConcurrentAndIdempotent(t *testing.T) {
	gate := newContinuationConcurrencyGate(2)
	release, ok := gate.acquire(context.Background())
	if !ok {
		t.Fatal("initial slot was refused")
	}
	var finished sync.WaitGroup
	for range 32 {
		finished.Go(release)
	}
	finished.Wait()
	if active, waiting := gate.snapshot(); active != 0 || waiting != 0 {
		t.Fatalf("duplicate release corrupted capacity, active=%d waiting=%d", active, waiting)
	}
	first, firstOK := gate.acquire(context.Background())
	second, secondOK := gate.acquire(context.Background())
	if !firstOK || !secondOK {
		t.Fatal("released capacity was not reusable")
	}
	first()
	second()
}

func TestContinuationConcurrencyBoundsConcurrentOperations(t *testing.T) {
	gate := newContinuationConcurrencyGate(2)
	var actual, maximum atomic.Int64
	var completed sync.WaitGroup
	for range 64 {
		completed.Go(func() {
			release, ok := gate.acquire(context.Background())
			if !ok {
				t.Error("uncancelled operation was refused")
				return
			}
			n := actual.Add(1)
			for observed := maximum.Load(); n > observed && !maximum.CompareAndSwap(observed, n); observed = maximum.Load() {
			}
			if n > 2 {
				t.Errorf("too many active operations, got %d", n)
			}
			runtime.Gosched()
			actual.Add(-1)
			release()
		})
	}
	completed.Wait()
	if maximum.Load() < 1 || maximum.Load() > 2 || actual.Load() != 0 {
		t.Fatalf("invalid actual activity, maximum=%d current=%d", maximum.Load(), actual.Load())
	}
	if active, waiting := gate.snapshot(); active != 0 || waiting != 0 {
		t.Fatalf("completed operations leaked, active=%d waiting=%d", active, waiting)
	}
}
