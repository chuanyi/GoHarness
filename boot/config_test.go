package boot

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeProfile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestResolveConfig(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	cwd := filepath.Join(parent, "项目 with spaces")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	for _, name := range []string{"cordis.yml", "cordis.desktop.yml", "cordis.tui.yml", "cordis.acp.yml"} {
		writeProfile(t, filepath.Join(parent, name), "bad: [")
		writeProfile(t, filepath.Join(cwd, name), "bad: [")
		for _, tc := range []struct {
			env     string
			args    []string
			want    string
			bundled bool
		}{
			{"", nil, filepath.Join(filepath.Dir(exe), name), true},
			{"我的 配置.yml", nil, filepath.Join(cwd, "我的 配置.yml"), false},
			{"other.yml", []string{"-config", "cordis.yml"}, filepath.Join(cwd, "cordis.yml"), false},
			{"other.yml", []string{"-config", filepath.Join(parent, name)}, filepath.Join(parent, name), false},
		} {
			t.Setenv("GOHARNESS_CONFIG", tc.env)
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.String("config", "", "")
			if err := fs.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			got, err := ResolveConfig(fs, name)
			if err != nil || got.Path != tc.want || got.bundled != tc.bundled {
				t.Fatalf("%s %+v: %+v %v", name, tc, got, err)
			}
		}
	}
}

func TestPrepareConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOHARNESS_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	writeProfile(t, "cordis.yml", "- name: boot")
	root := filepath.Join(dir, "桌面 配置.yml")
	base := filepath.Join(dir, "cordis.yml")
	c := Config{Path: root, bundled: true}
	const inc = "- id: base\n  include: cordis.yml\n"
	for _, tc := range []struct{ main, child, want string }{
		{"", "", "桌面 配置.yml"},
		{"bad: [", "", "YAML"},
		{inc, "", "cordis.yml"},
		{inc, "bad: [", "YAML"},
		{inc, inc, "循环"},
	} {
		if tc.main != "" {
			writeProfile(t, root, tc.main)
		}
		if tc.child != "" {
			writeProfile(t, base, tc.child)
		}
		if _, err := c.Prepare(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	writeProfile(t, base, "- id: boot\n  name: boot\n")
	active, err := c.Prepare()
	if err != nil || active == root {
		t.Fatalf("%q %v", active, err)
	}
	ctx, _, err := BootFrom(active, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ctx.Get("home"); !ok {
		t.Fatal("relative include not mounted")
	}
	writeProfile(t, active, inc+"# user change")
	again, err := c.Prepare()
	if err != nil || again != active {
		t.Fatal(again, err)
	}
	if b, _ := os.ReadFile(active); !strings.Contains(string(b), "user change") {
		t.Fatal("lost change")
	}
	if b, _ := os.ReadFile(root); string(b) != inc {
		t.Fatal("modified package")
	}
	c.bundled = false
	if p, err := c.Prepare(); err != nil || p != root {
		t.Fatal(p, err)
	}
}
