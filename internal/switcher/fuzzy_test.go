package switcher

import (
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/protocol"
)

func TestFilterSessionsRankingAndTokens(t *testing.T) {
	now := time.Now()
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "backend-api", FgCommand: "go", Cwd: "/home/eric/work/api", LastActiveAt: now.Add(-1 * time.Minute)},
		{ID: "s2", Name: "api", FgCommand: "nvim", Cwd: "/home/eric/work/api", LastActiveAt: now.Add(-5 * time.Minute)},
		{ID: "s3", Name: "frontend", FgCommand: "npm", Cwd: "/home/eric/work/web", LastActiveAt: now},
		{ID: "s4", Name: "scratch-pad", FgCommand: "bash", Cwd: "/tmp", LastActiveAt: now.Add(-2 * time.Minute)},
	}

	// Exact name match should outrank substring match!
	res := FilterSessions(sessions, "api")
	if len(res) != 2 || res[0].Session.Name != "api" || res[1].Session.Name != "backend-api" {
		t.Fatalf("unexpected ranking for 'api': %+v", res)
	}
	if len(res[0].NameMatch) != 3 {
		t.Fatalf("expected 3 matched indices for 'api', got %v", res[0].NameMatch)
	}

	// Multi-token AND match across name + fg command
	res2 := FilterSessions(sessions, "api nvim")
	if len(res2) != 1 || res2[0].Session.ID != "s2" {
		t.Fatalf("multi-token filter failed: %+v", res2)
	}

	// Subsequence match ("bapi" -> "backend-api")
	res3 := FilterSessions(sessions, "bapi")
	if len(res3) != 1 || res3[0].Session.ID != "s1" {
		t.Fatalf("subsequence filter failed: %+v", res3)
	}
}

func TestFilterSessionsPreservesInputOrderOnScoreTies(t *testing.T) {
	now := time.Now()
	// Both sessions have identical fuzzy scores for "work", but s2 has a newer
	// LastActiveAt. FilterSessions must preserve the caller's input order so
	// live activity updates don't reshuffle equal-scoring matches.
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "work-a", LastActiveAt: now.Add(-5 * time.Minute)},
		{ID: "s2", Name: "work-b", LastActiveAt: now},
	}

	res := FilterSessions(sessions, "work")
	if len(res) != 2 || res[0].Session.ID != "s1" || res[1].Session.ID != "s2" {
		t.Fatalf("expected input order [s1, s2] to be preserved on equal scores, got %+v", res)
	}
}

func TestFilterSessionsMatchesStateAndMessage(t *testing.T) {
	sessions := []protocol.SessionInfo{
		{ID: "s1", Name: "alpha", State: protocol.SessionStateNeedsInput, StateMessage: "Approve rm -rf"},
		{ID: "s2", Name: "beta", State: protocol.SessionStateWorking, StateMessage: "Running tests"},
		{ID: "s3", Name: "gamma", State: protocol.SessionStateIdle},
	}

	res := FilterSessions(sessions, "needs-input")
	if len(res) != 1 || res[0].Session.ID != "s1" {
		t.Fatalf("FilterSessions('needs-input') = %+v, want [s1]", res)
	}
	res2 := FilterSessions(sessions, "working")
	if len(res2) != 1 || res2[0].Session.ID != "s2" {
		t.Fatalf("FilterSessions('working') = %+v, want [s2]", res2)
	}
	res3 := FilterSessions(sessions, "idle")
	if len(res3) != 1 || res3[0].Session.ID != "s3" {
		t.Fatalf("FilterSessions('idle') = %+v, want [s3]", res3)
	}
	res4 := FilterSessions(sessions, "Approve")
	if len(res4) != 1 || res4[0].Session.ID != "s1" {
		t.Fatalf("FilterSessions('Approve') = %+v, want [s1]", res4)
	}
}
