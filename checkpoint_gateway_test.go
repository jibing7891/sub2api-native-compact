package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

func TestContinuationCheckpointGatewayRetainsRecentToolState(t *testing.T) {
	items, _ := checkpointFixtureRounds(105, "tools")
	body := checkpointFixtureBody(items)
	original := body
	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		if req.header.Get("session_id") != "old-session" {
			t.Fatal("checkpoint changed the client session")
		}
		continuationRestoreTranscript(t, original, []byte(req.body))
		input := checkpointInput(t, []byte(req.body))
		found := false
		for _, raw := range input {
			var item struct{ Type, CallID string }
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(raw, &fields)
			_ = json.Unmarshal(fields["type"], &item.Type)
			_ = json.Unmarshal(fields["call_id"], &item.CallID)
			if item.Type == "function_call_output" && item.CallID == "c_104" {
				found = true
			}
		}
		if !found {
			t.Fatal("recent completed native tool chain was hidden in historical text")
		}
		if n == 1 {
			return continuationLocalResponse(200, `{"id":"tool-response","status":"completed","output":[{"type":"function_call","call_id":"active","name":"lookup","arguments":"{}"}]}`), nil
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	g.checkpoints = true
	w := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
	if w.Code != 200 {
		t.Fatal("checkpoint request failed")
	}
	body = continuationAppendGatewayItems(t, body,
		`{"type":"function_call","call_id":"active","name":"lookup","arguments":"{}"}`,
		`{"type":"function_call_output","call_id":"active","output":"active result"}`)
	original = body
	w = continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
	if w.Code != 200 || len(f.observed()) != 2 || g.counters.checkpointReplays.Load() != 2 || g.counters.sessionAttempts.Load() != 0 {
		t.Fatal("live native tool continuation failed")
	}
	last := checkpointInput(t, []byte(f.observed()[1].body))
	if !bytes.Contains(last[len(last)-1], []byte(`"active result"`)) {
		t.Fatal("latest active tool result changed")
	}
}

func TestContinuationCheckpointGatewayFallsBackAfterExplicitRejection(t *testing.T) {
	body := continuationTranscriptFixture(105, nil)
	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		continuationRestoreTranscript(t, body, []byte(req.body))
		nativeReplies := 0
		for _, raw := range checkpointInput(t, []byte(req.body)) {
			var item struct{ Role string }
			_ = json.Unmarshal(raw, &item)
			if item.Role == "assistant" {
				nativeReplies++
			}
		}
		if n == 1 {
			if nativeReplies != 55 {
				t.Fatal("first request did not retain recent replies")
			}
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		if nativeReplies != 0 {
			t.Fatal("confirmed rejection did not enable full-record fallback")
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	g.checkpoints = true
	for i := 0; i < 2; i++ {
		w := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
		if w.Code != 200 {
			t.Fatal("confirmed rejection did not recover")
		}
	}
	if len(f.observed()) != 3 || g.counters.checkpointReplays.Load() != 1 ||
		g.counters.sessionSuccess.Load() != 1 || g.counters.sessionAttempts.Load() != 1 {
		t.Fatal("full-record fallback was not scoped and reused")
	}
}
