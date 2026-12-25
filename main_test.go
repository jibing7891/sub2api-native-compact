package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureRequest = `{"model":"fixture-model","stream":true,"instructions":"keep this instruction","input":[{"type":"message","role":"user","content":"old question"},{"type":"message","role":"assistant","content":"old answer"},{"type":"message","role":"user","content":"new question"}]}`
const turnError = `{"error":{"type":"invalid_request_error","code":"session_turn_limit_exceeded","message":"This conversation has reached 100 model turns. Run /compact to continue."}}`
const compactSSE = "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"cmp_fixture\",\"type\":\"compaction\",\"encrypted_content\":\"opaque-fixture\"}}\n\n" +
	"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"output\":[]}}\n\n"

func newFixtureGateway(t *testing.T, handler http.HandlerFunc) (*gateway, *httptest.Server) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	u, err := urlParse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &gateway{upstream: u, client: &http.Client{Timeout: 5 * time.Second}}, upstream
}

func urlParse(raw string) (*url.URL, error) { return url.Parse(raw) }

func TestProviderTurnLimitUsesSameModelNativeRemoteCompactionOnce(t *testing.T) {
	var responses atomic.Int32
	var compactCalls atomic.Int32
	g, upstream := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("authorization was not forwarded")
		}
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		switch {
		case r.Header.Get("x-codex-beta-features") == compactFeature:
			compactCalls.Add(1)
			body, _ := io.ReadAll(r.Body)
			var request map[string]any
			if err := json.Unmarshal(body, &request); err != nil {
				t.Error(err)
			}
			if request["stream"] != true || request["model"] != "fixture-model" || request["instructions"] != "keep this instruction" {
				t.Errorf("compaction did not retain model/instructions/stream: %#v", request)
			}
			input := request["input"].([]any)
			if len(input) != 3 || input[2].(map[string]any)["type"] != "compaction_trigger" || input[2].(map[string]any)["role"] != nil {
				t.Errorf("unexpected compaction input: %#v", input)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, compactSSE)
		case responses.Add(1) == 1:
			_, _ = io.WriteString(w, turnError)
		case responses.Load() == 2:
			body, _ := io.ReadAll(r.Body)
			var request map[string]any
			_ = json.Unmarshal(body, &request)
			input := request["input"].([]any)
			if len(input) != 2 || input[0].(map[string]any)["encrypted_content"] != "opaque-fixture" || input[1].(map[string]any)["content"] != "new question" {
				t.Errorf("retry did not use compacted state with the pending user turn exactly once: %#v", input)
			}
			if request["model"] != "fixture-model" || request["instructions"] != "keep this instruction" {
				t.Errorf("retry changed model/instructions: %#v", request)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_ok","status":"completed","output":[{"type":"message","role":"assistant","content":"OK"}]}`)
		default:
			t.Errorf("unexpected provider request attempt %d", responses.Load())
		}
	})
	_ = upstream
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest))
	r.Header.Set("Authorization", "Bearer fixture-key")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.serveResponses(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "resp_ok") {
		t.Fatalf("unexpected final response %d %s", w.Code, w.Body.String())
	}
	if responses.Load() != 2 || compactCalls.Load() != 1 {
		t.Fatalf("unexpected call counts response=%d compact=%d", responses.Load(), compactCalls.Load())
	}
	if g.counters.retrySuccess.Load() != 1 {
		t.Fatalf("retry success counter = %d", g.counters.retrySuccess.Load())
	}
}

func TestTurnErrorSSEWithPriorOutputIsNotReplayed(t *testing.T) {
	var count atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"already visible\"}\n\n"+
			"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"session_turn_limit_exceeded\",\"message\":\"conversation reached limit; run /compact\"}}}\n\n")
	})
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest)))
	if count.Load() != 1 || g.counters.compactCalls.Load() != 0 || !strings.Contains(w.Body.String(), "already visible") {
		t.Fatalf("stream with prior output should be returned untouched, attempts=%d body=%s", count.Load(), w.Body.String())
	}
}

func TestTurnLimitTextWithoutExplicitCompactInstructionDoesNotTrigger(t *testing.T) {
	for _, message := range []string{
		"The session has reached 100 turns. Please wait.",
		"This conversation has reached its token quota. Run /compact.",
		"A successful answer may mention /compact or a turn limit.",
	} {
		if isTurnLimitError("", message) {
			t.Errorf("ordinary/non-error text was classified as a turn limit: %q", message)
		}
	}
	if !isTurnLimitError("session_turn_limit_exceeded", "") {
		t.Fatal("known structured code should match")
	}
	if !isTurnLimitError("", "This conversation has reached 100 model turns. Run /compact to continue.") {
		t.Fatal("provider's explicit compact instruction should match")
	}
}

func TestUnsupportedHistoryReturnsOriginalErrorWithoutCompact(t *testing.T) {
	var calls atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, turnError)
	})
	body := strings.Replace(fixtureRequest, `"content":"new question"`, `"content":[{"type":"input_image","image_url":"https://fixture.invalid/image"}]`, 1)
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
	if calls.Load() != 1 || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "session_turn_limit_exceeded") {
		t.Fatalf("unsafe media history should preserve provider error: attempts=%d status=%d body=%s", calls.Load(), w.Code, w.Body.String())
	}
}

func TestCompletedToolTranscriptIsPassedVerbatimIntoNativeCompaction(t *testing.T) {
	var compactSeen atomic.Bool
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-codex-beta-features") == compactFeature {
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Input []json.RawMessage `json:"input"`
			}
			if json.Unmarshal(body, &payload) != nil || len(payload.Input) != 4 {
				t.Errorf("expected complete tool transcript plus trigger, got %s", body)
			} else {
				var call, output, trigger map[string]any
				_ = json.Unmarshal(payload.Input[1], &call)
				_ = json.Unmarshal(payload.Input[2], &output)
				_ = json.Unmarshal(payload.Input[3], &trigger)
				if call["type"] != "function_call" || call["call_id"] != "call_1" || call["arguments"] != `{"q":1}` {
					t.Errorf("tool call changed: %#v", call)
				}
				if output["type"] != "function_call_output" || output["call_id"] != "call_1" || output["output"] != "fixture result" {
					t.Errorf("tool result changed: %#v", output)
				}
				if trigger["type"] != "compaction_trigger" {
					t.Errorf("missing compaction trigger: %#v", trigger)
				}
			}
			compactSeen.Store(true)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, compactSSE)
			return
		}
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, turnError)
			return
		}
	})
	body := `{"model":"fixture-model","stream":true,"input":[{"type":"message","role":"user","content":"old question"},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":1}"},{"type":"function_call_output","call_id":"call_1","output":"fixture result"},{"type":"message","role":"user","content":"new question"}]}`
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))
	if !compactSeen.Load() {
		t.Fatal("complete paired tool history should be offered verbatim to the provider compaction API")
	}
}

func TestUnfinishedOrOrphanToolHistoryIsNeverCompacted(t *testing.T) {
	toolCall := `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}`
	toolResult := `{"type":"function_call_output","call_id":"call_1","output":"done"}`
	user := `{"type":"message","role":"user","content":"new"}`
	oldUser := `{"type":"message","role":"user","content":"old"}`
	tests := []struct {
		name  string
		input string
	}{
		{"unfinished", `[` + oldUser + `,` + toolCall + `,` + user + `]`},
		{"orphan-result", `[` + oldUser + `,` + toolResult + `,` + user + `]`},
		{"duplicate-result", `[` + oldUser + `,` + toolCall + `,` + toolResult + `,` + toolResult + `,` + user + `]`},
		{"duplicate-call", `[` + oldUser + `,` + toolCall + `,` + toolCall + `,` + toolResult + `,` + user + `]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"model":"fixture-model","stream":true,"input":` + tt.input + `}`
			_, _, ok := makeCompactionRequest([]byte(body))
			if ok {
				t.Fatal("incomplete or ambiguous tool pairing must stay blocked")
			}
		})
	}
}

func TestCompactFailureReturnsOriginalErrorWithoutLoop(t *testing.T) {
	var calls atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-codex-beta-features") == compactFeature {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"not supported"}}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, turnError)
	})
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest)))
	if calls.Load() != 2 || w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("session_turn_limit_exceeded")) {
		t.Fatalf("compact failure must return original error without looping: attempts=%d status=%d body=%s", calls.Load(), w.Code, w.Body.String())
	}
}

func TestSecondTurnErrorIsReturnedWithoutThirdAttempt(t *testing.T) {
	var responses atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-codex-beta-features") == compactFeature {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, compactSSE)
			return
		}
		responses.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, turnError)
	})
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest)))
	if responses.Load() != 2 || w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("session_turn_limit_exceeded")) {
		t.Fatalf("second limit error must not loop: attempts=%d status=%d body=%s", responses.Load(), w.Code, w.Body.String())
	}
}

func TestHTTP200TurnLimitSSEBeforeOutputIsRecovered(t *testing.T) {
	var ordinary atomic.Int32
	var compactCalls atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-codex-beta-features") == compactFeature {
			compactCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, compactSSE)
			return
		}
		if ordinary.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"+
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"session_turn_limit_exceeded\",\"message\":\"This conversation has reached 100 model turns. Run /compact to continue.\"}}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"+
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse\",\"status\":\"completed\",\"output\":[]}}\n\n")
	})
	w := httptest.NewRecorder()
	g.serveResponses(w, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest)))
	if ordinary.Load() != 2 || compactCalls.Load() != 1 {
		t.Fatalf("HTTP 200 error event should compact once and retry once, attempts=%d compact=%d", ordinary.Load(), compactCalls.Load())
	}
	if !strings.Contains(w.Body.String(), "response.output_text.delta") || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("successful retry SSE was not delivered: %s", w.Body.String())
	}
	if g.counters.retrySuccess.Load() != 1 || g.counters.retryFailure.Load() != 0 {
		t.Fatalf("completed retry counters success=%d failure=%d", g.counters.retrySuccess.Load(), g.counters.retryFailure.Load())
	}
}

func TestRetrySSERequiresAValidCompletedEvent(t *testing.T) {
	tests := []struct {
		name        string
		retryStream string
		wantSuccess uint64
		wantFailure uint64
	}{
		{
			name:        "named completion without payload type",
			retryStream: "event: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n",
			wantSuccess: 1,
		},
		{
			name:        "completion carrying an event error",
			retryStream: "event: response.completed\ndata: {\"response\":{\"status\":\"completed\"},\"error\":{\"code\":\"failed\"}}\n\n",
			wantFailure: 1,
		},
		{
			name:        "completion carrying a response error",
			retryStream: "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":{\"code\":\"failed\"}}}\n\n",
			wantFailure: 1,
		},
		{
			name:        "incomplete stream",
			retryStream: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n",
			wantFailure: 1,
		},
		{
			name: "failed after output",
			retryStream: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" +
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"failed\"}}}\n\n",
			wantFailure: 1,
		},
		{
			name: "malformed completion",
			retryStream: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"incomplete\"}}\n\n",
			wantFailure: 1,
		},
		{
			name: "valid completion",
			retryStream: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_sse\",\"status\":\"completed\",\"output\":[]}}\n\n",
			wantSuccess: 1,
		},
		{
			name:        "valid completion without output delta",
			retryStream: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_empty\",\"status\":\"completed\",\"output\":[]}}\n\n",
			wantSuccess: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var ordinary atomic.Int32
			g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("x-codex-beta-features") == compactFeature {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, compactSSE)
					return
				}
				if ordinary.Add(1) == 1 {
					_, _ = io.WriteString(w, turnError)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, test.retryStream)
			})
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest))
			r.Header.Set("Authorization", "Bearer fixture-key")
			w := httptest.NewRecorder()
			g.serveResponses(w, r)
			if got := g.counters.retrySuccess.Load(); got != test.wantSuccess {
				t.Errorf("retry success = %d, want %d", got, test.wantSuccess)
			}
			if got := g.counters.retryFailure.Load(); got != test.wantFailure {
				t.Errorf("retry failure = %d, want %d", got, test.wantFailure)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

type errorAfterReader struct {
	reader *strings.Reader
}

func (r *errorAfterReader) Read(buffer []byte) (int, error) {
	if r.reader.Len() == 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return r.reader.Read(buffer)
}

func (r *errorAfterReader) Close() error { return nil }

func TestRetrySSETransportErrorAfterOutputCountsAsFailure(t *testing.T) {
	var ordinary atomic.Int32
	upstream, _ := url.Parse("https://fixture.invalid")
	g := &gateway{upstream: upstream, client: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("x-codex-beta-features") == compactFeature {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(compactSSE))}, nil
		}
		if ordinary.Add(1) == 1 {
			return &http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(turnError))}, nil
		}
		partial := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: &errorAfterReader{reader: strings.NewReader(partial)}}, nil
	})}}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fixtureRequest))
	r.Header.Set("Authorization", "Bearer fixture-key")
	w := httptest.NewRecorder()
	g.serveResponses(w, r)
	if !strings.Contains(w.Body.String(), "partial") {
		t.Fatalf("partial response was not passed through: %s", w.Body.String())
	}
	if g.counters.retrySuccess.Load() != 0 || g.counters.retryFailure.Load() != 1 {
		t.Fatalf("transport-error retry counters success=%d failure=%d", g.counters.retrySuccess.Load(), g.counters.retryFailure.Load())
	}
}

func TestProxyRejectsRequestsWithoutAProviderKey(t *testing.T) {
	var forwarded atomic.Int32
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		_, _ = io.WriteString(w, `{"data":[]}`)
	})
	for _, headers := range []http.Header{
		{},
		{"Authorization": []string{"Bearer "}, "api-key": []string{"  "}},
	} {
		r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		r.Header = headers
		w := httptest.NewRecorder()
		g.serve(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("missing key status = %d, want %d", w.Code, http.StatusUnauthorized)
		}
	}
	if forwarded.Load() != 0 {
		t.Fatalf("unauthenticated requests were forwarded %d times", forwarded.Load())
	}
}

func TestProxyAcceptsProviderAPIKeyHeader(t *testing.T) {
	var forwarded atomic.Bool
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") != "fixture-key" {
			t.Errorf("api-key was not forwarded")
		}
		forwarded.Store(true)
		_, _ = io.WriteString(w, `{"data":[]}`)
	})
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("api-key", "fixture-key")
	w := httptest.NewRecorder()
	g.serve(w, r)
	if !forwarded.Load() || w.Code != http.StatusOK {
		t.Fatalf("api-key request was not forwarded, status=%d", w.Code)
	}
}

func TestForwardPreservesGetMethodAndPath(t *testing.T) {
	var called atomic.Bool
	g, _ := newFixtureGateway(t, func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.URL.Query().Get("limit") != "2" {
			t.Errorf("unexpected GET request %s %s", r.Method, r.URL.String())
		}
		_, _ = io.WriteString(w, `{"data":[]}`)
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/models?limit=2", nil)
	r.Header.Set("Authorization", "Bearer fixture-key")
	g.serve(w, r)
	if !called.Load() || w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"data":[]`) {
		t.Fatalf("models GET proxy failed: called=%v status=%d body=%s", called.Load(), w.Code, w.Body.String())
	}
}
