package view

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
)

// Options configures the root view.
type Options struct {
	// ResumeID attaches to an existing session instead of creating one.
	ResumeID string
	// Continue attaches to the most recent session in Cwd (if any).
	Continue bool
	// Cwd is shown in the welcome box (new sessions are created there).
	Cwd string
}

// spinnerFrames is Claude Code's breathing asterisk (its non-macOS set:
// ✳ falls back to a color emoji font in Windows Terminal, so "*").
var spinnerFrames = []string{"·", "✢", "*", "✶", "✻", "✽", "✻", "✶", "*", "✢"}

// Root is the whole-screen component: transcript, spinner, composer and
// status line. It owns the client Store and drains its updates on the UI
// loop.
type Root struct {
	store *client.Store
	opts  Options
	app   *tui.App
	md    *mdCache
	vl    *vlist // transcript row heights (virtualized rendering)

	connection   *connectDialog
	editRevision uint64
	composer     *Composer
	scrollY      *tui.State[int]
	sticky       *tui.State[bool]
	scrollRef    *tui.Ref
	jumpRef      *tui.Ref // "Jump to bottom" bar, shown while not sticky

	// transcript scrollbar: hidden by default, ctrl+s toggles it; its
	// thumb can be dragged while shown
	showScrollbar    bool
	dragActive       bool
	dragStartY       int
	dragStartScrollY int

	ask           askState
	compSel       int
	compDismissed string
	picker        *picker
	viewChild     string // subagent session shown instead of the root
	lastEsc       time.Time
	dlg           dialogScroll
	dlgRef        *tui.Ref // the dialog body's scroll box
	showTodos     bool
	expanded      bool
	frame         int
	title         titleState
	setTitle      func(string)       // console title writer (tests swap it)
	setClipboard  func(string) error // clipboard writer (tests swap it)
	quitArmed     time.Time
	hint          string
}

// NewRoot builds the root component over a started store.
func NewRoot(store *client.Store, opts Options) *Root {
	r := &Root{
		store:     store,
		opts:      opts,
		md:        newMDCache(),
		vl:        newVList(),
		scrollY:   tui.NewState(0),
		sticky:    tui.NewState(true),
		scrollRef: tui.NewRef(),
		jumpRef:   tui.NewRef(),
		dlgRef:    tui.NewRef(),
	}
	r.composer = newComposer(r.submit, r.composerWidth)
	r.setTitle = r.writeTitle
	r.setClipboard = r.writeClipboard
	return r
}

// BindApp implements tui.AppBinder.
func (r *Root) BindApp(app *tui.App) {
	r.app = app
	r.composer.BindApp(app)
	r.scrollY.BindApp(app)
	r.sticky.BindApp(app)
}

// Start attaches the initial session. Call once before App.Run (go-tui
// only calls Init on mounted children, never on the root component).
func (r *Root) Start() {
	switch {
	case r.opts.ResumeID != "":
		if err := r.store.Attach(r.opts.ResumeID); err != nil {
			r.store.Status = "resume: " + err.Error()
		}
	case r.opts.Continue:
		r.store.ListSessions(func(err error) {
			for _, s := range r.store.Sessions {
				if err == nil && sameDir(s.Cwd, r.opts.Cwd) {
					r.attach(s.SessionID)
					return
				}
			}
			r.store.NewSession(nil)
		})
	default:
		r.store.NewSession(nil)
	}
}

func sameDir(a, b string) bool {
	return a != "" && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// conv is the conversation on screen: the attached session, or one of
// its subagents while viewing it.
func (r *Root) conv() *client.Conversation {
	if r.viewChild != "" {
		if c := r.store.Child(r.viewChild); c != nil {
			return c
		}
	}
	return r.store.Conv
}

func (r *Root) renderCtx() *renderCtx {
	return &renderCtx{md: r.md, child: r.store.Child}
}

// Watchers implements tui.WatcherProvider.
func (r *Root) Watchers() []tui.Watcher {
	return []tui.Watcher{
		tui.Watch(r.store.Updates(), r.onUpdate),
		tui.OnTimer(120*time.Millisecond, r.tick),
	}
}

func (r *Root) onUpdate(u client.Update) {
	if r.store.Handle(u) {
		r.followBottom()
		r.markDirty()
	}
}

func (r *Root) tick() {
	r.updateTitle()
	if r.running() {
		r.frame++
		r.markDirty()
	}
}

func (r *Root) markDirty() {
	if r.app != nil {
		r.app.MarkDirty()
	}
}

func (r *Root) followBottom() {
	if r.sticky.Get() && !r.dragActive {
		r.scrollY.Set(1<<31 - 1)
	}
}

func (r *Root) running() bool {
	c := r.conv()
	return c != nil && c.Running
}

// KeyMap implements tui.KeyListener: one router for every key, so
// app-level keys (Esc interrupt, Ctrl-C, …) always win over editing.
func (r *Root) KeyMap() tui.KeyMap {
	return tui.KeyMap{tui.OnStop(tui.AnyKey, r.route)}
}

func (r *Root) route(ke tui.KeyEvent) {
	r.editRevision++
	defer r.markDirty() // view fields (hint, expanded, …) are plain state
	if r.HandleKey(ke) {
		return
	}
	if r.handleCompletionKey(ke) {
		return
	}
	// Clear the hint before the composer runs: Enter submits, and a
	// command may set a fresh hint (/copy, /rename usage).
	prev := r.hint
	r.hint = ""
	if !r.composer.HandleKey(ke) {
		r.hint = prev
	}
}

// beginFrame hides the hardware cursor before go-tui flushes the frame.
// Root.Render runs on every frame ahead of the flush; without this the
// visible cursor rides along the cell writes and flashes after the last
// changed cell (the spinner glyph / timer) until AfterRender moves it back.
// GSX has no bare statements, so it rides on the transcript's scrollOffset
// attribute and returns that value.
func (r *Root) beginFrame() int {
	if r.app != nil {
		r.app.Terminal().HideCursor()
	}
	return r.scrollY.Get()
}

// AfterRender places the hardware cursor at the composer caret (native
// blink, IME candidate window at the caret).
func (r *Root) AfterRender() {
	r.md.sweep() // drop renderers of rows that left the transcript
	r.vl.sweep()
	if r.app == nil {
		return
	}
	if r.connection == nil {
		r.composer.PlaceCursor(r.app.Terminal())
	} else if r.connection.step == reviewConnection && !r.connection.busy {
		r.connection.reviewed = true
	}
}

// HandleKey handles app-level keys. Returns true when consumed.
func (r *Root) HandleKey(ke tui.KeyEvent) bool {
	if r.connection != nil {
		r.connectKey(ke)
		return true
	}
	if r.picker == nil && r.store.CurrentAsk() == nil {
		if isCtrl(ke, 'g') {
			r.openConnect()
			return true
		}
		if strings.TrimSpace(r.composer.Text()) == "/connect" && ke.Key == tui.KeyRune && (ke.Rune == ' ' || ke.Rune == '\t') {
			r.composer.Clear()
			r.connection = &connectDialog{step: rejectArgs}
			return true
		}
	}
	switch {
	case isCtrl(ke, 'c'):
		if r.composer.Text() != "" {
			r.composer.Clear()
			return true
		}
		if time.Since(r.quitArmed) < 2*time.Second {
			ke.App().Stop()
			return true
		}
		r.quitArmed = time.Now()
		r.hint = "Press Ctrl-C again to exit"
		return true
	case r.handleAskKey(ke):
		return true
	case r.picker != nil:
		// A pick may open a follow-up picker (confirmations): only close
		// the one that handled the key.
		if p := r.picker; !p.key(ke) && r.picker == p {
			r.picker = nil
		}
		return true
	case isCtrl(ke, 'd'):
		if r.composer.Text() == "" {
			ke.App().Stop()
			return true
		}
		return false
	case ke.Key == tui.KeyEscape && len(r.completions()) == 0:
		switch {
		case r.viewChild != "":
			r.viewChild = ""
		case r.running():
			r.store.Cancel()
		case r.composer.Text() == "" && time.Since(r.lastEsc) < 600*time.Millisecond:
			r.openRewind()
		}
		r.lastEsc = time.Now()
		return true // keep the composer focused
	case ke.Key == tui.KeyTab && ke.Mod&tui.ModShift != 0:
		r.cycleMode()
		return true
	case isCtrl(ke, 't'):
		r.showTodos = !r.showTodos
		return true
	case isCtrl(ke, 'o'):
		r.expanded = !r.expanded
		return true
	case isCtrl(ke, 's'):
		r.showScrollbar = !r.showScrollbar
		r.dragActive = false
		if r.showScrollbar {
			r.hint = "Scrollbar on · ctrl+s to hide"
		} else {
			r.hint = "Scrollbar off · ctrl+s to show"
		}
		return true
	case ke.Key == tui.KeyPageUp:
		r.scrollBy(-r.pageSize())
		return true
	case ke.Key == tui.KeyPageDown:
		r.scrollBy(r.pageSize())
		return true
	case ke.Key == tui.KeyEnd && ke.Mod&tui.ModCtrl != 0:
		r.jumpToBottom()
		return true
	case ke.Key == tui.KeyHome && ke.Mod&tui.ModCtrl != 0:
		r.scrollY.Set(0)
		r.sticky.Set(false)
		return true
	}
	return false
}

// isCtrl reports Ctrl+letter (normalized to {KeyRune, letter, ModCtrl} in
// both legacy and Kitty keyboard modes).
func isCtrl(ke tui.KeyEvent, r rune) bool {
	return ke.Key == tui.KeyRune && ke.Rune == r && ke.Mod&tui.ModCtrl != 0
}

// HandleMouse implements tui.MouseListener: wheel scrolling, the
// "Jump to bottom" bar, and clicking / dragging the transcript scrollbar.
func (r *Root) HandleMouse(me tui.MouseEvent) bool {
	slog.Debug("tui mouse", "button", int(me.Button), "action", int(me.Action), "x", me.X, "y", me.Y)
	if me.Button == tui.MouseLeft && me.Action == tui.MousePress && r.showJump() {
		if el := r.jumpRef.El(); el != nil {
			b := el.Rect()
			if me.Y == b.Y && me.X >= b.X && me.X < b.X+b.Width {
				r.jumpToBottom()
				return true
			}
		}
	}
	if r.handleScrollbarMouse(me) || r.dialogWheel(me) {
		return true
	}
	if me.Button == tui.MouseLeft && me.Action == tui.MouseDrag && r.hint != selectHint {
		r.hint = selectHint
		r.markDirty()
		return true
	}
	switch me.Button {
	case tui.MouseWheelUp:
		r.scrollBy(-3)
		return true
	case tui.MouseWheelDown:
		r.scrollBy(3)
		return true
	}
	return false
}

// handleScrollbarMouse drags the thumb, or jumps to the clicked track
// position. Geometry mirrors go-tui's renderVerticalScrollbar (right
// column of the content rect).
func (r *Root) handleScrollbarMouse(me tui.MouseEvent) bool {
	if me.Action == tui.MouseRelease && r.dragActive {
		r.dragActive = false
		return true
	}
	el := r.scrollRef.El()
	if el == nil || !r.showScrollbar {
		r.dragActive = false
		return false
	}
	vp := el.ContentRect()
	_, contentH := el.ContentSize()
	_, maxY := el.MaxScroll()
	if contentH <= vp.Height || maxY <= 0 || vp.Height <= 0 {
		r.dragActive = false
		return false
	}
	trackX, trackTop, trackH := vp.Right()-1, vp.Y, vp.Height
	thumbH := max(1, trackH*vp.Height/contentH)
	_, curY := el.ScrollOffset()
	curY = min(max(curY, 0), maxY)
	thumbTop := trackTop + curY*(trackH-thumbH)/maxY

	switch me.Action {
	case tui.MousePress:
		if me.Button != tui.MouseLeft || me.X != trackX || me.Y < trackTop || me.Y >= trackTop+trackH {
			return false
		}
		if me.Y >= thumbTop && me.Y < thumbTop+thumbH {
			r.dragActive = true
			r.dragStartY = me.Y
			r.dragStartScrollY = curY
		} else {
			r.setScroll((me.Y-trackTop)*maxY/max(1, trackH-1), maxY)
		}
		return true
	case tui.MouseDrag:
		if !r.dragActive || me.Button != tui.MouseLeft {
			return false
		}
		y := r.dragStartScrollY
		if span := trackH - thumbH; span > 0 {
			y += (me.Y - r.dragStartY) * maxY / span
		}
		r.setScroll(y, maxY)
		return true
	}
	return false
}

// setScroll moves to y (clamped) and re-arms stickiness at the bottom.
func (r *Root) setScroll(y, maxY int) {
	y = min(max(y, 0), maxY)
	r.scrollY.Set(y)
	r.sticky.Set(y >= maxY)
}

// jumpToBottom scrolls to the end and follows new output again.
func (r *Root) jumpToBottom() {
	r.sticky.Set(true)
	r.scrollY.Set(1<<31 - 1)
}

// showJump reports whether the "Jump to bottom" bar is visible.
func (r *Root) showJump() bool { return !r.sticky.Get() }

func (r *Root) pageSize() int {
	if r.app == nil {
		return 20
	}
	_, h := r.app.Size()
	if h > 8 {
		return h - 6
	}
	return 3
}

func (r *Root) scrollBy(delta int) {
	el := r.scrollRef.El()
	maxY := 0
	if el != nil {
		_, maxY = el.MaxScroll()
	}
	y := r.scrollY.Get()
	if y > maxY {
		y = maxY
	}
	y += delta
	if y < 0 {
		y = 0
	}
	if y > maxY {
		y = maxY
	}
	r.scrollY.Set(y)
	r.sticky.Set(y >= maxY)
}

// submit handles the composer's Enter.
func (r *Root) submit(text string) {
	text = strings.TrimSpace(text)
	r.hint = ""
	if text == "" {
		return
	}
	if strings.HasPrefix(text, "/") {
		if !r.localCommand(text) {
			r.store.Execute(text)
		}
		r.sticky.Set(true)
		r.followBottom()
		return
	}
	conv, revision := r.store.Conv, r.editRevision
	r.store.PromptWithRecovery(text, func() {
		if r.store.Conv == conv && revision == r.editRevision && r.composer.Text() == "" {
			r.composer.SetText(text)
		}
	})
	r.sticky.Set(true)
	r.followBottom()
}

// localCommand runs client-side slash commands. Returns false when the
// command belongs to the host (commands.execute).
func (r *Root) localCommand(line string) bool {
	name := strings.Fields(line)[0]
	switch name {
	case "/resume-queue":
		r.store.ResumeQueue()
		return true
	case "/retry-route", "/discard-route":
		r.store.ResolveHeld(name == "/retry-route")
		return true
	case "/exit", "/quit":
		if r.app != nil {
			r.app.Stop()
		}
		return true
	case "/clear", "/new":
		r.md = newMDCache()
		r.vl = newVList()
		r.store.NewSession(nil)
		r.jumpToBottom()
		return true
	case "/resume":
		r.openResume()
		return true
	case "/rewind":
		r.openRewind()
		return true
	case "/agents":
		r.openAgents()
		return true
	case "/connect":
		if line != "/connect" {
			r.hint = "/connect 不接受参数，请在专用输入框中填写密钥"
		} else {
			r.openConnect()
		}
		return true
	case "/model":
		r.openModels()
		return true
	case "/schedule", "/reminders":
		r.openReminders()
		return true
	case "/jobs", "/bashes":
		r.openJobs()
		return true
	case "/rename":
		if title := strings.TrimSpace(strings.TrimPrefix(line, "/rename")); title != "" {
			r.store.Rename(title)
		} else {
			r.hint = "Usage: /rename <title>"
		}
		return true
	case "/copy":
		r.copyResponse(line)
		return true
	case "/help":
		if r.store.Conv != nil {
			r.store.Conv.AddLocal(client.ItemNotice, r.helpText())
		}
		return true
	}
	return false
}

func (r *Root) helpText() string {
	var b strings.Builder
	b.WriteString("Commands\n")
	for _, c := range localCommands {
		fmt.Fprintf(&b, "  /%-12s %s\n", c.Name, c.Desc)
	}
	for _, c := range r.store.Commands {
		fmt.Fprintf(&b, "  /%-12s %s\n", c.Name, c.Description)
	}
	b.WriteString("\nShortcuts\n")
	for _, k := range [][2]string{
		{"enter", "send (queued while a turn runs)"},
		{"ctrl+j", "newline (or end the line with \\)"},
		{"esc", "interrupt the running turn"},
		{"shift+tab", "cycle mode: default -> auto-accept -> plan"},
		{"ctrl+o", "expand tool output"},
		{"ctrl+t", "show / hide todos"},
		{"up / down", "prompt history"},
		{"@", "reference a file"},
		{"pgup / pgdn", "scroll (or mouse wheel)"},
		{"shift+drag", "select text (terminal selection; option+drag on macOS)"},
		{"ctrl+s", "show / hide the scrollbar (drag it to scroll)"},
		{"ctrl+home/end", "jump to top / bottom"},
		{"ctrl+c x2", "exit"},
	} {
		fmt.Fprintf(&b, "  %-12s  %s\n", k[0], k[1])
	}
	return strings.TrimRight(b.String(), "\n")
}

// Permission presets the mode cycle moves between.
const (
	presetDefault = "workspace-write"
	presetAuto    = "danger-full-access"
)

// cycleMode is Claude Code's shift+tab: default -> auto-accept -> plan ->
// default. Modes map onto the host's permission presets and plan mode.
func (r *Root) cycleMode() {
	c := r.store.Conv
	if c == nil {
		return
	}
	switch {
	case c.Plan.Active || c.Plan.Pending:
		r.store.Execute("/plan off")
		if c.Permission.CurrentValue != presetDefault {
			r.store.Execute("/permission " + presetDefault)
		}
	case c.Permission.CurrentValue == presetAuto:
		r.store.Execute("/permission " + presetDefault)
		r.store.Execute("/plan")
	default:
		r.store.Execute("/permission " + presetAuto)
	}
}

// modeLabel describes a non-default mode for the footer.
func (r *Root) modeLabel() string {
	c := r.store.Conv
	if c == nil {
		return ""
	}
	switch {
	case c.Plan.Active:
		return "⏸ plan mode on (shift+tab to cycle)"
	case c.Plan.Pending:
		return "⏸ entering plan mode… (shift+tab to cycle)"
	case c.Permission.CurrentValue == presetAuto:
		return "⏵⏵ auto-accept on (shift+tab to cycle)"
	case c.Permission.CurrentValue == "read-only":
		return "read-only (shift+tab to cycle)"
	}
	return ""
}

// todoLinesForPanel is the live todo panel (Claude Code shows it under
// the spinner while work is in progress; ctrl+t pins it).
func (r *Root) todoLinesForPanel() []line {
	c := r.store.Conv
	if c == nil || len(c.Todos) == 0 {
		return nil
	}
	open := false
	for _, td := range c.Todos {
		open = open || td.Status != "completed"
	}
	if !r.showTodos && (!r.running() || !open) {
		return nil
	}
	return todoChecklist(c.Todos)
}

// queued is one row per queued prompt: chromeRows budgets one line each,
// so a multi-line prompt must not wrap and push the composer off-screen.
func (r *Root) queued() []string {
	if r.store.Conv == nil {
		return nil
	}
	w := max(8, r.width()-14) // px-1 + "⎿  queued: "
	out := make([]string, 0, len(r.store.Conv.Queued))
	if c := r.store.Conv; len(c.Held) > 0 {
		out = append(out, truncate(fmt.Sprintf("未发送 %d 条 · %s", len(c.Held), c.HeldPreview()), w),
			truncate("/retry-route 发至 "+c.Model.Label()+" · /discard-route 丢弃此条", w))
	}
	if c := r.store.Conv; !c.Running && c.QueueHead != "" {
		out = append(out, "暂停中 · /resume-queue 继续队列")
	}
	for _, q := range r.store.Conv.Queued {
		out = append(out, truncate(oneLine(strings.TrimSpace(q)), w))
	}
	return out
}

// runningAgents counts monitored subagents with a turn in flight.
func (r *Root) runningAgents() int {
	n := 0
	for _, child := range r.store.Children {
		if child.Running {
			n++
		}
	}
	return n
}

// ── render helpers ──────────────────────────────────────────────────────

func (r *Root) width() int {
	if r.app == nil {
		return 100
	}
	w, _ := r.app.Size()
	return w
}

// contentWidth is the transcript column width (1-cell side padding, one
// cell for the scrollbar).
func (r *Root) contentWidth() int { return inner(r.width(), 3) }

// composerWidth is the editor width beside the "❯ " prompt (the composer
// is framed by full-width rules above and below, no side borders).
func (r *Root) composerWidth() int { return inner(r.width(), 2) }

// composerRule is one full-width horizontal rule framing the composer.
func (r *Root) composerRule() string { return strings.Repeat("─", r.width()) }

func (r *Root) items() []*client.Item {
	if c := r.conv(); c != nil {
		return c.Items
	}
	return nil
}

func (r *Root) spinnerText() string {
	c := r.conv()
	if c == nil {
		return ""
	}
	glyph := spinnerFrames[r.frame%len(spinnerFrames)]
	secs := ""
	if c.TurnStarted > 0 {
		secs = elapsed(time.Now().UnixMilli()-c.TurnStarted) + " · "
	}
	tok := ""
	if c.Usage.OutputTokens > 0 {
		tok = "↓ " + tokens(c.Usage.OutputTokens) + " tokens · "
	}
	return fmt.Sprintf("%s %s… (%s%sesc to interrupt)", glyph, r.verb(), secs, tok)
}

// verb names what the turn is doing (Claude Code rotates whimsical verbs;
// we report the observable phase).
func (r *Root) verb() string {
	items := r.items()
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if hiddenItem(it) && it.Kind == client.ItemTool {
			continue
		}
		if it.Kind == client.ItemTool && it.Tool != nil && (it.Tool.Status == client.ToolRunning || it.Tool.Status == client.ToolPending) {
			return "Running " + displayToolName(it.Tool.Name)
		}
		if it.Streaming {
			if it.Kind == client.ItemThinking {
				return "Thinking"
			}
			return "Writing"
		}
	}
	return "Working"
}

// footerLeft is clipped to one row (chromeRows budgets one status line;
// a wrapped error would push the composer off-screen).
func (r *Root) footerLeft() string {
	w := r.width() - 5 - utf8.RuneCountInString(r.footerRight())
	return truncate(oneLine(strings.TrimSpace(r.footerLeftText())), max(8, w))
}

func (r *Root) footerLeftText() string {
	if r.hint != "" {
		return r.hint
	}
	if r.store.Status != "" {
		return r.store.Status
	}
	if r.viewChild != "" {
		return "viewing subagent transcript · esc to return"
	}
	selected := r.store.DefaultModel
	if c := r.store.Conv; c != nil && c.ModelOverride.Model != "" {
		selected = c.ModelOverride
	}
	if selected.Model != "" && client.LocalSetup(r.store.Transport()).NeedsConnection(selected) {
		return "尚未连接模型 · /connect 配置模型服务"
	}
	if m := r.modeLabel(); m != "" {
		return m
	}
	if r.running() {
		return "esc to interrupt · ctrl+o expand"
	}
	return "/ commands · @ files · shift+tab mode · /help shortcuts"
}

func (r *Root) footerLeftStyle() tui.Style {
	if r.store.Status != "" && r.hint == "" {
		return tui.NewStyle().Foreground(colErr)
	}
	return styleDim()
}

func (r *Root) footerRight() string {
	c := r.store.Conv
	if c == nil {
		return ""
	}
	parts := []string{}
	if n := len(r.store.Reminders); n > 0 {
		parts = append(parts, fmt.Sprintf("⏰ %d", n))
	}
	if n := r.runningAgents(); n > 0 {
		parts = append(parts, plural(n, "agent")+" running")
	}
	if n := r.runningJobs(); n > 0 {
		parts = append(parts, plural(n, "background task"))
	}
	if m := r.store.ModelLabel(); m != "" {
		parts = append(parts, m)
	}
	if w := c.Context.ContextWindow; w > 0 {
		used := c.Context.ProjectedTokens
		parts = append(parts, fmt.Sprintf("%s/%s ctx (%d%%)", tokens(used), tokens(w), used*100/w))
	}
	return truncate(strings.Join(parts, " · "), r.width()/2)
}

func (r *Root) cwdLabel() string {
	if r.store.Conv != nil && r.store.Conv.Header.Cwd != "" {
		return r.store.Conv.Header.Cwd
	}
	if r.opts.Cwd != "" {
		return r.opts.Cwd
	}
	return "."
}

func (r *Root) sessionLabel() string {
	if r.store.Conv == nil {
		return "starting…"
	}
	if r.viewChild != "" {
		for _, ref := range r.store.Conv.Children {
			if ref.ID == r.viewChild {
				return "subagent “" + ref.Label + "” of " + r.store.Conv.ID
			}
		}
	}
	return r.store.Conv.ID
}

func (r *Root) runningJobs() int {
	n := 0
	for _, j := range r.store.Jobs {
		if j.Status == "running" || j.Status == "stopping" {
			n++
		}
	}
	return n
}

// goalLine is the goal bar shown above the composer while a goal exists.
func (r *Root) goalLine() string {
	c := r.store.Conv
	if c == nil || c.Goal.Goal == nil || r.viewChild != "" {
		return ""
	}
	g := c.Goal.Goal
	out := "◎ Goal: " + truncate(oneLine(g.Objective), 60) + " · " + g.Phase
	if g.MaxGoalRounds > 0 {
		out += fmt.Sprintf(" · round %d/%d", c.Goal.RoundsStarted, g.MaxGoalRounds)
	}
	return out
}
