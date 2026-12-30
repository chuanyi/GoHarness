package main

import (
	"context"
	"fmt"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

type connectionPanel struct {
	open, busy, verified, replace bool
	draft, previous               client.Connection
	generation                    int
	note                          string
	cancel                        context.CancelFunc
}

func (a *desktop) refreshConnection() {
	var cat struct{ Default client.ModelRef }
	a.call("session.modelCatalog", struct{}{}, &cat, func(err error) {
		if err == nil {
			a.showConnect = client.LocalSetup(a.store.Transport()).NeedsConnection(cat.Default)
		}
	})
}
func (a *desktop) openConnection() {
	if client.LocalSetup(a.store.Transport()) == nil {
		a.status = tr("连接模型需要本地凭证服务")
		return
	}
	a.connection = &connectionPanel{open: true}
}
func (a *desktop) renderConnection(c *ui.Context) {
	p := a.connection
	setup := client.LocalSetup(a.store.Transport())
	w, _ := c.Size()
	ui.Modal(c, &p.open, func() {
		ui.Column(c).Width(min(490, w-68)).Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
				ui.Text(c, tr("连接模型")).FontSize(22).Bold()
				ui.Spacer(c)
				if ghost(c, tr("高级设置")).Disabled(p.busy).Clicked() {
					p.open = false
					a.openSystemSettings()
				}
			})
			d := &p.draft
			before := p.previous
			ui.Row(c).Gap(6).Children(func() {
				for i, label := range []string{tr("DeepSeek 官方"), tr("OpenAI 兼容服务")} {
					if ui.Button(c, label).Selected(d.Compatible == (i == 1)).Disabled(p.busy).Clicked() && d.Compatible != (i == 1) {
						*d = client.Connection{Compatible: i == 1}
						p.generation++
					}
				}
			})
			if d.Compatible {
				ui.Text(c, tr("API 地址")).FontSize(13).Bold()
				ui.TextInput(c.Key("address"), &d.Address).Label(tr("API 地址")).Placeholder("https://example.com/v1").FillWidth().AutoFocus().Disabled(p.busy)
				small(c, tr("填写服务基址（含所需版本），无需填写 /chat/completions"))
				ui.Checkbox(c, &d.Anonymous, tr("免认证服务")).Disabled(p.busy)
				if d.Anonymous {
					if d.Key != "" {
						p.generation++
					}
					d.Key = ""
				}
			}
			if !d.Anonymous {
				ui.Text(c, "API Key").FontSize(13).Bold()
				field := ui.TextInput(c.Key(fmt.Sprintf("secret-%p-%d", p, p.generation)), &d.Key).Password().Label("API Key").Placeholder(tr("输入密钥")).FillWidth().Disabled(p.busy)
				if !d.Compatible {
					field.AutoFocus()
				}
			}
			if d.Compatible {
				ui.Text(c, tr("模型 ID")).FontSize(13).Bold()
				ui.TextInput(c.Key("model"), &d.Model).Label(tr("模型 ID")).Placeholder("test-model").FillWidth().Disabled(p.busy)
			}
			p.previous = *d
			if before != *d {
				p.note = ""
				p.verified = false
				p.replace = false
			}
			v := setup.Destination(*d)
			if !d.Compatible {
				ui.Text(c, tr(v.Address)+"  ·  "+v.Model).FontSize(13)
			}
			if msg := v.Origin(); msg != "" {
				small(c, connectionText(msg, v.Ref))
			}
			if !d.Anonymous {
				small(c, tr("本地明文保存于 ")+setup.Path())
			}
			small(c, tr(client.ConnectCost))
			if p.note != "" {
				ui.Text(c, p.note).FontSize(13)
			}
			ui.Row(c).FillWidth().Gap(7).Children(func() {
				if p.cancel != nil {
					if ui.Button(c, tr("停止测试")).Clicked() {
						p.cancel()
					}
				} else if ui.Button(c, tr("测试连接")).Disabled(p.busy || v.Source == "env").Clicked() {
					a.runConnection(p, false)
				}
				ui.Spacer(c)
				if ui.Button(c, tr("取消")).Disabled(p.busy && p.cancel == nil).Clicked() {
					p.open = false
				}
				if ui.PrimaryButton(c, tr("保存并设为默认")).Disabled(p.busy || v.Source == "env").Clicked() {
					a.runConnection(p, true)
				}
			})
		})
	})
	if !p.open {
		if p.busy && p.cancel == nil {
			p.open = true
			return
		}
		if p.cancel != nil {
			p.cancel()
		}
		p.draft, p.previous = client.Connection{}, client.Connection{}
		a.connection = nil
	}
}

func (a *desktop) runConnection(p *connectionPanel, save bool) {
	setup := client.LocalSetup(a.store.Transport())
	d, replace := p.draft, p.replace
	p.busy = true
	p.note = tr("正在保存…")
	ctx, cancel := context.WithCancel(context.Background())
	if !save {
		p.cancel = cancel
		p.verified = false
		p.note = tr("正在测试连接…")
	}
	go func() {
		defer cancel()
		var result client.ModelRef
		var err error
		if save {
			result, err = setup.Save(d, replace)
		} else {
			err = setup.Test(ctx, d)
		}
		a.win.Update(func() {
			if a.closed || a.connection != p {
				return
			}
			p.busy = false
			p.cancel = nil
			p.replace = err == client.ErrReplace
			if err != nil {
				p.note = connectionText(err.Error(), setup.Destination(d).Ref)
				return
			}
			if !save {
				p.note = tr("连接测试成功 · 尚未保存")
				p.verified = true
				return
			}
			p.draft, p.previous = client.Connection{}, client.Connection{}
			a.connection = nil
			a.showConnect = false
			a.store.SetDefaultModel(result)
			a.status = tr("已保存并设为共享默认 · 连接未验证")
			if p.verified {
				a.status = tr("已保存并设为共享默认 · 测试成功")
			}
			if conv := a.conversation(); conv != nil {
				if conv.ModelOverride.Model != "" {
					a.status += tr(" · 当前会话仍使用独立模型 ") + conv.ModelOverride.Label()
				}
				a.store.LoadModels(func(err error) {
					if err == nil {
						a.models = a.store.Models
					}
				})
			}
			if panel := a.systemSettings; panel != nil {
				panel.success = a.status
				a.loadSystemSettings(panel)
			}
		})
	}()
}
