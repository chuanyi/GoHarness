package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestSettingsNavigationResult(t *testing.T) {
	p := &settingsPanel{open: true, tab: settingsCredentials, credentialEdit: true, credentialValue: "unsaved", busy: true, pendingTab: settingsPlugins, loadID: 2}
	if p.finishLoading(settingsMCP, 1, nil) || !p.busy || p.tab != settingsCredentials || p.pendingTab != settingsPlugins {
		t.Fatal("stale response replaced the visible page or ended the newer request")
	}
	if p.finishLoading(settingsPlugins, 2, errors.New("offline")) || p.busy || p.note != "offline" || p.tab != settingsCredentials || !p.credentialEdit {
		t.Fatal("failed read should retain the visible form with the error")
	}
	p.busy, p.pendingTab, p.loadID = true, settingsModels, 3
	if !p.finishLoading(settingsModels, 3, nil) || p.busy || p.tab != settingsModels || p.credentialEdit || p.credentialValue != "" {
		t.Fatal("switch failed or retained sensitive input")
	}
}

// Compare the exact control bounds in the outgoing, pending and loaded frames.
// The long list used to grow beyond the dialog and the sync note shifted its center.
func TestSettingsGeometryDuringNavigation(t *testing.T) {
	for _, size := range [][2]int{{980, 600}, {1226, 721}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			a, _, _ := focusDesktop(t)
			p := &settingsPanel{open: true, tab: settingsModels}
			a.systemSettings = p
			for i := range 40 {
				id := fmt.Sprint(i) + strings.Repeat("long-name-", 10)
				p.plugins = append(p.plugins, settingsPlugin{EntryID: id, PatchID: id, ModuleName: "mcp-client"})
			}
			tt := ui.NewTester(a.renderSystemSettings, size[0], size[1])
			bounds := func(label string) ui.Rect {
				t.Helper()
				r, ok := tt.Find(label)
				if !ok || r.X < 0 || r.Y < 0 || r.X+r.W > float32(size[0]) || r.Y+r.H > float32(size[1]) {
					t.Fatalf("%s: missing or clipped %q at %+v", p.tab, label, r)
				}
				return r
			}
			tt.Frame()
			closeBtn, refresh := bounds("关闭系统设置"), bounds("刷新设置")
			frame := func() {
				t.Helper()
				tt.Frame()
				if bounds("关闭系统设置") != closeBtn || bounds("刷新设置") != refresh {
					t.Fatalf("dialog shifted on %s, pending %s", p.tab, p.pendingTab)
				}
			}
			for _, tab := range []string{settingsCredentials, settingsMCP, settingsPlugins, settingsModels} {
				p.busy, p.pendingTab, p.loadingSince = true, tab, time.Now()
				frame()
				if _, ok := tt.Find("正在与 Harness 同步…"); ok {
					t.Fatal("fast request flashed a sync note")
				}
				p.loadingSince = time.Now().Add(-time.Second)
				frame()
				bounds("正在与 Harness 同步…")
				p.finishLoading(tab, p.loadID, nil)
				frame()
				if tab == settingsMCP || tab == settingsPlugins {
					bounds("筛选插件")
					bounds("启用 " + p.plugins[0].EntryID)
				}
			}
			p.providerEdit = makeProviderForm(nil, "")
			frame()
			bounds("保存提供方")
		})
	}
}
