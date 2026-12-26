package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestContinuationBusyResponsePolicy(t *testing.T) {
	cases := []struct {
		name            string
		status          int
		data            string
		wantRetry, fast bool
	}{
		{"concurrency", 429, continuationAtCapacity, true, true},
		{"continuation capacity 503", 503, `{"error":{"code":"api_error","message":"当前算力水位紧张，请稍后重试","type":"api_error"}}`, true, true},
		{"generic 503", 503, `{"error":{"code":"api_error","message":"Service temporarily unavailable"}}`, true, false},
		{"plain text", 429, "server busy", true, true},
		{"simple error", 429, `{"error":"并发请求数已达到上限，请稍后再试"}`, true, true},
		{"string quota", 429, `{"error":"额度不足"}`, false, false},
		{"embedded auth", 429, `{"error":{"code":401,"message":"busy"}}`, false, false},
		{"ambiguous", 429, `{"response":{"error":{"code":429}},"error":{"status_code":503}}`, false, false},
		{"unspecified", 429, "", true, false},
		{"rate", 429, `{"error":{"type":"rate_limit_error","message":"Too many requests"}}`, true, false},
		{"concurrency + rate", 429, `{"error":{"message":"并发请求过于频繁"}}`, true, false},
		{"typed quota", 429, `{"error":{"type":"insufficient_quota","message":"busy"}}`, false, false},
		{"quota message", 429, `{"error":{"message":"余额不足"}}`, false, false},
		{"bad request", 429, continuationTurnError, false, false},
		{"embedded 503", 429, `{"error":{"code":"503","message":"busy"}}`, true, true},
		{"SSE 503", 200, "event: error\ndata: {\"type\":\"api_error\",\"status_code\":503,\"message\":\"Service temporarily unavailable\"}\n\n", true, false},
		{"SSE capacity 503", 200, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"status\":503,\"message\":\"算力水位紧张\"}}}\n\n", true, true},
		{"auth", 401, continuationAtCapacity, false, false},
		{"missing auth", 429, `{"error":{"code":"invalid_api_key"}}`, false, false},
		{"normal result", 200, `{"output":[{"text":"429 busy"}]}`, false, false},
		{"completed", 429, continuationSessionOK, false, false},
		{"error after output", 429, `{"response":{"output":[{"text":"partial"}],"error":{"code":429}}}`, false, false},
		{"unknown SSE", 200, "data: {\"type\":\"error\",\"message\":\"429 busy\"}\n\n", false, false},
		{"SSE before output", 200, "event: error\r\ndata: {\"type\":\"rate_limit_error\",\"status_code\":429,\"message\":\"busy\"}\r\n\r\n", true, true},
		{"SSE 503", 200, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"status\":503,\"message\":\"busy\"}}}\n\n", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			retry, fast, _ := continuationBusyResponse(upstreamResponse{status: tc.status, body: []byte(tc.data), streamed: strings.Contains(tc.name, "SSE")})
			if retry != tc.wantRetry || fast != tc.fast {
				t.Fatalf("retry=%v fast=%v", retry, fast)
			}
		})
	}
}

func TestContinuationBusyRetriesAndPreservesResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var times []time.Duration
		start := time.Now()
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			times = append(times, time.Since(start))
			switch n {
			case 1:
				return continuationLocalResponse(429, continuationAtCapacity), nil
			case 2:
				resp := continuationLocalResponse(429, continuationAtCapacity)
				resp.Header.Set("Retry-After", "1")
				resp.Header.Set("X-Stale", "1")
				return resp, nil
			case 3:
				resp := continuationLocalResponse(429, continuationAtCapacity)
				resp.Header.Set("Retry-After", start.Add(3*time.Second).UTC().Format(http.TimeFormat))
				return resp, nil
			}
			return continuationLocalResponse(200, continuationSessionOKSSE), nil
		})
		req := continuationLocalRequest(fixtureRequest, "test-key", "session", "thread")
		result := continuationSend(g, req)
		if result.Code != 200 || result.Body.String() != continuationSessionOKSSE || result.Header().Get("X-Stale") != "" || result.Header().Get("Retry-After") != "" {
			t.Fatal("intermediate response leaked")
		}
		if !reflect.DeepEqual(times, []time.Duration{0, 100 * time.Millisecond, 1100 * time.Millisecond, 3 * time.Second}) {
			t.Fatal(times)
		}
		calls := f.observed()
		for _, call := range calls[1:] {
			if !reflect.DeepEqual(call, calls[0]) {
				t.Fatal("request changed")
			}
		}
		health := httptest.NewRecorder()
		g.health(health, httptest.NewRequest("GET", "/healthz", nil))
		var summary map[string]any
		if json.Unmarshal(health.Body.Bytes(), &summary) != nil || summary["busy_retry_success"] != float64(1) || summary["busy_retry_attempts"] != float64(3) || summary["busy_retry_failure"] != float64(0) || summary["session_rollover_attempts"] != float64(0) {
			t.Fatal("unexpected retry counts")
		}
	})
}

func TestContinuationRetries503HonorsRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var times []time.Duration
		const unavailable = `{"error":{"code":"api_error","message":"当前算力水位紧张，请稍后重试","type":"api_error"}}`
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			times = append(times, time.Since(start))
			if n == 1 {
				resp := continuationLocalResponse(http.StatusServiceUnavailable, unavailable)
				resp.Header.Set("Retry-After", "2")
				resp.Header.Set("X-Stale", "1")
				return resp, nil
			}
			return continuationLocalResponse(http.StatusOK, continuationSessionOK), nil
		})
		result := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "", ""))
		if len(f.observed()) != 2 || result.Code != http.StatusOK || time.Since(start) != 2*time.Second ||
			result.Body.String() != continuationSessionOK || result.Header().Get("X-Stale") != "" {
			t.Fatal("503 was not retried or intermediate response leaked")
		}
		if !reflect.DeepEqual(times, []time.Duration{0, 2 * time.Second}) || g.counters.busyAttempts.Load() != 1 {
			t.Fatal("Retry-After was not honored", times)
		}
	})
}

func TestContinuationOrdinary429UsesBusyRetryWithoutRollover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			if n == 1 {
				return continuationLocalResponse(http.StatusTooManyRequests, continuationAtCapacity), nil
			}
			return continuationLocalResponse(http.StatusOK, continuationSessionOKSSE), nil
		})
		w := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "same-client-session", "same-thread"))
		if w.Code != http.StatusOK || w.Body.String() != continuationSessionOKSSE || len(f.observed()) != 2 {
			t.Fatal("ordinary 429 did not use the existing busy retry")
		}
		if g.counters.busyAttempts.Load() != 1 || g.counters.sessionAttempts.Load() != 0 {
			t.Fatal("ordinary 429 entered turn-limit rollover")
		}
	})
}

func TestContinuationRetriesMixed429Then503(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var times []time.Duration
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			times = append(times, time.Since(start))
			switch n {
			case 1:
				return continuationLocalResponse(http.StatusTooManyRequests, continuationAtCapacity), nil
			case 2:
				return continuationLocalResponse(http.StatusServiceUnavailable, `{"error":{"message":"算力水位紧张"}}`), nil
			default:
				return continuationLocalResponse(http.StatusOK, continuationSessionOK), nil
			}
		})
		result := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "", ""))
		if len(f.observed()) != 3 || result.Code != http.StatusOK ||
			!reflect.DeepEqual(times, []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond}) {
			t.Fatal("429/503 sequence did not share the retry policy", times)
		}
	})
}

func TestContinuationBusyBackoffAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var times []time.Duration
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			times = append(times, time.Since(start))
			if n <= 3 {
				return continuationLocalResponse(429, "rate limited"), nil
			}
			resp := continuationLocalResponse(429, "slow down")
			resp.Header.Set("Retry-After", "600")
			return resp, nil
		})
		result := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "", ""))
		if !reflect.DeepEqual(times, []time.Duration{0, 100 * time.Millisecond, 300 * time.Millisecond, 700 * time.Millisecond}) {
			t.Fatal(times)
		}
		if len(f.observed()) != 4 || result.Code != 429 || result.Body.String() != "slow down" || result.Header().Get("Retry-After") != "600" || g.counters.busyFailure.Load() != 1 {
			t.Fatal("missing last rejection")
		}
	})
}

func TestContinuationBusyCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			time.AfterFunc(20*time.Millisecond, cancel)
			return continuationLocalResponse(429, continuationAtCapacity), nil
		})
		start := time.Now()
		continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "", "").WithContext(ctx))
		if len(f.observed()) != 1 || time.Since(start) != 20*time.Millisecond {
			t.Fatal("retried after cancel or waited too long")
		}
	})
}

func TestContinuationBusySSEBeforeAndAfterOutput(t *testing.T) {
	const busySSE = "data: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":429,\"message\":\"busy\"}}}\n\n"
	const partial = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n" + busySSE
	synctest.Test(t, func(t *testing.T) {
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			if n == 1 {
				return continuationLocalResponse(200, busySSE), nil
			}
			return continuationLocalResponse(429, partial), nil
		})
		result := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "test-session", ""))
		if len(f.observed()) != 2 || result.Code != 429 || result.Body.String() != partial || g.counters.busyFailure.Load() != 1 {
			t.Fatal("partial output replayed")
		}
	})
}

func TestContinuationBusyDoesNotReplayTransportError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, f := busyTestGateway(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
			if n == 1 {
				return continuationLocalResponse(429, continuationAtCapacity), nil
			}
			return nil, errors.New("read failed")
		})
		result := continuationSend(g, continuationLocalRequest(fixtureRequest, "test-key", "", ""))
		if len(f.observed()) != 2 || result.Code != 429 || result.Body.String() != continuationAtCapacity {
			t.Fatal("ambiguous error replayed or last rejection lost")
		}
	})
}

func busyTestGateway(t *testing.T, next func(continuationObservedRequest, int) (*http.Response, error)) (*gateway, *continuationLocalFixture) {
	t.Helper()
	g, f := continuationFixture(t, next)
	g.busyRetry = true
	return g, f
}
