package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const windowLimit = `{"error":{"code":"invalid_request_error","type":"invalid_request_error","message":"当前会话上下文已接近 256K 上限，请直接新开一个会话继续"}}`

func windowFixture(turns, words int) string {
	raw := strings.Replace(string(continuationTranscriptFixture(turns, nil)), "fixture-model", "summary-model", 1)
	raw = strings.Replace(raw, "question 0", "EARLY_REFERENCE", 1)
	raw = strings.Replace(raw, "answer 0", "first answer"+strings.Repeat(" word", words), 1)
	return strings.Replace(raw, `"after" :`, `"prompt_cache_key":"session","client_metadata":{"session_id":"session"},"after":`, 1)
}

func TestContinuationWindowProactive(t *testing.T) {
	body := windowFixture(12, 265000)
	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		return continuationLocalResponse(200, continuationSessionOKSSE), nil
	})
	g.contextModel = "summary-model"
	for i := 0; i < 2; i++ {
		w := continuationSend(g, continuationLocalRequest(body, "key", "session", "thread"))
		if w.Code != 200 || w.Body.String() != continuationSessionOKSSE {
			t.Fatal("delivery failed")
		}
		body = strings.Replace(body, "pending task", "pending task appended", 1)
	}
	seen := f.observed()
	if len(seen) != 2 || seen[0].header.Get("Session_id") != seen[1].header.Get("Session_id") || g.counters.windowReductions.Load() != 2 ||
		g.counters.windowAttempts.Load() != 0 || g.counters.turnErrors.Load() != 0 {
		t.Fatal("window state incorrect")
	}
	for i, c := range seen {
		id := c.header.Get("Session_id")
		if id != "session" || len(c.body) > 50000 || strings.Count(c.body, continuationSummaryLabel) != 1 || !json.Valid([]byte(c.body)) {
			t.Fatal("invalid reduced request")
		}
		for _, s := range []string{"EARLY_REFERENCE", "first answer", "question 11", "answer 11", "pending task", `"prompt_cache_key":"` + id + `"`, `"session_id":"` + id + `"`, `"before" : 90071992547409931234567890`, `"name":"retained"`} {
			if !strings.Contains(c.body, s) {
				t.Fatalf("missing field %s", s)
			}
		}
		if strings.Contains(c.body, "appended") != (i == 1) {
			t.Fatal("stale window")
		}
	}
}

func TestContinuationWindowMixedRecovery(t *testing.T) {
	const stream = "data: " + `{"type":"response.failed","response":` + windowLimit + "}\n\n"
	for _, tc := range []struct {
		name                      string
		sequence                  []string
		status, attempts, success int
	}{
		{"context", []string{windowLimit, continuationSessionOK}, 200, 1, 1},
		{"stream", []string{stream, continuationSessionOKSSE}, 200, 1, 1},
		{"turn then context", []string{continuationTurnError, windowLimit, continuationSessionOK}, 200, 1, 1},
		{"context then turn", []string{windowLimit, continuationTurnError, continuationSessionOK}, 200, 1, 0},
		{"two refusals", []string{windowLimit, windowLimit}, 400, 1, 0},
		{"shared budget", []string{windowLimit, continuationTurnError, windowLimit}, 400, 1, 0},
		{"rejected after partial", []string{windowLimit, "data: " + `{"type":"response.output_text.delta","delta":"partial"}` + "\n\n" + stream}, 200, 1, 0},
		{"lost response", []string{windowLimit, "lost"}, 502, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := windowFixture(36, 12000)
			g, f := continuationFixture(t, func(c continuationObservedRequest, n int) (*http.Response, error) {
				if n > len(tc.sequence) {
					t.Fatal("too many attempts")
				}
				out := tc.sequence[n-1]
				if out == "lost" {
					return nil, errors.New("lost")
				}
				if strings.HasPrefix(out, "data:") || out == continuationSessionOK {
					return continuationLocalResponse(200, out), nil
				}
				return continuationLocalResponse(400, out), nil
			})
			g.contextModel = "summary-model"
			w := continuationSend(g, continuationLocalRequest(body, "test", "session", "thread"))
			seen := f.observed()
			if w.Code != tc.status || len(seen) != len(tc.sequence) || int(g.counters.windowAttempts.Load()) != tc.attempts ||
				int(g.counters.windowSuccess.Load()) != tc.success || int(g.counters.windowFailure.Load()) != tc.attempts-tc.success {
				t.Fatalf("status %d got calls %d retry %d success %d", w.Code, len(seen), g.counters.windowAttempts.Load(), g.counters.windowSuccess.Load())
			}
			for i, c := range seen {
				if i == 0 || (tc.sequence[i-1] != windowLimit && tc.sequence[i-1] != stream) {
					continue
				}
				if len(c.body) >= len(seen[i-1].body) || c.header.Get("Session_id") != seen[i-1].header.Get("Session_id") ||
					!strings.Contains(c.body, continuationSummaryLabel) || !strings.Contains(c.body, "pending task") || !strings.Contains(c.body, "EARLY_REFERENCE") {
					t.Fatal("shorter input must stay on the same upstream and keep the task")
				}
			}
		})
	}
}

func TestContinuationWindowRememberedWithinScope(t *testing.T) {
	g, f := continuationFixture(t, func(c continuationObservedRequest, n int) (*http.Response, error) {
		if n == 1 {
			return continuationLocalResponse(400, windowLimit), nil
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	g.contextModel = "summary-model"
	body := windowFixture(36, 12000)
	for _, v := range []struct{ key, session, body string }{
		{"key", "session", body}, {"key", "session", strings.Replace(body, "pending task", "pending task plus more", 1)},
		{"other", "session", body}, {"key", "other", body}, {"key", "session", windowFixture(4, 12)},
	} {
		if w := continuationSend(g, continuationLocalRequest(v.body, v.key, v.session, "thread")); w.Code != 200 {
			t.Fatal("delivery")
		}
	}
	seen := f.observed()
	if len(seen) != 6 {
		t.Fatal("unexpected repeat")
	}
	for i, c := range seen {
		if strings.Contains(c.body, continuationSummaryLabel) != (i == 1 || i == 2) {
			t.Fatalf("scope leak at %d", i)
		}
	}
}

func TestContinuationWindowBlocks(t *testing.T) {
	body := windowFixture(12, 14000)
	for _, tc := range []struct{ name, from, to, header string }{
		{"other model", "summary-model", "another-model", ""},
		{"idempotency", "", "", "Idempotency-Key"},
		{"opaque state", "", "", "x-codex-turn-state"},
		{"server ref", `"input"`, `"previous_response_id":"opaque","input"`, ""},
		{"background", `"input"`, `"background":true,"input"`, ""},
		{"store", `"input"`, `"store":true,"input"`, ""},
		{"unsafe management", `"input"`, `"context_management":[{}],"input"`, ""},
		{"missing result", `"input" : [`, `"input" : [{"type":"function_call","call_id":"pending","name":"tool","arguments":"{}"},`, ""},
		{"duplicate role", `"role":"user"`, `"role":"developer","Role":"user"`, ""},
		{"unknown record", `"input" : [`, `"input" : [{"type":"unknown_record"},`, ""},
		{"compaction", `"client_metadata":{"session_id":"session"}`, `"client_metadata":{"session_id":"session","x-codex-turn-metadata":"{\"request_kind\":\"compaction\"}"}`, ""},
		{"no session", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(c continuationObservedRequest, n int) (*http.Response, error) {
				return continuationLocalResponse(400, windowLimit), nil
			})
			raw := strings.Replace(body, tc.from, tc.to, 1)
			if tc.from != "" && raw == body {
				t.Fatal("invalid test setup")
			}
			r := continuationLocalRequest(raw, "key", "session", "thread")
			if tc.name == "no session" {
				r = continuationLocalRequest(strings.Replace(raw, `"session_id":"session"`, "", 1), "key", "", "")
			}
			if tc.header != "" {
				r.Header.Set(tc.header, "opaque")
			}
			g.contextModel = "summary-model"
			w := continuationSend(g, r)
			if w.Code != 400 || w.Body.String() != windowLimit || len(f.observed()) != 1 || g.counters.windowReductions.Load() != 0 {
				t.Fatal("replayed blocked request")
			}
		})
	}
}

func TestContinuationWindowProtected(t *testing.T) {
	const dev = `{"type":"message","role":"developer","content":"PRIVATE_INSTRUCTION"}`
	const oldCall = `{"type":"function_call","name":"image","call_id":"media","arguments":"{}"}`
	const media = `{"type":"function_call_output","call_id":"media","output":[{"type":"input_image","image_url":"data:image/png;base64,abc"}]}`
	const call = `{"type":"function_call","call_id":"pendingA","name":"run","arguments":"{}"}`
	const custom = `{"type":"custom_tool_call","call_id":"pendingB","name":"run","input":"x"}`
	const tail = call + "," + custom + `,{"type":"function_call_output","call_id":"pendingA","output":"recent A"},{"type":"custom_tool_call_output","call_id":"pendingB","output":"recent B"}`
	const secret = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"NEVER_COPY"}`
	body := strings.Replace(windowFixture(50, 120000), `"input" : [`, `"input" : [`+strings.Join([]string{dev, oldCall, media, goalNoticeLast, secret}, ",")+",", 1)
	body = strings.Replace(body, `"pending task"}]}`, `"pending task"}]},`+tail, 1)
	g, f := continuationFixture(t, func(c continuationObservedRequest, n int) (*http.Response, error) {
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	g.contextModel = "summary-model"
	continuationSend(g, continuationLocalRequest(body, "key", "session", "thread"))
	sent := f.observed()[0].body
	if !strings.Contains(sent, continuationSummaryLabel) || strings.Contains(sent, "NEVER_COPY") || strings.Count(sent, "PRIVATE_INSTRUCTION") != 1 {
		t.Fatal("unsafe summary")
	}
	for _, raw := range []string{dev, oldCall, media, goalNoticeLast, tail, "pending task", "EARLY_REFERENCE"} {
		if strings.Count(sent, raw) != 1 {
			t.Fatalf("missing/duplicated protected item %s", raw)
		}
	}
	if handoffInputBlock(mustFixtureInput(t, []byte(sent))) != noBlock {
		t.Fatal("split tool chain")
	}
	if v := continuationExtractSummary([]json.RawMessage{json.RawMessage(`{"role":"developer","Role":"user","content":"hidden"}`), json.RawMessage(`{"role":"assistant","content":"answer"}`)}); v != "" {
		t.Fatal("role override")
	}
}

func TestContinuationWindowBudgetAndCancel(t *testing.T) {
	for _, reason := range []string{"attempt", "time", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g, f := continuationFixture(t, func(c continuationObservedRequest, n int) (*http.Response, error) {
				if reason == "cancel" {
					cancel()
				}
				return continuationLocalResponse(400, windowLimit), nil
			})
			body := windowFixture(36, 12000)
			r := continuationLocalRequest(body, "key", "session", "thread").WithContext(ctx)
			g.contextModel = "summary-model"
			var budget continuationRetryBudget
			if reason == "attempt" {
				budget.attempts = continuationMaxAttempts - 1
			}
			if reason == "time" {
				budget.end = time.Now().Add(-time.Second)
			}
			w := httptest.NewRecorder()
			g.serveContinuationResponses(w, r, []byte(body), &budget)
			if len(f.observed()) != 1 || g.counters.windowAttempts.Load() != 0 || !bytes.Equal(w.Body.Bytes(), []byte(windowLimit)) {
				t.Fatal("budget exceeded")
			}
		})
	}
}

func mustFixtureInput(t *testing.T, body []byte) []byte {
	t.Helper()
	root, err := handoffMembers(body)
	if err != nil {
		t.Fatal("invalid object")
	}
	return root["input"].raw(body)
}
