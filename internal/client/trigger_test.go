package client

import (
	"bytes"
	"testing"
)

func TestTriggerKeyMatching(t *testing.T) {
	tk, err := ParseTriggerKey("ctrl-\\")
	if err != nil {
		t.Fatalf("ParseTriggerKey: %v", err)
	}

	// 1. Legacy raw byte 0x1c surrounded by normal input
	before, matched, after, ok := tk.Match([]byte("abc\x1cdef"))
	if !ok || string(before) != "abc" || !bytes.Equal(matched, []byte{0x1c}) || string(after) != "def" {
		t.Fatalf("legacy match failed: ok=%v before=%q matched=%x after=%q", ok, before, matched, after)
	}

	// 2. Kitty keyboard protocol CSI u (press & repeat)
	for _, seq := range []string{"\x1b[92;5u", "\x1b[92;5:1u", "\x1b[92;5:2u", "\x1b[92;69u"} {
		_, m, _, ok := tk.Match([]byte(seq))
		if !ok || string(m) != seq {
			t.Fatalf("kitty sequence %q failed to match: ok=%v m=%q", seq, ok, m)
		}
	}

	// 3. Kitty key release (:3) MUST NOT trigger!
	if _, _, _, ok := tk.Match([]byte("\x1b[92;5:3u")); ok {
		t.Fatalf("kitty key release must not trigger switcher")
	}

	// 4. xterm modifyOtherKeys
	if _, m, _, ok := tk.Match([]byte("\x1b[27;5;92~")); !ok || string(m) != "\x1b[27;5;92~" {
		t.Fatalf("modifyOtherKeys failed to match: ok=%v m=%q", ok, m)
	}

	// 5. Bare Escape, arrows, and SGR mouse MUST pass straight through!
	for _, pass := range []string{"\x1b", "\x1b[A", "\x1b[<0;12;34M", "\x1b[97;5u", "normal text"} {
		if _, _, _, ok := tk.Match([]byte(pass)); ok {
			t.Fatalf("sequence %q should not have triggered", pass)
		}
	}

	// 6. Disabled ("none")
	none, err := ParseTriggerKey("none")
	if err != nil || !none.Disabled {
		t.Fatalf("expected disabled trigger key, got %+v err=%v", none, err)
	}
	if _, _, _, ok := none.Match([]byte{0x1c}); ok {
		t.Fatalf("disabled trigger key must never match")
	}
}

func TestSplitAndLastHotkeyMatching(t *testing.T) {
	lastKey, err := ParseTriggerKey("ctrl-^")
	if err != nil {
		t.Fatalf("ParseTriggerKey(ctrl-^): %v", err)
	}
	for _, seq := range []string{"\x1e", "\x1b[94;5u", "\x1b[54;5u", "\x1b[54:94;6u", "\x1b[27;5;94~", "\x1b[27;6;94~"} {
		if _, m, _, ok := lastKey.Match([]byte(seq)); !ok || string(m) != seq {
			t.Fatalf("ctrl-^ failed to match %q", seq)
		}
	}

	splitV, err := ParseTriggerKey("alt-|")
	if err != nil {
		t.Fatalf("ParseTriggerKey(alt-|): %v", err)
	}
	for _, seq := range []string{"\x1b|", "\x1b[124;3u", "\x1b[92:124;4u", "\x1b[27;3;124~", "\x1b[27;4;124~"} {
		if _, m, _, ok := splitV.Match([]byte(seq)); !ok || string(m) != seq {
			t.Fatalf("alt-| failed to match %q", seq)
		}
	}
	// Plain Alt+\ must NOT falsely match Alt+|!
	for _, nope := range []string{"\x1b\\", "\x1b[92;3u", "\x1b[27;3;92~"} {
		if _, _, _, ok := splitV.Match([]byte(nope)); ok {
			t.Fatalf("alt-| should NOT match %q", nope)
		}
	}

	splitH, err := ParseTriggerKey("alt--")
	if err != nil {
		t.Fatalf("ParseTriggerKey(alt--): %v", err)
	}
	for _, seq := range []string{"\x1b-", "\x1b[45;3u", "\x1b[27;3;45~"} {
		if _, m, _, ok := splitH.Match([]byte(seq)); !ok || string(m) != seq {
			t.Fatalf("alt-- failed to match %q", seq)
		}
	}

	unsplit, err := ParseTriggerKey("alt-z")
	if err != nil {
		t.Fatalf("ParseTriggerKey(alt-z): %v", err)
	}
	focusLeft, err := ParseTriggerKey("alt-left")
	if err != nil {
		t.Fatalf("ParseTriggerKey(alt-left): %v", err)
	}
	for _, seq := range []string{"\x1b[1;3D", "\x1b[1;3:1D", "\x1b\x1b[D"} {
		if _, m, _, ok := focusLeft.Match([]byte(seq)); !ok || string(m) != seq {
			t.Fatalf("alt-left failed to match %q", seq)
		}
	}
	if _, _, _, ok := focusLeft.Match([]byte("\x1b[1;3:3D")); ok {
		t.Fatalf("alt-left release must not trigger")
	}

	hs := HotkeySet{
		Switcher:  mustKey(t, `ctrl-\`),
		Last:      lastKey,
		SplitV:    splitV,
		SplitH:    splitH,
		Unsplit:   unsplit,
		FocusLeft: focusLeft,
	}
	hs.PopulateDefaultResizeKeys()

	// When NOT split, unsplit and focus keys MUST pass through untouched!
	if act, _, _, _, ok := hs.Match([]byte("\x1bz"), false); ok || act != HotkeyNone {
		t.Fatalf("alt-z should pass through when unsplit, got act=%v", act)
	}
	if act, _, _, _, ok := hs.Match([]byte("\x1b[1;3D"), false); ok || act != HotkeyNone {
		t.Fatalf("alt-left should pass through when unsplit, got act=%v", act)
	}
	if act, _, _, _, ok := hs.Match([]byte("\x1b[1;4D"), false); ok || act != HotkeyNone {
		t.Fatalf("alt-shift-left should pass through when unsplit, got act=%v", act)
	}

	// When split IS active, they trigger cleanly!
	if act, _, _, _, ok := hs.Match([]byte("\x1bz"), true); !ok || act != HotkeyUnsplit {
		t.Fatalf("alt-z should trigger HotkeyUnsplit when split, got act=%v ok=%v", act, ok)
	}
	if act, _, _, _, ok := hs.Match([]byte("\x1b[1;3D"), true); !ok || act != HotkeyFocusLeft {
		t.Fatalf("alt-left should trigger HotkeyFocusLeft when split, got act=%v ok=%v", act, ok)
	}
	if act, _, _, _, ok := hs.Match([]byte("\x1b[1;4D"), true); !ok || act != HotkeyResizeLeft {
		t.Fatalf("alt-shift-left should trigger HotkeyResizeLeft when split, got act=%v ok=%v", act, ok)
	}
}

func mustKey(t *testing.T, spec string) TriggerKey {
	t.Helper()
	tk, err := ParseTriggerKey(spec)
	if err != nil {
		t.Fatalf("ParseTriggerKey(%q): %v", spec, err)
	}
	return tk
}
