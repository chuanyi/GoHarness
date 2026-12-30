package main

import (
	"regexp"
	"slices"
	"testing"
)

// 会话 id 是 resume 模式的契约：格式必须与 dsh 一致（`session-<uuid>`），
// 且每次调用互不重复（否则 checkpoint 互相覆盖）。
func TestNewSessionID(t *testing.T) {
	re := regexp.MustCompile(`^session-[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := make(map[string]bool)
	for range 1000 {
		id := newSessionID()
		if !re.MatchString(id) {
			t.Fatalf("id %q 不符合 session-<uuid> 格式", id)
		}
		if seen[id] {
			t.Fatalf("id %q 重复生成", id)
		}
		seen[id] = true
	}
}

func TestCommandDefaults(t *testing.T) {
	for _, tc := range []struct{ command, mode, config string }{
		{"", "tui", "cordis.tui.yml"},
		{"tui", "tui", "cordis.tui.yml"},
		{"demo", "demo", "cordis.yml"},
		{"chat", "chat", "cordis.yml"},
		{"serve", "serve", "cordis.yml"},
		{"prompt", "prompt", "cordis.yml"},
		{"resume", "resume", "cordis.yml"},
		{"acp", "acp", "cordis.acp.yml"},
	} {
		var input, want []string
		if tc.command != "" {
			input = []string{tc.command, "argument"}
			want = input[1:]
		}
		mode, tail := splitMode(input)
		if mode != tc.mode || configName(mode) != tc.config || !slices.Equal(tail, want) {
			t.Errorf("%+v: %q %v", tc, mode, tail)
		}
	}
}

func TestTUIOptions(t *testing.T) {
	for _, tc := range []struct {
		args                []string
		resume, attach, cwd string
		cont                bool
	}{
		{},
		{args: []string{"-resume", "web-1"}, resume: "web-1"},
		{args: []string{"-continue"}, cont: true},
		{args: []string{"-attach", "localhost:3080", "-cwd", "项目 1"}, attach: "localhost:3080", cwd: "项目 1"},
	} {
		opts, attach, ok := parseTUIFlags(tc.args)
		if !ok || opts.ResumeID != tc.resume || opts.Continue != tc.cont || attach != tc.attach || opts.Cwd != tc.cwd {
			t.Errorf("%+v: %+v %s", tc, opts, attach)
		}
	}
}
