package main

import (
	"fmt"
	"testing"
)

func TestContinuationCheckpointCountsAfterProtectedInstructions(t *testing.T) {
	items := []string{`{"role":"user","content":"original task"}`}
	for i := 0; i < 130; i++ {
		items = append(items, fmt.Sprintf(`{"role":"developer","content":"active instruction %d"}`, i),
			fmt.Sprintf(`{"type":"reasoning","id":"r_%d","summary":[],"encrypted_content":null}`, i))
	}
	items = append(items, `{"role":"user","content":"continue"}`)
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatal("empty model records were not checkpointed")
	}
	continuationRestoreTranscript(t, body, out)
	if before, after := continuationModelBlockCount(body), continuationModelBlockCount(out); before != 130 || after != 30 {
		t.Fatalf("protected instructions kept empty native model blocks, before=%d after=%d", before, after)
	}
}

func TestContinuationCheckpointDoesNotClaimOpaqueStateWasReduced(t *testing.T) {
	items := []string{`{"role":"user","content":"original task"}`}
	for i := 0; i < 130; i++ {
		items = append(items, fmt.Sprintf(`{"role":"developer","content":"active instruction %d"}`, i),
			fmt.Sprintf(`{"type":"reasoning","id":"r_%d","summary":[],"encrypted_content":"opaque"}`, i))
	}
	items = append(items, `{"role":"user","content":"continue"}`)
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatal("opaque state fixture was unexpectedly invalid")
	}
	continuationRestoreTranscript(t, body, out)
	if got := continuationModelBlockCount(out); got != 130 {
		t.Fatalf("opaque native records were reinterpreted, count %d", got)
	}
}

func TestContinuationBudgetDelayedResultFallsBackWithoutOrphan(t *testing.T) {
	items, _ := checkpointFixtureRounds(105, "tools")
	items = append([]string{`{"type":"function_call","call_id":"delayed-budget","name":"lookup","arguments":"{}"}`}, items...)
	items = append(items, `{"type":"function_call_output","call_id":"delayed-budget","output":"late result"}`)
	// Each existing block contains one call. The extra delayed result prevents
	// a prefix cut, but completed self-contained history can still be archived.
	body := checkpointFixtureBody(items)
	out, changed, err := continuationCheckpoint(body)
	if err != nil || !changed {
		t.Fatal("delayed call prevented budget recovery")
	}
	continuationRestoreTranscript(t, body, out)
	if continuationEstimateBudget(out).Total() > continuationNativeBudgetLimit {
		t.Fatal("delayed call kept an oversized native budget")
	}
}
