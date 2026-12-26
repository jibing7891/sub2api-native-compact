package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Keep offsets so that adding a hint leaves other fields byte-for-byte intact.
type handoffJSONSpan struct{ start, end int }

func handoffMembers(data []byte) (map[string]handoffJSONSpan, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("expected object")
	}
	fields := make(map[string]handoffJSONSpan)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("invalid key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key")
		}
		var raw json.RawMessage
		if err := d.Decode(&raw); err != nil {
			return nil, err
		}
		end := int(d.InputOffset())
		fields[key] = handoffJSONSpan{end - len(raw), end}
	}
	if _, err := d.Token(); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return fields, nil
}
func (s handoffJSONSpan) raw(data []byte) []byte { return data[s.start:s.end] }

// A fixed vocabulary keeps request content, identifiers and keys out of diagnostics.
// Count only the first reason, and only after a confirmed upstream turn limit.
type handoffBlockReason uint8

const (
	noBlock handoffBlockReason = iota

	noSession
	invalidPlan
	idempotentRequest
	turnState
	encodedRequest
	serverReference
	backgroundRequest
	incompleteInput
	incompleteTools
	reasoningUnavailable
	compactionUnavailable
	agentMessage
	additionalTools
	toolDefinition
	toolSearch
	shellCall
	mcpCall
	otherToolCall
	unsupportedItem
	storeFull
	alreadyStarted
	canceledRequest
	localError
)

var handoffBlockDetails = [...]struct{ code, description string }{

	noBlock:               {"new_chat_required", "上游要求新建对话"},
	noSession:             {"missing_session", "缺少稳定的会话标识"},
	invalidPlan:           {"invalid_metadata", "请求或会话信息不完整"},
	idempotentRequest:     {"idempotency", "该请求有防重复执行标记"},
	turnState:             {"turn_state", "本轮依赖原会话的状态"},
	encodedRequest:        {"content_encoding", "无法解析请求编码"},
	serverReference:       {"server_reference", "历史依赖原会话中的服务端记录"},
	backgroundRequest:     {"background", "这是后台任务"},
	incompleteInput:       {"incomplete_input", "输入历史不完整"},
	incompleteTools:       {"incomplete_tools", "工具调用与结果未完整配对"},
	reasoningUnavailable:  {"reasoning_unavailable", "历史中有无法带入新对话的推理记录"},
	compactionUnavailable: {"compaction_unavailable", "历史中的压缩记录不完整"},
	agentMessage:          {"agent_message", "历史中有无法带入新对话的代理间消息"},
	additionalTools:       {"additional_tools", "历史含附加工具声明（additional_tools）"},
	toolDefinition:        {"tool_definition", "历史含独立工具声明"},
	toolSearch:            {"tool_search", "历史含工具搜索记录"},
	shellCall:             {"shell_call", "历史含本地终端调用"},
	mcpCall:               {"mcp_call", "历史含 MCP 工具记录"},
	otherToolCall:         {"tool_call", "历史含通用工具调用"},
	unsupportedItem:       {"unsupported_item", "历史含无法识别的扩展记录"},
	storeFull:             {"store_full", "代理已达到会话容量上限"},
	alreadyStarted:        {"output_started", "本轮已有输出"},
	canceledRequest:       {"request_canceled", "请求已取消"},
	localError:            {"local_error", "代理处理会话信息失败"},
}

func handoffReason(r *http.Request, body []byte) handoffBlockReason {
	if r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
		return idempotentRequest
	}
	if r.Header.Get("x-codex-turn-state") != "" {
		return turnState
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return encodedRequest
	}
	root, err := handoffMembers(body)
	if err != nil {
		return invalidPlan
	}
	for _, key := range []string{"previous_response_id", "conversation", "background"} {
		if span, ok := root[key]; ok && hasNonEmptyValue(span.raw(body)) {
			if key == "background" {
				return backgroundRequest
			}
			return serverReference
		}
	}
	input, ok := root["input"]
	if !ok {
		return incompleteInput
	}
	return handoffInputBlock(input.raw(body))
}

// Tool declarations are self-contained when their definitions are entirely in
// the request. Resource-bound fields are checked only on tool objects. A
// file_id in a JSON Schema property is ordinary schema data and is not a
// provider resource reference.
func handoffToolDeclaration(raw json.RawMessage, depth int) bool {
	if depth > 8 {
		return false
	}
	var tool map[string]json.RawMessage
	if json.Unmarshal(raw, &tool) != nil || tool == nil {
		return false
	}
	var typ string
	if json.Unmarshal(tool["type"], &typ) != nil {
		return false
	}
	for _, key := range []string{"container_id", "file_id", "server_label", "connection_id"} {
		if _, found := tool[key]; found {
			return false
		}
	}
	if typ == "tool_search" {
		var execution string
		if value, exists := tool["execution"]; exists &&
			(json.Unmarshal(value, &execution) != nil || execution != "client") {
			return false
		}
		return true
	}
	var name string
	if json.Unmarshal(tool["name"], &name) != nil || strings.TrimSpace(name) == "" || len(name) > 256 {
		return false
	}
	switch typ {
	case "function", "custom":
		// parameters/format are provider schemas. Do not recursively inspect
		// them for resource-looking property names.
		if parameters, ok := tool["parameters"]; ok {
			var schema map[string]json.RawMessage
			if json.Unmarshal(parameters, &schema) != nil || schema == nil {
				return false
			}
		}
		return true
	case "namespace":
		var nested []json.RawMessage
		if !handoffJSONArray(tool["tools"], &nested) {
			return false
		}
		for _, child := range nested {
			if !handoffToolDeclaration(child, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func handoffAdditionalTools(raw map[string]json.RawMessage) bool {
	var role string
	if value, found := raw["role"]; found {
		if json.Unmarshal(value, &role) != nil || role != "developer" {
			return false
		}
	}
	var tools []json.RawMessage
	if !handoffJSONArray(raw["tools"], &tools) {
		return false
	}
	for _, tool := range tools {
		if !handoffToolDeclaration(tool, 0) {
			return false
		}
	}
	return true
}

func handoffJSONArray(raw json.RawMessage, dst any) bool {
	value := bytes.TrimSpace(raw)
	return len(value) > 0 && value[0] == '[' && json.Unmarshal(value, dst) == nil
}

func handoffAgentMessage(raw map[string]json.RawMessage) bool {
	for _, key := range []string{"file_id", "container_id"} {
		if _, found := raw[key]; found {
			return false
		}
	}
	if content, ok := raw["content"]; ok {
		var text string
		if json.Unmarshal(content, &text) == nil {
			return strings.TrimSpace(text) != ""
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(content, &parts) != nil || len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			for _, key := range []string{"file_id", "container_id"} {
				if _, found := part[key]; found {
					return false
				}
			}
			var typ string
			if json.Unmarshal(part["type"], &typ) != nil {
				return false
			}
			switch typ {
			case "input_text", "output_text", "text":
				var value string
				if json.Unmarshal(part["text"], &value) != nil || value == "" {
					return false
				}
			case "encrypted_content":
				var value string
				if json.Unmarshal(part["encrypted_content"], &value) != nil || value == "" {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	var text string
	return json.Unmarshal(raw["text"], &text) == nil && strings.TrimSpace(text) != ""
}

// Verify complete tool pairs and explicit content, without editing any item.
// Unknown hosted-tool references are left for the client to reconstruct.
func continuationGoalNotice(item map[string]json.RawMessage) bool {
	if len(item) != 5 || continuationTranscriptString(item["type"]) != "function_call_output" ||
		continuationTranscriptString(item["namespace"]) != "agent" || continuationTranscriptString(item["name"]) != "goal_objective" {
		return false
	}
	id, ok := continuationString(item["id"])
	return ok && strings.HasPrefix(id, "fco_") && len(id) > 4 && strings.TrimSpace(continuationTranscriptString(item["output"])) != ""
}

func handoffInputBlock(raw []byte) handoffBlockReason {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == "" {
			return incompleteInput
		}
		return noBlock
	}
	var input []json.RawMessage
	if json.Unmarshal(raw, &input) != nil || len(input) == 0 || len(input) > maxHistoryItems {
		return incompleteInput
	}
	calls := map[string]string{}
	results := map[string]bool{}
	for _, rawItem := range input {
		var item map[string]json.RawMessage
		if json.Unmarshal(rawItem, &item) != nil || item == nil {
			return incompleteInput
		}
		var typ, role, call string
		_ = json.Unmarshal(item["type"], &typ)
		_ = json.Unmarshal(item["role"], &role)
		_ = json.Unmarshal(item["call_id"], &call)
		switch typ {
		case "", "message":
			if role != "user" && role != "assistant" && role != "system" && role != "developer" {
				return incompleteInput
			}
			if !hasNonEmptyValue(item["content"]) {
				return incompleteInput
			}
		case "function_call", "custom_tool_call":
			if call == "" || calls[call] != "" {
				return incompleteTools
			}
			calls[call] = typ
		case "function_call_output", "custom_tool_call_output":
			if call == "" && continuationGoalNotice(item) {
				if _, err := handoffMembers(rawItem); err != nil {
					return incompleteTools
				}
				continue
			}
			if call == "" || calls[call] != strings.TrimSuffix(typ, "_output") || results[call] {
				return incompleteTools
			}
			results[call] = true
		case "reasoning":
			var encrypted string
			encryptedRaw, hasEncrypted := item["encrypted_content"]
			encryptedOK := json.Unmarshal(encryptedRaw, &encrypted) == nil
			var summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			summaryRaw, hasSummary := item["summary"]
			summaryOK := handoffJSONArray(summaryRaw, &summary)
			if hasEncrypted && !encryptedOK && !bytes.Equal(bytes.TrimSpace(encryptedRaw), []byte("null")) {
				return reasoningUnavailable
			}
			if strings.TrimSpace(encrypted) != "" {
				if !encryptedOK {
					return reasoningUnavailable
				}
				continue
			}
			if hasSummary && summaryOK && len(summary) == 0 && (!hasEncrypted || bytes.Equal(bytes.TrimSpace(encryptedRaw), []byte("null"))) {
				var id string
				if json.Unmarshal(item["id"], &id) == nil && strings.TrimSpace(id) != "" {
					continue
				}
			}
			if !hasSummary || !summaryOK || len(summary) == 0 {
				return reasoningUnavailable
			}
			for _, part := range summary {
				if part.Type != "summary_text" || strings.TrimSpace(part.Text) == "" {
					return reasoningUnavailable
				}
			}
		case "compaction", "compaction_summary":
			var encrypted string
			_ = json.Unmarshal(item["encrypted_content"], &encrypted)
			if strings.TrimSpace(encrypted) == "" {
				return compactionUnavailable
			}
		case "agent_message":
			if !handoffAgentMessage(item) {
				return agentMessage
			}
		case "item_reference":
			return serverReference
		// Codex can send tool definitions as input items. These categories
		// describe what's present without treating it as a user message or
		// assuming that tool state can be carried to a different conversation.
		case "additional_tools":
			if !handoffAdditionalTools(item) {
				return additionalTools
			}
		case "function", "custom", "namespace", "tool_search":
			if !handoffToolDeclaration(rawItem, 0) {
				return toolDefinition
			}
		case "tool_search_call", "tool_search_output":
			return toolSearch
		case "local_shell_call":
			return shellCall
		case "mcp_tool_call", "mcp_tool_call_output":
			return mcpCall
		case "tool_call":
			return otherToolCall
		default:
			return unsupportedItem
		}
	}
	if len(calls) != len(results) {
		return incompleteTools
	}
	return noBlock
}

// Only annotate the specific JSON 400 seen in Codex. Keep the provider's
// original message, code, type and all other fields. SSE stays byte-for-byte.
func handoffMessage(raw []byte, description string) ([]byte, bool) {
	root, err := handoffMembers(raw)
	if err != nil {
		return raw, false
	}
	obj, ok := root["error"]
	if !ok {
		return raw, false
	}
	fields, err := handoffMembers(obj.raw(raw))
	if err != nil {
		return raw, false
	}
	span, ok := fields["message"]
	if !ok {
		return raw, false
	}
	span.start += obj.start
	span.end += obj.start
	var original string
	if json.Unmarshal(span.raw(raw), &original) != nil || !handoffNewChatDirective(original) {
		return raw, false
	}
	hint := "【本地代理】" + description + "，未重发。请在同一项目按 Ctrl+N 新建对话，核对任务后再发送。"
	encoded, _ := json.Marshal(original + "\n" + hint)
	out := make([]byte, 0, len(raw)+len(encoded))
	out = append(out, raw[:span.start]...)
	out = append(out, encoded...)
	return append(out, raw[span.end:]...), true
}

func (g *gateway) writeHandoffBlocked(w http.ResponseWriter, first upstreamResponse, reason handoffBlockReason) {
	g.counters.blocked.Add(1)
	g.counters.blockReasons[reason].Add(1)
	if first.status == http.StatusBadRequest && !first.streamed {
		if body, changed := handoffMessage(first.body, handoffBlockDetails[reason].description); changed {
			first.body = body
			first.headers.Del("Etag")
			first.headers.Del("Content-MD5")
			first.headers.Del("Digest")
			first.headers.Del("Content-Digest")
		}
	}
	writeUpstream(w, first.status, first.headers, first.body)
}
