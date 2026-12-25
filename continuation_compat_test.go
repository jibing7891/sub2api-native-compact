package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestContinuationInputAllowsSelfContainedCodexHistory(t *testing.T) {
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

func TestContinuationInputKeepsUnsafeAndIncompleteHistoryBlocked(t *testing.T) {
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

func TestContinuationSelfContainedHistoryRetriesWithoutChangingBody(t *testing.T) {
	const body = `{"model":"fixture-model","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"file_id":{"type":"string"}}}}]},{"type":"agent_message","content":[{"type":"input_text","text":"completed context"}]},{"type":"reasoning","id":"rs_shell","summary":[],"encrypted_content":null},{"type":"message","role":"user","content":"continue"}]}`
	g, fixture := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
		if n == 1 {
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	w := continuationSend(g, continuationLocalRequest(body, "fixture-key", "source-session", "source-thread"))
	calls := fixture.observed()
	if w.Code != 200 || len(calls) != 2 || calls[0].body != body || calls[1].body != body {
		t.Fatalf("status=%d calls=%d body changed=%v", w.Code, len(calls), len(calls) > 1 && calls[1].body != body)
	}
	if calls[1].header.Get("session_id") == "source-session" || !strings.Contains(calls[1].body, "additional_tools") {
		t.Fatal("session was not rotated while self-contained history was preserved")
	}
	if g.counters.sessionAttempts.Load() != 1 || g.counters.sessionSuccess.Load() != 1 {
		t.Fatal("unexpected rollover counters")
	}
}
