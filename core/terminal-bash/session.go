package terminalbash

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go-harness/core/terminal"
	"go-harness/host/subprocess"
)

// LocalPtySession is the bash/pwsh PTY session wrapper (dsh
// terminal-bash/src/session.ts LocalPtySession).
//
// It implements core/terminal.TerminalBackendSession — one per
// published session in the registry. The session owns:
//   - the underlying subprocess.TerminalHandle (PTY I/O primitive)
//   - a streaming Sanitizer (CSI/OSC/BEL strip + prompt-marker
//     detection)
//   - a BoundedBuffer scrollback
//   - one LocalSendOperation at a time (SEND_ACTIVE fence)
//   - lifecycle state (running → exited → closing → closed)
type LocalPtySession struct {
	cfg      Resolved
	handle   subprocess.TerminalHandle
	sanitize *Sanitizer
	scroll   *BoundedBuffer

	mu       sync.Mutex
	motd     string
	closing  bool
	closed   bool
	closedCh chan struct{}
	closeErr error

	// Status snapshot updated when child exits.
	statusMu sync.RWMutex
	status   terminal.TerminalSessionStatus

	// Active send operation (only one at a time).
	activeMu sync.Mutex
	active   *LocalSendOperation
}

// NewLocalPtySession constructs a session from a freshly spawned
// PTY handle. motd is empty until Initialize reads the first batch
// of output. The returned session is ready for the registry to
// publish.
func NewLocalPtySession(cfg Resolved, handle subprocess.TerminalHandle) *LocalPtySession {
	s := &LocalPtySession{
		cfg:      cfg,
		handle:   handle,
		sanitize: NewSanitizer(),
		scroll:   NewBoundedBuffer(cfg.ScrollbackMaxBytes, cfg.ScrollbackLines),
		status:   terminal.RunningStatus(),
		closedCh: make(chan struct{}),
	}
	go s.pump()
	go s.waitForExit()
	return s
}

// Motd returns the initial bounded output captured before publication.
func (s *LocalPtySession) Motd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.motd
}

// PID returns the top-level pid of the underlying PTY process.
func (s *LocalPtySession) PID() *int {
	pid := s.handle.PID()
	return &pid
}

// Status returns the current top-level process status.
func (s *LocalPtySession) Status() terminal.TerminalSessionStatus {
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()
	return s.status
}

// StartSend begins one interactive send. dsh parity: throws when
// another send is in flight (SEND_ACTIVE) or when the session has
// exited or is closing.
func (s *LocalPtySession) StartSend(req terminal.TerminalSendRequest) terminal.TerminalSendOperation {
	s.mu.Lock()
	if s.closed || s.closing {
		s.mu.Unlock()
		return newFailedSendOp(fmt.Errorf("terminal-bash: session is closing"))
	}
	if s.Status().Kind != "running" {
		s.mu.Unlock()
		return newFailedSendOp(fmt.Errorf("terminal-bash: session has exited"))
	}
	s.mu.Unlock()

	s.activeMu.Lock()
	if s.active != nil {
		s.activeMu.Unlock()
		return newFailedSendOp(terminal.NewTerminalErrorf(terminal.ErrCodeSendActive,
			"PTY session already has an active send"))
	}
	op := newLocalSendOp(s, req)
	s.active = op
	s.activeMu.Unlock()

	go op.run()
	go op.startDeadline()
	return op
}

// Read returns one bounded scrollback page (dsh session.ts:429-452).
// offset is newest-relative (0 = most recent line).
func (s *LocalPtySession) Read(req terminal.TerminalReadRequest) terminal.TerminalReadResult {
	if req.Offset < 0 {
		return terminal.TerminalReadResult{}
	}
	count := req.Count
	if count <= 0 {
		count = 500
	}
	text, _ := s.scroll.Snapshot()
	lines := splitLines(text)
	totalLines := 0
	if text != "" {
		totalLines = len(lines)
	}
	if req.Offset >= totalLines {
		return terminal.TerminalReadResult{
			Text:       "",
			TotalLines: totalLines,
			LineBegin:  req.Offset,
			LineEnd:    req.Offset,
			Truncated:  s.scroll.Truncated(),
		}
	}
	end := totalLines - req.Offset
	start := end - count
	if start < 0 {
		start = 0
	}
	page := stringsJoin(lines[start:end], "\n")
	boundedText, boundedTrunc := boundUTF8Tail(page, s.cfg.MaxReadBytes)
	returnLines := 0
	if boundedText != "" {
		returnLines = len(splitLines(boundedText))
	}
	return terminal.TerminalReadResult{
		Text:       boundedText,
		TotalLines: totalLines,
		LineBegin:  req.Offset,
		LineEnd:    req.Offset + returnLines,
		Truncated:  s.scroll.Truncated() || boundedTrunc,
	}
}

// Signal delivers an allowed signal to the foreground process group.
// dsh contract: SIGKILL on the shell is rejected; the registry
// surfaces that as a schema-level veto (handled by tool-terminal).
func (s *LocalPtySession) Signal(sig terminal.TerminalSignal) terminal.TerminalSignalResult {
	if s.handle == nil {
		return terminal.TerminalSignalResult{}
	}
	pgid, err := s.handle.SignalForeground(subprocess.TerminalSignalName(sig))
	if err != nil {
		return terminal.TerminalSignalResult{}
	}
	return terminal.TerminalSignalResult{Delivered: true, TargetPgid: pgid}
}

// Close terminates the captured owned process tree and awaits
// quiescence (dsh session.ts:464-474).
func (s *LocalPtySession) Close(reason string) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return s.closeErr
	}
	if s.closing {
		s.mu.Unlock()
		return s.closeErr
	}
	s.closing = true
	s.mu.Unlock()

	// Settle any active send as session_exit before terminating.
	s.activeMu.Lock()
	active := s.active
	s.activeMu.Unlock()
	if active != nil {
		active.settle(terminal.WaitReasonSessionExit, s.Status(), true)
	}

	if err := s.handle.Terminate(); err != nil {
		s.mu.Lock()
		s.closed = true
		s.closing = false
		s.closeErr = fmt.Errorf("terminal-bash: cleanup failed (%s): %w", reason, err)
		s.mu.Unlock()
		close(s.closedCh)
		return s.closeErr
	}

	// Wait for the underlying handle's Done channel.
	select {
	case <-s.handle.Done():
	case <-time.After(time.Duration(s.cfg.DisposeGraceMs) * time.Millisecond):
	}

	s.statusMu.Lock()
	if s.status.Kind == "running" {
		s.status = terminal.ExitedStatus(nil, "")
	}
	s.statusMu.Unlock()
	s.mu.Lock()
	s.closed = true
	s.closing = false
	s.mu.Unlock()
	close(s.closedCh)
	return nil
}

// pump reads from the underlying PTY handle, sanitizes chunks, and
// forwards them to scrollback + the active send operation's buffer.
func (s *LocalPtySession) pump() {
	reader := bufio.NewReader(s.handle.Output())
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunk := s.sanitize.Push(string(buf[:n]))
			if chunk.Text != "" {
				s.scroll.Append(chunk.Text)
			}
			s.activeMu.Lock()
			active := s.active
			s.activeMu.Unlock()
			if active != nil {
				active.append(chunk.Text, chunk.Prompt)
			}
		}
		if err != nil {
			// EOF / handle closed: flush sanitizer tail.
			tail := s.sanitize.Flush()
			if tail != "" {
				s.scroll.Append(tail)
			}
			return
		}
	}
}

// waitForExit observes the handle's done channel and updates status.
func (s *LocalPtySession) waitForExit() {
	outcome := <-s.handle.Done()
	s.statusMu.Lock()
	if outcome.ExitCode != nil {
		s.status = terminal.ExitedStatus(outcome.ExitCode, outcome.Signal)
	} else if outcome.Signal != "" {
		s.status = terminal.ExitedStatus(nil, outcome.Signal)
	} else {
		s.status = terminal.ExitedStatus(nil, "")
	}
	s.statusMu.Unlock()
	// Settle any active send.
	s.activeMu.Lock()
	active := s.active
	s.activeMu.Unlock()
	if active != nil {
		active.settle(terminal.WaitReasonSessionExit, s.Status(), true)
	}
}

// LocalSendOperation is one in-flight send (dsh session.ts:158-234).
type LocalSendOperation struct {
	parent    *LocalPtySession
	request   terminal.TerminalSendRequest
	done      chan terminal.TerminalSendResult
	cancelCh  chan struct{}
	startedAt time.Time

	mu         sync.Mutex
	finished   bool
	canceled   bool
	output     strings.Builder
	promptSeen bool
	lastAppend time.Time
}

func newLocalSendOp(parent *LocalPtySession, req terminal.TerminalSendRequest) *LocalSendOperation {
	return &LocalSendOperation{
		parent:     parent,
		request:    req,
		done:       make(chan terminal.TerminalSendResult, 1),
		cancelCh:   make(chan struct{}, 1),
		startedAt:  time.Now(),
		lastAppend: time.Now(),
	}
}

// Done returns the settlement channel.
func (o *LocalSendOperation) Done() <-chan terminal.TerminalSendResult {
	return o.done
}

// Cancel requests a SIGINT (dsh session.ts:228-233). Returns true
// while the operation is still in flight.
func (o *LocalSendOperation) Cancel() bool {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return false
	}
	o.canceled = true
	o.mu.Unlock()
	select {
	case o.cancelCh <- struct{}{}:
	default:
	}
	return true
}

// ReadOutput consumes any new output since the previous read.
func (o *LocalSendOperation) ReadOutput() terminal.TerminalSendRead {
	o.mu.Lock()
	defer o.mu.Unlock()
	text := o.output.String()
	o.output.Reset()
	return terminal.TerminalSendRead{Delta: text, Truncated: false}
}

// append forwards a sanitized chunk from the parent's pump into
// this send operation's buffer.
func (o *LocalSendOperation) append(text string, prompt bool) {
	if text == "" {
		return
	}
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.output.WriteString(text)
	if prompt {
		o.promptSeen = true
	}
	o.lastAppend = time.Now()
	o.mu.Unlock()
}

// settle publishes the terminal.SendResult on done. Idempotent.
//
// inherited marks a settlement forced by an external session-ending
// event (Close/waitForExit calling in with WaitReasonSessionExit)
// rather than this operation's own wait loop noticing something
// (cancel/deadline/idle/handle.Done — see run()). It has no bearing on
// output truncation; it previously fed straight into the result's
// Truncated field, which was wrong on its own terms (dsh's `settle`
// (session.ts:192-201) takes `inheritedTruncation` — a REAL truncation
// flag from the bounded scrollback buffer — as its third argument, a
// different value entirely).
func (o *LocalSendOperation) settle(reason terminal.TerminalWaitReason, status terminal.TerminalSessionStatus, inherited bool) {
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.finished = true
	// Capture the buffered delta BEFORE resetting — dsh's equivalent
	// (session.ts:195 `this.output.snapshot()`) reads before it
	// resolves. This function previously reset the buffer first and
	// then left `viewport` at its zero value ("") with no code path
	// that ever assigned it — terminal_send's result always reported
	// "(no new output)" regardless of what the shell actually printed.
	viewport := o.output.String()
	o.output.Reset()
	o.mu.Unlock()

	// Release the SEND_ACTIVE slot now that this operation is
	// definitively done — dsh's releaseSettledActive (session.ts:678,
	// called from every settlement path) does the same the moment its
	// operation.settled flips true. Nothing cleared s.active here
	// before this fix: StartSend's fencing (`if s.active != nil`,
	// above) refused every terminal_send after the very first one on a
	// given session, forever, since s.active was set once and never
	// reset. Clearing here (rather than lazily peeking o.done from
	// StartSend, which core/terminal/registry.go's own StartSend does
	// one level up) avoids racing the legitimate caller's own
	// `<-op.Done()` read — Go delivers a buffered channel's value to
	// exactly one receiver, so a second reader "peeking" it would
	// starve whichever one loses the race.
	if o.parent != nil {
		o.parent.activeMu.Lock()
		if o.parent.active == o {
			o.parent.active = nil
		}
		o.parent.activeMu.Unlock()
	}

	res := terminal.TerminalSendResult{
		Viewport:   viewport,
		WaitReason: reason,
		// output is an unbounded strings.Builder (no byte/line cap
		// like dsh's BoundedTextBuffer), so it never truncates on its
		// own; RenderSend's final byte-cap (boundBodyWithSuffix) is a
		// separate, already-correct truncation at render time.
		SessionStatus: status,
		Truncated:     false,
	}
	select {
	case o.done <- res:
	default:
	}
}

// run performs the actual write + readiness wait.
func (o *LocalSendOperation) run() {
	p := o.parent
	cfg := p.cfg
	input := o.request.Text
	if o.request.Submit {
		// dsh session.ts:391 — `${request.text}${request.submit ? '\r' : ''}`.
		// A real Enter key sends CR, not LF; PSReadLine (pwsh) and
		// readline (bash) both listen for '\r' to accept the current
		// line. '\n' is a WRONG submit character on both dialects, but
		// pwsh's failure mode is far more damaging: PSReadLine treats an
		// unsubmitted '\n' as an embedded newline WITHIN the current
		// multi-line edit buffer (not Enter), so the line is never
		// executed at all — it just grows a "continuation prompt" (">> ")
		// that every subsequent send() appends yet more never-executed
		// text to, forever. Found 2026-09-25 via a real session
		// transcript: terminal_send/terminal_read both faithfully
		// reported this stuck, ever-growing buffer — neither tool was
		// broken; the shell itself never advanced past the first send.
		input += "\r"
	}
	if input != "" {
		if err := p.handle.Write(input); err != nil {
			o.settle(terminal.WaitReasonTimeout, p.Status(), false)
			return
		}
	}

	// Wait for one of: cancel, prompt marker, idle silence, timeout, exit.
	idleTimer := time.NewTimer(time.Duration(cfg.IdleSilenceMs) * time.Millisecond)
	defer idleTimer.Stop()
	deadlineTimer := time.NewTimer(time.Duration(cfg.TimeoutMs) * time.Millisecond)
	defer deadlineTimer.Stop()

	for {
		select {
		case <-o.cancelCh:
			_, _ = p.handle.SignalForeground(subprocess.TerminalSignalName(terminal.SignalSIGINT))
			o.settle(terminal.WaitReasonInferredIdle, p.Status(), false)
			return
		case <-deadlineTimer.C:
			o.settle(terminal.WaitReasonTimeout, p.Status(), false)
			return
		case <-p.handle.Done():
			o.settle(terminal.WaitReasonSessionExit, p.Status(), false)
			return
		case <-idleTimer.C:
			if o.promptSeen {
				o.settle(terminal.WaitReasonStdinRead, p.Status(), false)
				return
			}
			o.settle(terminal.WaitReasonInferredIdle, p.Status(), false)
			return
		}
	}
}

// Settled reports whether this operation has published its result.
func (o *LocalSendOperation) Settled() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.finished
}

// startDeadline enforces the timeout when the underlying handle is
// idle (rare but possible).
func (o *LocalSendOperation) startDeadline() {
	<-time.After(time.Duration(o.parent.cfg.TimeoutMs) * time.Millisecond)
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	o.settle(terminal.WaitReasonTimeout, o.parent.Status(), false)
}

// newFailedSendOp returns a settled op carrying an error.
func newFailedSendOp(err error) terminal.TerminalSendOperation {
	ch := make(chan terminal.TerminalSendResult, 1)
	ch <- terminal.TerminalSendResult{}
	close(ch)
	return &failedSendOp{ch: ch, err: err}
}

type failedSendOp struct {
	ch  chan terminal.TerminalSendResult
	err error
}

func (f *failedSendOp) Done() <-chan terminal.TerminalSendResult { return f.ch }
func (f *failedSendOp) Cancel() bool                             { return false }
func (f *failedSendOp) ReadOutput() terminal.TerminalSendRead {
	return terminal.TerminalSendRead{}
}
func (f *failedSendOp) Err() error    { return f.err }
func (f *failedSendOp) Settled() bool { return true }

// --- helpers ---

// splitLines splits text into logical lines, preserving trailing
// empty lines as a sentinel "" for parity with dsh.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := []string{}
	last := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			lines = append(lines, text[last:i])
			last = i + 1
		}
	}
	if last < len(text) {
		lines = append(lines, text[last:])
	}
	return lines
}

func stringsJoin(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	out := parts[0]
	for i := 1; i < len(parts); i++ {
		out += sep + parts[i]
	}
	return out
}

// boundUTF8Tail returns the last maxBytes bytes of s as a valid UTF-8
// prefix (dsh session.ts:30-42).
func boundUTF8Tail(s string, maxBytes int) (text string, truncated bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	// Walk back from end to find a UTF-8 boundary at or below maxBytes.
	end := len(s)
	for end > 0 && len(s) > maxBytes {
		// Find rune start
		i := end - 1
		for i > 0 && (s[i]&0xC0) == 0x80 {
			i--
		}
		// Drop everything before i
		s = s[i:]
		end = len(s)
		truncated = true
		if len(s) <= maxBytes {
			break
		}
	}
	return s, truncated
}

// errSessionClosing is a sentinel returned by StartSend when the
// session is closing.
var errSessionClosing = errors.New("terminal-bash: session is closing")

// keep imports honest
var _ = errSessionClosing
var _ context.Context = context.Background()
var _ = bufio.NewReader
