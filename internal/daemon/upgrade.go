package daemon

import (
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

const (
	daemonSnapshotMagic   = "MPLEXSNAP"
	daemonSnapshotVersion = 1
)

type outerTermProfileSnapshot struct {
	Caps            vt.GraphicsCaps
	CapsCertain     bool
	CellW           int
	CellH           int
	CachedDA1       string
	CachedDA2       string
	CachedXTVersion string
	CachedOSC10     string
	CachedOSC11     string
	SnoopedKittyOK  bool
}

// DaemonSnapshot captures the full daemon state transferred across syscall.Exec
// during a zero-downtime live daemon upgrade.
type DaemonSnapshot struct {
	Magic           string
	SchemaVersion   int
	ListenerFD      int
	NextSessNum     uint64
	NextCliNum      uint64
	HadSession      bool
	AutoExitOnEmpty bool
	Outer           outerTermProfileSnapshot
	Sessions        []SessionSnapshot
}

func resolveUpgradeBinary(reqPath string) (string, error) {
	bin := strings.TrimSpace(reqPath)
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate daemon executable: %w", err)
		}
		bin = exe
	}
	// On Linux, if the running binary was replaced via rename (e.g. mplex update
	// or go install), /proc/self/exe has a " (deleted)" suffix.
	bin = strings.TrimSuffix(bin, " (deleted)")

	if abs, err := filepath.Abs(bin); err == nil {
		bin = abs
	}

	st, err := os.Stat(bin)
	if err != nil {
		return "", fmt.Errorf("target binary %q not accessible: %w", bin, err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("target binary %q is not a regular file", bin)
	}
	if st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("target binary %q is not executable", bin)
	}

	// Preflight check: verify the target binary executes and understands --restore-fd
	// before freezing any live sessions or touching the listening socket.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "daemon", "--check-restore")
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		if msg != "" {
			return "", fmt.Errorf("target binary %q failed live-upgrade preflight: %v (%s)", bin, err, msg)
		}
		return "", fmt.Errorf("target binary %q failed live-upgrade preflight: %v", bin, err)
	}
	if msg != "mplex-restore-ok" {
		return "", fmt.Errorf("target binary %q failed live-upgrade preflight: unexpected response %q", bin, msg)
	}
	return bin, nil
}

func (d *Daemon) handleUpgradeDaemonReq(c *ClientConn, req protocol.UpgradeDaemonReq) {
	if !d.upgrading.CompareAndSwap(false, true) {
		c.enqueueJSON(protocol.MsgUpgradeDaemonResp, protocol.UpgradeDaemonResp{
			Error: "daemon live upgrade already in progress",
		})
		return
	}

	targetBin, err := resolveUpgradeBinary(req.BinaryPath)
	if err != nil {
		d.upgrading.Store(false)
		c.enqueueJSON(protocol.MsgUpgradeDaemonResp, protocol.UpgradeDaemonResp{
			Error: err.Error(),
		})
		return
	}

	d.mu.RLock()
	liveCount := 0
	for _, s := range d.sessions {
		if !s.IsExited() {
			liveCount++
		}
	}
	d.mu.RUnlock()

	c.enqueueJSON(protocol.MsgUpgradeDaemonResp, protocol.UpgradeDaemonResp{
		Upgrading:   true,
		FromVersion: d.Version,
		BinaryPath:  targetBin,
		Sessions:    liveCount,
	})

	go d.performLiveExec(targetBin, c)
}

func (d *Daemon) performLiveExec(targetBin string, caller *ClientConn) {
	// Ensure caller gets its MsgUpgradeDaemonResp before we touch the listener.
	if caller != nil {
		caller.waitFlushed(300 * time.Millisecond)
	}
	d.freezing.Store(true)

	// Snapshot clients and stop any split compositors so no new composite frames
	// are enqueued after we freeze sessions and notify clients of the reload.
	d.mu.RLock()
	clients := make([]*ClientConn, 0, len(d.clients))
	for _, cli := range d.clients {
		clients = append(clients, cli)
	}
	sessions := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		if !s.IsExited() {
			sessions = append(sessions, s)
		}
	}
	d.mu.RUnlock()

	for _, cli := range clients {
		cli.stopCompositor()
	}

	// Freeze every live session's PTY reader loop without closing ptmx so any
	// further child output remains safely buffered in the kernel PTY queue.
	frozen := make([]*Session, 0, len(sessions))
	for _, s := range sessions {
		if s.FreezeForUpgrade() {
			frozen = append(frozen, s)
		}
	}

	var (
		lnFile     *os.File
		lnClosed   bool
		stateFile  *os.File
		clearedFDs []int
		notified   []*ClientConn
	)

	rollback := func() {
		for _, fd := range clearedFDs {
			unix.CloseOnExec(fd)
		}
		if stateFile != nil {
			_ = stateFile.Close()
		}
		var restoredLn net.Listener
		if lnFile != nil {
			if lnClosed {
				if rl, err := net.FileListener(lnFile); err == nil {
					if ul, ok := rl.(*net.UnixListener); ok {
						ul.SetUnlinkOnClose(true)
					}
					d.setListener(rl)
					restoredLn = rl
				}
			}
			_ = lnFile.Close()
		}
		for _, s := range frozen {
			s.UnfreezeAfterFailedUpgrade()
		}
		d.freezing.Store(false)
		d.upgrading.Store(false)
		if restoredLn != nil {
			select {
			case d.upgradeResumeCh <- restoredLn:
			default:
			}
		}
		// Close any clients that already received MsgDaemonReloading so they
		// immediately reconnect to the restored listener.
		for _, cli := range notified {
			cli.close()
		}
	}

	// Hand off the Unix listening socket without unlinking the socket path.
	// Closing ul before broadcasting MsgDaemonReloading guarantees that any
	// client attempting to reconnect queues in the kernel backlog on lnFile
	// and can only be accepted by the newly exec'd daemon.
	ln := d.getListener()
	ul, ok := ln.(*net.UnixListener)
	if !ok || ul == nil {
		rollback()
		return
	}
	ul.SetUnlinkOnClose(false)
	var err error
	lnFile, err = ul.File()
	if err != nil {
		ul.SetUnlinkOnClose(true)
		rollback()
		return
	}
	_ = ul.Close()
	lnClosed = true

	lnFD, err := rawFileFD(lnFile)
	if err != nil {
		rollback()
		return
	}

	// Build complete daemon + session + shadow VT snapshot.
	d.mu.RLock()
	outerSnap := outerTermProfileSnapshot{
		Caps:            d.outer.caps,
		CapsCertain:     d.outer.capsCertain,
		CellW:           d.outer.cellW,
		CellH:           d.outer.cellH,
		CachedDA1:       d.outer.cachedDA1,
		CachedDA2:       d.outer.cachedDA2,
		CachedXTVersion: d.outer.cachedXTVersion,
		CachedOSC10:     d.outer.cachedOSC10,
		CachedOSC11:     d.outer.cachedOSC11,
		SnoopedKittyOK:  d.outer.snoopedKittyOK,
	}
	hadSession := d.hadSession
	autoExit := d.AutoExitOnEmpty
	d.mu.RUnlock()

	snap := DaemonSnapshot{
		Magic:           daemonSnapshotMagic,
		SchemaVersion:   daemonSnapshotVersion,
		ListenerFD:      lnFD,
		NextSessNum:     atomic.LoadUint64(&d.nextSessNum),
		NextCliNum:      atomic.LoadUint64(&d.nextCliNum),
		HadSession:      hadSession,
		AutoExitOnEmpty: autoExit,
		Outer:           outerSnap,
		Sessions:        make([]SessionSnapshot, 0, len(frozen)),
	}
	for _, s := range frozen {
		snap.Sessions = append(snap.Sessions, s.Snapshot())
	}

	// Serialize snapshot into an unlinked 0600 file passed by FD across execve.
	stateDir := filepath.Dir(d.socketPath)
	stateFile, err = os.CreateTemp(stateDir, ".mplex-upgrade-*.bin")
	if err != nil {
		rollback()
		return
	}
	_ = os.Remove(stateFile.Name())

	if err := gob.NewEncoder(stateFile).Encode(&snap); err != nil {
		rollback()
		return
	}
	if _, err := stateFile.Seek(0, io.SeekStart); err != nil {
		rollback()
		return
	}

	stateFD, err := rawFileFD(stateFile)
	if err != nil {
		rollback()
		return
	}

	// Clear FD_CLOEXEC on every descriptor that must survive syscall.Exec.
	clearCloExec := func(fd int) error {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
			return err
		}
		clearedFDs = append(clearedFDs, fd)
		return nil
	}

	if err := clearCloExec(stateFD); err != nil {
		rollback()
		return
	}
	if err := clearCloExec(lnFD); err != nil {
		rollback()
		return
	}
	for _, s := range frozen {
		if err := clearCloExec(s.ptmxFD); err != nil {
			rollback()
			return
		}
	}

	// Now that the snapshot and inherited FDs are fully prepared, notify all
	// connected clients (other than the reload initiator) right before execve
	// so they seamlessly reconnect instead of treating EOF as a crash.
	notified = make([]*ClientConn, 0, len(clients))
	reloadEv := protocol.DaemonReloadingEvent{
		FromVersion: d.Version,
		TargetPath:  targetBin,
	}
	for _, cli := range clients {
		if cli == caller {
			continue
		}
		cli.enqueueJSON(protocol.MsgDaemonReloading, reloadEv)
		notified = append(notified, cli)
	}
	for _, cli := range notified {
		cli.waitFlushed(300 * time.Millisecond)
	}

	argv := []string{
		targetBin,
		"daemon",
		"--socket", d.socketPath,
		"--restore-fd", strconv.Itoa(stateFD),
	}

	// Replace this process image in-place (preserving PID, child waitpid parentage,
	// PTY master FDs, and the Unix socket listener + accept queue).
	_ = syscall.Exec(targetBin, argv, os.Environ())

	// Ensure Go GC cannot finalize any file descriptors before execve returns.
	runtime.KeepAlive(stateFile)
	runtime.KeepAlive(lnFile)
	runtime.KeepAlive(frozen)

	// Only reached if syscall.Exec failed.
	rollback()
}

// StartFromRestoreFD restores daemon state, live sessions, and the Unix socket
// listener from a serialized DaemonSnapshot file descriptor created by
// performLiveExec, then resumes serving client connections.
func (d *Daemon) StartFromRestoreFD(restoreFD int) error {
	if restoreFD < 0 {
		return errors.New("invalid restore fd")
	}
	unix.CloseOnExec(restoreFD)
	stateFile := os.NewFile(uintptr(restoreFD), "mplex-restore-state")
	if stateFile == nil {
		return fmt.Errorf("wrap restore fd %d", restoreFD)
	}
	defer func() { _ = stateFile.Close() }()

	var snap DaemonSnapshot
	if err := gob.NewDecoder(stateFile).Decode(&snap); err != nil {
		return fmt.Errorf("decode daemon snapshot: %w", err)
	}
	if snap.Magic != daemonSnapshotMagic {
		return fmt.Errorf("invalid daemon snapshot magic %q", snap.Magic)
	}
	if snap.SchemaVersion != daemonSnapshotVersion {
		return fmt.Errorf("unsupported daemon snapshot schema version %d", snap.SchemaVersion)
	}

	// Re-apply FD_CLOEXEC on all inherited FDs so future child shells never leak them.
	unix.CloseOnExec(snap.ListenerFD)
	for _, ss := range snap.Sessions {
		unix.CloseOnExec(ss.PtmxFD)
	}

	d.mu.Lock()
	atomic.StoreUint64(&d.nextSessNum, snap.NextSessNum)
	atomic.StoreUint64(&d.nextCliNum, snap.NextCliNum)
	d.hadSession = snap.HadSession
	d.AutoExitOnEmpty = snap.AutoExitOnEmpty
	d.outer = outerTermProfile{
		caps:            snap.Outer.Caps,
		capsCertain:     snap.Outer.CapsCertain,
		cellW:           snap.Outer.CellW,
		cellH:           snap.Outer.CellH,
		cachedDA1:       snap.Outer.CachedDA1,
		cachedDA2:       snap.Outer.CachedDA2,
		cachedXTVersion: snap.Outer.CachedXTVersion,
		cachedOSC10:     snap.Outer.CachedOSC10,
		cachedOSC11:     snap.Outer.CachedOSC11,
		snoopedKittyOK:  snap.Outer.SnoopedKittyOK,
	}

	restored := make([]*Session, 0, len(snap.Sessions))
	for _, ss := range snap.Sessions {
		ptmx := os.NewFile(uintptr(ss.PtmxFD), "/dev/ptmx")
		if ptmx == nil {
			continue
		}
		sess, err := restoreSession(d, ss, ptmx)
		if err != nil {
			_ = ptmx.Close()
			continue
		}
		d.sessions[sess.id] = sess
		restored = append(restored, sess)
	}
	d.mu.Unlock()

	// Start session goroutines after all sessions are registered in d.sessions.
	for _, sess := range restored {
		sess.startLoops()
	}

	lnFile := os.NewFile(uintptr(snap.ListenerFD), "mplex-listener")
	if lnFile == nil {
		return fmt.Errorf("wrap listener fd %d", snap.ListenerFD)
	}
	ln, err := net.FileListener(lnFile)
	_ = lnFile.Close()
	if err != nil {
		return fmt.Errorf("restore unix listener: %w", err)
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(true)
	}
	d.setListener(ln)
	return d.acceptLoop(ln)
}
