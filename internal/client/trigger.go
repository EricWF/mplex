package client

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// TriggerKey identifies an optional in-band hotkey (switcher, last-session toggle,
// split/unsplit, or pane focus). It detects the key across legacy terminal encoding,
// Kitty keyboard protocol (CSI u), xterm modifyOtherKeys (CSI 27;mods;code~),
// and CSI modified arrow sequences with zero input buffering lag.
type TriggerKey struct {
	Disabled      bool
	Label         string
	Legacy        []byte // exact legacy byte sequence (1B Ctrl, 2B Alt, or 3B ESC+CSI)
	Codepoint     int    // Unicode codepoint for CSI u / modifyOtherKeys (e.g. '\\' = 92)
	AltCode       int    // optional secondary/unshifted codepoint (e.g. '@' for ctrl-space, '6' for ctrl-^, '\\' for alt-|)
	CSIFinal      byte   // optional CSI arrow final byte ('A'..'D') for arrow hotkeys
	ModMask       int    // xterm/Kitty modifier number: 2=Shift, 3=Alt, 4=Alt+Shift, 5=Ctrl, 6=Ctrl+Shift, 7=Ctrl+Alt
	ShiftOptional bool   // true when Shift may be set in CSI u/modifyOtherKeys to produce shifted punctuation (e.g. ^ or |)
}

// ParseTriggerKey parses a human-readable key spec like "ctrl-\\", "ctrl-^",
// "ctrl-space", "alt-|", "alt--", "alt-z", "alt-left", "alt-shift-left", or "none".
func ParseTriggerKey(spec string) (TriggerKey, error) {
	s := strings.TrimSpace(strings.ToLower(spec))
	if s == "" {
		s = "ctrl-\\"
	}
	if s == "none" || s == "off" || s == "disabled" {
		return TriggerKey{Disabled: true, Label: "none"}, nil
	}

	// Normalize separators carefully while preserving trailing '-' (e.g. "alt--" or "ctrl--").
	if strings.HasPrefix(s, "^") && len(s) == 2 {
		s = "ctrl-" + s[1:]
	} else {
		// Normalize '+' separator to '-' (except trailing '+' meaning the '+' key itself).
		if strings.HasSuffix(s, "+") && len(s) > 1 {
			s = strings.ReplaceAll(s[:len(s)-1], "+", "-") + "+"
		} else {
			s = strings.ReplaceAll(s, "+", "-")
		}
		if strings.HasPrefix(s, "c-") && len(s) >= 3 {
			s = "ctrl-" + s[2:]
		} else if strings.HasPrefix(s, "m-") && len(s) >= 3 {
			s = "alt-" + s[2:]
		}
	}

	var hasCtrl, hasAlt, hasShift bool
	rem := s
	for {
		switch {
		case strings.HasPrefix(rem, "ctrl-") && len(rem) > len("ctrl-"):
			hasCtrl = true
			rem = rem[len("ctrl-"):]
		case strings.HasPrefix(rem, "alt-") && len(rem) > len("alt-"):
			hasAlt = true
			rem = rem[len("alt-"):]
		case strings.HasPrefix(rem, "shift-") && len(rem) > len("shift-"):
			hasShift = true
			rem = rem[len("shift-"):]
		default:
			goto parsedMods
		}
	}

parsedMods:
	if !hasCtrl && !hasAlt {
		return TriggerKey{}, fmt.Errorf("invalid trigger key %q (expected ctrl-<key>, alt-<key>, or none)", spec)
	}

	modBits := 0
	var labelParts []string
	if hasCtrl {
		modBits |= 4
		labelParts = append(labelParts, "Ctrl")
	}
	if hasAlt {
		modBits |= 2
		labelParts = append(labelParts, "Alt")
	}
	if hasShift {
		modBits |= 1
		labelParts = append(labelParts, "Shift")
	}
	modMask := modBits + 1
	labelPrefix := strings.Join(labelParts, "+") + "+"

	// Arrow keys (e.g. alt-left, alt-shift-right, ctrl-up)
	switch rem {
	case "up", "down", "right", "left":
		var final byte
		var name string
		switch rem {
		case "up":
			final, name = 'A', "Up"
		case "down":
			final, name = 'B', "Down"
		case "right":
			final, name = 'C', "Right"
		case "left":
			final, name = 'D', "Left"
		}
		var legacy []byte
		if hasAlt && !hasCtrl && !hasShift {
			// Some terminals emit ESC + CSI arrow for Alt+Arrow.
			legacy = []byte{0x1b, 0x1b, '[', final}
		}
		return TriggerKey{
			Label:    labelPrefix + name,
			Legacy:   legacy,
			CSIFinal: final,
			ModMask:  modMask,
		}, nil
	}

	// Special named keys (tab, space, enter)
	switch rem {
	case "tab":
		var legacy []byte
		if hasAlt && !hasCtrl && !hasShift {
			legacy = []byte{0x1b, '\t'}
		}
		return TriggerKey{
			Label:     labelPrefix + "Tab",
			Legacy:    legacy,
			Codepoint: '\t',
			ModMask:   modMask,
		}, nil
	case "enter", "return":
		var legacy []byte
		if hasAlt && !hasCtrl && !hasShift {
			legacy = []byte{0x1b, '\r'}
		}
		return TriggerKey{
			Label:     labelPrefix + "Enter",
			Legacy:    legacy,
			Codepoint: '\r',
			ModMask:   modMask,
		}, nil
	case "space", "spc":
		var legacy []byte
		if hasCtrl && !hasAlt && !hasShift {
			legacy = []byte{0x00}
		} else if hasAlt && !hasCtrl && !hasShift {
			legacy = []byte{0x1b, ' '}
		}
		altCode := 0
		if hasCtrl && !hasAlt {
			altCode = '@'
		}
		return TriggerKey{
			Label:     labelPrefix + "Space",
			Legacy:    legacy,
			Codepoint: ' ',
			AltCode:   altCode,
			ModMask:   modMask,
		}, nil
	}

	// Pure Ctrl+<key> (no Alt/Shift)
	if hasCtrl && !hasAlt && !hasShift {
		switch rem {
		case "\\", "backslash":
			return TriggerKey{
				Label:     "Ctrl+\\",
				Legacy:    []byte{0x1c},
				Codepoint: '\\',
				ModMask:   5,
			}, nil
		case "@":
			return TriggerKey{
				Label:     "Ctrl+Space",
				Legacy:    []byte{0x00},
				Codepoint: ' ',
				AltCode:   '@',
				ModMask:   5,
			}, nil
		case "]":
			return TriggerKey{
				Label:     "Ctrl+]",
				Legacy:    []byte{0x1d},
				Codepoint: ']',
				ModMask:   5,
			}, nil
		case "^", "6":
			return TriggerKey{
				Label:         "Ctrl+^",
				Legacy:        []byte{0x1e},
				Codepoint:     '^',
				AltCode:       '6',
				ModMask:       5,
				ShiftOptional: true,
			}, nil
		case "_", "/":
			return TriggerKey{
				Label:         "Ctrl+_",
				Legacy:        []byte{0x1f},
				Codepoint:     '_',
				AltCode:       '/',
				ModMask:       5,
				ShiftOptional: true,
			}, nil
		default:
			if len(rem) == 1 && rem[0] >= 'a' && rem[0] <= 'z' {
				b := rem[0] - 'a' + 1
				return TriggerKey{
					Label:     "Ctrl+" + strings.ToUpper(rem),
					Legacy:    []byte{b},
					Codepoint: int(rem[0]),
					ModMask:   5,
				}, nil
			}
		}
		return TriggerKey{}, fmt.Errorf("unsupported ctrl trigger key %q (try ctrl-\\, ctrl-^, ctrl-space, ctrl-], ctrl-a..z)", spec)
	}

	// Pure Alt+<printable> (no Ctrl/Shift)
	if hasAlt && !hasCtrl && !hasShift {
		switch rem {
		case "backslash":
			rem = `\`
		case "pipe", "bar":
			rem = "|"
		case "minus", "dash":
			rem = "-"
		case "grave", "backtick":
			rem = "`"
		}
		if len(rem) == 1 && rem[0] >= 0x20 && rem[0] <= 0x7e && rem[0] != '[' && rem[0] != 'O' {
			tk := TriggerKey{
				Label:     "Alt+" + rem,
				Legacy:    []byte{0x1b, rem[0]},
				Codepoint: int(rem[0]),
				ModMask:   3,
			}
			// On standard keyboards, shifted punctuation (like '|' = Shift+'\')
			// arrives in Kitty CSI u as <unshifted>:<shifted>;<Alt+Shift>u.
			if unshifted, isShifted := unshiftedPunct(rem[0]); isShifted {
				tk.AltCode = int(unshifted)
				tk.ShiftOptional = true
			}
			return tk, nil
		}
		return TriggerKey{}, fmt.Errorf("unsupported alt trigger key %q", spec)
	}

	// Combined modifiers (ctrl-shift-*, alt-shift-*, ctrl-alt-*) via CSI u / modifyOtherKeys
	switch rem {
	case "backslash":
		rem = `\`
	case "pipe", "bar":
		rem = "|"
	case "minus", "dash":
		rem = "-"
	}
	if len(rem) == 1 && rem[0] >= 0x20 && rem[0] <= 0x7e {
		lblKey := rem
		if rem[0] >= 'a' && rem[0] <= 'z' {
			lblKey = strings.ToUpper(rem)
		}
		var legacy []byte
		if hasAlt && hasShift && !hasCtrl && rem[0] >= 'a' && rem[0] <= 'z' {
			legacy = []byte{0x1b, rem[0] - 'a' + 'A'}
		}
		return TriggerKey{
			Label:     labelPrefix + lblKey,
			Legacy:    legacy,
			Codepoint: int(rem[0]),
			ModMask:   modMask,
		}, nil
	}

	return TriggerKey{}, fmt.Errorf("invalid trigger key %q (expected ctrl-<key>, alt-<key>, or none)", spec)
}

func unshiftedPunct(b byte) (byte, bool) {
	switch b {
	case '|':
		return '\\', true
	case '_':
		return '-', true
	case '+':
		return '=', true
	case '~':
		return '`', true
	case '!':
		return '1', true
	case '@':
		return '2', true
	case '#':
		return '3', true
	case '$':
		return '4', true
	case '%':
		return '5', true
	case '^':
		return '6', true
	case '&':
		return '7', true
	case '*':
		return '8', true
	case '(':
		return '9', true
	case ')':
		return '0', true
	case '{':
		return '[', true
	case '}':
		return ']', true
	case ':':
		return ';', true
	case '"':
		return '\'', true
	case '<':
		return ',', true
	case '>':
		return '.', true
	case '?':
		return '/', true
	default:
		return 0, false
	}
}

// Match scans a raw input chunk for the first occurrence of this trigger key.
// It checks legacy bytes, Kitty CSI u sequences, xterm modifyOtherKeys sequences,
// and CSI modified arrow sequences. Never buffers incomplete ESC bytes so bare Escape has zero lag.
func (tk TriggerKey) Match(chunk []byte) (before, matched, after []byte, ok bool) {
	if tk.Disabled || len(chunk) == 0 {
		return chunk, nil, nil, false
	}

	for i := 0; i < len(chunk); i++ {
		if end, ok := tk.matchAt(chunk[i:]); ok {
			return chunk[:i], chunk[i : i+end], chunk[i+end:], true
		}
		// Skip past complete CSI sequence so inner bytes aren't misread as legacy bytes.
		if chunk[i] == 0x1b && i+2 < len(chunk) && chunk[i+1] == '[' {
			if end := scanCSIEnd(chunk[i:]); end > 0 {
				i += end - 1
				continue
			}
		}
	}

	return chunk, nil, nil, false
}

func (tk TriggerKey) matchAt(seq []byte) (end int, ok bool) {
	if tk.Disabled || len(seq) == 0 {
		return 0, false
	}
	if seq[0] == 0x1b && len(seq) >= 3 && seq[1] == '[' {
		if end, isTrig := tk.matchCSI(seq); isTrig {
			return end, true
		}
		return 0, false
	}
	if len(tk.Legacy) > 0 && len(seq) >= len(tk.Legacy) && bytes.Equal(seq[:len(tk.Legacy)], tk.Legacy) {
		return len(tk.Legacy), true
	}
	return 0, false
}

func (tk TriggerKey) matchesCodepoint(cp int) bool {
	if cp == tk.Codepoint {
		return true
	}
	if tk.AltCode != 0 && cp == tk.AltCode {
		return true
	}
	if tk.Codepoint >= 'a' && tk.Codepoint <= 'z' && cp == tk.Codepoint-'a'+'A' {
		return true
	}
	return false
}

func (tk TriggerKey) matchesMod(cleanMod int) bool {
	if cleanMod == tk.ModMask {
		return true
	}
	if tk.ShiftOptional && cleanMod == tk.ModMask+1 {
		return true
	}
	return false
}

// matchCSI checks whether seq (starting with "\x1b[") is a Kitty CSI u,
// modifyOtherKeys, or modified CSI arrow sequence matching tk (ignoring key release).
func (tk TriggerKey) matchCSI(seq []byte) (end int, ok bool) {
	end = scanCSIEnd(seq)
	if end < 4 {
		return 0, false
	}
	final := seq[end-1]
	body := string(seq[2 : end-1])

	// Modified arrow keys: CSI 1 ; <mods>(:<event>)? <A|B|C|D>
	if tk.CSIFinal != 0 {
		if final != tk.CSIFinal {
			return 0, false
		}
		parts := strings.Split(body, ";")
		if len(parts) < 2 {
			return 0, false
		}
		if parts[0] != "1" && parts[0] != "" {
			return 0, false
		}
		modParts := strings.Split(parts[1], ":")
		modVal, err := strconv.Atoi(modParts[0])
		if err != nil {
			return 0, false
		}
		if len(modParts) >= 2 && modParts[1] == "3" {
			return 0, false
		}
		cleanMod := ((modVal - 1) &^ (64 | 128)) + 1
		if cleanMod == tk.ModMask {
			return end, true
		}
		return 0, false
	}

	switch final {
	case 'u':
		// Kitty keyboard protocol: <codepoint>(:<shifted>(:<base>))?;<mods>(:<event>)?u
		parts := strings.Split(body, ";")
		if len(parts) < 2 {
			return 0, false
		}
		modParts := strings.Split(parts[1], ":")
		modVal, err := strconv.Atoi(modParts[0])
		if err != nil {
			return 0, false
		}
		// Ignore key release events (:3).
		if len(modParts) >= 2 && modParts[1] == "3" {
			return 0, false
		}
		// Ignore CapsLock (64) / NumLock (128) bits in Kitty modifier mask.
		cleanMod := ((modVal - 1) &^ (64 | 128)) + 1
		if !tk.matchesMod(cleanMod) {
			return 0, false
		}

		cpParts := strings.Split(parts[0], ":")
		cp, err := strconv.Atoi(cpParts[0])
		if err != nil {
			return 0, false
		}
		// When ShiftOptional is set (e.g. alt-| with AltCode='\\'), only accept AltCode
		// with Shift if shifted codepoint matches tk.Codepoint (or if no Shift bit is set
		// for Ctrl+6 -> Ctrl+^).
		if cp == tk.Codepoint || (tk.Codepoint >= 'a' && tk.Codepoint <= 'z' && cp == tk.Codepoint-'a'+'A') {
			return end, true
		}
		// Check shifted codepoint (2nd subparam): e.g. 92:124;4u for Alt+Shift+\ = Alt+|
		if len(cpParts) >= 2 && cpParts[1] != "" {
			if shiftedCP, err := strconv.Atoi(cpParts[1]); err == nil && shiftedCP == tk.Codepoint {
				return end, true
			}
		}
		// Check base-layout codepoint (3rd subparam)
		if len(cpParts) >= 3 && cpParts[2] != "" {
			if baseCP, err := strconv.Atoi(cpParts[2]); err == nil && baseCP == tk.Codepoint {
				return end, true
			}
		}
		if tk.AltCode != 0 && cp == tk.AltCode {
			// For shifted punctuation like alt-| (AltCode='\\'), require Shift (cleanMod == ModMask+1)
			// so plain Alt+\ does NOT falsely trigger Alt+|! For ctrl-^ (AltCode='6'), allow both Ctrl+6 and Ctrl+Shift+6.
			if tk.ModMask == 3 && tk.ShiftOptional {
				if cleanMod == tk.ModMask+1 {
					return end, true
				}
				return 0, false
			}
			return end, true
		}

	case '~':
		// xterm modifyOtherKeys: 27;<mods>;<codepoint>~
		parts := strings.Split(body, ";")
		if len(parts) != 3 || parts[0] != "27" {
			return 0, false
		}
		modVal, err1 := strconv.Atoi(parts[1])
		cp, err2 := strconv.Atoi(parts[2])
		if err1 != nil || err2 != nil {
			return 0, false
		}
		if tk.matchesMod(modVal) {
			if cp == tk.Codepoint || (tk.Codepoint >= 'a' && tk.Codepoint <= 'z' && cp == tk.Codepoint-'a'+'A') {
				return end, true
			}
			if tk.AltCode != 0 && cp == tk.AltCode {
				if tk.ModMask == 3 && tk.ShiftOptional && modVal != tk.ModMask+1 {
					return 0, false
				}
				return end, true
			}
		}
	}

	return 0, false
}

// HotkeyAction identifies which interactive client action an in-band hotkey triggered.
type HotkeyAction int

const (
	HotkeyNone HotkeyAction = iota
	HotkeySwitcher
	HotkeyLastSession
	HotkeySplitVertical
	HotkeySplitHorizontal
	HotkeyUnsplit
	HotkeyFocusLeft
	HotkeyFocusRight
	HotkeyFocusUp
	HotkeyFocusDown
	HotkeyResizeLeft
	HotkeyResizeRight
	HotkeyResizeUp
	HotkeyResizeDown
)

// HotkeySet groups all interactive hotkeys checked on the stdin fast path.
type HotkeySet struct {
	Switcher   TriggerKey
	Last       TriggerKey
	SplitV     TriggerKey
	SplitH     TriggerKey
	Unsplit    TriggerKey
	FocusLeft  TriggerKey
	FocusRight TriggerKey
	FocusUp    TriggerKey
	FocusDown  TriggerKey

	// Built-in split-only divider resize keys (Alt+Shift+Arrows).
	ResizeLeft  TriggerKey
	ResizeRight TriggerKey
	ResizeUp    TriggerKey
	ResizeDown  TriggerKey
}

// DefaultResizeKeys populates Alt+Shift+Arrows for split-only divider resizing.
func (hs *HotkeySet) PopulateDefaultResizeKeys() {
	if hs.ResizeLeft.Label == "" && !hs.ResizeLeft.Disabled {
		hs.ResizeLeft, _ = ParseTriggerKey("alt-shift-left")
	}
	if hs.ResizeRight.Label == "" && !hs.ResizeRight.Disabled {
		hs.ResizeRight, _ = ParseTriggerKey("alt-shift-right")
	}
	if hs.ResizeUp.Label == "" && !hs.ResizeUp.Disabled {
		hs.ResizeUp, _ = ParseTriggerKey("alt-shift-up")
	}
	if hs.ResizeDown.Label == "" && !hs.ResizeDown.Disabled {
		hs.ResizeDown, _ = ParseTriggerKey("alt-shift-down")
	}
}

type hotkeyBinding struct {
	action HotkeyAction
	key    TriggerKey
}

// Match scans chunk for the earliest matching active hotkey. When splitActive is
// false, split-only hotkeys (Unsplit, Focus*, Resize*) are NOT intercepted so
// single-pane mode preserves maximum native terminal passthrough.
func (hs HotkeySet) Match(chunk []byte, splitActive bool) (action HotkeyAction, before, matched, after []byte, ok bool) {
	if len(chunk) == 0 {
		return HotkeyNone, chunk, nil, nil, false
	}

	var active [13]hotkeyBinding
	n := 0
	add := func(act HotkeyAction, tk TriggerKey) {
		if !tk.Disabled && (len(tk.Legacy) > 0 || tk.Codepoint != 0 || tk.CSIFinal != 0) {
			active[n] = hotkeyBinding{action: act, key: tk}
			n++
		}
	}
	add(HotkeySwitcher, hs.Switcher)
	add(HotkeyLastSession, hs.Last)
	add(HotkeySplitVertical, hs.SplitV)
	add(HotkeySplitHorizontal, hs.SplitH)
	if splitActive {
		add(HotkeyUnsplit, hs.Unsplit)
		add(HotkeyFocusLeft, hs.FocusLeft)
		add(HotkeyFocusRight, hs.FocusRight)
		add(HotkeyFocusUp, hs.FocusUp)
		add(HotkeyFocusDown, hs.FocusDown)
		add(HotkeyResizeLeft, hs.ResizeLeft)
		add(HotkeyResizeRight, hs.ResizeRight)
		add(HotkeyResizeUp, hs.ResizeUp)
		add(HotkeyResizeDown, hs.ResizeDown)
	}
	if n == 0 {
		return HotkeyNone, chunk, nil, nil, false
	}

	for i := 0; i < len(chunk); i++ {
		sub := chunk[i:]
		for j := 0; j < n; j++ {
			if end, hit := active[j].key.matchAt(sub); hit {
				return active[j].action, chunk[:i], chunk[i : i+end], chunk[i+end:], true
			}
		}
		if chunk[i] == 0x1b && i+2 < len(chunk) && chunk[i+1] == '[' {
			if end := scanCSIEnd(chunk[i:]); end > 0 {
				i += end - 1
				continue
			}
		}
	}
	return HotkeyNone, chunk, nil, nil, false
}

func scanCSIEnd(seq []byte) int {
	if len(seq) < 3 || seq[0] != 0x1b || seq[1] != '[' {
		return 0
	}
	for i := 2; i < len(seq); i++ {
		b := seq[i]
		if b >= 0x40 && b <= 0x7E {
			return i + 1
		}
		if b < 0x20 || b > 0x3F {
			return 0
		}
	}
	return 0
}
