package main

import (
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise the normal gateway entrypoint without network traffic or real sleeps.
const continuationAtCapacity = `{"error":{"type":"rate_limit_error","message":"并发请求数已达到上限，请稍后再试"}}`

func TestContinuationCapacityLastAttempt(t *testing.T) {
	for _, finalStatus := range []int{200, 429, 503} {
		t.Run(strconv.Itoa(finalStatus), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lastBody := map[int]string{200: continuationSessionOKSSE, 429: continuationAtCapacity, 503: "Service temporarily unavailable"}[finalStatus]
				start := time.Now()
				g, f := busyTestGateway(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
					if n > continuationMaxAttempts || time.Since(start) != time.Duration(n-1)*100*time.Millisecond {
						t.Fatalf("unexpected attempt %d at %s", n, time.Since(start))
					}
					if req.body != continuationRotationFixture || req.header.Get("Session_ID") != "original" ||
						req.header.Get("Authorization") != "Bearer test" {
						t.Fatal("request changed during a concurrency retry")
					}
					res := continuationLocalResponse(429, continuationAtCapacity)
					if n == continuationMaxAttempts {
						res = continuationLocalResponse(finalStatus, lastBody)
					}
					res.Header.Set("X-Request-Id", strconv.Itoa(n))
					return res, nil
				})
				w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "test", "original", "thread"))
				if n := len(f.observed()); n != continuationMaxAttempts || w.Code != finalStatus || w.Body.String() != lastBody ||
					w.Header().Get("X-Request-Id") != strconv.Itoa(continuationMaxAttempts) || g.counters.busyAttempts.Load() != uint64(continuationMaxAttempts-1) {
					t.Fatalf("attempts=%d status=%d retries=%d", n, w.Code, g.counters.busyAttempts.Load())
				}
				if g.counters.busySuccess.Load()+g.counters.busyFailure.Load() != 1 ||
					(g.counters.busySuccess.Load() == 1) != (finalStatus == 200) {
					t.Fatal("wrong final status counters")
				}
				t.Logf("%d attempts, elapsed %s, HTTP %d", len(f.observed()), time.Since(start), w.Code)
			})
		})
	}
}

func TestContinuationCapacitySharedPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const users = 12
		var mu sync.Mutex
		seen := map[string]bool{}
		var times []time.Time
		g, _ := busyTestGateway(t, func(req continuationObservedRequest, _ int) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			session := req.header.Get("Session_ID")
			if !seen[session] {
				seen[session] = true
				return continuationLocalResponse(429, continuationAtCapacity), nil
			}
			times = append(times, time.Now())
			return continuationLocalResponse(200, continuationSessionOK), nil
		})
		var requests sync.WaitGroup
		for i := range users {
			requests.Go(func() {
				session := "test-" + strconv.Itoa(i)
				w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "test", session, ""))
				if w.Code != 200 {
					t.Errorf("final status %d", w.Code)
				}
			})
		}
		requests.Wait()
		if len(times) != users {
			t.Fatalf("got %d retries for %d users", len(times), users)
		}
		for i := 1; i < len(times); i++ {
			if d := times[i].Sub(times[i-1]); d < 100*time.Millisecond {
				t.Fatalf("retry %d after only %s", i, d)
			}
		}
	})
}
