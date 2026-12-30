package main

import (
	"path/filepath"
	"time"

	tui "github.com/grindlemire/go-tui"
)

// scrollDragState tracks an in-progress scrollbar thumb drag for one panel.
// Not reactive — mutated directly in HandleMouse.
type scrollDragState struct {
	active       bool
	startY       int
	startScrollY int
}

// ExplorerModal is a stateful component providing a two-panel file explorer
// rendered inside a <modal> overlay. It manages its own file tree, preview
// content, scroll positions, and scrollbar drag state.
//
// Mounted via @NewExplorerModal(show, rootPath, insertPathBus) in chat.gsx so
// that the framework's walkComponents discovers its KeyMap, HandleMouse, and
// Watchers. BindApp and Init are implemented manually (the struct definition
// lives in explorer.go, not explorer.gsx, so the generator cannot auto-generate
// these methods).
type ExplorerModal struct {
	// Props (from constructor; survive mount caching since UpdateProps is not
	// implemented, so the factory is only called once).
	show         *tui.State[bool]
	rootPath     string
	insertPathBus *tui.Events[string]

	// Tree state.
	root      *FileNode
	flatNodes *tui.State[[]VisibleNode]
	cursor    *tui.State[int]

	// Tree panel scroll.
	treeScrollY   *tui.State[int]
	treeScrollRef *tui.Ref
	treeDrag      scrollDragState
	nodeRefs      *tui.RefMap[int]

	// Preview panel state.
	previewPath    *tui.State[string]
	previewContent *tui.State[string]
	previewScrollY *tui.State[int]
	previewScrollRef *tui.Ref
	previewDrag    scrollDragState

	app *tui.App
}

// NewExplorerModal constructs an ExplorerModal. The file tree is loaded lazily
// in Init() so that UpdateProps (if ever called) does not reset tree state.
func NewExplorerModal(show *tui.State[bool], rootPath string, insertPathBus *tui.Events[string]) *ExplorerModal {
	return &ExplorerModal{
		show:             show,
		rootPath:         rootPath,
		insertPathBus:    insertPathBus,
		flatNodes:        tui.NewState([]VisibleNode{}),
		cursor:           tui.NewState(0),
		treeScrollY:      tui.NewState(0),
		treeScrollRef:    tui.NewRef(),
		nodeRefs:         tui.NewRefMap[int](),
		previewPath:      tui.NewState(""),
		previewContent:   tui.NewState("*Select a file to preview.*"),
		previewScrollY:   tui.NewState(0),
		previewScrollRef: tui.NewRef(),
	}
}

// ── Initializer ───────────────────────────────────────────────────────────────

// Init loads the root directory tree when the component is first mounted.
// The framework calls Init exactly once, before the first Render.
func (e *ExplorerModal) Init() func() {
	e.root = &FileNode{
		Name:     filepath.Base(e.rootPath),
		FullPath: e.rootPath,
		IsDir:    true,
		Expanded: true,
	}
	_ = LoadChildren(e.root)
	e.flatNodes.Set(Flatten(e.root))
	return nil
}

// ── AppBinder (manual — struct not in .gsx so generator skips auto-gen) ──────

func (e *ExplorerModal) BindApp(app *tui.App) {
	e.app = app
	e.show.BindApp(app)
	e.flatNodes.BindApp(app)
	e.cursor.BindApp(app)
	e.treeScrollY.BindApp(app)
	e.previewPath.BindApp(app)
	e.previewContent.BindApp(app)
	e.previewScrollY.BindApp(app)
	if e.insertPathBus != nil {
		e.insertPathBus.BindApp(app)
	}
}

// ── WatcherProvider ───────────────────────────────────────────────────────────

func (e *ExplorerModal) Watchers() []tui.Watcher {
	return []tui.Watcher{
		tui.OnTimer(2*time.Second, e.pollFS),
	}
}

func (e *ExplorerModal) pollFS() {
	if e.root == nil || !e.show.Get() {
		return
	}
	prev := len(e.flatNodes.Get())
	RefreshAll(e.root)
	next := Flatten(e.root)
	if len(next) != prev {
		e.flatNodes.Set(next)
		if c := e.cursor.Get(); c >= len(next) && len(next) > 0 {
			e.cursor.Set(len(next) - 1)
		}
	}
}

// ── KeyListener ───────────────────────────────────────────────────────────────

// KeyMap returns preemptive key bindings that fire before the modal's AnyKey
// catch-all trap. When the modal is closed we return nil so these bindings are
// not in the dispatch table and normal app keys continue to work.
func (e *ExplorerModal) KeyMap() tui.KeyMap {
	if !e.show.Get() {
		return nil
	}
	return tui.KeyMap{
		tui.OnPreemptStop(tui.KeyEscape, func(ke tui.KeyEvent) {
			e.show.Set(false)
		}),
		tui.OnPreemptStop(tui.KeyUp, func(ke tui.KeyEvent) {
			e.moveCursor(-1)
		}),
		tui.OnPreemptStop(tui.KeyDown, func(ke tui.KeyEvent) {
			e.moveCursor(1)
		}),
		tui.OnPreemptStop(tui.KeyPageUp, func(ke tui.KeyEvent) {
			e.moveCursor(-10)
		}),
		tui.OnPreemptStop(tui.KeyPageDown, func(ke tui.KeyEvent) {
			e.moveCursor(10)
		}),
		// Right = expand directory; for files, open in preview.
		tui.OnPreemptStop(tui.KeyRight, func(ke tui.KeyEvent) {
			e.expandCurrent()
		}),
		// Left = collapse directory; for files, jump to parent.
		tui.OnPreemptStop(tui.KeyLeft, func(ke tui.KeyEvent) {
			e.collapseCurrent()
		}),
		// Space = toggle expand/collapse for dirs, or open file in preview.
		tui.OnPreemptStop(tui.Rune(' '), func(ke tui.KeyEvent) {
			e.activateCurrent()
		}),
		// 'i' = insert the selected path into the chat input.
		tui.OnPreemptStop(tui.Rune('i'), func(ke tui.KeyEvent) {
			e.insertCurrentPath()
		}),
	}
}

// ── MouseListener ─────────────────────────────────────────────────────────────

func (e *ExplorerModal) HandleMouse(me tui.MouseEvent) bool {
	if !e.show.Get() {
		return false
	}

	treeEl := e.treeScrollRef.El()
	previewEl := e.previewScrollRef.El()

	// ── Scrollbar drag: tree panel ───────────────────────────────────────────
	if treeEl != nil {
		if handled := e.handleScrollbar(me, treeEl, &e.treeDrag, e.treeScrollY); handled {
			return true
		}
	}

	// ── Scrollbar drag: preview panel ────────────────────────────────────────
	if previewEl != nil {
		if handled := e.handleScrollbar(me, previewEl, &e.previewDrag, e.previewScrollY); handled {
			return true
		}
	}

	// ── Node click in tree ───────────────────────────────────────────────────
	if me.Button == tui.MouseLeft && me.Action == tui.MousePress && treeEl != nil {
		if e.handleNodeClick(me, treeEl) {
			return true
		}
	}

	// ── Wheel scroll: route by X coordinate ─────────────────────────────────
	if treeEl != nil && previewEl != nil {
		treeR := treeEl.Rect()
		inTree := me.X >= treeR.X && me.X < treeR.X+treeR.Width
		switch me.Button {
		case tui.MouseWheelUp:
			if inTree {
				e.scrollPanel(e.treeScrollY, treeEl, -3)
			} else {
				e.scrollPanel(e.previewScrollY, previewEl, -3)
			}
			return true
		case tui.MouseWheelDown:
			if inTree {
				e.scrollPanel(e.treeScrollY, treeEl, 3)
			} else {
				e.scrollPanel(e.previewScrollY, previewEl, 3)
			}
			return true
		}
	}

	return false
}

// handleScrollbar is shared scrollbar-drag logic for both panels.
// Mirrors the drag implementation in ChatApp.HandleMouse.
func (e *ExplorerModal) handleScrollbar(
	me tui.MouseEvent,
	el *tui.Element,
	drag *scrollDragState,
	scrollY *tui.State[int],
) bool {
	_, viewH := el.ViewportSize()
	_, contentH := el.ContentSize()
	_, maxY := el.MaxScroll()

	if contentH <= viewH || maxY == 0 {
		if drag.active && me.Action == tui.MouseRelease {
			drag.active = false
		}
		return drag.active
	}

	r := el.Rect()
	trackX := r.X + r.Width - 1
	trackTop := r.Y
	trackH := viewH

	thumbH := trackH * viewH / contentH
	if thumbH < 1 {
		thumbH = 1
	}
	currentY := clampInt(scrollY.Get(), 0, maxY)
	thumbTop := trackTop + currentY*(trackH-thumbH)/maxY

	switch me.Action {
	case tui.MousePress:
		if me.Button != tui.MouseLeft || me.X != trackX {
			return false
		}
		if me.Y >= thumbTop && me.Y < thumbTop+thumbH {
			drag.active = true
			drag.startY = me.Y
			drag.startScrollY = currentY
		} else {
			scrollY.Set(clampInt((me.Y-trackTop)*maxY/trackH, 0, maxY))
		}
		return true

	case tui.MouseDrag:
		if !drag.active || me.Button != tui.MouseLeft {
			return false
		}
		dy := me.Y - drag.startY
		span := trackH - thumbH
		var newY int
		if span > 0 {
			newY = drag.startScrollY + dy*maxY/span
		} else {
			newY = drag.startScrollY
		}
		scrollY.Set(clampInt(newY, 0, maxY))
		return true

	case tui.MouseRelease:
		if drag.active {
			drag.active = false
			return true
		}
	}
	return false
}

func (e *ExplorerModal) handleNodeClick(me tui.MouseEvent, treeEl *tui.Element) bool {
	cr := treeEl.ContentRect()
	_, actualScrollY := treeEl.ScrollOffset()
	nodes := e.flatNodes.Get()

	for i := range nodes {
		nodeEl := e.nodeRefs.Get(i)
		if nodeEl == nil {
			continue
		}
		contentY := nodeEl.ContentRect().Y
		screenY := cr.Y + contentY - actualScrollY
		if screenY < cr.Y || screenY >= cr.Y+cr.Height {
			continue
		}
		if me.Y == screenY && me.X >= cr.X && me.X < cr.X+cr.Width {
			e.cursor.Set(i)
			e.activateCurrent()
			return true
		}
	}
	return false
}

func (e *ExplorerModal) scrollPanel(scrollY *tui.State[int], el *tui.Element, delta int) {
	_, maxY := el.MaxScroll()
	scrollY.Set(clampInt(scrollY.Get()+delta, 0, maxY))
}

// ── Tree navigation ───────────────────────────────────────────────────────────

func (e *ExplorerModal) moveCursor(delta int) {
	nodes := e.flatNodes.Get()
	if len(nodes) == 0 {
		return
	}
	e.cursor.Set(clampInt(e.cursor.Get()+delta, 0, len(nodes)-1))
	e.ensureCursorVisible()
}

func (e *ExplorerModal) ensureCursorVisible() {
	el := e.treeScrollRef.El()
	if el == nil {
		return
	}
	_, viewH := el.ViewportSize()
	cursor := e.cursor.Get()
	scrollY := e.treeScrollY.Get()
	if cursor < scrollY {
		e.treeScrollY.Set(cursor)
	} else if cursor >= scrollY+viewH {
		e.treeScrollY.Set(cursor - viewH + 1)
	}
}

func (e *ExplorerModal) expandCurrent() {
	nodes := e.flatNodes.Get()
	if len(nodes) == 0 {
		return
	}
	vn := nodes[e.cursor.Get()]
	if !vn.Node.IsDir {
		e.loadPreview(vn.Node.FullPath)
		return
	}
	if !vn.Node.Loaded {
		_ = LoadChildren(vn.Node)
	}
	vn.Node.Expanded = true
	e.flatNodes.Set(Flatten(e.root))
}

func (e *ExplorerModal) collapseCurrent() {
	nodes := e.flatNodes.Get()
	if len(nodes) == 0 {
		return
	}
	vn := nodes[e.cursor.Get()]
	if vn.Node.IsDir && vn.Node.Expanded {
		vn.Node.Expanded = false
		e.flatNodes.Set(Flatten(e.root))
		return
	}
	// Jump to parent dir and collapse it.
	if vn.Node.Parent != nil && vn.Node.Parent != e.root {
		newFlat := Flatten(e.root)
		for i, n := range newFlat {
			if n.Node == vn.Node.Parent {
				vn.Node.Parent.Expanded = false
				e.flatNodes.Set(Flatten(e.root))
				e.cursor.Set(i)
				e.ensureCursorVisible()
				return
			}
		}
	}
}

func (e *ExplorerModal) activateCurrent() {
	nodes := e.flatNodes.Get()
	if len(nodes) == 0 {
		return
	}
	vn := nodes[e.cursor.Get()]
	if vn.Node.IsDir {
		if vn.Node.Expanded {
			vn.Node.Expanded = false
		} else {
			if !vn.Node.Loaded {
				_ = LoadChildren(vn.Node)
			}
			vn.Node.Expanded = true
		}
		e.flatNodes.Set(Flatten(e.root))
		return
	}
	e.loadPreview(vn.Node.FullPath)
}

func (e *ExplorerModal) loadPreview(path string) {
	e.previewPath.Set(path)
	e.previewScrollY.Set(0)
	content, err := ReadFilePreview(path)
	if err != nil {
		content = "*(error reading file: " + err.Error() + ")*"
	}
	e.previewContent.Set(content)
}

func (e *ExplorerModal) insertCurrentPath() {
	nodes := e.flatNodes.Get()
	if len(nodes) == 0 || e.insertPathBus == nil {
		return
	}
	path := nodes[e.cursor.Get()].Node.FullPath
	e.insertPathBus.Emit(path)
	e.show.Set(false)
}

// ── Render helpers called from explorer.gsx ───────────────────────────────────

func (e *ExplorerModal) explorerWidth() int {
	if e.app == nil {
		return 100
	}
	w, _ := e.app.Size()
	return w
}

func (e *ExplorerModal) explorerHeight() int {
	if e.app == nil {
		return 40
	}
	_, h := e.app.Size()
	return h
}

func (e *ExplorerModal) treeWidth() int {
	w := e.explorerWidth()
	tw := w * 25 / 100
	if tw < 14 {
		tw = 14
	}
	if tw > 30 {
		tw = 30
	}
	return tw
}

func (e *ExplorerModal) previewWidth() int {
	w := e.explorerWidth()
	tw := e.treeWidth()
	pw := w - tw - 3 // 3 = border(1) + divider(1) + scrollbar(1)
	if pw < 20 {
		pw = 20
	}
	return pw
}

func (e *ExplorerModal) nodeLabel(vn VisibleNode) string {
	indent := ""
	for i := 0; i < vn.Depth; i++ {
		indent += "  "
	}
	if vn.Node.IsDir {
		if vn.Node.Expanded {
			return indent + "▾ " + vn.Node.Name + "/"
		}
		return indent + "▸ " + vn.Node.Name + "/"
	}
	return indent + "  " + vn.Node.Name
}

func (e *ExplorerModal) nodeStyle(idx int, vn VisibleNode) tui.Style {
	isCursor := idx == e.cursor.Get()
	isSelected := vn.Node.FullPath == e.previewPath.Get()
	switch {
	case isCursor:
		return tui.NewStyle().Bold().Background(tui.Blue).Foreground(tui.White)
	case isSelected:
		return tui.NewStyle().Foreground(tui.Cyan)
	case vn.Node.IsDir:
		return tui.NewStyle().Foreground(tui.Yellow)
	default:
		return tui.NewStyle()
	}
}

func (e *ExplorerModal) previewTitle() string {
	p := e.previewPath.Get()
	if p == "" {
		return "Preview"
	}
	return filepath.Base(p)
}

func (e *ExplorerModal) helpLine() string {
	return "↑↓=navigate  Space=open  ←→=collapse/expand  i=insert path  Esc=close"
}

func (e *ExplorerModal) mdTheme() tui.MarkdownTheme {
	theme := tui.DefaultMarkdownTheme()
	theme.CodeBlockBorder = tui.BorderNone
	return theme
}

// ── Utilities ─────────────────────────────────────────────────────────────────

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
