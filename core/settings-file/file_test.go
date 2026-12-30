package settingsfile

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/settings"
)

func TestBackendLoadMissingIsEmpty(t *testing.T) {
	b := NewBackend(filepath.Join(t.TempDir(), "settings.yaml"))
	doc, err := b.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(doc) != 0 {
		t.Fatalf("missing file loaded as %#v", doc)
	}
}

func TestBackendPersistRoundTrip(t *testing.T) {
	for _, name := range []string{"settings.yaml", "settings.yml", "settings.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			b := NewBackend(filepath.Join(dir, name))
			if err := b.Persist("a", map[string]any{"nested": map[string]any{"x": 1}, "s": "v"}); err != nil {
				t.Fatal(err)
			}
			if err := b.Persist("b", map[string]any{"other": true}); err != nil {
				t.Fatal(err)
			}
			doc, err := b.Load()
			if err != nil {
				t.Fatal(err)
			}
			// 第二个 namespace 的写入不能冲掉第一个（re-read 合并）。
			// 数值比较用字符串形式：YAML 解析出 int，JSON 解析出 float64。
			a, ok := doc["a"].(map[string]any)
			if !ok || a["s"] != "v" || fmt.Sprint(a["nested"].(map[string]any)["x"]) != "1" {
				t.Fatalf("a = %#v", doc["a"])
			}
			if doc["b"].(map[string]any)["other"] != true {
				t.Fatalf("b = %#v", doc["b"])
			}
			// 磁盘文件必须可再读（跨进程持久化）。
			raw, err := os.ReadFile(b.path)
			if err != nil || len(raw) == 0 {
				t.Fatalf("file not written: %v", err)
			}
		})
	}
}

func TestPrepareDocumentMaterializes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "settings.yaml")
	b := NewBackend(path)
	got, err := b.PrepareDocument()
	if err != nil || got != path {
		t.Fatalf("PrepareDocument = %q, %v", got, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("document not materialized: %v", err)
	}
}

// fakeHome stands in for the boot home service.
type fakeHome struct{ dir string }

func (h fakeHome) DirPath() string { return h.dir }

func TestPluginMountsServiceAndHotPublishes(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	if _, err := ctx.Provide("home", fakeHome{dir: dir}, nil); err != nil {
		t.Fatal(err)
	}
	f, err := ctx.Plugin(Plugin(), nil)
	if err != nil {
		t.Fatalf("mount settings-file: %v", err)
	}
	defer f.Dispose()
	svc, ok := cordis.GetAs[*settings.Service](ctx, "settings")
	if !ok {
		t.Fatal("settings service missing")
	}
	// 默认文档路径：<home>/settings.yaml。
	want := filepath.Join(dir, "settings.yaml")
	if svc.DocumentPath() != want {
		t.Fatalf("document path = %q, want %q", svc.DocumentPath(), want)
	}
	scope, err := svc.Register(ctx, "theme", settings.RegisterOptions{Defaults: map[string]any{"mode": "light"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := scope.Update(map[string]any{"mode": "dark"}, nil); err != nil {
		t.Fatal(err)
	}
	// 外部编辑 → 热发布（fsnotify 目录监听 + 100ms debounce）。
	if err := os.WriteFile(want, []byte("theme:\n  mode: sepia\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for scope.Get()["mode"] != "sepia" {
		if time.Now().After(deadline) {
			t.Fatalf("external edit never published, value = %#v", scope.Get())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 非法外部编辑不拖垮进程：保留最后可用值。
	if err := os.WriteFile(want, []byte("theme: [1, 2, 3]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if scope.Get()["mode"] != "sepia" {
		t.Fatalf("invalid edit replaced value: %#v", scope.Get())
	}
}

func TestResolvePathOverride(t *testing.T) {
	h := fakeHome{dir: t.TempDir()}
	got, err := resolvePath(h, map[string]any{"path": "./custom.json"})
	if err != nil {
		t.Fatal(err)
	}
	if wantAbs, _ := filepath.Abs("./custom.json"); got != wantAbs {
		t.Fatalf("override path = %q, want %q", got, wantAbs)
	}
	def, err := resolvePath(h, nil)
	if err != nil || def != filepath.Join(h.dir, "settings.yaml") {
		t.Fatalf("default path = %q, %v", def, err)
	}
}
