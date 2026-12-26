package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// Only an unambiguous refusal before any model output can authorize a retry.
// A 413 alone may come from an HTTP body-size limit, unrelated to tokens.
func continuationContextRejection(result upstreamResponse) bool {
	if result.committed || result.completed || result.ambiguousAcceptance || len(result.body) > 64<<10 {
		return false
	}
	switch result.status {
	case http.StatusOK, http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	if !result.streamed {
		return continuationContextEnvelope(result.body, false, result.status != http.StatusOK)
	}

	// Check the whole buffered stream, including prelude snapshots. Never
	// mistake a quotation in a delta or a conflicting terminal for a refusal.
	normalized := bytes.ReplaceAll(result.body, []byte("\r\n"), []byte("\n"))
	if !bytes.HasSuffix(normalized, []byte("\n\n")) {
		return false // EOF before the dispatching blank line is not a terminal event.
	}
	failed := false
	for _, frame := range bytes.Split(normalized, []byte("\n\n")) {
		data, name := v2SSEPayload(frame)
		if len(data) == 0 && (name == "" || name == "ping") {
			continue
		}
		if failed {
			return false
		}
		event := responsesSSEEventType(frame)
		if name != "" && name != event {
			return false
		}
		switch event {
		case "error", "response.failed":
			if !continuationContextEnvelope(data, false, true) {
				return false
			}
			failed = true
		case "response.created", "response.queued", "response.in_progress", "ping":
			if !continuationContextEnvelope(data, true, false) {
				return false
			}
		default:
			return false
		}
	}
	return failed
}

// Follow only response.error or error, never arbitrary text in a successful
// payload. Validate status and output at each level, even inside an HTTP 200.
func continuationContextEnvelope(data []byte, prelude, rejected bool) bool {
	var detail strings.Builder
	for depth := 0; depth < 3; depth++ {
		fields, err := handoffMembers(data)
		var e continuationBusyError
		if err != nil || json.Unmarshal(data, &e) != nil || len(e.Output) != 0 {
			return false
		}
		for _, key := range []string{"output_text", "delta", "item", "choices"} {
			if field, ok := fields[key]; ok && hasResponseError(field.raw(data)) {
				return false
			}
		}
		if prelude {
			if hasResponseError(e.Error) || hasResponseError(e.StatusCode) || hasResponseError(e.Code) {
				return false
			}
			switch string(e.Status) {
			case "", "null", `"queued"`, `"in_progress"`:
			default:
				return false
			}
			if !hasResponseError(e.Response) {
				return true
			}
			data = e.Response
			continue
		}

		if strings.HasPrefix(e.Type, "response.") && e.Type != "response.failed" {
			return false
		}
		for _, raw := range []json.RawMessage{e.Status, e.StatusCode} {
			if hasResponseError(raw) {
				switch strings.Trim(string(raw), `"`) {
				case "400", "413", "422", "failed":
					rejected = true
				default:
					return false
				}
			}
		}
		code := string(e.Code)
		if hasResponseError(e.Code) {
			if e.Code[0] == '"' {
				if json.Unmarshal(e.Code, &code) != nil {
					return false
				}
				code = strings.TrimSpace(code)
			} else if strings.Trim(code, "0123456789") != "" {
				return false
			}
			if code != "" && strings.Trim(code, "0123456789") == "" {
				switch code {
				case "400", "413", "422":
				default:
					return false
				}
			}
		}
		rejected = rejected || e.Type == "error" || e.Type == "response.failed"
		detail.WriteString(" " + e.Type + " " + code + " " + e.Param + " " + e.Message)
		switch {
		case hasResponseError(e.Response) && hasResponseError(e.Error):
			return false
		case hasResponseError(e.Response):
			data = e.Response
		case hasResponseError(e.Error):
			rejected = true
			if e.Error[0] == '"' {
				var message string
				return json.Unmarshal(e.Error, &message) == nil && continuationContextSignal(detail.String()+" "+message)
			}
			data = e.Error
		default:
			return rejected && continuationContextSignal(detail.String())
		}
	}
	return false
}

func continuationContextSignal(detail string) bool {
	if continuationCapabilityError(detail) != "" {
		return false
	}
	text := strings.ToLower(strings.Join(strings.Fields(detail), ""))
	if containsContinuationSignal(text, "rate_limit", "quota", "每分钟", "每秒", "perminute", "tpm", "rpm",
		"billing", "balance", "credit", "invalid_api_key", "authentication", "unauthorized", "permission", "forbidden", "model_not_found",
		"额度", "配额", "并发", "算力", "鉴权", "余额", "权限", "密钥", "认证", "账单", "turn_limit", "max_turns", "轮上限", "轮限制",
		"未超", "没有超过", "未达", "没有达到", "notexceed", "notbeenexceeded", "notreached", "notbeenreached") {
		return false
	}
	return continuationContextLengthMessage(text)
}

// This is a reason to suppress busy retries, even if another error field
// conflicts with it. Only continuationContextRejection can authorize recovery.
func continuationContextLengthMessage(text string) bool {
	if containsContinuationSignal(text, "context_length_exceeded", "context_window_exceeded", "context_limit_exceeded", "context_too_long") {
		return true
	}
	if !containsContinuationSignal(text, "上下文", "contextlength", "contextwindow", "contextlimit", "contextistoolong") {
		return false
	}
	if containsContinuationSignal(text, "上下文过长", "上下文太长", "上下文长度过长", "上下文已满", "contextistoolong", "contextwindowisfull") {
		return true
	}
	limit := containsContinuationSignal(text, "上限", "限制", "最大", "窗口", "limit", "maximum", "contextwindow")
	reached := containsContinuationSignal(text, "已达", "达到", "超过", "超出", "已满", "exceed", "reached", "toolong")
	// Some providers reject requests near the context limit. A mere warning about a
	// future limit is insufficient without an explicit instruction to restart.
	near := containsContinuationSignal(text, "接近", "即将", "approaching", "nearing") &&
		containsContinuationSignal(text, "新开", "新建", "开启新", "newchat", "newconversation")
	return limit && (reached || near || containsContinuationSignal(text, "yourequested", "resultedin", "pleasereducethelength"))
}
