package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const continuationTurnError = handoffTurnError

const continuationRotationFixture = `{"model":"fixture-model","stream":true,"instructions":"keep this instruction","input":"new question"}`

const continuationSessionOK = `{"id":"resp_local","status":"completed","output":[]}`
const continuationSessionOKSSE = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
	"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_local\",\"status\":\"completed\",\"output\":[]}}\n\n"
const continuationSessionLimitSSE = "data: {\"type\":\"response.failed\",\"response\":" + continuationTurnError + "}\n\n"

type continuationObservedRequest struct {
	body   string
	header http.Header
	path   string
}

type continuationLocalFixture struct {
	mu      sync.Mutex
	calls   []continuationObservedRequest
	handler func(continuationObservedRequest, int) (*http.Response, error)
}

func continuationFixture(t *testing.T, handler func(continuationObservedRequest, int) (*http.Response, error)) (*gateway, *continuationLocalFixture) {
	t.Helper()
	f := &continuationLocalFixture{handler: handler}
	upstream, _ := url.Parse("https://continuation.invalid")
	g := &gateway{upstream: upstream, continuationSessions: newContinuationSessionStore(), client: &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			call := continuationObservedRequest{string(body), req.Header.Clone(), req.URL.String()}
			f.mu.Lock()
			f.calls = append(f.calls, call)
			n := len(f.calls)
			f.mu.Unlock()
			if req.Method != "POST" || req.URL.String() != "https://continuation.invalid/v1/responses" {
				t.Errorf("unexpected local fixture destination %s %s", req.Method, req.URL.String())
			}
			return f.handler(call, n)
		}),
	}}
	return g, f
}

func (f *continuationLocalFixture) observed() []continuationObservedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]continuationObservedRequest(nil), f.calls...)
}

func continuationLocalResponse(status int, body string) *http.Response {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if strings.HasPrefix(body, "data:") {
		headers.Set("Content-Type", "text/event-stream")
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
}

func continuationLocalRequest(body, key, session, thread string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+key)
	if session != "" {
		r.Header.Set("Session_ID", session)
		r.Header.Set("Conversation_ID", session)
	}
	if thread != "" {
		r.Header.Set("Thread-Id", thread)
	}
	return r
}

func continuationSend(g *gateway, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	g.serve(w, r)
	return w
}

func TestContinuationSessionJSONAndSSERetryAndReuse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "JSON"
		if stream {
			name = "SSE"
		}
		t.Run(name, func(t *testing.T) {
			limit, status, success := continuationTurnError, 400, continuationSessionOK
			if stream {
				limit, status, success = continuationSessionLimitSSE, 200, continuationSessionOKSSE
			}
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n == 1 {
					return continuationLocalResponse(status, limit), nil
				}
				return continuationLocalResponse(200, success), nil
			})
			for n := 0; n < 2; n++ {
				w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
				if w.Code != 200 || w.Body.String() != success {
					t.Fatalf("request %d status=%d body=%s", n, w.Code, w.Body.String())
				}
			}
			calls := f.observed()
			if len(calls) != 3 {
				t.Fatalf("calls=%d", len(calls))
			}
			id := calls[1].header.Get("Session_ID")
			if !regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`).MatchString(id) {
				t.Fatalf("invalid new UUID %q", id)
			}
			if calls[0].header.Get("Session_ID") != "source-session" || calls[2].header.Get("Session_ID") != id {
				t.Fatal("session mapping was not reused")
			}
			for i, c := range calls {
				if c.body != continuationRotationFixture || c.header.Get("Authorization") != "Bearer fake-key" {
					t.Fatalf("payload or key changed on call %d", i)
				}
				if i > 0 && (c.header.Get("Conversation_ID") != id || c.header.Get("Thread-Id") != id) {
					t.Fatal("headers diverged")
				}
			}
			if g.counters.sessionRotations.Load() != 1 || g.counters.sessionAttempts.Load() != 1 || g.counters.sessionSuccess.Load() != 1 || g.counters.compactCalls.Load() != 0 {
				t.Fatal("unexpected rollover counters")
			}
		})
	}
}

func TestContinuationSessionRepeatedLimitStopsAfterOneRetry(t *testing.T) {
	for _, body := range []string{continuationTurnError, continuationSessionLimitSSE} {
		t.Run(body[:8], func(t *testing.T) {
			status := 400
			if strings.HasPrefix(body, "data:") {
				status = 200
			}
			g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
				return continuationLocalResponse(status, body), nil
			})
			w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
			if len(f.observed()) != 2 || w.Code != status || w.Body.String() != body {
				t.Fatal("repeated rejection was replayed or changed")
			}
			if g.counters.sessionRotations.Load() != 1 || g.counters.sessionAttempts.Load() != 1 || g.counters.sessionFailure.Load() != 1 {
				t.Fatal("incorrect failure counters")
			}
		})
	}
}

func TestContinuationSessionConcurrentCompareAndSwap(t *testing.T) {
	const count = 12
	var rejected atomic.Int32
	gate := make(chan struct{})
	g, f := continuationFixture(t, func(c continuationObservedRequest, _ int) (*http.Response, error) {
		if c.header.Get("Session_ID") == "source-session" {
			if rejected.Add(1) == count {
				close(gate)
			}
			select {
			case <-gate:
			case <-time.After(3 * time.Second):
				return nil, errors.New("local fixture barrier timeout")
			}
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
			if w.Code != 200 {
				t.Errorf("concurrent status=%d", w.Code)
			}
		}()
	}
	close(start)
	wg.Wait()
	calls := f.observed()
	if len(calls) != 2*count {
		t.Fatalf("calls=%d", len(calls))
	}
	ids := make(map[string]bool)
	for _, c := range calls {
		if id := c.header.Get("Session_ID"); id != "source-session" {
			ids[id] = true
		}
	}
	if len(ids) != 1 || g.counters.sessionRotations.Load() != 1 || g.counters.sessionAttempts.Load() != count {
		t.Fatalf("rotation race ids=%d rotations=%d attempts=%d", len(ids), g.counters.sessionRotations.Load(), g.counters.sessionAttempts.Load())
	}
}

func TestContinuationSessionScopeIsolation(t *testing.T) {
	for _, tc := range []struct{ name, key, model, thread string }{
		{"credential", "fake-key-b", "fixture-model", "source-thread"},
		{"model", "fake-key-a", "other-model", "source-thread"},
		{"thread", "fake-key-a", "fixture-model", "different-thread"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n == 1 {
					return continuationLocalResponse(400, continuationTurnError), nil
				}
				return continuationLocalResponse(200, continuationSessionOK), nil
			})
			continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key-a", "source-session", "source-thread"))
			body := strings.Replace(continuationRotationFixture, "fixture-model", tc.model, 1)
			continuationSend(g, continuationLocalRequest(body, tc.key, "source-session", tc.thread))
			calls := f.observed()
			if len(calls) != 3 {
				t.Fatalf("calls=%d", len(calls))
			}
			if calls[2].header.Get("Session_ID") != "source-session" || calls[2].header.Get("Thread-Id") != tc.thread {
				t.Fatal("a different credential, model or thread inherited the prior mapping")
			}
		})
	}
}

func TestContinuationSessionPreservesToolsMediaAndExactBytes(t *testing.T) {
	const payload = `{
  "model" : "fixture-model",
  "stream": true,
  "metadata": {"large_number":90071992547409931234567890},
  "tools" : [{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"n":{"type":"integer","default":90071992547409931234567890}}}}],
  "input" : [
    {"type":"message", "role":"user", "content":[{"type":"input_text","text":"source-session"},{"type":"input_image","image_url":"data:image/png;base64,Zml4dHVyZQ=="}]},
    {"type":"function_call","name":"lookup","call_id":"call_fixture","arguments":"{\"n\":90071992547409931234567890}"},
    {"type":"function_call_output","call_id":"call_fixture","output":"line one\nline two"},
    {"type":"message","role":"user","content":"continue"}
  ]
}`
	g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
		if n == 1 {
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	w := continuationSend(g, continuationLocalRequest(payload, "fake-key", "source-session", "source-thread"))
	calls := f.observed()
	if w.Code != 200 || len(calls) != 2 {
		t.Fatalf("status=%d calls=%d", w.Code, len(calls))
	}
	if calls[0].body != payload {
		t.Fatal("normal request changed")
	}
	continuationRestoreTranscript(t, []byte(payload), []byte(calls[1].body))
	for _, c := range calls {
		if c.header.Get("Session_ID") != "source-session" {
			t.Fatal("transcript recovery changed the original identity")
		}
	}
}

func TestContinuationSessionIdentityMetadataAndCacheRewrite(t *testing.T) {
	for _, cache := range []string{"source-session", "independent-cache-key"} {
		t.Run(cache, func(t *testing.T) {
			const template = `{
 "model":"fixture-model",
 "input":[{"type":"message","role":"user","content":"source-session"}],
 "prompt_cache_key" : "CACHE",
 "client_metadata" : { "session_id" : "body-session", "thread_id" : "body-thread", "conversation_id" : "body-chat", "installation_id" : "device-unchanged", "x-codex-turn-metadata" : "{\"session_id\":\"embedded-session\",\"thread_id\":\"embedded-thread\",\"conversation_id\":\"embedded-chat\",\"installation_id\":\"embedded-device\",\"extra\":90071992547409931234567890}"}
}`
			payload := strings.Replace(template, "CACHE", cache, 1)
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n == 1 {
					return continuationLocalResponse(400, continuationTurnError), nil
				}
				return continuationLocalResponse(200, continuationSessionOK), nil
			})
			r := continuationLocalRequest(payload, "fake-key", "source-session", "source-thread")
			r.Header.Set("session-id", "dash-session")
			r.Header.Set("conversation-id", "dash-conversation")
			r.Header.Set("thread_id", "underscore-thread")
			r.Header.Set("x-codex-session-id", "codex-session")
			r.Header.Set("x-session-id", "generic-session")
			r.Header.Set("x-codex-installation-id", "device-header")
			r.Header.Set("x-codex-turn-metadata", `{"session_id":"header-embedded-session","thread_id":"header-embedded-thread","conversation_id":"header-embedded-chat","installation_id":"header-device","trace":90071992547409931234567890}`)
			w := continuationSend(g, r)
			calls := f.observed()
			if w.Code != 200 || len(calls) != 2 {
				t.Fatalf("status=%d calls=%d", w.Code, len(calls))
			}
			id := calls[1].header.Get("session_id")
			for _, header := range []string{"session_id", "conversation_id", "thread-id", "session-id", "conversation-id", "thread_id", "x-codex-session-id", "x-session-id"} {
				if calls[1].header.Get(header) != id {
					t.Errorf("%s identity mismatch", header)
				}
			}
			expected := payload
			for _, field := range []struct{ key, old string }{{"session_id", "body-session"}, {"thread_id", "body-thread"}, {"conversation_id", "body-chat"}} {
				expected = strings.Replace(expected, `"`+field.key+`" : "`+field.old+`"`, `"`+field.key+`" : "`+id+`"`, 1)
			}
			for _, old := range []string{"embedded-session", "embedded-thread", "embedded-chat"} {
				expected = strings.Replace(expected, old, id, 1)
			}
			if cache == "source-session" {
				expected = strings.Replace(expected, `"prompt_cache_key" : "source-session"`, `"prompt_cache_key" : "`+id+`"`, 1)
			}
			if calls[1].body != expected {
				t.Fatalf("unexpected body splice\ngot %s\nwant %s", calls[1].body, expected)
			}
			var headerMeta map[string]json.RawMessage
			if json.Unmarshal([]byte(calls[1].header.Get("x-codex-turn-metadata")), &headerMeta) != nil {
				t.Fatal("invalid rewritten header metadata")
			}
			for _, k := range []string{"session_id", "thread_id", "conversation_id"} {
				var value string
				_ = json.Unmarshal(headerMeta[k], &value)
				if value != id {
					t.Errorf("embedded header %s not rewritten", k)
				}
			}
			if string(headerMeta["trace"]) != "90071992547409931234567890" || string(headerMeta["installation_id"]) != `"header-device"` || calls[1].header.Get("x-codex-installation-id") != "device-header" {
				t.Fatal("non-session identity fields changed")
			}
			if r.Header.Get("session_id") != "source-session" || calls[0].body != payload {
				t.Fatal("incoming request was mutated")
			}
		})
	}
}

func TestContinuationSessionPartialResponsesAreNeverReplayed(t *testing.T) {
	partial := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" + continuationSessionLimitSSE
	for _, retryPartial := range []bool{false, true} {
		name := "first response partial"
		if retryPartial {
			name = "retry partial"
		}
		t.Run(name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if retryPartial && n == 1 {
					return continuationLocalResponse(400, continuationTurnError), nil
				}
				return continuationLocalResponse(200, partial), nil
			})
			w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
			wantCalls := 1
			if retryPartial {
				wantCalls = 2
			}
			if len(f.observed()) != wantCalls || w.Body.String() != partial {
				t.Fatal("partial output was changed or replayed")
			}
			if retryPartial && (g.counters.sessionFailure.Load() != 1 || g.counters.sessionSuccess.Load() != 0) {
				t.Fatal("partial retry counted as success")
			}
		})
	}
}

func TestContinuationSessionTransportFailureKeepsPublishedMapping(t *testing.T) {
	g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
		switch n {
		case 1:
			return continuationLocalResponse(400, continuationTurnError), nil
		case 2:
			return nil, errors.New("synthetic lost response")
		default:
			return continuationLocalResponse(200, continuationSessionOK), nil
		}
	})
	w := continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
	if w.Code != 400 || w.Body.String() != continuationTurnError {
		t.Fatal("lost retry must preserve original error")
	}
	w = continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
	calls := f.observed()
	if w.Code != 200 || len(calls) != 3 || calls[1].header.Get("session_id") == "source-session" || calls[1].header.Get("session_id") != calls[2].header.Get("session_id") {
		t.Fatal("uncertain retry rolled back its published mapping")
	}
	if g.counters.sessionFailure.Load() != 1 || g.counters.sessionAttempts.Load() != 1 {
		t.Fatal("transport retry counters incorrect")
	}
}

func TestContinuationSessionUnsupportedRequestsDoNotRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edit       func(*http.Request)
		body       string
		noIdentity bool
	}{
		{name: "previous response", body: `{"model":"fixture-model","input":"continue","previous_response_id":"resp_old"}`},
		{name: "server conversation", body: `{"model":"fixture-model","input":"continue","conversation":"conv_old"}`},
		{name: "background", body: `{"model":"fixture-model","input":"continue","background":true}`},
		{name: "item reference", body: `{"model":"fixture-model","input":[{"type":"item_reference","id":"msg_old"}]}`},
		{name: "orphan tool result", body: `{"model":"fixture-model","input":[{"type":"function_call_output","call_id":"orphan","output":"hello"}]}`},
		{name: "unfinished tool", body: `{"model":"fixture-model","input":[{"type":"function_call","call_id":"call_old","name":"lookup","arguments":"{}"}]}`},
		{name: "duplicate root", body: `{"model":"fixture-model","model":"another","input":"continue"}`},
		{name: "no identity", noIdentity: true},
		{name: "idempotency", edit: func(r *http.Request) { r.Header.Set("Idempotency-Key", "fake-idempotency") }},
		{name: "x idempotency", edit: func(r *http.Request) { r.Header.Set("X-Idempotency-Key", "fake-idempotency") }},
		{name: "turn state", edit: func(r *http.Request) { r.Header.Set("x-codex-turn-state", "opaque-fixture") }},
		{name: "ambiguous headers", edit: func(r *http.Request) { r.Header.Add("session_id", "another-session") }},
		{name: "malformed metadata", edit: func(r *http.Request) { r.Header.Set("x-codex-turn-metadata", "not JSON") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
				return continuationLocalResponse(400, continuationTurnError), nil
			})
			body := tc.body
			if body == "" {
				body = continuationRotationFixture
			}
			session, thread := "source-session", "source-thread"
			if tc.noIdentity {
				session, thread = "", ""
			}
			r := continuationLocalRequest(body, "fake-key", session, thread)
			if tc.edit != nil {
				tc.edit(r)
			}
			w := continuationSend(g, r)
			var result responseEnvelope
			if len(f.observed()) != 1 || w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
				result.Error == nil || result.Error.Code != "invalid_request_error" ||
				!strings.Contains(result.Error.Message, "Ctrl+N") {
				t.Fatal("unsupported request was retried or did not give new-chat guidance")
			}
			if g.counters.sessionAttempts.Load() != 0 || g.counters.sessionBlocked.Load() != 1 {
				t.Fatal("unsupported request counters incorrect")
			}
		})
	}
}

func TestContinuationUnrotatedEntriesAreReclaimed(t *testing.T) {
	store := newContinuationSessionStore()
	store.capacity = 1
	for i := 0; i < 2100; i++ {
		key := sha256.Sum256([]byte(strings.Repeat("x", i)))
		e, done := store.acquire(key)
		if e == nil {
			t.Fatal("ordinary sessions filled rollover store")
		}
		done()
		if len(store.entries) != 0 {
			t.Fatal("unrotated entry retained without active requests")
		}
	}
}

func TestContinuationScopedRequestKeepsExistingMappingWithoutRetry(t *testing.T) {
	for _, kind := range []string{"previous_response_id", "conversation", "Idempotency-Key", "x-codex-turn-state"} {
		t.Run(kind, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n == 2 {
					return continuationLocalResponse(200, continuationSessionOK), nil
				}
				return continuationLocalResponse(400, continuationTurnError), nil
			})
			continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
			nextBody := continuationRotationFixture
			if kind == "previous_response_id" || kind == "conversation" {
				var payload map[string]json.RawMessage
				_ = json.Unmarshal([]byte(continuationRotationFixture), &payload)
				payload[kind] = json.RawMessage(`"opaque-ref"`)
				encoded, _ := json.Marshal(payload)
				nextBody = string(encoded)
			}
			r := continuationLocalRequest(nextBody, "fake-key", "source-session", "source-thread")
			if kind == "Idempotency-Key" || kind == "x-codex-turn-state" {
				r.Header.Set(kind, "opaque-header")
			}
			got := continuationSend(g, r)
			calls := f.observed()
			if len(calls) != 3 || got.Code != 400 {
				t.Fatal("scoped request retried")
			}
			mapped := calls[1].header.Get("session_id")
			if mapped == "source-session" || calls[2].header.Get("session_id") != mapped || calls[2].body != nextBody {
				t.Fatal("scoped request lost its existing mapping or server reference")
			}
			if (kind == "Idempotency-Key" || kind == "x-codex-turn-state") && calls[2].header.Get(kind) != "opaque-header" {
				t.Fatal("scoped header changed")
			}
		})
	}
}

func TestContinuationSecondarySessionIdentitiesIsolateScopes(t *testing.T) {
	one := continuationLocalRequest(continuationRotationFixture, "fake-key", "same-session", "thread-one")
	two := continuationLocalRequest(continuationRotationFixture, "fake-key", "same-session", "thread-two")
	a, err := continuationPlan(one, []byte(continuationRotationFixture), "https://continuation.invalid")
	if err != nil {
		t.Fatal(err)
	}
	b, err := continuationPlan(two, []byte(continuationRotationFixture), "https://continuation.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if a.key == b.key {
		t.Fatal("distinct threads under the same session share a mapping")
	}
}

func TestContinuationOpaqueHistoryNeedsExplicitMaterial(t *testing.T) {
	for _, item := range []string{
		`{"type":"reasoning","id":"rs_only"}`,
		`{"type":"reasoning","id":"rs_only","summary":[null]}`,
		`{"type":"compaction","id":"cmp_only"}`,
		`{"type":"compaction_summary","id":"cmp_only"}`,
	} {
		if handoffInputBlock([]byte("["+item+"]")) == noBlock {
			t.Fatalf("ID-only input accepted: %s", item)
		}
	}
	for _, item := range []string{
		`{"type":"reasoning","id":"rs_only","summary":[]}`,
		`{"type":"reasoning","id":"rs_only","summary":[],"encrypted_content":null}`,
		`{"type":"reasoning","encrypted_content":"opaque-fixture"}`,
		`{"type":"reasoning","summary":[{"type":"summary_text","text":"visible fixture"}]}`,
		`{"type":"compaction","encrypted_content":"opaque-fixture"}`,
	} {
		if handoffInputBlock([]byte("["+item+"]")) != noBlock {
			t.Fatalf("explicit input rejected: %s", item)
		}
	}
}

func TestContinuationCompletedEnvelopeWithErrorCountsAsFailure(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		for _, nested := range []bool{false, true} {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n == 1 {
					return continuationLocalResponse(400, continuationTurnError), nil
				}
				response := map[string]any{"status": "completed", "output": []any{}}
				errorValue := map[string]any{"code": "server_error", "message": "fixture failure"}
				event := map[string]any{"type": "response.completed", "response": response}
				if nested {
					response["error"] = errorValue
				} else {
					event["error"] = errorValue
				}
				var body []byte
				if streamed {
					body, _ = json.Marshal(event)
					return continuationLocalResponse(200, "data: "+string(body)+"\n\n"), nil
				}
				if !nested {
					response["error"] = errorValue
				}
				body, _ = json.Marshal(response)
				return continuationLocalResponse(200, string(body)), nil
			})
			continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fake-key", "source-session", "source-thread"))
			if len(f.observed()) != 2 || g.counters.sessionSuccess.Load() != 0 || g.counters.sessionFailure.Load() != 1 {
				t.Fatal("completed envelope with an error counted as success")
			}
		}
	}
}

func TestContinuationSessionTTLAndCapacityKeepActiveEntriesPinned(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := newContinuationSessionStore()
	store.capacity = 1
	store.ttl = time.Hour
	store.now = func() time.Time { return now }
	firstKey := sha256.Sum256([]byte("one"))
	secondKey := sha256.Sum256([]byte("two"))
	first, release := store.acquire(firstKey)
	if first == nil {
		t.Fatal("first acquire failed")
	}
	id, changed, err := first.rotate("")
	if err != nil || !changed || id == "" {
		t.Fatal("initial rotation failed")
	}
	now = now.Add(2 * time.Hour)
	blocked, releaseBlocked := store.acquire(secondKey)
	releaseBlocked()
	if blocked != nil || len(store.entries) != 1 {
		t.Fatal("active entry was evicted at capacity")
	}
	pinned, releasePinned := store.acquire(firstKey)
	if pinned != first || pinned.snapshot() != id {
		t.Fatal("active mapping disappeared after TTL")
	}
	releasePinned()
	release()
	now = now.Add(2 * time.Hour)
	second, releaseSecond := store.acquire(secondKey)
	defer releaseSecond()
	if second == nil || second == first || second.snapshot() != "" || len(store.entries) != 1 {
		t.Fatal("expired inactive entry was not reclaimed")
	}
	if _, found := store.entries[firstKey]; found {
		t.Fatal("expired first scope remained in store")
	}
}
