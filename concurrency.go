package main

import (
	"context"
	"sync"
	"sync/atomic"
)

// continuationConcurrencyGate bounds complete upstream operations, including their
// retry and streaming lifetime. It starts no goroutines and holds no history.
type continuationConcurrencyGate struct {
	slots   chan struct{}
	active  atomic.Int64
	waiting atomic.Int64
}

func newContinuationConcurrencyGate(limit int) *continuationConcurrencyGate {
	if limit < 1 {
		panic("continuation concurrency limit must be positive")
	}
	return &continuationConcurrencyGate{slots: make(chan struct{}, limit)}
}

func (gate *continuationConcurrencyGate) acquire(ctx context.Context) (func(), bool) {
	if ctx.Err() != nil {
		return nil, false
	}
	select {
	case gate.slots <- struct{}{}:
		return gate.acquired(ctx)
	default:
	}

	gate.waiting.Add(1)
	defer gate.waiting.Add(-1)
	select {
	case <-ctx.Done():
		return nil, false
	case gate.slots <- struct{}{}:
		return gate.acquired(ctx)
	}
}

func (gate *continuationConcurrencyGate) acquired(ctx context.Context) (func(), bool) {
	// Cancellation and an available slot can win the select together. Return
	// that reservation immediately when cancellation is already observable.
	if ctx.Err() != nil {
		<-gate.slots
		return nil, false
	}
	gate.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			gate.active.Add(-1)
			<-gate.slots
		})
	}, true
}

func (gate *continuationConcurrencyGate) snapshot() (active, waiting int64) {
	return gate.active.Load(), gate.waiting.Load()
}
