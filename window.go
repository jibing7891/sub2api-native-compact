package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// Sizes are local estimates, never the provider's token accounting. Budget
// visible UTF-8 history separately from opaque reasoning and media. The latter
// can be several megabytes even for short conversations.
const continuationWindowTrigger = 180000

func (g *gateway) continuationWindowEligible(r *http.Request, body []byte, p *continuationRequest) bool {
	if g.contextModel == "" || continuationTranscriptString(p.root["model"].raw(body)) != g.contextModel {
		return false
	}
	for _, name := range []string{"store", "context_management", "previous_response_id", "conversation", "background"} {
		if hasNonEmptyValue(p.root[name].raw(body)) {
			return false
		}
	}
	// An unrecognized compaction must not turn into an ordinary model turn.
	const key = "x-codex-turn-metadata"
	meta := r.Header.Values(key)
	if len(meta) > 1 {
		return false
	}
	if raw := p.root["client_metadata"].raw(body); len(raw) > 0 {
		fields, err := handoffMembers(raw)
		if err != nil {
			return false
		}
		if span, ok := fields[key]; ok {
			var embedded string
			if json.Unmarshal(span.raw(raw), &embedded) != nil {
				return false
			}
			meta = append(meta, embedded)
		}
	}
	for _, raw := range meta {
		fields, err := handoffMembers([]byte(raw))
		if err != nil || hasNonEmptyValue(fields["compaction"].raw([]byte(raw))) {
			return false
		}
		if span, ok := fields["request_kind"]; ok && continuationTranscriptString(span.raw([]byte(raw))) != "turn" {
			return false
		}
	}
	return true
}

type continuationWindowItem struct {
	Type, Role, Name string
	Content, Output  json.RawMessage
	CallID           string `json:"call_id"`
	keep             bool
	cost             int
}

func continuationTextCost(raw []byte) int {
	// Roughly three ASCII bytes or two non-ASCII bytes per token.
	weight := 0
	for _, c := range raw {
		if c < 128 {
			weight += 2
		} else {
			weight += 3
		}
	}
	return weight/6 + 6
}

// Always rebuild from the client's explicit history, never from the reversible
// turn-count transcript. Keep protected records and the current task verbatim.
// Only complete older interactions may be replaced with a labeled excerpt.
func continuationReduceWindow(body []byte, p *continuationRequest, force bool) ([]byte, bool) {
	span := p.root["input"]
	raw := span.raw(body)
	if !force && len(body) < continuationWindowTrigger {
		return body, false
	}
	var input []json.RawMessage
	if !handoffJSONArray(raw, &input) || len(input) < 3 || len(input) > maxHistoryItems {
		return body, false
	}
	items := make([]continuationWindowItem, len(input))
	calls := make(map[string]int)
	latestUser, latestTool, latestModel := -1, -1, -1
	total := continuationTextCost(body[:span.start]) + continuationTextCost(body[span.end:])
	for i, record := range input {
		m := &items[i]
		if !continuationCanonicalItem(record) || json.Unmarshal(record, m) != nil || continuationTranscriptEncoded(m.Content) {
			return body, false
		}
		m.cost = continuationTextCost(record)
		switch m.Type {
		case "message", "":
			switch m.Role {
			case "user":
				latestUser = i
				if !continuationTranscriptText(m.Content, false) {
					m.keep = true
				}
			case "assistant":
				latestModel = i
				if !continuationTranscriptText(m.Content, true) {
					m.keep = true
				}
			default:
				m.keep = true
			}
			if m.keep && !continuationTranscriptText(m.Content, true) {
				m.cost = continuationTextCost([]byte(continuationVisibleText(m.Content))) + 1024
			}
		case "reasoning":
			// Old opaque items are never quoted. Reserve a bounded estimate
			// instead of counting their base64 bytes as ordinary prompt text.
			m.cost = min(m.cost, 512)
		case "function_call", "custom_tool_call":
			if m.CallID == "" || strings.TrimSpace(m.Name) == "" {
				return body, false
			}
			calls[m.CallID] = i
			latestModel = i
		case "function_call_output", "custom_tool_call_output":
			if m.CallID == "" {
				m.keep = true
				break
			}
			call, found := calls[m.CallID]
			if !found || len(m.Output) == 0 {
				return body, false
			}
			latestTool = i
			if !continuationTranscriptText(m.Output, false) {
				m.keep, items[call].keep = true, true
				m.cost = continuationTextCost([]byte(continuationVisibleText(m.Output))) + 1024
			}
		case "agent_message":
			m.keep = true
			if len(m.Content) > 0 && !continuationTranscriptText(m.Content, false) {
				m.cost = continuationTextCost([]byte(continuationVisibleText(m.Content))) + 512
			}
		case "compaction", "compaction_summary", "item_reference":
			return body, false
		default:
			m.keep = true
		}
		total += m.cost
	}
	if latestUser < 0 || latestModel < 0 || (!force && total < continuationWindowTrigger) {
		return body, false
	}
	if strings.HasPrefix(continuationVisibleText(items[latestUser].Content), "You are performing a CONTEXT CHECKPOINT COMPACTION.") {
		return body, false
	}

	// A long-running single user task may span hundreds of tools. Pin that
	// user record independently of the suffix. Never split outstanding calls,
	// including out-of-order parallel results or their preceding reasoning.
	items[latestUser].keep = true
	limit, blocks := 90000, continuationCheckpointRecent
	if force {
		limit, blocks = 24000, 8
	}
	fixed := 0
	for _, m := range items {
		if m.keep {
			fixed += m.cost
		}
	}
	limit = min(limit, max(0, continuationWindowTrigger-fixed-24000))
	cut, used := len(items), 0
	pending := 0
	for i := len(items) - 1; i >= 0; i-- {
		m := items[i]
		if m.CallID != "" {
			switch m.Type {
			case "function_call_output", "custom_tool_call_output":
				pending++
			case "function_call", "custom_tool_call":
				pending--
			}
		}
		if !m.keep {
			used += m.cost
		}
		if m.Type == "function_call" || m.Type == "custom_tool_call" || m.Role == "assistant" {
			blocks--
		}
		if pending == 0 && (m.Type == "message" || m.Type == "" || m.Type == "reasoning" || m.Type == "function_call" || m.Type == "custom_tool_call") {
			// When an older oversized record is reached, leave it outside
			// the live suffix. The latest tool exchange is always mandatory.
			if (used > limit || blocks < 0) && cut <= max(latestTool, latestUser) {
				break
			}
			cut = i
		}
	}
	if cut == 0 || cut == len(items) {
		// Confirmed overflows can occur below the local estimate. Keep at
		// least the current task or the entire final tool batch.
		if !force {
			return body, false
		}
		cut = max(latestUser, latestTool)
	}
	// Rewind over all calls crossing the frontier and adjacent reasoning.
	// The caller already validated the complete request with continuationReplayBlock.
	outstanding := 0
	safe := 0
	for i := 0; i < cut; i++ {
		m := items[i]
		if m.CallID != "" {
			switch m.Type {
			case "function_call", "custom_tool_call":
				outstanding++
			case "function_call_output", "custom_tool_call_output":
				outstanding--
			}
		}
		if outstanding == 0 && m.Type != "reasoning" {
			safe = i + 1
		}
	}
	cut = safe
	if cut < 1 {
		return body, false
	}
	prefix := make([]json.RawMessage, 0, cut)
	for i, m := range items[:cut] {
		if !m.keep {
			prefix = append(prefix, input[i])
		}
	}
	if len(prefix) == 0 {
		return body, false
	}
	summary := continuationHistoryExcerpt(prefix, true)
	if summary == "" {
		return body, false
	}
	text, err := json.Marshal(summary)
	if err != nil {
		return body, false
	}
	var next bytes.Buffer
	next.WriteByte('[')
	appendItem := func(raw []byte) {
		if next.Len() > 1 {
			next.WriteByte(',')
		}
		next.Write(raw)
	}
	for i, m := range items[:cut] {
		if m.keep {
			appendItem(input[i])
		}
	}
	// Keep the assistant provenance of the summary. Untrusted excerpts must
	// never become developer instructions or a new user task.
	message := append([]byte(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":`), text...)
	message = append(message, `}]}`...)
	appendItem(message)
	for _, record := range input[cut:] {
		appendItem(record)
	}
	next.WriteByte(']')
	if next.Len() >= len(raw) || handoffInputBlock(next.Bytes()) != noBlock {
		return body, false
	}
	return continuationSplice(body, []continuationReplacement{{span, next.Bytes()}}), true
}
