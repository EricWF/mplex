package client

import "github.com/EricWF/mplex/internal/protocol"

// ParseSendKey parses a human-friendly key name (e.g. "enter", "shift-enter",
// "shift-tab", "ctrl-c", "up", "alt-x", "opt-left", "f1", "^d", "c-c") into the
// default terminal byte sequence to write to a PTY.
func ParseSendKey(spec string) ([]byte, error) {
	return protocol.EncodeSendKey(spec, protocol.KeyInputModes{})
}
