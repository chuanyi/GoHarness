package client

import "encoding/json"

// ChildEvent retains only the join keys, never arguments or child output.
// Matching happens after pages are joined: a run can span multiple pages.
type ChildEvent struct {
	Kind                            string
	Turn, Step, Seq                 int
	CallID, RunID, ChildID, Outcome string
}

func (c *Conversation) recordChildEvent(ev Event) {
	switch ev.Type {
	case "turn/start", "turn/end", "tool-workflow/run-start", "tool-workflow/run-end", "tool-workflow/agent-start", "tool-workflow/agent-end":
		var e ChildEvent
		if json.Unmarshal(ev.Data, &e) != nil {
			return
		}
		e.Kind = ev.Type
		c.ChildEvents = append(c.ChildEvents, e)
	}
}

// A job ID alone does not identify a child. Only use explicit local IDs,
// which the desktop also checks against the parent's child catalog.
func (c *Conversation) recordChildResult(it *Item, failed bool) {
	var v struct{ Kind, RunID, SubagentID string }
	if !failed && json.Unmarshal(it.Tool.Value, &v) != nil {
		v.Kind, v.RunID, v.SubagentID = "", "", ""
	}
	e := ChildEvent{Kind: "tool/result", Turn: it.Turn, Step: it.Step, CallID: it.Tool.CallID}
	if it.Tool.Name == "workflow" {
		e.RunID = v.RunID
	} else {
		e.Kind = "subagent/result"
		e.Outcome = v.Kind
		switch v.Kind {
		case "foreground":
			e.ChildID = v.RunID
		case "continuable":
			e.ChildID = v.SubagentID
		default:
			return
		}
	}
	c.ChildEvents = append(c.ChildEvents, e)
}
