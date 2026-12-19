package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/vt"
)

const maxClientQueueBytes = 32 * 1024 * 1024

type outerTermProfile struct {
	caps            vt.GraphicsCaps
	capsCertain     bool
	cellW           int
	cellH           int
	cachedDA1       string
	cachedDA2       string
	cachedXTVersion string
	cachedOSC10     string
	cachedOSC11     string
	snoopedKittyOK  bool
}

// Daemon manages all persistent sessions and client Unix socket connections.
type Daemon struct {
	socketPath      string
	listenerMu      sync.Mutex
	listener        net.Listener
	AutoExitOnEmpty bool
	Version         string

	mu          sync.RWMutex
	sessions    map[string]*Session
	clients     map[string]*ClientConn
	outer       outerTermProfile
	hadSession  bool
	nextSessNum uint64
	nextCliNum  uint64

	closed          atomic.Bool
	closedCh        chan struct{}
	upgrading       atomic.Bool
	freezing        atomic.Bool
	upgradeResumeCh chan net.Listener
}

// DefaultSocketPath returns $MPLEX_SOCKET or $XDG_RUNTIME_DIR/mplex/mplex.sock
// (falling back to /tmp/mplex-<uid>/mplex.sock so macOS stays short under the
// 104-byte sun_path limit and consistent across GUI terminals and SSH).
func DefaultSocketPath() string {
	if p := os.Getenv("MPLEX_SOCKET"); p != "" {
		return p
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "mplex", "mplex.sock")
	}
	return filepath.Join("/tmp", fmt.Sprintf("mplex-%d", os.Getuid()), "mplex.sock")
}

// New creates a new Daemon bound to socketPath.
func New(socketPath string) *Daemon {
	return &Daemon{
		socketPath: socketPath,
		sessions:   make(map[string]*Session),
		clients:    make(map[string]*ClientConn),
		outer: outerTermProfile{
			caps: vt.DefaultGraphicsCaps(),
		},
		closedCh:        make(chan struct{}),
		upgradeResumeCh: make(chan net.Listener, 1),
	}
}

func (d *Daemon) setListener(ln net.Listener) {
	d.listenerMu.Lock()
	d.listener = ln
	d.listenerMu.Unlock()
}

func (d *Daemon) getListener() net.Listener {
	d.listenerMu.Lock()
	ln := d.listener
	d.listenerMu.Unlock()
	return ln
}

func (d *Daemon) snapshotOuterProfile() outerTermProfile {
	d.mu.RLock()
	p := d.outer
	d.mu.RUnlock()
	return p
}

func (d *Daemon) observeClientHello(req protocol.HelloReq) {
	if !req.Interactive {
		return
	}
	caps, certain := vt.DetectGraphicsCaps(req.Term, req.TermProgram, nil)
	d.mu.Lock()
	if req.Size.XPixel > 0 && req.Size.Cols > 0 {
		if cw := int(req.Size.XPixel) / int(req.Size.Cols); cw > 0 {
			d.outer.cellW = cw
		}
	}
	if req.Size.YPixel > 0 && req.Size.Rows > 0 {
		if ch := int(req.Size.YPixel) / int(req.Size.Rows); ch > 0 {
			d.outer.cellH = ch
		}
	}
	if certain {
		d.outer.caps = caps
		d.outer.capsCertain = true
	}
	d.mu.Unlock()
}

func (d *Daemon) observeClientResize(sz protocol.WinSize) {
	if sz.XPixel == 0 || sz.YPixel == 0 || sz.Cols == 0 || sz.Rows == 0 {
		return
	}
	cw := int(sz.XPixel) / int(sz.Cols)
	ch := int(sz.YPixel) / int(sz.Rows)
	if cw <= 0 || ch <= 0 {
		return
	}
	d.mu.Lock()
	d.outer.cellW = cw
	d.outer.cellH = ch
	d.mu.Unlock()
}

func (d *Daemon) observeSnoopedProfile(p outerTermProfile) {
	d.mu.Lock()
	if p.cachedDA1 != "" {
		d.outer.cachedDA1 = p.cachedDA1
		d.outer.caps.Sixel = p.caps.Sixel
	}
	if p.cachedDA2 != "" {
		d.outer.cachedDA2 = p.cachedDA2
	}
	if p.cachedXTVersion != "" {
		d.outer.cachedXTVersion = p.cachedXTVersion
	}
	if p.cachedOSC10 != "" {
		d.outer.cachedOSC10 = p.cachedOSC10
	}
	if p.cachedOSC11 != "" {
		d.outer.cachedOSC11 = p.cachedOSC11
	}
	if p.cellW > 0 {
		d.outer.cellW = p.cellW
	}
	if p.cellH > 0 {
		d.outer.cellH = p.cellH
	}
	if p.snoopedKittyOK {
		d.outer.snoopedKittyOK = true
		d.outer.caps.Kitty = true
	}
	d.mu.Unlock()
}

// Start creates the Unix socket and accepts client connections until Close is called.
func (d *Daemon) Start() error {
	dir := filepath.Dir(d.socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}

	// Remove stale socket if no daemon is listening on it.
	if _, err := os.Stat(d.socketPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", d.socketPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("daemon already running at %s", d.socketPath)
		}
		_ = os.Remove(d.socketPath)
	}

	ln, err := net.Listen("unix", d.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", d.socketPath, err)
	}
	_ = os.Chmod(d.socketPath, 0o600)
	d.setListener(ln)
	return d.acceptLoop(ln)
}

func (d *Daemon) acceptLoop(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if d.closed.Load() {
				return nil
			}
			if d.upgrading.Load() {
				// Listener was intentionally closed while preparing syscall.Exec.
				// Park here until either execve replaces the process, a failed
				// upgrade sends a restored listener, or Close() shuts us down.
				select {
				case restored := <-d.upgradeResumeCh:
					if restored != nil {
						ln = restored
						continue
					}
					return nil
				case <-d.closedCh:
					return nil
				}
			}
			continue
		}
		go d.handleConn(conn)
	}
}

// Close shuts down the listener, disconnects clients, kills sessions, and removes the socket.
func (d *Daemon) Close() error {
	if !d.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(d.closedCh)
	if ln := d.getListener(); ln != nil {
		_ = ln.Close()
	}

	d.mu.Lock()
	clients := make([]*ClientConn, 0, len(d.clients))
	for _, c := range d.clients {
		clients = append(clients, c)
	}
	sessions := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	d.mu.Unlock()

	for _, c := range clients {
		c.close()
	}
	for _, s := range sessions {
		s.Kill()
	}
	_ = os.Remove(d.socketPath)
	return nil
}

func (d *Daemon) removeSession(id string) {
	d.mu.Lock()
	delete(d.sessions, id)
	shouldCheck := d.AutoExitOnEmpty && d.hadSession && len(d.sessions) == 0 && len(d.clients) == 0 && !d.upgrading.Load()
	d.mu.Unlock()
	if shouldCheck {
		d.scheduleEmptyExit()
	}
}

func (d *Daemon) scheduleEmptyExit() {
	time.AfterFunc(300*time.Millisecond, func() {
		if d.upgrading.Load() {
			return
		}
		d.mu.RLock()
		empty := d.AutoExitOnEmpty && d.hadSession && len(d.sessions) == 0 && len(d.clients) == 0
		d.mu.RUnlock()
		if empty {
			_ = d.Close()
		}
	})
}

func (d *Daemon) findSession(target string) *Session {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if target == "" {
		return nil
	}
	if s, ok := d.sessions[target]; ok {
		return s
	}
	for _, s := range d.sessions {
		s.mu.Lock()
		name := s.name
		s.mu.Unlock()
		if name == target {
			return s
		}
	}
	return nil
}

func (d *Daemon) listSessions() []protocol.SessionInfo {
	d.mu.RLock()
	list := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		list = append(list, s)
	}
	d.mu.RUnlock()

	infos := make([]protocol.SessionInfo, 0, len(list))
	for _, s := range list {
		if s.IsExited() {
			continue
		}
		infos = append(infos, s.Info())
	}
	sort.Slice(infos, func(i, j int) bool {
		if !infos[i].LastActiveAt.Equal(infos[j].LastActiveAt) {
			return infos[i].LastActiveAt.After(infos[j].LastActiveAt)
		}
		if !infos[i].CreatedAt.Equal(infos[j].CreatedAt) {
			return infos[i].CreatedAt.Before(infos[j].CreatedAt)
		}
		return infos[i].ID < infos[j].ID
	})
	return infos
}

func (d *Daemon) listClients() []protocol.ClientInfo {
	d.mu.RLock()
	conns := make([]*ClientConn, 0, len(d.clients))
	for _, c := range d.clients {
		conns = append(conns, c)
	}
	d.mu.RUnlock()

	clients := make([]protocol.ClientInfo, 0, len(conns))
	for _, c := range conns {
		if !c.isInteractive() {
			continue
		}
		if info := c.infoSnapshot(); info != nil {
			clients = append(clients, *info)
		}
	}
	sort.Slice(clients, func(i, j int) bool {
		if !clients[i].LastActiveAt.Equal(clients[j].LastActiveAt) {
			return clients[i].LastActiveAt.After(clients[j].LastActiveAt)
		}
		return clients[i].ID < clients[j].ID
	})
	return clients
}

func (d *Daemon) allocateUniqueName(desired, cwd, namingMode string) string {
	desired = strings.TrimSpace(desired)
	nameExists := func(cand string) bool {
		for _, s := range d.sessions {
			s.mu.Lock()
			n := s.name
			s.mu.Unlock()
			if n == cand {
				return true
			}
		}
		return false
	}

	dedupe := func(base string) string {
		if !nameExists(base) {
			return base
		}
		for i := 2; ; i++ {
			cand := fmt.Sprintf("%s-%d", base, i)
			if !nameExists(cand) {
				return cand
			}
		}
	}

	if desired != "" {
		return dedupe(desired)
	}

	mode := strings.ToLower(strings.TrimSpace(namingMode))
	if mode == "numeric" {
		for i := 1; ; i++ {
			cand := strconv.Itoa(i)
			if i == 1 && !nameExists("main") {
				return "main"
			}
			if !nameExists(cand) {
				return cand
			}
		}
	}

	// Default ("", "cwd"): derive session name from directory basename when
	// cwd is neither empty, "/", nor $HOME.
	base := "main"
	if strings.TrimSpace(cwd) != "" {
		cleanCwd := filepath.Clean(cwd)
		homeDir, _ := os.UserHomeDir()
		if homeDir != "" {
			homeDir = filepath.Clean(homeDir)
		}
		if cleanCwd != "/" && cleanCwd != "." && cleanCwd != string(filepath.Separator) &&
			(homeDir == "" || cleanCwd != homeDir) {
			if cand := sanitizeSessionName(filepath.Base(cleanCwd)); cand != "" {
				base = cand
			}
		}
	}
	return dedupe(base)
}

func sanitizeSessionName(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "." || raw == ".." || raw == "/" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
			continue
		}
		b.WriteRune(r)
		prevDash = false
	}
	return strings.Trim(b.String(), "-")
}

func (d *Daemon) handleConn(conn net.Conn) {
	cliNum := atomic.AddUint64(&d.nextCliNum, 1)
	clientID := fmt.Sprintf("c%d", cliNum)

	c := newClientConn(clientID, conn)
	d.mu.Lock()
	d.clients[clientID] = c
	d.mu.Unlock()

	defer func() {
		c.stopCompositor()
		if sess := c.currentSession(); sess != nil {
			sess.Detach(c)
		}
		for _, sess := range c.splitSessionList() {
			sess.Detach(c)
		}
		c.setSplitSessions(nil)
		if sess := c.currentFollowed(); sess != nil {
			sess.Unfollow(c)
			c.clearFollowed(sess)
		}
		d.mu.Lock()
		delete(d.clients, c.id)
		shouldCheck := d.AutoExitOnEmpty && d.hadSession && len(d.sessions) == 0 && len(d.clients) == 0 && !d.upgrading.Load()
		d.mu.Unlock()
		c.close()
		if shouldCheck {
			d.scheduleEmptyExit()
		}
	}()

	for {
		frame, err := protocol.ReadFrame(conn)
		if err != nil {
			return
		}
		d.dispatchFrame(c, frame)
	}
}

func (d *Daemon) dispatchFrame(c *ClientConn, frame protocol.Frame) {
	switch frame.Type {
	case protocol.MsgStdin:
		c.touch()
		if sess := c.currentSession(); sess != nil {
			_ = sess.WriteInput(frame.Payload)
		}

	case protocol.MsgPaneStdin:
		c.touch()
		if sid, data, err := protocol.DecodePaneStdin(frame.Payload); err == nil && sid != "" {
			if sess := c.getSplitSession(sid); sess != nil {
				_ = sess.WriteInput(data)
			} else if sess := d.findSession(sid); sess != nil {
				_ = sess.WriteInput(data)
			}
		}

	case protocol.MsgResize:
		if sz, err := protocol.DecodeResize(frame.Payload); err == nil {
			c.setSize(sz)
			d.observeClientResize(sz)
			if sess := c.currentSession(); sess != nil {
				sess.Resize(sz)
			}
		}

	case protocol.MsgHello:
		var req protocol.HelloReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgHelloResp, protocol.HelloResp{Error: err.Error()})
			return
		}
		c.setHello(req, peerPID(c.conn))
		d.observeClientHello(req)
		c.enqueueJSON(protocol.MsgHelloResp, protocol.HelloResp{
			ClientID:               c.id,
			DaemonVersion:          d.Version,
			SupportsLiveUpgrade:    true,
			SupportsGuardedSend:    true,
			SupportsListClients:    true,
			SupportsSessionState:   true,
			SupportsStructuredSend: true,
		})

	case protocol.MsgListReq:
		c.enqueueJSON(protocol.MsgListResp, protocol.ListResp{
			Sessions: d.listSessions(),
		})

	case protocol.MsgListClientsReq:
		c.enqueueJSON(protocol.MsgListClientsResp, protocol.ListClientsResp{
			Clients: d.listClients(),
		})

	case protocol.MsgCreateReq:
		if d.freezing.Load() {
			c.enqueueJSON(protocol.MsgCreateResp, protocol.CreateResp{Error: "daemon is reloading"})
			return
		}
		var req protocol.CreateReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgCreateResp, protocol.CreateResp{Error: err.Error()})
			return
		}
		d.mu.Lock()
		id := fmt.Sprintf("s%d", atomic.AddUint64(&d.nextSessNum, 1))
		name := d.allocateUniqueName(req.Name, req.Cwd, req.NamingMode)
		d.mu.Unlock()

		sess, err := newSession(d, id, name, req, d.socketPath)
		if err != nil {
			c.enqueueJSON(protocol.MsgCreateResp, protocol.CreateResp{Error: err.Error()})
			return
		}

		d.mu.Lock()
		// Re-check uniqueness in case of concurrent creation with the same name.
		if unique := d.allocateUniqueName(name, "", ""); unique != name {
			sess.Rename(unique)
		}
		d.sessions[id] = sess
		d.hadSession = true
		d.mu.Unlock()

		c.enqueueJSON(protocol.MsgCreateResp, protocol.CreateResp{Session: sess.Info()})

	case protocol.MsgAttachReq:
		var req protocol.AttachReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgAttachResp, protocol.AttachResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgAttachResp, protocol.AttachResp{
				Error: fmt.Sprintf("session %q not found", req.Target),
			})
			return
		}
		if sess.IsExited() {
			c.enqueueJSON(protocol.MsgAttachResp, protocol.AttachResp{
				Error: "session has exited",
			})
			return
		}
		// Detach from any previous session or split layout first.
		c.stopCompositor()
		for _, prev := range c.splitSessionList() {
			if prev != sess {
				prev.Detach(c)
			}
		}
		c.setSplitSessions(nil)
		if prev := c.currentSession(); prev != nil && prev != sess {
			prev.Detach(c)
		}
		c.setSession(sess)
		if _, err := sess.Attach(c, req.Size, req.ReplayLines); err != nil {
			c.clearSession(sess)
			c.enqueueJSON(protocol.MsgAttachResp, protocol.AttachResp{Error: err.Error()})
			return
		}

	case protocol.MsgDetachReq:
		var req protocol.DetachReq
		_ = protocol.DecodeJSON(frame.Payload, &req)
		if req.ClientID != "" || req.SessionID != "" || !c.isInteractive() {
			target := d.findInteractiveClient(req.ClientID, req.SessionID, c.id)
			if target == nil {
				c.enqueueJSON(protocol.MsgDetachResp, protocol.DetachResp{Error: "no active interactive client found"})
				return
			}
			target.stopCompositor()
			for _, sess := range target.splitSessionList() {
				sess.Detach(target)
			}
			target.setSplitSessions(nil)
			if sess := target.currentSession(); sess != nil {
				sess.Detach(target)
				target.clearSession(sess)
			}
			target.enqueueJSON(protocol.MsgDetached, protocol.DetachedEvent{Reason: "detached"})
			c.enqueueJSON(protocol.MsgDetachResp, protocol.DetachResp{})
			return
		}
		c.stopCompositor()
		for _, sess := range c.splitSessionList() {
			sess.Detach(c)
		}
		c.setSplitSessions(nil)
		if sess := c.currentSession(); sess != nil {
			sess.Detach(c)
			c.clearSession(sess)
		}
		c.enqueueJSON(protocol.MsgDetachResp, protocol.DetachResp{})

	case protocol.MsgPauseReq:
		var req protocol.PauseReq
		_ = protocol.DecodeJSON(frame.Payload, &req)
		hasKitty := c.outerHasKitty()
		c.setCompositorPaused(req.Paused)
		if sess := c.currentSession(); sess != nil {
			if sess.SetPaused(c, req.Paused) {
				hasKitty = true
			}
		}
		for _, sess := range c.splitSessionList() {
			if sess.SetPaused(c, req.Paused) {
				hasKitty = true
			}
		}
		c.enqueueJSON(protocol.MsgPauseResp, protocol.PauseResp{HasKittyGraphics: hasKitty})

	case protocol.MsgRestoreReq:
		var req protocol.RestoreReq
		_ = protocol.DecodeJSON(frame.Payload, &req)
		sess := c.currentSession()
		if sess == nil {
			c.enqueueJSON(protocol.MsgRestoreResp, protocol.RestoreResp{Error: "no attached session"})
			return
		}
		if err := sess.Restore(c, req); err != nil {
			c.enqueueJSON(protocol.MsgRestoreResp, protocol.RestoreResp{Error: err.Error()})
		}

	case protocol.MsgKillReq:
		var req protocol.KillReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgKillResp, protocol.KillResp{Error: err.Error()})
			return
		}
		var killed []string
		if req.All {
			d.mu.RLock()
			all := make([]*Session, 0, len(d.sessions))
			for _, s := range d.sessions {
				all = append(all, s)
			}
			d.mu.RUnlock()
			for _, s := range all {
				killed = append(killed, s.Info().Name)
				s.Kill()
			}
		} else {
			sess := d.findSession(req.Target)
			if sess == nil {
				c.enqueueJSON(protocol.MsgKillResp, protocol.KillResp{
					Error: fmt.Sprintf("session %q not found", req.Target),
				})
				return
			}
			killed = append(killed, sess.Info().Name)
			sess.Kill()
		}
		c.enqueueJSON(protocol.MsgKillResp, protocol.KillResp{Killed: killed})

	case protocol.MsgRenameReq:
		var req protocol.RenameReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgRenameResp, protocol.RenameResp{Error: err.Error()})
			return
		}
		newName := strings.TrimSpace(req.NewName)
		if newName == "" {
			c.enqueueJSON(protocol.MsgRenameResp, protocol.RenameResp{Error: "new name cannot be empty"})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgRenameResp, protocol.RenameResp{Error: fmt.Sprintf("session %q not found", req.Target)})
			return
		}
		if existing := d.findSession(newName); existing != nil && existing != sess {
			c.enqueueJSON(protocol.MsgRenameResp, protocol.RenameResp{Error: fmt.Sprintf("session %q already exists", newName)})
			return
		}
		sess.Rename(newName)
		c.enqueueJSON(protocol.MsgRenameResp, protocol.RenameResp{Session: sess.Info()})

	case protocol.MsgPreviewReq:
		var req protocol.PreviewReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgPreviewResp, protocol.PreviewResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgPreviewResp, protocol.PreviewResp{Error: "session not found"})
			return
		}
		lines, totalLines, actualOffset, inAlt := sess.PreviewScrolled(req.Rows, req.Cols, req.ScrollOffset)
		c.enqueueJSON(protocol.MsgPreviewResp, protocol.PreviewResp{
			Lines:        lines,
			InAltScreen:  inAlt,
			TotalLines:   totalLines,
			ScrollOffset: actualOffset,
		})

	case protocol.MsgTriggerSwitcher:
		var req protocol.TriggerSwitcherReq
		_ = protocol.DecodeJSON(frame.Payload, &req)
		target := d.findInteractiveClient(req.ClientID, req.SessionID, c.id)
		if target == nil {
			c.enqueueJSON(protocol.MsgTriggerSwitcherResp, protocol.TriggerSwitcherResp{
				Error: "no active interactive client found",
			})
			return
		}
		if req.Target != "" {
			sess := d.findSession(req.Target)
			if sess == nil {
				c.enqueueJSON(protocol.MsgTriggerSwitcherResp, protocol.TriggerSwitcherResp{
					Error: fmt.Sprintf("session %q not found", req.Target),
				})
				return
			}
			info := sess.Info()
			target.enqueueJSON(protocol.MsgSwitchSession, protocol.SwitchSessionEvent{
				Target: sess.id,
				Reason: "external",
			})
			c.enqueueJSON(protocol.MsgTriggerSwitcherResp, protocol.TriggerSwitcherResp{
				Client:  target.id,
				Session: &info,
			})
			return
		}
		target.enqueueJSON(protocol.MsgOpenSwitcher, protocol.OpenSwitcherEvent{Reason: "external"})
		c.enqueueJSON(protocol.MsgTriggerSwitcherResp, protocol.TriggerSwitcherResp{
			Client: target.id,
		})

	case protocol.MsgCaptureReq:
		var req protocol.CaptureReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgCaptureResp, protocol.CaptureResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgCaptureResp, protocol.CaptureResp{
				Error: fmt.Sprintf("session %q not found", req.Target),
			})
			return
		}
		info, lines, inAlt := sess.Capture(req)
		c.enqueueJSON(protocol.MsgCaptureResp, protocol.CaptureResp{
			Session:     info,
			Lines:       lines,
			Text:        strings.Join(lines, "\n"),
			InAltScreen: inAlt,
		})

	case protocol.MsgSendReq, protocol.MsgSendGuardedReq:
		var req protocol.SendReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgSendResp, protocol.SendResp{Error: err.Error()})
			return
		}
		if frame.Type == protocol.MsgSendGuardedReq && req.IfGeneration == nil {
			c.enqueueJSON(protocol.MsgSendResp, protocol.SendResp{Error: "guarded send requires if_generation"})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgSendResp, protocol.SendResp{
				Error: fmt.Sprintf("session %q not found", req.Target),
			})
			return
		}
		info, written, err := sess.SendStructured(req)
		if err != nil {
			c.enqueueJSON(protocol.MsgSendResp, protocol.SendResp{
				Session: info,
				Bytes:   written,
				Error:   err.Error(),
			})
			return
		}
		c.enqueueJSON(protocol.MsgSendResp, protocol.SendResp{
			Session: info,
			Bytes:   written,
		})

	case protocol.MsgFollowReq:
		var req protocol.FollowReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgFollowResp, protocol.FollowResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgFollowResp, protocol.FollowResp{
				Error: fmt.Sprintf("session %q not found", req.Target),
			})
			return
		}
		if prev := c.currentFollowed(); prev != nil && prev != sess {
			prev.Unfollow(c)
		}
		c.setFollowed(sess)
		if _, err := sess.Follow(c, req); err != nil {
			c.clearFollowed(sess)
			c.enqueueJSON(protocol.MsgFollowResp, protocol.FollowResp{Error: err.Error()})
			return
		}

	case protocol.MsgLayoutReq:
		var req protocol.LayoutReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgLayoutResp, protocol.LayoutResp{Error: err.Error()})
			return
		}
		resp := d.handleLayoutReq(c, req)
		c.enqueueJSON(protocol.MsgLayoutResp, resp)

	case protocol.MsgClientActionReq:
		var req protocol.ClientActionReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgClientActionResp, protocol.ClientActionResp{Error: err.Error()})
			return
		}
		target := d.findInteractiveClient(req.ClientID, req.SessionID, c.id)
		if target == nil {
			c.enqueueJSON(protocol.MsgClientActionResp, protocol.ClientActionResp{
				Error: "no active interactive client found",
			})
			return
		}
		target.enqueueJSON(protocol.MsgClientAction, protocol.ClientActionEvent{
			Action:    req.Action,
			Target:    req.Target,
			CreateNew: req.CreateNew,
		})
		c.enqueueJSON(protocol.MsgClientActionResp, protocol.ClientActionResp{
			Client: target.id,
		})

	case protocol.MsgPaneCopyReq:
		var req protocol.PaneCopyReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgPaneCopyResp, protocol.PaneCopyResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.SessionID)
		if sess == nil {
			c.enqueueJSON(protocol.MsgPaneCopyResp, protocol.PaneCopyResp{Error: "session not found"})
			return
		}
		text := sess.ExtractPaneSelection(req.Rows, req.Cols, req.ScrollOffset, vt.PaneSelection{
			StartRow: req.Selection.StartRow,
			StartCol: req.Selection.StartCol,
			EndRow:   req.Selection.EndRow,
			EndCol:   req.Selection.EndCol,
		})
		c.enqueueJSON(protocol.MsgPaneCopyResp, protocol.PaneCopyResp{Text: text})

	case protocol.MsgUpgradeDaemonReq:
		var req protocol.UpgradeDaemonReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgUpgradeDaemonResp, protocol.UpgradeDaemonResp{Error: err.Error()})
			return
		}
		d.handleUpgradeDaemonReq(c, req)

	case protocol.MsgSetStateReq:
		var req protocol.SetStateReq
		if err := protocol.DecodeJSON(frame.Payload, &req); err != nil {
			c.enqueueJSON(protocol.MsgSetStateResp, protocol.SetStateResp{Error: err.Error()})
			return
		}
		sess := d.findSession(req.Target)
		if sess == nil {
			c.enqueueJSON(protocol.MsgSetStateResp, protocol.SetStateResp{
				Error: fmt.Sprintf("session %q not found", req.Target),
			})
			return
		}
		info, err := sess.SetState(req.State, req.Message, req.ClearOnInput)
		if err != nil {
			c.enqueueJSON(protocol.MsgSetStateResp, protocol.SetStateResp{Error: err.Error()})
			return
		}
		c.enqueueJSON(protocol.MsgSetStateResp, protocol.SetStateResp{Session: info})
	}
}

func (d *Daemon) findInteractiveClient(clientID, sessionID, excludeID string) *ClientConn {
	d.mu.RLock()
	defer d.mu.RUnlock()

	if clientID != "" {
		if c, ok := d.clients[clientID]; ok && c.isInteractive() {
			return c
		}
	}
	if sessionID != "" {
		for _, c := range d.clients {
			if c.id == excludeID || !c.isInteractive() {
				continue
			}
			if sess := c.currentSession(); sess != nil && sess.id == sessionID {
				return c
			}
			if c.hasSplitSession(sessionID) {
				return c
			}
		}
	}
	// Otherwise pick the most recently active interactive client.
	var best *ClientConn
	var bestTime time.Time
	for _, c := range d.clients {
		if c.id == excludeID || !c.isInteractive() {
			continue
		}
		t := c.lastActive()
		if best == nil || t.After(bestTime) {
			best = c
			bestTime = t
		}
	}
	return best
}

// ClientConn wraps a Unix socket client with a non-blocking, strictly FIFO write queue
// so session PTY reads and atomic attach replays never block or reorder.
type ClientConn struct {
	id   string
	conn net.Conn

	stateMu            sync.Mutex
	sess               *Session
	splitSessions      map[string]*Session
	splitSessionIDs    []string
	splitSessionNames  map[string]string
	focusedSessionID   string
	focusedSessionName string
	followed           *Session
	interactive        bool
	pid                int
	ppid               int
	terminalPID        int
	terminalName       string
	tty                string
	window             protocol.WindowInfo
	windowTitleEnabled bool
	outerTitle         string
	size               protocol.WinSize
	lastAct            time.Time
	outerKittyUsed     bool

	compMu sync.Mutex
	comp   *splitCompositor

	writeMu    sync.Mutex
	writeCond  *sync.Cond
	writeQueue []protocol.Frame
	queueBytes int
	writing    bool
	closed     bool
}

func newClientConn(id string, conn net.Conn) *ClientConn {
	c := &ClientConn{
		id:      id,
		conn:    conn,
		lastAct: time.Now(),
	}
	c.writeCond = sync.NewCond(&c.writeMu)
	go c.writeLoop()
	return c
}

func (c *ClientConn) setHello(req protocol.HelloReq, fallbackPID int) {
	c.stateMu.Lock()
	c.interactive = req.Interactive
	c.size = req.Size
	pid := req.PID
	if pid <= 0 {
		pid = fallbackPID
	}
	c.pid = pid
	c.ppid = req.PPID
	c.terminalPID = req.TerminalPID
	c.terminalName = req.TerminalName
	c.tty = req.TTY
	c.windowTitleEnabled = req.WindowTitle

	var win protocol.WindowInfo
	if req.Window != nil {
		if cp := req.Window.Clone(); cp != nil {
			win = *cp
		}
	}
	if win.Term == "" {
		win.Term = req.Term
	}
	if win.TermProgram == "" {
		win.TermProgram = req.TermProgram
	}
	c.window = win
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) updateOuterTitleLocked(sessionName, innerTitle string) {
	if c.windowTitleEnabled {
		c.outerTitle = protocol.FormatWindowTitle(sessionName, innerTitle)
	} else {
		c.outerTitle = innerTitle
	}
}

func (c *ClientConn) setAttachedSessionMeta(sessionID, sessionName, innerTitle string) {
	c.stateMu.Lock()
	c.focusedSessionID = sessionID
	c.focusedSessionName = sessionName
	c.updateOuterTitleLocked(sessionName, innerTitle)
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) setOuterTitle(title string) {
	c.stateMu.Lock()
	c.outerTitle = title
	c.stateMu.Unlock()
}

func (c *ClientConn) onSessionRenamed(sessionID, newName string) {
	c.stateMu.Lock()
	if c.splitSessionNames != nil {
		if _, ok := c.splitSessionNames[sessionID]; ok {
			c.splitSessionNames[sessionID] = newName
		}
	}
	if c.focusedSessionID == sessionID {
		c.focusedSessionName = newName
	}
	c.stateMu.Unlock()
}

// infoSnapshot returns a deep-copied ClientInfo snapshot while holding only
// c.stateMu (a strict leaf lock) so it is safe to call from Session.infoLocked.
func (c *ClientConn) infoSnapshot() *protocol.ClientInfo {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()

	win := c.window.Clone()
	if win == nil {
		win = &protocol.WindowInfo{}
	}
	if c.size.Rows > 0 {
		win.Rows = int(c.size.Rows)
	}
	if c.size.Cols > 0 {
		win.Cols = int(c.size.Cols)
	}
	if c.size.XPixel > 0 {
		win.XPixel = int(c.size.XPixel)
	}
	if c.size.YPixel > 0 {
		win.YPixel = int(c.size.YPixel)
	}
	if c.outerTitle != "" {
		win.Title = c.outerTitle
	}
	if win.IsZero() {
		win = nil
	}

	var sessionIDs []string
	var sessionNames []string
	split := false
	if len(c.splitSessionIDs) > 0 {
		split = len(c.splitSessionIDs) > 1
		sessionIDs = make([]string, len(c.splitSessionIDs))
		sessionNames = make([]string, len(c.splitSessionIDs))
		for i, id := range c.splitSessionIDs {
			sessionIDs[i] = id
			sessionNames[i] = c.splitSessionNames[id]
		}
	} else if c.sess != nil {
		sid := c.focusedSessionID
		if sid == "" {
			sid = c.sess.id
		}
		sessionIDs = []string{sid}
		if c.focusedSessionName != "" {
			sessionNames = []string{c.focusedSessionName}
		}
	}

	focusedID := c.focusedSessionID
	if focusedID == "" && c.sess != nil {
		focusedID = c.sess.id
	}

	return &protocol.ClientInfo{
		ID:               c.id,
		PID:              c.pid,
		PPID:             c.ppid,
		TerminalPID:      c.terminalPID,
		TerminalName:     c.terminalName,
		TTY:              c.tty,
		Window:           win,
		SessionID:        focusedID,
		SessionName:      c.focusedSessionName,
		Split:            split,
		SessionIDs:       sessionIDs,
		SessionNames:     sessionNames,
		FocusedSessionID: focusedID,
		LastActiveAt:     c.lastAct,
	}
}

func (c *ClientConn) isInteractive() bool {
	c.stateMu.Lock()
	v := c.interactive
	c.stateMu.Unlock()
	return v
}

func (c *ClientConn) lastActive() time.Time {
	c.stateMu.Lock()
	t := c.lastAct
	c.stateMu.Unlock()
	return t
}

func (c *ClientConn) touch() {
	c.stateMu.Lock()
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) setSize(sz protocol.WinSize) {
	c.stateMu.Lock()
	c.size = sz
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) outerHasKitty() bool {
	c.stateMu.Lock()
	v := c.outerKittyUsed
	c.stateMu.Unlock()
	return v
}

func (c *ClientConn) setOuterHasKitty(v bool) {
	c.stateMu.Lock()
	c.outerKittyUsed = v
	c.stateMu.Unlock()
}

func (c *ClientConn) currentSession() *Session {
	c.stateMu.Lock()
	s := c.sess
	c.stateMu.Unlock()
	return s
}

func (c *ClientConn) setSession(s *Session) {
	c.stateMu.Lock()
	c.sess = s
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) clearSession(s *Session) {
	c.stateMu.Lock()
	if c.sess == s {
		c.sess = nil
		if len(c.splitSessions) == 0 {
			c.focusedSessionID = ""
			c.focusedSessionName = ""
			c.outerTitle = ""
		}
	}
	c.stateMu.Unlock()
}

func (c *ClientConn) setSplitSessions(m map[string]*Session) {
	c.stateMu.Lock()
	c.splitSessions = m
	if len(m) == 0 {
		c.splitSessionIDs = nil
		c.splitSessionNames = nil
		if c.sess == nil {
			c.focusedSessionID = ""
			c.focusedSessionName = ""
			c.outerTitle = ""
		}
	}
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) setSplitState(m map[string]*Session, ids []string, names map[string]string, focusedID, focusedName, focusedInnerTitle string) {
	c.stateMu.Lock()
	c.splitSessions = m
	c.splitSessionIDs = append([]string(nil), ids...)
	if len(names) > 0 {
		c.splitSessionNames = make(map[string]string, len(names))
		for k, v := range names {
			c.splitSessionNames[k] = v
		}
	} else {
		c.splitSessionNames = nil
	}
	c.focusedSessionID = focusedID
	c.focusedSessionName = focusedName
	c.updateOuterTitleLocked(focusedName, focusedInnerTitle)
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) clearSplitSession(s *Session) {
	if s == nil {
		return
	}
	c.stateMu.Lock()
	if cur, ok := c.splitSessions[s.id]; ok && cur == s {
		delete(c.splitSessions, s.id)
		delete(c.splitSessionNames, s.id)
		if len(c.splitSessionIDs) > 0 {
			filtered := c.splitSessionIDs[:0]
			for _, id := range c.splitSessionIDs {
				if id != s.id {
					filtered = append(filtered, id)
				}
			}
			c.splitSessionIDs = filtered
		}
		if c.focusedSessionID == s.id {
			c.focusedSessionID = ""
			c.focusedSessionName = ""
			if len(c.splitSessions) == 0 && c.sess == nil {
				c.outerTitle = ""
			}
		}
	}
	c.stateMu.Unlock()
}

func (c *ClientConn) getSplitSession(id string) *Session {
	c.stateMu.Lock()
	s := c.splitSessions[id]
	c.stateMu.Unlock()
	return s
}

func (c *ClientConn) hasSplitSession(id string) bool {
	c.stateMu.Lock()
	_, ok := c.splitSessions[id]
	c.stateMu.Unlock()
	return ok
}

func (c *ClientConn) splitSessionList() []*Session {
	c.stateMu.Lock()
	out := make([]*Session, 0, len(c.splitSessions))
	for _, s := range c.splitSessions {
		out = append(out, s)
	}
	c.stateMu.Unlock()
	return out
}

func (c *ClientConn) currentFollowed() *Session {
	c.stateMu.Lock()
	s := c.followed
	c.stateMu.Unlock()
	return s
}

func (c *ClientConn) setFollowed(s *Session) {
	c.stateMu.Lock()
	c.followed = s
	c.lastAct = time.Now()
	c.stateMu.Unlock()
}

func (c *ClientConn) clearFollowed(s *Session) {
	c.stateMu.Lock()
	if c.followed == s {
		c.followed = nil
	}
	c.stateMu.Unlock()
}

func (c *ClientConn) enqueueFrame(msgType byte, payload []byte) {
	c.writeMu.Lock()
	if c.closed {
		c.writeMu.Unlock()
		return
	}
	if c.queueBytes+len(payload) > maxClientQueueBytes && msgType == protocol.MsgStdout {
		// Protect daemon memory if a client hangs completely.
		c.writeMu.Unlock()
		c.close()
		return
	}
	c.writeQueue = append(c.writeQueue, protocol.Frame{Type: msgType, Payload: payload})
	c.queueBytes += len(payload)
	c.writeCond.Signal()
	c.writeMu.Unlock()
}

func (c *ClientConn) enqueueJSON(msgType byte, v any) {
	data, err := marshalJSON(v)
	if err != nil {
		return
	}
	c.enqueueFrame(msgType, data)
}

func (c *ClientConn) writeLoop() {
	for {
		c.writeMu.Lock()
		for len(c.writeQueue) == 0 && !c.closed {
			c.writeCond.Wait()
		}
		if c.closed && len(c.writeQueue) == 0 {
			c.writeMu.Unlock()
			return
		}
		batch := c.writeQueue
		c.writeQueue = nil
		c.queueBytes = 0
		c.writing = true
		c.writeMu.Unlock()

		for _, f := range batch {
			if err := protocol.WriteFrame(c.conn, f.Type, f.Payload); err != nil {
				c.writeMu.Lock()
				c.writing = false
				c.writeCond.Broadcast()
				c.writeMu.Unlock()
				c.close()
				return
			}
		}

		c.writeMu.Lock()
		c.writing = false
		if len(c.writeQueue) == 0 {
			c.writeCond.Broadcast()
		}
		c.writeMu.Unlock()
	}
}

// waitFlushed blocks until all queued frames have been written to the socket,
// the connection closes, or timeout elapses.
func (c *ClientConn) waitFlushed(timeout time.Duration) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed || (len(c.writeQueue) == 0 && !c.writing) {
		return
	}
	timedOut := false
	timer := time.AfterFunc(timeout, func() {
		c.writeMu.Lock()
		timedOut = true
		c.writeCond.Broadcast()
		c.writeMu.Unlock()
	})
	defer timer.Stop()
	for !timedOut && !c.closed && (len(c.writeQueue) > 0 || c.writing) {
		c.writeCond.Wait()
	}
}

func (c *ClientConn) close() {
	c.writeMu.Lock()
	if !c.closed {
		c.closed = true
		c.writeCond.Broadcast()
		_ = c.conn.Close()
	}
	c.writeMu.Unlock()
}

func marshalJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}
