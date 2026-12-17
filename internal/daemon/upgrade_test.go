package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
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

	// Snapshot while frozen and confirm VT state & generation counter are captured cleanly.
	snap := sess.Snapshot()
	if snap.ID != "s1" || snap.Name != "main" || snap.PID <= 0 || snap.PtmxFD < 0 {
		t.Fatalf("unexpected session snapshot: %+v", snap)
	}
	if snap.Generation == 0 {
		t.Fatalf("expected non-zero snap.Generation after input/output, got 0")
	}
	if snap.Generation < snap.VT.Generation {
		t.Fatalf("snap.Generation (%d) < snap.VT.Generation (%d)", snap.Generation, snap.VT.Generation)
	}

	// Unfreeze (simulating rollback after failed upgrade) and verify queued bytes arrive!
	sess.UnfreezeAfterFailedUpgrade()
	waitCaptured("WRITTEN_WHILE_FROZEN")
}

func TestRestoreSessionGenerationCompatibility(t *testing.T) {
	// Upgrading from v0.6.0 produces a snapshot with Generation=0 and VT.Generation>0.
	// restoreSession must initialize session generation to at least VT.Generation.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	d := New(filepath.Join(t.TempDir(), "m.sock"))
	legacySnap := SessionSnapshot{
		ID:   "s1",
		Name: "legacy",
		PID:  1234,
		Size: protocol.WinSize{Rows: 24, Cols: 80},
		VT:   sessSnapshotWithVTGen(17),
	}
	restored, err := restoreSession(d, legacySnap, r)
	if err != nil {
		t.Fatalf("restoreSession(legacy): %v", err)
	}
	defer func() {
		_ = restored.wakeR.Close()
		_ = restored.wakeW.Close()
	}()
	if restored.generation != 17 {
		t.Fatalf("legacy restored generation = %d, want 17", restored.generation)
	}

	// Upgrading from v0.6.1+ preserves explicit Generation even when higher than VT.Generation.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	defer w2.Close()

	modernSnap := SessionSnapshot{
		ID:         "s2",
		Name:       "modern",
		PID:        1235,
		Size:       protocol.WinSize{Rows: 24, Cols: 80},
		Generation: 42,
		VT:         sessSnapshotWithVTGen(17),
	}
	restored2, err := restoreSession(d, modernSnap, r2)
	if err != nil {
		t.Fatalf("restoreSession(modern): %v", err)
	}
	defer func() {
		_ = restored2.wakeR.Close()
		_ = restored2.wakeW.Close()
	}()
	if restored2.generation != 42 {
		t.Fatalf("modern restored generation = %d, want 42", restored2.generation)
	}
}

func TestSessionSnapshotPreservesState(t *testing.T) {
	d := New(filepath.Join(t.TempDir(), "m.sock"))
	sess, err := newSession(d, "s1", "claude", protocol.CreateReq{
		Cmd:  []string{"/bin/sh"},
		Size: protocol.WinSize{Rows: 24, Cols: 80},
	}, d.socketPath)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer sess.Kill()

	info, err := sess.SetState("needs-input", "Approve Bash command", true)
	if err != nil {
		t.Fatalf("SetState: %v", err)
	}
	if info.State != protocol.SessionStateNeedsInput || info.StateMessage != "Approve Bash command" || !info.ClearOnInput || info.StateUpdatedAt == nil {
		t.Fatalf("unexpected SetState info: %+v", info)
	}

	if !sess.FreezeForUpgrade() {
		t.Fatalf("FreezeForUpgrade returned false")
	}
	snap := sess.Snapshot()
	if snap.State != protocol.SessionStateNeedsInput || snap.StateMessage != "Approve Bash command" || !snap.ClearOnInput || snap.StateUpdatedAt.IsZero() {
		t.Fatalf("Snapshot did not capture state: %+v", snap)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	restored, err := restoreSession(d, snap, r)
	if err != nil {
		t.Fatalf("restoreSession: %v", err)
	}
	defer func() {
		_ = restored.wakeR.Close()
		_ = restored.wakeW.Close()
	}()

	rInfo := restored.Info()
	if rInfo.State != protocol.SessionStateNeedsInput || rInfo.StateMessage != "Approve Bash command" || !rInfo.ClearOnInput || rInfo.StateUpdatedAt == nil {
		t.Fatalf("restored session lost state: %+v", rInfo)
	}
	if !rInfo.StateUpdatedAt.Equal(*info.StateUpdatedAt) {
		t.Fatalf("StateUpdatedAt changed across restore: got %v, want %v", rInfo.StateUpdatedAt, info.StateUpdatedAt)
	}

	sess.UnfreezeAfterFailedUpgrade()
}

func sessSnapshotWithVTGen(gen uint64) vt.TerminalSnapshot {
	term := vt.New(24, 80, 100)
	term.Generation = gen
	return term.Snapshot()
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
