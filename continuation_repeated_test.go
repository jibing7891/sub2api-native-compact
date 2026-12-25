package main

import (
	"net/http"
	"testing"
)

func TestContinuationGatewayRepeatedLimitKeepsTranscript(t *testing.T) {
	body := continuationTranscriptFixture(105, nil)
	g, f := continuationFixture(t, func(req continuationObservedRequest, n int) (*http.Response, error) {
		if n == 1 || n == 3 {
			return continuationLocalResponse(400, continuationTurnError), nil
		}
		continuationRestoreTranscript(t, body, []byte(req.body))
		return continuationLocalResponse(200, continuationSessionOK), nil
	})
	for i := 0; i < 2; i++ {
		w := continuationSend(g, continuationLocalRequest(string(body), "fixture-key", "old-session", "old-thread"))
		if w.Code != 200 {
			t.Fatal("repeated turn limit did not recover")
		}
	}
	calls := f.observed()
	if len(calls) != 4 || calls[1].header.Get("session_id") != "old-session" ||
		calls[3].header.Get("session_id") == "old-session" ||
		g.counters.historyReplays.Load() != 3 || g.counters.sessionRotations.Load() != 1 {
		t.Fatal("transcript mode was lost on subsequent rejection")
	}
}
