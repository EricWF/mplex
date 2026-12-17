package protocol

import (
	"strings"
	"testing"
)

func TestNormalizeSessionState(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"working", SessionStateWorking},
		{"WORKING", SessionStateWorking},
		{"busy", SessionStateWorking},
		{"running", SessionStateWorking},
		{"needs_input", SessionStateNeedsInput},
		{"needs-input", SessionStateNeedsInput},
		{"needs input", SessionStateNeedsInput},
		{"input", SessionStateNeedsInput},
		{"waiting", SessionStateNeedsInput},
		{"attention", SessionStateNeedsInput},
		{"idle", SessionStateIdle},
		{"ready", SessionStateIdle},
		{"done", SessionStateIdle},
		{"", SessionStateNone},
		{"clear", SessionStateNone},
		{"none", SessionStateNone},
		{"dismiss", SessionStateNone},
		{"off", SessionStateNone},
	}
	for _, tc := range valid {
		got, err := NormalizeSessionState(tc.in)
		if err != nil {
			t.Errorf("NormalizeSessionState(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("NormalizeSessionState(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{"unknown", "error", "paused", "123"} {
		if _, err := NormalizeSessionState(bad); err == nil {
			t.Errorf("NormalizeSessionState(%q) expected error, got nil", bad)
		}
	}
}

func TestSanitizeStateMessage(t *testing.T) {
	got := SanitizeStateMessage("  \x1b[31mApprove\x1b[0m\n\tBash\x1b]0;evil\x07  cmd  ")
	if got != "Approve Bash cmd" {
		t.Fatalf("SanitizeStateMessage = %q, want %q", got, "Approve Bash cmd")
	}

	long := strings.Repeat("é", 250)
	trunc := SanitizeStateMessage(long)
	if len([]rune(trunc)) != 200 {
		t.Fatalf("expected 200 runes after truncation, got %d", len([]rune(trunc)))
	}
}
