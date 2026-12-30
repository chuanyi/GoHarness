package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
)

func TestSidebarPagesEachProjectAndSearchesOlderChats(t *testing.T) {
	a := newDesktop("alpha", "")
	a.projects.Items = []workspace{{Path: "alpha", Title: "Alpha"}, {Path: "beta", Title: "Beta"}}
	for i := 12; i >= 1; i-- {
		a.recent = append(a.recent, client.SessionSummary{
			SessionID: fmt.Sprintf("alpha-%02d", i), Cwd: "alpha",
			Title: json.RawMessage(fmt.Sprintf(`"History %02d"`, i)),
		})
	}
	a.recent = append(a.recent, client.SessionSummary{SessionID: "beta-01", Cwd: "beta"})

	alphaRows := func() []string {
		var ids []string
		for _, row := range a.sidebarRows() {
			if row.session != nil && row.group.project.Path == "alpha" {
				ids = append(ids, row.key)
			}
		}
		return ids
	}
	if got := alphaRows(); !slices.Equal(got, []string{"alpha-12", "alpha-11", "alpha-10", "alpha-09", "alpha-08"}) {
		t.Fatalf("first page = %v", got)
	}
	a.projectLimits["alpha"] = 2 * projectPageSize
	if got := alphaRows(); len(got) != 10 || got[9] != "alpha-03" {
		t.Fatalf("two pages = %v", got)
	}
	a.projectPrefs["alpha"] = projectPreference{Collapsed: true}
	if got := alphaRows(); len(got) > 0 {
		t.Fatalf("collapsed group shows %v", got)
	}
	a.search = "history 01"
	if got := alphaRows(); !slices.Equal(got, []string{"alpha-01"}) {
		t.Fatalf("search in older history = %v", got)
	}
	a.search = ""
	a.projectPrefs["beta"] = projectPreference{Pinned: true}
	if got := a.sidebarRows()[0].group.project.Path; got != "beta" {
		t.Fatalf("first project = %q", got)
	}
	a.projectPrefs["alpha"] = projectPreference{Hidden: true}
	if slices.ContainsFunc(a.sidebarRows(), func(row sidebarRow) bool { return row.group.project.Path == "alpha" }) {
		t.Fatal("removed project reappeared as an implicit folder")
	}
	a.archived, a.projects.Archived = true, []string{"alpha-12"}
	if got := alphaRows(); !slices.Equal(got, []string{"alpha-12"}) {
		t.Fatalf("archived history for removed project = %v", got)
	}
}

func TestSidebarOrdersProjectsByCreationTime(t *testing.T) {
	a := newDesktop("implicit", "")
	a.projects.Items = []workspace{
		{Path: "older", CreatedAt: "2026-12-07T10:00:00Z"},
		{Path: "newer", CreatedAt: "2026-12-08T10:00:00Z"},
		{Path: "oldest", CreatedAt: "2026-12-06T10:00:00Z"},
		{Path: "legacy"},
	}
	a.upsertProject(workspace{Path: "latest", CreatedAt: "2026-12-08T10:00:00Z"})
	a.upsertProject(workspace{Path: "older", Title: "Renamed", CreatedAt: "2026-12-07T10:00:00Z"})

	paths := func() []string {
		var paths []string
		for _, group := range a.projectGroups() {
			paths = append(paths, group.project.Path)
		}
		return paths
	}
	if got := paths(); !slices.Equal(got, []string{"latest", "newer", "older", "oldest", "legacy", "implicit"}) {
		t.Fatalf("project order = %v", got)
	}
	a.projectPrefs["oldest"] = projectPreference{Pinned: true}
	if got := paths(); !slices.Equal(got, []string{"oldest", "latest", "newer", "older", "legacy", "implicit"}) {
		t.Fatalf("project order with a pin = %v", got)
	}
}

func TestSidebarSessionStatusPriority(t *testing.T) {
	a := newDesktop("alpha", "")
	a.store = &client.Store{}
	row := &client.SessionSummary{SessionID: "alpha-01"}
	check := func(wantLabel string, wantIcon *ui.SVG) {
		t.Helper()
		label, icon, _ := a.sessionBadge(row, ui.LightTheme())
		if label != wantLabel || icon != wantIcon {
			t.Fatalf("badge = %q (%p), want %q (%p)", label, icon, wantLabel, wantIcon)
		}
	}
	check("", nil)
	a.views[row.SessionID] = sessionView{Draft: "unsent"}
	check("草稿", sessionDraftIcon)
	a.activity[row.SessionID] = sessionActivity{failure: "failed"}
	check("失败", sessionFailureIcon)
	row.Running = true
	check("运行中", sessionRunningIcon)
	ask := &client.Ask{AgentID: row.SessionID, Kind: client.AskApproval}
	a.store.Asks = []*client.Ask{ask}
	check("待审批", sessionApprovalIcon)
	ask.Kind = client.AskQuestion
	check("待回答", sessionQuestionIcon)
}

func TestSidebarChildDetailKeepsOnlyParentSession(t *testing.T) {
	a := newDesktop("alpha", "")
	a.focusID = "parent"
	a.recent = []client.SessionSummary{{SessionID: "parent", Cwd: "alpha"}}
	for _, mode := range []string{"continuable", "one-shot"} {
		a.child = &childView{ref: client.ChildRef{ID: "child", Mode: mode}}
		a.store = &client.Store{Conv: client.NewConversation("child")}
		var ids []string
		for _, row := range a.sidebarRows() {
			if row.session != nil {
				ids = append(ids, row.key)
			}
		}
		if !slices.Equal(ids, []string{"parent"}) {
			t.Errorf("%s rows = %v", mode, ids)
		}
	}
	a.child = nil
	a.recent = nil
	a.store.Conv = client.NewConversation("parent")
	if !slices.ContainsFunc(a.sidebarRows(), func(row sidebarRow) bool { return row.key == "parent" }) {
		t.Fatal("missing newly attached parent")
	}
}

func TestSidebarSearchReturnOnce(t *testing.T) {
	a := newDesktop("alpha", "")
	a.projects.Items = []workspace{{Path: "alpha"}, {Path: "beta"}}
	for i := range 17 {
		a.recent = append(a.recent, client.SessionSummary{SessionID: fmt.Sprint(i), Cwd: "alpha"})
	}
	a.projects.Archived = []string{"0", "1"}
	key := pathKey("alpha")
	a.projectPrefs[key] = projectPreference{Collapsed: true, Pinned: true}
	a.focusID = "12"
	a.search = "alpha"
	if list, _ := a.navigationRows(); list == &a.sideList {
		t.Fatal("search reused ordinary viewport")
	}
	a.closeSearch()
	if list, _ := a.navigationRows(); list != &a.sideList || !a.projectPrefs[key].Collapsed {
		t.Fatal("cancel changed ordinary list")
	}
	for _, tc := range []struct {
		id    string
		limit int
	}{{"11", 10}, {"12", 15}} {
		a.search = "alpha"
		a.focusID, a.searchResult = tc.id, tc.id
		a.navigationRows()
		a.search = ""
		_, rows := a.navigationRows()
		if a.projectLimits[key] != tc.limit || !a.projectPrefs[key].Pinned || !slices.ContainsFunc(rows, func(r sidebarRow) bool { return r.key == tc.id }) {
			t.Fatalf("return %s: %v", tc.id, a.projectLimits)
		}
		a.projectPrefs[key] = projectPreference{Collapsed: true, Pinned: true}
		delete(a.projectLimits, key)
		a.navigationRows()
		if !a.projectPrefs[key].Collapsed || len(a.projectLimits) > 0 {
			t.Fatal("refresh overrode manual collapse")
		}
	}
	a.searchResult = "12"
	a.focusID = "other"
	a.navigationRows()
	if !a.projectPrefs[key].Collapsed {
		t.Fatal("stale selection expanded project")
	}
}

func TestSidebarPausedQueryAndArchive(t *testing.T) {
	a := newDesktop("east", "")
	a.recent = []client.SessionSummary{{SessionID: "a", Cwd: "east"}, {SessionID: "b", Cwd: "west"}, {SessionID: "c", Cwd: "west"}}
	a.store = &client.Store{Asks: []*client.Ask{{AgentID: "a"}, {AgentID: "b"}}}
	a.projects.Archived = []string{"c"}
	a.openSearch()
	a.search = "west"
	check := func(want ...string) {
		t.Helper()
		_, rows := a.navigationRows()
		var got []string
		for _, r := range rows {
			if r.session != nil {
				got = append(got, r.key)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	check("b")
	a.archived = true
	check("c")
	a.search = ""
	if list, _ := a.navigationRows(); list != &a.archivedList {
		t.Fatal("archive cancellation lost viewport")
	}
	a.search = "west"
	a.archived, a.pendingOnly = false, true
	check("a", "b")
	a.openSearch()
	if a.search != "west" || !a.searchFocus {
		t.Fatal("lost paused search")
	}
	check("b")
	a.search = "missing"
	check()
}
