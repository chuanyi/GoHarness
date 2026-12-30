package view

import (
	"context"
	"strings"
	"unicode"

	tui "github.com/grindlemire/go-tui"
	"go-harness/tui/client"
)

const (
	chooseService = iota
	enterAddress
	enterKey
	enterModel
	reviewConnection
	rejectArgs
)

type connectDialog struct {
	setup                   *client.Setup
	path                    string
	reviewed                bool
	draft                   client.Connection
	step, sel, pos          int
	note                    string
	verified, replace, busy bool
	cancel                  context.CancelFunc
}

func (r *Root) openConnect() {
	setup := client.LocalSetup(r.store.Transport())
	if setup == nil {
		r.hint = "仅限本地 /connect，远程 attach 请在宿主机配置"
		return
	}
	r.connection = &connectDialog{setup: setup, path: setup.Path()}
}
func (r *Root) CloseConnection() {
	if p := r.connection; p != nil {
		if p.cancel != nil {
			p.cancel()
		}
		*p = connectDialog{}
		r.connection = nil
	}
}
func (p *connectDialog) field() *string {
	switch p.step {
	case enterKey:
		return &p.draft.Key
	case enterModel:
		return &p.draft.Model
	case enterAddress:
		return &p.draft.Address
	}
	return nil
}
func (p *connectDialog) goTo(step int) {
	p.step, p.sel, p.pos, p.note = step, 0, 0, ""
	p.reviewed = false
	if f := p.field(); f != nil {
		p.pos = len([]rune(*f))
	}
}
func (p *connectDialog) dialog(width int) dialog {
	d := dialog{Key: "connect", Title: "连接模型", Footer: "↑↓ 选择 · Enter 确认 · Esc 取消"}
	options := func(labels ...string) {
		for i, label := range labels {
			d.Choices = append(d.Choices, choice{Label: label, Cursor: p.sel == i})
		}
	}
	if p.step == rejectArgs {
		d.Prompt = "/connect 不接受参数，请按 Esc 后单独输入命令"
		d.Footer = "Esc 返回"
		return d
	}
	if p.step == chooseService {
		d.Prompt = "选择服务"
		options("DeepSeek 官方", "OpenAI 兼容服务")
		return d
	}
	v := p.setup.Destination(p.draft)
	d.Title += " · DeepSeek 官方"
	if p.draft.Compatible {
		d.Title = "连接模型 · OpenAI 兼容服务"
	}
	if f := p.field(); f != nil {
		d.Footer = "Enter 下一步 · Ctrl+U 清空 · Ctrl+B 返回 · Esc 取消"
		switch p.step {
		case enterAddress:
			d.Prompt = "API 地址 · 如 https://example.com/v1，无需 /chat/completions"
		case enterKey:
			d.Prompt = "API Key · 输入已遮蔽"
			if p.draft.Compatible {
				d.Prompt += " · Ctrl+N 免认证"
			}
			if origin := v.Origin(); origin != "" {
				d.Body = append(d.Body, dimLine(origin))
			}
		case enterModel:
			d.Prompt = "模型 ID · 可直接填写，无需获取目录"
		}
		var display []rune
		if p.step == enterKey {
			display = []rune(strings.Repeat("*", len([]rune(*f))))
		} else {
			display = []rune(*f)
		}
		// The renderer never receives secret runes, even in intermediate frames.
		start := max(0, p.pos-max(4, (width-14)/2))
		end := min(len(display), start+max(4, (width-10)/2))
		d.Typing = true
		d.Custom = string(display[start:p.pos])
		if p.pos < len(display) {
			d.Custom += "│" + string(display[p.pos:end])
		}
		if p.note != "" {
			d.Body = append(d.Body, dimLine(p.note))
		}
		return d
	}
	d.Body = []line{dimLine("API 地址  " + v.Address), dimLine("模型 ID   " + v.Model)}
	if p.draft.Anonymous {
		d.Body = append(d.Body, dimLine("免认证"))
	} else {
		d.Body = append(d.Body, dimLine("API Key   ********  ·  本地明文保存于 "+p.path))
	}
	d.Body = append(d.Body, dimLine(client.ConnectCost))
	d.Prompt = p.note
	if d.Prompt == "" {
		d.Prompt = "未验证 · 可直接保存"
	}
	if p.busy {
		d.Footer = "请稍候"
		if p.cancel != nil {
			d.Footer = "Esc 停止测试"
		}
		return d
	}
	options("测试连接", "保存并设为默认", "返回修改", "取消")
	return d
}

func (r *Root) connectKey(k tui.KeyEvent) {
	p := r.connection
	if k.Key == tui.KeyEscape || isCtrl(k, 'c') {
		if p.busy {
			if p.cancel != nil {
				p.cancel()
			}
			return
		}
		r.CloseConnection()
		return
	}
	if p.busy {
		return
	}
	if p.step == rejectArgs {
		if k.Key == tui.KeyEnter {
			r.CloseConnection()
		}
		return
	}
	if k.Key == tui.KeyPageUp || k.Key == tui.KeyPageDown {
		r.dialogScrollKey(k)
		return
	}
	if f := p.field(); f != nil {
		p.edit(k, f)
		return
	}
	count := 2
	if p.step == reviewConnection {
		count = 4
	}
	switch k.Key {
	case tui.KeyDown, tui.KeyTab:
		p.sel = (p.sel + 1) % count
	case tui.KeyUp:
		p.sel = (p.sel + count - 1) % count
	case tui.KeyEnter:
		if p.step == chooseService {
			p.draft = client.Connection{Compatible: p.sel == 1}
			if p.draft.Compatible {
				p.goTo(enterAddress)
			} else {
				p.goTo(enterKey)
			}
			return
		}
		// A paste burst cannot consent to a request before the target was shown.
		if !p.reviewed {
			return
		}
		switch p.sel {
		case 0, 1:
			r.performConnection(p, p.sel == 1)
		case 2:
			p.verified, p.replace = false, false
			if p.draft.Compatible {
				p.goTo(enterAddress)
			} else {
				p.goTo(enterKey)
			}
		case 3:
			r.CloseConnection()
		}
	}
}
func (p *connectDialog) edit(k tui.KeyEvent, f *string) {
	if isCtrl(k, 'b') {
		switch p.step {
		case enterModel:
			p.goTo(enterKey)
		case enterKey:
			if p.draft.Compatible {
				p.goTo(enterAddress)
			} else {
				p.draft = client.Connection{}
				p.goTo(chooseService)
			}
		case enterAddress:
			p.draft = client.Connection{}
			p.goTo(chooseService)
		}
		return
	}
	if p.step == enterKey && p.draft.Compatible && isCtrl(k, 'n') {
		p.draft.Anonymous = true
		p.draft.Key = ""
		p.goTo(enterModel)
		return
	}
	if k.Key == tui.KeyEnter {
		// Never infer field boundaries from timing. A terminal can deliver
		// address, Enter and a secret together after startup or a slow frame.
		if strings.TrimSpace(*f) == "" {
			p.note = "请先填写此项"
			return
		}
		switch p.step {
		case enterAddress:
			p.goTo(enterKey)
		case enterKey:
			p.draft.Anonymous = false
			if p.draft.Compatible {
				p.goTo(enterModel)
			} else {
				p.goTo(reviewConnection)
			}
		case enterModel:
			p.goTo(reviewConnection)
		}
		return
	}
	value := []rune(*f)
	switch {
	case isCtrl(k, 'u'):
		value = nil
		p.pos = 0
	case k.Key == tui.KeyLeft:
		p.pos = max(0, p.pos-1)
	case k.Key == tui.KeyRight:
		p.pos = min(len(value), p.pos+1)
	case k.Key == tui.KeyHome:
		p.pos = 0
	case k.Key == tui.KeyEnd:
		p.pos = len(value)
	case k.Key == tui.KeyBackspace && p.pos > 0:
		value = append(value[:p.pos-1], value[p.pos:]...)
		p.pos--
	case k.Key == tui.KeyDelete && p.pos < len(value):
		value = append(value[:p.pos], value[p.pos+1:]...)
	case k.Key == tui.KeyRune && k.Mod&(tui.ModAlt|tui.ModCtrl) == 0 && unicode.IsPrint(k.Rune):
		if len(value) >= 8192 {
			p.note = "输入过长"
			return
		}
		value = append(value, 0)
		copy(value[p.pos+1:], value[p.pos:])
		value[p.pos] = k.Rune
		p.pos++
	default:
		return
	}
	*f = string(value)
	p.note = ""
}

func (r *Root) performConnection(p *connectDialog, save bool) {
	ctx, cancel := context.WithCancel(context.Background())
	p.busy = true
	p.note = "正在保存…"
	if !save {
		p.note = "正在测试…"
		p.cancel = cancel
		p.verified = false
	}
	r.store.RunConnection(ctx, p.draft, save, p.replace, func(m client.ModelRef, err error) {
		defer cancel()
		if r.connection != p {
			return
		}
		p.busy = false
		p.cancel = nil
		p.replace = err == client.ErrReplace
		p.reviewed = false
		if err != nil {
			p.note = err.Error()
			return
		}
		if !save {
			p.verified = true
			p.note = "测试成功 · 尚未保存"
			p.sel = 1
			return
		}
		r.hint = "已保存为共享默认 · 连接未验证"
		if p.verified {
			r.hint = "已保存为共享默认 · 已验证"
		}
		if c := r.store.Conv; c != nil && c.ModelOverride.Model != "" {
			r.hint = "已保存共享默认，当前会话仍使用独立模型 " + c.ModelOverride.Label()
		}
		r.CloseConnection()
	})
}

func requestHint(text string) string {
	if strings.HasPrefix(text, "请求失败") {
		return text + " · /connect 修正配置或 /model 切换，重发前请核对已执行操作"
	}
	return text
}
