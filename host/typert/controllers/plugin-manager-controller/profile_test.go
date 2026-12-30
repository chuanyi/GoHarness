package pluginmanagercontroller

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gocordis/loader"

	"go-harness/core/sandbox"
	"go-harness/core/tools"
)

// A mixed-line-ending config like the real cordis.yml: comments and the
// layout of every other entry must survive a toggle byte for byte.
const sampleConfig = "# header comment\r\n" +
	"- id: webserver\r\n  name: webserver\r\n\r\n" +
	"# comment belonging to shell\r\n" +
	"- id: shell\r\n  name: shell\r\n  config:\r\n    x: 1\r\n\r\n" +
	"- id: acp\n  name: subagent-acp\n  disabled: false\n  config:\n    y: 2\n\n" +
	"- id: tail\n  name: tail\n"

func TestSetEntryDisabled(t *testing.T) {
	data := []byte(sampleConfig)
	off, err := SetEntryDisabled(data, "shell", true)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(sampleConfig, "  name: shell\r\n", "  name: shell\r\n  disabled: true\r\n", 1)
	if string(off) != want {
		t.Fatalf("disable inserted wrongly:\n%q", off)
	}
	on, err := SetEntryDisabled(off, "shell", false)
	if err != nil || string(on) != strings.Replace(want, "  disabled: true\r\n", "  disabled: false\r\n", 1) {
		t.Fatalf("enable = %q, %v", on, err)
	}
	// Existing LF-only line flips in place; enabling an absent flag is a no-op.
	acp, _ := SetEntryDisabled(data, "acp", true)
	if string(acp) != strings.Replace(sampleConfig, "  disabled: false\n", "  disabled: true\n", 1) {
		t.Fatalf("acp = %q", acp)
	}
	if same, _ := SetEntryDisabled(data, "tail", false); string(same) != sampleConfig {
		t.Fatal("enabling an entry without a flag changed the file")
	}
	if _, err := SetEntryDisabled(data, "missing", true); err == nil {
		t.Fatal("unknown entry accepted")
	}
}

func fixture(t *testing.T) (*profile, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cordis.yml")
	if err := os.WriteFile(path, []byte(sampleConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []loader.Entry{
		{ID: "webserver", Name: "webserver"},
		{ID: "shell", Name: "shell"},
		{ID: "acp", Name: "subagent-acp"},
		{ID: "grp", Group: true},
		{ID: "ghost", Name: "ghost"}, // mounted but not a top-level row
	}
	return &profile{
		entries:    func() []loader.Entry { return entries },
		phase:      func(string) any { return "active" },
		configPath: func() string { return path },
	}, path
}

func TestListPluginsAndBundles(t *testing.T) {
	p, _ := fixture(t)
	got := p.listPlugins()
	if len(got) != 4 {
		t.Fatalf("plugins = %+v", got)
	}
	byID := map[string]PluginInfo{}
	for _, pl := range got {
		byID[pl.EntryID] = pl
	}
	if byID["webserver"].ReadOnlyReason != "management-required" || byID["shell"].PatchID != "shell" ||
		byID["ghost"].ReadOnlyReason != "unaddressable" || !byID["shell"].Enabled || byID["shell"].FiberPhase != "active" {
		t.Fatalf("rows = %+v", byID)
	}
	b := p.listBundles()
	if len(b) != 1 || b[0]["name"] != ProfileBundle || len(b[0]["rows"].([]map[string]any)) != 4 || b[0]["removable"] != false {
		t.Fatalf("bundles = %+v", b)
	}
}

func TestSetPluginEnabled(t *testing.T) {
	p, path := fixture(t)
	r := p.setPluginEnabled("shell", false)
	if r["changed"] != true || r["application"] != "restart-required" || r["stage"] != "enable" || r["target"] != "shell" || r["enabled"] != false {
		t.Fatalf("result = %+v", r)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "  name: shell\r\n  disabled: true\r\n") {
		t.Fatalf("file = %q", data)
	}
	// Repeating is a no-op.
	if r := p.setPluginEnabled("shell", false); r["changed"] != false || r["application"] != "restart-required" {
		t.Fatalf("repeat = %+v", r)
	}
	for id, code := range map[string]string{"webserver": "management-required", "ghost": "unaddressable", "nope": "unknown-plugin"} {
		r := p.setPluginEnabled(id, false)
		if r["application"] != "failed" || r["error"].(map[string]any)["code"] != code {
			t.Fatalf("%s = %+v", id, r)
		}
	}
}

func runTool(t *testing.T, def *tools.ToolDefinition, args map[string]any) (string, error) {
	t.Helper()
	v, err := def.Execute(context.Background(), args, tools.RunContext{AgentID: "a1", CallID: "c1"})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

func TestToolActions(t *testing.T) {
	p, _ := fixture(t)
	var asked []sandbox.ApprovalAsk
	outcome := sandbox.OutcomeAllowedOnce
	approver := func() sandbox.Approver {
		return func(ask sandbox.ApprovalAsk) string { asked = append(asked, ask); return outcome }
	}
	def := toolDefinition(p, nil, approver)

	out, err := runTool(t, def, map[string]any{"action": "list_plugins", "limit": float64(2)})
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Entries    []PluginInfo `json:"entries"`
		Total      int          `json:"total"`
		NextOffset *int         `json:"nextOffset"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil || len(page.Entries) != 2 || page.Total != 4 || page.NextOffset == nil || *page.NextOffset != 2 {
		t.Fatalf("page = %s", out)
	}
	if len(asked) != 1 || !strings.Contains(asked[0].Reason, "danger-full-access") {
		t.Fatalf("approval asks = %+v", asked)
	}
	out, _ = runTool(t, def, map[string]any{"action": "set_plugin", "target": "shell", "enabled": false})
	if !strings.Contains(out, `"application":"restart-required"`) || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("set_plugin = %s", out)
	}
	out, _ = runTool(t, def, map[string]any{"action": "install_bundle", "target": "x"})
	if !strings.Contains(out, `"application":"failed"`) {
		t.Fatalf("install_bundle = %s", out)
	}
	if _, err := runTool(t, def, map[string]any{"action": "list_plugins", "limit": float64(0)}); err == nil {
		t.Fatal("limit 0 accepted")
	}
	// A rejected approval stops the call before it runs.
	outcome = sandbox.OutcomeRejected
	if _, err := runTool(t, def, map[string]any{"action": "set_plugin", "target": "shell", "enabled": true}); err == nil {
		t.Fatal("rejected approval ran the action")
	}
	if p.listPlugins()[1].EntryID != "shell" {
		t.Fatal("unexpected order")
	}
}
