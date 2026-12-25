package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func continuationAppendGatewayItems(t *testing.T, body []byte, items ...string) []byte {
	t.Helper()
	root, err := handoffMembers(body)
	if err != nil {
		t.Fatal(err)
	}
	span := root["input"]
	var raw []json.RawMessage
	if json.Unmarshal(span.raw(body), &raw) != nil {
		t.Fatal("invalid input")
	}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, item := range raw {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(item)
	}
	for _, item := range items {
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		out.WriteString(item)
	}
	out.WriteByte(']')
	return continuationSplice(body, []continuationReplacement{{span, out.Bytes()}})
}

func continuationAssertGatewayIdentity(t *testing.T, req continuationObservedRequest) {
	t.Helper()
	for _, header := range []string{"Session_ID", "Conversation_ID"} {
		if req.header.Get(header) != "old-session" {
			t.Fatalf("%s identity changed", header)
		}
	}
	if req.header.Get("Thread-Id") != "old-thread" || req.header.Get("Authorization") != "Bearer fixture-key" {
		t.Fatal("thread or credential changed")
	}
}

func TestContinuationGatewayHistoryRecoveryAndContinuousOriginalChat(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "sse"}[streamed], func(t *testing.T) {
			originals := [][]byte{continuationTranscriptFixture(105, []string{
				`{"role":"developer","content":"active instruction"}`,
				`{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"local","tools":[{"type":"function","name":"read","parameters":{"type":"object","properties":{"file_id":{"type":"string"}}}}]}]}`,
				`{"type":"reasoning","id":"rs_empty","summary":[],"encrypted_content":null}`,
				`{"type":"agent_message","author":"/root/a","recipient":"/root","content":[{"type":"input_text","text":"historical context"}]}`,
				`{"type":"function_call","call_id":"call_done","name":"read","arguments":"{}"}`,
				`{"type":"function_call_output","call_id":"call_done","output":"completed tool data"}`,
			})}
			for i := 0; i < 3; i++ {
				originals = append(originals, continuationAppendGatewayItems(t, originals[len(originals)-1],
					`{"role":"assistant","content":"prior continuation complete"}`,
					`{"role":"user","content":"continue the next task"}`))
			}
			success := continuationSessionOK
			if streamed {
				success = continuationSessionOKSSE
			}
			g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
				continuationAssertGatewayIdentity(t, req)
				if n == 1 {
					if req.body != string(originals[0]) {
						t.Fatal("first request should preserve original history")
					}
					return continuationLocalResponse(400, continuationTurnError), nil
				}
				if n-2 >= len(originals) {
					t.Fatal("unexpected extra request")
				}
				continuationRestoreTranscript(t, originals[n-2], []byte(req.body))
				return continuationLocalResponse(200, success), nil
			})
			for i, body := range originals {
				got := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
				if got.Code != 200 || got.Body.String() != success || len(f.observed()) != i+2 {
					t.Fatalf("continuation %d failed status=%d calls=%d", i, got.Code, len(f.observed()))
				}
			}
			if g.counters.sessionRotations.Load() != 0 || g.counters.turnErrors.Load() != 1 ||
				g.counters.sessionAttempts.Load() != 1 || g.counters.sessionSuccess.Load() != 1 ||
				g.counters.historyReplays.Load() != uint64(len(originals)) {
				t.Fatal("history continuation counters incorrect")
			}
			short := `{"model":"fixture-model","input":[{"role":"user","content":"context compacted by client"}]}`
			f.handler = func(req continuationObservedRequest, _ int) (*http.Response, error) {
				continuationAssertGatewayIdentity(t, req)
				if req.body != short {
					t.Fatal("compacted short history was changed or nested")
				}
				return continuationLocalResponse(200, success), nil
			}
			got := continuationSend(g, continuationLocalRequest(short, "fixture-key", "old-session", "old-thread"))
			if got.Code != 200 || len(f.observed()) != len(originals)+2 ||
				g.counters.historyReplays.Load() != uint64(len(originals)) {
				t.Fatal("client compaction did not remain a single unmodified request")
			}
		})
	}
}

func TestContinuationGatewayConfirmedLowTurnAndTailMetadata(t *testing.T) {
	body := continuationTranscriptFixture(1, nil)
	body = continuationAppendGatewayItems(t, body,
		`{"role":"developer","content":"current task instruction"}`,
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"latest","parameters":{"type":"object"}}]}`)
	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		continuationAssertGatewayIdentity(t, req)
		if n == 1 {
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		continuationRestoreTranscript(t, body, []byte(req.body))
		var original, next struct{ Input []json.RawMessage }
		if json.Unmarshal(body, &original) != nil || json.Unmarshal([]byte(req.body), &next) != nil {
			t.Fatal("invalid input")
		}
		if len(next.Input) < 4 {
			t.Fatal("tail metadata missing")
		}
		for i := 1; i <= 3; i++ {
			if !bytes.Equal(original.Input[len(original.Input)-i], next.Input[len(next.Input)-i]) {
				t.Fatal("latest task or following metadata changed position")
			}
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	got := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
	if got.Code != 200 || len(f.observed()) != 2 || g.counters.sessionRotations.Load() != 0 ||
		g.counters.historyReplays.Load() != 1 {
		t.Fatal("confirmed low-turn history was not recovered")
	}
}

func TestContinuationGatewayQuotaDoesNotEncodeOrRetry(t *testing.T) {
	body := continuationTranscriptFixture(105, nil)
	quota := strings.ReplaceAll(continuationTurnError, "invalid_request_error", "insufficient_quota")
	g, f := continuationFixture(t, func(req continuationObservedRequest, _ int) (*http.Response, error) {
		if req.body != string(body) {
			t.Fatal("quota request changed")
		}
		return continuationLocalResponse(429, quota), nil
	})
	got := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
	if got.Code != 429 || got.Body.String() != quota || len(f.observed()) != 1 ||
		g.counters.historyReplays.Load() != 0 || g.counters.sessionAttempts.Load() != 0 {
		t.Fatal("quota error triggered recovery")
	}
}

func TestContinuationGatewayNamedSSEWithoutPayloadType(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		t.Run(map[bool]string{false: "direct error", true: "wrapped error"}[wrapped], func(t *testing.T) {
			var envelope struct{ Error json.RawMessage }
			if json.Unmarshal([]byte(continuationTurnError), &envelope) != nil {
				t.Fatal("bad fixture")
			}
			payload := string(envelope.Error)
			if wrapped {
				payload = continuationTurnError
			}
			failure := "event: error\ndata: " + payload + "\n\n"
			success := "event: response.output_text.delta\ndata: {\"delta\":\"done\"}\n\n" +
				"event: response.completed\ndata: {\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
			g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
				continuationAssertGatewayIdentity(t, req)
				data := success
				if n == 1 {
					data = failure
				}
				response := continuationLocalResponse(200, data)
				response.Header.Set("Content-Type", "text/event-stream")
				return response, nil
			})
			got := continuationSend(g, continuationLocalRequest(fixtureRequest, "fixture-key", "old-session", "old-thread"))
			if got.Code != 200 || got.Body.String() != success || len(f.observed()) != 2 ||
				g.counters.sessionSuccess.Load() != 1 || g.counters.sessionFailure.Load() != 0 ||
				g.counters.historyReplays.Load() != 1 || g.counters.sessionRotations.Load() != 0 {
				t.Fatal("named SSE error or completion was not recovered correctly")
			}
		})
	}
}
