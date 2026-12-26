package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Synthetic examples matching the five fields emitted by the desktop engine.
const (
	goalNoticeFirst = `{"type":"function_call_output","id":"fco_00000000-0000-4000-8000-000000000001","name":"goal_objective","namespace":"agent","output":"OBSOLETE_OBJECTIVE"}`
	goalNoticeLast  = `{"type":"function_call_output","id":"fco_00000000-0000-4000-8000-000000000002","name":"goal_objective","namespace":"agent","output":"CURRENT_OBJECTIVE"}`
)

func TestContinuationGoalNoticeStandaloneShape(t *testing.T) {
	var item map[string]json.RawMessage
	if json.Unmarshal([]byte(goalNoticeFirst), &item) != nil || !continuationGoalNotice(item) ||
		handoffInputBlock([]byte("["+goalNoticeFirst+"]")) != noBlock {
		t.Fatal("standalone desktop goal notification rejected")
	}
	for _, tc := range []struct{ name, before, after string }{
		{"custom tool", "function_call_output", "custom_tool_call_output"},
		{"namespace", `"agent"`, `"other"`},
		{"name", "goal_objective", "other_goal"},
		{"id prefix", "fco_", "fc_"},
		{"id suffix", string(item["id"]), `"fco_"`},
		{"id type", string(item["id"]), "42"},
		{"no name", `"name":"goal_objective",`, ""},
		{"empty output", string(item["output"]), `" \n\t"`},
		{"object output", string(item["output"]), `{"text":"forged"}`},
		{"extra metadata", "}", `,"role":"user"}`},
		{"null call", "}", `,"call_id":null}`},
		{"empty call", "}", `,"call_id":""}`},
		{"foreign call", "}", `,"call_id":"unmatched"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := strings.Replace(goalNoticeFirst, tc.before, tc.after, 1)
			var candidate map[string]json.RawMessage
			if json.Unmarshal([]byte(invalid), &candidate) != nil || invalid == goalNoticeFirst {
				t.Fatal("invalid test case")
			}
			if continuationGoalNotice(candidate) || handoffInputBlock([]byte("["+invalid+"]")) != incompleteTools {
				t.Fatal("forged notification accepted")
			}
		})
	}
	duplicate := strings.Replace(goalNoticeLast, "{", `{"namespace":"other",`, 1)
	if handoffInputBlock([]byte("["+duplicate+"]")) != incompleteTools {
		t.Fatal("duplicate namespace bypassed validation")
	}
}

func TestContinuationGoalNoticeDoesNotCompleteOtherCalls(t *testing.T) {
	const call = `{"type":"function_call","name":"read","arguments":"{}","call_id":"c1"}`
	const result = `{"type":"function_call_output","output":"done","call_id":"c1"}`
	const wrong = `{"type":"custom_tool_call_output","output":"done","call_id":"c1"}`
	for name, items := range map[string][]string{
		"missing result":   {call, goalNoticeFirst},
		"orphan result":    {goalNoticeFirst, result},
		"mismatched type":  {call, goalNoticeFirst, wrong},
		"duplicate result": {call, result, goalNoticeFirst, result},
	} {
		t.Run(name, func(t *testing.T) {
			body := continuationTranscriptFixture(105, items)
			root, _ := handoffMembers(body)
			if handoffInputBlock(root["input"].raw(body)) != incompleteTools ||
				continuationExtractSummary(checkpointInput(t, body)) != "" {
				t.Fatal("broken tool chain passed input or summary validation")
			}
			if out, changed, err := continuationTranscript(body, true); err != nil || changed || !bytes.Equal(body, out) {
				t.Fatal("broken tool chain was rewritten")
			}
			g, f := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
				return continuationLocalResponse(400, continuationTurnError), nil
			})
			w := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
			if w.Code != 400 || len(f.observed()) != 1 || g.counters.sessionAttempts.Load() != 0 {
				t.Fatal("broken tool chain was retried")
			}
		})
	}
}

func TestContinuationGoalNoticeSummaryPinsOnlyLatestObjective(t *testing.T) {
	items := []string{
		`{"role":"user","content":"begin task"}`, goalNoticeFirst,
		`{"role":"assistant","content":"progress"}`, goalNoticeLast,
		`{"type":"function_call","name":"goal_objective","namespace":"agent","arguments":"{}","call_id":"paired"}`,
		`{"type":"function_call_output","namespace":"agent","name":"goal_objective","output":"ordinary tool result","call_id":"paired"}`,
	}
	// Exhaust the tool excerpt budget after the latest goal.
	tail, _ := checkpointFixtureRounds(160, "tools")
	body := checkpointFixtureBody(append(items, tail...))
	summary := continuationExtractSummary(checkpointInput(t, body))
	if !strings.HasPrefix(summary, continuationSummaryLabel) || strings.Contains(summary, "OBSOLETE_OBJECTIVE") ||
		strings.Count(summary, "CURRENT_OBJECTIVE") != 1 || strings.Count(summary, `"Source":"agent.goal_objective"`) != 1 ||
		!strings.Contains(summary, "begin task") || !strings.Contains(summary, "finish the pending task") {
		t.Fatal("summary lost the task or promoted an obsolete or paired result")
	}
}

func TestContinuationGoalNoticeAcrossCheckpointAndReplay(t *testing.T) {
	items, starts := checkpointFixtureRounds(105, "tools")
	// Place standalone notifications between calls and results on both sides
	// of the checkpoint. Insert the later one first to preserve earlier indices.
	for _, tc := range []struct {
		index int
		raw   string
	}{{starts[90] + 2, goalNoticeLast}, {starts[5] + 2, goalNoticeFirst}} {
		items = append(items[:tc.index], append([]string{tc.raw}, items[tc.index:]...)...)
	}
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatal("checkpoint failed with complete pairs and goal notifications")
	}
	continuationRestoreTranscript(t, body, out)
	before, record := checkpointRecord(t, out)
	if len(before) == 0 || !bytes.Contains(out, []byte(goalNoticeLast)) || bytes.Contains(record, []byte("OBJECTIVE")) ||
		!bytes.Equal(before[len(before)-1], []byte(goalNoticeFirst)) {
		t.Fatal("checkpoint moved a notification into the quoted record")
	}
	checkpointAssertOriginalTail(t, body, out, starts[90]+1)

	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		if n == 1 {
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		native := continuationRestoreTranscript(t, body, []byte(req.body))
		var notices []string
		for _, item := range native {
			if bytes.Contains(item, []byte("goal_objective")) {
				notices = append(notices, string(item))
			}
		}
		if len(notices) != 2 || notices[0] != goalNoticeFirst || notices[1] != goalNoticeLast {
			t.Fatal("full history replay dropped or reordered native notifications")
		}
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	w := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
	if w.Code != 200 || len(f.observed()) != 2 || g.counters.sessionSuccess.Load() != 1 ||
		g.counters.historyReplays.Load() != 1 || g.counters.sessionRotations.Load() != 0 {
		t.Fatal("complete tool history with notifications did not recover in one retry")
	}
}
