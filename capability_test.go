package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestContinuationCapabilityRejectionsAreFinal(t *testing.T) {
	const rejection = `{"error":{"type":"invalid_request_error","code":"invalid_request_error","message":"本站不支持上下文压缩，请直接新开一个会话继续"}}`
	const trigger = `{"model":"fixture","stream":true,"input":[{"role":"user","content":"private"},{"type":"compaction_trigger"}]}`
	const failed = "data: " + `{"type":"response.failed","response":{"status":"failed","error":{"status":503,"message":"Remote compaction is not supported."}}}` + "\n\n"
	for _, tc := range []struct {
		name              string
		status            int
		response          string
		compact, textOnly uint64
	}{
		{"screenshot", 400, rejection, 1, 0},
		{"same reason different wording", 400, `{"error":{"message":"本平台暂未开放会话压缩，请开启新对话"}}`, 1, 0},
		{"structured error", 422, `{"error":{"code":"unsupported_parameter","param":"context_management"}}`, 1, 0},
		{"nested status", 429, `{"error":{"code":"api_error","message":"暂不支持上下文压缩"}}`, 1, 0},
		{"response envelope", 200, `{"response":{"status":"failed","error":{"code":"compaction_not_supported"}}}`, 1, 0},
		{"SSE", 200, "data: {\"type\":\"response.created\"}\n\n" + failed, 1, 0},
		{"text only", 400, `{"error":{"message":"本站只收文本，请去掉图片、音频、文件等非文本内容"}}`, 0, 1},
		{"busy with permanent refusal", 503, `{"error":{"message":"服务繁忙，本站仅接受文本输入"}}`, 0, 1},
		{"wrong limit code", 400, `{"error":{"code":"max_turns_exceeded","message":"本站不支持上下文压缩"}}`, 1, 0},
		{"unsupported image elsewhere", 400, `{"error":{"message":"不支持图片"}}`, 0, 0},
		{"actual length failure", 400, `{"error":{"message":"上下文长度超出限制，请压缩上下文"}}`, 0, 0},
		{"quote in answer", 200, `{"status":"completed","output":[{"text":"本站不支持上下文压缩"}]}`, 0, 0},
		{"quote in stream", 200, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"本站不支持上下文压缩\"}\n\n" + failed, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
				if n != 1 || req.body != trigger {
					t.Fatal("capability failure replayed or input changed")
				}
				return continuationLocalResponse(tc.status, tc.response), nil
			})
			w := continuationSend(g, continuationLocalRequest(trigger, "secret", "original", "thread"))
			if len(f.observed()) != 1 || w.Code != tc.status || w.Body.String() != tc.response {
				t.Fatal("upstream status or body was replaced")
			}
			h := httptest.NewRecorder()
			g.health(h, httptest.NewRequest("GET", "/healthz", nil))
			var fields map[string]json.RawMessage
			if json.Unmarshal(h.Body.Bytes(), &fields) != nil || strings.Contains(h.Body.String(), "secret") || strings.Contains(h.Body.String(), "private") {
				t.Fatal("bad health response or leaked request data")
			}
			for key, want := range map[string]uint64{"unsupported_compaction_errors": tc.compact, "text_only_errors": tc.textOnly, "busy_retry_attempts": 0, "turn_limit_errors": 0, "session_rollover_attempts": 0} {
				var got uint64
				if json.Unmarshal(fields[key], &got) != nil || got != want {
					t.Errorf("%s = %s, want %d", key, fields[key], want)
				}
			}
		})
	}
}
