package client_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"go-harness/tui/client"
)

func TestStoreMonitorsSubagentChildren(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	s.Prompt(`mocktool subagent {"description":"look around","prompt":"你好子代理"}`)
	var childID string
	pump(t, s, "child catalog + child reply", func() bool {
		if len(s.Conv.Children) == 0 {
			return false
		}
		childID = s.Conv.Children[0].ID
		child := s.Child(childID)
		if child == nil || child.Running {
			return false
		}
		_, _, last := child.Stats()
		return strings.Contains(last, "（mock）我收到了：你好子代理")
	})
	if s.Conv.Children[0].Label != "look around" {
		t.Fatalf("catalog = %+v", s.Conv.Children)
	}
	// The parent's tool row names the child.
	tool := lastOf(s, client.ItemTool)
	if tool == nil || !strings.Contains(string(tool.Tool.Value), childID) {
		t.Fatalf("subagent row = %+v", tool)
	}
}

func TestStoreSessionsRenameAndRewind(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	first := s.Conv.ID
	s.Prompt("第一轮")
	pump(t, s, "turn 1", func() bool { a := lastOf(s, client.ItemAssistant); return a != nil && !s.Conv.Running })
	s.Prompt("第二轮")
	pump(t, s, "turn 2", func() bool {
		a := lastOf(s, client.ItemAssistant)
		return a != nil && strings.Contains(a.Text, "第二轮") && !s.Conv.Running
	})

	s.Rename("我的会话")
	var listed bool
	pump(t, s, "rename + list", func() bool {
		if s.Conv.Title != "我的会话" {
			return false
		}
		if !listed {
			listed = true
			s.ListSessions(nil)
		}
		for _, it := range s.Sessions {
			if it.SessionID == first && it.SessionTitle() == "我的会话" {
				return true
			}
		}
		return false
	})

	// Rewind to just before turn 2: the fork keeps turn 1 only.
	var second *client.Item
	for _, it := range s.Conv.Items {
		if it.Kind == client.ItemUser && it.Text == "第二轮" {
			second = it
		}
	}
	if second == nil || second.ForkAt < 0 {
		t.Fatalf("second user row = %+v", second)
	}
	s.Fork(second.ForkAt, nil)
	pump(t, s, "forked snapshot", func() bool {
		return s.Conv.ID != first && s.Conv.Header.ID != "" && lastOf(s, client.ItemUser) != nil
	})
	var users []string
	for _, it := range s.Conv.Items {
		if it.Kind == client.ItemUser {
			users = append(users, it.Text)
		}
	}
	if len(users) != 1 || users[0] != "第一轮" {
		t.Fatalf("forked users = %v", users)
	}
}

// Workflow children are one-shot: each enters the parent catalog before
// its first step writes the subagent descriptor, so the store's first
// follow can be refused ("subagent descriptor is unavailable"). The store
// must retry and monitor the running children (regression: the TUI never
// showed workflow agents as running).
func TestStoreMonitorsRunningWorkflowChildren(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	script := `const rows = await parallel(["a", "b", "c"].map(n => () => agent("mockdelay 1500 " + n, {label: n}))); return rows.length`
	args, _ := json.Marshal(map[string]any{
		"meta":   map[string]any{"name": "wf", "description": "fan out"},
		"script": script,
	})
	s.Prompt("mocktool workflow " + string(args))
	peak := 0
	defer func() { t.Logf("observed peak=%d catalog=%+v", peak, s.Conv.Children) }()
	pump(t, s, "workflow children monitored while running", func() bool {
		running := 0
		for _, child := range s.Children {
			if child.Running {
				running++
			}
		}
		peak = max(peak, running)
		return peak >= 2
	})
	pump(t, s, "workflow settles", func() bool {
		tool := lastOf(s, client.ItemTool)
		return tool != nil && tool.Tool.Status == client.ToolDone && !s.Conv.Running
	})
	if len(s.Conv.Children) != 3 {
		t.Fatalf("catalog = %+v", s.Conv.Children)
	}
	pump(t, s, "children settle", func() bool {
		for _, ref := range s.Conv.Children {
			if c := s.Child(ref.ID); c == nil || c.Running {
				return false
			}
		}
		return true
	})
	checkCatalogReattach(t, s)
}

func checkCatalogReattach(t *testing.T, s *client.Store) {
	t.Helper()
	live := append([]client.ChildRef(nil), s.Conv.Children...)
	seen := map[string]bool{}
	for _, ref := range live {
		if ref.ID == "" || seen[ref.ID] {
			t.Fatalf("invalid child IDs: %+v", live)
		}
		seen[ref.ID] = true
	}
	if err := s.Attach(s.Conv.ID); err != nil {
		t.Fatal(err)
	}
	pump(t, s, "reattach snapshot", func() bool { return s.Conv.Header.ID != "" })
	if !reflect.DeepEqual(live, s.Conv.Children) {
		t.Fatalf("live=%+v snapshot=%+v", live, s.Conv.Children)
	}
}

func TestWorkflowCatalogWithoutChildFollow(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	s.SkipChildFollow = true
	for round := 1; round <= 2; round++ {
		args, _ := json.Marshal(map[string]any{"meta": map[string]any{"name": "wf", "description": "fan out"}, "script": `return await parallel([800,500,650].map(ms=>()=>agent("mockdelay "+ms+" work",{label:"same"})))`})
		s.Prompt("mocktool workflow " + string(args))
		pump(t, s, "live catalog", func() bool { return s.Conv.Running && len(s.Conv.Children) == round*3 })
		pump(t, s, "round settles", func() bool { return !s.Conv.Running })
		if len(s.Children) != 0 || len(s.Conv.Children) != round*3 {
			t.Fatalf("follow=%d catalog=%+v", len(s.Children), s.Conv.Children)
		}
		for _, ref := range s.Conv.Children {
			if ref.Label != "same" {
				t.Fatal(ref)
			}
		}
		checkCatalogReattach(t, s)
	}

}

// A child's follow stream carries only the child's live assistant frames.
// Regression: the host forwarded every session's assistant-stream frames
// to every follower, so a child view rendered its parent's streaming text.
func TestChildFollowCarriesOnlyItsOwnAssistantStream(t *testing.T) {
	s := attachedStore(t, t.TempDir())
	script := `return await agent("mockdelay 800 child-work")`
	args, _ := json.Marshal(map[string]any{"meta": map[string]any{"name": "wf", "description": "one child"}, "script": script})
	s.Prompt("mocktool workflow " + string(args))
	pump(t, s, "child catalog", func() bool { return len(s.Conv.Children) == 1 })
	ref := s.Conv.Children[0]
	var frames []string
	var st client.Stream
	for attempt := 0; st == nil && attempt < 50; attempt++ {
		cand, err := s.Transport().Open("session/follow", map[string]any{
			"address":     map[string]any{"kind": "subagent", "parentSessionId": s.Conv.ID, "childSessionId": ref.ID, "mode": ref.Mode},
			"maxMessages": 200,
		})
		if err != nil {
			t.Fatal(err)
		}
		first := <-cand.Items()
		if strings.Contains(string(first.Value), `"type":"error"`) {
			cand.Close()
			time.Sleep(20 * time.Millisecond)
			continue
		}
		st = cand
	}
	if st == nil {
		t.Fatal("child follow never opened")
	}
	defer st.Close()
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		for it := range st.Items() {
			var f struct {
				Type  string `json:"type"`
				Frame struct {
					AttemptID string `json:"attemptId"`
				} `json:"frame"`
			}
			if json.Unmarshal(it.Value, &f) == nil && f.Type == "assistant-stream" {
				frames = append(frames, f.Frame.AttemptID)
			}
		}
	}()
	pump(t, s, "parent turn ends", func() bool {
		a := lastOf(s, client.ItemAssistant)
		return a != nil && strings.Contains(a.Text, "收到工具结果") && !s.Conv.Running
	})
	st.Close()
	<-collected
	if len(frames) == 0 {
		t.Fatal("child follow saw no assistant-stream frames at all")
	}
	for _, id := range frames {
		if !strings.HasPrefix(id, ref.ID+":") {
			t.Fatalf("child follow carried a foreign attempt %q (child %s)", id, ref.ID)
		}
	}
}
