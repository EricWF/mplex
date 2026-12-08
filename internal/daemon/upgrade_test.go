package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/protocol"
)

func TestSessionFreezeAndUnfreezePreservesKernelBufferedOutput(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "m.sock")
	d := New(sock)
	sess, err := newSession(d, "s1", "main", protocol.CreateReq{
		Cmd:  []string{"/bin/sh"},
		Size: protocol.WinSize{Rows: 24, Cols: 80},
	}, sock)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer sess.Kill()

	if err := sess.WriteInput([]byte("echo BEFORE_FREEZE\r")); err != nil {
		t.Fatalf("WriteInput before freeze: %v", err)
	}
	waitCaptured := func(want string) {
		t.Helper()
		dl := time.Now().Add(3 * time.Second)
		for time.Now().Before(dl) {
			_, lines, _ := sess.Capture(protocol.CaptureReq{})
			if strings.Contains(strings.Join(lines, "\n"), want) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		_, lines, _ := sess.Capture(protocol.CaptureReq{})
		t.Fatalf("timed out waiting for %q; captured:\n%s", want, strings.Join(lines, "\n"))
	}
	waitCaptured("BEFORE_FREEZE")

	// Freeze readLoop without closing ptmx.
	if ok := sess.FreezeForUpgrade(); !ok {
		t.Fatalf("FreezeForUpgrade returned false on live session")
	}

	// Write a command while frozen: kernel PTY must buffer output until unfreeze.
	if err := sess.WriteInput([]byte("echo WRITTEN_WHILE_FROZEN\r")); err != nil {
		t.Fatalf("WriteInput while frozen: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	_, linesWhileFrozen, _ := sess.Capture(protocol.CaptureReq{})
	if strings.Contains(strings.Join(linesWhileFrozen, "\n"), "WRITTEN_WHILE_FROZEN") {
		t.Fatalf("expected readLoop to be paused while frozen, but shadow VT already saw output")
	}

	// Snapshot while frozen and confirm VT state is captured cleanly.
	snap := sess.Snapshot()
	if snap.ID != "s1" || snap.Name != "main" || snap.PID <= 0 || snap.PtmxFD < 0 {
		t.Fatalf("unexpected session snapshot: %+v", snap)
	}

	// Unfreeze (simulating rollback after failed upgrade) and verify queued bytes arrive!
	sess.UnfreezeAfterFailedUpgrade()
	waitCaptured("WRITTEN_WHILE_FROZEN")
}

func TestResolveUpgradeBinaryRejectsInvalidTargets(t *testing.T) {
	tmp := t.TempDir()

	if _, err := resolveUpgradeBinary(filepath.Join(tmp, "missing")); err == nil {
		t.Fatalf("expected error for missing binary")
	}
	nonExec := filepath.Join(tmp, "plain.txt")
	if err := os.WriteFile(nonExec, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveUpgradeBinary(nonExec); err == nil {
		t.Fatalf("expected error for non-executable file")
	}
	if _, err := resolveUpgradeBinary("/bin/true"); err == nil {
		t.Fatalf("expected preflight error for /bin/true")
	}
}
