# mplex

A terminal multiplexer engineered to **act identically to a bare, native terminal** — preserving your terminal emulator's native scrollback, mouse selection, trackpad scrolling, copy/paste, OSC 52 clipboard, Kitty keyboard protocol, **Kitty / Sixel / iTerm2 inline graphics**, hyperlinks, and truecolor — while adding persistent sessions and a fast, fzf-style interactive session switcher.

## How It Works

Unlike `tmux` and `screen` (which run inside the alternate screen buffer and rewrite terminal output through a virtual pane grid), `mplex` uses a **Transparent Passthrough + Shadow VT** architecture:

1. **Live data path (while attached):** Your outer terminal stays on its **main screen buffer**. Raw bytes flow straight between your outer terminal and the active session's PTY — no `TERM` translation, no hijacked mouse, no broken scrollback, and zero-overhead native graphics passthrough.
2. **Shadow VT state tracker (in the background daemon):** Every session's PTY output is passively mirrored into a full VT500/xterm/Kitty state machine tracking scrollback (with soft-wrap reflow), main & alternate screens, **Kitty graphics (direct/file/temp-file/shm, chunked transfers, Unicode placeholders, relative placements, animations), Sixel, and iTerm2 (`OSC 1337`) inline images**, SGR/truecolor/undercurls, OSC 8 hyperlinks, window titles, mouse modes, bracketed paste, cursor style, and Kitty keyboard stacks.
3. **Atomic session switching:** When you switch sessions, `mplex` emits a single synchronized-output frame (`\x1b[?2026h`…`\x1b[?2026l`) that cleanly resets outer modes (and clears prior Kitty graphics without leaking APCs to non-Kitty terminals), clears outer scrollback (`\x1b[3J`), **repopulates your outer terminal's native scrollback buffer and inline images** with the target session's state, paints the main screen (and alt screen on top if running `vim`/`htop`/`yazi`/etc.), and restores exact active modes.
4. **Detached query responder:** When a session has no client attached (or the switcher is open), the daemon answers terminal and graphics capability queries (`DSR`, `DA1/DA2`, `XTVERSION`, `DECRQM`, Kitty keyboard & Kitty graphics `a=q`/acks, `XTSMGRAPHICS`, `XTWINOPS 14t/16t/18t`, `OSC 1337 ReportCellSize`, and snooped `OSC 10/11`) with accurate pixel geometry so backgrounded image apps never stall or misdetect capabilities.

## Installing & Building

Works on **Linux** and **macOS (Apple Silicon `darwin/arm64` & Intel `darwin/amd64`)** with zero CGO dependencies:

```bash
# Install directly with Go (recommended — no Gatekeeper quarantine on macOS)
go install github.com/EricWF/mplex/cmd/mplex@latest

# Or build from a local clone
make build        # builds ./mplex
make install      # installs to $GOPATH/bin/mplex
make release-local # cross-compiles darwin/{arm64,amd64} & linux/{amd64,arm64}
```

Prebuilt tarballs for `darwin/arm64`, `darwin/amd64`, `linux/amd64`, and `linux/arm64` are attached to [GitHub Releases](https://github.com/EricWF/mplex/releases). For example, on an Apple Silicon Mac:

```bash
mkdir -p ~/.local/bin
curl -sSL https://github.com/EricWF/mplex/releases/latest/download/mplex-darwin-arm64.tar.gz | tar -xz -C ~/.local/bin
```

> **Note for macOS:** `mplex` tracks each session's live foreground process via native `sysctl` (`kern.proc.pid`) and live working directory via OSC 7 (automatically emitted by Ghostty, Kitty, WezTerm, iTerm2, and macOS Terminal/zsh).

> **Note on unsigned macOS binaries:** If you download a prebuilt binary from a browser on macOS, Gatekeeper adds a quarantine attribute (`xattr -d com.apple.quarantine ./mplex` clears it; binaries built locally with `go install` or `go build` don't have quarantine attributes).

## Usage

```bash
# Start a session (or resume if detached).
# When another terminal window is already running an mplex session,
# opens the session creation/picker screen instead of stealing it!
./mplex

# Attach to (or create) a named session
./mplex api

# Open the fzf-style session switcher immediately
./mplex --pick

# Manage sessions from the CLI
./mplex list                # list sessions (--state needs_input to filter; --wide for client/window columns)
./mplex clients             # list attached interactive windows (PIDs, TTY, window metadata)
./mplex state needs-input -m "Approve Bash" --clear-on-input  # mark/dismiss session agent state
./mplex status              # check if current shell is inside an mplex session (supports -q, --name, --json)
./mplex new work -c ~/projects/work
./mplex new build -d -- make watch
./mplex rename work backend
./mplex kill build
./mplex detach

# Check GitHub Releases and upgrade in place (also live-upgrades the running daemon without closing sessions!)
./mplex update
./mplex update --check

# Live-upgrade the running daemon in place after a manual build / go install (zero-downtime, preserves all sessions & scrollback)
./mplex reload
```

> **Live daemon upgrades & auto-update checks:** Starting with `v0.6.0`, the switcher header displays the running daemon's version (highlighting any mismatch against the CLI), and `mplex reload` (or `mplex update`) upgrades the running daemon in place via `execve` — preserving PID, child shells, PTY file descriptors, full scrollback/VT/graphics state, and transparently reconnecting attached windows (single-pane, split-pane, open switcher, and `mplex follow`). On interactive startup, tagged release builds check GitHub Releases at most once every 24 hours (cached locally) and prompt before downloading, SHA-256-verifying, and replacing the binary. Set `MPLEX_NO_UPDATE_CHECK=1` to disable automatic checks.

## Triggering the Session Switcher

### Option 1: In-band hotkeys
All hotkeys work across legacy encoding, **Kitty keyboard protocol (`CSI u`)**, and **xterm `modifyOtherKeys`** with zero Escape-key lag, and every hotkey is configurable in `config.toml`, env vars, or CLI flags:

| Default Key | Action | Config Key |
|---|---|---|
| `Ctrl+\` | Open the fzf-style session switcher (tap twice for literal `Ctrl+\`) | `key` (`MPLEX_KEY`) |
| `Ctrl+^` (`Ctrl+6`) | Jump back and forth to the previous session | `last_key` (`MPLEX_LAST_KEY`) |
| `Alt+\|` | Split vertically side-by-side (opens session picker for the new pane) | `split_v_key` (`MPLEX_SPLIT_V_KEY`) |
| `Alt+-` | Split horizontally top/bottom (opens session picker for the new pane) | `split_h_key` (`MPLEX_SPLIT_H_KEY`) |
| `Alt+z` | Unsplit back to focused pane in full native mode (keeps other sessions alive) | `unsplit_key` (`MPLEX_UNSPLIT_KEY`) |
| `Alt+Arrows` | Move focus between panes *(only intercepted while split; pass through when unsplit)* | `focus_*_key` |
| `Alt+Shift+Arrows` / drag divider | Resize split panes *(while split)* | — |

> **Split-pane fidelity:** Single-pane mode stays 100% transparent native passthrough (`Alt+z` and `Alt+Arrows` pass straight through untouched). While split, `mplex` runs a 60fps synchronized row-diffing compositor preserving truecolor, undercurls, wide glyphs, **OSC 8 clickable hyperlinks**, **Kitty / Sixel / iTerm2 inline graphics**, **OSC 52 clipboard passthrough**, focused-pane **Kitty keyboard protocol / bracketed paste / focus events / cursor shapes**, coordinate-translated mouse forwarding for TUIs, per-pane scrollback scrolling, and per-pane drag-to-select (OSC 52 copy without bleeding across dividers). Unsplitting (`Alt+z`) restores full native single-pane passthrough and remembers the collapsed pane as your previous session so `Ctrl+^` flips right back to it.

### Option 2: Zero-byte interception (out-of-band terminal keybindings)
Run `mplex` with `--key=none` (or `export MPLEX_KEY=none`) so **literally zero keyboard bytes** are ever intercepted, and bind native shortcuts in your terminal emulator to `mplex switch`, `mplex last` (or `mplex switch -`), `mplex split [-v|-h]`, `mplex unsplit`, and `mplex focus <left|right|up|down|next|prev>`.

For example, in **Ghostty** (`~/.config/ghostty/config`) or **Kitty** / **WezTerm**, bind `Cmd+K` to `mplex switch`, `Cmd+D` to `mplex split -v`, `Cmd+Shift+D` to `mplex split -h`, `Cmd+Shift+Enter` to `mplex unsplit`, and `Ctrl+Tab` to `mplex last`.

## Switcher Keybindings

| Key | Action |
|---|---|
| Type anything | Fuzzy-filter by name, command, directory, or title |
| `Enter` | Switch to selected session (or create if `+ Create new session` is selected) |
| `Tab` | Quick-toggle to previously active session |
| `Alt+Enter` / `Ctrl+O` | Force-create a new session (using typed query as name) |
| `Up`/`Down` / `Ctrl+P`/`Ctrl+N` / `Ctrl+K`/`Ctrl+J` | Move selection (mouse wheel & click also work) |
| `Alt+Up`/`Alt+Down` / `Shift+Up`/`Shift+Down` / `Ctrl+B`/`Ctrl+F` | Scroll the live preview pane through scrollback (mouse wheel over right pane also works) |
| `Ctrl+R` | Rename selected session inline |
| `Ctrl+X` | Enter multi-select delete mode (`Space`/`x`/click: mark, `Tab`: mark & next, `a`: toggle all, `Enter`: confirm batch delete, `Esc`: cancel) |
| `Ctrl+D` / `Alt+D` | Detach cleanly (sessions keep running in background) |
| `Esc` / `Ctrl+C` | Cancel and return seamlessly to current session (or quit when opened unattached) |
| Trigger key (2nd tap) | Send literal trigger key to current session |

> **Multi-window & Switcher Highlights:**
> - **Window titles:** Outer terminal titles are tagged with `[session]` (or `[session] inner title`) so multiple OS windows stay easy to distinguish (disable with `--window-title=false`, `MPLEX_WINDOW_TITLE=0`, or `window_title = false` in `config.toml`).
> - **Activity & bell badges:** Background sessions show live unread-output and bell indicators in the switcher and auto-refresh the preview pane while open.
> - **Smart default names:** Unnamed sessions default to the current directory basename (`api`, `api-2`, …), or switch to legacy numeric naming via `--naming=numeric` / `MPLEX_NAMING=numeric` / `naming = "numeric"`.

## Automation, MCP & LLM-Friendly CLI

Every session-management command works non-interactively and supports `--json` output, and `mplex` ships a **built-in stdio MCP server** with zero external dependencies:

```bash
# Structured session inventory (includes id, pid, fg_pid, fg_command, cwd, title, state, state_message, scrollback, generation, attached, client.{pid,ppid,terminal_pid,terminal_name,tty,window}, unread_output, has_bell)
mplex list --json
mplex list --state needs_input --json

# Mark or dismiss agent/attention state (working, needs_input, idle, clear; defaults to $MPLEX_SESSION_ID)
mplex state working -q
mplex state needs-input -m "Approve Bash command" --clear-on-input -q
mplex state idle -q
mplex state clear -q

# List all attached interactive terminal windows (PIDs, ancestor terminal PID, TTY, outer window title & display/terminal IDs, displayed/focused sessions)
mplex clients --json

# Create detached sessions with structured metadata output (optional --rows/--cols)
mplex new api -d -c ~/projects/api --rows 40 --cols 140 --json -- npm run dev

# Read live screen or scrollback output from any session (soft-wrapped lines joined by default)
mplex capture api --scrollback --lines 100
mplex capture api --json

# Stream live read-only output without detaching or stealing the user's window
mplex follow api --history
mplex logs -f api

# Wait for a regex match, idle period, or session exit (no clumsy sleep/poll loops)
mplex wait api --match "listening on :8080" --timeout 30s --json
mplex wait api --idle 2s --json
mplex wait build --exit --timeout 5m --json

# Send commands or mode-aware keys (DECCKM, Kitty CSI u, modifyOtherKeys) without detaching/stealing the user's window
mplex send api "npm test" --enter                  # --enter is paced separately from text for Ink/Claude Code TUIs
mplex send api --key shift-tab --key shift-enter   # supports shift-enter, shift-tab, alt-enter, opt-*, f1-f12
mplex send api --pre-key esc ":wq" --enter         # send keys before text, or --paste for bracketed paste (?2004h)
mplex send api --key ctrl-c --json
# Guarded send: only write if session generation still matches the captured value (atomic check under session lock)
mplex send api "yes" --enter --if-generation 42

# Remotely switch the active terminal window to a target session
mplex switch api --json

# Rename or kill sessions with JSON responses
mplex rename api backend --json
mplex kill backend --json
```

### Built-in MCP Server (`mplex mcp`)

Point Claude Code, Cursor, Antigravity, or any MCP-compatible client at `mplex mcp` over stdio to expose `list_sessions`, `set_session_state`, `list_clients`, `create_session`, `capture_session`, `send_input`, `switch_session`, `wait_session`, `rename_session`, and `kill_session` natively:

```json
{
  "mcpServers": {
    "mplex": {
      "command": "mplex",
      "args": ["mcp"]
    }
  }
}
```

### Claude Code Hooks Integration (Session Activity & Attention States)

Because `mplex` injects `MPLEX_SESSION_ID` and `MPLEX_SOCKET` into every session and `mplex state -q` exits 0 silently outside `mplex`, you can wire Claude Code hooks directly in `~/.claude/settings.json` to display `working`, `needs_input`, and `idle` badges in the switcher, split-pane headers, `mplex list`, and MCP:

```json
{
  "hooks": {
    "UserPromptSubmit": [{ "hooks": [{ "type": "command", "command": "mplex state working -q" }] }],
    "PreToolUse": [{ "hooks": [{ "type": "command", "command": "mplex state working -q" }] }],
    "Notification": [{ "hooks": [{ "type": "command", "command": "mplex state needs_input -m 'Needs input' --clear-on-input -q" }] }],
    "Stop": [{ "hooks": [{ "type": "command", "command": "mplex state idle -q" }] }],
    "SessionEnd": [{ "hooks": [{ "type": "command", "command": "mplex state clear -q" }] }]
  }
}
```

## Configuration, Completions & Workspaces

```bash
# Create & inspect ~/.config/mplex/config.toml (precedence: CLI flags > MPLEX_* env > config.toml > defaults)
mplex config --init
mplex config

# Install shell completions with live dynamic session-name completion
mplex completion fish > ~/.config/fish/completions/mplex.fish
mplex completion zsh  > "${fpath[1]}/_mplex"
mplex completion bash > ~/.local/share/bash-completion/completions/mplex

# Save & restore session layouts (names + working directories + optional scrollback tail)
mplex save work --with-scrollback
mplex restore work
```

> **Homebrew tap (optional for maintainers):** [release.yml](.github/workflows/release.yml) includes an opt-in step (guarded on `HOMEBREW_TAP_TOKEN`) that uses `scripts/render-homebrew-formula.sh` to automatically update `Formula/mplex.rb` in `EricWF/homebrew-tap` on every release.
