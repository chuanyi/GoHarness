package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

const (
	settingsModels      = "模型"
	settingsCredentials = "凭证"
	settingsMCP         = "MCP"
	settingsPlugins     = "插件"
	defaultModelNS      = "agent-default-model"
)

type settingsSection struct {
	NS       string
	Revision int
	Value    map[string]any
	User     map[string]any
}

type settingsModelGroup struct {
	ID, Name string
	Models   []client.ModelInfo
}

type settingsModelCatalog struct {
	Default  client.ModelRef
	Groups   []settingsModelGroup
	Failures []struct{ ID, Name, Message string }
}

type settingsPlugin struct {
	EntryID, ModuleName, FiberPhase, PatchID, ReadOnlyReason string
	MCPServer, MCPTransport                                  string
	Enabled, ConfiguredEnabled                               bool
}

type settingsMCPServer struct {
	Name, Transport, State string
	Tools                  []string
	Scoped                 bool
}

type settingsCredential struct {
	Ref, Source          string
	Configured, Writable bool
}

type settingsPanel struct {
	waitForMenu                      bool
	open, busy                       bool
	tab, note, success               string
	sessionID                        string
	catalog                          settingsModelCatalog
	sections                         []settingsSection
	writable                         bool
	provider, model                  string
	credentials                      []settingsCredential
	credentialRef, credentialValue   string
	credentialEdit, credentialDelete bool
	plugins                          []settingsPlugin
	servers                          []settingsMCPServer
	filter, details                  string
	pendingPlugin                    *settingsPlugin
	providerEdit                     *providerForm
}

func (a *desktop) openSystemSettings() {
	p := &settingsPanel{open: true, tab: settingsModels, sessionID: a.focusID}
	a.systemSettings = p
	a.loadSystemSettings(p)
}

func (p *settingsPanel) section(ns string) *settingsSection {
	for _, s := range p.sections {
		if s.NS == ns {
			return &s
		}
	}
	return nil
}

func (a *desktop) loadSystemSettings(p *settingsPanel) {
	if p.busy {
		return
	}
	p.busy, p.note = true, ""
	t := a.store.Transport()
	tab, ref := p.tab, p.credentialRef
	go func() {
		var catalog settingsModelCatalog
		var description struct {
			Writable   bool
			Namespaces []settingsSection
		}
		var credentials struct{ Items []settingsCredential }
		var plugins []settingsPlugin
		var servers []settingsMCPServer
		var refs []string
		var err error
		switch tab {
		case settingsModels, settingsCredentials:
			err = t.Call("settings.describe", struct{}{}, &description)
			if err == nil && tab == settingsModels {
				err = t.Call("session.modelCatalog", struct{}{}, &catalog)
			}
			if err == nil && tab == settingsCredentials {
				refs = modelCredentialRefs(description.Namespaces, ref)
				err = t.Call("credentials.describe", map[string]any{"refs": refs}, &credentials)
			}
		case settingsMCP, settingsPlugins:
			err = t.Call("pluginManager/listPlugins", struct{}{}, &plugins)
			if err == nil && p.tab == settingsMCP {
				err = t.Call("mcp/inventory", struct{}{}, &servers)
			}
		}
		a.win.Update(func() {
			if a.closed || a.systemSettings != p || !p.open {
				return
			}
			p.busy = false
			if err != nil {
				p.note = err.Error()
				return
			}
			switch p.tab {
			case settingsModels:
				p.sections, p.writable, p.catalog = description.Namespaces, description.Writable, catalog
				p.provider, p.model = catalog.Default.Provider, catalog.Default.Model
				if conv := a.conversation(); a.child == nil && conv != nil && conv.Header.ID == p.sessionID {
					a.store.SetDefaultModel(catalog.Default)
					a.models = nil
					for _, group := range catalog.Groups {
						for _, model := range group.Models {
							model.Provider, model.ProviderName = group.ID, group.Name
							a.models = append(a.models, model)
						}
					}
				}
			case settingsCredentials:
				p.credentials = credentials.Items
			case settingsPlugins, settingsMCP:
				p.plugins, p.servers = plugins, servers
			}
		})
	}()
}

func modelCredentialRefs(sections []settingsSection, extra string) []string {
	set := map[string]bool{}
	add := func(config map[string]any) {
		if ref, _ := config["apiKeyEnv"].(string); ref != "" {
			set[ref] = true
		}
	}
	for _, s := range sections {
		switch s.NS {
		case "llm-deepseek":
			add(s.Value)
		case "llm-pi-ai":
			if providers, ok := s.Value["providers"].(map[string]any); ok {
				for _, v := range providers {
					config, _ := v.(map[string]any)
					add(config)
				}
			}
		}
	}
	if extra != "" {
		set[extra] = true
	}
	refs := make([]string, 0, len(set))
	for ref := range set {
		refs = append(refs, ref)
	}
	slices.Sort(refs)
	return refs
}

func (a *desktop) renderSystemSettings(c *ui.Context) {
	p := a.systemSettings
	if p == nil || p.waitForMenu {
		return
	}
	if !p.open {
		p.credentialValue = ""
		a.systemSettings = nil
		return
	}
	ui.Modal(c, &p.open, func() {
		ui.Column(c).Width(700).MaxWidth(700).Gap(10).Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, tr("系统设置")).FontSize(22).Bold()
				ui.Spacer(c)
				languageMenu(c)
				if ui.Button(c, tr("关闭系统设置")).Clicked() {
					p.open = false
				}
			})
			ui.Row(c).Gap(14).FillWidth().AlignItems(ui.Start).Children(func() {
				ui.Column(c).Width(114).Shrink(0).Gap(5).Children(func() {
					for _, tab := range []string{settingsModels, settingsCredentials, settingsMCP, settingsPlugins} {
						button := ghost(c.Key(tab), tr(tab)).FillWidth().Justify(ui.Start).Disabled(p.busy)
						if tab == p.tab {
							button.Background(workbenchColors(c).selected).FontWeight(650)
						}
						if button.Clicked() && tab != p.tab {
							p.tab, p.success, p.filter, p.details = tab, "", "", ""
							p.credentialEdit, p.credentialDelete, p.credentialValue = false, false, ""
							p.pendingPlugin, p.providerEdit = nil, nil
							a.loadSystemSettings(p)
						}
					}
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(8).Children(func() {
					if ghost(c, tr("刷新设置")).AlignSelf(ui.End).Disabled(p.busy).Clicked() {
						a.loadSystemSettings(p)
					}
					if p.note != "" {
						ui.Text(c, p.note).Selectable().TextColor(c.Theme().Danger)
					}
					if p.success != "" {
						small(c, p.success)
					}
					if p.busy {
						small(c, tr("正在与 Harness 同步…"))
					}
					_, height := c.Size()
					ui.Scroll(c.Key(p.tab)).Height(min(420, height-155)).FillWidth().Children(func() {
						ui.Column(c).FillWidth().Gap(9).Children(func() {
							switch p.tab {
							case settingsModels:
								a.renderModelSettings(c, p)
							case settingsCredentials:
								a.renderCredentialSettings(c, p)
							case settingsPlugins, settingsMCP:
								a.renderPluginSettings(c, p)
							}
						})
					})
				})
			})
		})
	})
}

func (a *desktop) renderModelSettings(c *ui.Context, p *settingsPanel) {
	if p.providerEdit != nil {
		a.renderProviderForm(c, p)
		return
	}
	if ui.PrimaryButton(c, tr("连接模型")).Disabled(p.busy).Clicked() {
		a.openConnection()
	}
	ui.Text(c, tr("默认模型")).FontWeight(650)
	small(c, tr("供未设置独立模型的会话使用。改动会保存到 Harness 设置。"))
	if ref := p.catalog.Default; ref.Model != "" {
		small(c, tr("当前默认 · ")+ref.Provider+" / "+ref.Model)
	}
	if conv := a.conversation(); a.child == nil && conv != nil && conv.Header.ID == p.sessionID {
		if ref := conv.ModelOverride; ref.Model != "" {
			small(c, tr("当前会话独立模型 · ")+ref.Provider+" / "+ref.Model)
		} else {
			small(c, tr("当前会话使用默认模型"))
		}
	}
	var providers []string
	for _, g := range p.catalog.Groups {
		providers = append(providers, g.ID)
	}
	if len(providers) != 0 {
		ui.Select(c, &p.provider, providers).Label(tr("模型提供方")).FillWidth().Disabled(p.busy)
		var models []string
		for _, g := range p.catalog.Groups {
			if g.ID == p.provider {
				for _, m := range g.Models {
					models = append(models, m.ID)
				}
				break
			}
		}
		if len(models) != 0 {
			if !slices.Contains(models, p.model) {
				p.model = models[0]
			}
			ui.Select(c, &p.model, models).Label(tr("默认模型候选")).FillWidth().Disabled(p.busy)
			ns := p.section(defaultModelNS)
			disabled := p.busy || !p.writable || ns == nil || (p.provider == p.catalog.Default.Provider && p.model == p.catalog.Default.Model)
			if ui.PrimaryButton(c, tr("保存默认模型")).Disabled(disabled).Clicked() {
				a.saveDefaultModel(p, ns)
			}
		}
	} else if !p.busy {
		small(c, tr("Harness 暂无可选模型"))
	}
	for _, failure := range p.catalog.Failures {
		small(c, tr("提供方目录加载失败 · ")+failure.ID)
	}
	a.renderProviderDirectory(c, p)
}

func (a *desktop) saveDefaultModel(p *settingsPanel, ns *settingsSection) {
	p.busy, p.note, p.success = true, "", ""
	req := map[string]any{"ns": ns.NS, "expectedRevision": ns.Revision,
		"patch": map[string]string{"provider": p.provider, "model": p.model, "reasoningEffort": ""}}
	a.call("settings.update", req, nil, func(err error) {
		p.busy = false
		if err != nil {
			p.note = err.Error()
			return
		}
		p.success = tr("默认模型已保存")
		a.refreshConnection()
		a.loadSystemSettings(p)
	})
}

func (a *desktop) selectSessionModel(sessionID, provider, model string) {
	a.call("session.selectModel", map[string]any{
		"sessionId": sessionID, "provider": provider, "model": model, "sessionOnly": true, "inheritDefault": provider == "" && model == "",
	}, nil, func(err error) {
		if err != nil && a.focusID == sessionID && a.child == nil {
			a.status = tr("会话模型设置失败 · ") + err.Error()
		}
	})
}

func credentialSource(source string) string {
	switch source {
	case "env":
		return tr("进程环境")
	case "file":
		return tr("Harness 凭证库")
	case "project-env":
		return tr("工作目录 .env")
	case "user-env":
		return tr("用户目录 .env")
	default:
		return source
	}
}

func (a *desktop) renderCredentialSettings(c *ui.Context, p *settingsPanel) {
	small(c, tr("已保存的密钥只显示状态。输入新值可以设置或轮换凭证。"))
	ui.Row(c).Gap(7).Children(func() {
		ui.TextInput(c, &p.credentialRef).Label(tr("凭证引用")).Placeholder(tr("环境变量名，如 DEEPSEEK_API_KEY")).Grow(1).Disabled(p.busy || p.credentialEdit || p.credentialDelete)
		if ui.Button(c, tr("查询凭证")).Disabled(p.busy || p.credentialEdit || p.credentialDelete || strings.TrimSpace(p.credentialRef) == "").Clicked() {
			p.credentialRef = strings.TrimSpace(p.credentialRef)
			a.loadSystemSettings(p)
		}
	})
	for _, item := range p.credentials {
		ui.Column(c.Key(item.Ref)).FillWidth().Padding(8, 10).Gap(6).Radius(7).Border(1, c.Theme().Border).Children(func() {
			ui.Text(c, item.Ref).FontWeight(650)
			label := tr("未配置")
			if item.Configured {
				label = tr("已配置 · ") + credentialSource(item.Source)
			}
			if !item.Writable {
				label += tr(" · 只读")
			}
			small(c, label)
			ui.Row(c).Gap(7).Children(func() {
				disabled := p.busy || !item.Writable
				if ghost(c, tr("设置 ")+item.Ref).Disabled(disabled).Clicked() {
					p.credentialRef, p.credentialValue = item.Ref, ""
					p.credentialEdit, p.credentialDelete = true, false
					p.note, p.success = "", ""
				}
				if item.Source == "file" && ghost(c, tr("移除 ")+item.Ref).Disabled(disabled).Clicked() {
					p.credentialRef, p.credentialValue = item.Ref, ""
					p.credentialEdit, p.credentialDelete = false, true
					p.note, p.success = "", ""
				}
			})
			if p.credentialRef == item.Ref && (p.credentialEdit || p.credentialDelete) {
				a.renderCredentialEditor(c, p)
			}
		})
	}
	if len(p.credentials) == 0 && !p.busy {
		small(c, tr("没有可显示的凭证。可以按引用名称查询。"))
	}
}

func (a *desktop) renderCredentialEditor(c *ui.Context, p *settingsPanel) {
	if p.credentialEdit {
		ui.TextInput(c, &p.credentialValue).Password().Label(tr("新密钥")).Placeholder(tr("输入新密钥")).FillWidth().AutoFocus().Disabled(p.busy)
	} else {
		small(c, tr("移除托管值后，Harness 可能使用其他来源的同名凭证。"))
	}
	ui.Row(c).Gap(7).Children(func() {
		if ui.Button(c, tr("取消凭证操作")).Disabled(p.busy).Clicked() {
			p.credentialEdit, p.credentialDelete, p.credentialValue = false, false, ""
		}
		if p.credentialEdit && ui.PrimaryButton(c, tr("保存凭证")).Disabled(p.busy || strings.TrimSpace(p.credentialValue) == "").Clicked() {
			a.mutateCredential(p, "credentials.set")
		}
		if p.credentialDelete && ui.PrimaryButton(c, tr("确认移除凭证")).Disabled(p.busy).Clicked() {
			a.mutateCredential(p, "credentials.unset")
		}
	})
}

func (a *desktop) mutateCredential(p *settingsPanel, method string) {
	p.busy, p.note, p.success = true, "", ""
	req := map[string]string{"ref": p.credentialRef}
	if method == "credentials.set" {
		req["value"] = p.credentialValue
	}
	p.credentialValue = ""
	a.call(method, req, nil, func(err error) {
		p.busy = false
		if err != nil {
			p.note = tr("凭证操作失败。请刷新状态后重试。")
			a.loadSystemSettings(p)
			p.note = tr("凭证操作失败。请根据最新状态重试。")
			return
		}
		p.credentialEdit, p.credentialDelete = false, false
		p.success = tr("凭证状态已更新")
		a.refreshConnection()
		a.loadSystemSettings(p)
	})
}

func (a *desktop) renderPluginSettings(c *ui.Context, p *settingsPanel) {
	if row := p.pendingPlugin; row != nil {
		action := tr("启用")
		if row.ConfiguredEnabled {
			action = tr("停用")
		}
		ui.Text(c, fmt.Sprintf(tr("确认%s %s？"), action, row.EntryID)).Bold()
		small(c, tr("开关保存到当前启动配置，重启 Harness 后生效。"))
		ui.Row(c).Gap(8).Children(func() {
			if ui.Button(c, tr("取消插件操作")).Disabled(p.busy).Clicked() {
				p.pendingPlugin = nil
			}
			if ui.PrimaryButton(c, tr("确认")+action).Disabled(p.busy).Clicked() {
				a.toggleSettingsPlugin(p, *row)
			}
		})
		return
	}
	if p.tab == settingsMCP {
		small(c, tr("连接状态和工具来自当前 Harness。"))
	} else {
		small(c, tr("管理当前启动配置中的 Go 插件。开关在下次启动时生效。"))
	}
	ui.TextInput(c, &p.filter).Label(tr("筛选插件")).Placeholder(tr("按名称筛选")).FillWidth()
	filter := strings.ToLower(strings.TrimSpace(p.filter))
	shown := 0
	mapped := map[string]bool{}
	for _, row := range p.plugins {
		if p.tab == settingsMCP && row.ModuleName != "mcp-client" {
			continue
		}
		if !strings.Contains(strings.ToLower(row.EntryID+" "+row.ModuleName+" "+row.MCPServer), filter) {
			continue
		}
		shown++
		ui.Column(c.Key(row.EntryID)).FillWidth().Gap(5).Padding(8, 10).Radius(7).Border(1, c.Theme().Border).Children(func() {
			title := row.EntryID
			if p.tab == settingsMCP && row.MCPServer != "" {
				title = row.MCPServer + " · " + row.EntryID
			}
			ui.Text(c, title).FontWeight(650)
			runtime := tr("启动时启用")
			if row.FiberPhase == "active" {
				runtime = tr("运行中")
			} else if row.FiberPhase != "" {
				runtime = row.FiberPhase
			} else if !row.Enabled {
				runtime = tr("启动时停用")
			}
			if p.tab == settingsMCP {
				var found bool
				for _, server := range p.servers {
					if server.Name == row.MCPServer && !server.Scoped {
						a.renderMCPServer(c, p, row.EntryID, server)
						mapped[server.Name] = true
						found = true
						break
					}
				}
				if !found {
					label := tr("已停用")
					if row.Enabled {
						label = tr("未挂载")
					}
					small(c, strings.TrimSpace(row.MCPTransport+" · "+label))
				}
			} else {
				small(c, row.ModuleName+" · "+runtime)
			}
			if row.Enabled != row.ConfiguredEnabled {
				next := tr("启用")
				if !row.ConfiguredEnabled {
					next = tr("停用")
				}
				small(c, tr("重启后")+next)
			}
			if row.PatchID != "" {
				label := tr("启用 ")
				if row.ConfiguredEnabled {
					label = tr("停用 ")
				}
				if ghost(c, label+row.EntryID).Disabled(p.busy).Clicked() {
					p.pendingPlugin = &row
				}
			} else if row.ReadOnlyReason == "management-required" {
				small(c, tr("系统依赖 · 只读"))
			} else {
				small(c, tr("启动配置中的这一项为只读"))
			}
		})
	}
	if p.tab == settingsMCP {
		for i, server := range p.servers {
			if (!server.Scoped && mapped[server.Name]) || !strings.Contains(strings.ToLower(server.Name), filter) {
				continue
			}
			shown++
			key := fmt.Sprintf("runtime-%d-%s", i, server.Name)
			ui.Column(c.Key(key)).FillWidth().Gap(5).Padding(8, 10).Border(1, c.Theme().Border).Children(func() {
				ui.Text(c, server.Name).FontWeight(650)
				if server.Scoped {
					small(c, tr("会话范围"))
				}
				a.renderMCPServer(c, p, key, server)
			})
		}
	}
	if shown == 0 && !p.busy {
		small(c, tr("没有匹配的项目"))
	}
}

func (a *desktop) renderMCPServer(c *ui.Context, p *settingsPanel, key string, s settingsMCPServer) {
	state := map[string]string{"connecting": tr("连接中"), "connected": tr("已连接"), "disconnected": tr("未连接")}[s.State]
	small(c, fmt.Sprintf(tr("%s · %s · %d 个工具"), s.Transport, state, len(s.Tools)))
	if len(s.Tools) > 0 && ghost(c, tr("查看工具 · ")+s.Name).Clicked() {
		if p.details == key {
			p.details = ""
		} else {
			p.details = key
		}
	}
	if p.details == key {
		for _, name := range s.Tools {
			ui.Text(c, name).Selectable().FontSize(12)
		}
	}
}

func (a *desktop) toggleSettingsPlugin(p *settingsPanel, row settingsPlugin) {
	p.busy, p.note, p.success = true, "", ""
	var res struct {
		Application string
		Error       struct{ Code, Diagnostic string }
	}
	req := map[string]any{"id": row.PatchID, "enabled": !row.ConfiguredEnabled}
	a.call("pluginManager/setPluginEnabled", req, &res, func(err error) {
		p.busy = false
		if err != nil {
			p.note = err.Error()
			return
		}
		if res.Application == "failed" {
			p.note = strings.TrimSpace(res.Error.Code + " " + res.Error.Diagnostic)
			return
		}
		p.pendingPlugin = nil
		p.success = tr("启动配置已保存，重启后生效")
		a.loadSystemSettings(p)
	})
}
