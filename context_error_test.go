package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestContinuationContextRejection(t *testing.T) {
	const original = `{"error":{"code":"invalid_request_error","message":"当前会话上下文已接近 256K 上限，请直接新开一个会话继续","type":"invalid_request_error"}}`
	const limited = `{"code":"context_length_exceeded"}`
	const nested = `{"response":{"status":"failed","output":[],"error":` + limited + `}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"original", 400, original, true},
		{"200 error", 200, original, true},
		{"200 failed response", 200, nested, true},
		{"413 specific code", 413, limited, true},
		{"422 string error", 422, `{"error":"上下文长度超出限制，请压缩上下文"}`, true},
		{"English", 400, `{"error":{"message":"This model's maximum context length is 250000 tokens. However, you requested 260000 tokens."}}`, true},
		{"window exceeded", 400, `{"error":{"message":"Input exceeds the context window."}}`, true},
		{"changed size", 400, `{"error":{"message":"本次对话上下文达到 180 K 上限，请另开会话"}}`, true},
		{"413 alone", 413, `{"error":{"message":"request entity too large"}}`, false},
		{"429", 429, original, false},
		{"503", 503, original, false},
		{"unauthorized", 401, original, false},
		{"unsupported HTTP", 409, original, false},
		{"embedded busy", 200, `{"error":{"status_code":"429","code":"context_length_exceeded"}}`, false},
		{"embedded failure", 400, `{"response":{"error":{"status":503,"message":"上下文过长"}}}`, false},
		{"embedded numeric", 200, `{"error":{"code":503,"message":"上下文过长"}}`, false},
		{"embedded string", 200, `{"error":{"code":"429","message":"上下文过长"}}`, false},
		{"embedded invalid key", 400, `{"error":{"code":"invalid_api_key","message":"上下文过长"}}`, false},
		{"embedded unauthorized", 400, `{"error":{"code":"401","message":"上下文过长"}}`, false},
		{"embedded permission", 400, `{"error":{"code":"permission_denied","message":"上下文过长"}}`, false},
		{"embedded billing", 400, `{"error":{"code":"billing_error","message":"上下文过长"}}`, false},
		{"embedded bad model", 400, `{"error":{"type":"model_not_found","message":"上下文过长"}}`, false},
		{"embedded allowed", 400, `{"error":{"code":"413","message":"上下文过长"}}`, true},
		{"capability", 400, `{"error":{"message":"当前会话上下文超过上限，本站不支持上下文压缩，请新开会话"}}`, false},
		{"turn limit", 400, `{"error":{"message":"当前会话已达 100 轮上限，请直接新开一个会话继续"}}`, false},
		{"TPM", 400, `{"error":{"message":"上下文每分钟 token 限制已超出"}}`, false},
		{"output tokens", 400, `{"error":{"message":"max_output_tokens exceeds limit"}}`, false},
		{"negation", 400, `{"error":{"message":"上下文未达到限制"}}`, false},
		{"warning", 400, `{"error":{"message":"当前上下文接近 256K 上限"}}`, false},
		{"successful description", 200, `{"message":"上下文过长"}`, false},
		{"plain text", 400, "上下文过长", false},
		{"non-object", 400, `"上下文过长"`, false},
		{"completed", 200, `{"status":"completed","error":` + limited + `}`, false},
		{"nested completion", 400, `{"response":{"status":"completed","error":` + limited + `}}`, false},
		{"two errors", 400, `{"response":{"error":` + limited + `},"error":` + limited + `}`, false},
		{"duplicate keys", 400, `{"status":"completed","status":"failed","error":` + limited + `}`, false},
		{"output", 400, `{"output":[{}],"error":` + limited + `}`, false},
		{"nested output", 400, `{"response":{"output":[{}],"error":` + limited + `}}`, false},
		{"trailing garbage", 400, original + "x", false},
		{"oversized", 400, original + strings.Repeat(" ", 64<<10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := continuationContextRejection(upstreamResponse{status: tc.status, body: []byte(tc.body)}); got != tc.want {
				t.Errorf("context rejection = %v, want %v", got, tc.want)
			}
		})
	}
	for _, result := range []upstreamResponse{
		{status: 400, body: []byte(original), committed: true},
		{status: 400, body: []byte(original), completed: true},
		{status: 400, body: []byte(original), ambiguousAcceptance: true},
	} {
		if continuationContextRejection(result) {
			t.Error("accepted a committed, completed or ambiguous response")
		}
	}
}

func TestContinuationContextRejectionSSE(t *testing.T) {
	const created = "data: " + `{"type":"response.created","response":{"status":"in_progress","output":[]}}` + "\n\n"
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded"}}}` + "\n\n"
	const success = "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	const output = "data: " + `{"type":"response.output_text.delta","delta":"上下文过长"}` + "\n\n"
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"failed", created + failed, true},
		{"CRLF", strings.ReplaceAll(": ping\n\n"+created+failed, "\n", "\r\n"), true},
		{"direct class", "event: error\ndata: " + `{"type":"invalid_request_error","message":"上下文过长"}` + "\n\n", true},
		{"named error", "event: error\ndata: " + `{"error":{"message":"上下文已达限制"}}` + "\n\n", true},
		{"prelude only", created, false},
		{"EOF before dispatch", strings.TrimSuffix(failed, "\n"), false},
		{"earlier output", output + failed, false},
		{"later output", failed + output, false},
		{"hidden output", strings.Replace(created, `"output":[]`, `"output":[{}]`, 1) + failed, false},
		{"terminal output", strings.Replace(failed, `"status":"failed"`, `"output":[{}]`, 1), false},
		{"earlier success", success + failed, false},
		{"later success", failed + success, false},
		{"two failures", failed + failed, false},
		{"conflicting event name", "event: response.completed\n" + failed, false},
		{"conflicting status", strings.Replace(failed, `"status":"failed"`, `"status":"completed"`, 1), false},
		{"ambiguous error", "data: " + `{"error":{"message":"上下文过长"}}` + "\n\n", false},
		{"malformed", "data: garbage\n\n" + failed, false},
		{"busy", strings.Replace(failed, `"code":`, `"status":503,"code":`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := continuationContextRejection(upstreamResponse{status: 200, streamed: true, body: []byte(tc.body)}); got != tc.want {
				t.Errorf("context rejection = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestContinuationContextTransportBoundaries(t *testing.T) {
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"message":"当前会话上下文已接近 256K 上限，请直接新开一个会话继续"}}}` + "\n\n"
	const success = "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	const busy = "data: " + `{"type":"error","status_code":503,"code":"context_length_exceeded"}` + "\n\n"
	for _, tc := range []struct {
		name, body, expected string
		ambiguous            bool
	}{
		{"buffered completion", failed + success, failed, true},
		{"buffered delta", failed + delta, failed, true},
		{"buffered conflicting failure", failed + busy, failed, true},
		{"buffered partial event", failed + "data: {", failed, true},
		{"truncated EOF", strings.TrimRight(failed, "\n"), strings.TrimRight(failed, "\n"), false},
		{"missing dispatch", failed[:len(failed)-1], failed[:len(failed)-1], false},
		{"prior output", delta + failed, delta + failed, false},
		{"mixed busy", busy, busy, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n != 1 {
					t.Fatal("unexpected replay")
				}
				return continuationLocalResponse(200, tc.body), nil
			})
			req := continuationLocalRequest(continuationRotationFixture, "test-key", "session", "thread")
			w := httptest.NewRecorder()
			result, err := g.responsesWithBusyRetry(req, []byte(continuationRotationFixture), w, &continuationRetryBudget{})
			if err != nil || result.ambiguousAcceptance != tc.ambiguous || continuationContextRejection(result) || len(f.observed()) != 1 {
				t.Fatalf("unexpected transport result: error=%v, ambiguous=%v, requests=%d", err, result.ambiguousAcceptance, len(f.observed()))
			}
			if !result.committed {
				writeUpstream(w, result.status, result.headers, result.body)
			}
			if w.Code != 200 || w.Body.String() != tc.expected {
				t.Fatalf("unexpected downstream status %d or content", w.Code)
			}
		})
	}
}

func TestContinuationContextGatewayNoReplayOnAmbiguousSSE(t *testing.T) {
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded"}}}` + "\n\n"
	const success = "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	history := strings.Replace(string(continuationTranscriptFixture(36, nil)), "fixture-model", "summary-model", 1)
	history = strings.Replace(history, "answer 0", strings.Repeat("old answer ", 8000), 1)
	for _, tc := range []struct{ name, stream, want string }{
		{"completion in read buffer", failed + success, failed},
		{"EOF without separator", strings.TrimSuffix(failed, "\n"), strings.TrimSuffix(failed, "\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(_ continuationObservedRequest, n int) (*http.Response, error) {
				if n != 1 {
					t.Fatal("ambiguous stream was replayed")
				}
				return continuationLocalResponse(200, tc.stream), nil
			})
			g.contextModel = "summary-model"
			w := continuationSend(g, continuationLocalRequest(history, "test-key", "session", "thread"))
			if w.Code != http.StatusOK || w.Body.String() != tc.want || len(f.observed()) != 1 {
				t.Fatalf("status=%d calls=%d, expected single unmodified failure", w.Code, len(f.observed()))
			}
		})
	}
}

func TestContinuationContextTerminalDoesNotWaitForEOF(t *testing.T) {
	const failed = "data: " + `{"type":"error","code":"context_length_exceeded"}` + "\n\n"
	const other = "data: " + `{"type":"error","code":"permission_denied"}` + "\n\n"
	for _, tc := range []struct {
		name, host, body string
		wantContext      bool
	}{
		{"single error", "continuation.invalid", failed, true},
		{"unchanged API host", "ordinary.invalid", failed + failed, true},
		{"unchanged other host", "example.org", failed + failed, true},
		{"non-context refusal", "continuation.invalid", other + failed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &v2TerminalReader{data: []byte(tc.body)}
			response := continuationLocalResponse(200, tc.body)
			response.Body = io.NopCloser(reader)
			g := &gateway{upstream: &url.URL{Scheme: "https", Host: tc.host}}
			if tc.name == "single error" || tc.name == "non-context refusal" {
				g.continuationSessions = newContinuationSessionStore()
			}
			result, err := g.readResponsesSSE(response, httptest.NewRecorder())
			if err != nil || reader.reads != 1 || result.ambiguousAcceptance != (tc.name == "non-context refusal") || continuationContextRejection(result) != tc.wantContext {
				t.Fatalf("unexpected result: reads=%d ambiguous=%v err=%v", reader.reads, result.ambiguousAcceptance, err)
			}
		})
	}
}

func TestContinuationContextMixedBusyScope(t *testing.T) {
	for _, status := range []int{429, 503} {
		mixed := upstreamResponse{status: status, body: []byte("SERVER BUSY context_length_exceeded")}
		if retry, _, _ := continuationBusyResponse(mixed); retry || continuationContextRejection(mixed) {
			t.Fatal("mixed context and busy error retried")
		}
	}
}
