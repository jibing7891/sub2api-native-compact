package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const handoffTurnError = `{"error":{"code":"invalid_request_error","message":"当前会话已达 100 轮上限，请新开会话继续（前面已完成对话不受影响）","type":"invalid_request_error"}}`

const handoffSessionOK = `{"id":"resp_local","status":"completed","output":[]}`
const handoffSessionLimitSSE = "data: {\"type\":\"response.failed\",\"response\":" + handoffTurnError + "}\n\n"

type handoffObservedRequest struct {
	body   string
	header http.Header
	path   string
}

type handoffLocalFixture struct {
	mu      sync.Mutex
	calls   []handoffObservedRequest
	handler func(handoffObservedRequest, int) (*http.Response, error)
}

func handoffFixture(t *testing.T, handler func(handoffObservedRequest, int) (*http.Response, error)) (*gateway, *handoffLocalFixture) {
	t.Helper()
	f := &handoffLocalFixture{handler: handler}
	upstream, _ := url.Parse("https://handoff.invalid")
	g := &gateway{upstream: upstream, newChatOnly: true, client: &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			call := handoffObservedRequest{string(body), req.Header.Clone(), req.URL.String()}
			f.mu.Lock()
			f.calls = append(f.calls, call)
			n := len(f.calls)
			f.mu.Unlock()
			if req.Method != "POST" || req.URL.String() != "https://handoff.invalid/v1/responses" {
				t.Errorf("unexpected local fixture destination %s %s", req.Method, req.URL.String())
			}
			return f.handler(call, n)
		}),
	}}
	return g, f
}

func (f *handoffLocalFixture) observed() []handoffObservedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]handoffObservedRequest(nil), f.calls...)
}

func handoffLocalResponse(status int, body string) *http.Response {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	if strings.HasPrefix(body, "data:") {
		headers.Set("Content-Type", "text/event-stream")
	}
	return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body))}
}

func handoffLocalRequest(body, key, session, thread string) *http.Request {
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

func handoffSend(g *gateway, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	g.serve(w, r)
	return w
}

func TestHandoffAlreadyExhaustedConversation(t *testing.T) {
	// The upstream conversation was already exhausted when the proxy started.
	g, f := handoffFixture(t, func(req handoffObservedRequest, _ int) (*http.Response, error) {
		if req.header.Get("Session_ID") == "user-created-session" {
			return handoffLocalResponse(200, handoffSessionOK), nil
		}
		return handoffLocalResponse(400, handoffTurnError), nil
	})
	type envelope struct {
		Error struct{ Code, Type, Message string }
	}
	var original envelope
	if err := json.Unmarshal([]byte(handoffTurnError), &original); err != nil {
		t.Fatal(err)
	}
	items := []string{
		`{"type":"agent_message","content":[{"type":"input_text"}]}`,
		`{"type":"reasoning","id":"rs_private_reasoning"}`,
	}
	for i, item := range items {
		body := `{"model":"fixture-model","input":[` + item + `]}`
		w := handoffSend(g, handoffLocalRequest(body, "private-key", "old-session", "old-thread"))
		calls := f.observed()
		if len(calls) != i+1 || calls[i].body != body || calls[i].header.Get("Session_ID") != "old-session" {
			t.Fatalf("old request %d was changed or repeated", i+1)
		}
		var got envelope
		if w.Code != 400 || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
			got.Error.Code != original.Error.Code || got.Error.Type != original.Error.Type ||
			!strings.HasPrefix(got.Error.Message, original.Error.Message) || !strings.Contains(got.Error.Message, "Ctrl+N") {
			t.Fatalf("old request %d lost the provider error or new-chat hint", i+1)
		}
	}
	health := httptest.NewRecorder()
	g.health(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var stats struct {
		Reasons  map[string]uint64 `json:"new_chat_reasons"`
		Blocked  uint64            `json:"blocked"`
		Attempts uint64            `json:"compact_calls"`
	}
	if health.Code != 200 || json.Unmarshal(health.Body.Bytes(), &stats) != nil ||
		stats.Blocked != 2 || stats.Attempts != 0 || stats.Reasons["agent_message"] != 1 || stats.Reasons["reasoning_unavailable"] != 1 {
		t.Fatal("expected one block per reason and no retries")
	}
	for _, detail := range []string{"private-agent-text", "rs_private_reasoning", "old-session", "old-thread", "private-key"} {
		if strings.Contains(health.Body.String(), detail) {
			t.Fatal("health diagnostics leaked request details")
		}
	}
	const fresh = `{"model":"fixture-model","input":"new task"}`
	w := handoffSend(g, handoffLocalRequest(fresh, "private-key", "user-created-session", "new-thread"))
	if w.Code != 200 || w.Body.String() != handoffSessionOK || len(f.observed()) != 3 {
		t.Fatal("explicit new conversation should succeed in a single call")
	}
}

func TestHandoffBlockedSSEPreservesProviderError(t *testing.T) {
	g, f := handoffFixture(t, func(_ handoffObservedRequest, _ int) (*http.Response, error) {
		return handoffLocalResponse(200, handoffSessionLimitSSE), nil
	})
	const body = `{"model":"fixture-model","stream":true,"input":[{"type":"reasoning","id":"rs_old"}]}`
	w := handoffSend(g, handoffLocalRequest(body, "fake-key", "old-session", "old-thread"))
	if w.Code != 200 || w.Result().Header.Get("Content-Type") != "text/event-stream" ||
		w.Body.String() != handoffSessionLimitSSE || len(f.observed()) != 1 {
		t.Fatal("blocked stream was modified or retried")
	}
}

func TestHandoffScope(t *testing.T) {
	// Keep error fields used by Sub2 and unknown provider extensions intact.
	extended := strings.Replace(handoffTurnError, `{"error":`, `{"n":9007199254740993,"error":`, 1)
	for _, tc := range []struct {
		name   string
		status int
		raw    string
		hint   bool
	}{
		{"specific limit", 400, extended, true},
		{"generic turn error", 400, turnError, false},
		{"quota", 400, strings.ReplaceAll(handoffTurnError, "invalid_request_error", "insufficient_quota"), false},
		{"rate limit", 429, handoffTurnError, false},
		{"other parameter", 400, strings.Replace(handoffTurnError, "轮上限", "字上限", 1), false},
		{"duplicate key", 400, strings.Replace(handoffTurnError, `"message":`, `"message":"first","message":`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := handoffFixture(t, func(_ handoffObservedRequest, _ int) (*http.Response, error) {
				resp := handoffLocalResponse(tc.status, tc.raw)
				resp.Header.Set("ETag", "fixture")
				return resp, nil
			})
			r := handoffLocalRequest(fixtureRequest, "fixture-key", "old-session", "old-thread")
			r.Header.Set("x-codex-turn-state", "private-turn-state")
			w := handoffSend(g, r)
			if w.Code != tc.status || len(f.observed()) != 1 {
				t.Fatal("unexpected request count or status")
			}
			if !tc.hint {
				if w.Body.String() != tc.raw || w.Result().Header.Get("ETag") != "fixture" {
					t.Fatal("unrelated or ambiguous response changed")
				}
				return
			}
			if w.Result().Header.Get("ETag") != "" || !strings.Contains(w.Body.String(), "9007199254740993") ||
				!strings.Contains(w.Body.String(), "原会话的状态") || strings.Contains(w.Body.String(), "private-turn-state") ||
				g.counters.blockReasons[turnState].Load() != 1 {
				t.Fatal("unsafe annotation or incorrect classification")
			}
		})
	}
}

func TestHandoffToolAndUnknownItemDiagnostics(t *testing.T) {
	var original responseEnvelope
	if err := json.Unmarshal([]byte(handoffTurnError), &original); err != nil || original.Error == nil {
		t.Fatal("invalid error fixture")
	}
	for _, tc := range []struct{ name, item, reason string }{
		{"additional tools", `{"type":"additional_tools","role":"developer","tools":[{"type":"mcp","server_label":"private_tool"}]}`, "additional_tools"},
		{"direct namespace", `{"type":"namespace","name":"private_tool"}`, "tool_definition"},
		{"tool search call", `{"type":"tool_search_call","call_id":"fixture","arguments":{"query":"private_tool"}}`, "tool_search"},
		{"tool search output", `{"type":"tool_search_output","call_id":"fixture","tools":[{"type":"namespace","name":"private_tool"}]}`, "tool_search"},
		{"local shell", `{"type":"local_shell_call","call_id":"fixture","action":{"type":"exec","command":["private_tool"]}}`, "shell_call"},
		{"mcp call", `{"type":"mcp_tool_call","call_id":"fixture","name":"private_tool","arguments":"{}"}`, "mcp_call"},
		{"unknown type", `{"type":"private_type_sensitive_fixture","name":"private_tool"}`, "unsupported_item"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := handoffFixture(t, func(_ handoffObservedRequest, _ int) (*http.Response, error) {
				return handoffLocalResponse(http.StatusBadRequest, handoffTurnError), nil
			})
			body := `{"model":"fixture-model","input":[` + tc.item + `,{"role":"user","content":"private_prompt"}]}`
			w := handoffSend(g, handoffLocalRequest(body, "fixture-key", "old-session", "old-thread"))
			if calls := f.observed(); len(calls) != 1 || calls[0].body != body {
				t.Fatal("request was repeated or changed")
			}
			var got responseEnvelope
			if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Error == nil ||
				got.Error.Code != original.Error.Code || !strings.HasPrefix(got.Error.Message, original.Error.Message) {
				t.Fatal("lost the original provider error")
			}
			health := httptest.NewRecorder()
			g.health(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			var stats struct {
				Reasons map[string]uint64 `json:"new_chat_reasons"`
			}
			if health.Code != http.StatusOK || json.Unmarshal(health.Body.Bytes(), &stats) != nil ||
				len(stats.Reasons) != 1 || stats.Reasons[tc.reason] != 1 {
				t.Fatalf("expected a single block for %s", tc.reason)
			}
			for _, detail := range []string{"private_tool", "private_nested", "private_type_sensitive_fixture", "private_prompt"} {
				if strings.Contains(w.Body.String(), detail) || strings.Contains(health.Body.String(), detail) {
					t.Fatal("diagnostics leaked a private request field")
				}
			}
		})
	}
}

func TestHandoffLocalBillingAndMissingKey(t *testing.T) {
	g := &gateway{newChatOnly: true, upstream: &url.URL{Scheme: "https", Host: "handoff.invalid"}, client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected outbound request")
		return nil, io.ErrUnexpectedEOF
	})}}
	for _, tc := range []struct {
		method, path, key string
		status            int
	}{
		{"GET", "/v1/sub2api/billing", "Bearer fixture-key", 404},
		{"GET", "/v1/sub2api/billing", "", 401},
		{"POST", "/v1/responses", "", 401},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", tc.key)
		w := httptest.NewRecorder()
		g.serve(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: status %d", tc.path, w.Code)
		}
	}
}

func TestHandoffInputAllowsSelfContainedCodexHistory(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "additional tools with nested namespace",
			body: `[{"type":"additional_tools","role":"developer","id":"tools_old","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"file_id":{"type":"string"}}}},{"type":"namespace","name":"local","tools":[{"type":"custom","name":"shell","format":{"type":"text"}}]}]},{"type":"message","role":"user","content":"continue"}]`,
		},
		{
			name: "plain agent message",
			body: `[{"type":"agent_message","author":"/root/one","recipient":"/root","content":[{"type":"input_text","text":"completed context"},{"type":"encrypted_content","encrypted_content":"opaque-fixture"}]},{"type":"message","role":"user","content":"continue"}]`,
		},
		{
			name: "empty reasoning shell with id",
			body: `[{"type":"reasoning","id":"rs_shell","summary":[],"encrypted_content":null},{"type":"message","role":"user","content":"continue"}]`,
		},
		{
			name: "paired function call and output",
			body: `[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"done"},{"type":"message","role":"user","content":"continue"}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handoffInputBlock([]byte(tc.body)); got != noBlock {
				t.Fatalf("input rejected with reason %d", got)
			}
		})
	}
}

func TestHandoffInputKeepsUnsafeAndIncompleteHistoryBlocked(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"hosted tool", `[{"type":"additional_tools","role":"developer","tools":[{"type":"mcp","server_label":"stateful"}]},{"type":"message","role":"user","content":"continue"}]`},
		{"container bound function", `[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup","container_id":"container_1"}]},{"type":"message","role":"user","content":"continue"}]`},
		{"file bound function", `[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup","file_id":"file_1"}]},{"type":"message","role":"user","content":"continue"}]`},
		{"tool search", `[{"type":"tool_search_call","call_id":"search_1"},{"type":"message","role":"user","content":"continue"}]`},
		{"shell call", `[{"type":"local_shell_call","call_id":"shell_1"},{"type":"message","role":"user","content":"continue"}]`},
		{"mcp call", `[{"type":"mcp_tool_call","call_id":"mcp_1"},{"type":"message","role":"user","content":"continue"}]`},
		{"empty reasoning without id", `[{"type":"reasoning","summary":[],"encrypted_content":null},{"type":"message","role":"user","content":"continue"}]`},
		{"unpaired function", `[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"message","role":"user","content":"continue"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := handoffInputBlock([]byte(tc.body)); got == noBlock {
				t.Fatal("unsafe or incomplete input accepted")
			}
		})
	}
}

func TestHandoffNamedErrorsAndScope(t *testing.T) {
	var envelope struct{ Error json.RawMessage }
	if err := json.Unmarshal([]byte(handoffTurnError), &envelope); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, payload string
		enabled       bool
		wantLimit     uint64
	}{
		{"direct", string(envelope.Error), true, 1},
		{"wrapped", handoffTurnError, true, 1},
		{"disabled", handoffTurnError, false, 0},
		{"quota", strings.ReplaceAll(handoffTurnError, "invalid_request_error", "insufficient_quota"), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := "event: error\ndata: " + tc.payload + "\n\n"
			g, f := handoffFixture(t, func(_ handoffObservedRequest, _ int) (*http.Response, error) {
				resp := handoffLocalResponse(200, frame)
				resp.Header.Set("Content-Type", "text/event-stream")
				return resp, nil
			})
			g.newChatOnly = tc.enabled
			r := handoffLocalRequest(fixtureRequest, "fixture-key", "demo-session", "demo-thread")
			r.Host = "handoff.invalid"
			w := handoffSend(g, r)
			if w.Body.String() != frame || len(f.observed()) != 1 || g.counters.turnErrors.Load() != tc.wantLimit || g.counters.compactCalls.Load() != 0 {
				t.Fatal("named error was modified, repeated or classified incorrectly")
			}
		})
	}
}
