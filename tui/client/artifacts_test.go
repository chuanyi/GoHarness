package client

import "testing"

func TestArtifactsAndToolResultsRetainTheirRound(t *testing.T) {
	c := NewConversation("desktop")
	c.IncludeArtifacts = true
	c.ApplyFrame(FollowFrame{Type: "snapshot"})
	for _, turn := range []int{1, 2} {
		base := int64(turn * 10)
		c.Apply(ev(base, "tool/call", map[string]any{"turn": turn, "step": 1, "callId": "reused", "name": "test"}))
		c.Apply(ev(base+1, "tool/result", map[string]any{"turn": turn, "step": 1, "callId": "reused", "message": map[string]any{"isError": turn == 2}}))
		c.Apply(ev(base+2, "workspace/changes", map[string]any{"turn": turn, "total": turn}))
	}
	c.Apply(ev(30, "deliverables/presented", map[string]any{"turn": 2, "files": []map[string]any{{"path": "report.txt"}}}))
	if len(c.Items) != 5 {
		t.Fatalf("items: %+v", c.Items)
	}
	if c.Items[0].Tool.Status != ToolDone || c.Items[2].Tool.Status != ToolFailed || c.ToolByCall("reused") != c.Items[2] {
		t.Fatalf("tool status or call selection changed: %v %v", c.Items[0].Tool, c.Items[2].Tool)
	}
	if c.Items[1].ChangeSeq != 12 || c.Items[3].ChangeSeq != 22 || *c.Items[3].ChangeCount != 2 {
		t.Fatalf("change metadata: %+v %+v", c.Items[1], c.Items[3])
	}
	if c.Items[4].Turn != 2 || c.Items[4].Files[0].Path != "report.txt" {
		t.Fatalf("deliverable metadata: %+v", c.Items[4])
	}
}
func TestChangeFailurePreservesReviewAndReplays(t *testing.T) {
	c := NewConversation("a")
	c.IncludeArtifacts = true
	for range 2 {
		c.ApplyFrame(FollowFrame{Type: "snapshot"})
		if c.ChangeFailureTurn != 0 || c.ChangeSeq != 0 {
			t.Fatal("stale state")
		}
		c.Apply(ev(2, "workspace/changes", map[string]any{"turn": 1, "total": 2}))
		c.Apply(ev(3, "workspace/changes-failed", map[string]any{"turn": 2}))
		if c.ChangeFailureTurn != 2 || c.ChangeSeq != 2 || c.ChangeTurn != 1 || len(c.Items) != 2 || !c.Items[1].ChangeFailed || c.Items[1].Turn != 2 || c.Items[1].Kind != ItemChanges || c.Items[1].ChangeSeq != 0 {
			t.Fatalf("unexpected state %+v", c)
		}
		c.Apply(ev(5, "workspace/changes", map[string]any{"turn": 3, "total": 1}))
		if c.ChangeSeq != 5 || c.ChangeFailureTurn != 0 || !c.Items[1].ChangeFailed {
			t.Fatal("recovery lost notice or retained failure")
		}
	}
}
