package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecoveryModesConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, manual, automatic       string
		wantManual, wantAuto, wantErr bool
	}{
		{"defaults", "", "", false, false, false},
		{"manual", "true", "", true, false, false},
		{"continuation", "", "true", false, true, false},
		{"both", "true", "true", false, false, true},
		{"invalid manual", "maybe", "false", false, false, true},
		{"invalid continuation", "false", "maybe", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NEW_CHAT_ONLY", tc.manual)
			t.Setenv("SESSION_CONTINUATION", tc.automatic)
			g := &gateway{}
			err := g.configureRecoveryModes()
			if (err != nil) != tc.wantErr {
				t.Fatal("unexpected configuration result")
			}
			if err == nil && (g.newChatOnly != tc.wantManual || (g.continuationSessions != nil) != tc.wantAuto) {
				t.Fatal("unexpected mode")
			}
		})
	}
}

func TestContinuationFlagDoesNotChangeManualMode(t *testing.T) {
	g, f := handoffFixture(t, func(_ handoffObservedRequest, _ int) (*http.Response, error) {
		return handoffLocalResponse(400, handoffTurnError), nil
	})
	req := handoffLocalRequest(fixtureRequest, "fixture-key", "demo-session", "demo-thread")
	req.Header.Set("SESSION_CONTINUATION", "true")
	got := handoffSend(g, req)
	if got.Code != 400 || len(f.observed()) != 1 || g.continuationSessions != nil || g.counters.compactCalls.Load() != 0 {
		t.Fatal("request header activated a recovery mode")
	}
}

func TestContinuationHealthOmitsSessionValues(t *testing.T) {
	g, _ := continuationFixture(t, func(_ continuationObservedRequest, _ int) (*http.Response, error) {
		return continuationLocalResponse(400, continuationTurnError), nil
	})
	continuationSend(g, continuationLocalRequest(continuationRotationFixture, "fixture-key", "sample-session", "sample-thread"))
	w := httptest.NewRecorder()
	g.health(w, httptest.NewRequest("GET", "/healthz", nil))
	for _, value := range []string{"sample-session", "sample-thread", "fixture-key", "continuation.invalid", "fixture-model"} {
		if strings.Contains(w.Body.String(), value) {
			t.Fatal("private request value in health")
		}
	}
	if w.Code != 200 || g.counters.sessionAttempts.Load() != 1 {
		t.Fatal("expected a bounded retry")
	}
}
