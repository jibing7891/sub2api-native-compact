package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Only IDs and digests are kept. Request bodies, keys and responses never enter
// this store. Active requests pin entries so eviction cannot race with rotation.
type continuationSessionStore struct {
	mu       sync.Mutex
	entries  map[[32]byte]*continuationSession
	capacity int
	ttl      time.Duration
	now      func() time.Time
}
type continuationSession struct {
	mu         sync.Mutex
	current    string
	transcript bool
	refs       int
	used       time.Time
}

func newContinuationSessionStore() *continuationSessionStore {
	return &continuationSessionStore{entries: make(map[[32]byte]*continuationSession), capacity: 2048, ttl: 24 * time.Hour, now: time.Now}
}
func (s *continuationSessionStore) acquire(key [32]byte) (*continuationSession, func()) {
	s.mu.Lock()
	now := s.now()
	for k, e := range s.entries {
		if e.refs == 0 && now.Sub(e.used) > s.ttl {
			delete(s.entries, k)
		}
	}
	e := s.entries[key]
	if e == nil && len(s.entries) < s.capacity {
		e = &continuationSession{used: now}
		s.entries[key] = e
	}
	if e == nil {
		s.mu.Unlock()
		return nil, func() {}
	}
	e.refs++
	s.mu.Unlock()
	return e, func() {
		s.mu.Lock()
		e.refs--
		e.used = s.now()
		e.mu.Lock()
		unrotated := e.current == "" && !e.transcript
		e.mu.Unlock()
		if e.refs == 0 && unrotated {
			delete(s.entries, key)
		}
		s.mu.Unlock()
	}
}
func (e *continuationSession) snapshot() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.current
}

func (e *continuationSession) hasTranscript() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.transcript
}

func (e *continuationSession) useTranscript() {
	e.mu.Lock()
	e.transcript = true
	e.mu.Unlock()
}
func (e *continuationSession) rotate(observed string) (id string, changed bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.current != observed {
		return e.current, false, nil
	}
	var raw [16]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return "", false, err
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	text := hex.EncodeToString(raw[:])
	e.current = text[:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:]
	return e.current, true, nil
}

var continuationSessionHeaders = []string{"session_id", "session-id", "conversation_id", "conversation-id", "thread-id", "thread_id", "x-codex-session-id", "x-session-id"}
var continuationMetadataFields = []string{"session_id", "thread_id", "conversation_id", "session-id", "thread-id", "conversation-id"}

// These offsets let us change identity scalars without reserializing input,
// tools, large numbers, encrypted content, or the rest of the request.
type continuationReplacement struct {
	span  handoffJSONSpan
	value []byte
}

func continuationSplice(raw []byte, replacements []continuationReplacement) []byte {
	if len(replacements) == 0 {
		return raw
	}
	sort.Slice(replacements, func(i, j int) bool { return replacements[i].span.start < replacements[j].span.start })
	var out bytes.Buffer
	pos := 0
	for _, r := range replacements {
		out.Write(raw[pos:r.span.start])
		out.Write(r.value)
		pos = r.span.end
	}
	out.Write(raw[pos:])
	return out.Bytes()
}
func continuationString(raw []byte) (string, bool) {
	var s string
	ok := json.Unmarshal(raw, &s) == nil && s != "" && len(s) <= 512 && strings.TrimSpace(s) == s
	return s, ok
}
func continuationMetadata(raw []byte, id string) ([]byte, []string, error) {
	fields, err := handoffMembers(raw)
	if err != nil {
		return nil, nil, err
	}
	var ids []string
	var edits []continuationReplacement
	for _, key := range continuationMetadataFields {
		if span, ok := fields[key]; ok {
			old, ok := continuationString(span.raw(raw))
			if !ok {
				return nil, nil, fmt.Errorf("invalid identity")
			}
			ids = append(ids, old)
			if id != "" {
				encoded, _ := json.Marshal(id)
				edits = append(edits, continuationReplacement{span, encoded})
			}
		}
	}
	if span, ok := fields["x-codex-turn-metadata"]; ok {
		var embedded string
		if json.Unmarshal(span.raw(raw), &embedded) != nil {
			return nil, nil, fmt.Errorf("invalid embedded metadata")
		}
		encoded, embeddedIDs, err := continuationMetadata([]byte(embedded), id)
		if err != nil {
			return nil, nil, err
		}
		ids = append(ids, embeddedIDs...)
		if id != "" && len(embeddedIDs) > 0 {
			text, _ := json.Marshal(string(encoded))
			edits = append(edits, continuationReplacement{span, text})
		}
	}
	return continuationSplice(raw, edits), ids, nil
}

type continuationRequest struct {
	root map[string]handoffJSONSpan
	ids  []string
	key  [32]byte
}

var errNoSession = errors.New("no stable session")

func continuationReplayBlock(r *http.Request, body []byte, p *continuationRequest) handoffBlockReason {
	if r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
		return idempotentRequest
	}
	if r.Header.Get("x-codex-turn-state") != "" {
		return turnState
	}
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return encodedRequest
	}
	for _, key := range []string{"previous_response_id", "conversation", "background"} {
		if span, ok := p.root[key]; ok && hasNonEmptyValue(span.raw(body)) {
			if key == "background" {
				return backgroundRequest
			}
			return serverReference
		}
	}
	input, ok := p.root["input"]
	if !ok {
		return incompleteInput
	}
	return handoffInputBlock(input.raw(body))
}

func continuationPlan(r *http.Request, body []byte, upstream string) (*continuationRequest, error) {
	p, err := continuationIdentityPlan(r, body, upstream)
	if err != nil {
		return nil, err
	}
	if continuationReplayBlock(r, body, p) != noBlock {
		return nil, fmt.Errorf("request cannot be replayed")
	}
	return p, nil
}

func continuationIdentityPlan(r *http.Request, body []byte, upstream string) (*continuationRequest, error) {
	fields, err := handoffMembers(body)
	if err != nil {
		return nil, err
	}
	modelSpan, ok := fields["model"]
	if !ok {
		return nil, fmt.Errorf("no model")
	}
	model, ok := continuationString(modelSpan.raw(body))
	if !ok {
		return nil, fmt.Errorf("invalid model")
	}
	p := &continuationRequest{root: fields}
	var identities [][]string
	for _, key := range continuationSessionHeaders {
		values := r.Header.Values(key)
		if len(values) > 1 {
			return nil, fmt.Errorf("ambiguous session header")
		}
		if len(values) == 1 {
			raw, _ := json.Marshal(values[0])
			id, ok := continuationString(raw)
			if !ok {
				return nil, fmt.Errorf("invalid session header")
			}
			p.ids = append(p.ids, id)
			identities = append(identities, []string{"header:" + key, id})
		}
	}
	if raw := r.Header.Get("x-codex-turn-metadata"); raw != "" {
		_, ids, err := continuationMetadata([]byte(raw), "")
		if err != nil {
			return nil, err
		}
		p.ids = append(p.ids, ids...)
		if len(ids) > 0 {
			identities = append(identities, append([]string{"header:x-codex-turn-metadata"}, ids...))
		}
	}
	if span, ok := fields["client_metadata"]; ok {
		_, ids, err := continuationMetadata(span.raw(body), "")
		if err != nil {
			return nil, err
		}
		p.ids = append(p.ids, ids...)
		if len(ids) > 0 {
			identities = append(identities, append([]string{"body:client_metadata"}, ids...))
		}
	}
	if len(p.ids) == 0 {
		return nil, errNoSession
	}
	scope := []any{upstream, model, identities}
	for _, key := range []string{"Authorization", "api-key", "x-api-key", "OpenAI-Organization", "OpenAI-Project"} {
		scope = append(scope, []any{key, r.Header.Values(key)})
	}
	// JSON framing prevents delimiter ambiguity without storing credentials.
	encoded, _ := json.Marshal(scope)
	p.key = sha256.Sum256(encoded)
	return p, nil
}
func (p *continuationRequest) rewrite(r *http.Request, body []byte, id string) (*http.Request, []byte, error) {
	if id == "" {
		return r, body, nil
	}
	next := r.Clone(r.Context())
	next.Header = r.Header.Clone()
	for _, key := range continuationSessionHeaders {
		if len(r.Header.Values(key)) > 0 {
			next.Header.Set(key, id)
		}
	}
	if raw := r.Header.Get("x-codex-turn-metadata"); raw != "" {
		encoded, _, err := continuationMetadata([]byte(raw), id)
		if err != nil {
			return nil, nil, err
		}
		next.Header.Set("x-codex-turn-metadata", string(encoded))
	}
	var edits []continuationReplacement
	if span, ok := p.root["client_metadata"]; ok {
		encoded, _, err := continuationMetadata(span.raw(body), id)
		if err != nil {
			return nil, nil, err
		}
		edits = append(edits, continuationReplacement{span, encoded})
	}
	if span, ok := p.root["prompt_cache_key"]; ok {
		old, valid := continuationString(span.raw(body))
		for _, original := range p.ids {
			if valid && old == original {
				encoded, _ := json.Marshal(id)
				edits = append(edits, continuationReplacement{span, encoded})
				break
			}
		}
	}
	return next, continuationSplice(body, edits), nil
}

func continuationResponseComplete(result upstreamResponse) bool {
	if result.status < 200 || result.status >= 300 {
		return false
	}
	if result.streamed {
		return result.completed
	}
	var body struct {
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(result.body, &body) != nil {
		return false
	}
	return body.Status == "completed" && !hasResponseError(body.Error)
}

// Count blocked continuation attempts using the shared fixed diagnostic vocabulary.
func (g *gateway) writeContinuationBlocked(w http.ResponseWriter, first upstreamResponse, reason handoffBlockReason) {
	g.counters.sessionBlocked.Add(1)
	g.writeHandoffBlocked(w, first, reason)
}

func (g *gateway) serveContinuationResponses(w http.ResponseWriter, r *http.Request, original []byte) {
	plan, planErr := continuationIdentityPlan(r, original, g.upstream.String())
	block := invalidPlan
	if errors.Is(planErr, errNoSession) {
		block = noSession
	}
	var entry *continuationSession
	release := func() {}
	observed := ""
	outbound := r
	body := original
	if planErr == nil {
		block = continuationReplayBlock(r, original, plan)
		entry, release = g.continuationSessions.acquire(plan.key)
		if entry == nil {
			block = storeFull
		} else {
			observed = entry.snapshot()
			var err error
			outbound, body, err = plan.rewrite(r, original, observed)
			if err != nil {
				outbound = r
				body = original
				block = localError
			}
		}
	}
	defer release()
	if entry != nil && entry.hasTranscript() && block == noBlock {
		next, changed, err := continuationTranscript(body, true)
		if err != nil {
			block = localError
		} else if changed {
			body = next
			g.counters.historyReplays.Add(1)
		}
	}
	first, err := g.roundTripResponses(r.Context(), outbound, body, w)
	if err != nil {
		if !first.committed {
			writeJSONError(w, http.StatusBadGateway, "upstream_transport_error", "Could not read the provider response.")
		}
		return
	}
	if first.committed {
		return
	}
	limit, beforeOutput := g.findTurnLimit(first.body, first.headers.Get("Content-Type"), first.status)
	if !limit {
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	g.counters.turnErrors.Add(1)
	if !beforeOutput {
		block = alreadyStarted
	} else if r.Context().Err() != nil {
		block = canceledRequest
	}
	if block != noBlock {
		g.writeContinuationBlocked(w, first, block)
		return
	}
	retryBody, encoded, err := continuationTranscript(body, true)
	if err != nil {
		g.writeContinuationBlocked(w, first, localError)
		return
	}
	if encoded {
		// An upstream can count turns carried in input. Keep the client's identity
		// and recover using every explicit historical item as original data.
		entry.useTranscript()
		body = retryBody
		g.counters.historyReplays.Add(1)
	} else {
		id, changed, err := entry.rotate(observed)
		if err != nil {
			g.writeContinuationBlocked(w, first, localError)
			return
		}
		if changed {
			g.counters.sessionRotations.Add(1)
		}
		outbound, body, err = plan.rewrite(r, original, id)
		if err != nil {
			g.writeContinuationBlocked(w, first, localError)
			return
		}
		if entry.hasTranscript() {
			next, changed, err := continuationTranscript(body, true)
			if err != nil {
				g.writeContinuationBlocked(w, first, localError)
				return
			}
			if changed {
				body = next
				g.counters.historyReplays.Add(1)
			}
		}
	}
	g.counters.sessionAttempts.Add(1)
	// Publish mapping before sending. A lost response cannot prove that the
	// upstream did not accept this request, so failures never roll it back.
	retry, err := g.roundTripResponses(r.Context(), outbound, body, w)
	complete := continuationResponseComplete(retry)
	if complete {
		g.counters.sessionSuccess.Add(1)
		g.counters.retrySuccess.Add(1)
	} else {
		g.counters.sessionFailure.Add(1)
		g.counters.retryFailure.Add(1)
	}
	if retry.committed {
		return
	}
	if err != nil {
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	if repeated, _ := g.findTurnLimit(retry.body, retry.headers.Get("Content-Type"), retry.status); repeated {
		writeUpstream(w, first.status, first.headers, first.body)
		return
	}
	writeUpstream(w, retry.status, retry.headers, retry.body)
}
