package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContinuationAlreadyExhaustedConversation(t *testing.T) {
	// The upstream conversation was already exhausted when the proxy started.
	g, f := continuationFixture(t, func(req continuationObservedRequest, _ int) (*http.Response, error) {
		if req.header.Get("Session_ID") == "user-created-session" {
			return continuationLocalResponse(200, continuationSessionOK), nil
		}
		return continuationLocalResponse(400, continuationTurnError), nil
	})
	type envelope struct {
		Error struct{ Code, Type, Message string }
	}
	var original envelope
	if err := json.Unmarshal([]byte(continuationTurnError), &original); err != nil {
		t.Fatal(err)
	}
	items := []string{
		`{"type":"agent_message","content":[{"type":"input_text"}]}`,
		`{"type":"reasoning","id":"rs_private_reasoning"}`,
	}
	for i, item := range items {
		body := `{"model":"fixture-model","input":[` + item + `]}`
		w := continuationSend(g, continuationLocalRequest(body, "private-key", "old-session", "old-thread"))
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
		Reasons  map[string]uint64 `json:"session_rollover_block_reasons"`
		Blocked  uint64            `json:"session_rollover_blocked"`
		Attempts uint64            `json:"session_rollover_attempts"`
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
	w := continuationSend(g, continuationLocalRequest(fresh, "private-key", "user-created-session", "new-thread"))
	if w.Code != 200 || w.Body.String() != continuationSessionOK || len(f.observed()) != 3 {
		t.Fatal("explicit new conversation should succeed in a single call")
	}
}

func TestContinuationBlockedSSEPreservesProviderError(t *testing.T) {
	g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
		return continuationLocalResponse(200, continuationSessionLimitSSE), nil
	})
	const body = `{"model":"fixture-model","stream":true,"input":[{"type":"reasoning","id":"rs_old"}]}`
	w := continuationSend(g, continuationLocalRequest(body, "fake-key", "old-session", "old-thread"))
	if w.Code != 200 || w.Result().Header.Get("Content-Type") != "text/event-stream" ||
		w.Body.String() != continuationSessionLimitSSE || len(f.observed()) != 1 {
		t.Fatal("blocked stream was modified or retried")
	}
}

func TestContinuationHandoffScope(t *testing.T) {
	// Keep error fields used by Sub2 and unknown provider extensions intact.
	extended := strings.Replace(continuationTurnError, `{"error":`, `{"n":9007199254740993,"error":`, 1)
	for _, tc := range []struct {
		name   string
		status int
		raw    string
		hint   bool
	}{
		{"specific limit", 400, extended, true},
		{"generic turn error", 400, turnError, false},
		{"quota", 400, strings.ReplaceAll(continuationTurnError, "invalid_request_error", "insufficient_quota"), false},
		{"rate limit", 429, continuationTurnError, false},
		{"other parameter", 400, strings.Replace(continuationTurnError, "轮上限", "字上限", 1), false},
		{"duplicate key", 400, strings.Replace(continuationTurnError, `"message":`, `"message":"first","message":`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
				resp := continuationLocalResponse(tc.status, tc.raw)
				resp.Header.Set("ETag", "fixture")
				return resp, nil
			})
			r := continuationLocalRequest(fixtureRequest, "fixture-key", "old-session", "old-thread")
			r.Header.Set("x-codex-turn-state", "private-turn-state")
			w := continuationSend(g, r)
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

func TestContinuationToolAndUnknownItemDiagnostics(t *testing.T) {
	var original responseEnvelope
	if err := json.Unmarshal([]byte(continuationTurnError), &original); err != nil || original.Error == nil {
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
			g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
				return continuationLocalResponse(http.StatusBadRequest, continuationTurnError), nil
			})
			body := `{"model":"fixture-model","input":[` + tc.item + `,{"role":"user","content":"private_prompt"}]}`
			w := continuationSend(g, continuationLocalRequest(body, "fixture-key", "old-session", "old-thread"))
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
				Reasons map[string]uint64 `json:"session_rollover_block_reasons"`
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
