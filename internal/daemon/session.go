package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

const (
	defaultScrollback      = 10000
	maxPTYWriteChunk       = 256
	defaultEnterPaceDelay  = 35 * time.Millisecond
	maxEnterPaceDelay      = 2 * time.Second
	syncCaptureWaitCap     = 50 * time.Millisecond
	interactiveWriteCap    = 250 * time.Millisecond
	programmaticWriteCap   = 5 * time.Second
	focusEventWriteCap     = 100 * time.Millisecond
	queryReplyWriteCap     = 250 * time.Millisecond
)

// SessionSnapshot captures the complete serializable state of a live Session
// for zero-downtime in-place daemon upgrade via syscall.Exec.
type SessionSnapshot struct {
	ID             string
	Name           string
	PID            int
	PtmxFD         int
	CreatedAt      time.Time
	InitialCwd     string
	Size           protocol.WinSize
	Generation     uint64
	LastSeenGen    uint64
	LastSeenBell   uint64
	LastActiveAt   time.Time
	State          string
	StateMessage   string
	StateUpdatedAt time.Time
	ClearOnInput   bool
	VT             vt.TerminalSnapshot
}

// Session owns a single persistent PTY shell/process and its shadow VT emulator.
type Session struct {
	id         string
	daemon     *Daemon
	ptmx       *os.File
	ptmxFD     int
	wakeR      *os.File
	wakeW      *os.File
	wakeRFD    int
	cmd        *exec.Cmd
	pid        int
	createdAt  time.Time
	initialCwd string

	mu              sync.Mutex
	ptmxWriteMu     sync.Mutex
	name            string
	vt              *vt.Terminal
	size            protocol.WinSize
	generation      uint64
	client          *ClientConn
	composited      bool
	followers       map[*ClientConn]struct{}
	paused          bool
	pausedGen       uint64
	wasInAltAtPause bool
	lastSeenGen     uint64
	lastSeenBell    uint64
	lastActiveAt    time.Time
	state           string
	stateMessage    string
	stateUpdatedAt  time.Time
	clearOnInput    bool
	syncDoneCh      chan struct{}
	exited          bool
	exitCode        int

	queryReplyCh chan []byte
	done         chan struct{}
	readDone     chan struct{}
	readDoneOnce sync.Once
	waitDone     chan struct{}
	lastReadUnix atomic.Int64
	closing      atomic.Bool
	frozen       atomic.Bool
	freezeMu     sync.Mutex
	freezeDone   chan struct{}
	closeOnce    sync.Once
	killOnce     sync.Once
}

func rawFileFD(f *os.File) (int, error) {
	if f == nil {
		return -1, errors.New("nil file")
	}
	sc, err := f.SyscallConn()
	if err != nil {
		return int(f.Fd()), nil
	}
	rawFD := -1
	if err := sc.Control(func(fd uintptr) {
		rawFD = int(fd)
	}); err != nil {
		return -1, err
	}
	return rawFD, nil
}

func newSession(d *Daemon, id, name string, req protocol.CreateReq, socketPath string) (*Session, error) {
	rows := int(req.Size.Rows)
	cols := int(req.Size.Cols)
	if rows <= 0 {
		rows = 24
	}
	if cols <= 0 {
		cols = 80
	}
	scrollback := req.Scrollback
	if scrollback <= 0 {
		scrollback = defaultScrollback
	}

	var argv []string
	if len(req.Cmd) > 0 {
		argv = req.Cmd
	} else {
		shell := req.Shell
		if shell == "" {
			shell = lookupEnv(req.Env, "SHELL")
		}
		if shell == "" {
			shell = os.Getenv("SHELL")
		}
		if shell == "" {
			shell = "/bin/sh"
		}
		argv = []string{shell}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cwd := req.Cwd
	if cwd == "" {
		if home, err := os.UserHomeDir(); err == nil {
			cwd = home
		}
	}
	if cwd != "" {
		if st, err := os.Stat(cwd); err == nil && st.IsDir() {
			cmd.Dir = cwd
		}
	}

	env := buildSessionEnv(req.Env, id, name, socketPath)
	cmd.Env = env

	var profile outerTermProfile
	if d != nil {
		profile = d.snapshotOuterProfile()
	}

	xPixel := req.Size.XPixel
	yPixel := req.Size.YPixel
	if xPixel == 0 || yPixel == 0 {
		cw := profile.cellW
		if cw <= 0 {
			cw = 10
		}
		ch := profile.cellH
		if ch <= 0 {
			ch = 20
		}
		if xPixel == 0 {
			xPixel = uint16(min(cols*cw, 65535))
		}
		if yPixel == 0 {
			yPixel = uint16(min(rows*ch, 65535))
		}
	}

	winSize := &pty.Winsize{
		Rows: uint16(rows),
		Cols: uint16(cols),
		X:    xPixel,
		Y:    yPixel,
	}

	ptmx, err := pty.StartWithSize(cmd, winSize)
	if err != nil {
		return nil, fmt.Errorf("start pty: %w", err)
	}

	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		return nil, fmt.Errorf("create wakeup pipe: %w", err)
	}
	ptmxFD, err := rawFileFD(ptmx)
	if err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		_ = ptmx.Close()
		return nil, fmt.Errorf("inspect pty fd: %w", err)
	}
	wakeRFD, err := rawFileFD(wakeR)
	if err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		_ = ptmx.Close()
		return nil, fmt.Errorf("inspect wakeup pipe fd: %w", err)
	}
	_ = unix.SetNonblock(ptmxFD, true)
	_ = unix.SetNonblock(wakeRFD, true)

	termVT := vt.New(rows, cols, scrollback)
	termVT.SetPixelSize(int(xPixel), int(yPixel))
	envCaps, envCertain := vt.DetectGraphicsCaps("", "", req.Env)
	if envCertain {
		termVT.Caps = envCaps
	} else if profile.capsCertain {
		termVT.Caps = profile.caps
	} else {
		termVT.Caps = vt.DefaultGraphicsCaps()
	}
	if !envCertain || (profile.capsCertain && envCaps == profile.caps) {
		termVT.CachedDA1 = profile.cachedDA1
		termVT.CachedDA2 = profile.cachedDA2
		termVT.CachedXTVersion = profile.cachedXTVersion
	}
	termVT.CachedOSC10 = profile.cachedOSC10
	termVT.CachedOSC11 = profile.cachedOSC11

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}

	now := time.Now()
	s := &Session{
		id:           id,
		daemon:       d,
		ptmx:         ptmx,
		ptmxFD:       ptmxFD,
		wakeR:        wakeR,
		wakeW:        wakeW,
		wakeRFD:      wakeRFD,
		cmd:          cmd,
		pid:          pid,
		createdAt:    now,
		initialCwd:   cwd,
		name:         name,
		vt:           termVT,
		size:         protocol.WinSize{Rows: uint16(rows), Cols: uint16(cols), XPixel: xPixel, YPixel: yPixel},
		followers:    make(map[*ClientConn]struct{}),
		lastActiveAt: now,
		queryReplyCh: make(chan []byte, 64),
		done:         make(chan struct{}),
		readDone:     make(chan struct{}),
		waitDone:     make(chan struct{}),
	}

	s.startLoops()
	return s, nil
}

// restoreSession reconstructs a live Session after an in-place daemon execve
// from a SessionSnapshot and its inherited PTY master file descriptor.
func restoreSession(d *Daemon, snap SessionSnapshot, ptmx *os.File) (*Session, error) {
	if ptmx == nil {
		return nil, errors.New("nil restored ptmx")
	}
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create wakeup pipe: %w", err)
	}
	ptmxFD, err := rawFileFD(ptmx)
	if err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		return nil, fmt.Errorf("inspect restored pty fd: %w", err)
	}
	wakeRFD, err := rawFileFD(wakeR)
	if err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		return nil, fmt.Errorf("inspect wakeup pipe fd: %w", err)
	}
	_ = unix.SetNonblock(ptmxFD, true)
	_ = unix.SetNonblock(wakeRFD, true)

	termVT := vt.RestoreTerminal(snap.VT)
	gen := snap.Generation
	if termVT.Generation > gen {
		gen = termVT.Generation
	}
	s := &Session{
		id:           snap.ID,
		daemon:       d,
		ptmx:         ptmx,
		ptmxFD:       ptmxFD,
		wakeR:        wakeR,
		wakeW:        wakeW,
		wakeRFD:      wakeRFD,
		pid:          snap.PID,
		createdAt:    snap.CreatedAt,
		initialCwd:   snap.InitialCwd,
		name:         snap.Name,
		vt:           termVT,
		size:         snap.Size,
		generation:   gen,
		followers:    make(map[*ClientConn]struct{}),
		lastSeenGen:    snap.LastSeenGen,
		lastSeenBell:   snap.LastSeenBell,
		lastActiveAt:   snap.LastActiveAt,
		state:          snap.State,
		stateMessage:   snap.StateMessage,
		stateUpdatedAt: snap.StateUpdatedAt,
		clearOnInput:   snap.ClearOnInput,
		queryReplyCh:   make(chan []byte, 64),
		done:         make(chan struct{}),
		readDone:     make(chan struct{}),
		waitDone:     make(chan struct{}),
	}

	return s, nil
}

func (s *Session) startLoops() {
	go s.queryReplyLoop()
	go s.readLoop()
	go s.waitLoop()
}

// FreezeForUpgrade pauses the session's PTY reader loop without closing ptmx,
// so any subsequent child output stays safely buffered in the kernel PTY queue
// until the exec'd daemon resumes reading. Returns false if the session already
// exited before freezing.
func (s *Session) FreezeForUpgrade() bool {
	s.freezeMu.Lock()
	if s.closing.Load() {
		s.freezeMu.Unlock()
		return false
	}
	ack := make(chan struct{})
	s.freezeDone = ack
	s.frozen.Store(true)
	s.freezeMu.Unlock()

	if s.wakeW != nil {
		_, _ = s.wakeW.Write([]byte{1})
	}

	select {
	case <-ack:
		return !s.IsExited()
	case <-s.readDone:
		return false
	}
}

// UnfreezeAfterFailedUpgrade resumes a previously frozen session's PTY reader
// loop when an upgrade attempt aborts before execve.
func (s *Session) UnfreezeAfterFailedUpgrade() {
	s.freezeMu.Lock()
	defer s.freezeMu.Unlock()
	if !s.frozen.Load() || s.closing.Load() || s.IsExited() {
		s.frozen.Store(false)
		return
	}
	// Drain any wakeup bytes from the non-blocking pipe before restarting poll.
	var drain [64]byte
	for {
		n, err := unix.Read(s.wakeRFD, drain[:])
		if n <= 0 || err != nil {
			break
		}
	}
	s.freezeDone = nil
	s.frozen.Store(false)
	go s.readLoop()
}

// Snapshot serializes the session's metadata and full shadow VT state.
// Must be called after FreezeForUpgrade succeeds.
func (s *Session) Snapshot() SessionSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SessionSnapshot{
		ID:           s.id,
		Name:         s.name,
		PID:          s.pid,
		PtmxFD:       s.ptmxFD,
		CreatedAt:    s.createdAt,
		InitialCwd:   s.initialCwd,
		Size:         s.size,
		Generation:   s.generation,
		LastSeenGen:    s.lastSeenGen,
		LastSeenBell:   s.lastSeenBell,
		LastActiveAt:   s.lastActiveAt,
		State:          s.state,
		StateMessage:   s.stateMessage,
		StateUpdatedAt: s.stateUpdatedAt,
		ClearOnInput:   s.clearOnInput,
		VT:             s.vt.Snapshot(),
	}
}

func (s *Session) closeIO() {
	s.closeOnce.Do(func() {
		s.closing.Store(true)
		close(s.done)
		if s.wakeW != nil {
			_ = s.wakeW.Close()
		}
		if !s.frozen.Load() {
			<-s.readDone
		}
		s.ptmxWriteMu.Lock()
		if s.ptmx != nil {
			_ = s.ptmx.Close()
		}
		s.ptmxWriteMu.Unlock()
		if s.wakeR != nil {
			_ = s.wakeR.Close()
		}
	})
}

func lookupEnv(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			val = strings.TrimPrefix(kv, prefix)
		}
	}
	return val
}

func buildSessionEnv(clientEnv []string, id, name, socketPath string) []string {
	base := clientEnv
	if len(base) == 0 {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+6)
	hasGoodTerm := false
	hasColorTerm := false
	hasLocale := false
	for _, kv := range base {
		if strings.HasPrefix(kv, "MPLEX_SESSION=") ||
			strings.HasPrefix(kv, "MPLEX_SESSION_ID=") ||
			strings.HasPrefix(kv, "MPLEX_SOCKET=") ||
			strings.HasPrefix(kv, "MPLEX_CLIENT_ID=") {
			continue
		}
		if strings.HasPrefix(kv, "TERM=") {
			val := strings.TrimSpace(strings.TrimPrefix(kv, "TERM="))
			if val == "" || val == "dumb" {
				// Replace empty/dumb TERM (common in GUI-launched macOS MCP hosts) with xterm-256color.
				continue
			}
			hasGoodTerm = true
		}
		if strings.HasPrefix(kv, "COLORTERM=") && strings.TrimSpace(strings.TrimPrefix(kv, "COLORTERM=")) != "" {
			hasColorTerm = true
		}
		if strings.HasPrefix(kv, "LANG=") || strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LC_CTYPE=") {
			if _, v, ok := strings.Cut(kv, "="); ok && strings.TrimSpace(v) != "" {
				hasLocale = true
			}
		}
		out = append(out, kv)
	}
	if !hasGoodTerm {
		out = append(out, "TERM=xterm-256color")
	}
	if !hasColorTerm {
		out = append(out, "COLORTERM=truecolor")
	}
	if !hasLocale && runtime.GOOS == "darwin" {
		out = append(out, "LC_CTYPE=UTF-8")
	}
	out = append(out,
		"MPLEX_SESSION="+name,
		"MPLEX_SESSION_ID="+id,
		"MPLEX_SOCKET="+socketPath,
	)
	return out
}

func (s *Session) queryReplyLoop() {
	for {
		select {
		case <-s.done:
			return
		case reply := <-s.queryReplyCh:
			if len(reply) > 0 && !s.frozen.Load() && !s.closing.Load() {
				s.ptmxWriteMu.Lock()
				s.mu.Lock()
				canWrite := !s.exited && !s.frozen.Load() && !s.closing.Load()
				s.mu.Unlock()
				if canWrite {
					_, _ = s.writePTY(reply, queryReplyWriteCap)
				}
				s.ptmxWriteMu.Unlock()
			}
		}
	}
}

func (s *Session) readLoop() {
	pausedForUpgrade := false
	defer func() {
		if pausedForUpgrade {
			s.freezeMu.Lock()
			ch := s.freezeDone
			s.freezeDone = nil
			s.freezeMu.Unlock()
			if ch != nil {
				close(ch)
			}
		} else {
			s.readDoneOnce.Do(func() { close(s.readDone) })
		}
	}()
	buf := make([]byte, 32*1024)
	for {
		if s.frozen.Load() {
			pausedForUpgrade = true
			return
		}
		if s.closing.Load() {
			return
		}

		pfds := []unix.PollFd{
			{Fd: int32(s.ptmxFD), Events: unix.POLLIN},
			{Fd: int32(s.wakeRFD), Events: unix.POLLIN},
		}
		nPoll, pollErr := unix.Poll(pfds, -1)
		if pollErr != nil {
			if errors.Is(pollErr, unix.EINTR) {
				continue
			}
			return
		}
		if nPoll == 0 {
			continue
		}
		if s.frozen.Load() {
			pausedForUpgrade = true
			return
		}
		if s.closing.Load() {
			return
		}
		if pfds[1].Revents != 0 {
			if pfds[1].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				return
			}
			var drain [64]byte
			_, _ = unix.Read(s.wakeRFD, drain[:])
			continue
		}
		if pfds[0].Revents&unix.POLLNVAL != 0 {
			return
		}
		if pfds[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR) == 0 {
			continue
		}

		n, err := unix.Read(s.ptmxFD, buf)
		if n > 0 {
			s.lastReadUnix.Store(time.Now().UnixNano())
			chunk := make([]byte, n)
			copy(chunk, buf[:n])

			s.mu.Lock()
			if s.exited {
				s.mu.Unlock()
				return
			}
			if s.client == nil || s.paused || s.composited {
				s.vt.OnQueryReply = func(reply []byte) {
					cp := append([]byte(nil), reply...)
					select {
					case s.queryReplyCh <- cp:
					default:
					}
				}
			} else {
				s.vt.OnQueryReply = nil
			}
			if s.client != nil && !s.paused && s.composited {
				clipClient := s.client
				s.vt.OnClipboard = func(seq []byte) {
					cp := append([]byte(nil), seq...)
					clipClient.enqueueFrame(protocol.MsgStdout, cp)
				}
			} else {
				s.vt.OnClipboard = nil
			}
			prevTitle := s.vt.Title
			s.vt.Write(chunk)
			newTitle := s.vt.Title
			if !s.vt.SyncOutput && s.syncDoneCh != nil {
				close(s.syncDoneCh)
				s.syncDoneCh = nil
			}
			s.generation++
			s.lastActiveAt = time.Now()
			client := s.client
			paused := s.paused
			composited := s.composited
			markOuterKitty := false
			notifyComposite := false
			var titleUpdateClient *ClientConn
			var titleUpdateVal string
			if client != nil && !paused {
				if composited {
					notifyComposite = true
				} else {
					s.lastSeenGen = s.vt.Generation
					s.lastSeenBell = s.vt.BellCount
					markOuterKitty = s.vt.HasKittyGraphics()
					if newTitle != prevTitle {
						titleUpdateClient = client
						titleUpdateVal = newTitle
					}
					client.enqueueFrame(protocol.MsgStdout, chunk)
				}
			}
			for f := range s.followers {
				f.enqueueFrame(protocol.MsgStdout, chunk)
			}
			s.mu.Unlock()
			if markOuterKitty {
				client.setOuterHasKitty(true)
			}
			if titleUpdateClient != nil {
				titleUpdateClient.setOuterTitle(titleUpdateVal)
			}
			if notifyComposite {
				client.notifyCompositeDirty()
			}
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				continue
			}
			// On Linux PTY masters, EIO indicates the slave side closed (normal process exit).
			return
		}
		if n == 0 {
			// EOF on macOS PTY masters when the slave side closes.
			return
		}
	}
}

func (s *Session) waitPID(pid int) int {
	for {
		var ws unix.WaitStatus
		_, err := unix.Wait4(pid, &ws, 0, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.ECHILD) {
				// Process already reaped or not a direct child: wait until PTY closes.
				<-s.readDone
				return 0
			}
			return 1
		}
		if ws.Exited() {
			return ws.ExitStatus()
		}
		if ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return 0
	}
}

func (s *Session) waitLoop() {
	exitCode := 0
	if s.cmd != nil {
		if err := s.cmd.Wait(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = 1
			}
		}
	} else if s.pid > 0 {
		exitCode = s.waitPID(s.pid)
	}
	close(s.waitDone)

	// Allow readLoop to finish draining any buffered PTY output written right
	// before the session leader exited. When no background child holds the slave
	// PTY fd open, ptmx.Read hits EIO/EOF almost immediately. If a descendant
	// keeps the slave fd open, stop waiting once output goes idle (or after a
	// short hard cap) so exiting the shell never hangs the client window.
	const (
		drainIdleTimeout = 50 * time.Millisecond
		drainMaxTimeout  = 500 * time.Millisecond
	)
	drainDeadline := time.Now().Add(drainMaxTimeout)
	for {
		select {
		case <-s.readDone:
			goto drained
		case <-time.After(drainIdleTimeout):
			// Never tear down the PTY while a live daemon upgrade is freezing
			// sessions for syscall.Exec; if exec succeeds this goroutine is
			// replaced, and if exec fails it will unfreeze and resume draining.
			if s.frozen.Load() {
				continue
			}
			last := time.Unix(0, s.lastReadUnix.Load())
			if time.Now().After(drainDeadline) || time.Since(last) >= drainIdleTimeout {
				// A lingering child still holds the slave PTY open: send SIGHUP to
				// the session process group and close the PTY master to tear down.
				if s.pid > 0 {
					_ = syscall.Kill(-s.pid, syscall.SIGHUP)
				}
				s.closeIO()
				select {
				case <-s.readDone:
				case <-time.After(50 * time.Millisecond):
				}
				goto drained
			}
		}
	}

drained:
	s.closeIO()

	s.mu.Lock()
	s.exited = true
	s.exitCode = exitCode
	if s.syncDoneCh != nil {
		close(s.syncDoneCh)
		s.syncDoneCh = nil
	}
	client := s.client
	name := s.name
	s.client = nil
	s.composited = false
	followers := make([]*ClientConn, 0, len(s.followers))
	for f := range s.followers {
		followers = append(followers, f)
	}
	clear(s.followers)
	s.mu.Unlock()

	// Remove the exited session from the daemon BEFORE notifying clients so a
	// client calling rc.List() on MsgSessionExited never sees the dead session.
	s.daemon.removeSession(s.id)

	exitEv := protocol.SessionExitedEvent{
		SessionID:   s.id,
		SessionName: name,
		ExitCode:    exitCode,
	}
	if client != nil {
		client.clearSession(s)
		client.clearSplitSession(s)
		client.enqueueJSON(protocol.MsgSessionExited, exitEv)
	}
	for _, f := range followers {
		f.clearFollowed(s)
		f.enqueueJSON(protocol.MsgSessionExited, exitEv)
	}
}

// ErrGenerationMismatch is returned when a guarded send observes that the
// session's generation counter moved before the write could occur.
var ErrGenerationMismatch = errors.New("session generation changed")

// WriteInput writes raw bytes from the attached client directly to the PTY.
func (s *Session) WriteInput(data []byte) error {
	_, err := s.writeInput(data, nil, false, true)
	return err
}

// SendInput writes raw bytes to the PTY, optionally requiring the session's
// generation counter to equal *ifGeneration under the session lock. If the
// generation moved, nothing is written and ErrGenerationMismatch is returned.
func (s *Session) SendInput(data []byte, ifGeneration *uint64) (protocol.SessionInfo, error) {
	return s.writeInput(data, ifGeneration, true, false)
}

func (s *Session) keyInputModesLocked() protocol.KeyInputModes {
	var kittyFlags uint32
	if act := s.vt.Active(); act != nil && len(act.KittyStack) > 0 {
		kittyFlags = act.KittyStack[len(act.KittyStack)-1]
	}
	return protocol.KeyInputModes{
		AppCursorKeys:   s.vt.AppCursorKeys,
		KittyFlags:      kittyFlags,
		ModifyOtherKeys: s.vt.ModifyOtherKeys,
	}
}

// SendStructured executes a structured SendReq against the session, encoding
// PreKeys, Keys, and Enter using the session's live VT keyboard modes,
// optionally wrapping Text in bracketed paste (?2004h), and pacing a trailing
// Enter separately from preceding text so TUIs do not treat it as a paste burst.
func (s *Session) SendStructured(req protocol.SendReq) (protocol.SessionInfo, int, error) {
	s.ptmxWriteMu.Lock()
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return protocol.SessionInfo{}, 0, errors.New("session has exited")
	}
	if req.IfGeneration != nil && s.generation != *req.IfGeneration {
		cur := s.generation
		info := s.infoLocked()
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return info, 0, fmt.Errorf("%w (expected %d, current %d)", ErrGenerationMismatch, *req.IfGeneration, cur)
	}

	modes := s.keyInputModesLocked()
	bracketedPaste := s.vt.BracketedPaste

	var mainBuf bytes.Buffer
	for _, ks := range req.PreKeys {
		b, err := protocol.EncodeSendKey(ks, modes)
		if err != nil {
			s.mu.Unlock()
			s.ptmxWriteMu.Unlock()
			return protocol.SessionInfo{}, 0, err
		}
		mainBuf.Write(b)
	}
	if len(req.Data) > 0 {
		mainBuf.Write(req.Data)
	}
	if req.Text != "" {
		if req.Paste && bracketedPaste {
			// Strip embedded paste-end marker so pasted text cannot escape bracketed paste.
			clean := strings.ReplaceAll(req.Text, "\x1b[201~", "")
			mainBuf.WriteString("\x1b[200~")
			mainBuf.WriteString(clean)
			mainBuf.WriteString("\x1b[201~")
		} else {
			mainBuf.WriteString(req.Text)
		}
	}
	for _, ks := range req.Keys {
		b, err := protocol.EncodeSendKey(ks, modes)
		if err != nil {
			s.mu.Unlock()
			s.ptmxWriteMu.Unlock()
			return protocol.SessionInfo{}, 0, err
		}
		mainBuf.Write(b)
	}

	var enterBytes []byte
	if req.Enter {
		var err error
		enterBytes, err = protocol.EncodeSendKey("enter", modes)
		if err != nil {
			s.mu.Unlock()
			s.ptmxWriteMu.Unlock()
			return protocol.SessionInfo{}, 0, err
		}
	}

	mainBytes := mainBuf.Bytes()
	if len(mainBytes) == 0 && len(enterBytes) == 0 {
		info := s.infoLocked()
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return info, 0, nil
	}

	s.generation++
	s.lastActiveAt = time.Now()
	s.mu.Unlock()

	totalWritten := 0
	var writeErr error
	if len(mainBytes) > 0 {
		n, err := s.writePTY(mainBytes, programmaticWriteCap)
		totalWritten += n
		writeErr = err
	}
	if writeErr == nil && len(enterBytes) > 0 {
		if len(mainBytes) > 0 {
			delay := defaultEnterPaceDelay
			if req.EnterDelayMs != nil {
				ms := *req.EnterDelayMs
				if ms < 0 {
					ms = 0
				}
				if d := time.Duration(ms) * time.Millisecond; d > maxEnterPaceDelay {
					delay = maxEnterPaceDelay
				} else {
					delay = d
				}
			}
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-s.done:
					timer.Stop()
					s.ptmxWriteMu.Unlock()
					return protocol.SessionInfo{}, totalWritten, errors.New("session closed")
				}
			}
		}
		n, err := s.writePTY(enterBytes, programmaticWriteCap)
		totalWritten += n
		writeErr = err
	}
	s.ptmxWriteMu.Unlock()

	if writeErr != nil {
		return protocol.SessionInfo{}, totalWritten, writeErr
	}
	return s.Info(), totalWritten, nil
}

// writePTY writes data to the non-blocking PTY master fd in small chunks
// (maxPTYWriteChunk bytes) with POLLOUT waiting and a bounded timeout so macOS's
// 1024-byte PTY input buffer neither drops bytes on large pastes nor deadlocks
// the daemon if a child stops reading stdin.
func (s *Session) writePTY(data []byte, timeout time.Duration) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	deadline := time.Now().Add(timeout)
	written := 0
	for written < len(data) {
		if s.closing.Load() {
			return written, errors.New("session closed")
		}
		chunk := data[written:]
		if len(chunk) > maxPTYWriteChunk {
			chunk = chunk[:maxPTYWriteChunk]
		}
		n, err := unix.Write(s.ptmxFD, chunk)
		if n > 0 {
			written += n
		}
		if err == nil {
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			rem := time.Until(deadline)
			if rem <= 0 {
				return written, fmt.Errorf("pty write timed out after %d/%d bytes (child not reading input)", written, len(data))
			}
			waitMs := int(rem / time.Millisecond)
			if waitMs > 50 {
				waitMs = 50
			}
			if waitMs < 1 {
				waitMs = 1
			}
			pfds := []unix.PollFd{{Fd: int32(s.ptmxFD), Events: unix.POLLOUT}}
			nPoll, pErr := unix.Poll(pfds, waitMs)
			if pErr != nil && !errors.Is(pErr, unix.EINTR) {
				return written, pErr
			}
			if nPoll > 0 && pfds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
				return written, syscall.EIO
			}
			if nPoll > 0 && pfds[0].Revents&unix.POLLOUT != 0 {
				// Tiny backoff prevents spin if XNU reports POLLOUT transiently before accepting a chunk.
				time.Sleep(2 * time.Millisecond)
			}
			continue
		}
		return written, err
	}
	return written, nil
}

func (s *Session) writeInput(data []byte, ifGeneration *uint64, wantInfo, fromInteractiveClient bool) (protocol.SessionInfo, error) {
	if len(data) == 0 && ifGeneration == nil {
		return protocol.SessionInfo{}, nil
	}

	s.ptmxWriteMu.Lock()
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return protocol.SessionInfo{}, errors.New("session has exited")
	}
	if ifGeneration != nil && s.generation != *ifGeneration {
		cur := s.generation
		var info protocol.SessionInfo
		if wantInfo {
			info = s.infoLocked()
		}
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return info, fmt.Errorf("%w (expected %d, current %d)", ErrGenerationMismatch, *ifGeneration, cur)
	}
	if len(data) == 0 {
		var info protocol.SessionInfo
		if wantInfo {
			info = s.infoLocked()
		}
		s.mu.Unlock()
		s.ptmxWriteMu.Unlock()
		return info, nil
	}

	var notifyDirtyClient *ClientConn
	if fromInteractiveClient && s.clearOnInput && s.state != "" && isHumanKeyboardInput(data) {
		s.state = ""
		s.stateMessage = ""
		s.stateUpdatedAt = time.Time{}
		s.clearOnInput = false
		if s.client != nil && s.composited {
			notifyDirtyClient = s.client
		}
	}

	var snooped outerTermProfile
	hasSnooped := false
	if fromInteractiveClient {
		s.vt.SnoopClientInput(data)
		if s.daemon != nil {
			snooped = outerTermProfile{
				caps:            s.vt.Caps,
				cellW:           s.vt.CellWidth,
				cellH:           s.vt.CellHeight,
				cachedDA1:       s.vt.CachedDA1,
				cachedDA2:       s.vt.CachedDA2,
				cachedXTVersion: s.vt.CachedXTVersion,
				cachedOSC10:     s.vt.CachedOSC10,
				cachedOSC11:     s.vt.CachedOSC11,
			}
			if s.vt.Graphics != nil {
				snooped.snoopedKittyOK = s.vt.Graphics.SnoopedKittyOK
			}
			hasSnooped = snooped.cachedDA1 != "" || snooped.cachedDA2 != "" ||
				snooped.cachedXTVersion != "" || snooped.cachedOSC10 != "" ||
				snooped.cachedOSC11 != "" || snooped.snoopedKittyOK ||
				snooped.cellW > 0 || snooped.cellH > 0
		}
	}
	s.generation++
	s.lastActiveAt = time.Now()
	s.mu.Unlock()

	timeout := programmaticWriteCap
	if fromInteractiveClient {
		timeout = interactiveWriteCap
	}
	_, err := s.writePTY(data, timeout)
	s.ptmxWriteMu.Unlock()

	if notifyDirtyClient != nil {
		notifyDirtyClient.notifyCompositeDirty()
	}
	if hasSnooped {
		s.daemon.observeSnoopedProfile(snooped)
	}
	if err != nil {
		return protocol.SessionInfo{}, err
	}
	if wantInfo {
		return s.Info(), nil
	}
	return protocol.SessionInfo{}, nil
}

// isHumanKeyboardInput reports whether data contains interactive user input
// rather than consisting solely of terminal focus events (\x1b[I, \x1b[O),
// mouse hover/motion or release reports, or automatic terminal capability/query
// replies (DA, CPR/DSR, DECRPM, OSC/DCS/APC).
func isHumanKeyboardInput(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	i := 0
	for i < len(data) {
		if data[i] != 0x1b || i+1 >= len(data) {
			return true
		}
		switch data[i+1] {
		case '[':
			// Focus-in (\x1b[I) and focus-out (\x1b[O) events are not human keystrokes.
			if i+2 < len(data) && (data[i+2] == 'I' || data[i+2] == 'O') {
				i += 3
				continue
			}
			// Legacy X10/normal mouse report: ESC [ M <cb> <cx> <cy>
			if i+5 < len(data) && data[i+2] == 'M' {
				cb := int(data[i+3]) - 32
				if cb >= 0 && (cb&32 != 0 || cb&3 == 3) {
					// Motion (bit 5) or button release (low bits == 3) is not keyboard input.
					i += 6
					continue
				}
				return true
			}
			// Scan CSI sequence: ESC [ <params 0x30-0x3f>* <intermediates 0x20-0x2f>* <final 0x40-0x7e>
			j := i + 2
			paramStart := j
			for j < len(data) && data[j] >= 0x30 && data[j] <= 0x3f {
				j++
			}
			params := data[paramStart:j]
			interStart := j
			for j < len(data) && data[j] >= 0x20 && data[j] <= 0x2f {
				j++
			}
			inter := data[interStart:j]
			if j >= len(data) || data[j] < 0x40 || data[j] > 0x7e {
				return true
			}
			final := data[j]
			if isTerminalCSIReply(params, inter, final) || isNonInteractiveSGRMouse(params, inter, final) {
				i = j + 1
				continue
			}
			return true

		case ']':
			// OSC reply terminated by BEL (\x07) or ST (\x1b\\).
			end := findOSCOrSTEnd(data, i+2, true)
			if end < 0 {
				return true
			}
			i = end
			continue

		case 'P', '_':
			// DCS (e.g. XTVERSION \x1bP>|...) or APC (e.g. Kitty ack \x1b_G...) terminated by ST (\x1b\\).
			end := findOSCOrSTEnd(data, i+2, false)
			if end < 0 {
				return true
			}
			i = end
			continue

		default:
			return true
		}
	}
	return false
}

// isNonInteractiveSGRMouse reports whether a CSI sequence is an SGR mouse
// motion/hover event (\x1b[<Cb;Cx;CyM with Cb&32 != 0) or mouse release (\x1b[<...m).
func isNonInteractiveSGRMouse(params, inter []byte, final byte) bool {
	if len(inter) != 0 || len(params) < 2 || params[0] != '<' {
		return false
	}
	if final == 'm' {
		return true
	}
	if final != 'M' {
		return false
	}
	rest := string(params[1:])
	cbStr, _, ok := strings.Cut(rest, ";")
	if !ok {
		return false
	}
	cb, err := strconv.Atoi(cbStr)
	return err == nil && cb >= 0 && (cb&32) != 0
}

func isTerminalCSIReply(params, inter []byte, final byte) bool {
	hasPrivate := len(params) > 0 && (params[0] == '?' || params[0] == '>' || params[0] == '=')
	switch final {
	case 'c':
		return hasPrivate // DA1 (\x1b[?...c) / DA2 (\x1b[>...c)
	case 'R', 'n':
		return len(inter) == 0 // CPR (\x1b[row;colR) / DSR (\x1b[0n)
	case 'y':
		return len(inter) == 1 && inter[0] == '$' // DECRPM (\x1b[?...$y)
	case 'u':
		return len(params) > 0 && params[0] == '?' // Kitty keyboard query reply (\x1b[?<flags>u)
	case 'S':
		return len(params) > 0 && params[0] == '?' // XTSMGRAPHICS reply (\x1b[?...S)
	case 't':
		return len(inter) == 0 && len(params) > 0 && params[0] >= '0' && params[0] <= '9' // XTWINOPS report
	default:
		return false
	}
}

func findOSCOrSTEnd(data []byte, start int, allowBEL bool) int {
	for j := start; j < len(data); j++ {
		if allowBEL && data[j] == '\a' {
			return j + 1
		}
		if data[j] == 0x1b && j+1 < len(data) && data[j+1] == '\\' {
			return j + 2
		}
	}
	return -1
}

// Resize updates PTY window size (including pixel dimensions) and reflows the shadow VT.
func (s *Session) Resize(sz protocol.WinSize) {
	if sz.Rows == 0 || sz.Cols == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resizeLocked(sz)
}

func (s *Session) resizeLocked(sz protocol.WinSize) {
	if sz.Rows == 0 || sz.Cols == 0 {
		return
	}
	if sz.XPixel == 0 || sz.YPixel == 0 {
		cw := s.vt.CellWidthPx()
		ch := s.vt.CellHeightPx()
		if sz.XPixel == 0 {
			sz.XPixel = uint16(min(int(sz.Cols)*cw, 65535))
		}
		if sz.YPixel == 0 {
			sz.YPixel = uint16(min(int(sz.Rows)*ch, 65535))
		}
	}
	if sz == s.size {
		return
	}
	s.size = sz
	_ = pty.Setsize(s.ptmx, &pty.Winsize{
		Rows: sz.Rows,
		Cols: sz.Cols,
		X:    sz.XPixel,
		Y:    sz.YPixel,
	})
	s.vt.ResizeWithPixels(int(sz.Rows), int(sz.Cols), int(sz.XPixel), int(sz.YPixel))
	s.generation++
	if s.client != nil && !s.paused {
		s.lastSeenGen = s.vt.Generation
	}
}

// Attach atomically attaches client to this session, resizes if needed, builds
// the full synchronized replay, and enqueues MsgAttachResp + MsgReplay strictly
// before any subsequent MsgStdout frames.
func (s *Session) Attach(c *ClientConn, sz protocol.WinSize, replayLines int) (protocol.SessionInfo, error) {
	clearOuterKitty := c.outerHasKitty()

	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return protocol.SessionInfo{}, errors.New("session has exited")
	}

	prevClient := s.client
	if prevClient != nil && prevClient != c {
		s.client = nil
		s.composited = false
		s.paused = false
		s.flushPendingQueriesLocked()
		prevClient.clearSession(s)
		prevClient.clearSplitSession(s)
		prevClient.enqueueJSON(protocol.MsgDetached, protocol.DetachedEvent{
			Reason:      fmt.Sprintf("session %q attached by another client", s.name),
			Stolen:      true,
			SessionID:   s.id,
			SessionName: s.name,
		})
	}

	if sz.Rows > 0 && sz.Cols > 0 {
		s.resizeLocked(sz)
		c.setSize(sz)
	}

	if replayLines <= 0 {
		replayLines = defaultScrollback
	}
	replay := s.vt.BuildReplayWithOptions(vt.ReplayOptions{
		MaxScrollbackLines: replayLines,
		ClearOuterKitty:    clearOuterKitty,
	})
	hasKitty := s.vt.HasKittyGraphics()
	inAlt := s.vt.InAltScreen
	s.client = c
	s.composited = false
	s.paused = false
	s.vt.OnQueryReply = nil
	s.vt.OnClipboard = nil
	s.lastSeenGen = s.vt.Generation
	s.lastSeenBell = s.vt.BellCount
	s.lastActiveAt = time.Now()
	c.setAttachedSessionMeta(s.id, s.name, s.vt.Title)
	info := s.infoLocked()

	c.enqueueJSON(protocol.MsgAttachResp, protocol.AttachResp{
		Session:     info,
		InAltScreen: inAlt,
	})
	c.enqueueFrame(protocol.MsgReplay, replay)
	s.mu.Unlock()

	c.setOuterHasKitty(hasKitty)
	return info, nil
}

// IsExited reports whether this session's child process has already terminated.
func (s *Session) IsExited() bool {
	s.mu.Lock()
	exited := s.exited
	s.mu.Unlock()
	return exited
}

func (s *Session) flushPendingQueriesLocked() {
	if s.vt.PendingDA1 {
		s.vt.PendingDA1 = false
		reply := []byte(s.vt.DefaultDA1Reply())
		select {
		case s.queryReplyCh <- reply:
		default:
		}
	}
	if kittyReply := s.vt.FlushPendingKittyQuery(); kittyReply != "" {
		select {
		case s.queryReplyCh <- []byte(kittyReply):
		default:
		}
	}
}

// AttachComposited attaches client c to this session as one pane of a split
// layout, resizing the PTY/VT to the pane dimensions and enabling daemon-side
// query replies and OSC 52 clipboard passthrough.
func (s *Session) AttachComposited(c *ClientConn, sz protocol.WinSize) (protocol.SessionInfo, error) {
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return protocol.SessionInfo{}, errors.New("session has exited")
	}

	prevClient := s.client
	if prevClient != nil && prevClient != c {
		s.client = nil
		s.composited = false
		s.paused = false
		s.flushPendingQueriesLocked()
		prevClient.clearSession(s)
		prevClient.clearSplitSession(s)
		prevClient.enqueueJSON(protocol.MsgDetached, protocol.DetachedEvent{
			Reason:      fmt.Sprintf("session %q attached by another client", s.name),
			Stolen:      true,
			SessionID:   s.id,
			SessionName: s.name,
		})
	}

	if sz.Rows > 0 && sz.Cols > 0 {
		s.resizeLocked(sz)
	}

	s.client = c
	s.composited = true
	s.paused = false
	s.flushPendingQueriesLocked()
	s.lastActiveAt = time.Now()
	info := s.infoLocked()
	s.mu.Unlock()
	return info, nil
}

// RenderPane captures a composited pane render snapshot + session metadata under s.mu.
func (s *Session) RenderPane(rows, cols, scrollOffset int, sel *vt.PaneSelection, markSeen bool) (vt.PaneSnapshot, protocol.SessionInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if markSeen {
		s.lastSeenGen = s.vt.Generation
		s.lastSeenBell = s.vt.BellCount
	}
	snap := s.vt.RenderPane(rows, cols, scrollOffset, sel)
	info := s.infoLocked()
	return snap, info
}

// ExtractPaneSelection extracts selected text from the session's shadow VT.
func (s *Session) ExtractPaneSelection(rows, cols, scrollOffset int, sel vt.PaneSelection) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vt.ExtractPaneSelection(rows, cols, scrollOffset, sel)
}

// SendFocusEvent sends CSI I (focus-in) or CSI O (focus-out) to the PTY when
// the session has FocusEvents (?1004) enabled.
func (s *Session) SendFocusEvent(focused bool) {
	s.ptmxWriteMu.Lock()
	defer s.ptmxWriteMu.Unlock()
	s.mu.Lock()
	wants := !s.exited && s.vt.FocusEvents
	if wants {
		s.generation++
	}
	s.mu.Unlock()
	if !wants {
		return
	}
	if focused {
		_, _ = s.writePTY([]byte("\x1b[I"), focusEventWriteCap)
	} else {
		_, _ = s.writePTY([]byte("\x1b[O"), focusEventWriteCap)
	}
}

// Detach disconnects client if it is currently attached to this session.
func (s *Session) Detach(c *ClientConn) {
	s.mu.Lock()
	if s.client == c {
		if !s.paused {
			s.lastSeenGen = s.vt.Generation
			s.lastSeenBell = s.vt.BellCount
		}
		s.client = nil
		s.composited = false
		s.paused = false
		s.vt.OnClipboard = nil
		s.flushPendingQueriesLocked()
	}
	s.mu.Unlock()
}

// Follow registers c as a read-only live follower of this session without
// detaching, resizing, or otherwise affecting any attached interactive client.
// MsgFollowResp (and an optional initial history snapshot) are enqueued
// atomically under s.mu strictly before any subsequent live MsgStdout frames.
func (s *Session) Follow(c *ClientConn, req protocol.FollowReq) (protocol.SessionInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.exited {
		return protocol.SessionInfo{}, errors.New("session has exited")
	}
	if s.followers == nil {
		s.followers = make(map[*ClientConn]struct{})
	}
	s.followers[c] = struct{}{}
	info := s.infoLocked()

	c.enqueueJSON(protocol.MsgFollowResp, protocol.FollowResp{
		Session: info,
	})

	if req.IncludeHistory {
		lines := s.vt.Capture(vt.CaptureOptions{
			IncludeScrollback: true,
			ANSI:              true,
			JoinWrapped:       true,
			MaxLines:          req.Lines,
		})
		for len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > 0 {
			snapshot := strings.Join(lines, "\n") + "\n"
			c.enqueueFrame(protocol.MsgStdout, []byte(snapshot))
		}
	}

	return info, nil
}

// Unfollow removes c from this session's read-only followers.
func (s *Session) Unfollow(c *ClientConn) {
	s.mu.Lock()
	delete(s.followers, c)
	s.mu.Unlock()
}

// SetPaused pauses/unpauses live stdout streaming while the client displays the switcher UI.
// Returns true if the session currently has Kitty graphics that may need alt-screen clearing.
func (s *Session) SetPaused(c *ClientConn, paused bool) bool {
	s.mu.Lock()
	hasKitty := s.vt.HasKittyGraphics()
	if s.client == c {
		if paused && !s.paused {
			s.paused = true
			s.pausedGen = s.vt.Generation
			s.wasInAltAtPause = s.vt.InAltScreen
			s.lastSeenGen = s.vt.Generation
			s.lastSeenBell = s.vt.BellCount
			s.flushPendingQueriesLocked()
		} else if !paused {
			s.paused = false
			s.lastSeenGen = s.vt.Generation
			s.lastSeenBell = s.vt.BellCount
		}
	}
	s.mu.Unlock()
	return hasKitty
}

// Restore resumes live streaming after canceling the switcher. If the screen did
// not change and is on the main buffer, emits only mode restoration (zero redraw).
// Otherwise atomically emits a full synchronized replay.
func (s *Session) Restore(c *ClientConn, req protocol.RestoreReq) error {
	clearOuterKitty := c.outerHasKitty()

	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return errors.New("session has exited")
	}
	if s.client != c {
		s.mu.Unlock()
		return errors.New("client is not attached to this session")
	}

	normSize := req.Size
	if normSize.Rows > 0 && normSize.Cols > 0 {
		if normSize.XPixel == 0 {
			normSize.XPixel = uint16(min(int(normSize.Cols)*s.vt.CellWidthPx(), 65535))
		}
		if normSize.YPixel == 0 {
			normSize.YPixel = uint16(min(int(normSize.Rows)*s.vt.CellHeightPx(), 65535))
		}
	}
	sizeChanged := normSize.Rows > 0 && normSize.Cols > 0 && normSize != s.size
	if sizeChanged {
		s.resizeLocked(normSize)
		c.setSize(normSize)
	}

	needReplay := req.ForceReplay ||
		sizeChanged ||
		s.vt.InAltScreen ||
		s.wasInAltAtPause ||
		s.vt.Generation != s.pausedGen

	s.paused = false
	s.lastSeenGen = s.vt.Generation
	s.lastSeenBell = s.vt.BellCount
	s.lastActiveAt = time.Now()
	c.setAttachedSessionMeta(s.id, s.name, s.vt.Title)
	info := s.infoLocked()
	hasKitty := s.vt.HasKittyGraphics()

	var payload []byte
	if needReplay {
		lines := req.ReplayLines
		if lines <= 0 {
			lines = defaultScrollback
		}
		payload = s.vt.BuildReplayWithOptions(vt.ReplayOptions{
			MaxScrollbackLines: lines,
			ClearOuterKitty:    clearOuterKitty,
		})
	} else {
		payload = s.vt.BuildModeRestore()
	}

	c.enqueueJSON(protocol.MsgRestoreResp, protocol.RestoreResp{
		Replayed:    needReplay,
		InAltScreen: s.vt.InAltScreen,
		Session:     &info,
	})
	c.enqueueFrame(protocol.MsgReplay, payload)
	s.mu.Unlock()

	if needReplay {
		c.setOuterHasKitty(hasKitty)
	}
	return nil
}

// Preview returns ANSI-styled preview lines of the session's active screen.
func (s *Session) Preview(rows, cols int) ([]string, bool) {
	lines, _, _, inAlt := s.PreviewScrolled(rows, cols, 0)
	return lines, inAlt
}

// PreviewScrolled returns ANSI-styled preview lines scrolled up by scrollOffset
// lines into scrollback when on the main screen, plus total lines and clamped offset.
func (s *Session) PreviewScrolled(rows, cols, scrollOffset int) (lines []string, totalLines int, actualOffset int, inAlt bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines, totalLines, actualOffset = s.vt.RenderPreviewScrolled(rows, cols, scrollOffset)
	return lines, totalLines, actualOffset, s.vt.InAltScreen
}

// Capture extracts the session's screen (and optionally scrollback) as plain or ANSI lines.
// If the TUI is mid-frame inside synchronized output (?2026h), Capture briefly waits
// (up to 50ms) for ?2026l so callers never observe a half-cleared torn screen.
func (s *Session) Capture(req protocol.CaptureReq) (protocol.SessionInfo, []string, bool) {
	s.mu.Lock()
	if s.vt.SyncOutput && !s.exited {
		if s.syncDoneCh == nil {
			s.syncDoneCh = make(chan struct{})
		}
		waitCh := s.syncDoneCh
		s.mu.Unlock()
		timer := time.NewTimer(syncCaptureWaitCap)
		select {
		case <-waitCh:
			timer.Stop()
		case <-s.done:
			timer.Stop()
		case <-timer.C:
		}
		s.mu.Lock()
	}
	defer s.mu.Unlock()
	lines := s.vt.Capture(vt.CaptureOptions{
		IncludeScrollback: req.IncludeScrollback,
		ANSI:              req.ANSI,
		JoinWrapped:       !req.RawWrap,
		MaxLines:          req.Lines,
	})
	return s.infoLocked(), lines, s.vt.InAltScreen
}

// Info returns a snapshot of session metadata, enriched with live Linux /proc foreground info.
func (s *Session) Info() protocol.SessionInfo {
	s.mu.Lock()
	info := s.infoLocked()
	s.mu.Unlock()
	return info
}

func (s *Session) infoLocked() protocol.SessionInfo {
	pid := s.pid
	fgPID, fgCmd, procCwd := inspectForegroundProc(s.ptmx, pid)
	cwd := procCwd
	if cwd == "" {
		cwd = s.vt.Cwd
	}
	if cwd == "" {
		cwd = s.initialCwd
	}

	var attachedBy string
	var clientInfo *protocol.ClientInfo
	if s.client != nil {
		attachedBy = s.client.id
		clientInfo = s.client.infoSnapshot()
	}

	var unreadOutput, hasBell bool
	if s.client == nil || s.paused || s.composited {
		unreadOutput = s.vt.Generation > s.lastSeenGen
		hasBell = s.vt.BellCount > s.lastSeenBell
	}

	var stateUpdatedAt *time.Time
	if !s.stateUpdatedAt.IsZero() {
		ts := s.stateUpdatedAt
		stateUpdatedAt = &ts
	}

	return protocol.SessionInfo{
		ID:             s.id,
		Name:           s.name,
		PID:            pid,
		FgPID:          fgPID,
		FgCommand:      fgCmd,
		Cwd:            cwd,
		Title:          s.vt.Title,
		State:          s.state,
		StateMessage:   s.stateMessage,
		StateUpdatedAt: stateUpdatedAt,
		ClearOnInput:   s.clearOnInput,
		Rows:           s.vt.Rows(),
		Cols:           s.vt.Cols(),
		InAltScreen:    s.vt.InAltScreen,
		Attached:       s.client != nil,
		AttachedBy:     attachedBy,
		Client:         clientInfo,
		CreatedAt:      s.createdAt,
		LastActiveAt:   s.lastActiveAt,
		Scrollback:     len(s.vt.Main.Scrollback),
		Generation:     s.generation,
		UnreadOutput:   unreadOutput,
		HasBell:        hasBell,
	}
}

// SetState updates or clears the session's agent/attention state (working,
// needs_input, idle, or "" to clear) with an optional short detail message and
// optional auto-clear-on-human-input behavior.
func (s *Session) SetState(rawState, message string, clearOnInput bool) (protocol.SessionInfo, error) {
	norm, err := protocol.NormalizeSessionState(rawState)
	if err != nil {
		return protocol.SessionInfo{}, err
	}
	msg := protocol.SanitizeStateMessage(message)

	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return protocol.SessionInfo{}, errors.New("session has exited")
	}
	if norm == protocol.SessionStateNone {
		s.state = ""
		s.stateMessage = ""
		s.stateUpdatedAt = time.Time{}
		s.clearOnInput = false
	} else {
		s.state = norm
		s.stateMessage = msg
		s.stateUpdatedAt = time.Now()
		s.clearOnInput = clearOnInput
	}
	var notifyClient *ClientConn
	if s.client != nil && s.composited {
		notifyClient = s.client
	}
	info := s.infoLocked()
	s.mu.Unlock()

	if notifyClient != nil {
		notifyClient.notifyCompositeDirty()
	}
	return info, nil
}

func (s *Session) Rename(newName string) {
	s.mu.Lock()
	s.name = newName
	c := s.client
	s.mu.Unlock()
	if c != nil {
		c.onSessionRenamed(s.id, newName)
	}
}

// Kill terminates the session's process group cleanly, escalating from SIGHUP
// to SIGTERM and SIGKILL if the process ignores hangup signals.
func (s *Session) Kill() {
	if s.pid > 0 {
		pid := s.pid
		// Send SIGHUP to the entire foreground/session process group.
		_ = syscall.Kill(-pid, syscall.SIGHUP)
		_ = syscall.Kill(pid, syscall.SIGHUP)

		s.killOnce.Do(func() {
			go func() {
				select {
				case <-s.waitDone:
					return
				case <-time.After(100 * time.Millisecond):
					select {
					case <-s.waitDone:
						return
					default:
					}
					_ = syscall.Kill(-pid, syscall.SIGTERM)
					_ = syscall.Kill(pid, syscall.SIGTERM)
				}
				select {
				case <-s.waitDone:
					return
				case <-time.After(300 * time.Millisecond):
					select {
					case <-s.waitDone:
						return
					default:
					}
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}()
		})
	}
	s.closeIO()
}
