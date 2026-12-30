package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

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
	pendingTab                       string
	loadID                           uint64
	loadingSince                     time.Time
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
	a.loadSettingsTab(p, p.tab)
}

// Keep the current page mounted until the requested tab has its own data.
// A newer navigation supersedes a slow read, never an in-flight mutation.
func (a *desktop) loadSettingsTab(p *settingsPanel, tab string) {
	if p.busy && p.pendingTab == "" {
		return
	}
	p.busy, p.note = true, ""
	t := a.store.Transport()
	p.loadID++
	id := p.loadID
	p.pendingTab, p.loadingSince = tab, time.Now()
	ref := p.credentialRef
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
			if err == nil && tab == settingsMCP {
				err = t.Call("mcp/inventory", struct{}{}, &servers)
			}
		}
		a.win.Update(func() {
			if a.closed || a.systemSettings != p || !p.finishLoading(tab, id, err) {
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

// A failed request keeps the current form and its data together. Never
// render the previous tab's plugin inventory as the requested MCP page.
func (p *settingsPanel) finishLoading(tab string, id uint64, err error) bool {
	if !p.open || id != p.loadID {
		return false
	}
	p.busy, p.pendingTab = false, ""
	if err != nil {
		p.note = err.Error()
		return false
	}
	if p.tab != tab {
		p.tab, p.success, p.filter, p.details = tab, "", "", ""
		p.credentialEdit, p.credentialDelete, p.credentialValue = false, false, ""
		p.pendingPlugin, p.providerEdit = nil, nil
	}
	return true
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
	w, h := c.Size()
	width, height := min(w-80, 804), min(h-80, 530)
	ui.Modal(c, &p.open, func() {
		ui.Column(c).Width(width).Height(height).Gap(16).Children(func() {
			ui.Row(c).FillWidth().Height(36).AlignItems(ui.Center).Gap(12).Children(func() {
				ui.Text(c, tr("系统设置")).FontSize(21).Bold()
				ui.Spacer(c)
				languageMenu(c)
				if desktopIconButton(c, closeIcon, tr("关闭系统设置"), 32, 32).Clicked() {
					p.open = false
				}
			})
			ui.Row(c).FillWidth().Grow(1).MinHeight(0).Gap(22).Children(func() {
				a.settingsNavigation(c, p, width)
				ui.Column(c).Basis(0).Grow(1).MinWidth(0).FillHeight().Gap(10).Children(func() {
					a.settingsToolbar(c, p)
					ui.Scroll(c.Key(p.tab).Key(p.providerEdit != nil).Key(p.pendingPlugin != nil)).Basis(0).Grow(1).MinHeight(0).FillWidth().Children(func() {
						ui.Column(c).FillWidth().Gap(12).Padding(0, 10, 8, 0).Children(func() {
							if p.note != "" {
								ui.Text(c, p.note).Selectable().TextColor(c.Theme().Danger).FontSize(13)
							}
							if p.success != "" {
								small(c, p.success)
							}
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

var (
	settingsRefreshIcon = lineIcon("M20 11a8 8 0 1 0-2 6M20 4v7h-7")
	settingsKeyIcon     = lineIcon("M21 8a5 5 0 1 1-10 0 5 5 0 1 1 10 0ZM12 12l-9 9M5 19l-2-2m6-2-2-2")
	settingsMCPIcon     = lineIcon("M8 3v5m8-5v5M5 8h14M6 8v3a6 6 0 0 0 12 0V8m-6 9v4")
	settingsPluginIcon  = workbenchSVG(`<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/>`)
)

func (a *desktop) settingsNavigation(c *ui.Context, p *settingsPanel, width float32) {
	colors := workbenchColors(c)
	ui.Column(c).Width(min(166, width*0.23)).Shrink(0).FillHeight().Padding(8).Gap(4).Radius(10).Background(colors.frame).Children(func() {
		for _, item := range []struct {
			name string
			icon *ui.SVG
		}{{settingsModels, processToolIcon}, {settingsCredentials, settingsKeyIcon}, {settingsMCP, settingsMCPIcon}, {settingsPlugins, settingsPluginIcon}} {
			label := tr(item.name)
			selected := item.name == p.tab
			b := sidebarButton(c.Key(item.name), label).Height(38).FillWidth().Gap(9).Padding(0, 10).AccessSelected(selected).Disabled(p.busy && p.pendingTab == "")
			color := c.Theme().Text
			if selected {
				b.Background(colors.selected)
				color = colors.accent
			}
			b.Children(func() {
				ui.Icon(c, item.icon).Size(17, 17).TextColor(color)
				title := ui.Text(c, label).FontSize(14).TextColor(color)
				if selected {
					title.FontWeight(650)
				}
			})
			if b.Clicked() && item.name != p.pendingTab && (!selected || p.pendingTab != "") {
				a.loadSettingsTab(p, item.name)
			}
		}
	})
}

func (a *desktop) settingsToolbar(c *ui.Context, p *settingsPanel) {
	ui.Row(c).FillWidth().Height(38).AlignItems(ui.Center).Gap(10).Children(func() {
		ui.Text(c, tr(p.tab)).FontSize(18).Bold()
		ui.Spacer(c)
		if p.busy {
			if delay := 160*time.Millisecond - time.Since(p.loadingSince); p.pendingTab != "" && delay > 0 {
				c.After(delay)
			} else {
				small(c, tr("正在与 Harness 同步…"))
			}
		}
		if desktopIconButton(c, settingsRefreshIcon, tr("刷新设置"), 32, 32).Disabled(p.busy).Clicked() {
			a.loadSystemSettings(p)
		}
	})
}

func settingsHeading(c *ui.Context, title string, actions func()) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
		ui.Text(c, title).FontSize(15).FontWeight(650).Grow(1).MinWidth(0)
		actions()
	})
}

func settingsField(c *ui.Context, label string, control func()) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(14).Children(func() {
		ui.Text(c, label).Width(145).Shrink(0).FontSize(13).FontWeight(550)
		ui.Column(c).Grow(1).MinWidth(0).Basis(0).Children(control)
	})
}

func settingsItem(c *ui.Context, body func()) {
	ui.Column(c).FillWidth().Gap(10).Padding(12, 14).Radius(9).Background(workbenchColors(c).frame).Children(body)
}

func settingsItemName(c *ui.Context, name string) {
	ui.Text(c, name).FontSize(14).FontWeight(600).MaxLines(1).TruncateMiddle().Tooltip(name)
}

func (a *desktop) renderModelSettings(c *ui.Context, p *settingsPanel) {
	if p.providerEdit != nil {
		a.renderProviderForm(c, p)
		return
	}
	settingsHeading(c, tr("默认模型"), func() {
		if ui.Button(c, tr("连接模型")).Disabled(p.busy).Clicked() {
			a.openConnection()
		}
	})
	small(c, tr("供未设置独立模型的会话使用。改动会保存到 Harness 设置。"))
	var providers []string
	for _, g := range p.catalog.Groups {
		providers = append(providers, g.ID)
	}
	if len(providers) != 0 {
		settingsField(c, tr("模型提供方"), func() { ui.Select(c, &p.provider, providers).Label(tr("模型提供方")).FillWidth().Disabled(p.busy) })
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
			settingsField(c, tr("模型"), func() { ui.Select(c, &p.model, models).Label(tr("默认模型候选")).FillWidth().Disabled(p.busy) })
			ns := p.section(defaultModelNS)
			disabled := p.busy || !p.writable || ns == nil || (p.provider == p.catalog.Default.Provider && p.model == p.catalog.Default.Model)
			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).Basis(0).MinWidth(0).Gap(4).Children(func() {
					a.modelSettingsSummary(c, p)
				})
				if ui.PrimaryButton(c, tr("保存默认模型")).Disabled(disabled).Clicked() {
					a.saveDefaultModel(p, ns)
				}
			})
		} else {
			a.modelSettingsSummary(c, p)
		}
	} else if !p.busy {
		a.modelSettingsSummary(c, p)
		small(c, tr("Harness 暂无可选模型"))
	}
	for _, failure := range p.catalog.Failures {
		small(c, tr("提供方目录加载失败 · ")+failure.ID)
	}
	a.renderProviderDirectory(c, p)
}

func (a *desktop) modelSettingsSummary(c *ui.Context, p *settingsPanel) {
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
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
		ui.TextInput(c, &p.credentialRef).Label(tr("凭证引用")).Placeholder(tr("环境变量名，如 DEEPSEEK_API_KEY")).Grow(1).Basis(0).MinWidth(0).Disabled(p.busy || p.credentialEdit || p.credentialDelete)
		if ui.Button(c, tr("查询凭证")).Disabled(p.busy || p.credentialEdit || p.credentialDelete || strings.TrimSpace(p.credentialRef) == "").Clicked() {
			p.credentialRef = strings.TrimSpace(p.credentialRef)
			a.loadSystemSettings(p)
		}
	})
	for _, item := range p.credentials {
		settingsItem(c.Key(item.Ref), func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Basis(0).Gap(4).Children(func() {
					settingsItemName(c, item.Ref)
					label := tr("未配置")
					if item.Configured {
						label = tr("已配置 · ") + credentialSource(item.Source)
					}
					if !item.Writable {
						label += tr(" · 只读")
					}
					small(c, label)
				})
				disabled := p.busy || !item.Writable
				if ui.Button(c, tr("设置密钥")).Label(tr("设置 ") + item.Ref).Disabled(disabled).Clicked() {
					p.credentialRef, p.credentialValue = item.Ref, ""
					p.credentialEdit, p.credentialDelete = true, false
					p.note, p.success = "", ""
				}
				if item.Source == "file" && ghost(c, tr("移除")).TextColor(c.Theme().Danger).Label(tr("移除 ")+item.Ref).Disabled(disabled).Clicked() {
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
	ui.Row(c).FillWidth().Justify(ui.End).Gap(7).Children(func() {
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
		ui.Row(c).FillWidth().Gap(8).Justify(ui.End).Children(func() {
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
		settingsItem(c.Key(row.EntryID), func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Column(c).MinWidth(0).Basis(0).Grow(1).Gap(4).Children(func() {
					title := row.EntryID
					if p.tab == settingsMCP && row.MCPServer != "" {
						title = row.MCPServer + " · " + row.EntryID
					}
					settingsItemName(c, title)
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
						if row.ModuleName != row.EntryID && row.ModuleName != "" {
							runtime = row.ModuleName + " · " + runtime
						}
						small(c, runtime)
					}
					if row.Enabled != row.ConfiguredEnabled {
						next := tr("启用")
						if !row.ConfiguredEnabled {
							next = tr("停用")
						}
						small(c, tr("重启后")+next)
					}
					if row.PatchID == "" {
						if row.ReadOnlyReason == "management-required" {
							small(c, tr("系统依赖 · 只读"))
						} else {
							small(c, tr("启动配置中的这一项为只读"))
						}
					}
				})
				if row.PatchID != "" {
					label := tr("启用 ")
					if row.ConfiguredEnabled {
						label = tr("停用 ")
					}
					if ui.Button(c, strings.TrimSpace(label)).Label(label + row.EntryID).MinWidth(76).Disabled(p.busy).Clicked() {
						p.pendingPlugin = &row
					}
				}
			})
		})
	}
	if p.tab == settingsMCP {
		for i, server := range p.servers {
			if (!server.Scoped && mapped[server.Name]) || !strings.Contains(strings.ToLower(server.Name), filter) {
				continue
			}
			shown++
			key := fmt.Sprintf("runtime-%d-%s", i, server.Name)
			settingsItem(c.Key(key), func() {
				settingsItemName(c, server.Name)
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
	if len(s.Tools) > 0 && ghost(c, tr("查看工具")).AlignSelf(ui.Start).Label(tr("查看工具 · ")+s.Name).Clicked() {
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
