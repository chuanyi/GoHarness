package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/i18n"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	"github.com/egoist/mygo/ui"
)

// Keep MyGo's saved language alongside the rest of this desktop profile.
// An empty choice follows the OS. MyGo handles changes, redraws and the
// temporary MYGO_LOCALE development override.
func configureLanguages(home string) {
	mygo.App.SetPath(mygo.PathUserData, filepath.Join(home, "desktop"))
	mygo.App.SetLanguages("en", "zh-Hans")
	mygo.App.OnLocaleChanged(useLanguage)
	mygo.App.WhenReady(func() { useLanguage(i18n.Locale()) })
}

// Formatting also happens on worker goroutines. Don't wait for the UI thread
// there, especially during startup and shutdown.
var useEnglish atomic.Bool

func useLanguage(tag string) { useEnglish.Store(!strings.HasPrefix(tag, "zh")) }

// Translate UI copy only, before interpolating user text, paths or IDs.
func tr(source string) string {
	if useEnglish.Load() {
		if text, ok := englishMessages[source]; ok {
			return text
		}
	}
	return source
}

func languageMenu(c *ui.Context) {
	current := ""
	if mygo.App.IsReady() {
		current = mygo.App.ChosenLocale()
	}
	if strings.HasPrefix(current, "zh") {
		current = "zh-Hans"
	} else if current != "" {
		current = "en"
	}
	choices := []struct{ tag, name string }{{"", tr("跟随系统")}, {"zh-Hans", "简体中文"}, {"en", "English"}}
	label := choices[0].name
	for _, option := range choices {
		if option.tag == current {
			label = option.name
		}
	}
	ui.Text(c, tr("界面语言")).FontSize(13)
	ui.MenuButton(c.Key("language"), label, func(m *ui.Menu) {
		for _, option := range choices {
			if m.Item(option.name).Checked(option.tag == current).Chosen() {
				mygo.App.SetLocale(option.tag)
			}
		}
	}).Label(tr("界面语言")).MinWidth(145)
}

// The shared connection client returns these two messages already formatted.
func connectionText(msg, ref string) string {
	for _, pattern := range []string{"当前使用启动环境 %s，请修改或移除该变量并重启", "启动环境 %s 优先，请修改或移除并重启"} {
		if msg == fmt.Sprintf(pattern, ref) {
			return fmt.Sprintf(tr(pattern), ref)
		}
	}
	if rest, ok := strings.CutPrefix(msg, "连接测试"); ok {
		if status, hint, ok := strings.Cut(rest, "] "); ok {
			return tr("连接测试") + status + "] " + tr(hint)
		}
	}
	return tr(msg)
}
