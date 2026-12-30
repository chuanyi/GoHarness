package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go-harness/tui/client"
)

func TestProjectLabelsByDisplayName(t *testing.T) {
	a := newDesktop("east/api", "")
	a.projects.Items = []workspace{
		{Path: "east/api"}, {Path: "west/server", Title: "api"},
		{Path: "north/core/web"}, {Path: "south/core/web"}, {Path: "local/web"},
		{Path: "shared/billing", Title: "订单"}, {Path: "shared/cart", Title: "订单"},
		{Path: "one/billing/client", Title: "订单"}, {Path: "shared/tool", Title: "工具"},
	}
	a.recent = []client.SessionSummary{{SessionID: "history", Cwd: "history/api"}}
	for path, want := range map[string]string{
		"east/api": "api · east", "west/server": "api · west", "history/api": "api · history",
		"north/core/web": "web · north/core", "south/core/web": "web · south/core", "local/web": "web · local",
		"shared/billing": "订单 · shared/billing", "shared/cart": "订单 · cart", "one/billing/client": "订单 · one/billing", "shared/tool": "工具",
	} {
		if got := a.projectLabel(path); got != want {
			t.Errorf("%s: %q want %q", path, got, want)
		}
	}
	a.search = "west"
	a.saveProjectPreference("east/api", projectPreference{Collapsed: true})
	if a.newChatLabel("west/server") != "在 api · west 中新建会话" || a.projectTitle("west/server") != "api" {
		t.Fatal("filtering or rendering mutated the title")
	}
	a.upsertProject(workspace{Path: "west/server", Title: "后端"})
	a.saveProjectPreference("history/api", projectPreference{Hidden: true})
	if a.projectLabel("east/api") != "api" || a.projectLabel("west/server") != "后端" {
		t.Fatal("stale hint after rename/remove")
	}
	a.archived = true
	if a.projectLabel("history/api") != "api · history" {
		t.Fatal("hidden archived history ambiguous")
	}
}

func TestProjectLabelsNestedAndVolumes(t *testing.T) {
	groups := [][]string{
		{"shop/cart", "shop/pay", "shop/cart/api", "team/api"},
		{"team/a/core/web", "team/b/core/web", "c/core/web", "local/web"},
	}
	if runtime.GOOS == "windows" {
		groups = append(groups, []string{"C:/dev/api", "D:/dev/api", "E:/work/api"}, []string{"C:/api", "D:/api"}, []string{"//server/a/dev/api", "//server/b/dev/api"})
	}
	for _, paths := range groups {
		hints := map[string]string{}
		distinguishProjects(paths, hints)
		seen := map[string]bool{}
		for _, p := range paths {
			h := hints[pathKey(p)]
			if h == "" || seen[strings.ToLower(h)] {
				t.Fatalf("collision for %s: %v", p, hints)
			}
			seen[strings.ToLower(h)] = true
		}
		if paths[0] == "C:/dev/api" && (hints[pathKey(paths[0])] != "C:/dev" || hints[pathKey(paths[2])] != "work") {
			t.Fatalf("volume suffixes: %v", hints)
		}
	}
}

func TestProjectTargetWelcomeAndRemoval(t *testing.T) {
	a := draftDesktop(t)
	east, west := a.cwd, t.TempDir()
	a.focusID = "reading"
	a.input = "unsent"
	a.views["reading"] = sessionView{Anchor: "e91.0"}
	a.selectProject(west)
	if a.newChatPath() != east {
		t.Fatal("fold redirected current session")
	}
	a.saveProjectPreference(west, projectPreference{Collapsed: true, Hidden: true})
	a.search = "old"
	a.archived = true
	a.openProject(workspace{Path: west})
	if a.focusID != "" || a.newChatPath() != west || a.focusPath != west || a.input != "" || a.search != "" || a.archived || a.projectPrefs[pathKey(west)] != (projectPreference{}) {
		t.Fatal("welcome page mismatch")
	}
	if v := a.views["reading"]; v.Draft != "unsent" || v.Anchor != "e91.0" {
		t.Fatalf("reading state: %+v", v)
	}
	a.selectProject(east)
	if a.newChatPath() != east {
		t.Fatal("cannot choose on welcome")
	}
	a.removeProject(&projectDialog{project: workspace{Path: west}})
	if a.newChatPath() != east {
		t.Fatal("unrelated removal redirected current project")
	}
	a.focusID = "active"
	a.input = "second"
	a.removeProject(&projectDialog{project: workspace{Path: east}})
	if a.focusID != "" || a.newChatPath() != "" || a.views["active"].Draft != "second" || a.newChatLabel("") != "打开项目文件夹" {
		t.Fatal("removed target reused or draft lost")
	}
	a.close()
	b := newDesktop(west, "")
	b.readWorkbench(east)
	if b.newChatPath() != "" || b.resume != "" {
		t.Fatal("restart silently selected a project")
	}
}

func TestProjectLegacySelection(t *testing.T) {
	east, west := t.TempDir(), t.TempDir()
	for _, tc := range []struct{ id, selection, want string }{
		{"existing", west, east}, {"", west, west}, {"", filepath.Join(west, "missing"), east},
	} {
		data, err := json.Marshal(workbenchState{SessionID: tc.id, Path: east, ProjectPath: tc.selection})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(east, "desktop-workbench.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
		a := newDesktop(east, "")
		a.readWorkbench(east)
		if a.newChatPath() != tc.want {
			t.Fatalf("%+v got %s", tc, a.newChatPath())
		}
	}
}
