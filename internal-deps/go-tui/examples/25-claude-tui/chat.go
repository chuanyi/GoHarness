package main

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	tui "github.com/grindlemire/go-tui"
)

// ── streamToken carries one chunk from the fake LLM stream ───────────────────

type streamToken struct {
	// Regular text chunk
	msgID int
	chunk string
	done  bool

	// Tool lifecycle events (mutually exclusive with chunk/done)
	toolMsg     *ChatMessage // non-nil: insert this tool message (Running state)
	toolStatus  ToolStatus   // status to set when done
	toolSummary string
	toolResult  string
	toolDoneID  int // >0: mark this tool message as Done
}

// ── ChatApp ───────────────────────────────────────────────────────────────────

type ChatApp struct {
	// Message state
	messages    []ChatMessage
	nextID      int
	inputText   *tui.State[string]
	isStreaming  *tui.State[bool]

	// Scroll state
	scrollY      *tui.State[int]
	stickyScroll *tui.State[bool]
	scrollRef    *tui.Ref
	scroll       *ScrollController
	heightCache  *HeightCache
	lastWidth    int

	// Phase 4: render stats
	scrollActive atomic.Bool
	draining     atomic.Bool // true while self-scheduling drain loop is running

	// P0: partial HeightCache update for streaming
	streamingMsgIdx int  // index of the currently streaming message in c.messages
	heightDirty     bool // true when only the streaming message's height changed

	// Hardware cursor state
	cursorVisible bool

	// Per-tool-message element refs for accurate click detection.
	// Keyed by ChatMessage.ID; set each render, used by HandleMouse.
	toolMsgRefs map[int]*tui.Ref

	// Scrollbar drag state (main-loop only, no locking needed)
	dragActive       bool
	dragStartY       int
	dragStartScrollY int

	// Phase 5 UX
	showPill  *tui.State[bool]
	pillCount *tui.State[int]
	showModal *tui.State[bool]
	modal     *tui.Modal

	// Multi-line textarea (lazy-initialized in first Render so we know terminal width).
	textarea      *tui.TextArea
	textareaWidth int
	textareaRef   *tui.Ref

	// Streaming channel
	streamCh chan streamToken

	// App reference (set via BindApp)
	app *tui.App
}

// NewChatApp creates a ChatApp.
func NewChatApp() *ChatApp {
	c := &ChatApp{
		messages:       sampleConversation(),
		nextID:         100,
		inputText:      tui.NewState(""),
		isStreaming:    tui.NewState(false),
		scrollY:        tui.NewState(0),
		stickyScroll:   tui.NewState(true),
		scrollRef:      tui.NewRef(),
		textareaRef:    tui.NewRef(),
		scroll:         NewScrollController(false),
		heightCache:    NewHeightCache(),
		toolMsgRefs:   make(map[int]*tui.Ref),
		showPill:       tui.NewState(false),
		pillCount:      tui.NewState(0),
		showModal:      tui.NewState(false),
		streamCh: make(chan streamToken, 256),
	}
	c.modal = tui.NewModal(
		tui.WithModalOpen(c.showModal),
		tui.WithModalBackdrop("dim"),
		tui.WithModalTrapFocus(true),
		tui.WithModalCloseOnEscape(true),
	)
	return c
}

// initTextarea creates (or recreates on resize) the TextArea.
func (c *ChatApp) initTextarea(termWidth int) {
	taWidth := termWidth - 7
	if taWidth < 20 {
		taWidth = 20
	}
	if c.textarea != nil && c.textareaWidth == taWidth {
		return
	}
	savedText := ""
	if c.textarea != nil {
		savedText = c.inputText.Get()
	}
	c.textarea = tui.NewTextArea(
		tui.WithTextAreaValue(c.inputText),
		tui.WithTextAreaWidth(taWidth),
		tui.WithTextAreaAutoFocus(true),
		tui.WithTextAreaPlaceholder("Type a message... (Enter=send, Ctrl+J=newline, /help)"),
		tui.WithTextAreaOnSubmit(func(text string) {
			c.submitMessage(text)
		}),
		tui.WithTextAreaVirtualCursor(false),
	)
	c.textareaWidth = taWidth
	if c.app != nil {
		c.textarea.BindApp(c.app)
	}
	if savedText != "" {
		c.inputText.Set(savedText)
	}
}

// ── AppBinder ─────────────────────────────────────────────────────────────────

func (c *ChatApp) BindApp(app *tui.App) {
	c.app = app
	c.inputText.BindApp(app)
	c.isStreaming.BindApp(app)
	c.scrollY.BindApp(app)
	c.stickyScroll.BindApp(app)
	c.showPill.BindApp(app)
	c.pillCount.BindApp(app)
	c.showModal.BindApp(app)
	c.modal.BindApp(app)
	app.SetPostRenderHook(c.positionHardwareCursor)
}

// ── WatcherProvider ───────────────────────────────────────────────────────────

func (c *ChatApp) Watchers() []tui.Watcher {
	w := []tui.Watcher{
		tui.Watch(c.streamCh, c.onToken),
	}
	if c.textarea != nil {
		w = append(w, c.textarea.Watchers()...)
	}
	return w
}

// ── scheduleDrain / drainScrollFrame ─────────────────────────────────────────

func (c *ChatApp) scheduleDrain() {
	if c.draining.CompareAndSwap(false, true) {
		time.AfterFunc(16*time.Millisecond, func() {
			c.app.QueueUpdate(c.drainScrollFrame)
		})
	}
}

func (c *ChatApp) drainScrollFrame() {
	if !c.scroll.HasPending() {
		c.scrollActive.Store(false)
		c.draining.Store(false)
		return
	}
	el := c.scrollRef.El()
	var viewportH, maxY int
	if el != nil {
		_, viewportH = el.ViewportSize()
		_, maxY = el.MaxScroll()
	}
	if viewportH <= 0 {
		viewportH = 24
	}

	step := c.scroll.Drain(viewportH)
	if step == 0 {
		c.draining.Store(false)
		return
	}

	c.scrollActive.Store(true)

	currentY := c.scrollY.Get()
	if el != nil && currentY > maxY {
		currentY = maxY
	}
	newY := currentY + step
	if newY > maxY {
		newY = maxY
	}
	if newY < 0 {
		newY = 0
	}

	if el != nil {
		c.stickyScroll.Set(newY >= maxY)
	}
	c.scrollY.Set(newY)

	if c.scroll.HasPending() {
		time.AfterFunc(16*time.Millisecond, func() {
			c.app.QueueUpdate(c.drainScrollFrame)
		})
	} else {
		c.draining.Store(false)
	}
}

// ── onToken ───────────────────────────────────────────────────────────────────

func (c *ChatApp) onToken(tok streamToken) {
	switch {
	case tok.toolMsg != nil:
		// Insert a new tool message in running state.
		// Store the pending done-state fields in a temporary holding area
		// by appending the message and tagging it with a pending result.
		msg := *tok.toolMsg
		// Stash the eventual result fields so toolDoneID can find them.
		msg.ToolSummary = tok.toolSummary
		msg.ToolResult = tok.toolResult
		msg.ToolStatus = tok.toolStatus
		c.messages = append(c.messages, msg)
		c.lastWidth = 0

	case tok.toolDoneID > 0:
		// Mark the matching tool message as done and collapsed.
		for i := range c.messages {
			if c.messages[i].ID == tok.toolDoneID && c.messages[i].Role == RoleTool {
				c.messages[i].Done = true
				c.messages[i].Collapsed = true
				// ToolSummary/ToolResult/ToolStatus were already set at insert time
				c.lastWidth = 0
				break
			}
		}

	case tok.done:
		for i := range c.messages {
			if c.messages[i].ID == tok.msgID {
				c.messages[i].Done = true
				c.isStreaming.Set(false)
				c.lastWidth = 0
				break
			}
		}

	default:
		for i := range c.messages {
			if c.messages[i].ID == tok.msgID {
				c.messages[i].Content += tok.chunk
				c.streamingMsgIdx = i
				c.heightDirty = true
				break
			}
		}
	}

	if c.stickyScroll.Get() && !c.dragActive {
		c.scrollY.Set(1<<31 - 1)
	} else {
		c.pillCount.Set(c.pillCount.Get() + 1)
		c.showPill.Set(true)
	}
	c.app.MarkDirty()
}

// ── KeyListener ───────────────────────────────────────────────────────────────

func (c *ChatApp) KeyMap() tui.KeyMap {
	km := tui.KeyMap{
		tui.On(tui.KeyCtrlC, func(ke tui.KeyEvent) { ke.App().Stop() }),
		tui.On(tui.KeyEscape, func(ke tui.KeyEvent) {
			if !c.showModal.Get() {
				ke.App().Stop()
			}
		}),
		tui.On(tui.KeyPageUp, func(ke tui.KeyEvent) {
			c.scroll.AddDelta(-20)
			c.stickyScroll.Set(false)
			c.scheduleDrain()
		}),
		tui.On(tui.KeyPageDown, func(ke tui.KeyEvent) {
			c.scroll.AddDelta(20)
			c.scheduleDrain()
		}),
		tui.On(tui.KeyHome.Ctrl(), func(ke tui.KeyEvent) {
			c.scrollY.Set(0)
			c.stickyScroll.Set(false)
		}),
		tui.On(tui.KeyEnd.Ctrl(), func(ke tui.KeyEvent) {
			c.scrollY.Set(1<<31 - 1)
			c.stickyScroll.Set(true)
			c.showPill.Set(false)
			c.pillCount.Set(0)
		}),
		tui.On(tui.Rune('/'), func(ke tui.KeyEvent) {
			if c.inputText.Get() == "" {
				c.showModal.Set(true)
			}
		}),
	}
	if c.textarea != nil {
		km = append(km, c.textarea.KeyMap()...)
	}
	km = append(km, c.modal.KeyMap()...)
	return km
}

// ── MouseListener ─────────────────────────────────────────────────────────────

func (c *ChatApp) HandleMouse(me tui.MouseEvent) bool {
	// ── Tool header click: toggle collapse ───────────────────────────────────
	// We compute screen positions directly from el.ContentRect() + el.ScrollOffset()
	// + the height cache, rather than relying on ContainsPoint.  ContainsPoint
	// uses content-relative element rects (0-based) but doesn't subtract the
	// container's screen origin, making it unreliable for containers not at Y=0.
	if me.Button == tui.MouseLeft && me.Action == tui.MousePress {
		scrollEl := c.scrollRef.El()
		if scrollEl != nil {
			cr := scrollEl.ContentRect()
			_, actualScrollY := scrollEl.ScrollOffset()
			for i, msg := range c.messages {
				if msg.Role != RoleTool || !msg.Done {
					continue
				}
				// Use the actual layout position from the element ref rather than
				// a LineCount estimate. If the element isn't rendered (off-screen)
				// the ref returns nil and we skip it — no click on hidden rows.
				ref, ok := c.toolMsgRefs[msg.ID]
				if !ok {
					continue
				}
				toolEl := ref.El()
				if toolEl == nil {
					continue
				}
				contentY := toolEl.ContentRect().Y
				screenY := cr.Y + contentY - actualScrollY
				if screenY < cr.Y || screenY >= cr.Y+cr.Height {
					continue
				}
				if me.Y == screenY && me.X >= cr.X && me.X < cr.X+cr.Width-1 {
					c.messages[i].Collapsed = !c.messages[i].Collapsed
					c.lastWidth = 0
					c.app.MarkDirty()
					return true
				}
			}
		}
	}

	// ── Scrollbar drag ────────────────────────────────────────────────────────
	el := c.scrollRef.El()
	if el != nil {
		_, viewH := el.ViewportSize()
		_, contentH := el.ContentSize()
		_, maxY := el.MaxScroll()

		if contentH > viewH && maxY > 0 {
			r := el.Rect()
			trackX := r.X + r.Width - 1
			trackTop := r.Y
			trackH := viewH

			thumbH := trackH * viewH / contentH
			if thumbH < 1 {
				thumbH = 1
			}
			currentY := c.scrollY.Get()
			if currentY > maxY {
				currentY = maxY
			}
			thumbTop := trackTop + currentY*(trackH-thumbH)/maxY

			switch me.Action {
			case tui.MousePress:
				if me.Button == tui.MouseLeft && me.X == trackX {
					if me.Y >= thumbTop && me.Y < thumbTop+thumbH {
						c.dragActive = true
						c.dragStartY = me.Y
						c.dragStartScrollY = currentY
					} else {
						newY := (me.Y - trackTop) * maxY / trackH
						if newY < 0 {
							newY = 0
						}
						if newY > maxY {
							newY = maxY
						}
						c.scrollY.Set(newY)
						c.stickyScroll.Set(newY >= maxY)
					}
					return true
				}

			case tui.MouseDrag:
				if c.dragActive && me.Button == tui.MouseLeft {
					dy := me.Y - c.dragStartY
					span := trackH - thumbH
					var newY int
					if span > 0 {
						newY = c.dragStartScrollY + dy*maxY/span
					} else {
						newY = c.dragStartScrollY
					}
					if newY < 0 {
						newY = 0
					}
					if newY > maxY {
						newY = maxY
					}
					c.scrollY.Set(newY)
					c.stickyScroll.Set(newY >= maxY)
					return true
				}

			case tui.MouseRelease:
				if c.dragActive {
					c.dragActive = false
					return true
				}
			}
		}
	}

	// ── Wheel scroll ──────────────────────────────────────────────────────────
	switch me.Button {
	case tui.MouseWheelUp:
		c.scroll.AddDelta(-3)
		c.stickyScroll.Set(false)
		c.scheduleDrain()
		return true
	case tui.MouseWheelDown:
		c.scroll.AddDelta(3)
		c.scheduleDrain()
		return true
	}
	if c.showModal.Get() {
		return c.modal.HandleMouse(me)
	}
	return false
}

// ── submitMessage ─────────────────────────────────────────────────────────────

func (c *ChatApp) submitMessage(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}

	if c.textarea != nil {
		c.textarea.Clear()
	} else {
		c.inputText.Set("")
	}

	if strings.HasPrefix(text, "/") {
		c.handleSlashCommand(text)
		return
	}

	c.nextID++
	c.messages = append(c.messages, ChatMessage{
		ID:      c.nextID,
		Role:    RoleUser,
		Content: text,
		Done:    true,
	})
	c.lastWidth = 0

	c.nextID++
	assistantID := c.nextID

	// Every other user message gets a tool call injected mid-stream.
	toolID := 0
	if assistantID%2 == 0 {
		c.nextID++
		toolID = c.nextID
	}

	c.messages = append(c.messages, ChatMessage{
		ID:      assistantID,
		Role:    RoleAssistant,
		Content: "",
		Done:    false,
	})
	c.isStreaming.Set(true)
	c.scrollY.Set(1<<31 - 1)
	c.stickyScroll.Set(true)
	c.showPill.Set(false)
	c.pillCount.Set(0)

	go simulateStream(c.streamCh, assistantID, toolID, text)
}

func (c *ChatApp) handleSlashCommand(cmd string) {
	switch strings.TrimSpace(cmd) {
	case "/clear":
		c.messages = nil
		c.toolMsgRefs = make(map[int]*tui.Ref)
		c.lastWidth = 0
		c.scrollY.Set(0)
		c.showPill.Set(false)
		c.pillCount.Set(0)
	case "/help":
		c.showModal.Set(true)
	default:
		c.nextID++
		c.messages = append(c.messages, ChatMessage{
			ID:      c.nextID,
			Role:    RoleAssistant,
			Content: fmt.Sprintf("Unknown command: %s\nType /help for available commands.", cmd),
			Done:    true,
		})
		c.lastWidth = 0
	}
}

// ── Render ────────────────────────────────────────────────────────────────────

func (c *ChatApp) Render(app *tui.App) *tui.Element {
	w, h := app.Size()
	c.initTextarea(w)

	if w != c.lastWidth {
		c.heightCache.Update(c.messages, w-4)
		c.lastWidth = w
		c.heightDirty = false
	} else if c.heightDirty {
		c.heightCache.UpdateOne(c.streamingMsgIdx, c.messages[c.streamingMsgIdx], w-4)
		c.heightDirty = false
	}

	rawScrollY := c.scrollY.Get()
	effectiveScrollY := rawScrollY
	if total := c.heightCache.TotalHeight(); effectiveScrollY > total {
		effectiveScrollY = total
	}
	if effectiveScrollY < 0 {
		effectiveScrollY = 0
	}

	root := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithHeightPercent(100),
	)

	root.AddChild(c.renderHeader(app))

	scrollContainer := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithFlexGrow(1),
		tui.WithScrollable(tui.ScrollVertical),
		tui.WithScrollOffset(0, rawScrollY),
		tui.WithScrollbarHidden(false),
	)
	c.scrollRef.Set(scrollContainer)

	_, viewH := scrollContainer.ViewportSize()
	if viewH <= 0 {
		viewH = h - 6
	}
	start, end := c.heightCache.FindRange(effectiveScrollY, viewH)

	if topH := c.heightCache.TopOffset(start); topH > 0 {
		scrollContainer.AddChild(tui.New(tui.WithHeight(topH)))
	}
	for _, msg := range c.messages[start:end] {
		scrollContainer.AddChild(c.renderMessage(msg, w-4))
	}
	if botH := c.heightCache.BotOffset(end); botH > 0 {
		scrollContainer.AddChild(tui.New(tui.WithHeight(botH)))
	}

	root.AddChild(scrollContainer)

	if c.showPill.Get() && !c.stickyScroll.Get() {
		root.AddChild(c.renderPill())
	}

	root.AddChild(c.renderBottom(app))

	modalEl := c.modal.Render(app)
	if c.showModal.Get() {
		modalEl.AddChild(c.renderModalContent())
	}
	root.AddChild(modalEl)

	return root
}

// ── renderHeader ──────────────────────────────────────────────────────────────

func (c *ChatApp) renderHeader(app *tui.App) *tui.Element {
	w, _ := app.Size()
	header := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Row),
		tui.WithFlexShrink(0),
		tui.WithHeight(1),
		tui.WithBackground(tui.NewStyle().Background(tui.Blue)),
	)
	header.AddChild(tui.New(
		tui.WithText(" Claude Code TUI Demo"),
		tui.WithTextStyle(tui.NewStyle().Foreground(tui.White).Bold()),
		tui.WithFlexGrow(1),
	))
	streamStatus := ""
	if c.isStreaming.Get() {
		streamStatus = " [streaming]"
	}
	stickyStatus := "sticky:on"
	if !c.stickyScroll.Get() {
		stickyStatus = "sticky:off"
	}
	header.AddChild(tui.New(
		tui.WithText(fmt.Sprintf("%s %s  y:%d  w:%d ",
			streamStatus, stickyStatus, c.scrollY.Get(), w)),
		tui.WithTextStyle(tui.NewStyle().Foreground(tui.White).Dim()),
		tui.WithFlexShrink(0),
	))
	return header
}

// ── renderMessage (router) ────────────────────────────────────────────────────

func (c *ChatApp) renderMessage(msg ChatMessage, width int) *tui.Element {
	if msg.Role == RoleTool {
		return c.renderToolMessage(msg, width)
	}
	return c.renderChatMessage(msg, width)
}

// ── renderChatMessage ─────────────────────────────────────────────────────────

func (c *ChatApp) renderChatMessage(msg ChatMessage, width int) *tui.Element {
	wrapper := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithFlexShrink(0),
		tui.WithPaddingTRBL(0, 1, 1, 1),
	)
	labelStyle := tui.NewStyle().Bold().Foreground(tui.Green)
	if msg.Role == RoleUser {
		labelStyle = tui.NewStyle().Bold().Foreground(tui.Cyan)
	}
	// User messages show the streaming cursor on the label line.
	// Assistant messages show it at the end of the markdown content.
	suffix := ""
	if !msg.Done && msg.Role == RoleUser {
		suffix = " ▋"
	}
	wrapper.AddChild(tui.New(
		tui.WithText(msg.Label()+":"+suffix),
		tui.WithTextStyle(labelStyle),
		tui.WithFlexShrink(0),
	))

	if msg.Role == RoleAssistant {
		source := msg.Content
		if !msg.Done {
			source += " ▋"
		}
		// Subtract wrapper side padding (1+1) and content left indent (2).
		mdWidth := width - 4
		if mdWidth < 20 {
			mdWidth = 20
		}
		mdOpts := []tui.MarkdownOption{
			tui.WithMarkdownSource(source),
			tui.WithMarkdownWidth(mdWidth),
		}
		if !msg.Done {
			// Rate-limit re-parses to ~20/s while streaming to avoid parsing
			// the full growing content on every token arrival.
			mdOpts = append(mdOpts, tui.WithMarkdownParseInterval(50*time.Millisecond))
		}
		mdEl := c.app.Mount(c, msg.ID, func() tui.Component {
			return tui.NewMarkdown(mdOpts...)
		})
		mdEl.Apply(tui.WithFlexShrink(0), tui.WithPaddingTRBL(0, 0, 0, 2))
		wrapper.AddChild(mdEl)
	} else {
		wrapper.AddChild(tui.New(
			tui.WithText(msg.Content),
			tui.WithTextStyle(tui.NewStyle().Foreground(tui.White)),
			tui.WithFlexShrink(0),
			tui.WithPaddingTRBL(0, 0, 0, 2),
		))
	}
	return wrapper
}

// ── renderToolMessage ─────────────────────────────────────────────────────────

func (c *ChatApp) renderToolMessage(msg ChatMessage, _ int) *tui.Element {
	wrapper := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithFlexShrink(0),
		tui.WithPaddingTRBL(0, 1, 1, 2),
	)

	// Status icon + style
	var icon string
	var hdrStyle tui.Style
	switch {
	case !msg.Done:
		icon = "⟳"
		hdrStyle = tui.NewStyle().Foreground(tui.Yellow).Bold()
	case msg.ToolStatus == ToolSuccess:
		icon = "✓"
		hdrStyle = tui.NewStyle().Foreground(tui.Green).Bold()
	default: // ToolError
		icon = "✗"
		hdrStyle = tui.NewStyle().Foreground(tui.Red).Bold()
	}

	// Collapse hint shown only on completed messages
	hint := ""
	if msg.Done {
		if msg.Collapsed {
			hint = " [+]"
		} else {
			hint = " [-]"
		}
	}

	headerText := fmt.Sprintf("%s  %s%s%s", icon, msg.ToolName, msg.ToolInput, hint)

	headerEl := tui.New(
		tui.WithText(headerText),
		tui.WithTextStyle(hdrStyle),
		tui.WithFlexShrink(0),
	)
	wrapper.AddChild(headerEl)

	// Body: summary (collapsed) or full result (expanded)
	if msg.Done {
		var bodyText string
		var bodyStyle tui.Style
		if msg.Collapsed {
			bodyText = "   " + msg.ToolSummary
			bodyStyle = tui.NewStyle().Foreground(tui.BrightBlack).Dim()
		} else {
			bodyText = msg.ToolResult
			bodyStyle = tui.NewStyle().Foreground(tui.BrightBlack)
		}
		wrapper.AddChild(tui.New(
			tui.WithText(bodyText),
			tui.WithTextStyle(bodyStyle),
			tui.WithFlexShrink(0),
			tui.WithPaddingTRBL(0, 0, 0, 2),
		))
	}

	// Store the wrapper element in a per-message ref so HandleMouse can read
	// its actual layout position instead of relying on LineCount estimates.
	if _, exists := c.toolMsgRefs[msg.ID]; !exists {
		c.toolMsgRefs[msg.ID] = tui.NewRef()
	}
	c.toolMsgRefs[msg.ID].Set(wrapper)

	return wrapper
}

// ── renderPill ────────────────────────────────────────────────────────────────

func (c *ChatApp) renderPill() *tui.Element {
	n := c.pillCount.Get()
	plural := "s"
	if n == 1 {
		plural = ""
	}
	pill := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Row),
		tui.WithFlexShrink(0),
		tui.WithHeight(1),
		tui.WithJustify(tui.JustifyCenter),
		tui.WithBackground(tui.NewStyle().Background(tui.Blue)),
	)
	pill.AddChild(tui.New(
		tui.WithText(fmt.Sprintf("  ↓ %d new message%s — Ctrl+End to scroll down  ", n, plural)),
		tui.WithTextStyle(tui.NewStyle().Foreground(tui.White).Bold()),
	))
	return pill
}

// ── renderBottom ──────────────────────────────────────────────────────────────

func (c *ChatApp) renderBottom(app *tui.App) *tui.Element {
	bottom := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithFlexShrink(0),
		tui.WithBorder(tui.BorderSingle),
		tui.WithBorderStyle(tui.NewStyle().Foreground(tui.BrightBlack)),
	)
	inputRow := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Row),
		tui.WithFlexShrink(0),
		tui.WithAlign(tui.AlignStart),
		tui.WithPaddingTRBL(0, 1, 0, 1),
	)
	inputRow.AddChild(tui.New(
		tui.WithText("> "),
		tui.WithTextStyle(tui.NewStyle().Foreground(tui.Green).Bold()),
		tui.WithFlexShrink(0),
	))
	if c.textarea != nil {
		taEl := c.textarea.Render(app)
		c.textareaRef.Set(taEl)
		inputRow.AddChild(taEl)
	}
	bottom.AddChild(inputRow)
	bottom.AddChild(tui.New(
		tui.WithText("PgUp/PgDn scroll  Ctrl+Home/End  Ctrl+J=newline  Shift+drag=select text  /help  Ctrl+C quit"),
		tui.WithTextStyle(tui.NewStyle().Dim()),
		tui.WithFlexShrink(0),
		tui.WithHeight(1),
		tui.WithPaddingTRBL(0, 1, 0, 1),
	))
	return bottom
}

// positionHardwareCursor is called after every render to place the terminal's
// hardware cursor at the textarea's current insertion point.
// This gives native OS cursor blinking and correct IME candidate-window placement.
func (c *ChatApp) positionHardwareCursor() {
	term := c.app.Terminal()
	focused := c.textarea != nil && c.textarea.IsFocused()
	if !focused {
		if c.cursorVisible {
			term.HideCursor()
			c.cursorVisible = false
		}
		return
	}
	el := c.textareaRef.El()
	if el == nil {
		return
	}
	cr := el.ContentRect()
	row, displayCol := c.textarea.CursorDisplayPos()
	term.SetCursor(cr.X+displayCol, cr.Y+row)
	if !c.cursorVisible {
		// Show once — the terminal owns the blink animation from here.
		// SetCursor alone repositions without resetting the blink phase.
		term.ShowCursor()
		c.cursorVisible = true
	}
}

// ── renderModalContent ────────────────────────────────────────────────────────

func (c *ChatApp) renderModalContent() *tui.Element {
	box := tui.New(
		tui.WithDisplay(tui.DisplayFlex),
		tui.WithDirection(tui.Column),
		tui.WithWidth(62),
		tui.WithBorder(tui.BorderRounded),
		tui.WithBorderTitle("Commands"),
		tui.WithBorderStyle(tui.NewStyle().Foreground(tui.Cyan)),
		tui.WithBackground(tui.NewStyle().Background(tui.Black)),
		tui.WithPadding(1),
	)
	entries := []struct {
		text  string
		style tui.Style
	}{
		{"/help      — show this dialog", tui.NewStyle().Foreground(tui.Yellow).Bold()},
		{"/clear     — clear conversation", tui.NewStyle().Foreground(tui.Yellow).Bold()},
		{"", tui.NewStyle()},
		{"Enter      — send message", tui.NewStyle().Foreground(tui.White)},
		{"Ctrl+J     — insert newline", tui.NewStyle().Foreground(tui.White)},
		{"Esc        — close dialog / quit", tui.NewStyle().Foreground(tui.White)},
		{"Ctrl+C     — quit", tui.NewStyle().Foreground(tui.White)},
		{"PgUp/PgDn  — scroll", tui.NewStyle().Foreground(tui.White)},
		{"Ctrl+End   — scroll to bottom", tui.NewStyle().Foreground(tui.White)},
		{"", tui.NewStyle()},
		{"Click tool header — expand/collapse result", tui.NewStyle().Foreground(tui.White)},
		{"Drag scrollbar    — scroll to position", tui.NewStyle().Foreground(tui.White)},
	}
	for _, e := range entries {
		if e.text == "" {
			box.AddChild(tui.New(tui.WithHeight(1)))
			continue
		}
		box.AddChild(tui.New(
			tui.WithText(e.text),
			tui.WithTextStyle(e.style),
			tui.WithFlexShrink(0),
		))
	}
	return box
}

// ── Compile-time interface checks ─────────────────────────────────────────────

var (
	_ tui.Component       = (*ChatApp)(nil)
	_ tui.AppBinder       = (*ChatApp)(nil)
	_ tui.KeyListener     = (*ChatApp)(nil)
	_ tui.MouseListener   = (*ChatApp)(nil)
	_ tui.WatcherProvider = (*ChatApp)(nil)
)
