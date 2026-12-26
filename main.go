package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxRequestBytes  = 64 << 20
	maxResponseBytes = 64 << 20
	maxCompactBytes  = 8 << 20
	maxHistoryItems  = 16384
	compactFeature   = "remote_compaction_v2"
)

type counters struct {
	busyAttempts          atomic.Uint64
	busySuccess           atomic.Uint64
	busyFailure           atomic.Uint64
	unsupportedCompaction atomic.Uint64
	textOnlyRejections    atomic.Uint64
	localSummaries        atomic.Uint64
	windowReductions      atomic.Uint64
	windowRejections      atomic.Uint64
	windowAttempts        atomic.Uint64
	windowSuccess         atomic.Uint64
	windowFailure         atomic.Uint64
	checkpointReplays     atomic.Uint64

	requests         atomic.Uint64
	turnErrors       atomic.Uint64
	compactCalls     atomic.Uint64
	compactSuccess   atomic.Uint64
	compactFailure   atomic.Uint64
	retrySuccess     atomic.Uint64
	retryFailure     atomic.Uint64
	blocked          atomic.Uint64
	sessionRotations atomic.Uint64
	sessionAttempts  atomic.Uint64
	sessionSuccess   atomic.Uint64
	sessionFailure   atomic.Uint64
	sessionBlocked   atomic.Uint64
	historyReplays   atomic.Uint64
	blockReasons     [len(handoffBlockDetails)]atomic.Uint64
}

type gateway struct {
	busyRetry               bool
	busyRetries             continuationRetryGate
	continuationConcurrency *continuationConcurrencyGate
	contextModel            string
	checkpoints             bool
	newChatOnly             bool
	continuationSessions    *continuationSessionStore
	upstream                *url.URL
	client                  *http.Client
	counters                counters
}

func main() {
	upstreamText := strings.TrimSpace(os.Getenv("UPSTREAM_BASE_URL"))
	if upstreamText == "" {
		log.Fatal("UPSTREAM_BASE_URL is required")
	}
	upstream, err := url.Parse(upstreamText)
	if err != nil || upstream.Scheme != "https" || upstream.Host == "" || upstream.User != nil || upstream.RawQuery != "" || upstream.Fragment != "" {
		log.Fatal("UPSTREAM_BASE_URL must be an HTTPS origin or base path without credentials, query, or fragment")
	}
	port, err := strconv.Atoi(envOr("GATEWAY_PORT", "8080"))
	if err != nil || port < 1 || port > 65535 {
		log.Fatal("GATEWAY_PORT must be a valid TCP port")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	g := &gateway{upstream: upstream, client: &http.Client{Transport: transport, Timeout: 30 * time.Minute, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}}
	if err := g.configureRecoveryModes(); err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", g.health)
	mux.HandleFunc("/", g.serve)
	server := &http.Server{Addr: fmt.Sprintf("0.0.0.0:%d", port), Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	log.Printf("native compaction proxy listening port=%d", port)
	log.Fatal(server.ListenAndServe())
}

// Recovery modes are scoped to this configured upstream instance.
// Client headers cannot enable either mode.
func (g *gateway) configureRecoveryModes() error {
	manual, err := strconv.ParseBool(envOr("NEW_CHAT_ONLY", "false"))
	if err != nil {
		return errors.New("NEW_CHAT_ONLY must be true or false")
	}
	automatic, err := strconv.ParseBool(envOr("SESSION_CONTINUATION", "false"))
	if err != nil {
		return errors.New("SESSION_CONTINUATION must be true or false")
	}
	if manual && automatic {
		return errors.New("NEW_CHAT_ONLY and SESSION_CONTINUATION cannot both be enabled")
	}
	busy, err := strconv.ParseBool(envOr("BUSY_RETRY", "false"))
	if err != nil {
		return errors.New("BUSY_RETRY must be true or false")
	}
	checkpoints, err := strconv.ParseBool(envOr("HISTORY_CHECKPOINTS", "false"))
	if err != nil {
		return errors.New("HISTORY_CHECKPOINTS must be true or false")
	}
	limit, err := strconv.Atoi(envOr("MAX_CONCURRENT_RESPONSES", "0"))
	if err != nil || limit < 0 || limit > 1024 {
		return errors.New("MAX_CONCURRENT_RESPONSES must be between 0 and 1024")
	}
	model := strings.TrimSpace(os.Getenv("CONTEXT_MODEL"))
	if !automatic && (busy || checkpoints || limit != 0 || model != "") {
		return errors.New("busy retry, checkpoints, context model and concurrency options require SESSION_CONTINUATION")
	}
	g.continuationConcurrency = nil
	if limit > 0 {
		g.continuationConcurrency = newContinuationConcurrencyGate(limit)
	}
	g.checkpoints, g.busyRetry, g.contextModel = checkpoints, busy, model
	g.newChatOnly = manual
	if automatic {
		g.continuationSessions = newContinuationSessionStore()
	} else {
		g.continuationSessions = nil
	}
	return nil
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func (g *gateway) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	status := map[string]any{
		"status": "ok", "requests": g.counters.requests.Load(),
		"turn_limit_errors": g.counters.turnErrors.Load(), "blocked": g.counters.blocked.Load(),
		"compact_calls": g.counters.compactCalls.Load(), "compact_success": g.counters.compactSuccess.Load(),
		"compact_failure": g.counters.compactFailure.Load(), "retry_success": g.counters.retrySuccess.Load(),
		"retry_failure": g.counters.retryFailure.Load(), "new_chat_only": g.newChatOnly,
		"session_rollover_enabled":  g.continuationSessions != nil,
		"session_rotations":         g.counters.sessionRotations.Load(),
		"session_rollover_attempts": g.counters.sessionAttempts.Load(),
		"session_rollover_success":  g.counters.sessionSuccess.Load(),
		"session_rollover_failure":  g.counters.sessionFailure.Load(),
		"session_rollover_blocked":  g.counters.sessionBlocked.Load(),
		"history_reencodings":       g.counters.historyReplays.Load(),
	}
	if g.newChatOnly {
		reasons := make(map[string]uint64)
		for i, detail := range handoffBlockDetails {
			if n := g.counters.blockReasons[i].Load(); n != 0 {
				reasons[detail.code] = n
			}
		}
		status["new_chat_reasons"] = reasons
	}
	if g.continuationSessions != nil {
		reasons := make(map[string]uint64)
		for i, detail := range handoffBlockDetails {
			if n := g.counters.blockReasons[i].Load(); n != 0 {
				reasons[detail.code] = n
			}
		}
		status["session_rollover_block_reasons"] = reasons
		status["busy_retry_enabled"] = g.busyRetry
		status["history_checkpoints_enabled"] = g.checkpoints
		status["context_assist_enabled"] = g.contextModel != ""
		if gate := g.continuationConcurrency; gate != nil {
			active, waiting := gate.snapshot()
			status["upstream_concurrency_limit"] = cap(gate.slots)
			status["upstream_active"] = active
			status["upstream_waiting"] = waiting
		}
		status["unsupported_compaction_errors"] = g.counters.unsupportedCompaction.Load()
		status["text_only_errors"] = g.counters.textOnlyRejections.Load()
		status["local_extractive_summaries"] = g.counters.localSummaries.Load()
		status["context_window_reductions"] = g.counters.windowReductions.Load()
		status["context_window_rejections"] = g.counters.windowRejections.Load()
		status["context_window_retry_attempts"] = g.counters.windowAttempts.Load()
		status["context_window_retry_success"] = g.counters.windowSuccess.Load()
		status["context_window_retry_failure"] = g.counters.windowFailure.Load()
		status["busy_retry_attempts"] = g.counters.busyAttempts.Load()
		status["busy_retry_success"] = g.counters.busySuccess.Load()
		status["busy_retry_failure"] = g.counters.busyFailure.Load()
		status["checkpoint_reencodings"] = g.counters.checkpointReplays.Load()
	}
	_ = json.NewEncoder(w).Encode(status)
}

func (g *gateway) serve(w http.ResponseWriter, r *http.Request) {
	g.counters.requests.Add(1)
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") && r.URL.Path != "/v1" {
		http.NotFound(w, r)
		return
	}
	if !hasForwardingCredential(r.Header) {
		writeJSONError(w, http.StatusUnauthorized, "missing_api_key", "A provider API key is required.")
		return
	}
	if (g.newChatOnly || g.continuationSessions != nil) && r.Method == http.MethodGet && r.URL.Path == "/v1/sub2api/billing" {
		writeJSONError(w, http.StatusNotFound, "unsupported_endpoint", "Billing lookup is unavailable.")
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/responses" {
		g.serveResponses(w, r)
		return
	}
	g.forward(w, r)
}

func (g *gateway) serveResponses(w http.ResponseWriter, r *http.Request) {
	if gate := g.continuationConcurrency; gate != nil {
		release, ok := gate.acquire(r.Context())
		if !ok {
			return
		}
		defer release()
	}
	original, err := readLimited(r.Body, maxRequestBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds the local limit.")
		return
	}
	if g.continuationSessions != nil {
		if g.contextModel != "" && g.serveLocalSummary(w, r, original) {
			return
		}
		var budget continuationRetryBudget
		defer budget.finish(g)
		g.serveContinuationResponses(w, r, original, &budget)
		return
	}
	first, err := g.roundTripResponses(r.Context(), r, original, w)
	if err != nil {
		if first.committed {
			return
		}
		writeJSONError(w, http.StatusBadGateway, "upstream_transport_error", "Could not read the provider response.")
		return
	}
	if first.committed {
		return
	}
	limitError, beforeOutput := g.findTurnLimit(first.body, first.headers.Get("Content-Type"), first.status)
	if !limitError {
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	g.counters.turnErrors.Add(1)
	if g.newChatOnly {
		g.writeHandoffBlocked(w, first, handoffReason(r, original))
		return
	}
	compactRequest, pending, ok := makeCompactionRequest(original)
	if !ok || !beforeOutput {
		g.counters.blocked.Add(1)
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	g.counters.compactCalls.Add(1)
	compactResult, compactErr := g.compact(r.Context(), r, compactRequest)
	if compactErr != nil {
		g.counters.compactFailure.Add(1)
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	g.counters.compactSuccess.Add(1)
	retryBody, err := makeRetryRequest(original, compactResult, pending)
	if err != nil {
		g.counters.blocked.Add(1)
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	retry, err := g.roundTripResponses(r.Context(), r, retryBody, w)
	if err != nil {
		if retry.committed {
			g.countRetryResult(retry)
			return
		}
		g.counters.retryFailure.Add(1)
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	if retry.committed {
		g.countRetryResult(retry)
		return
	}
	if retryLimit, _ := g.findTurnLimit(retry.body, retry.headers.Get("Content-Type"), retry.status); retryLimit {
		g.counters.retryFailure.Add(1)
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	if retry.status >= 200 && retry.status < 300 && (!retry.streamed || retry.completed) {
		g.counters.retrySuccess.Add(1)
	} else {
		g.counters.retryFailure.Add(1)
	}
	writeUpstream(w, retry.status, retry.headers, retry.body)
}

func (g *gateway) countRetryResult(response upstreamResponse) {
	if response.completed {
		g.counters.retrySuccess.Add(1)
	} else {
		g.counters.retryFailure.Add(1)
	}
}

func (g *gateway) forward(w http.ResponseWriter, r *http.Request) {
	body, err := readLimited(r.Body, maxRequestBytes)
	if err != nil {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds the local limit.")
		return
	}
	var requestBody io.Reader = bytes.NewReader(body)
	if r.Method == http.MethodGet || r.Method == http.MethodDelete {
		requestBody = nil
	}
	request, err := http.NewRequestWithContext(r.Context(), r.Method, g.destination(r.URL, r.URL.RawQuery), requestBody)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_transport_error", "Could not read the provider response.")
		return
	}
	copyRequestHeaders(request.Header, r.Header)
	request.Header.Set("Accept-Encoding", "identity")
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		request.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	response, err := g.client.Do(request)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "upstream_transport_error", "Could not read the provider response.")
		return
	}
	defer response.Body.Close()
	writeUpstreamHeaders(w, response.StatusCode, response.Header)
	reader := io.LimitReader(response.Body, maxResponseBytes+1)
	n, copyErr := io.Copy(w, reader)
	if copyErr != nil || n > maxResponseBytes {
		return
	}
}

func (g *gateway) compact(ctx context.Context, r *http.Request, body []byte) (json.RawMessage, error) {
	var requestBody struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &requestBody); err != nil || strings.TrimSpace(requestBody.Model) == "" {
		return nil, errors.New("missing_compact_model")
	}
	var requestPayload map[string]json.RawMessage
	if decodeUseNumber(body, &requestPayload) != nil {
		return nil, errors.New("invalid_compact_request")
	}
	for _, key := range []string{"tools", "tool_choice", "parallel_tool_calls", "background"} {
		if hasNonEmptyValue(requestPayload[key]) {
			return nil, errors.New("unsupported_compact_request_field")
		}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, g.destination(r.URL, r.URL.RawQuery), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	copyRequestHeaders(request.Header, r.Header)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "text/event-stream, application/json")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("x-codex-beta-features", appendFeature(request.Header.Values("x-codex-beta-features"), compactFeature))
	response, err := g.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		response.Body.Close()
		return nil, fmt.Errorf("compact_http_%d", response.StatusCode)
	}
	defer response.Body.Close()
	return parseCompactResult(io.LimitReader(response.Body, maxCompactBytes+1), response.Header.Get("Content-Type"), requestBody.Model)
}

type upstreamResponse struct {
	body                []byte
	status              int
	headers             http.Header
	committed           bool
	completed           bool
	streamed            bool
	ambiguousAcceptance bool
}

func (g *gateway) roundTripResponses(ctx context.Context, incoming *http.Request, body []byte, downstream http.ResponseWriter) (upstreamResponse, error) {
	destination := g.destination(incoming.URL, incoming.URL.RawQuery)
	request, err := http.NewRequestWithContext(ctx, incoming.Method, destination, bytes.NewReader(body))
	if err != nil {
		return upstreamResponse{}, err
	}
	copyRequestHeaders(request.Header, incoming.Header)
	request.Header.Set("Accept-Encoding", "identity")
	if incoming.Method != http.MethodGet && incoming.Method != http.MethodDelete {
		request.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	response, err := g.client.Do(request)
	if err != nil {
		return upstreamResponse{}, err
	}
	defer response.Body.Close()
	if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		result, err := g.readResponsesSSE(response, downstream)
		result.streamed = true
		return result, err
	}
	data, err := readLimited(response.Body, maxResponseBytes)
	if err != nil {
		return upstreamResponse{status: response.StatusCode, headers: response.Header.Clone()}, err
	}
	return upstreamResponse{body: data, status: response.StatusCode, headers: response.Header.Clone()}, nil
}

func (g *gateway) readResponsesSSE(response *http.Response, downstream http.ResponseWriter) (upstreamResponse, error) {
	reader := bufio.NewReaderSize(response.Body, 32*1024)
	var buffered bytes.Buffer
	var committedFrame bytes.Buffer
	var total int64
	committed := false
	completed := false
	terminalFailure := false
	frameOffset := 0
	result := func(body []byte, err error) (upstreamResponse, error) {
		return upstreamResponse{body: body, status: response.StatusCode, headers: response.Header.Clone(), committed: committed, completed: completed && !terminalFailure, streamed: true}, err
	}
	for {
		line, err := reader.ReadString('\n')
		total += int64(len(line))
		if total > maxResponseBytes {
			return result(nil, errors.New("upstream SSE exceeds size limit"))
		}
		if !committed {
			if int64(buffered.Len()+len(line)) > maxResponseBytes {
				return result(nil, errors.New("upstream SSE prelude exceeds size limit"))
			}
			_, _ = buffered.WriteString(line)
		} else if len(line) > 0 {
			_, _ = committedFrame.WriteString(line)
			if _, writeErr := io.WriteString(downstream, line); writeErr != nil {
				return result(nil, writeErr)
			}
			if flusher, ok := downstream.(http.Flusher); ok {
				flusher.Flush()
			}
			if strings.TrimSpace(line) == "" {
				eventType := responsesSSEEventType(committedFrame.Bytes())
				if eventType == "response.completed" && validResponseCompletedFrame(committedFrame.Bytes()) {
					completed = true
				} else if eventType == "response.failed" || eventType == "error" {
					terminalFailure = true
				}
				committedFrame.Reset()
			}
		}
		if len(line) > 0 && strings.TrimSpace(line) == "" && !committed {
			all := buffered.Bytes()
			frame := all[frameOffset:]
			eventType := responsesSSEEventType(frame)
			if eventType == "response.failed" || eventType == "error" || eventType == "response.completed" {
				if eventType == "response.completed" && validResponseCompletedFrame(frame) {
					completed = true
				} else if eventType == "response.failed" || eventType == "error" {
					terminalFailure = true
				}
				out, readErr := result(append([]byte(nil), all...), nil)
				// A second buffered event makes replay ambiguous. Never wait for
				// EOF on an open stream just to check for trailing frames.
				if n := reader.Buffered(); terminalFailure && n > 0 && g.continuationSessions != nil {
					tail, _ := reader.Peek(n)
					if len(bytes.TrimSpace(tail)) > 0 {
						out.ambiguousAcceptance = true
					}
				}
				return out, readErr
			} else if isResponsesBusinessEvent(eventType) {
				writeUpstreamHeaders(downstream, response.StatusCode, response.Header)
				if _, writeErr := downstream.Write(all); writeErr != nil {
					committed = true
					return result(nil, writeErr)
				}
				buffered.Reset()
				committed = true
				if flusher, ok := downstream.(http.Flusher); ok {
					flusher.Flush()
				}
			} else {
				frameOffset = buffered.Len()
			}
		}
		if err != nil {
			if err != io.EOF {
				return result(nil, err)
			}
			if committed {
				return result(nil, nil)
			}
			if buffered.Len() > 0 {
				return result(append([]byte(nil), buffered.Bytes()...), nil)
			}
			return result(nil, nil)
		}
	}
}

func validResponseCompletedFrame(frame []byte) bool {
	if responsesSSEEventType(frame) != "response.completed" {
		return false
	}
	var event struct {
		Type     string          `json:"type"`
		Error    json.RawMessage `json:"error"`
		Response struct {
			Status string          `json:"status"`
			Error  json.RawMessage `json:"error"`
		} `json:"response"`
	}
	var payload bytes.Buffer
	for _, line := range bytes.Split(bytes.ReplaceAll(frame, []byte("\r\n"), []byte("\n")), []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			payload.Write(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))))
		}
	}
	if json.Unmarshal(payload.Bytes(), &event) != nil {
		return false
	}
	return (event.Type == "" || event.Type == "response.completed") && event.Response.Status == "completed" && !hasResponseError(event.Error) && !hasResponseError(event.Response.Error)
}

func hasResponseError(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func responsesSSEEventType(frame []byte) string {
	eventName, payload := responsesSSEParts(frame)
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &event) == nil && event.Type != "" {
		// Direct SSE error bodies use type for the error class. It is not an
		// output event and must not commit the stream before recovery.
		if eventName == "error" && event.Type != "error" && !strings.HasPrefix(event.Type, "response.") {
			return eventName
		}
		return event.Type
	}
	return eventName
}

func responsesSSEParts(frame []byte) (string, []byte) {
	var eventName string
	var payload bytes.Buffer
	for _, line := range bytes.Split(bytes.ReplaceAll(frame, []byte("\r\n"), []byte("\n")), []byte("\n")) {
		if bytes.HasPrefix(line, []byte("event:")) {
			eventName = strings.TrimSpace(string(bytes.TrimPrefix(line, []byte("event:"))))
		} else if bytes.HasPrefix(line, []byte("data:")) {
			payload.Write(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))))
		}
	}
	return eventName, payload.Bytes()
}

func isResponsesBusinessEvent(eventType string) bool {
	if eventType == "" || eventType == "response.created" || eventType == "response.in_progress" || eventType == "response.queued" || eventType == "ping" {
		return false
	}
	return true
}

func (g *gateway) destination(incoming *url.URL, rawQuery string) string {
	copyURL := *g.upstream
	basePath := strings.TrimSuffix(copyURL.Path, "/")
	copyURL.Path = basePath + incoming.Path
	copyURL.RawPath = ""
	copyURL.RawQuery = rawQuery
	return copyURL.String()
}

func copyRequestHeaders(dst, src http.Header) {
	for key, values := range src {
		lower := strings.ToLower(key)
		if lower == "host" || lower == "content-length" || lower == "connection" || lower == "proxy-connection" || lower == "transfer-encoding" || lower == "upgrade" || lower == "accept-encoding" || lower == "cookie" || lower == "origin" {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func hasForwardingCredential(headers http.Header) bool {
	for key, values := range headers {
		name := strings.ToLower(key)
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if name == "authorization" {
				if len(strings.Fields(value)) >= 2 {
					return true
				}
			} else if name == "api-key" || name == "x-api-key" {
				return true
			}
		}
	}
	return false
}

func appendFeature(values []string, feature string) string {
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			if strings.TrimSpace(item) == feature {
				return strings.Join(values, ",")
			}
		}
	}
	return strings.Trim(strings.Join(values, ",")+","+feature, ",")
}

func writeUpstream(w http.ResponseWriter, status int, headers http.Header, body []byte) {
	writeUpstreamHeaders(w, status, headers)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

func writeUpstreamHeaders(w http.ResponseWriter, status int, headers http.Header) {
	for key, values := range headers {
		lower := strings.ToLower(key)
		if lower == "content-length" || lower == "content-encoding" || lower == "transfer-encoding" || lower == "connection" || lower == "keep-alive" || lower == "upgrade" || lower == "set-cookie" {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(status)
}

func readLimited(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("body exceeds limit")
	}
	return data, nil
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": "gateway_error", "code": code, "message": message}})
}

type responseError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responseEnvelope struct {
	Type     string         `json:"type"`
	Error    *responseError `json:"error"`
	Response *struct {
		Error  *responseError    `json:"error"`
		Output []json.RawMessage `json:"output"`
	} `json:"response"`
}

func (g *gateway) matchesTurnLimit(candidate *responseError) bool {
	if candidate == nil {
		return false
	}
	if g.continuationSessions != nil && continuationCapabilityError(candidate.Code+" "+candidate.Type+" "+candidate.Message) != "" {
		return false
	}
	if isTurnLimitError(candidate.Code, candidate.Message) {
		return true
	}
	if !(g.newChatOnly || g.continuationSessions != nil) || (candidate.Code != "" && candidate.Code != "invalid_request_error") {
		return false
	}
	return handoffNewChatDirective(candidate.Message)
}

func handoffNewChatDirective(text string) bool {
	// Match the complete directive in the structured error field only.
	message := strings.Join(strings.Fields(text), "")
	const directive = "当前会话已达100轮上限，请新开会话继续"
	return message == directive || message == directive+"（前面已完成对话不受影响）"
}

func (g *gateway) findTurnLimit(body []byte, contentType string, status int) (isLimit, beforeOutput bool) {
	if status != 200 && status != 400 && status != 409 {
		return false, false
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		beforeOutput = true
		normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
		for _, frame := range bytes.Split(normalized, []byte("\n\n")) {
			if len(bytes.TrimSpace(frame)) == 0 {
				continue
			}
			var payload []byte
			for _, line := range bytes.Split(frame, []byte("\n")) {
				line = bytes.TrimSuffix(line, []byte("\r"))
				if bytes.HasPrefix(line, []byte("data:")) {
					payload = append(payload, bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))...)
				}
			}
			if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
				continue
			}
			var event responseEnvelope
			if json.Unmarshal(payload, &event) != nil {
				continue
			}
			typ := strings.ToLower(strings.TrimSpace(responsesSSEEventType(frame)))
			if typ == "response.output_text.delta" || typ == "response.refusal.delta" || typ == "response.function_call_arguments.delta" || typ == "response.custom_tool_call_input.delta" || typ == "response.output_item.done" || typ == "response.output_item.added" {
				beforeOutput = false
			}
			candidate := event.Error
			if candidate == nil && event.Response != nil {
				candidate = event.Response.Error
			}
			if candidate == nil && (typ == "error" || typ == "response.failed") {
				var direct responseError
				if json.Unmarshal(payload, &direct) == nil {
					candidate = &direct
				}
			}
			if (typ == "error" || typ == "response.failed") && g.matchesTurnLimit(candidate) {
				return true, beforeOutput
			}
		}
		return false, beforeOutput
	}
	var event responseEnvelope
	if json.Unmarshal(body, &event) != nil {
		return false, false
	}
	candidate := event.Error
	if candidate == nil && event.Response != nil {
		candidate = event.Response.Error
	}
	return g.matchesTurnLimit(candidate), true
}

func isTurnLimitError(code, message string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "session_turn_limit_exceeded", "conversation_turn_limit_exceeded", "max_turns_exceeded", "maximum_turns_exceeded":
		return true
	}
	flat := strings.Join(strings.Fields(message), " ")
	if flat == "" {
		return false
	}
	lower := strings.ToLower(flat)
	return strings.Contains(lower, "/compact") && strings.Contains(lower, "conversation has reached") && strings.Contains(lower, "model turns")
}

func makeCompactionRequest(raw []byte) ([]byte, json.RawMessage, bool) {
	var body map[string]json.RawMessage
	if decodeUseNumber(raw, &body) != nil || body == nil {
		return nil, nil, false
	}
	for _, key := range []string{"previous_response_id", "conversation", "background"} {
		if hasNonEmptyValue(body[key]) {
			return nil, nil, false
		}
	}
	var model string
	if json.Unmarshal(body["model"], &model) != nil || strings.TrimSpace(model) == "" {
		return nil, nil, false
	}
	var input []json.RawMessage
	if decodeUseNumber(body["input"], &input) != nil || len(input) < 2 || len(input) > maxHistoryItems {
		return nil, nil, false
	}
	if !compactableHistory(input) {
		return nil, nil, false
	}
	var pendingMap map[string]json.RawMessage
	if json.Unmarshal(input[len(input)-1], &pendingMap) != nil {
		return nil, nil, false
	}
	var pendingType, role string
	_ = json.Unmarshal(pendingMap["type"], &pendingType)
	_ = json.Unmarshal(pendingMap["role"], &role)
	if pendingType != "message" || role != "user" || !textOnlyMessage(pendingMap) {
		return nil, nil, false
	}
	prior := input[:len(input)-1]
	if len(prior) == 0 {
		return nil, nil, false
	}
	body["input"], _ = json.Marshal(append(append([]json.RawMessage(nil), prior...), json.RawMessage(`{"type":"compaction_trigger"}`)))
	body["stream"] = json.RawMessage("true")
	encoded, err := json.Marshal(body)
	return encoded, append(json.RawMessage(nil), input[len(input)-1]...), err == nil
}

func makeRetryRequest(original []byte, compactItem, pending json.RawMessage) ([]byte, error) {
	var body map[string]json.RawMessage
	if err := decodeUseNumber(original, &body); err != nil {
		return nil, err
	}
	body["input"], _ = json.Marshal([]json.RawMessage{compactItem, pending})
	return json.Marshal(body)
}

func decodeUseNumber(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func hasNonEmptyValue(raw json.RawMessage) bool {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || bytes.Equal(bytes.TrimSpace(raw), []byte("false")) || bytes.Equal(bytes.TrimSpace(raw), []byte(`""`)) {
		return false
	}
	return true
}

func compactableHistory(input []json.RawMessage) bool {
	calls := make(map[string]string)
	results := make(map[string]struct{})
	for _, raw := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(raw, &item) != nil || item == nil {
			return false
		}
		var typ, role, callID string
		_ = json.Unmarshal(item["type"], &typ)
		_ = json.Unmarshal(item["role"], &role)
		switch typ {
		case "message":
			if role != "system" && role != "developer" && role != "user" && role != "assistant" {
				return false
			}
			if !textOnlyMessage(item) {
				return false
			}
		case "":
			if role == "" || (role != "system" && role != "developer" && role != "user" && role != "assistant") || !textOnlyMessage(item) {
				return false
			}
		case "function_call", "custom_tool_call":
			if json.Unmarshal(item["call_id"], &callID) != nil || strings.TrimSpace(callID) == "" {
				return false
			}
			if _, exists := calls[callID]; exists {
				return false
			}
			calls[callID] = typ
		case "function_call_output", "custom_tool_call_output":
			if json.Unmarshal(item["call_id"], &callID) != nil || strings.TrimSpace(callID) == "" || calls[callID] != strings.TrimSuffix(typ, "_output") {
				return false
			}
			if _, exists := results[callID]; exists {
				return false
			}
			results[callID] = struct{}{}
		default:
			return false
		}
	}
	return len(calls) == len(results)
}

func textOnlyMessage(item map[string]json.RawMessage) bool {
	content := item["content"]
	if len(content) == 0 {
		return false
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return true
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(content, &parts) != nil || len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		var typ string
		if json.Unmarshal(part["type"], &typ) != nil || (typ != "input_text" && typ != "output_text" && typ != "text") {
			return false
		}
		if len(part["text"]) == 0 {
			return false
		}
	}
	return true
}
