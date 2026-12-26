package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func continuationSummaryFixtureRequest(t *testing.T, host, model string) (*http.Request, []byte) {
	t.Helper()
	body := `{"model":"` + model + `","stream":true,"store":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"first task"}]},` +
		`{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call-1","output":"lookup result"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary of the conversation."}]}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	r.Host = host
	r.Header.Set("x-codex-turn-metadata", `{"request_kind":"compaction","compaction":{"implementation":"responses"}}`)
	return r, []byte(body)
}

func TestContinuationLocalSummaryScope(t *testing.T) {
	for _, tc := range []struct {
		name, host, model string
		normal, local     bool
	}{
		{"configured model", "continuation.invalid", "summary-model", false, true},
		{"feature disabled", "ordinary.invalid", "summary-model", false, false},
		{"unrelated host", "example.test", "summary-model", false, false},
		{"wrong model", "continuation.invalid", "other-model", false, false},
		{"normal turn quoting prompt", "continuation.invalid", "summary-model", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The configured upstream must win even if the incoming Host says otherwise.
			r, body := continuationSummaryFixtureRequest(t, "continuation.invalid", tc.model)
			if tc.host == "continuation.invalid" {
				r.Host = "ordinary.invalid"
			}
			r.Header.Set("Authorization", "Bearer fixture")
			if tc.normal {
				r.Header.Set("x-codex-turn-metadata", `{"request_kind":"turn"}`)
			}
			calls := 0
			g := &gateway{
				upstream:             &url.URL{Scheme: "https", Host: tc.host},
				continuationSessions: newContinuationSessionStore(),
				client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					got, err := io.ReadAll(req.Body)
					if err != nil || req.URL.Host != tc.host || req.URL.Path != "/v1/responses" || !bytes.Equal(got, body) {
						t.Fatal("request was changed before forwarding")
					}
					return continuationLocalResponse(http.StatusOK, continuationSessionOKSSE), nil
				})},
			}
			if tc.host == "continuation.invalid" {
				g.contextModel = "summary-model"
			}
			w := continuationSend(g, r)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" {
				t.Fatalf("unexpected HTTP response %d %v", w.Code, w.Header())
			}
			if !tc.local {
				if calls != 1 || g.counters.localSummaries.Load() != 0 || w.Body.String() != continuationSessionOKSSE {
					t.Fatal("request outside local compaction scope was intercepted")
				}
				return
			}
			if calls != 0 || g.counters.localSummaries.Load() != 1 {
				t.Fatal("local summary contacted the upstream or did not finish")
			}
			checkContinuationSummaryStream(t, w.Body.Bytes(), tc.model)
		})
	}
}

func checkContinuationSummaryStream(t *testing.T, body []byte, model string) {
	t.Helper()
	type message struct {
		ID, Role, Status, Type string
		Content                []struct{ Type, Text string }
	}
	var responseID, itemID, delta, terminal string
	frames := bytes.Split(bytes.TrimSpace(body), []byte("\n\n"))
	for n, frame := range frames {
		name, data := responsesSSEParts(frame)
		var e struct {
			Type, Delta string
			Sequence    *int `json:"sequence_number"`
			Item        message
			Response    struct {
				ID, Status, Model string
				Output            []message
				Usage             map[string]int
			}
		}
		if json.Unmarshal(data, &e) != nil || e.Type != name || e.Sequence == nil || *e.Sequence != n {
			t.Fatalf("malformed event %d", n)
		}
		switch e.Type {
		case "response.created":
			if n != 0 || e.Response.ID == "" {
				t.Fatal("missing initial response identity")
			}
			responseID = e.Response.ID
		case "response.output_text.delta":
			delta += e.Delta
		case "response.output_item.done":
			if e.Item.ID == "" || len(e.Item.Content) != 1 || e.Item.Content[0].Text != delta {
				t.Fatal("completed item differs from streamed summary")
			}
			itemID = e.Item.ID
		case "response.completed":
			resp := e.Response
			if n != len(frames)-1 || responseID == "" || resp.ID != responseID || resp.Model != model ||
				resp.Status != "completed" || len(resp.Output) != 1 || !validResponseCompletedFrame(frame) {
				t.Fatal("invalid terminal response")
			}
			item := resp.Output[0]
			if itemID == "" || item.ID != itemID || item.Type != "message" || item.Role != "assistant" ||
				item.Status != "completed" || len(item.Content) != 1 || item.Content[0].Type != "output_text" {
				t.Fatal("terminal output is not the completed assistant message")
			}
			for _, key := range []string{"input_tokens", "output_tokens", "total_tokens"} {
				if tokens, ok := resp.Usage[key]; !ok || tokens != 0 {
					t.Fatalf("expected zero local usage for %s", key)
				}
			}
			terminal = item.Content[0].Text
		case "error", "response.failed", "response.incomplete":
			t.Fatalf("unexpected error event %q", e.Type)
		}
	}
	if delta != terminal || !strings.Contains(terminal, "first task") || !strings.Contains(terminal, "lookup result") ||
		strings.Contains(terminal, "CONTEXT CHECKPOINT COMPACTION") {
		t.Fatal("summary content or terminal event missing")
	}
}

func TestContinuationSummaryTemplateWithoutMetadata(t *testing.T) {
	// codex-rs/prompts/templates/compact/prompt.md, rust-v0.180.0-alpha.5.
	const template = `You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done (clear next steps)
- Any critical data, examples, or references needed to continue

Be concise, structured, and focused on helping the next LLM seamlessly continue the work.`
	for _, tc := range []struct {
		name, prompt, tools string
		want                bool
	}{
		{"empty tools", template, "[]", true},
		{"normalized prompt", " " + strings.ReplaceAll(template, "\n", "\r\n") + " ", "[ ]", true},
		{"modified prompt", template + " Extra instructions.", "[]", false},
		{"active tool", template, `[{"type":"function","name":"lookup"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, body := continuationSummaryFixtureRequest(t, "continuation.invalid", "summary-model")
			r.Header.Del("x-codex-turn-metadata")
			prompt, err := json.Marshal(tc.prompt)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.Replace(body, []byte(`"You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary of the conversation."`), prompt, 1)
			body = bytes.Replace(body, []byte(`"input":`), []byte(`"tools":`+tc.tools+`,"input":`), 1)
			if _, _, ok := continuationSummaryRequest(r, body, "summary-model"); ok != tc.want {
				t.Fatalf("recognized=%v, want %v", ok, tc.want)
			}
		})
	}
}

func TestContinuationExtractSummaryRejectsIncompleteHistory(t *testing.T) {
	const call = `{"type":"function_call","call_id":"same","name":"lookup","arguments":"{}"}`
	const output = `{"type":"function_call_output","call_id":"same","output":"result"}`
	for _, tc := range []struct {
		name string
		tail []string
	}{
		{"orphan result", []string{output}},
		{"duplicate call id", []string{call, call, output}},
		{"reused call id", []string{call, output, call, output}},
		{"duplicate result", []string{call, output, output}},
		{"missing result", []string{call}},
		{"wrong tool result type", []string{call, `{"type":"custom_tool_call_output","call_id":"same","output":"result"}`}},
		{"unknown tool record", []string{`{"type":"unknown_tool_record","output":"result"}`}},
		{"latest task is image", []string{`{"type":"message","role":"user","content":[{"type":"input_image","image_url":"fixture"}]}`}},
		{"latest task includes file", []string{`{"type":"message","role":"user","content":[{"type":"input_text","text":"read this"},{"type":"input_file","file_id":"fixture"}]}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []json.RawMessage{
				json.RawMessage(`{"type":"message","role":"user","content":"old task"}`),
				json.RawMessage(`{"type":"message","role":"assistant","content":"old progress"}`),
			}
			for _, item := range tc.tail {
				history = append(history, json.RawMessage(item))
			}
			if continuationExtractSummary(history) != "" {
				t.Fatal("incomplete history was silently summarized as success")
			}
		})
	}
}

func TestContinuationExtractSummaryKeepsTaskAndToolResult(t *testing.T) {
	history := []json.RawMessage{
		json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"keep original task"}]}`),
		json.RawMessage(`{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"secret arguments must not be copied"}`),
		json.RawMessage(`{"type":"function_call_output","call_id":"call-1","output":"result text"}`),
		json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"progress text"}]}`),
	}
	summary := continuationExtractSummary(history)
	for _, want := range []string{continuationSummaryLabel, "keep original task", "lookup", "result text", "progress text"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q", want)
		}
	}
	if strings.Contains(summary, "secret arguments must not be copied") {
		t.Fatal("tool arguments were copied into summary")
	}
}

func TestContinuationExtractSummarySkipsDeveloperSecrets(t *testing.T) {
	history := []json.RawMessage{
		json.RawMessage(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"private instruction"}]}`),
		json.RawMessage(`{"type":"message","role":"user","content":[{"type":"input_text","text":"user task"}]}`),
		json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"assistant progress"}]}`),
	}
	summary := continuationExtractSummary(history)
	if strings.Contains(summary, "private instruction") || !strings.Contains(summary, "user task") || !strings.Contains(summary, "assistant progress") {
		t.Fatal("summary included developer text or omitted visible progress")
	}
}

func TestContinuationSummaryRejectsChangedOrAmbiguousRequests(t *testing.T) {
	cases := []struct {
		name   string
		modify func(*http.Request, []byte) (*http.Request, []byte)
	}{
		{"normal turn metadata", func(r *http.Request, b []byte) (*http.Request, []byte) {
			r.Header.Set("x-codex-turn-metadata", `{"request_kind":"turn"}`)
			return r, b
		}},
		{"not streaming", func(r *http.Request, b []byte) (*http.Request, []byte) {
			return r, bytes.Replace(b, []byte(`"stream":true`), []byte(`"stream":false`), 1)
		}},
		{"server reference", func(r *http.Request, b []byte) (*http.Request, []byte) {
			return r, bytes.Replace(b, []byte(`"store":false`), []byte(`"previous_response_id":"resp-old"`), 1)
		}},
		{"other model", func(r *http.Request, b []byte) (*http.Request, []byte) {
			return r, bytes.Replace(b, []byte("summary-model"), []byte("other-model"), 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, b := continuationSummaryFixtureRequest(t, "continuation.invalid", "summary-model")
			r, b = tc.modify(r, b)
			if _, _, ok := continuationSummaryRequest(r, b, "summary-model"); ok {
				t.Fatal("ambiguous compaction request was intercepted")
			}
		})
	}
}
