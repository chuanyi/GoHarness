package main

import (
	"fmt"
	"strings"
	tui "github.com/grindlemire/go-tui"
)

// streamToken carries one chunk from the fake LLM stream.
type streamToken struct {
	msgID int
	chunk string
	done  bool

	toolMsg     *ChatMessage
	toolStatus  ToolStatus
	toolSummary string
	toolResult  string
	toolDoneID  int
}

// ── ChatApp ───────────────────────────────────────────────────────────────────
type ChatApp struct {
	// Message state
	messages    []ChatMessage
	nextID      int
	inputText   *tui.State[string]
	isStreaming *tui.State[bool]

	// Scroll state
	scrollY      *tui.State[int]
	stickyScroll *tui.State[bool]
	scrollRef    *tui.Ref
	textareaRef  *tui.Ref

	toolMsgRefs *tui.RefMap[int]

	dragActive       bool
	dragStartY       int
	dragStartScrollY int

	jumpBtnRef *tui.Ref
	showModal  *tui.State[bool]

	showExplorer  *tui.State[bool]
	insertPathBus *tui.Events[string]

	streamCh chan streamToken
	app      *tui.App
}

func NewChatApp() *ChatApp {
	c := &ChatApp{
		messages:      sampleConversation(),
		nextID:        100,
		inputText:     tui.NewState(""),
		isStreaming:   tui.NewState(false),
		scrollY:       tui.NewState(0),
		stickyScroll:  tui.NewState(true),
		scrollRef:     tui.NewRef(),
		textareaRef:   tui.NewRef(),
		toolMsgRefs:   tui.NewRefMap[int](),
		jumpBtnRef:    tui.NewRef(),
		showModal:     tui.NewState(false),
		showExplorer:  tui.NewState(false),
		insertPathBus: tui.NewEvents[string]("insert-path"),
		streamCh:      make(chan streamToken, 256),
	}
	c.insertPathBus.Subscribe(c.onInsertPath)
	return c
}

// ── WatcherProvider ───────────────────────────────────────────────────────────
func (c *ChatApp) Watchers() []tui.Watcher {
	return []tui.Watcher{
		tui.Watch(c.streamCh, c.onToken),
	}
}

// ── scrollBy ─────────────────────────────────────────────────────────────────

// scrollBy adjusts the scroll position by delta rows, clamping to valid range
// and updating stickyScroll based on whether we're at the bottom.
func (c *ChatApp) scrollBy(delta int) {
	el := c.scrollRef.El()
	var maxY int
	if el != nil {
		_, maxY = el.MaxScroll()
	}
	newY := c.scrollY.Get() + delta
	if newY < 0 {
		newY = 0
	}
	if maxY > 0 && newY > maxY {
		newY = maxY
	}
	c.scrollY.Set(newY)
	if el != nil {
		c.stickyScroll.Set(newY >= maxY)
	}
}

// ── onToken ───────────────────────────────────────────────────────────────────
func (c *ChatApp) onToken(tok streamToken) {
	switch {
	case tok.toolMsg != nil:
		msg := *tok.toolMsg
		msg.ToolSummary = tok.toolSummary
		msg.ToolResult = tok.toolResult
		msg.ToolStatus = tok.toolStatus
		c.messages = append(c.messages, msg)

	case tok.toolDoneID > 0:
		for i := range c.messages {
			if c.messages[i].ID == tok.toolDoneID && c.messages[i].Role == RoleTool {
				c.messages[i].Done = true
				c.messages[i].Collapsed = true
				break
			}
		}

	case tok.done:
		for i := range c.messages {
			if c.messages[i].ID == tok.msgID {
				c.messages[i].Done = true
				c.isStreaming.Set(false)
				break
			}
		}

	default:
		for i := range c.messages {
			if c.messages[i].ID == tok.msgID {
				c.messages[i].Content += tok.chunk
				break
			}
		}
	}

	if c.stickyScroll.Get() && !c.dragActive {
		c.scrollY.Set(1<<31 - 1)
	}
	c.app.MarkDirty()
}

// ── KeyListener ───────────────────────────────────────────────────────────────
func (c *ChatApp) KeyMap() tui.KeyMap {
	return tui.KeyMap{
		tui.On(tui.KeyCtrlC, func(ke tui.KeyEvent) { ke.App().Stop() }),
		tui.On(tui.KeyEscape, func(ke tui.KeyEvent) {
			if !c.showModal.Get() && !c.showExplorer.Get() {
				ke.App().Stop()
			}
		}),
		tui.On(tui.KeyPageUp, func(ke tui.KeyEvent) {
			c.scrollBy(-20)
		}),
		tui.On(tui.KeyPageDown, func(ke tui.KeyEvent) {
			c.scrollBy(20)
		}),
		tui.On(tui.KeyHome.Ctrl(), func(ke tui.KeyEvent) {
			c.scrollY.Set(0)
			c.stickyScroll.Set(false)
		}),
		tui.On(tui.KeyEnd.Ctrl(), func(ke tui.KeyEvent) {
			c.jumpToBottom()
		}),
		tui.On(tui.Rune('/'), func(ke tui.KeyEvent) {
			if c.inputText.Get() == "" {
				c.showModal.Set(true)
			}
		}),
		tui.On(tui.KeyCtrlE, func(ke tui.KeyEvent) {
			c.showExplorer.Set(true)
		}),
	}
}

// ── MouseListener ─────────────────────────────────────────────────────────────
func (c *ChatApp) HandleMouse(me tui.MouseEvent) bool {
	// Jump to bottom button click
	if me.Button == tui.MouseLeft && me.Action == tui.MousePress && !c.stickyScroll.Get() {
		if el := c.jumpBtnRef.El(); el != nil {
			r := el.Rect()
			if me.Y == r.Y && me.X >= r.X && me.X < r.X+r.Width {
				c.jumpToBottom()
				return true
			}
		}
	}

	// Tool header click: toggle collapse
	if me.Button == tui.MouseLeft && me.Action == tui.MousePress {
		scrollEl := c.scrollRef.El()
		if scrollEl != nil {
			cr := scrollEl.ContentRect()
			_, actualScrollY := scrollEl.ScrollOffset()
			for i, msg := range c.messages {
				if msg.Role != RoleTool || !msg.Done {
					continue
				}
				toolEl := c.toolMsgRefs.Get(msg.ID)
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
					c.app.MarkDirty()
					return true
				}
			}
		}
	}

	// Scrollbar drag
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

	// Wheel scroll — skip when explorer is open so ExplorerModal can handle it
	if !c.showExplorer.Get() {
		switch me.Button {
		case tui.MouseWheelUp:
			c.scrollBy(-3)
			return true
		case tui.MouseWheelDown:
			c.scrollBy(3)
			return true
		}
	}
	return false
}

// ── submitMessage ─────────────────────────────────────────────────────────────
func (c *ChatApp) submitMessage(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}

	if ta := tui.RefComponent[*tui.TextArea](c.textareaRef); ta != nil {
		ta.Clear()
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

	c.nextID++
	assistantID := c.nextID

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

	go simulateStream(c.streamCh, assistantID, toolID, text)
}

func (c *ChatApp) handleSlashCommand(cmd string) {
	switch strings.TrimSpace(cmd) {
	case "/clear":
		c.messages = nil
		c.toolMsgRefs = tui.NewRefMap[int]()
		c.scrollY.Set(0)
		c.stickyScroll.Set(true)
	case "/help":
		c.showModal.Set(true)
	case "/explore":
		c.showExplorer.Set(true)
	default:
		c.nextID++
		c.messages = append(c.messages, ChatMessage{
			ID:      c.nextID,
			Role:    RoleAssistant,
			Content: fmt.Sprintf("Unknown command: %s\nType /help for available commands.", cmd),
			Done:    true,
		})
	}
}

// ── Render helpers ────────────────────────────────────────────────────────────
func (c *ChatApp) headerStats() string {
	streamStatus := ""
	if c.isStreaming.Get() {
		streamStatus = " [streaming]"
	}
	stickyStatus := "sticky:on"
	if !c.stickyScroll.Get() {
		stickyStatus = "sticky:off"
	}
	w, _ := c.app.Size()
	return fmt.Sprintf("%s %s  y:%d  w:%d ", streamStatus, stickyStatus, c.scrollY.Get(), w)
}

func (c *ChatApp) toolHeaderStyle(msg ChatMessage) tui.Style {
	switch {
	case !msg.Done:
		return tui.NewStyle().Foreground(tui.Yellow).Bold()
	case msg.ToolStatus == ToolSuccess:
		return tui.NewStyle().Foreground(tui.Green).Bold()
	default:
		return tui.NewStyle().Foreground(tui.Red).Bold()
	}
}

func (c *ChatApp) toolHeaderText(msg ChatMessage) string {
	var icon string
	switch {
	case !msg.Done:
		icon = "⟳"
	case msg.ToolStatus == ToolSuccess:
		icon = "✓"
	default:
		icon = "✗"
	}
	hint := ""
	if msg.Done {
		if msg.Collapsed {
			hint = " [+]"
		} else {
			hint = " [-]"
		}
	}
	return fmt.Sprintf("%s  %s%s%s", icon, msg.ToolName, msg.ToolInput, hint)
}

func (c *ChatApp) toolBodyText(msg ChatMessage) string {
	if msg.Collapsed {
		return "   " + msg.ToolSummary
	}
	return msg.ToolResult
}

func (c *ChatApp) toolBodyStyle(msg ChatMessage) tui.Style {
	if msg.Collapsed {
		return tui.NewStyle().Foreground(tui.BrightBlack).Dim()
	}
	return tui.NewStyle().Foreground(tui.BrightBlack)
}

func (c *ChatApp) labelStyle(role Role) tui.Style {
	if role == RoleUser {
		return tui.NewStyle().Bold().Foreground(tui.Cyan)
	}
	return tui.NewStyle().Bold().Foreground(tui.Green)
}

func (c *ChatApp) labelText(msg ChatMessage) string {
	suffix := ""
	if !msg.Done && msg.Role == RoleUser {
		suffix = " ▋"
	}
	return msg.Label() + ":" + suffix
}

func (c *ChatApp) mdSource(msg ChatMessage) string {
	if !msg.Done {
		return msg.Content + " ▋"
	}
	return msg.Content
}

func (c *ChatApp) mdWidth() int {
	w, _ := c.app.Size()
	w -= 8
	if w < 20 {
		w = 20
	}
	return w
}

func (c *ChatApp) taWidth() int {
	w, _ := c.app.Size()
	w -= 5
	if w < 20 {
		w = 20
	}
	return w
}

func (c *ChatApp) jumpBtnHeight() int {
	if !c.stickyScroll.Get() {
		return 1
	}
	return 0
}

func (c *ChatApp) jumpToBottom() {
	c.scrollY.Set(1<<31 - 1)
	c.stickyScroll.Set(true)
}

func (c *ChatApp) mdTheme() tui.MarkdownTheme {
	theme := tui.DefaultMarkdownTheme()
	theme.CodeBlockBorder = tui.BorderNone
	return theme
}

func (c *ChatApp) onInsertPath(path string) {
	if ta := tui.RefComponent[*tui.TextArea](c.textareaRef); ta != nil {
		current := ta.Text()
		if current != "" && !strings.HasSuffix(current, " ") {
			current += " "
		}
		ta.SetText(current + path)
	} else {
		current := c.inputText.Get()
		if current != "" && !strings.HasSuffix(current, " ") {
			current += " "
		}
		c.inputText.Set(current + path)
	}
	if c.app != nil {
		c.app.MarkDirty()
	}
}

// ── Render ────────────────────────────────────────────────────────────────────
templ (c *ChatApp) Render() {
	<div class="flex-col h-full">
		<div class="flex h-1 shrink-0 bg-blue">
			<span class="font-bold text-white grow">{" Claude Code TUI Demo (GSX)"}</span>
			<span class="font-dim text-white shrink-0">{c.headerStats()}</span>
		</div>
		<div
			ref={c.scrollRef}
			class="flex-col overflow-y-scroll grow"
			scrollOffset={0, c.scrollY.Get()}
		>
			for _, msg := range c.messages {
				if msg.Role == RoleTool {
					<div ref={c.toolMsgRefs} key={msg.ID} class="flex-col shrink-0 pr-1 pb-1 pl-2">
						<span textStyle={c.toolHeaderStyle(msg)} class="shrink-0">{c.toolHeaderText(msg)}</span>
						if msg.Done {
							<span textStyle={c.toolBodyStyle(msg)} class="shrink-0 pl-2">{c.toolBodyText(msg)}</span>
						}
					</div>
				} else {
					<div class="flex-col shrink-0 px-1 pb-1">
						<span textStyle={c.labelStyle(msg.Role)} class="shrink-0">{c.labelText(msg)}</span>
						if msg.Role == RoleAssistant {
							<div class="shrink-0 pl-2">
								<markdown source={c.mdSource(msg)} width={c.mdWidth()} theme={c.mdTheme()} />
							</div>
						} else {
							<span class="text-white shrink-0 pl-2">{msg.Content}</span>
						}
					</div>
				}
			}
		</div>
		<div class="flex justify-center shrink-0" height={c.jumpBtnHeight()}>
			<span ref={c.jumpBtnRef} class="bg-[#555555] text-white">{" Jump to bottom (ctrl+End) ↓ "}</span>
		</div>
		<div class="flex-col shrink-0">
			<hr />
			<div class="flex shrink-0 items-start px-1">
				<span class="text-green font-bold shrink-0">{"> "}</span>
				<textarea
					ref={c.textareaRef}
					value={c.inputText}
					width={c.taWidth()}
					autoFocus={true}
					placeholder="Type a message... (Enter=send, Ctrl+J=newline, /help)"
					onSubmit={c.submitMessage}
				/>
			</div>
			<hr />
			<span class="font-dim shrink-0 h-1 px-1">PgUp/PgDn scroll Ctrl+Home/End Ctrl+E=explorer /help Ctrl+C quit</span>
		</div>
		<modal open={c.showModal} backdrop="dim" trapFocus={true} closeOnEscape={true}>
			<div class="flex-col w-62 border-rounded border-cyan bg-black p-1" borderTitle="Commands">
				<span class="text-yellow font-bold shrink-0">/help — show this dialog</span>
				<span class="text-yellow font-bold shrink-0">/clear — clear conversation</span>
				<span class="text-yellow font-bold shrink-0">/explore — open file explorer</span>
				<div class="h-1" />
				<span class="text-white shrink-0">Enter — send message</span>
				<span class="text-white shrink-0">Ctrl+J — insert newline</span>
				<span class="text-white shrink-0">Ctrl+E — open file explorer</span>
				<span class="text-white shrink-0">Esc — close dialog / quit</span>
				<span class="text-white shrink-0">Ctrl+C — quit</span>
				<span class="text-white shrink-0">PgUp/PgDn — scroll</span>
				<span class="text-white shrink-0">Ctrl+End — scroll to bottom</span>
				<div class="h-1" />
				<span class="text-white shrink-0">Click tool header — expand/collapse result</span>
				<span class="text-white shrink-0">Drag scrollbar — scroll to position</span>
			</div>
		</modal>
		@NewExplorerModal(c.showExplorer, ".", c.insertPathBus)
	</div>
}
