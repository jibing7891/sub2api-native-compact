package main

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"
)

func nativeBudgetCalls(n int) (calls, results []string) {
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			calls = append(calls, fmt.Sprintf(`{"type":"function_call","call_id":"budget_%d","name":"lookup","arguments":"{\"n\":%d}"}`, i, i))
			results = append(results, fmt.Sprintf(`{"type":"function_call_output","call_id":"budget_%d","output":"completed %d"}`, i, i))
		} else {
			calls = append(calls, fmt.Sprintf(`{"type":"custom_tool_call","call_id":"budget_%d","name":"edit","input":"original %d"}`, i, i))
			results = append(results, fmt.Sprintf(`{"type":"custom_tool_call_output","call_id":"budget_%d","output":"completed %d"}`, i, i))
		}
	}
	return calls, results
}

func nativeBudgetMixedBody(calls, texts int) []byte {
	items := []string{
		`{"role":"system","content":"preserve rules"}`,
		`{"role":"user","content":"completed tool task"}`,
	}
	callItems, outputs := nativeBudgetCalls(calls)
	items = append(items, callItems...)
	items = append(items, outputs...)
	for i := 0; i < texts; i++ {
		items = append(items,
			fmt.Sprintf(`{"role":"user","content":"question %d"}`, i),
			fmt.Sprintf(`{"role":"assistant","content":"answer %d"}`, i))
	}
	items = append(items, `{"role":"user","content":"continue the pending task"}`)
	return checkpointFixtureBody(items)
}

func assertNativeBudgetCheckpoint(t *testing.T, body []byte) []byte {
	t.Helper()
	before := continuationEstimateBudget(body)
	if before.Total() <= 90 {
		t.Fatal("fixture does not exceed the native-call and text-segment budget")
	}
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatalf("over-budget native history was not checkpointed, changed=%v err=%v", changed, err)
	}
	continuationRestoreTranscript(t, body, out)
	if got := continuationEstimateBudget(out); got.Total() > 90 {
		t.Fatalf("native budget remained excessive, calls=%d text-segments=%d total=%d",
			got.Calls, got.TextSegments, got.Total())
	}
	root, err := handoffMembers(out)
	if err != nil || handoffInputBlock(root["input"].raw(out)) != noBlock {
		t.Fatal("native history contains an orphaned tool call or result")
	}
	original, encoded := checkpointInput(t, body), checkpointInput(t, out)
	if !bytes.Equal(original[len(original)-1], encoded[len(encoded)-1]) {
		t.Fatal("latest pending user task changed during native budget reduction")
	}
	return out
}

func TestContinuationNativeBudgetEstimatesExplicitAndImplicitMessages(t *testing.T) {
	var first continuationBudget
	for _, explicit := range []bool{false, true} {
		t.Run(strconv.FormatBool(explicit), func(t *testing.T) {
			message := func(role, text string) string {
				if explicit {
					return fmt.Sprintf(`{"type":"message","role":%q,"content":%q}`, role, text)
				}
				return fmt.Sprintf(`{"role":%q,"content":%q}`, role, text)
			}
			items := []string{
				message("system", "base rules"),
				message("user", "first task"),
				message("assistant", "first response"),
				`{"type":"reasoning","id":"r_first","summary":[],"encrypted_content":null}`,
				message("assistant", "same response segment"),
				`{"type":"function_call","call_id":"first","name":"lookup","arguments":"{}"}`,
				`{"type":"function_call_output","call_id":"first","output":"done"}`,
				`{"type":"custom_tool_call","call_id":"second","name":"edit","input":"original"}`,
				`{"type":"custom_tool_call_output","call_id":"second","output":"done"}`,
				message("assistant", "tool results do not start a human segment"),
				`{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"new_tool","parameters":{"type":"object"}}]}`,
				message("developer", "a later active rule"),
				message("assistant", "second response segment"),
				message("user", "a later user task"),
				message("system", "a later active system rule"),
				message("assistant", "third response segment"),
			}
			got := continuationEstimateBudget(checkpointFixtureBody(items))
			if got.Calls != 2 || got.TextSegments != 3 || got.HumanSegments != 5 || got.Total() != 5 {
				t.Fatalf("wrong native estimate, calls=%d text=%d human=%d total=%d",
					got.Calls, got.TextSegments, got.HumanSegments, got.Total())
			}
			if !explicit {
				first = got
			} else if got != first {
				t.Fatal("omitting message type changed the native budget estimate")
			}
		})
	}
}

func TestContinuationNativeBudgetReducesParallelCallsAcross105ReplyBlocks(t *testing.T) {
	items := []string{`{"role":"system","content":"preserve active rules"}`}
	for i := 0; i < 105; i++ {
		items = append(items,
			fmt.Sprintf(`{"role":"user","content":"completed task %d"}`, i),
			fmt.Sprintf(`{"type":"reasoning","id":"r_%d","summary":[],"encrypted_content":null}`, i),
			fmt.Sprintf(`{"type":"function_call","call_id":"left_%d","name":"lookup","arguments":"{}"}`, i),
			fmt.Sprintf(`{"type":"custom_tool_call","call_id":"right_%d","name":"edit","input":"original"}`, i),
			fmt.Sprintf(`{"type":"function_call_output","call_id":"left_%d","output":"completed left"}`, i),
			fmt.Sprintf(`{"type":"custom_tool_call_output","call_id":"right_%d","output":"completed right"}`, i))
	}
	items = append(items, `{"role":"user","content":"continue the pending task"}`)
	body := checkpointFixtureBody(items)
	if got := continuationEstimateBudget(body); got.Calls != 210 || got.TextSegments != 0 {
		t.Fatal("parallel-call fixture estimate is incorrect")
	}
	// Keeping 55 reply blocks alone would still leave 110 native calls.
	assertNativeBudgetCheckpoint(t, body)
}

func TestContinuationNativeBudgetReduces105CallsInsideOneReplyBlock(t *testing.T) {
	body := nativeBudgetMixedBody(105, 0)
	if got := continuationModelBlockCount(body); got != 1 {
		t.Fatalf("fixture has %d model blocks, expected one", got)
	}
	assertNativeBudgetCheckpoint(t, body)
}

func TestContinuationNativeBudgetIncludesAssistantTextSegments(t *testing.T) {
	body := nativeBudgetMixedBody(80, 21)
	if got := continuationEstimateBudget(body); got.Calls != 80 || got.TextSegments != 21 || got.Total() != 101 {
		t.Fatalf("mixed fixture has calls=%d text=%d total=%d", got.Calls, got.TextSegments, got.Total())
	}
	if got := continuationModelBlockCount(body); got >= 80 {
		t.Fatal("mixed fixture accidentally reaches the separate model-block threshold")
	}
	assertNativeBudgetCheckpoint(t, body)
}

func TestContinuationNativeBudgetLeavesWithinBudgetHistoryUnchanged(t *testing.T) {
	for _, tc := range []struct{ calls, texts int }{
		{0, 0}, {1, 0}, {80, 0}, {90, 0}, {80, 10},
	} {
		t.Run(fmt.Sprintf("%d-calls-%d-texts", tc.calls, tc.texts), func(t *testing.T) {
			body := nativeBudgetMixedBody(tc.calls, tc.texts)
			if budget := continuationEstimateBudget(body); budget.Total() != tc.calls+tc.texts {
				t.Fatal("within-budget fixture estimate is incorrect")
			}
			out, changed, err := continuationCheckpoint(body)
			if err != nil || changed || !bytes.Equal(body, out) {
				t.Fatal("within-budget history below the model-block threshold changed")
			}
		})
	}
}
