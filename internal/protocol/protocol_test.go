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

func TestEncodeSendKeyModeAware(t *testing.T) {
	tests := []struct {
		name  string
		spec  string
		modes KeyInputModes
		want  string
	}{
		// Default modes
		{"default up", "up", KeyInputModes{}, "\x1b[A"},
		{"default esc", "esc", KeyInputModes{}, "\x1b"},
		{"default shift-enter", "shift-enter", KeyInputModes{}, "\x1b\r"},
		{"default alt-enter", "alt-enter", KeyInputModes{}, "\x1b\r"},
		{"default opt-enter", "opt-enter", KeyInputModes{}, "\x1b\r"},
		{"default shift-tab", "shift-tab", KeyInputModes{}, "\x1b[Z"},
		{"default btab", "btab", KeyInputModes{}, "\x1b[Z"},
		{"default alt-bs", "alt-backspace", KeyInputModes{}, "\x1b\x7f"},
		{"default opt-left", "opt-left", KeyInputModes{}, "\x1b[1;3D"},
		{"default ctrl-up", "ctrl-up", KeyInputModes{}, "\x1b[1;5A"},
		{"default shift-right", "shift-right", KeyInputModes{}, "\x1b[1;2C"},
		{"default f1", "f1", KeyInputModes{}, "\x1bOP"},
		{"default f5", "f5", KeyInputModes{}, "\x1b[15~"},
		{"default ctrl-f1", "ctrl-f1", KeyInputModes{}, "\x1b[1;5P"},

		// DECCKM (?1h) AppCursorKeys
		{"decckm up", "up", KeyInputModes{AppCursorKeys: true}, "\x1bOA"},
		{"decckm down", "down", KeyInputModes{AppCursorKeys: true}, "\x1bOB"},
		{"decckm right", "right", KeyInputModes{AppCursorKeys: true}, "\x1bOC"},
		{"decckm left", "left", KeyInputModes{AppCursorKeys: true}, "\x1bOD"},
		{"decckm home", "home", KeyInputModes{AppCursorKeys: true}, "\x1bOH"},
		{"decckm end", "end", KeyInputModes{AppCursorKeys: true}, "\x1bOF"},

		// Kitty keyboard protocol disambiguate (flags=1)
		{"kitty1 esc", "esc", KeyInputModes{KittyFlags: 1}, "\x1b[27u"},
		{"kitty1 shift-enter", "shift-enter", KeyInputModes{KittyFlags: 1}, "\x1b[13;2u"},
		{"kitty1 alt-enter", "alt-enter", KeyInputModes{KittyFlags: 1}, "\x1b[13;3u"},
		{"kitty1 ctrl-enter", "ctrl-enter", KeyInputModes{KittyFlags: 1}, "\x1b[13;5u"},
		{"kitty1 shift-tab", "shift-tab", KeyInputModes{KittyFlags: 1}, "\x1b[9;2u"},
		{"kitty1 ctrl-i", "ctrl-i", KeyInputModes{KittyFlags: 1}, "\x1b[105;5u"},
		{"kitty1 ctrl-m", "ctrl-m", KeyInputModes{KittyFlags: 1}, "\x1b[109;5u"},
		{"kitty1 ctrl-[", "ctrl-[", KeyInputModes{KittyFlags: 1}, "\x1b[91;5u"},
		{"kitty1 ctrl-c stays 0x03 for ISIG safety", "ctrl-c", KeyInputModes{KittyFlags: 1}, "\x03"},
		{"kitty1 plain enter stays CR", "enter", KeyInputModes{KittyFlags: 1}, "\r"},

		// Kitty report-all-keys (flags=9)
		{"kitty9 plain enter", "enter", KeyInputModes{KittyFlags: 9}, "\x1b[13u"},
		{"kitty9 plain tab", "tab", KeyInputModes{KittyFlags: 9}, "\x1b[9u"},
		{"kitty9 plain bs", "backspace", KeyInputModes{KittyFlags: 9}, "\x1b[127u"},

		// xterm modifyOtherKeys
		{"mok shift-enter", "shift-enter", KeyInputModes{ModifyOtherKeys: 2}, "\x1b[27;2;13~"},
		{"mok ctrl-enter", "ctrl-enter", KeyInputModes{ModifyOtherKeys: 2}, "\x1b[27;5;13~"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EncodeSendKey(tc.spec, tc.modes)
			if err != nil {
				t.Fatalf("EncodeSendKey(%q, %+v) unexpected error: %v", tc.spec, tc.modes, err)
			}
			if string(got) != tc.want {
				t.Fatalf("EncodeSendKey(%q, %+v) = %q, want %q", tc.spec, tc.modes, string(got), tc.want)
			}
		})
	}
}
