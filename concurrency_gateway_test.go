package main

import (
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
)

func TestContinuationConcurrencyHoldsSlotUntilSSECompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := make(chan *io.PipeWriter, 3)
		g, f := continuationFixture(t, func(continuationObservedRequest, int) (*http.Response, error) {
			reader, writer := io.Pipe()
			arrivals <- writer
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}, nil
		})
		g.continuationConcurrency = newContinuationConcurrencyGate(2)
		var pending sync.WaitGroup
		for i := 0; i < 3; i++ {
			pending.Go(func() {
				w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fixture-key", "", ""))
				if w.Code != 200 {
					t.Errorf("final status %d", w.Code)
				}
			})
		}
		first, second := <-arrivals, <-arrivals
		synctest.Wait()
		if active, waiting := g.continuationConcurrency.snapshot(); active != 2 || waiting != 1 {
			t.Fatalf("active=%d waiting=%d", active, waiting)
		}
		if _, err := io.WriteString(first, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible\"}\n\n"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(f.observed()) != 2 {
			t.Fatal("streaming output released an active slot early")
		}
		completed := "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
		if _, err := io.WriteString(first, completed); err != nil {
			t.Fatal(err)
		}
		first.Close()
		third := <-arrivals
		if len(f.observed()) != 3 {
			t.Fatal("queued request did not start after completion")
		}
		for _, writer := range []*io.PipeWriter{second, third} {
			if _, err := io.WriteString(writer, completed); err != nil {
				t.Fatal(err)
			}
			writer.Close()
		}
		pending.Wait()
		if active, waiting := g.continuationConcurrency.snapshot(); active != 0 || waiting != 0 {
			t.Fatal("completed stream retained a slot")
		}
	})
}

func TestContinuationConcurrencyCanceledQueuedRequestNeverReachesProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		arrivals := make(chan *io.PipeWriter, 3)
		g, f := continuationFixture(t, func(continuationObservedRequest, int) (*http.Response, error) {
			reader, writer := io.Pipe()
			arrivals <- writer
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader}, nil
		})
		g.continuationConcurrency = newContinuationConcurrencyGate(2)
		var pending sync.WaitGroup
		for i := 0; i < 2; i++ {
			pending.Go(func() {
				continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fixture-key", "", ""))
			})
		}
		first, second := <-arrivals, <-arrivals
		ctx, cancel := context.WithCancel(context.Background())
		pending.Go(func() {
			continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fixture-key", "", "").WithContext(ctx))
		})
		synctest.Wait()
		if _, waiting := g.continuationConcurrency.snapshot(); waiting != 1 {
			t.Fatal("request did not wait")
		}
		cancel()
		synctest.Wait()
		if len(f.observed()) != 2 {
			t.Fatal("canceled queued request was sent upstream")
		}
		first.Close()
		second.Close()
		pending.Wait()
		if active, waiting := g.continuationConcurrency.snapshot(); active != 0 || waiting != 0 {
			t.Fatal("cancellation leaked a slot")
		}
	})
}
