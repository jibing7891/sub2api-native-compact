package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	continuationMaxAttempts   = 4 // Includes the original call.
	continuationRetryInterval = 100 * time.Millisecond
	continuationRetryWindow   = 30 * time.Second
)

// One gate per proxy. Never reserve a slot that a canceled caller might leave
// behind. Recheck the clock under the lock so delayed timers can't bunch up.
type continuationRetryGate struct {
	mu   sync.Mutex
	next time.Time
}

func (gate *continuationRetryGate) wait(ctx context.Context, earliest, end time.Time) bool {
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	for ctx.Err() == nil {
		gate.mu.Lock()
		if gate.next.After(earliest) {
			earliest = gate.next
		}
		now := time.Now()
		if !earliest.Before(end) || !now.Before(end) {
			gate.mu.Unlock()
			return false
		}
		if !now.Before(earliest) {
			gate.next = now.Add(continuationRetryInterval)
			gate.mu.Unlock()
			return ctx.Err() == nil
		}
		gate.mu.Unlock()

		timer := time.NewTimer(time.Until(earliest))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

// Both submission paths share a single budget for an incoming Responses POST.
type continuationRetryBudget struct {
	attempts                     int
	end                          time.Time
	noReplay, retried, completed bool
}

func (b *continuationRetryBudget) finish(g *gateway) {
	if !b.retried {
		return
	}
	if b.completed {
		g.counters.busySuccess.Add(1)
	} else {
		g.counters.busyFailure.Add(1)
	}
}

func (g *gateway) responsesWithBusyRetry(r *http.Request, body []byte, w http.ResponseWriter, budget *continuationRetryBudget) (upstreamResponse, error) {
	ctx := r.Context()
	if budget.end.IsZero() {
		budget.end = time.Now().Add(continuationRetryWindow)
	}
	backoff := continuationRetryInterval
	var previous upstreamResponse
	for {
		budget.attempts++
		result, err := g.roundTripResponses(ctx, r, body, w)
		if err != nil {
			// A transport error is ambiguous. Never send another request, and
			// never replace a stream that already reached the client.
			if !result.committed && previous.status != 0 {
				previous.ambiguousAcceptance = true
				return previous, nil
			}
			return result, err
		}
		if budget.retried {
			budget.completed = continuationResponseComplete(result)
		}
		if result.committed || result.completed || result.ambiguousAcceptance {
			return result, nil
		}
		// Capability rejections are final, even when an intermediary reports
		// a transient status. Preserve the original JSON or event stream.
		retry, fast, capability := continuationBusyResponse(result)
		switch capability {
		case "unsupported_compaction":
			g.counters.unsupportedCompaction.Add(1)
			return result, nil
		case "text_only":
			g.counters.textOnlyRejections.Add(1)
			return result, nil
		}
		if !g.busyRetry || budget.noReplay || budget.attempts >= continuationMaxAttempts || ctx.Err() != nil {
			return result, nil
		}
		delay := continuationRetryInterval
		switch {
		case !retry:
			return result, nil
		case fast:
			backoff = continuationRetryInterval
		default:
			delay = backoff
			backoff = min(2*backoff, 5*time.Second)
		}
		now := time.Now()
		delay = max(delay, continuationRetryAfter(result.headers, now))
		if !g.busyRetries.wait(ctx, now.Add(delay), budget.end) {
			return result, nil
		}
		previous = result
		budget.retried = true
		g.counters.busyAttempts.Add(1)
	}
}

// Retry-After is a floor. A duration beyond the budget
// returns the original error with the header intact, never a shorter retry.
func continuationRetryAfter(h http.Header, now time.Time) time.Duration {
	var wait time.Duration
	for _, raw := range h.Values("Retry-After") {
		value := strings.TrimSpace(raw)
		if when, err := http.ParseTime(value); err == nil {
			wait = max(wait, when.Sub(now))
		} else if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
			wait = max(wait, time.Duration(seconds)*time.Second)
		} else if value != "" && strings.Trim(value, "0123456789") == "" {
			return continuationRetryWindow
		}
	}
	return wait
}

// Consider only transient statuses and structured terminal errors. Never
// infer an HTTP failure from generated text or a successful response.
type continuationBusyError struct {
	Type       string
	Message    string
	Param      string
	Code       json.RawMessage
	Status     json.RawMessage
	StatusCode json.RawMessage `json:"status_code"`
	Output     []json.RawMessage
	Response   json.RawMessage
	Error      json.RawMessage
}

// Only inspect the error envelope. A Responses SSE failure can contain
// response.error, and a simple HTTP rejection can use a string for error.
func continuationBusyDetail(payload []byte, retryable bool) (string, bool) {
	var parts strings.Builder
	permanent := false
	for depth := 0; depth < 3; depth++ {
		if bytes.HasPrefix(payload, []byte(`"`)) {
			var message string
			if json.Unmarshal(payload, &message) != nil {
				return "", false
			}
			parts.WriteString(" " + message)
			return parts.String(), retryable && !permanent
		}
		var e continuationBusyError
		if _, err := handoffMembers(payload); err != nil || json.Unmarshal(payload, &e) != nil || len(e.Output) != 0 || string(e.Status) == `"completed"` {
			return "", false
		}
		parts.WriteString(" " + e.Type + " " + string(e.Code) + " " + e.Message + " " + e.Param)
		for _, v := range []json.RawMessage{e.StatusCode, e.Status, e.Code} {
			switch strings.Trim(string(v), "\"") {
			case "429", "503":
				retryable = true
			case "400", "401", "402", "403", "404":
				permanent = true
			}
		}
		switch {
		case hasResponseError(e.Response) && hasResponseError(e.Error):
			return "", false // Ambiguous error location.
		case hasResponseError(e.Response):
			payload = e.Response
		case hasResponseError(e.Error):
			payload = e.Error
		default:
			return parts.String(), retryable && !permanent
		}
	}
	return "", false
}

// A "new chat" suggestion may accompany unrelated 400s. Only inspect a
// rejection's error fields. A successful answer can quote the same wording.
func continuationCapabilityError(detail string) string {
	if len(detail) > 64<<10 {
		return ""
	}
	text := strings.ToLower(strings.Join(strings.Fields(detail), ""))
	rejected := containsContinuationSignal(text, "不支持", "暂不提供", "未支持", "未开放", "不接受", "已禁用",
		"unsupported", "notsupported", "not_supported", "doesnotsupport", "doesn'tsupport", "notenabled", "notallowed", "disabled", "unknownparameter", "unknown_parameter")
	if rejected && containsContinuationSignal(text, "上下文压缩", "压缩上下文", "会话压缩", "对话压缩", "远程压缩", "原生压缩",
		"compaction", "contextcompression", "context_management", "/compact") {
		return "unsupported_compaction"
	}
	if containsContinuationSignal(text, "只收文本", "仅接受文本", "仅支持纯文本", "仅支持文本输入", "onlyacceptstext", "onlysupportstextinput", "onlytextinputsareaccepted", "textinputonly") {
		return "text_only"
	}
	return ""
}

func continuationRejectionDetail(result upstreamResponse) (string, bool) {
	if result.committed || result.completed || result.ambiguousAcceptance || (result.status != http.StatusOK && result.status < 400) {
		return "", false
	}
	retryable := result.status == http.StatusTooManyRequests || result.status == http.StatusServiceUnavailable
	payload := bytes.TrimSpace(result.body)
	if len(payload) > 64<<10 {
		return "", false
	}
	if result.status == http.StatusOK && !result.streamed {
		var envelope struct {
			Error    json.RawMessage
			Response struct{ Error json.RawMessage }
		}
		if json.Unmarshal(payload, &envelope) != nil || (!hasResponseError(envelope.Error) && !hasResponseError(envelope.Response.Error)) {
			return "", false
		}
	}
	if result.streamed {
		frame := bytes.ReplaceAll(payload, []byte("\r\n"), []byte("\n"))
		if i := bytes.LastIndex(frame, []byte("\n\n")); i >= 0 {
			frame = frame[i+2:]
		}
		event := responsesSSEEventType(frame)
		if event != "error" && event != "response.failed" {
			return "", false
		}
		_, payload = responsesSSEParts(frame)
	}

	if result.streamed || bytes.HasPrefix(payload, []byte("{")) || bytes.HasPrefix(payload, []byte(`"`)) {
		detail, busy := continuationBusyDetail(payload, retryable)
		return detail, busy && (retryable || (result.status == http.StatusOK && result.streamed))
	}
	return string(payload), retryable && !bytes.HasPrefix(payload, []byte("[")) && !bytes.HasPrefix(payload, []byte("data:"))
}

func continuationBusyResponse(result upstreamResponse) (retry, fast bool, capability string) {
	detail, retryable := continuationRejectionDetail(result)
	if capability := continuationCapabilityError(detail); capability != "" {
		return false, false, capability
	}
	// A provider may wrap a permanent context refusal in a transient
	// status. Repeating the same oversized input cannot resolve it.
	if retryable && continuationContextLengthMessage(strings.ToLower(strings.Join(strings.Fields(detail), ""))) {
		return false, false, ""
	}
	detail = strings.ToLower(detail)
	if !retryable || handoffNewChatDirective(detail) {
		return false, false, ""
	}
	// Some endpoints return a 429 even on permanent rejections.
	if containsContinuationSignal(detail, "quota", "billing", "balance", "credit", "invalid_api_key", "authentication", "unauthorized", "permission", "forbidden", "not_supported", "model_not_found", "turn_limit", "max_turns", "额度", "余额", "配额", "鉴权", "无权限", "轮上限", "新开会话") {
		return false, false, ""
	}
	fast = containsContinuationSignal(detail, "并发", "拥挤", "繁忙", "算力", "紧张", "水位", "concurr", "overload", "busy", "capacity")
	if !fast && strings.Contains(detail, "invalid_request") {
		return false, false, ""
	}
	// Some busy rejections also use the generic rate_limit_error category.
	// Explicit RPM/TPM or pacing instructions still take precedence.
	return true, fast && !containsContinuationSignal(detail, "requests per", "tokens per", "per minute", "per second", "rpm", "tpm", "频繁", "每分钟", "每秒", "速率限制"), ""
}

func containsContinuationSignal(text string, signals ...string) bool {
	for _, signal := range signals {
		if strings.Contains(text, signal) {
			return true
		}
	}
	return false
}
