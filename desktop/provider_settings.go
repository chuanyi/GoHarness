package main

import (
	"errors"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

const compatibleModelNS = "llm-pi-ai"

type providerForm struct {
	id, name, endpoint, protocol, keyRef, modelIDs string
	existing, removable, confirmingDelete          bool
	initialRoute, initialUser                      any
	initialEndpoint, initialProtocol               string
	models                                         []any
}

func configuredRoutes(s *settingsSection) map[string]any {
	if s == nil {
		return nil
	}
	routes, _ := s.Value["providers"].(map[string]any)
	return routes
}

func providerField(record map[string]any, key string) string {
	value, _ := record[key].(string)
	return value
}

func makeProviderForm(section *settingsSection, id string) *providerForm {
	if id == "" {
		return &providerForm{protocol: "openai-completions"}
	}
	route, _ := configuredRoutes(section)[id].(map[string]any)
	userRoutes, _ := section.User["providers"].(map[string]any)
	f := &providerForm{id: id, name: providerField(route, "displayName"), endpoint: providerField(route, "baseURL"),
		protocol: providerField(route, "api"), keyRef: providerField(route, "apiKeyEnv"), existing: true, removable: userRoutes[id] != nil,
		initialRoute: configuredRoutes(section)[id], initialUser: userRoutes[id]}
	switch f.protocol {
	case "", "openai", "openai-chat":
		f.protocol = "openai-completions"
	}
	f.initialEndpoint, f.initialProtocol = f.endpoint, f.protocol
	f.models, _ = route["models"].([]any)
	var ids []string
	for _, raw := range f.models {
		if model, ok := raw.(map[string]any); ok {
			ids = append(ids, providerField(model, "id"))
		}
	}
	f.modelIDs = strings.Join(ids, "\n")
	return f
}

func (a *desktop) renderProviderDirectory(c *ui.Context, p *settingsPanel) {
	ns := p.section(compatibleModelNS)
	if ns == nil {
		return
	}
	ui.Box(c).FillWidth().Height(1).Margin(6, 0).Background(c.Theme().Border)
	settingsHeading(c, tr("兼容 API 提供方"), func() {
		if ui.Button(c, tr("添加模型提供方")).Disabled(p.busy || !p.writable).Clicked() {
			p.providerEdit = makeProviderForm(ns, "")
			p.note, p.success = "", ""
		}
	})
	routes := configuredRoutes(ns)
	ids := make([]string, 0, len(routes))
	for id := range routes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		settingsItem(c.Key(id), func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Basis(0).MinWidth(0).Grow(1).Children(func() { settingsItemName(c, id) })
				if ui.Button(c, tr("编辑")).Label(tr("编辑提供方 ") + id).Disabled(p.busy || !p.writable).Clicked() {
					p.providerEdit = makeProviderForm(ns, id)
					p.note, p.success = "", ""
				}
			})
		})
	}
}

func (a *desktop) renderProviderForm(c *ui.Context, p *settingsPanel) {
	f := p.providerEdit
	ui.Text(c, tr("兼容 API 提供方")).FontWeight(650)
	field := func(label, placeholder string, value *string, disabled bool) {
		settingsField(c, label, func() {
			ui.TextInput(c, value).Label(label).Placeholder(placeholder).FillWidth().Disabled(disabled || p.busy)
		})
	}
	field(tr("提供方 ID"), tr("例如 local-api"), &f.id, f.existing)
	field(tr("显示名称"), tr("可选"), &f.name, false)
	field(tr("API 地址"), "https://example.com/v1", &f.endpoint, false)
	settingsField(c, tr("API 协议"), func() {
		ui.Select(c, &f.protocol, []string{"openai-completions", "openai-responses", "anthropic-messages"}).Label(tr("API 协议")).FillWidth().Disabled(p.busy)
	})
	field(tr("凭证引用名"), tr("可选，密钥值在凭证页管理"), &f.keyRef, false)
	settingsField(c, tr("模型 ID 列表"), func() {
		ui.TextArea(c, &f.modelIDs).Label(tr("模型 ID 列表")).Placeholder(tr("每行一个模型 ID")).Height(62).FillWidth().Disabled(p.busy)
	})
	ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
		if ui.Button(c, tr("返回模型设置")).Disabled(p.busy).Clicked() {
			p.providerEdit = nil
			p.note, p.success = "", ""
		}
		ui.Spacer(c)
		if ui.Button(c, tr("发现模型")).Disabled(p.busy || !validModelEndpoint(f.endpoint)).Clicked() {
			a.discoverProviderModels(p, f)
		}
		if ui.PrimaryButton(c, tr("保存提供方")).Disabled(p.busy || !validModelEndpoint(f.endpoint) || strings.TrimSpace(f.id) == "").Clicked() {
			a.saveModelProvider(p, f, false)
		}
	})
	if f.removable && f.id != p.catalog.Default.Provider {
		if !f.confirmingDelete && ghost(c, tr("移除自定义配置")).AlignSelf(ui.Start).TextColor(c.Theme().Danger).Disabled(p.busy).Clicked() {
			f.confirmingDelete = true
		}
		if f.confirmingDelete && ui.Button(c, tr("确认移除提供方配置")).Disabled(p.busy).Clicked() {
			a.saveModelProvider(p, f, true)
		}
	}
}

func validModelEndpoint(value string) bool {
	u, err := url.Parse(strings.TrimSpace(value))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func (a *desktop) discoverProviderModels(p *settingsPanel, f *providerForm) {
	p.busy, p.note, p.success = true, "", ""
	req := map[string]string{"settingsNs": compatibleModelNS, "baseURL": strings.TrimSpace(f.endpoint), "api": f.protocol}
	if f.existing && f.endpoint == f.initialEndpoint && f.protocol == f.initialProtocol {
		req = map[string]string{"settingsNs": compatibleModelNS, "provider": f.id}
	}
	var models []client.ModelInfo
	a.call("llm.discoverModels", req, &models, func(err error) {
		p.busy = false
		if err != nil {
			p.note = tr("模型目录获取失败，可直接手填模型 ID。请检查 API 地址、协议和密钥。")
			return
		}
		ids := strings.Fields(f.modelIDs)
		for _, model := range models {
			if !slices.Contains(ids, model.ID) {
				ids = append(ids, model.ID)
			}
		}
		f.modelIDs = strings.Join(ids, "\n")
		p.success = tr("已更新候选模型列表，保存后应用")
	})
}

func (a *desktop) saveModelProvider(p *settingsPanel, f *providerForm, remove bool) {
	ns := p.section(compatibleModelNS)
	id := strings.TrimSpace(f.id)
	if !f.existing {
		if _, exists := configuredRoutes(ns)[id]; exists || slices.ContainsFunc(p.catalog.Groups, func(g settingsModelGroup) bool { return g.ID == id }) {
			p.note = tr("该提供方 ID 已存在")
			return
		}
	}
	path := []string{"providers", id}
	var ops []map[string]any
	if remove {
		ops = []map[string]any{{"op": "unset", "path": path}}
	} else {
		models := []any{}
		chosen := map[string]bool{}
		for _, modelID := range strings.Fields(f.modelIDs) {
			if chosen[modelID] {
				continue
			}
			chosen[modelID] = true
			var record any = map[string]string{"id": modelID}
			for _, raw := range f.models {
				if model, ok := raw.(map[string]any); ok && providerField(model, "id") == modelID {
					record = model
					break
				}
			}
			models = append(models, record)
		}
		for _, field := range []struct {
			key   string
			value any
		}{
			{"displayName", strings.TrimSpace(f.name)}, {"baseURL", strings.TrimSpace(f.endpoint)},
			{"api", f.protocol}, {"apiKeyEnv", strings.TrimSpace(f.keyRef)}, {"models", models},
		} {
			ops = append(ops, map[string]any{"op": "set", "path": []string{"providers", id, field.key}, "value": field.value})
		}
	}
	p.busy, p.note, p.success = true, "", ""
	finish := func(err error) {
		p.busy = false
		if err != nil {
			p.note = tr("提供方配置保存失败 · ") + err.Error()
			return
		}
		p.providerEdit = nil
		p.success = tr("提供方配置已保存")
		a.loadSystemSettings(p)
	}
	request := func(revision int, done func(error)) {
		a.call("settings.mutate", map[string]any{"ns": ns.NS, "expectedRevision": revision, "ops": ops}, nil, done)
	}
	request(ns.Revision, func(err error) {
		var remote *client.RemoteError
		if !errors.As(err, &remote) || remote.Code != "settings-confort" {
			finish(err)
			return
		}
		var current struct{ Namespaces []settingsSection }
		a.call("settings.describe", struct{}{}, &current, func(readErr error) {
			if readErr == nil {
				for _, section := range current.Namespaces {
					if section.NS != ns.NS {
						continue
					}
					userRoutes, _ := section.User["providers"].(map[string]any)
					if reflect.DeepEqual(configuredRoutes(&section)[id], f.initialRoute) && reflect.DeepEqual(userRoutes[id], f.initialUser) {
						request(section.Revision, finish)
						return
					}
					break
				}
				err = errors.New(tr("此提供方配置已被修改。请返回列表并刷新后重新编辑。"))
			}
			finish(err)
		})
	})
}
