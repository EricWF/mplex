package client

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/EricWF/mplex/internal/layout"
	"github.com/EricWF/mplex/internal/protocol"
	"github.com/EricWF/mplex/internal/switcher"
	"github.com/EricWF/mplex/internal/vt"
)

// Options configures an interactive terminal client session.
type Options struct {
	SocketPath      string
	Trigger         TriggerKey
	Hotkeys         HotkeySet // optional full hotkey set (if Switcher is zero, falls back to Trigger)
	InitialTarget   string    // optional session name/ID to attach immediately
	CreateIfMissing bool
	CreateName      string
	CreateCwd       string
	CreateCmd       []string
	OpenPicker      bool // open switcher immediately on startup
	Scrollback      int
	ReplayLines     int
	WindowTitle     bool   // tag outer terminal window title with [session] name
	NamingMode      string // default session naming mode ("cwd" or "numeric")
	ClientVersion   string // client binary version (shown if different from daemon version)
}

// RunInteractive connects to the daemon, enters raw terminal mode, and proxies
// the outer terminal transparently to the active session with on-demand switching.
func RunInteractive(opts Options) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return fmt.Errorf("mplex interactive mode requires a TTY on stdin and stdout")
	}

	outWriter := &lockedWriter{w: os.Stdout}
	initRC, err := DialOrStart(opts.SocketPath, outWriter)
	if err != nil {
		return err
	}
	initRC.SetWindowTitleEnabled(opts.WindowTitle)

	sz := readWinSize(os.Stdin)
	helloResp, err := initRC.Hello(protocol.HelloReq{
		Size:        sz,
		Term:        os.Getenv("TERM"),
		TermProgram: os.Getenv("TERM_PROGRAM"),
		ColorTerm:   os.Getenv("COLORTERM"),
		ReplayLines: opts.ReplayLines,
		Interactive: true,
	})
	if err != nil {
		_ = initRC.Close()
		return fmt.Errorf("handshake failed: %w", err)
	}

	var (
		rcMu          sync.RWMutex
		activeRC      = initRC
		daemonVerMu   sync.RWMutex
		daemonVersion = helloResp.DaemonVersion
		reconnecting  atomic.Bool
		pendingInMu   sync.Mutex
		pendingStdin  [][]byte
	)
	getRC := func() *RPCConn {
		rcMu.RLock()
		cur := activeRC
		rcMu.RUnlock()
		return cur
	}
	setRC := func(next *RPCConn) {
		rcMu.Lock()
		activeRC = next
		rcMu.Unlock()
	}
	getDaemonVersion := func() string {
		daemonVerMu.RLock()
		v := daemonVersion
		daemonVerMu.RUnlock()
		return v
	}
	setDaemonVersion := func(v string) {
		daemonVerMu.Lock()
		daemonVersion = v
		daemonVerMu.Unlock()
	}
	defer func() {
		if cur := getRC(); cur != nil {
			_ = cur.Close()
		}
	}()

	// Save original outer terminal state and switch to raw mode.
	stdinFd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(stdinFd)
	if err != nil {
		return fmt.Errorf("enable raw mode: %w", err)
	}

	var exitMessage string
	defer func() {
		if cur := getRC(); cur != nil {
			cur.SetWindowTitleEnabled(false)
		}
		// Always leave the outer terminal in a clean, usable native state.
		// ResetOuterModes(true) uses ?1047l which exits alt-screen if active
		// and is a safe no-op if already on the main screen.
		_, _ = outWriter.Write(vt.ResetOuterModes(true))
		if opts.WindowTitle {
			_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
		}
		_ = term.Restore(stdinFd, oldState)
		if exitMessage != "" {
			fmt.Fprintln(os.Stderr, exitMessage)
		}
	}()

	// Signal handling: SIGWINCH for live resizes, SIGTERM/SIGHUP for clean restore.
	winchCh := make(chan os.Signal, 4)
	signal.Notify(winchCh, syscall.SIGWINCH)
	defer signal.Stop(winchCh)

	termSigCh := make(chan os.Signal, 2)
	signal.Notify(termSigCh, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(termSigCh)

	// Resolve effective hotkey set (backwards-compatible with callers setting only opts.Trigger).
	hotkeys := opts.Hotkeys
	if hotkeys.Switcher.Label == "" && !hotkeys.Switcher.Disabled && (opts.Trigger.Label != "" || opts.Trigger.Disabled) {
		hotkeys.Switcher = opts.Trigger
	}
	if !hotkeys.Switcher.Disabled || !hotkeys.SplitV.Disabled || !hotkeys.SplitH.Disabled {
		hotkeys.PopulateDefaultResizeKeys()
	}

	// Shared state between stdin goroutine and main loop.
	var (
		inSwitcher  atomic.Bool
		inSplitMode atomic.Bool
		sizeMu      sync.Mutex
		curSize     = sz
	)

	getSize := func() protocol.WinSize {
		sizeMu.Lock()
		defer sizeMu.Unlock()
		return curSize
	}

	switcherInputCh := make(chan []byte, 64)
	switcherResizeCh := make(chan protocol.WinSize, 8)
	switcherRefreshCh := make(chan string, 8)
	splitResizeCh := make(chan protocol.WinSize, 8)
	splitInputCh := make(chan []byte, 64)
	triggerOpenCh := make(chan []byte, 4)
	hotkeyActionCh := make(chan HotkeyAction, 16)
	stdinErrCh := make(chan error, 1)

	// Resize forwarder goroutine.
	stopResize := make(chan struct{})
	defer close(stopResize)
	go func() {
		for {
			select {
			case <-stopResize:
				return
			case <-winchCh:
				nsz := readWinSize(os.Stdin)
				sizeMu.Lock()
				curSize = nsz
				sizeMu.Unlock()
				if inSwitcher.Load() {
					select {
					case switcherResizeCh <- nsz:
					default:
					}
				} else if inSplitMode.Load() {
					select {
					case splitResizeCh <- nsz:
					default:
					}
				} else if !reconnecting.Load() {
					_ = getRC().SendResize(nsz)
				}
			}
		}
	}()

	// Dedicated stdin reader goroutine (started once we're either attached to a
	// session or entering the switcher, so type-ahead during startup is never lost).
	var startStdinOnce sync.Once
	startStdinReader := func() {
		startStdinOnce.Do(func() {
			go func() {
				buf := make([]byte, 32*1024)
				for {
					n, err := os.Stdin.Read(buf)
					if n > 0 {
						chunk := make([]byte, n)
						copy(chunk, buf[:n])

						if inSwitcher.Load() {
							switcherInputCh <- chunk
							continue
						}

						bufferPending := func(data []byte) {
							pendingInMu.Lock()
							pendingStdin = append(pendingStdin, append([]byte(nil), data...))
							pendingInMu.Unlock()
						}

						sendPlain := func(data []byte) bool {
							if len(data) == 0 {
								return true
							}
							if inSplitMode.Load() {
								cp := append([]byte(nil), data...)
								splitInputCh <- cp
								return true
							}
							curRC := getRC()
							if reconnecting.Load() || curRC.IsReloading() {
								bufferPending(data)
								return true
							}
							if sendErr := curRC.SendStdin(data); sendErr != nil {
								if reconnecting.Load() || curRC.IsReloading() {
									bufferPending(data)
									return true
								}
								select {
								case <-curRC.Done():
									if curRC.IsReloading() || reconnecting.Load() {
										bufferPending(data)
										return true
									}
								case <-time.After(15 * time.Millisecond):
									if curRC.IsReloading() || reconnecting.Load() {
										bufferPending(data)
										return true
									}
								}
								stdinErrCh <- sendErr
								return false
							}
							return true
						}

						rem := chunk
						for len(rem) > 0 {
							act, before, matched, after, found := hotkeys.Match(rem, inSplitMode.Load())
							if !found {
								if !sendPlain(rem) {
									return
								}
								break
							}
							if !sendPlain(before) {
								return
							}
							if act == HotkeySwitcher {
								// Switch routing immediately so subsequent keystrokes go into switcher!
								inSwitcher.Store(true)
								select {
								case triggerOpenCh <- matched:
								default:
								}
								if len(after) > 0 {
									switcherInputCh <- append([]byte(nil), after...)
								}
								break
							}
							select {
							case hotkeyActionCh <- act:
							default:
							}
							rem = after
						}
					}
					if err != nil {
						stdinErrCh <- err
						return
					}
				}
			}()
		})
	}

	var (
		currentSession protocol.SessionInfo
		hasSession     bool
		lastSessionID  string
		split          = newSplitController()
	)

	syncSplitWindowTitle := func() {
		if !opts.WindowTitle || !split.isActive() {
			return
		}
		if info, ok := split.focusedSessionInfo(); ok {
			getRC().UpdateWindowTitle(info.Name, info.Title)
		}
	}

	applySplitLayout := func(forceRedraw bool) error {
		if !split.isActive() {
			inSplitMode.Store(false)
			return nil
		}
		curRC := getRC()
		curRC.SetSuppressOutput(false)
		resp, err := curRC.SetLayout(split.buildLayoutReq(getSize(), forceRedraw))
		if err != nil {
			return err
		}
		split.updateSessionInfos(resp.Sessions)
		inSplitMode.Store(true)
		if info, ok := split.focusedSessionInfo(); ok {
			currentSession = info
			hasSession = true
		}
		syncSplitWindowTitle()
		return nil
	}

	attachSession := func(target string) error {
		inSplitMode.Store(false)
		curRC := getRC()
		curRC.SetSuppressOutput(false)
		resp, err := curRC.Attach(protocol.AttachReq{
			Target:      target,
			Size:        getSize(),
			ReplayLines: opts.ReplayLines,
		})
		if err != nil {
			return err
		}
		if hasSession && currentSession.ID != resp.Session.ID {
			lastSessionID = currentSession.ID
		}
		currentSession = resp.Session
		hasSession = true
		return nil
	}

	defaultNewCwd := func() string {
		if split.isActive() {
			if info, ok := split.focusedSessionInfo(); ok && info.Cwd != "" {
				return info.Cwd
			}
		}
		if hasSession && currentSession.Cwd != "" {
			return currentSession.Cwd
		}
		if opts.CreateCwd != "" {
			return opts.CreateCwd
		}
		if wd, err := os.Getwd(); err == nil {
			return wd
		}
		return ""
	}

	createSession := func(name, cwd string, cmd []string) (protocol.SessionInfo, error) {
		if cwd == "" {
			cwd = defaultNewCwd()
		}
		return getRC().Create(protocol.CreateReq{
			Name:       name,
			Cwd:        cwd,
			Shell:      os.Getenv("SHELL"),
			Cmd:        cmd,
			Env:        os.Environ(),
			Size:       getSize(),
			Scrollback: opts.Scrollback,
			NamingMode: opts.NamingMode,
		})
	}

	createAndAttach := func(name, cwd string, cmd []string) error {
		sess, err := createSession(name, cwd, cmd)
		if err != nil {
			return err
		}
		return attachSession(sess.ID)
	}

	unsplitToFocused := func() error {
		if !split.isActive() {
			return nil
		}
		survivingID := split.focusedSessionID()
		otherID := split.lastOtherSession(survivingID)
		split.reset()
		inSplitMode.Store(false)
		drainBytes(splitInputCh)
		drainWinSizes(splitResizeCh)
		_, _ = getRC().SetLayout(protocol.LayoutReq{OuterSize: getSize()})
		if survivingID == "" {
			hasSession = false
			currentSession = protocol.SessionInfo{}
			return nil
		}
		if err := attachSession(survivingID); err != nil {
			return err
		}
		if otherID != "" && otherID != survivingID {
			lastSessionID = otherID
		}
		return nil
	}

	switchToLastSession := func() error {
		sessions, err := getRC().List()
		if err != nil || len(sessions) < 2 {
			return err
		}
		alive := make(map[string]protocol.SessionInfo, len(sessions))
		for _, s := range sessions {
			alive[s.ID] = s
		}

		if split.isActive() {
			curID := split.focusedSessionID()
			vis := split.visibleSessionSet()

			tryTarget := func(cand string) (handled bool, err error) {
				if cand == "" || cand == curID {
					return false, nil
				}
				if _, ok := alive[cand]; !ok {
					return false, nil
				}
				if pID, inSplit := split.tree.FindPaneBySession(cand); inSplit {
					if split.focusPane(pID) {
						return true, applySplitLayout(false)
					}
					return false, nil
				}
				split.setFocusedSession(cand)
				lastSessionID = curID
				return true, applySplitLayout(true)
			}

			if handled, err := tryTarget(split.paneLastSession[split.focusedPaneID]); handled || err != nil {
				return err
			}
			if handled, err := tryTarget(lastSessionID); handled || err != nil {
				return err
			}
			// Fallback: first detached session not already displayed in another pane.
			for _, s := range sessions {
				if !vis[s.ID] && !s.Attached {
					return func() error {
						split.setFocusedSession(s.ID)
						lastSessionID = curID
						return applySplitLayout(true)
					}()
				}
			}
			// If all other sessions are already in panes of this split, toggle focus to the previous pane.
			if other := split.lastOtherSession(curID); other != "" {
				if pID, ok := split.tree.FindPaneBySession(other); ok && split.focusPane(pID) {
					return applySplitLayout(false)
				}
			}
			return nil
		}

		// Single-pane mode: flip between currentSession and lastSessionID!
		curID := currentSession.ID
		if lastSessionID != "" && lastSessionID != curID {
			if _, ok := alive[lastSessionID]; ok {
				return attachSession(lastSessionID)
			}
		}
		// Fallback: first detached session other than current.
		for _, s := range sessions {
			if s.ID != curID && !s.Attached {
				return attachSession(s.ID)
			}
		}
		return nil
	}

	reconnectConn := func(oldRC *RPCConn, suppressOutput bool, stopCh <-chan struct{}) (*RPCConn, string, error) {
		if oldRC != nil {
			select {
			case <-oldRC.Done():
			case <-time.After(1500 * time.Millisecond):
			case <-stopCh:
				return nil, "", fmt.Errorf("reconnect canceled")
			}
			_ = oldRC.Close()
		}

		deadline := time.Now().Add(5 * time.Second)
		var lastErr error
		for time.Now().Before(deadline) {
			select {
			case <-stopCh:
				return nil, "", fmt.Errorf("reconnect canceled")
			default:
			}
			newRC, dialErr := Dial(opts.SocketPath, outWriter)
			if dialErr != nil {
				lastErr = dialErr
				time.Sleep(20 * time.Millisecond)
				continue
			}
			newRC.SetWindowTitleEnabled(opts.WindowTitle)
			newRC.SetSuppressOutput(suppressOutput)
			resp, helloErr := newRC.Hello(protocol.HelloReq{
				Size:        getSize(),
				Term:        os.Getenv("TERM"),
				TermProgram: os.Getenv("TERM_PROGRAM"),
				ColorTerm:   os.Getenv("COLORTERM"),
				ReplayLines: opts.ReplayLines,
				Interactive: true,
			})
			if helloErr != nil {
				_ = newRC.Close()
				lastErr = helloErr
				time.Sleep(20 * time.Millisecond)
				continue
			}
			setRC(newRC)
			setDaemonVersion(resp.DaemonVersion)
			return newRC, resp.DaemonVersion, nil
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("timed out reconnecting to daemon")
		}
		return nil, "", lastErr
	}

	type switcherOpts struct {
		notice       string
		allowCancel  bool
		preferCreate bool
		exitOnEsc    bool
		openedWith   []byte
		splitMode    bool
		splitDir     layout.Direction
	}

	runSwitcher := func(sopt switcherOpts) (exitClient bool, err error) {
		for {
			inSwitcher.Store(true)
			startStdinReader()
			curRC := getRC()
			curRC.SetSuppressOutput(true)
			clearKittyAlt := false
			if hasSession || split.isActive() {
				if pResp, pErr := curRC.PauseWithResp(true); pErr == nil {
					clearKittyAlt = pResp.HasKittyGraphics
				}
			}

			// Drain stale switcher resize notifications before opening.
			drainWinSizes(switcherResizeCh)
			drainStrings(switcherRefreshCh)

			defaultCwd := defaultNewCwd()

			// Forward async daemon events (stolen/exited/forced-detach/disconnect/reload)
			// into the open switcher so the UI updates live and never freezes.
			eventCh := make(chan switcher.ExternalEvent, 8)
			stopForward := make(chan struct{})
			forwardDone := make(chan struct{})
			var (
				sessionLost        atomic.Bool
				killedCurrent      atomic.Bool
				reloadedInSwitcher atomic.Bool
				lostNoticeMu       sync.Mutex
				lostNotice         string
				lostSplitIDs       []string
				forcedDetachReason string
				daemonDisconnected atomic.Bool
				termSigReceived    atomic.Bool
			)
			wasSplit := split.isActive()
			splitVis := split.visibleSessionSet()
			trackedSessID := ""
			trackedSessName := ""
			if wasSplit {
				trackedSessID = split.focusedSessionID()
				if info, ok := split.focusedSessionInfo(); ok {
					trackedSessName = info.Name
				}
			} else if hasSession {
				trackedSessID = currentSession.ID
				trackedSessName = currentSession.Name
			}

			go func() {
				defer close(forwardDone)
				for {
					fwdRC := getRC()
					select {
					case <-stopForward:
						return
					case <-termSigCh:
						termSigReceived.Store(true)
						select {
						case eventCh <- switcher.ExternalEvent{Kind: switcher.EventForceDetach}:
						default:
						}
						return
					case <-fwdRC.ReloadingCh:
						_, newVer, rErr := reconnectConn(fwdRC, true, stopForward)
						if rErr != nil {
							select {
							case <-stopForward:
								return
							default:
							}
							daemonDisconnected.Store(true)
							select {
							case eventCh <- switcher.ExternalEvent{Kind: switcher.EventDaemonClosed}:
							default:
							}
							return
						}
						reloadedInSwitcher.Store(true)
						select {
						case eventCh <- switcher.ExternalEvent{
							Kind:          switcher.EventRefresh,
							DaemonVersion: newVer,
						}:
						default:
						}
					case <-fwdRC.Done():
						if fwdRC.IsReloading() {
							_, newVer, rErr := reconnectConn(fwdRC, true, stopForward)
							if rErr == nil {
								reloadedInSwitcher.Store(true)
								select {
								case eventCh <- switcher.ExternalEvent{
									Kind:          switcher.EventRefresh,
									DaemonVersion: newVer,
								}:
								default:
								}
								continue
							}
							select {
							case <-stopForward:
								return
							default:
							}
						}
						daemonDisconnected.Store(true)
						select {
						case eventCh <- switcher.ExternalEvent{Kind: switcher.EventDaemonClosed}:
						default:
						}
						return
					case ev := <-fwdRC.DetachedCh:
						if !isStolenDetach(ev) {
							msg := "mplex: detached"
							if ev.Reason != "" {
								msg = "mplex: " + ev.Reason
							}
							lostNoticeMu.Lock()
							forcedDetachReason = msg
							lostNoticeMu.Unlock()
							select {
							case eventCh <- switcher.ExternalEvent{Kind: switcher.EventForceDetach, Notice: msg}:
							default:
							}
							return
						}
						if wasSplit {
							if ev.SessionID != "" && splitVis[ev.SessionID] {
								notice := stolenNotice(ev, ev.SessionName)
								lostNoticeMu.Lock()
								lostSplitIDs = append(lostSplitIDs, ev.SessionID)
								lostNotice = notice
								lostNoticeMu.Unlock()
								select {
								case eventCh <- switcher.ExternalEvent{Kind: switcher.EventRefresh, Notice: notice}:
								default:
								}
							}
							continue
						}
						if trackedSessID != "" && ev.SessionID != "" && ev.SessionID != trackedSessID {
							continue
						}
						notice := stolenNotice(ev, trackedSessName)
						sessionLost.Store(true)
						lostNoticeMu.Lock()
						lostNotice = notice
						lostNoticeMu.Unlock()
						if opts.WindowTitle {
							_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
						}
						select {
						case eventCh <- switcher.ExternalEvent{Kind: switcher.EventSessionLost, Notice: notice}:
						default:
						}
					case ev := <-fwdRC.SessionExitedCh:
						if wasSplit {
							if ev.SessionID != "" && splitVis[ev.SessionID] {
								notice := fmt.Sprintf("Session %q exited (code %d)", ev.SessionName, ev.ExitCode)
								lostNoticeMu.Lock()
								lostSplitIDs = append(lostSplitIDs, ev.SessionID)
								lostNotice = notice
								lostNoticeMu.Unlock()
								select {
								case eventCh <- switcher.ExternalEvent{Kind: switcher.EventRefresh, Notice: notice}:
								default:
								}
							}
							continue
						}
						if trackedSessID == "" || ev.SessionID != trackedSessID {
							continue
						}
						notice := fmt.Sprintf("Session %q exited (code %d)", ev.SessionName, ev.ExitCode)
						sessionLost.Store(true)
						lostNoticeMu.Lock()
						lostNotice = notice
						lostNoticeMu.Unlock()
						if opts.WindowTitle {
							_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
						}
						select {
						case eventCh <- switcher.ExternalEvent{Kind: switcher.EventSessionLost, Notice: notice}:
						default:
						}
					}
				}
			}()

			swCurID := trackedSessID
			swLastID := lastSessionID
			if wasSplit {
				if pl := split.paneLastSession[split.focusedPaneID]; pl != "" {
					swLastID = pl
				}
			}
			var excludeIDs map[string]bool
			if sopt.splitMode {
				// Hide sessions already open in this window's pane(s) when choosing a session for a new split pane.
				swCurID = ""
				excludeIDs = make(map[string]bool)
				if wasSplit {
					for id := range splitVis {
						excludeIDs[id] = true
					}
				} else if hasSession && currentSession.ID != "" {
					excludeIDs[currentSession.ID] = true
				}
			}

			s := getSize()
			res := switcher.Run(switcher.Config{
				CurrentSessionID:  swCurID,
				LastSessionID:     swLastID,
				ExcludeSessionIDs: excludeIDs,
				DaemonVersion:     getDaemonVersion(),
				ClientVersion:     opts.ClientVersion,
				TriggerLabel:      hotkeys.Switcher.Label,
				Notice:            sopt.notice,
				DefaultCwd:        defaultCwd,
				Rows:              int(s.Rows),
				Cols:              int(s.Cols),
				AllowCancel:       sopt.allowCancel && (hasSession || wasSplit),
				PreferCreate:      sopt.preferCreate,
				ExitOnEsc:         sopt.exitOnEsc,
				ClearKittyAlt:     clearKittyAlt,
				InputCh:           switcherInputCh,
				ResizeCh:          switcherResizeCh,
				RefreshCh:         switcherRefreshCh,
				EventCh:           eventCh,
				Out:               outWriter,
				Callbacks: switcher.Callbacks{
					ListSessions: func() ([]protocol.SessionInfo, error) {
						return getRC().List()
					},
					GetPreview: func(target string, rows, cols int) ([]string, bool, error) {
						return getRC().Preview(target, rows, cols)
					},
					GetPreviewScrolled: func(target string, rows, cols, scrollOffset int) (protocol.PreviewResp, error) {
						return getRC().PreviewScrolled(target, rows, cols, scrollOffset)
					},
					KillSession: func(target string) error {
						_, err := getRC().Kill(target, false)
						if err == nil {
							if wasSplit && splitVis[target] {
								lostNoticeMu.Lock()
								lostSplitIDs = append(lostSplitIDs, target)
								lostNoticeMu.Unlock()
							} else if trackedSessID != "" && target == trackedSessID {
								killedCurrent.Store(true)
							}
						}
						return err
					},
					Rename: func(target, newName string) (protocol.SessionInfo, error) {
						sess, err := getRC().Rename(target, newName)
						if err == nil {
							if wasSplit {
								split.paneInfos[sess.ID] = sess
								if sess.ID == split.focusedSessionID() {
									currentSession = sess
									getRC().UpdateWindowTitle(sess.Name, sess.Title)
								}
							} else if hasSession && sess.ID == currentSession.ID {
								currentSession = sess
								getRC().UpdateWindowTitle(sess.Name, sess.Title)
							}
						}
						return sess, err
					},
					MatchTrigger: func(chunk []byte) ([]byte, bool) {
						before, matched, after, ok := hotkeys.Switcher.Match(chunk)
						if ok && len(before) == 0 && len(after) == 0 {
							return matched, true
						}
						return nil, false
					},
				},
			})

			close(stopForward)
			<-forwardDone

			if termSigReceived.Load() {
				inSwitcher.Store(false)
				_, _ = outWriter.Write([]byte("\x1b[?1049l"))
				if hasSession || split.isActive() {
					_ = getRC().Detach("", "")
				}
				return true, nil
			}
			if res.DaemonClosed || daemonDisconnected.Load() {
				inSwitcher.Store(false)
				_, _ = outWriter.Write([]byte("\x1b[?1049l"))
				exitMessage = "mplex: daemon disconnected"
				return true, nil
			}
			if res.ForcedDetach {
				inSwitcher.Store(false)
				_, _ = outWriter.Write([]byte("\x1b[?1049l"))
				exitMessage = res.Notice
				if exitMessage == "" {
					exitMessage = "mplex: detached"
				}
				return true, nil
			}
			lostNoticeMu.Lock()
			fdReason := forcedDetachReason
			lNotice := lostNotice
			lostSplits := append([]string(nil), lostSplitIDs...)
			lostNoticeMu.Unlock()
			if fdReason != "" {
				inSwitcher.Store(false)
				_, _ = outWriter.Write([]byte("\x1b[?1049l"))
				exitMessage = fdReason
				return true, nil
			}

			// Reconcile any split panes that exited/were stolen/killed while switcher was open.
			if wasSplit && len(lostSplits) > 0 {
				for _, lid := range lostSplits {
					_, rem, surv := split.removeSession(lid)
					if rem == 1 && surv != "" {
						// Down to 1 pane: keep surviving session ID ready to restore cleanly.
						split.reset()
						inSplitMode.Store(false)
						currentSession = protocol.SessionInfo{ID: surv}
						hasSession = true
					} else if rem == 0 {
						split.reset()
						inSplitMode.Store(false)
						hasSession = false
						currentSession = protocol.SessionInfo{}
					}
				}
			}

			if !wasSplit && (sessionLost.Load() || killedCurrent.Load()) {
				if hasSession {
					lastSessionID = currentSession.ID
				}
				hasSession = false
				currentSession = protocol.SessionInfo{}
			}

			// If the active session was killed/stolen/exited while switcher was open,
			// never try to restore a gone session.
			if res.Action == switcher.ActionCancel && !hasSession && !split.isActive() {
				if lNotice != "" {
					sopt = switcherOpts{
						notice:       lNotice,
						allowCancel:  false,
						preferCreate: true,
						exitOnEsc:    true,
					}
					continue
				}
				res.Action = switcher.ActionDetach
			}

			// Helper to finalize a split operation with targetSessionID.
			applyNewSplit := func(targetSessionID string) error {
				if split.isActive() {
					if pID, exists := split.tree.FindPaneBySession(targetSessionID); exists {
						split.focusPane(pID)
						return applySplitLayout(true)
					}
					if !split.splitFocused(sopt.splitDir, targetSessionID) {
						return fmt.Errorf("could not split focused pane")
					}
					return applySplitLayout(true)
				}
				if !hasSession || currentSession.ID == "" {
					return attachSession(targetSessionID)
				}
				if targetSessionID == currentSession.ID {
					return attachSession(targetSessionID)
				}
				if !split.startFromSingle(currentSession, sopt.splitDir, targetSessionID) {
					return fmt.Errorf("could not create split layout")
				}
				return applySplitLayout(true)
			}

			switch res.Action {
			case switcher.ActionCancel, switcher.ActionSendLiteral:
				curRC := getRC()
				dropped := curRC.ConsumeDroppedFlag()
				curRC.SetSuppressOutput(false)
				inSwitcher.Store(false)

				if split.isActive() {
					if err := applySplitLayout(true); err != nil {
						sopt = switcherOpts{
							notice:       "Could not restore split: " + err.Error(),
							allowCancel:  false,
							preferCreate: true,
							exitOnEsc:    true,
						}
						continue
					}
					if res.Action == switcher.ActionSendLiteral {
						lit := sopt.openedWith
						if len(lit) == 0 {
							lit = res.Literal
						}
						if len(lit) > 0 {
							_ = getRC().SendPaneStdin(split.focusedSessionID(), lit)
						}
					}
					return false, nil
				}

				if wasSplit && hasSession && currentSession.ID != "" {
					// Split collapsed down to 1 surviving session while switcher was open -> attach natively.
					_, _ = getRC().SetLayout(protocol.LayoutReq{OuterSize: getSize()})
					if err := attachSession(currentSession.ID); err != nil {
						sopt = switcherOpts{
							notice:       "Could not attach: " + err.Error(),
							allowCancel:  false,
							preferCreate: true,
							exitOnEsc:    true,
						}
						continue
					}
					return false, nil
				}

				if reloadedInSwitcher.Load() && hasSession && currentSession.ID != "" {
					// The daemon live-upgraded while the switcher was open, so this fresh
					// connection is not yet attached on the daemon; re-attach seamlessly.
					if err := attachSession(currentSession.ID); err != nil {
						hasSession = false
						currentSession = protocol.SessionInfo{}
						sopt = switcherOpts{
							notice:       "Could not re-attach after reload: " + err.Error(),
							allowCancel:  false,
							preferCreate: true,
							exitOnEsc:    true,
						}
						continue
					}
					if res.Action == switcher.ActionSendLiteral {
						lit := sopt.openedWith
						if len(lit) == 0 {
							lit = res.Literal
						}
						if len(lit) > 0 {
							_ = getRC().SendStdin(lit)
						}
					}
					return false, nil
				}

				restResp, err := curRC.Restore(protocol.RestoreReq{
					Size:        getSize(),
					ReplayLines: opts.ReplayLines,
					ForceReplay: dropped,
				})
				if err != nil {
					// Current session was stolen or exited right before Restore;
					// drop back into the switcher menu instead of freezing.
					if hasSession {
						lastSessionID = currentSession.ID
					}
					hasSession = false
					currentSession = protocol.SessionInfo{}
					notice := lNotice
					if notice == "" {
						select {
						case ev := <-curRC.DetachedCh:
							if !isStolenDetach(ev) {
								if ev.Reason != "" {
									exitMessage = "mplex: " + ev.Reason
								} else {
									exitMessage = "mplex: detached"
								}
								return true, nil
							}
							notice = stolenNotice(ev, trackedSessName)
						case ev := <-curRC.SessionExitedCh:
							notice = fmt.Sprintf("Session %q exited (code %d)", ev.SessionName, ev.ExitCode)
						default:
							notice = "Session is no longer active"
						}
					}
					sopt = switcherOpts{
						notice:       notice,
						allowCancel:  false,
						preferCreate: true,
						exitOnEsc:    true,
					}
					continue
				}
				if restResp.Session != nil {
					currentSession = *restResp.Session
				}
				if res.Action == switcher.ActionSendLiteral {
					lit := sopt.openedWith
					if len(lit) == 0 {
						lit = res.Literal
					}
					if len(lit) > 0 {
						_ = getRC().SendStdin(lit)
					}
				}
				return false, nil

			case switcher.ActionSelect:
				inSwitcher.Store(false)
				if sopt.splitMode {
					if err := applyNewSplit(res.Target); err != nil {
						sopt.notice = "Could not split: " + err.Error()
						continue
					}
					return false, nil
				}
				if split.isActive() {
					if pID, inSplit := split.tree.FindPaneBySession(res.Target); inSplit {
						split.focusPane(pID)
					} else {
						prevID := split.focusedSessionID()
						split.setFocusedSession(res.Target)
						if prevID != "" && prevID != res.Target {
							lastSessionID = prevID
						}
					}
					if err := applySplitLayout(true); err != nil {
						sopt = switcherOpts{
							notice:       "Could not switch pane: " + err.Error(),
							allowCancel:  true,
							preferCreate: false,
							exitOnEsc:    false,
						}
						continue
					}
					return false, nil
				}
				if err := attachSession(res.Target); err != nil {
					sopt = switcherOpts{
						notice:       "Could not attach: " + err.Error(),
						allowCancel:  hasSession,
						preferCreate: !hasSession,
						exitOnEsc:    !hasSession,
					}
					continue
				}
				return false, nil

			case switcher.ActionCreate:
				inSwitcher.Store(false)
				if sopt.splitMode {
					sess, err := createSession(res.Target, defaultCwd, nil)
					if err != nil {
						sopt.notice = "Could not create session: " + err.Error()
						continue
					}
					if err := applyNewSplit(sess.ID); err != nil {
						sopt.notice = "Could not split: " + err.Error()
						continue
					}
					return false, nil
				}
				if split.isActive() {
					sess, err := createSession(res.Target, defaultCwd, nil)
					if err != nil {
						sopt = switcherOpts{
							notice:      "Could not create session: " + err.Error(),
							allowCancel: true,
						}
						continue
					}
					prevID := split.focusedSessionID()
					split.setFocusedSession(sess.ID)
					if prevID != "" {
						lastSessionID = prevID
					}
					if err := applySplitLayout(true); err != nil {
						sopt = switcherOpts{
							notice:      "Could not attach pane: " + err.Error(),
							allowCancel: true,
						}
						continue
					}
					return false, nil
				}
				if err := createAndAttach(res.Target, defaultCwd, nil); err != nil {
					sopt = switcherOpts{
						notice:       "Could not create session: " + err.Error(),
						allowCancel:  hasSession,
						preferCreate: !hasSession,
						exitOnEsc:    !hasSession,
					}
					continue
				}
				return false, nil

			case switcher.ActionDetach:
				inSwitcher.Store(false)
				inSplitMode.Store(false)
				split.reset()
				_, _ = outWriter.Write([]byte("\x1b[?1049l"))
				if hasSession || wasSplit {
					_ = getRC().Detach("", "")
					exitMessage = "mplex: detached"
				}
				return true, nil
			}

			inSwitcher.Store(false)
			return false, nil
		}
	}

	performSplit := func(dir layout.Direction, explicitTarget string, createNew bool) (exitClient bool, err error) {
		if !hasSession && !split.isActive() {
			return false, nil
		}
		curID := currentSession.ID
		if split.isActive() {
			curID = split.focusedSessionID()
		}
		if !split.canSplitFocused(curID, dir, getSize()) {
			return false, nil
		}

		// Direct split with a newly created session (`mplex split --new`)
		if createNew {
			sess, err := createSession("", defaultNewCwd(), nil)
			if err != nil {
				return false, nil
			}
			if split.isActive() {
				split.splitFocused(dir, sess.ID)
			} else {
				split.startFromSingle(currentSession, dir, sess.ID)
			}
			_ = applySplitLayout(true)
			return false, nil
		}

		// Direct split with a named target or "-" (`mplex split api` / `mplex split -`)
		if explicitTarget != "" {
			sessions, err := getRC().List()
			if err != nil {
				return false, nil
			}
			var targetID string
			if explicitTarget == "-" {
				vis := split.visibleSessionSet()
				if vis == nil && curID != "" {
					vis = map[string]bool{curID: true}
				}
				if lastSessionID != "" && !vis[lastSessionID] {
					for _, s := range sessions {
						if s.ID == lastSessionID {
							targetID = s.ID
							break
						}
					}
				}
				if targetID == "" {
					for _, s := range sessions {
						if !vis[s.ID] && !s.Attached {
							targetID = s.ID
							break
						}
					}
				}
			} else {
				for _, s := range sessions {
					if s.ID == explicitTarget || s.Name == explicitTarget {
						targetID = s.ID
						break
					}
				}
			}
			if targetID == "" {
				return false, nil
			}
			if split.isActive() {
				if pID, exists := split.tree.FindPaneBySession(targetID); exists {
					if split.focusPane(pID) {
						_ = applySplitLayout(false)
					}
					return false, nil
				}
				split.splitFocused(dir, targetID)
			} else {
				if targetID == curID {
					return false, nil
				}
				split.startFromSingle(currentSession, dir, targetID)
			}
			_ = applySplitLayout(true)
			return false, nil
		}

		// Default: open the session picker for the new split pane!
		notice := "Split vertical — pick session or create new"
		if dir == layout.SplitHorizontal {
			notice = "Split horizontal — pick session or create new"
		}
		return runSwitcher(switcherOpts{
			notice:      notice,
			allowCancel: true,
			splitMode:   true,
			splitDir:    dir,
		})
	}

	handleSplitPaneLost := func(sessionID, notice string) (exitClient bool, err error) {
		found, rem, surv := split.removeSession(sessionID)
		if !found {
			return false, nil
		}
		if rem >= 2 {
			_ = applySplitLayout(true)
			return false, nil
		}
		if rem == 1 && surv != "" {
			// Collapse back into native full-screen passthrough on the surviving session!
			split.reset()
			inSplitMode.Store(false)
			drainBytes(splitInputCh)
			drainWinSizes(splitResizeCh)
			_, _ = getRC().SetLayout(protocol.LayoutReq{OuterSize: getSize()})
			if err := attachSession(surv); err == nil {
				return false, nil
			}
		}
		split.reset()
		inSplitMode.Store(false)
		hasSession = false
		currentSession = protocol.SessionInfo{}
		if opts.WindowTitle {
			_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
		}
		return runSwitcher(switcherOpts{
			notice:       notice,
			allowCancel:  false,
			preferCreate: true,
			exitOnEsc:    true,
		})
	}

	// --- Initial startup behavior ---
	switch {
	case opts.OpenPicker:
		sessions, err := getRC().List()
		if err != nil {
			return err
		}
		if len(sessions) == 0 {
			if err := createAndAttach(opts.CreateName, opts.CreateCwd, opts.CreateCmd); err != nil {
				return err
			}
		} else {
			exitClient, err := runSwitcher(switcherOpts{exitOnEsc: true})
			if err != nil || exitClient {
				return err
			}
		}

	case opts.CreateName != "" || len(opts.CreateCmd) > 0:
		if err := createAndAttach(opts.CreateName, opts.CreateCwd, opts.CreateCmd); err != nil {
			return err
		}

	case opts.InitialTarget != "":
		if err := attachSession(opts.InitialTarget); err != nil {
			if opts.CreateIfMissing {
				if err := createAndAttach(opts.InitialTarget, opts.CreateCwd, opts.CreateCmd); err != nil {
					return err
				}
			} else {
				return err
			}
		}

	default:
		sessions, err := getRC().List()
		if err != nil {
			return err
		}
		if len(sessions) == 0 {
			if err := createAndAttach("", opts.CreateCwd, opts.CreateCmd); err != nil {
				return err
			}
		} else {
			anyAttached := false
			for _, s := range sessions {
				if s.Attached {
					anyAttached = true
					break
				}
			}
			if anyAttached {
				// Another terminal window already has an active mplex session.
				// Open the switcher/creation screen with "+ New session" selected
				// instead of stealing the active session from that window.
				exitClient, err := runSwitcher(switcherOpts{
					preferCreate: true,
					exitOnEsc:    true,
				})
				if err != nil || exitClient {
					return err
				}
			} else {
				// No other window is attached; seamlessly resume the most recent session.
				if err := attachSession(sessions[0].ID); err != nil {
					return err
				}
			}
		}
	}

	// Start reading stdin now that we are attached to an active session.
	startStdinReader()

	handleMainReload := func(oldRC *RPCConn) (bool, error) {
		reconnecting.Store(true)
		defer reconnecting.Store(false)

		newRC, _, err := reconnectConn(oldRC, false, nil)
		if err != nil {
			exitMessage = "mplex: daemon disconnected during reload"
			return true, nil
		}

		if split.isActive() {
			if err := applySplitLayout(true); err != nil {
				sessions, listErr := newRC.List()
				if listErr != nil {
					exitMessage = "mplex: daemon disconnected during reload"
					return true, nil
				}
				alive := make(map[string]bool, len(sessions))
				for _, s := range sessions {
					alive[s.ID] = true
				}
				for sid := range split.visibleSessionSet() {
					if !alive[sid] {
						_, rem, surv := split.removeSession(sid)
						if rem == 1 && surv != "" {
							split.reset()
							inSplitMode.Store(false)
							currentSession = protocol.SessionInfo{ID: surv}
							hasSession = true
							break
						} else if rem == 0 {
							split.reset()
							inSplitMode.Store(false)
							hasSession = false
							currentSession = protocol.SessionInfo{}
							break
						}
					}
				}
				if split.isActive() {
					_ = applySplitLayout(true)
				} else if hasSession && currentSession.ID != "" {
					_ = attachSession(currentSession.ID)
				} else if len(sessions) > 0 {
					reconnecting.Store(false)
					return runSwitcher(switcherOpts{
						notice:       "Sessions exited during daemon reload",
						allowCancel:  false,
						preferCreate: true,
						exitOnEsc:    true,
					})
				} else {
					exitMessage = "mplex: all sessions exited"
					return true, nil
				}
			}
		} else if hasSession && currentSession.ID != "" {
			if err := attachSession(currentSession.ID); err != nil {
				hasSession = false
				currentSession = protocol.SessionInfo{}
				sessions, listErr := newRC.List()
				if listErr != nil || len(sessions) == 0 {
					exitMessage = "mplex: session ended during daemon reload"
					return true, nil
				}
				reconnecting.Store(false)
				return runSwitcher(switcherOpts{
					notice:       "Session ended during daemon reload",
					allowCancel:  false,
					preferCreate: true,
					exitOnEsc:    true,
				})
			}
		}

		// Flush any keystrokes buffered during the brief reconnect window.
		pendingInMu.Lock()
		buffered := pendingStdin
		pendingStdin = nil
		pendingInMu.Unlock()
		if split.isActive() {
			for _, b := range buffered {
				splitInputCh <- b
			}
		} else if hasSession {
			for _, b := range buffered {
				_ = newRC.SendStdin(b)
			}
		}
		return false, nil
	}

	// --- Main event loop ---
	for {
		curRC := getRC()
		select {
		case <-curRC.ReloadingCh:
			exitClient, err := handleMainReload(curRC)
			if err != nil || exitClient {
				return err
			}

		case <-curRC.Done():
			if curRC.IsReloading() {
				exitClient, err := handleMainReload(curRC)
				if err != nil || exitClient {
					return err
				}
				continue
			}
			exitMessage = "mplex: daemon disconnected"
			return nil

		case <-termSigCh:
			_ = curRC.Detach("", "")
			return nil

		case err := <-stdinErrCh:
			_ = curRC.Detach("", "")
			return err

		case ev := <-curRC.DetachedCh:
			if !isStolenDetach(ev) {
				if ev.Reason != "" {
					exitMessage = "mplex: " + ev.Reason
				} else {
					exitMessage = "mplex: detached"
				}
				return nil
			}
			if split.isActive() {
				exitClient, err := handleSplitPaneLost(ev.SessionID, stolenNotice(ev, ev.SessionName))
				if err != nil || exitClient {
					return err
				}
				continue
			}
			// Ignore stale detach events for a session we already switched away from.
			if hasSession && ev.SessionID != "" && ev.SessionID != currentSession.ID {
				continue
			}
			prevName := currentSession.Name
			if hasSession {
				lastSessionID = currentSession.ID
			}
			hasSession = false
			currentSession = protocol.SessionInfo{}
			if opts.WindowTitle {
				_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
			}
			notice := stolenNotice(ev, prevName)
			exitClient, err := runSwitcher(switcherOpts{
				notice:       notice,
				allowCancel:  false,
				preferCreate: true,
				exitOnEsc:    true,
			})
			if err != nil || exitClient {
				return err
			}

		case chunk := <-splitInputCh:
			if split.isActive() {
				dirty, focusChanged := split.handleInput(curRC, getSize(), chunk)
				if dirty {
					_ = applySplitLayout(false)
				} else if focusChanged {
					syncSplitWindowTitle()
				}
			}

		case <-splitResizeCh:
			if split.isActive() {
				_ = applySplitLayout(true)
			}

		case ev := <-curRC.PaneStatesCh:
			if split.isActive() {
				split.updatePaneStates(ev)
			}

		case act := <-hotkeyActionCh:
			switch act {
			case HotkeyLastSession:
				_ = switchToLastSession()
			case HotkeySplitVertical:
				exitClient, err := performSplit(layout.SplitVertical, "", false)
				if err != nil || exitClient {
					return err
				}
			case HotkeySplitHorizontal:
				exitClient, err := performSplit(layout.SplitHorizontal, "", false)
				if err != nil || exitClient {
					return err
				}
			case HotkeyUnsplit:
				_ = unsplitToFocused()
			case HotkeyFocusLeft:
				if split.focusDirection(layout.FocusLeft, getSize()) {
					_ = applySplitLayout(false)
				}
			case HotkeyFocusRight:
				if split.focusDirection(layout.FocusRight, getSize()) {
					_ = applySplitLayout(false)
				}
			case HotkeyFocusUp:
				if split.focusDirection(layout.FocusUp, getSize()) {
					_ = applySplitLayout(false)
				}
			case HotkeyFocusDown:
				if split.focusDirection(layout.FocusDown, getSize()) {
					_ = applySplitLayout(false)
				}
			case HotkeyResizeLeft:
				if split.resizeDirection(layout.FocusLeft) {
					_ = applySplitLayout(false)
				}
			case HotkeyResizeRight:
				if split.resizeDirection(layout.FocusRight) {
					_ = applySplitLayout(false)
				}
			case HotkeyResizeUp:
				if split.resizeDirection(layout.FocusUp) {
					_ = applySplitLayout(false)
				}
			case HotkeyResizeDown:
				if split.resizeDirection(layout.FocusDown) {
					_ = applySplitLayout(false)
				}
			}

		case ev := <-curRC.ClientActionCh:
			switch ev.Action {
			case "last":
				_ = switchToLastSession()
			case "split-v":
				exitClient, err := performSplit(layout.SplitVertical, ev.Target, ev.CreateNew)
				if err != nil || exitClient {
					return err
				}
			case "split-h":
				exitClient, err := performSplit(layout.SplitHorizontal, ev.Target, ev.CreateNew)
				if err != nil || exitClient {
					return err
				}
			case "unsplit":
				_ = unsplitToFocused()
			case "focus":
				var dir layout.FocusDir
				ok := true
				switch strings.ToLower(strings.TrimSpace(ev.Target)) {
				case "left", "l":
					dir = layout.FocusLeft
				case "right", "r":
					dir = layout.FocusRight
				case "up", "u":
					dir = layout.FocusUp
				case "down", "d":
					dir = layout.FocusDown
				case "next", "n", "":
					dir = layout.FocusNext
				case "prev", "p":
					dir = layout.FocusPrev
				default:
					ok = false
				}
				if ok && split.focusDirection(dir, getSize()) {
					_ = applySplitLayout(false)
				}
			}

		case matched := <-triggerOpenCh:
			exitClient, err := runSwitcher(switcherOpts{allowCancel: true, openedWith: matched})
			if err != nil || exitClient {
				return err
			}

		case <-curRC.OpenSwitcherCh:
			exitClient, err := runSwitcher(switcherOpts{allowCancel: true})
			if err != nil || exitClient {
				return err
			}

		case ev := <-curRC.SwitchSessionCh:
			if ev.Target != "" {
				if split.isActive() {
					if pID, inSplit := split.tree.FindPaneBySession(ev.Target); inSplit {
						if split.focusPane(pID) {
							_ = applySplitLayout(false)
						}
					} else {
						prevID := split.focusedSessionID()
						split.setFocusedSession(ev.Target)
						if prevID != "" && prevID != ev.Target {
							lastSessionID = prevID
						}
						_ = applySplitLayout(true)
					}
					continue
				}
				if !hasSession || ev.Target != currentSession.ID {
					if err := attachSession(ev.Target); err != nil && !hasSession {
						exitClient, swErr := runSwitcher(switcherOpts{
							notice:       "Could not switch session: " + err.Error(),
							preferCreate: true,
							exitOnEsc:    true,
						})
						if swErr != nil || exitClient {
							return swErr
						}
					}
				}
			}

		case ev := <-curRC.SessionExitedCh:
			if split.isActive() {
				notice := fmt.Sprintf("Session %q exited (code %d)", ev.SessionName, ev.ExitCode)
				exitClient, err := handleSplitPaneLost(ev.SessionID, notice)
				if err != nil || exitClient {
					return err
				}
				continue
			}
			// Ignore exit events for sessions we already switched away from or killed.
			if !hasSession || ev.SessionID != currentSession.ID {
				continue
			}
			hasSession = false
			currentSession = protocol.SessionInfo{}
			sessions, err := curRC.List()
			if err != nil || len(sessions) == 0 {
				exitMessage = fmt.Sprintf("mplex: session %q exited (code %d)", ev.SessionName, ev.ExitCode)
				return nil
			}
			if opts.WindowTitle {
				_, _ = outWriter.Write([]byte("\x1b]0;\x07"))
			}
			notice := fmt.Sprintf("Session %q exited (code %d)", ev.SessionName, ev.ExitCode)
			exitClient, err := runSwitcher(switcherOpts{notice: notice, exitOnEsc: true})
			if err != nil || exitClient {
				return err
			}
		}
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

func isStolenDetach(ev protocol.DetachedEvent) bool {
	return ev.Stolen || strings.Contains(ev.Reason, "attached by another client")
}

func stolenNotice(ev protocol.DetachedEvent, fallbackName string) string {
	name := ev.SessionName
	if name == "" {
		name = fallbackName
	}
	if name != "" {
		return fmt.Sprintf("Session %q attached by another client", name)
	}
	if ev.Reason != "" {
		return ev.Reason
	}
	return "Session attached by another client"
}

func readWinSize(f *os.File) protocol.WinSize {
	ws, err := pty.GetsizeFull(f)
	if err != nil || ws.Rows == 0 || ws.Cols == 0 {
		return protocol.WinSize{Rows: 24, Cols: 80}
	}
	return protocol.WinSize{
		Rows:   ws.Rows,
		Cols:   ws.Cols,
		XPixel: ws.X,
		YPixel: ws.Y,
	}
}

func drainWinSizes(ch <-chan protocol.WinSize) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func drainStrings(ch <-chan string) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func drainBytes(ch <-chan []byte) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func formatWindowTitle(sessionName, innerTitle string) string {
	name := strings.TrimSpace(sessionName)
	title := strings.TrimSpace(innerTitle)
	if name == "" {
		return title
	}
	prefix := "[" + name + "]"
	if title == "" {
		return prefix
	}
	if strings.HasPrefix(title, prefix) {
		return title
	}
	return prefix + " " + title
}

func formatWindowTitleOSC(sessionName, innerTitle string) []byte {
	formatted := formatWindowTitle(sessionName, innerTitle)
	if formatted == "" {
		return nil
	}
	return []byte("\x1b]0;" + formatted + "\x07")
}
