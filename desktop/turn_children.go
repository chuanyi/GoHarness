package main

import (
	"slices"

	"go-harness/tui/client"
	"go-harness/util/wire"
)

type childStatus int

const (
	childFailed childStatus = iota
	childCancelled
	childRunning
	childUnknown
	childCompleted
)

type turnChild struct {
	ref    client.ChildRef
	turn   int
	status childStatus
	// Live activity can refine an unfinished or continuable child.
	live bool
}
type workflowSlot struct {
	run string
	seq int
}
type workflowCall struct {
	turn, step int
	id         string
}

// Resolve after concatenating history and snapshot, never by label, timestamp
// or the turn active when a background child finishes.
func (a *desktop) turnChildren(c *client.Conversation) map[string]turnChild {
	found := map[string]turnChild{}
	if len(c.Children) == 0 {
		return found
	}
	calls := map[workflowCall]bool{}
	runs := map[string]int{}
	ended := map[string]bool{}
	starts := map[workflowSlot]string{}
	outcomes := map[workflowSlot]string{}
	active := 0
	bind := func(run string, turn int) {
		if run == "" || turn <= 0 {
			return
		}
		if prev, ok := runs[run]; ok && prev != turn {
			turn = 0
		}
		runs[run] = turn
	}
	add := func(id string, t turnChild) {
		if id == "" || t.turn <= 0 {
			return
		}
		if old, ok := found[id]; ok && old != t {
			t = turnChild{}
		}
		found[id] = t
	}
	for _, page := range [][]client.ChildEvent{a.historyChildren, c.ChildEvents} {
		for _, e := range page {
			slot := workflowSlot{e.RunID, e.Seq}
			switch e.Kind {
			case "turn/start":
				active = e.Turn
			case "turn/end":
				active = 0
			case "tool/result":
				delete(calls, workflowCall{e.Turn, e.Step, e.CallID})
				bind(e.RunID, e.Turn)
			case "subagent/result":
				switch e.Outcome {
				case "foreground":
					add(e.ChildID, turnChild{turn: e.Turn, status: childCompleted})
				case "continuable":
					add(e.ChildID, turnChild{turn: e.Turn, status: childUnknown, live: true})
				}
			case "tool/call":
				calls[workflowCall{e.Turn, e.Step, e.CallID}] = true
			case "tool-workflow/run-start":
				// OnIssued runs inside the parent workflow call, before worker dispatch.
				if active > 0 {
					for call := range calls {
						if call.turn == active {
							bind(e.RunID, active)
							break
						}
					}
				}
			case "tool-workflow/run-end":
				ended[e.RunID] = true
			case "tool-workflow/agent-start":
				if e.RunID != "" && e.Seq > 0 && e.ChildID != "" {
					if prev, ok := starts[slot]; ok && prev != e.ChildID {
						starts[slot] = ""
					} else {
						starts[slot] = e.ChildID
					}
				}
			case "tool-workflow/agent-end":
				if prev, ok := outcomes[slot]; ok && prev != e.Outcome {
					outcomes[slot] = ""
				} else {
					outcomes[slot] = e.Outcome
				}
			}
		}
	}
	for slot, id := range starts {
		t := turnChild{turn: runs[slot.run], status: childUnknown}
		outcome, hasEnd := outcomes[slot]
		switch outcome {
		case "completed":
			t.status = childCompleted
		case "failed":
			t.status = childFailed
		case wire.Canceled:
			t.status = childCancelled
		default:
			t.live = !hasEnd && !ended[slot.run]
			// A turn/start on an older page is absent from c.Running.
			if t.live && active > 0 && active == t.turn {
				t.status = childRunning
			}
		}
		add(id, t)
	}
	return found
}

// One anchor per turn even when process details are expanded.
func (a *desktop) assignChildren(c *client.Conversation, rows []transcriptRow) {
	if len(c.Children) == 0 {
		return
	}
	anchors := map[int]int{}
	for i, row := range rows {
		if row.group != nil {
			anchors[a.threadItem(c, row.group.end-1).Turn] = i
		} else if it := row.item; it.Tool != nil && (it.Tool.Name == "workflow" || it.Tool.Name == "subagent") {
			if _, ok := anchors[it.Turn]; !ok {
				anchors[it.Turn] = i
			}
		}
	}
	tasks := a.turnChildren(c)
	for _, r := range c.Children {
		t := tasks[r.ID]
		i, ok := anchors[t.turn]
		if !ok || t.turn <= 0 {
			continue
		}
		t.ref = r
		rows[i].children = append(rows[i].children, t)
		delete(tasks, r.ID)
	}
}

func (a *desktop) orderedChildren(tasks []turnChild, preview bool) []turnChild {
	out := slices.Clone(tasks)
	for i, t := range out {
		if !t.live {
			continue
		}
		s := a.activity[t.ref.ID]
		switch {
		case s.running:
			out[i].status = childRunning
		case s.failure != "":
			out[i].status = childFailed
		case s.known:
			out[i].status = childUnknown
		}
	}
	slices.SortStableFunc(out, func(a, b turnChild) int { return int(a.status) - int(b.status) })
	if preview && len(out) > 3 && out[2].status < childRunning {
		for i := 3; i < len(out); i++ {
			if out[i].status == childRunning {
				t := out[i]
				copy(out[3:i+1], out[2:i])
				out[2] = t
				break
			}
		}
	}
	return out
}
