package protocol

import (
	"fmt"
	"strings"
)

// KeyInputModes describes the target session's active VT keyboard input modes
// so programmatic sends encode keys accurately for modern TUIs (Claude Code,
// Neovim, Fish, Vim, fzf, etc.).
type KeyInputModes struct {
	AppCursorKeys   bool   // DEC ?1h (DECCKM)
	KittyFlags      uint32 // top of Kitty keyboard protocol stack
	ModifyOtherKeys int    // xterm CSI > 4 ; m
}

// EncodeSendKey parses a human-friendly key name (e.g. "enter", "shift-enter",
// "shift-tab", "alt-enter", "opt-left", "ctrl-c", "up", "f1", "^d", "c-c") into
// the byte sequence appropriate for the target session's active input modes.
func EncodeSendKey(spec string, modes KeyInputModes) ([]byte, error) {
	raw := strings.TrimSpace(strings.ToLower(spec))
	if raw == "" {
		return nil, fmt.Errorf("unknown key %q (try enter, shift-enter, tab, shift-tab, esc, up, down, ctrl-c, ctrl-d, ...)", spec)
	}
	s := strings.ReplaceAll(raw, "+", "-")

	// Parse shorthand prefixes: ^x -> ctrl-x, c-x -> ctrl-x, m-x/opt-x/option-x -> alt-x, s-x -> shift-x.
	var shift, alt, ctrl bool
	if strings.HasPrefix(s, "^") && len(s) == 2 {
		ctrl = true
		s = s[1:]
	} else {
		for {
			switch {
			case strings.HasPrefix(s, "ctrl-") && len(s) > len("ctrl-"):
				ctrl = true
				s = strings.TrimPrefix(s, "ctrl-")
			case strings.HasPrefix(s, "c-") && len(s) > len("c-"):
				ctrl = true
				s = strings.TrimPrefix(s, "c-")
			case strings.HasPrefix(s, "alt-") && len(s) > len("alt-"):
				alt = true
				s = strings.TrimPrefix(s, "alt-")
			case strings.HasPrefix(s, "opt-") && len(s) > len("opt-"):
				alt = true
				s = strings.TrimPrefix(s, "opt-")
			case strings.HasPrefix(s, "option-") && len(s) > len("option-"):
				alt = true
				s = strings.TrimPrefix(s, "option-")
			case strings.HasPrefix(s, "m-") && len(s) > len("m-"):
				alt = true
				s = strings.TrimPrefix(s, "m-")
			case strings.HasPrefix(s, "shift-") && len(s) > len("shift-"):
				shift = true
				s = strings.TrimPrefix(s, "shift-")
			case strings.HasPrefix(s, "s-") && len(s) > len("s-"):
				shift = true
				s = strings.TrimPrefix(s, "s-")
			default:
				goto parsedMods
			}
		}
	}
parsedMods:
	kittyDisambig := modes.KittyFlags&1 != 0
	kittyReportAll := modes.KittyFlags&8 != 0

	modCode := 1
	if shift {
		modCode += 1
	}
	if alt {
		modCode += 2
	}
	if ctrl {
		modCode += 4
	}
	hasMod := modCode > 1

	// Special named aliases that already imply Shift.
	if s == "btab" || s == "backtab" {
		shift = true
		s = "tab"
		modCode = 1
		if shift {
			modCode += 1
		}
		if alt {
			modCode += 2
		}
		if ctrl {
			modCode += 4
		}
		hasMod = true
	}

	switch s {
	case "enter", "return", "cr":
		if !hasMod {
			if kittyReportAll {
				return []byte("\x1b[13u"), nil
			}
			return []byte{'\r'}, nil
		}
		if kittyDisambig {
			return []byte(fmt.Sprintf("\x1b[13;%du", modCode)), nil
		}
		if shift && !alt && !ctrl {
			if modes.ModifyOtherKeys >= 1 {
				return []byte("\x1b[27;2;13~"), nil
			}
			return []byte("\x1b\r"), nil
		}
		if alt && !shift && !ctrl {
			return []byte("\x1b\r"), nil
		}
		if modes.ModifyOtherKeys >= 1 {
			return []byte(fmt.Sprintf("\x1b[27;%d;13~", modCode)), nil
		}
		return []byte(fmt.Sprintf("\x1b[13;%du", modCode)), nil

	case "lf", "newline":
		if !hasMod {
			return []byte{'\n'}, nil
		}
		return nil, fmt.Errorf("unsupported key %q", spec)

	case "tab":
		if !hasMod {
			if kittyReportAll {
				return []byte("\x1b[9u"), nil
			}
			return []byte{'\t'}, nil
		}
		if kittyDisambig {
			return []byte(fmt.Sprintf("\x1b[9;%du", modCode)), nil
		}
		if shift && !alt && !ctrl {
			return []byte("\x1b[Z"), nil
		}
		if alt && !shift && !ctrl {
			return []byte("\x1b\t"), nil
		}
		return []byte(fmt.Sprintf("\x1b[9;%du", modCode)), nil

	case "esc", "escape":
		if !hasMod {
			if kittyDisambig {
				return []byte("\x1b[27u"), nil
			}
			return []byte{0x1b}, nil
		}
		if kittyDisambig {
			return []byte(fmt.Sprintf("\x1b[27;%du", modCode)), nil
		}
		if alt && !shift && !ctrl {
			return []byte{0x1b, 0x1b}, nil
		}
		return []byte(fmt.Sprintf("\x1b[27;%du", modCode)), nil

	case "space", "spc":
		if !hasMod {
			return []byte{' '}, nil
		}
		if ctrl && !alt && !shift {
			return []byte{0x00}, nil
		}
		if kittyDisambig {
			return []byte(fmt.Sprintf("\x1b[32;%du", modCode)), nil
		}
		if alt && !ctrl && !shift {
			return []byte{0x1b, ' '}, nil
		}
		return []byte(fmt.Sprintf("\x1b[32;%du", modCode)), nil

	case "bs", "backspace", "bspace":
		if !hasMod {
			if kittyReportAll {
				return []byte("\x1b[127u"), nil
			}
			return []byte{0x7f}, nil
		}
		if kittyDisambig {
			return []byte(fmt.Sprintf("\x1b[127;%du", modCode)), nil
		}
		if alt && !ctrl && !shift {
			return []byte{0x1b, 0x7f}, nil
		}
		if ctrl && !alt && !shift {
			return []byte{0x08}, nil
		}
		return []byte(fmt.Sprintf("\x1b[127;%du", modCode)), nil

	case "up":
		return encodeCursorKey('A', modCode, modes), nil
	case "down":
		return encodeCursorKey('B', modCode, modes), nil
	case "right":
		return encodeCursorKey('C', modCode, modes), nil
	case "left":
		return encodeCursorKey('D', modCode, modes), nil
	case "home":
		return encodeCursorKey('H', modCode, modes), nil
	case "end":
		return encodeCursorKey('F', modCode, modes), nil

	case "ins", "insert":
		return encodeTildeKey(2, modCode), nil
	case "del", "delete":
		return encodeTildeKey(3, modCode), nil
	case "pgup", "pageup":
		return encodeTildeKey(5, modCode), nil
	case "pgdn", "pagedown":
		return encodeTildeKey(6, modCode), nil

	case "f1":
		return encodeSS3OrMod('P', modCode), nil
	case "f2":
		return encodeSS3OrMod('Q', modCode), nil
	case "f3":
		return encodeSS3OrMod('R', modCode), nil
	case "f4":
		return encodeSS3OrMod('S', modCode), nil
	case "f5":
		return encodeTildeKey(15, modCode), nil
	case "f6":
		return encodeTildeKey(17, modCode), nil
	case "f7":
		return encodeTildeKey(18, modCode), nil
	case "f8":
		return encodeTildeKey(19, modCode), nil
	case "f9":
		return encodeTildeKey(20, modCode), nil
	case "f10":
		return encodeTildeKey(21, modCode), nil
	case "f11":
		return encodeTildeKey(23, modCode), nil
	case "f12":
		return encodeTildeKey(24, modCode), nil
	}

	// Single-character Ctrl / Alt combinations (plus named Ctrl punctuation).
	if ctrl && !alt && !shift {
		switch s {
		case "@":
			return []byte{0x00}, nil
		case "[":
			if kittyDisambig {
				return []byte("\x1b[91;5u"), nil
			}
			return []byte{0x1b}, nil
		case "\\", "backslash":
			return []byte{0x1c}, nil
		case "]":
			return []byte{0x1d}, nil
		case "^", "6":
			return []byte{0x1e}, nil
		case "_", "/":
			return []byte{0x1f}, nil
		default:
			if len(s) == 1 && s[0] >= 'a' && s[0] <= 'z' {
				// Disambiguate ctrl-i (Tab) and ctrl-m (Enter) when Kitty keyboard protocol is active;
				// keep other ctrl-a..z as legacy bytes so kernel ISIG/VEOF (ctrl-c/d/z) stays reliable.
				if kittyDisambig && (s[0] == 'i' || s[0] == 'm') {
					return []byte(fmt.Sprintf("\x1b[%d;5u", s[0])), nil
				}
				return []byte{s[0] - 'a' + 1}, nil
			}
		}
		return nil, fmt.Errorf("unsupported key %q", spec)
	}

	if alt && !ctrl && !shift {
		if len(s) == 1 && s[0] >= 0x20 && s[0] <= 0x7e {
			return []byte{0x1b, s[0]}, nil
		}
		return nil, fmt.Errorf("unsupported key %q", spec)
	}

	if ctrl && alt && !shift {
		if len(s) == 1 && s[0] >= 'a' && s[0] <= 'z' {
			return []byte{0x1b, s[0] - 'a' + 1}, nil
		}
		return nil, fmt.Errorf("unsupported key %q", spec)
	}

	if hasMod {
		return nil, fmt.Errorf("unsupported key %q", spec)
	}
	return nil, fmt.Errorf("unknown key %q (try enter, shift-enter, tab, shift-tab, esc, up, down, ctrl-c, ctrl-d, ...)", spec)
}

func encodeCursorKey(final byte, modCode int, modes KeyInputModes) []byte {
	if modCode > 1 {
		return []byte(fmt.Sprintf("\x1b[1;%d%c", modCode, final))
	}
	if modes.AppCursorKeys && modes.KittyFlags&1 == 0 {
		return []byte{0x1b, 'O', final}
	}
	return []byte{0x1b, '[', final}
}

func encodeTildeKey(num, modCode int) []byte {
	if modCode > 1 {
		return []byte(fmt.Sprintf("\x1b[%d;%d~", num, modCode))
	}
	return []byte(fmt.Sprintf("\x1b[%d~", num))
}

func encodeSS3OrMod(final byte, modCode int) []byte {
	if modCode > 1 {
		return []byte(fmt.Sprintf("\x1b[1;%d%c", modCode, final))
	}
	return []byte{0x1b, 'O', final}
}
