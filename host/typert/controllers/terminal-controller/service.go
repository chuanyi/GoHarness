package terminalcontroller

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"gocordis/cordis"

	"go-harness/core/agent"
	persistence "go-harness/core/session-persistence"
	subprocess "go-harness/host/subprocess"
	localsub "go-harness/host/subprocess/local"
	gateway "go-harness/host/typert/gateway"
)

// Config is the controller's deployment-time limits (mirrors dsh
// packages/api/terminal-controller/src/index.ts:25-58).
type Config struct {
	// MaxTerminals per Session (dsh default 8).
	MaxTerminals int
	// MaxCols / MaxRows — upper bound on new-terminal dimensions.
	MaxCols int
	MaxRows int
	// Scrollback is the bounded scrollback rows retained for recovery.
	Scrollback int
	// MaxInputBytes — one write request's max UTF-8 bytes (dsh default 64 KiB).
	MaxInputBytes int
	// ShellCandidates — list of shells the FE dropdown shows in addition
	// to the host's verified binaries.
	ShellCandidates []string
	// Shell is the optional explicit profile (path/name/args); absent
	// means "use environment default".
	Shell *TerminalShell
	// DisposeGraceMs — provider termination grace period before SIGKILL.
	DisposeGraceMs int
}

// DefaultConfig mirrors the dsh defaults (terminal-controller
// index.ts:80-92).
func DefaultConfig() Config {
	return Config{
		MaxTerminals:    8,
		MaxCols:         500,
		MaxRows:         200,
		Scrollback:      1000,
		MaxInputBytes:   64 * 1024,
		ShellCandidates: []string{"zsh", "bash", "fish", "pwsh", "powershell", "cmd"},
		DisposeGraceMs:  1000,
	}
}

// Controller is the browser-facing terminal Remote bridge.
type Controller struct {
	ctx         *cordis.Context
	gateway     *gateway.Gateway
	agents      *agent.AgentRegistry
	sub         *localsub.Runtime
	persistence *persistence.Store
	cfg         Config

	mu     sync.Mutex
	owners map[string]*ownerState // sessionID → owner state
	// byWebID maps WebTerminalID → owner key for O(1) reverse lookups
	// across the controller's lifetime. Browser IDs are unique per
	// Session; cross-Session collisions are guarded at create time.
	byWebID map[WebTerminalID]*ownerKey

	// sequence is a per-controller monotonically increasing counter for
	// stream frames; shared across all owner states.
	sequence atomic.Uint64
}

// ownerKey identifies an owner in the byWebID map.
type ownerKey struct {
	sessionID string
	owner     *ownerState
}

// ownerState is the per-Session controller-side state.
type ownerState struct {
	lifetime  context.Context
	cancel    context.CancelFunc
	closed    map[WebTerminalID]struct{}         // ids closed within this Session
	terminals map[WebTerminalID]*browserTerminal // live terminals
}

// browserTerminal is the per-terminal controller-side state.
type browserTerminal struct {
	infoMu sync.Mutex
	info   WebTerminalInfo
	handle subprocess.TerminalHandle

	// scrollback is the bounded UTF-8 buffer used to recover new
	// followers. The producer is the central pumpOutput goroutine;
	// the consumer is the follow-stream snapshot. A simple bounded
	// buffer is enough: the client (xterm headless) interprets
	// raw bytes.
	scrollbackMu sync.Mutex
	scrollback   []byte

	// sequence is the per-terminal stream sequence counter shared
	// across all follow streams on this terminal. The contract mirrors
	// dsh BrowserTerminal.sequence (terminal.ts:14, 19):
	//
	//	snapshot uses sequence = current (NO increment)
	//	output   uses sequence = ++current (increment)
	//
	// Why: multiple follow streams (e.g. two browser tabs) on the
	// same terminal see the same broadcast output frames with the
	// SAME sequence numbers. Each tab's local FE consumer starts
	// tracking at its own snapshot's sequence — so:
	//
	//   Tab A opens at sequence=0  →  snap=0, out=1,2,3
	//   Tab B opens at sequence=2  →  snap=2, out=3,4,5
	//
	// Both tabs' local sequence grows by exactly +1 within their
	// own stream, satisfying the FE consume() invariant. The "no
	// increment on snapshot" rule is what makes multi-tab safe.
	sequence atomic.Uint64

	// subs is the per-subscriber channel list for terminal/follow.
	// pumpOutput fans out each PTY byte chunk to every registered
	// channel. close() closes all channels after the central pump
	// drains. New followers can join at any time and the central
	// pump keeps running until the PTY closes or the owner disposes.
	subMu       sync.Mutex
	subs        []chan frameChunk
	outputDone  bool
	subsMu      sync.Mutex
	subscribers int

	// controllerID is the current exclusive input attachment; nil when
	// no attachment holds the keyboard. Lazy-promoted in write/resize
	// if the caller matches.
	ctrlMu       sync.Mutex
	controllerID *TerminalAttachmentID
}

// newController builds a Controller with the default Config. Tests
// can swap cfg after construction.
func newController(
	ctx *cordis.Context,
	gw *gateway.Gateway,
	agents *agent.AgentRegistry,
	sub *localsub.Runtime,
	pst *persistence.Store,
) *Controller {
	return &Controller{
		ctx:         ctx,
		gateway:     gw,
		agents:      agents,
		sub:         sub,
		persistence: pst,
		cfg:         DefaultConfig(),
		owners:      map[string]*ownerState{},
		byWebID:     map[WebTerminalID]*ownerKey{},
	}
}

// owner returns (and lazily creates) the per-Session state.
func (c *Controller) owner(sessionID string) *ownerState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if o, ok := c.owners[sessionID]; ok {
		return o
	}
	var lifetime context.Context
	var cancel context.CancelFunc
	if c.ctx != nil {
		lifetime, cancel = context.WithCancel(c.ctx.Std())
	} else {
		lifetime, cancel = context.WithCancel(context.Background())
	}
	o := &ownerState{
		lifetime:  lifetime,
		cancel:    cancel,
		closed:    map[WebTerminalID]struct{}{},
		terminals: map[WebTerminalID]*browserTerminal{},
	}
	c.owners[sessionID] = o
	// Detach when the cordis context shuts down (skip in tests).
	if c.ctx != nil {
		_ = c.ctx.Effect(func() (func() error, error) {
			return func() error {
				c.disposeOwner(sessionID)
				return nil
			}, nil
		})
	}
	return o
}

// disposeOwner closes all terminals for a Session and removes it
// from the controller's maps.
func (c *Controller) disposeOwner(sessionID string) {
	c.mu.Lock()
	o := c.owners[sessionID]
	if o == nil {
		c.mu.Unlock()
		return
	}
	delete(c.owners, sessionID)
	terminals := make([]*browserTerminal, 0, len(o.terminals))
	for id, t := range o.terminals {
		terminals = append(terminals, t)
		delete(c.byWebID, id)
	}
	c.mu.Unlock()

	o.cancel()
	for _, t := range terminals {
		_ = t.handle.Terminate()
	}
}

// ── Unary method registration ────────────────────────────────────────

func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[terminalShellsReq](g, "terminal/shells", c.handleShells)
	gateway.RegisterTyped[terminalEnvironmentReq](g, "terminal/environment", c.handleEnvironment)
	gateway.RegisterTyped[terminalListReq](g, "terminal/list", c.handleList)
	gateway.RegisterTyped[terminalCreateReq](g, "terminal/create", c.handleCreate)
	gateway.RegisterTyped[terminalWriteReq](g, "terminal/write", c.handleWrite)
	gateway.RegisterTyped[terminalResizeReq](g, "terminal/resize", c.handleResize)
	gateway.RegisterTyped[terminalRenameReq](g, "terminal/rename", c.handleRename)
	gateway.RegisterTyped[terminalCloseReq](g, "terminal/close", c.handleClose)
}

func (c *Controller) registerStreams() {
	g := c.gateway
	gateway.RegisterTypedStream[terminalFollowReq](g, "terminal/follow", c.serveFollow)
	gateway.RegisterTypedStream[terminalRetainReq](g, "terminal/retain", c.serveRetain)
}

// ── Handlers: shells + environment ───────────────────────────────────

// handleShells returns the verified shell profiles the FE dropdown
// renders. We probe ShellCandidates against PATH (or the platform's
// well-known paths on Windows) and emit one TerminalShell per hit.
//
// The explicit Config.Shell profile, when set, is the first item.
func (c *Controller) handleShells(_ *cordis.Context, _ terminalShellsReq) (any, *gateway.RpcError) {
	return c.discoverShells(), nil
}

// discoverShells probes each ShellCandidate and returns one
// TerminalShell per resolved binary. Order: configured profile
// first, then the discovered candidates in their original order
// (deduplicated by path).
func (c *Controller) discoverShells() []TerminalShell {
	seen := map[string]struct{}{}
	out := []TerminalShell{}
	if c.cfg.Shell != nil {
		out = append(out, *c.cfg.Shell)
		seen[c.cfg.Shell.Path] = struct{}{}
	}
	for _, name := range c.cfg.ShellCandidates {
		path, args := c.resolveShellCandidate(name)
		if path == "" {
			continue
		}
		if _, dup := seen[path]; dup {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, TerminalShell{
			Path: path,
			Args: args,
			Name: name,
		})
	}
	if len(out) == 0 {
		// Last-resort fallback: emit /bin/sh or cmd.exe so the FE
		// dropdown isn't empty (the user can still see what's there).
		if runtime.GOOS == "windows" {
			out = append(out, TerminalShell{Path: "cmd.exe", Args: nil, Name: "cmd"})
		} else {
			out = append(out, TerminalShell{Path: "/bin/sh", Args: nil, Name: "sh"})
		}
	}
	return out
}

// resolveShellCandidate looks up one candidate by name. On POSIX
// exec.LookPath is enough; on Windows we additionally probe PATH for
// pwsh / powershell variants via the *.exe PATHEXT.
func (c *Controller) resolveShellCandidate(name string) (path string, args []string) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	if runtime.GOOS == "windows" {
		// LookPath already considers PATHEXT for *.exe suffixes,
		// but the candidate may not include the suffix; try with .exe.
		if p, err := exec.LookPath(name + ".exe"); err == nil {
			switch name {
			case "pwsh", "powershell":
				return p, []string{"-NoLogo"}
			}
			return p, nil
		}
	}
	return "", nil
}

// handleEnvironment returns the cwd + limits for new terminals. The
// cwd falls back to the live Session's header cwd (set by agent/instructions
// at spawn time), then to the persisted header cwd for a not-yet-materialized
// session, then to sandbox-policy's workspaceRoot, then to the harness
// process working directory.
func (c *Controller) handleEnvironment(_ *cordis.Context, req terminalEnvironmentReq) (any, *gateway.RpcError) {
	cwd := c.resolveCwd(req.AgentID)
	return TerminalEnvironment{
		Cwd:           cwd,
		MaxInputBytes: c.cfg.MaxInputBytes,
		MaxCols:       c.cfg.MaxCols,
		MaxRows:       c.cfg.MaxRows,
		Scrollback:    c.cfg.Scrollback,
	}, nil
}

// resolveCwd walks the agent → session → header chain to recover the
// Session's current working directory, with two fallbacks.
//
// agents.Get only resolves *live* agents (core/agent/agent.go:807-813
// doc: "resolves a live agent by id"). A session reopened after a
// restart is not live until something materializes it (sending a
// message, etc.) — clicking "新建终端" in the sidebar right after
// reopening an old session is not one of those triggers. Before this
// fix that miss fell straight through to sandboxPolicy.WorkspaceRoot()
// (or the harness process cwd), so every new terminal on a
// not-yet-materialized old session landed in the wrong directory. The
// persisted header (read directly off disk, no full log replay — see
// session-controller/resume.go's resumeIndex) recovers the real cwd
// without forcing materialization.
func (c *Controller) resolveCwd(agentID string) string {
	if a, ok := c.agents.Get(agentID); ok {
		if hdr := a.Session().Header(); hdr.Cwd != "" {
			return strings.TrimSpace(hdr.Cwd)
		}
	}
	if c.persistence != nil {
		if hdr, err := c.persistence.ReadHeader(agentID); err == nil && strings.TrimSpace(hdr.Cwd) != "" {
			return strings.TrimSpace(hdr.Cwd)
		}
	}
	if sp, ok := cordis.GetAs[sandboxPolicy](c.ctx, "sandboxPolicy"); ok {
		if root := sp.WorkspaceRoot(); strings.TrimSpace(root) != "" {
			return root
		}
	}
	// Last resort: process working directory.
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return ""
}

// sandboxPolicy is the slice of host/sandbox-policy the controller
// uses to recover the workspace root when the Session has no cwd.
// Kept as a tiny interface so the import surface stays small.
type sandboxPolicy interface {
	WorkspaceRoot() string
}

// ── Handlers: list ──────────────────────────────────────────────────

// handleList returns the Session's currently retained terminals
// without activating the agent (dsh terminal-controller/src/index.ts:144).
func (c *Controller) handleList(_ *cordis.Context, req terminalListReq) (any, *gateway.RpcError) {
	o := c.owner(req.SessionID)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]WebTerminalInfo, 0, len(o.terminals))
	for _, t := range o.terminals {
		out = append(out, t.snapshot())
	}
	return out, nil
}

// snapshot returns the current info view for a terminal. Caller must
// not hold any lock.
func (t *browserTerminal) snapshot() WebTerminalInfo {
	t.infoMu.Lock()
	info := t.info
	t.infoMu.Unlock()
	t.ctrlMu.Lock()
	info.ControllerID = t.controllerID
	t.ctrlMu.Unlock()
	return info
}

// ── Handlers: create ────────────────────────────────────────────────

// handleCreate spawns a new PTY and publishes it under the supplied
// web ID. Idempotent for an existing live terminal (dsh index.ts:165-172).
//
// Wire shape (confirmed 2026-09-24 against a live browser call): the FE
// declares `agentId` as its own positional param but groups the rest of
// TerminalCreateRequest (id/cols/rows/shellPath) under wire:"request" —
// a HYBRID of DecodeEnvelope's two typed-remote shapes, not pure flat
// args: {args:{agentId:"...", request:{id,cols,rows,shellPath?}}}.
// DecodeEnvelope merges both (args' own flat keys, then args.request's)
// into this struct — see its doc comment and
// TestDecodeEnvelope_ArgsRequestWithFlatSibling. Before that merge shipped,
// AgentID silently decoded to "" (no error), filing every created
// terminal under owner("") while terminal/retain and terminal/follow
// (both flat-args, correctly keyed by the real session id) reported
// "Terminal no longer exists in this Session" — the user-visible bug
// was "终端画面传输异常，请重新连接" (invalidOutput) on every new terminal.
func (c *Controller) handleCreate(_ *cordis.Context, req terminalCreateReq) (any, *gateway.RpcError) {
	if _, ok := parseWebTerminalID(string(req.ID)); !ok {
		return nil, gateway.NewRpcError("gateway/bad-request", "invalid terminal identity")
	}
	if req.Cols < 2 || req.Cols > c.cfg.MaxCols ||
		req.Rows < 1 || req.Rows > c.cfg.MaxRows {
		return nil, gateway.NewRpcError("gateway/bad-request", "terminal dimensions exceed the configured limits")
	}
	o := c.owner(req.AgentID)
	c.mu.Lock()
	existing, rpcErr := c.checkCreateLocked(req.AgentID, o, req.ID)
	c.mu.Unlock()
	if rpcErr != nil {
		return nil, rpcErr
	}
	if existing != nil {
		return existing.snapshot(), nil
	}

	shell := c.pickShell(req.ShellPath)
	if shell == nil {
		return nil, gateway.NewRpcError("gateway/bad-request", "selected shell is not available in this execution environment")
	}

	cwd := c.resolveCwd(req.AgentID)
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok && key != "" {
			env[key] = value
		}
	}
	env["DSH_SESSION_ID"], env["TERM"] = req.AgentID, "xterm-256color"
	spec := subprocess.TerminalSpawnSpec{
		Argv:         append([]string{shell.Path}, shell.Args...),
		Cwd:          cwd,
		Rows:         req.Rows,
		Cols:         req.Cols,
		TerminalType: "xterm-256color",
		Env:          env,
		GraceMs:      c.cfg.DisposeGraceMs,
		Signal:       o.lifetime,
	}
	handle, err := c.sub.SpawnTerminal(spec)
	if err != nil {
		return nil, mapSpawnError(err)
	}

	info := WebTerminalInfo{
		ID:    req.ID,
		Title: shell.Name,
		Shell: *shell,
		Cwd:   cwd,
		Cols:  req.Cols,
		Rows:  req.Rows,
		State: "running",
	}
	bt := &browserTerminal{
		info:       info,
		handle:     handle,
		scrollback: make([]byte, 0, c.cfg.Scrollback*256),
	}

	c.mu.Lock()
	existing, rpcErr = c.checkCreateLocked(req.AgentID, o, req.ID)
	if rpcErr != nil || existing != nil {
		c.mu.Unlock()
		_ = handle.Terminate()
		if rpcErr != nil {
			return nil, rpcErr
		}
		return existing.snapshot(), nil
	}
	o.terminals[req.ID] = bt
	c.byWebID[req.ID] = &ownerKey{sessionID: req.AgentID, owner: o}
	c.mu.Unlock()

	// Background goroutine: drain PTY output → scrollback; flip state
	// to exited when the handle closes.
	go c.pumpOutput(o, bt)

	return bt.snapshot(), nil
}

// pickShell resolves the user-supplied shellPath to one of the
// discovered shells; absent path = use the default (first discovered).
//
// Windows is case-insensitive on file paths; the FE may pass
// `C:\Windows\System32\cmd.exe` while exec.LookPath reports
// `C:\Windows\system32\cmd.exe` (lowercase system32). A byte-exact
// match misses and surfaces "selected shell is not available" even
// when the binary clearly exists. Lower-case comparison for Windows
// keeps both sides happy without affecting POSIX paths.
func (c *Controller) pickShell(path string) *TerminalShell {
	shells := c.discoverShells()
	if path == "" {
		return &shells[0]
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	for i := range shells {
		candidate := shells[i].Path
		if runtime.GOOS == "windows" {
			candidate = strings.ToLower(candidate)
		}
		if candidate == path {
			return &shells[i]
		}
	}
	return nil
}

// pumpOutput is the central goroutine that owns the single legal
// reader of bt.handle.Output(). It does three things per chunk:
//
//  1. appends to bt.scrollback (bounded by cfg.Scrollback * 256 bytes),
//     so a future subscriber's snapshot can replay the accumulated
//     screen state;
//  2. increments bt.sequence ONCE per chunk and broadcasts a
//     (sequence, chunk) tuple to every registered subscriber channel
//     so all subscribers see the same sequence for the same chunk
//     (matching dsh's broadcast({sequence: ++this.sequence, ...}) —
//     dsh single sequence shared across followers);
//  3. drops the chunk for any subscriber whose channel is full so a
//     slow FE consumer can't backpressure the central reader.
//
// When the handle's Done() channel closes, the loop finalizes the
// state, closes every subscriber channel, and exits. The owner
// dispose path is a no-op for the pump itself — disposing the owner
// triggers handle.Terminate() which closes Done().
func (c *Controller) pumpOutput(o *ownerState, bt *browserTerminal) {
	go func() {
		buf := make([]byte, 4096+utf8.UTFMax)
		carry := 0
		for {
			n, err := bt.handle.Output().Read(buf[carry:])
			end := carry + n
			cut := end
			if err == nil {
				cut = completeUTF8Prefix(buf[:end])
			}
			if cut > 0 {
				// Snapshot retention.
				bt.scrollbackMu.Lock()
				bt.scrollback = append(bt.scrollback, buf[:cut]...)
				if limit := c.cfg.Scrollback * 256; len(bt.scrollback) > limit {
					start := len(bt.scrollback) - limit
					for start < len(bt.scrollback) && !utf8.RuneStart(bt.scrollback[start]) {
						start++
					}
					bt.scrollback = append(bt.scrollback[:0], bt.scrollback[start:]...)
				}
				// Increment sequence ONCE per chunk; broadcast a copy to
				// every subscriber with that sequence pre-assigned.
				seq := bt.nextSequence()
				chunk := append([]byte(nil), buf[:cut]...)
				bt.subMu.Lock()
				for _, ch := range bt.subs {
					select {
					case ch <- frameChunk{seq: seq, data: chunk}:
					default:
					}
				}
				bt.subMu.Unlock()
				bt.scrollbackMu.Unlock()
			}
			carry = copy(buf, buf[cut:end])
			if err != nil {
				if err != io.EOF {
					c.ctx.Logger().Debug("terminal-controller: PTY output drained", "error", err.Error())
				}
				break
			}
		}
		// Close every subscriber channel so serveFollow drains its
		// select-loop and emits a final state frame.
		bt.subMu.Lock()
		for _, ch := range bt.subs {
			close(ch)
		}
		bt.subs = nil
		bt.outputDone = true
		bt.subMu.Unlock()
	}()

	// Wait for the handle to exit; flip state on close.
	select {
	case outcome := <-bt.handle.Done():
		bt.infoMu.Lock()
		bt.info.State, bt.info.ExitCode = "exited", outcome.ExitCode
		bt.infoMu.Unlock()
	case <-o.lifetime.Done():
		// Owner disposed; the pump goroutine above will exit when the
		// handle is terminated.
	}
}

// JSON encodes strings, so leave an incomplete rune for the next PTY read.
func completeUTF8Prefix(data []byte) int {
	for start := len(data) - 1; start >= 0 && start >= len(data)-utf8.UTFMax; start-- {
		if utf8.RuneStart(data[start]) {
			if !utf8.FullRune(data[start:]) {
				return start
			}
			break
		}
	}
	return len(data)
}

// frameChunk carries the per-chunk sequence assigned by the central
// pumpOutput. Each follower sees the same seq for the same chunk
// (single increment per chunk). Sized to hold the snapshot frame
// payload in tests as well.
type frameChunk struct {
	seq  int
	data []byte
}

// ── Handlers: write / resize / rename ───────────────────────────────

func (c *Controller) handleWrite(_ *cordis.Context, req terminalWriteReq) (any, *gateway.RpcError) {
	if len(req.Data) > c.cfg.MaxInputBytes {
		return nil, gateway.NewRpcError("gateway/bad-request", "terminal input exceeds the configured limit")
	}
	bt, rpcErr := c.lookupTerminal(req.AgentID, req.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if !bt.acquireController(req.AttachmentID) {
		return nil, gateway.RpcErr("terminal/control-unavailable",
			"Terminal input is controlled by another attachment",
			map[string]any{"reason": "read-only"})
	}
	if bt.snapshot().State != "running" {
		bt.releaseController(req.AttachmentID)
		return nil, gateway.RpcErr("terminal/control-unavailable",
			"Terminal is not running",
			map[string]any{"reason": "not-running"})
	}
	if err := bt.handle.Write(req.Data); err != nil {
		bt.releaseController(req.AttachmentID)
		return nil, mapWriteError(err)
	}
	return nil, nil
}

func (c *Controller) handleResize(_ *cordis.Context, req terminalResizeReq) (any, *gateway.RpcError) {
	if req.Cols < 2 || req.Cols > c.cfg.MaxCols ||
		req.Rows < 1 || req.Rows > c.cfg.MaxRows {
		return nil, gateway.NewRpcError("gateway/bad-request", "terminal dimensions exceed the configured limits")
	}
	bt, rpcErr := c.lookupTerminal(req.AgentID, req.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if !bt.acquireController(req.AttachmentID) {
		return nil, gateway.RpcErr("terminal/control-unavailable",
			"Terminal input is controlled by another attachment",
			map[string]any{"reason": "read-only"})
	}
	if bt.snapshot().State != "running" {
		bt.releaseController(req.AttachmentID)
		return nil, gateway.RpcErr("terminal/control-unavailable",
			"Terminal is not running",
			map[string]any{"reason": "not-running"})
	}
	if err := bt.handle.Resize(req.Cols, req.Rows); err != nil {
		bt.releaseController(req.AttachmentID)
		return nil, mapResizeError(err)
	}
	bt.infoMu.Lock()
	bt.info.Cols = req.Cols
	bt.info.Rows = req.Rows
	bt.infoMu.Unlock()
	return nil, nil
}

func (c *Controller) handleRename(_ *cordis.Context, req terminalRenameReq) (any, *gateway.RpcError) {
	title := strings.TrimSpace(req.Title)
	if title == "" || len(title) > 120 {
		return nil, gateway.NewRpcError("gateway/bad-request", "terminal title must contain 1-120 characters")
	}
	bt, rpcErr := c.lookupTerminal(req.AgentID, req.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	bt.infoMu.Lock()
	bt.info.Title = title
	bt.infoMu.Unlock()
	return nil, nil
}

// checkCreateLocked checks the reservation before spawn and before publication.
func (c *Controller) checkCreateLocked(sessionID string, o *ownerState, id WebTerminalID) (*browserTerminal, *gateway.RpcError) {
	if c.owners[sessionID] != o || o.lifetime.Err() != nil {
		return nil, gateway.NewRpcError("terminal/unavailable", "session disposed during terminal create")
	}
	if _, closed := o.closed[id]; closed {
		return nil, gateway.NewRpcError("terminal/unavailable", "Terminal was closed in this Session")
	}
	if existing := c.byWebID[id]; existing != nil && existing.owner != o {
		return nil, gateway.NewRpcError("gateway/bad-request", "terminal identity already exists in another Session")
	}
	if existing := o.terminals[id]; existing != nil {
		return existing, nil
	}
	if len(o.terminals) >= c.cfg.MaxTerminals {
		return nil, gateway.RpcErr("terminal/limit-reached", "Session terminal limit reached", map[string]any{"limit": c.cfg.MaxTerminals})
	}
	return nil, nil
}

// ── Handlers: close ──────────────────────────────────────────────────

func (c *Controller) handleClose(_ *cordis.Context, req terminalCloseReq) (any, *gateway.RpcError) {
	o := c.owner(req.AgentID)
	c.mu.Lock()
	o.closed[req.ID] = struct{}{}
	bt, ok := o.terminals[req.ID]
	if ok {
		delete(o.terminals, req.ID)
		if key := c.byWebID[req.ID]; key != nil && key.owner == o {
			delete(c.byWebID, req.ID)
		}
	}
	c.mu.Unlock()
	if !ok {
		// already gone
		return nil, nil
	}
	// Wait for in-flight subscribers to drain so the close sees their
	// final frames; we cap the wait to avoid hanging when a client
	// never cancels a leaked stream.
	done := make(chan struct{})
	go func() {
		for {
			bt.subsMu.Lock()
			n := bt.subscribers
			bt.subsMu.Unlock()
			if n == 0 {
				close(done)
				return
			}
			select {
			case <-o.lifetime.Done():
				close(done)
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}

	if err := bt.handle.Terminate(); err != nil && !isAlreadyClosed(err) {
		return nil, mapTerminateError(err)
	}
	return nil, nil
}

// ── helpers ─────────────────────────────────────────────────────────

// lookupTerminal resolves agentId+id → live browserTerminal and
// ensures the caller can see it (not closed in this Session).
func (c *Controller) lookupTerminal(agentID string, id WebTerminalID) (*browserTerminal, *gateway.RpcError) {
	o := c.owner(agentID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, closed := o.closed[id]; closed {
		return nil, gateway.RpcErr("terminal/unavailable", "Terminal was closed in this Session", map[string]any{})
	}
	bt, ok := o.terminals[id]
	if !ok {
		return nil, gateway.RpcErr("terminal/unavailable", "Terminal no longer exists in this Session", map[string]any{})
	}
	return bt, nil
}

// takeController unconditionally promotes id to the controller slot,
// stealing it from whoever held it before (dsh terminal.ts:82 —
// `this.controller = {id, follower}` runs on every new follow
// attachment with no "only if free" guard: "an older attachment
// becomes read-only"). Called once per terminal/follow attach, before
// that attachment's own snapshot is built, so its first frame already
// reports itself as the controller.
func (t *browserTerminal) takeController(id TerminalAttachmentID) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	cp := id
	t.controllerID = &cp
}

// controllerIDEqual compares two possibly-nil controller ids by value
// (not pointer identity) — used by serveFollow's poll to detect an
// actual change worth pushing a fresh state frame for.
func controllerIDEqual(a, b *TerminalAttachmentID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// acquireController promotes the supplied attachment to the
// controller slot if it is unset OR already equals this attachment.
// Returns false when another attachment currently holds the slot.
func (t *browserTerminal) acquireController(id TerminalAttachmentID) bool {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if t.controllerID == nil {
		copy := id
		t.controllerID = &copy
		return true
	}
	if *t.controllerID == id {
		return true
	}
	return false
}

// releaseController clears the slot only when id matches.
func (t *browserTerminal) releaseController(id TerminalAttachmentID) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if t.controllerID != nil && *t.controllerID == id {
		t.controllerID = nil
	}
}

// snapshotSequence returns the current sequence without incrementing.
// serveFollow uses this for the snapshot frame so multiple follow
// streams opened at different points see a sequence that matches the
// next broadcast output (see browserTerminal.sequence doc).
func (t *browserTerminal) snapshotSequence() int {
	return int(t.sequence.Load())
}

// nextSequence increments and returns the new sequence. serveFollow
// uses this for each output frame so bytes appear with strict +1
// monotonic numbering across the whole terminal lifetime.
func (t *browserTerminal) nextSequence() int {
	return int(t.sequence.Add(1))
}

// controllerNextSequence is preserved on the Controller for callers
// that need a whole-controller-monotonic stream (currently none;
// kept for tests).
func (c *Controller) controllerNextSequence() int {
	return int(c.sequence.Add(1))
}

// ── Error mapping ───────────────────────────────────────────────────

func mapSpawnError(err error) *gateway.RpcError {
	return gateway.NewRpcError("gateway/internal", "terminal spawn failed: "+err.Error())
}

func mapWriteError(err error) *gateway.RpcError {
	return gateway.NewRpcError("gateway/internal", "terminal write failed: "+err.Error())
}

func mapResizeError(err error) *gateway.RpcError {
	return gateway.NewRpcError("gateway/internal", "terminal resize failed: "+err.Error())
}

func mapTerminateError(err error) *gateway.RpcError {
	return gateway.NewRpcError("gateway/internal", "terminal terminate failed: "+err.Error())
}

func isAlreadyClosed(err error) bool {
	if err == nil {
		return true
	}
	// host/subprocess returns a plain error; we just stringify-check.
	s := err.Error()
	return strings.Contains(s, "already closed") || strings.Contains(s, "invalid handle")
}

// suppress unused-import warnings for symbols that may go away after
// refactors. (Removed by the build if unused.)
var (
	_ = context.Background
	_ = fmt.Sprintf
)
