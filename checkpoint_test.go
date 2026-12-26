package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func checkpointFixtureBody(items []string) []byte {
	return []byte("{\n \"model\":\"fixture-model\",\"sentinel\":90071992547409931234567890,\"input\":[" +
		strings.Join(items, ",\n") +
		"],\"tools\":[{\"type\":\"function\",\"name\":\"lookup\",\"parameters\":{\"type\":\"object\"}}],\"client_metadata\":{\"session_id\":\"fixture-session\"}\n}")
}

// Each fixture round is one actual model reply block. Reasoning and the tool
// call or answer are contiguous, followed by its already-completed tool result.
func checkpointFixtureRounds(n int, mode string) ([]string, []int) {
	items := []string{
		`{"role":"system","content":"preserve the task rules"}`,
		`{"role":"developer","content":"keep the current user's requested behavior"}`,
		`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`,
	}
	var starts []int
	for i := 0; i < n; i++ {
		items = append(items, fmt.Sprintf(`{"role":"user","id":"u_%d","content":"task %d"}`, i, i))
		starts = append(starts, len(items))
		items = append(items, fmt.Sprintf(`{"type":"reasoning","id":"r_%d","summary":[],"encrypted_content":null}`, i))
		switch mode {
		case "tools":
			if i%2 == 0 {
				items = append(items,
					fmt.Sprintf(`{"type":"function_call","call_id":"c_%d","name":"lookup","arguments":"{\"n\":%d}"}`, i, i),
					fmt.Sprintf(`{"type":"function_call_output","call_id":"c_%d","output":"completed %d"}`, i, i))
			} else {
				items = append(items,
					fmt.Sprintf(`{"type":"custom_tool_call","call_id":"c_%d","name":"edit","input":"original %d"}`, i, i),
					fmt.Sprintf(`{"type":"custom_tool_call_output","call_id":"c_%d","output":"completed %d"}`, i, i))
			}
		case "reasoning":
			// A reasoning-only reply is still a reply block.
		default:
			items = append(items, fmt.Sprintf(`{"role":"assistant","id":"a_%d","content":[{"type":"output_text","text":"answer %d"}]}`, i, i))
		}
	}
	items = append(items,
		`{"role":"user","id":"latest","content":[{"type":"input_text","text":"finish the pending task"}]}`,
		`{"role":"developer","content":"this current instruction follows the newest user task"}`)
	return items, starts
}

func checkpointInput(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var request struct{ Input []json.RawMessage }
	if json.Unmarshal(body, &request) != nil || len(request.Input) == 0 {
		t.Fatal("invalid checkpoint fixture input")
	}
	return request.Input
}

func checkpointRecord(t *testing.T, body []byte) ([]json.RawMessage, json.RawMessage) {
	t.Helper()
	items := checkpointInput(t, body)
	for i, raw := range items {
		var item struct {
			Role    string
			Content []struct{ Type, Text string }
		}
		if json.Unmarshal(raw, &item) != nil || len(item.Content) != 1 {
			continue
		}
		if item.Role == "user" && item.Content[0].Type == "input_text" &&
			strings.HasPrefix(item.Content[0].Text, continuationTranscriptIntro) {
			return items[:i], raw
		}
	}
	t.Fatal("checkpoint record missing")
	return nil, nil
}

func checkpointAssertOriginalTail(t *testing.T, original, changed []byte, first int) {
	t.Helper()
	from, to := checkpointInput(t, original), checkpointInput(t, changed)
	tail := from[first:]
	if len(to) < len(tail) {
		t.Fatal("recent native input was removed")
	}
	for i, raw := range tail {
		if !bytes.Equal(raw, to[len(to)-len(tail)+i]) {
			t.Fatalf("recent item %d was converted, moved, or edited", i)
		}
	}
}

func TestContinuationCheckpointKeepsRecentCompleteReplies(t *testing.T) {
	for _, mode := range []string{"messages", "tools"} {
		for _, tc := range []struct{ total, firstKept int }{
			{80, 50}, {81, 50}, {105, 50}, {129, 50}, {130, 100}, {180, 150},
		} {
			t.Run(mode+"/"+strconv.Itoa(tc.total), func(t *testing.T) {
				items, starts := checkpointFixtureRounds(tc.total, mode)
				original := checkpointFixtureBody(items)
				out, changed, err := continuationCheckpoint(original)
				if err != nil || !changed {
					t.Fatalf("long conversation did not checkpoint, changed=%v err=%v", changed, err)
				}
				continuationRestoreTranscript(t, original, out)
				checkpointAssertOriginalTail(t, original, out, starts[tc.firstKept])
				encoded := checkpointInput(t, out)
				root, _ := handoffMembers(out)
				if block := handoffInputBlock(root["input"].raw(out)); block != noBlock {
					t.Fatalf("native conversation became invalid, block=%s", handoffBlockDetails[block].code)
				}
				nativeReplies := 0
				for _, raw := range encoded {
					var item struct{ Type, Role string }
					_ = json.Unmarshal(raw, &item)
					if mode == "tools" && (item.Type == "function_call" || item.Type == "custom_tool_call") ||
						mode == "messages" && item.Role == "assistant" {
						nativeReplies++
					}
				}
				if nativeReplies != tc.total-tc.firstKept {
					t.Fatalf("native replies %d, want %d", nativeReplies, tc.total-tc.firstKept)
				}
			})
		}
	}
}

func TestContinuationCheckpointShortConversationsAreUnchanged(t *testing.T) {
	for _, n := range []int{0, 1, 30, 79} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			items, _ := checkpointFixtureRounds(n, "tools")
			original := checkpointFixtureBody(items)
			out, changed, err := continuationCheckpoint(original)
			if err != nil || changed || !bytes.Equal(out, original) {
				t.Fatal("short native tool conversation was changed")
			}
		})
	}
}

func TestContinuationCheckpointCountsRepliesInsteadOfContiguousModelItems(t *testing.T) {
	items := []string{`{"role":"user","content":"one task"}`}
	for i := 0; i < 100; i++ {
		items = append(items,
			fmt.Sprintf(`{"type":"reasoning","id":"r_%d","summary":[],"encrypted_content":null}`, i),
			fmt.Sprintf(`{"role":"assistant","content":"part %d"}`, i))
	}
	items = append(items, `{"role":"user","content":"continue"}`)
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || changed || !bytes.Equal(out, body) {
		t.Fatal("a single contiguous model reply was counted as 200 turns")
	}
}

func TestContinuationCheckpointReasoningOnlyReplyBlocksAreRecognized(t *testing.T) {
	items, starts := checkpointFixtureRounds(80, "reasoning")
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatalf("reasoning-only conversation not checkpointed, changed=%v err=%v", changed, err)
	}
	continuationRestoreTranscript(t, body, out)
	checkpointAssertOriginalTail(t, body, out, starts[50])
	prefix, _ := checkpointRecord(t, out)
	// Historical empty shells have no summary or encrypted state. Archive them
	// reversibly so intervening developer messages cannot preserve their count.
	nativeReasoning := 0
	for _, raw := range prefix {
		var item struct{ Type string }
		_ = json.Unmarshal(raw, &item)
		if item.Type == "reasoning" {
			nativeReasoning++
		}
	}
	if nativeReasoning != 0 {
		t.Fatalf("historical empty reasoning kept native %d, want 0", nativeReasoning)
	}
}

func TestContinuationCheckpointAnchorStaysFixedBetweenFolds(t *testing.T) {
	var firstPrefix []json.RawMessage
	var firstRecord json.RawMessage
	for _, n := range []int{80, 81, 105, 129} {
		items, _ := checkpointFixtureRounds(n, "tools")
		out, changed, err := continuationCheckpoint(checkpointFixtureBody(items))
		if err != nil || !changed {
			t.Fatalf("checkpoint %d failed", n)
		}
		prefix, record := checkpointRecord(t, out)
		if firstRecord == nil {
			firstRecord, firstPrefix = record, prefix
			continue
		}
		if !bytes.Equal(record, firstRecord) || len(prefix) != len(firstPrefix) {
			t.Fatal("growing recent history changed the fixed archive prefix")
		}
		for i := range prefix {
			if !bytes.Equal(prefix[i], firstPrefix[i]) {
				t.Fatalf("native archive prefix item %d changed", i)
			}
		}
	}
}

func TestContinuationCheckpointPreservesProtectedHistoricalItems(t *testing.T) {
	items, _ := checkpointFixtureRounds(80, "tools")
	// These are inserted together within the archive range, between replies,
	// without changing the model reply count.
	protected := []string{
		`{"role":"developer","id":"mid_instruction","content":"preserve this later instruction"}`,
		`{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"edit","format":{"type":"text"}}]}`,
		`{"role":"user","id":"old_media","content":[{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}`,
		`{"type":"compaction","id":"old_compact","encrypted_content":"opaque-checkpoint"}`,
	}
	items = append(append(append([]string{}, items[:3]...), protected...), items[3:]...)
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatalf("protected history not checkpointed, changed=%v err=%v", changed, err)
	}
	continuationRestoreTranscript(t, body, out)
	prefix, _ := checkpointRecord(t, out)
	for _, expected := range protected {
		found := false
		for _, raw := range prefix {
			if bytes.Equal(raw, []byte(expected)) {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("protected historical input was removed or turned into prose")
		}
	}
}

func TestContinuationCheckpointDoesNotSplitDelayedToolResults(t *testing.T) {
	items, _ := checkpointFixtureRounds(80, "messages")
	// The outstanding call starts before the nominal 50th-reply cut and its
	// matching output arrives later. A safe implementation can move the cut
	// backward or leave the request unchanged, but cannot leave an orphan.
	items = append(append(append([]string{}, items[:3]...),
		`{"type":"function_call","call_id":"delayed","name":"lookup","arguments":"{}"}`), items[3:]...)
	items = append(items[:len(items)-2],
		`{"type":"function_call_output","call_id":"delayed","output":"late completed result"}`,
		items[len(items)-2], items[len(items)-1])
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		if !bytes.Equal(body, out) {
			t.Fatal("uncheckpointed request changed")
		}
		return
	}
	continuationRestoreTranscript(t, body, out)
	root, err := handoffMembers(out)
	if err != nil || handoffInputBlock(root["input"].raw(out)) != noBlock {
		t.Fatal("delayed tool call and result were separated")
	}
}

func TestContinuationCheckpointDoesNotNestAnExistingRecord(t *testing.T) {
	items, _ := checkpointFixtureRounds(80, "tools")
	body := checkpointFixtureBody(items)
	first, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatal("initial checkpoint failed")
	}
	next, changed, err := continuationCheckpoint(first)
	if err != nil || changed || !bytes.Equal(next, first) {
		t.Fatal("an existing checkpoint was nested or rewritten")
	}
}
