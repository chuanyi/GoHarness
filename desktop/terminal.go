package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	controller "go-harness/host/typert/controllers/terminal-controller"
	"go-harness/tui/client"
)

type desktopShell struct {
	id        string
	info      controller.WebTerminalInfo
	env       controller.TerminalEnvironment
	view      *terminal.Terminal
	conn      *shellConn
	status    string
	busy      bool
	preparing bool
	profiles  []controller.TerminalShell
	selected  string
}

func shellID() string {
	var random [12]byte
	rand.Read(random[:])
	return "desktop-" + hex.EncodeToString(random[:])
}

func (a *desktop) ensureShell(id string) {
	if a.shells[id] != nil {
		return
	}
	state := &desktopShell{}
	a.shells[id] = state
	a.startShell(id, state)
}

func (a *desktop) hideShell() {
	a.shellComposing = false
	a.shellFocus = false
	a.shellInputFocused = false
	if state := a.shells[a.focusID]; state != nil {
		a.releaseShellView(state)
		if !state.busy && state.id != "" {
			state.status = ""
		}
	}
}

func (a *desktop) showingShell(id string) bool {
	return a.focusID == id && a.child == nil && a.inspector && a.activeInspectorTab() == inspectorShell
}

func (a *desktop) releaseShellView(state *desktopShell) {
	if state.conn != nil {
		_ = state.conn.Close()
	}
	if state.view != nil {
		_ = state.view.Close()
	}
	state.conn, state.view = nil, nil
}

// The window owns the waiters. Closing a tab removes it from shells.
func (a *desktop) prepareShell(state *desktopShell) bool {
	state.preparing = true
	state.status = tr("正在准备终端组件，首次使用可能需要下载…")
	if a.shellLoading {
		return false
	}
	a.shellLoading = true
	return true
}

func (a *desktop) finishShellLoad(err error) {
	if a.closed {
		return
	}
	a.shellLoading = false
	a.shellReady = err == nil
	// On success renderShell resumes only visible requests.
	if err != nil {
		for _, state := range a.shells {
			if state.preparing {
				state.preparing = false
				state.status = tr("终端组件加载失败，请检查网络或组件安装后重试。") + err.Error()
			}
		}
	}
}

func (a *desktop) startShell(id string, state *desktopShell) {
	if a.closed || state.busy {
		return
	}
	if !a.shellReady {
		if a.prepareShell(state) {
			go func() {
				err := terminal.Load()
				select {
				case <-a.stop:
					return
				default:
					a.win.Update(func() { a.finishShellLoad(err) })
				}
			}()
		}
		return
	}
	state.preparing = false
	state.id, state.status, state.busy = shellID(), tr("正在创建终端…"), true
	t := a.store.Transport()
	key, selected := state.id, state.selected
	go func() {
		req := map[string]any{"agentId": id, "id": key, "cols": 90, "rows": 12}
		var env controller.TerminalEnvironment
		var info controller.WebTerminalInfo
		var profiles []controller.TerminalShell
		err := t.Call("terminal/environment", req, &env)
		if err == nil {
			err = t.Call("terminal/shells", map[string]string{"agentId": id}, &profiles)
		}
		if err == nil {
			req["cols"], req["rows"] = min(90, env.MaxCols), min(12, env.MaxRows)
			if selected == "" {
				selected = defaultShell(profiles)
			}
			req["shellPath"] = selected
			err = t.Call("terminal/create", req, &info)
		}
		select {
		case <-a.stop:
			_ = t.Call("terminal/close", req, nil)
			return
		default:
		}
		a.win.Update(func() {
			if a.closed || a.shells[id] != state || state.id != key {
				go func() { _ = t.Call("terminal/close", req, nil) }()
				return
			}
			state.busy = false
			if err != nil {
				state.status = err.Error()
				state.id = ""
				return
			}
			state.info, state.env, state.status = info, env, ""
			state.profiles, state.selected = profiles, selected
			if a.showingShell(id) {
				a.attachShell(id, state)
			}
		})
	}()
}

func defaultShell(profiles []controller.TerminalShell) string {
	if runtime.GOOS == "windows" {
		for _, name := range []string{"pwsh", "powershell", "cmd"} {
			for _, profile := range profiles {
				if strings.EqualFold(profile.Name, name) {
					return profile.Path
				}
			}
		}
	}
	return ""
}

func (a *desktop) attachShell(id string, state *desktopShell) {
	key := state.id
	t := a.store.Transport()
	req := map[string]any{"agentId": id, "id": key, "attachmentId": shellID()}
	stream, err := t.Open("terminal/follow", req)
	if err != nil {
		state.status = err.Error()
		return
	}
	conn := &shellConn{t: t, stream: stream, req: req, env: state.env}
	conn.onState = func(info *controller.WebTerminalInfo, err error) {
		a.win.Update(func() {
			if a.closed || state.conn != conn {
				return
			}
			if info != nil {
				state.info = *info
				state.status = ""
				if info.State == "exited" {
					state.status = tr("进程已退出")
					if info.ExitCode != nil {
						state.status = fmt.Sprintf(tr("进程已退出 · %d"), *info.ExitCode)
					}
				} else if info.ControllerID == nil || string(*info.ControllerID) != req["attachmentId"] {
					state.status = tr("只读 · 输入由另一个终端视图控制")
				}
			}
			if err != nil {
				state.status = err.Error()
			}
		})
	}
	view, err := terminal.New(terminal.Options{
		Conn: conn, NoExitMessage: true, Scrollback: min(state.env.Scrollback*256, 512<<10),
	})
	if err != nil {
		_ = conn.Close()
		state.status = err.Error()
		return
	}
	state.view, state.conn = view, conn
	a.shellFocus = true
}

func (a *desktop) closeShell(id string, state *desktopShell, restart bool) {
	a.releaseShellView(state)
	a.shellInputFocused = false
	if state.id == "" {
		if restart {
			a.startShell(id, state)
		} else {
			delete(a.shells, id)
			a.shellInputFocused = false
		}
		return
	}
	key := state.id
	state.status, state.busy = tr("正在关闭终端…"), true
	a.call("terminal/close", map[string]string{"agentId": id, "id": key}, nil, func(err error) {
		if a.shells[id] != state || state.id != key {
			return
		}
		state.busy = false
		if err != nil {
			state.status = err.Error()
			return
		}
		state.id = ""
		if restart {
			a.startShell(id, state)
			return
		}
		delete(a.shells, id)
		if a.focusID == id {
			a.shellInputFocused = false
		}
	})
}

func (a *desktop) shutdownShells() {
	if a.store == nil {
		return
	}
	t := a.store.Transport()
	for id, state := range a.shells {
		a.releaseShellView(state)
		if state.id != "" {
			_ = t.Call("terminal/close", map[string]string{"agentId": id, "id": state.id}, nil)
		}
	}
}

func (a *desktop) renderShell(c *ui.Context, id string) {
	state := a.shells[id]
	if state == nil {
		ui.Row(c).Padding(12).Children(func() {
			if ui.PrimaryButton(c, tr("启动终端")).Clicked() {
				a.ensureShell(id)
			}
		})
		return
	}
	if state.preparing && a.shellReady && a.showingShell(id) {
		a.startShell(id, state)
	}
	if state.id != "" && !state.busy && state.view == nil && state.status == "" {
		a.attachShell(id, state)
	}
	ui.Column(c).FillWidth().Grow(1).MinHeight(0).Children(func() {
		ui.Row(c).FillWidth().Padding(3, 8).AlignItems(ui.Center).Gap(5).Children(func() {
			title := state.info.Shell.Name
			if title == "" {
				title = tr("终端")
			}
			if len(state.profiles) > 1 {
				ui.PopoverMenuButton(c, title, func(m *ui.Menu) {
					a.menuOpen = true
					for _, profile := range state.profiles {
						if m.Item(fmt.Sprintf(tr("使用 %s 重开"), profile.Name)).Disabled(state.selected == profile.Path).Chosen() {
							state.selected = profile.Path
							a.closeShell(id, state, true)
						}
					}
				}).Disabled(state.busy)
			} else {
				ui.Text(c, title).FontWeight(650).FontSize(12)
			}
			ui.Text(c, state.info.Cwd).FontSize(11).MaxLines(1).Ellipsis("…").MinWidth(0).Grow(1).Tooltip(state.info.Cwd)
			action := tr("重开")
			if state.id == "" && !state.preparing {
				action = tr("重试")
			}
			if ghost(c, action).Disabled(state.busy || state.preparing).Clicked() {
				a.closeShell(id, state, true)
			}
			if ghost(c, tr("关闭")).Label(tr("关闭终端")).Disabled(state.busy).Clicked() {
				a.closeShell(id, state, false)
			}
		})
		if state.status != "" {
			ui.Text(c, state.status).FontSize(12).Padding(2, 8).MaxLines(3).Ellipsis("…").Tooltip(state.status)
		}
		if state.view != nil {
			element := terminal.View(c.Key(state.id), state.view).Grow(1).MinHeight(0).FillWidth()
			if a.shellFocus {
				element.Focus()
				a.shellFocus = false
			}
			a.shellInputFocused = element.Focused()
			if !a.shellInputFocused {
				a.shellComposing = false
			}
			element.ObserveInput(func(ev ui.InputEvent) {
				if ev.Kind == ui.InputCompose || ev.Kind == ui.InputText {
					a.shellComposing = ev.Kind == ui.InputCompose && ev.Text != ""
				}
			})
		} else {
			a.shellInputFocused = false
		}
	})
}

// MyGo owns the view and reads the controller stream through a single
// reader. Closing a view releases the subscription without killing the PTY.
type shellConn struct {
	t          client.Transport
	stream     client.Stream
	req        map[string]any
	env        controller.TerminalEnvironment
	sizeMu     sync.Mutex
	cols, rows int
	ready      bool
	closed     atomic.Bool
	writable   atomic.Bool
	pending    []byte
	seq        int
	onState    func(*controller.WebTerminalInfo, error)
}

func (s *shellConn) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		item, ok := <-s.stream.Items()
		if !ok || item.End {
			if item.Err != nil {
				s.onState(nil, item.Err)
				return 0, item.Err
			}
			return 0, io.EOF
		}
		var f struct {
			controller.TerminalFrame
			Message string `json:"message"`
		}
		if err := json.Unmarshal(item.Value, &f); err != nil {
			return 0, err
		}
		switch f.Type {
		case "snapshot", "state":
			if f.Info != nil {
				s.writable.Store(f.Info.State == "running" && f.Info.ControllerID != nil && string(*f.Info.ControllerID) == s.req["attachmentId"])
				s.onState(f.Info, nil)
			}
			if f.Type == "snapshot" {
				s.seq = f.Sequence
				s.pending = []byte(f.Screen)
				s.sizeMu.Lock()
				s.ready = true
				cols, rows := s.cols, s.rows
				s.sizeMu.Unlock()
				if cols > 0 {
					_ = s.Resize(cols, rows)
				}
			}
		case "output":
			if f.Sequence <= s.seq {
				continue
			}
			if f.Sequence != s.seq+1 {
				err := errors.New(tr("终端输出中断，收起后重新打开可恢复"))
				s.onState(nil, err)
				return 0, err
			}
			s.seq = f.Sequence
			s.pending = []byte(f.Data)
		case "error":
			err := errors.New(f.Message)
			s.onState(nil, err)
			return 0, err
		}
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

func (s *shellConn) Write(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if !s.writable.Load() {
		return len(p), nil
	}
	// Keep a paste a single ordered write, bounded by the controller.
	if len(p) > s.env.MaxInputBytes {
		s.onState(nil, errors.New(tr("终端输入超过单次粘贴大小限制")))
		return len(p), nil
	}
	req := maps.Clone(s.req)
	req["data"] = string(p)
	if err := s.t.Call("terminal/write", req, nil); err != nil {
		s.onState(nil, err)
	}
	return len(p), nil
}

func (s *shellConn) Resize(cols, rows int) error {
	s.sizeMu.Lock()
	defer s.sizeMu.Unlock()
	if !s.ready {
		s.cols, s.rows = cols, rows
		return nil
	}
	if s.closed.Load() || !s.writable.Load() {
		return nil
	}
	req := maps.Clone(s.req)
	req["cols"], req["rows"] = min(max(cols, 2), s.env.MaxCols), min(max(rows, 1), s.env.MaxRows)
	return s.t.Call("terminal/resize", req, nil)
}

func (s *shellConn) Close() error {
	s.closed.Store(true)
	s.stream.Close()
	return nil
}
