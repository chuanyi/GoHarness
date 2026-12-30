package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"go-harness/tui/client"
	"go-harness/util/atomicfile"
)

type sessionView struct {
	Draft  string  `json:"draft,omitempty"`
	Anchor string  `json:"anchor,omitempty"`
	Inset  float64 `json:"inset,omitempty"`
}

type workbenchState struct {
	NoProject      bool                         `json:"noProject,omitempty"`
	SidebarWidth   float32                      `json:"sidebarWidth,omitempty"`
	InspectorWidth float32                      `json:"inspectorWidth,omitempty"`
	InspectorTab   inspectorTab                 `json:"inspectorTab,omitempty"`
	Attachments    map[string][]draftAttachment `json:"attachments,omitempty"`
	SessionID      string                       `json:"sessionId,omitempty"`
	Path           string                       `json:"path,omitempty"`
	Views          map[string]sessionView       `json:"views,omitempty"`
	ProjectPath    string                       `json:"projectPath,omitempty"`
	Projects       map[string]projectPreference `json:"projects,omitempty"`
}

func (a *desktop) readWorkbench(home string) {
	a.statePath = filepath.Join(home, "desktop-workbench.json")
	data, err := os.ReadFile(a.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var state workbenchState
	if err == nil {
		err = json.Unmarshal(data, &state)
	}
	if err != nil {
		log.Printf("desktop workbench: %v", err)
		return
	}
	if state.Views != nil {
		a.views = state.Views
	}
	if state.Projects != nil {
		a.projectPrefs = state.Projects
	}

	a.attachments = state.Attachments
	if state.SidebarWidth > 0 {
		a.sidebarWidth = min(max(state.SidebarWidth, 190), 312)
	}
	if state.InspectorWidth > 0 {
		a.inspectorWidth = max(state.InspectorWidth, 300)
	}
	switch state.InspectorTab {
	case inspectorFiles, inspectorChanges, inspectorShell:
		a.inspectorTab = state.InspectorTab
	}
	if a.resume == "" {
		a.resume = state.SessionID
		if a.resume != "" {
			if state.Path != "" {
				a.focusPath = state.Path
			}
		} else if state.NoProject {
			a.focusPath = ""
		} else {
			// Pre-UX-04B configurations could select a project without updating Path.
			a.focusPath = ""
			for _, p := range []string{state.ProjectPath, state.Path, a.cwd} {
				if p != "" && !a.projectPrefs[pathKey(p)].Hidden {
					if info, err := os.Stat(p); err == nil && info.IsDir() {
						a.focusPath = p
						break
					}
				}
			}
		}
	}
}

// Only the UI thread touches drafts, timers and the queue's sending end.
// The writer receives immutable JSON and keeps at most one pending snapshot.
type workbenchSaver struct {
	timer      *time.Timer
	generation uint64
	pending    chan []byte
	done       chan struct{}
}

func (s *workbenchSaver) cancel() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
		s.generation++ // A fired timer may already have posted a UI callback.
	}
}

func (s *workbenchSaver) enqueue(path string, data []byte) {
	if s.pending == nil {
		s.pending = make(chan []byte, 1)
		s.done = make(chan struct{})
		go func() {
			defer close(s.done)
			for snapshot := range s.pending {
				if err := atomicfile.WriteFile(path, snapshot); err != nil {
					log.Printf("save desktop workbench: %v", err)
				}
			}
		}()
	}
	// A newer complete snapshot supersedes any queued one.
	select {
	case <-s.pending:
	default:
	}
	s.pending <- data
}

func (s *workbenchSaver) finish() {
	s.cancel()
	if s.pending != nil {
		close(s.pending)
		<-s.done
	}
}

func (a *desktop) setDraft(id, text string) {
	v := a.views[id]
	if v.Draft != text {
		delete(a.positions, id)
	}
	v.Draft = text
	if v == (sessionView{}) {
		delete(a.views, id)
	} else {
		a.views[id] = v
	}
}

func (a *desktop) trackDraft() {
	if a.closed || a.child != nil || a.focusID == "" || a.views[a.focusID].Draft == a.input {
		return
	}
	a.setDraft(a.focusID, a.input)
	if a.input == "" {
		a.saveWorkbench()
		return
	}
	if a.statePath == "" {
		return
	}
	a.workbench.debounce(a.win.Update, a.saveWorkbench)
}

func (s *workbenchSaver) debounce(post func(func()), save func()) {
	s.cancel()
	generation := s.generation
	s.timer = time.AfterFunc(500*time.Millisecond, func() {
		post(func() {
			if generation == s.generation {
				save()
			}
		})
	})
}

func (a *desktop) clearSentDraft(id, original string) {
	if a.focusID == id && a.child == nil {
		if a.input != original {
			return
		}
		a.input = ""
		a.slash.skill = ""
	} else if a.views[id].Draft != original {
		return
	}
	a.setDraft(id, "")
	a.saveWorkbench()
}

func (a *desktop) writeWorkbench() {
	a.captureThread()
	a.saveWorkbench()
}

func (a *desktop) saveWorkbench() {
	a.workbench.cancel()
	if a.closed || a.statePath == "" || a.store == nil {
		return
	}
	data, err := json.Marshal(workbenchState{SessionID: a.focusID, Path: a.focusPath, Views: a.views,
		NoProject: a.focusPath == "", ProjectPath: a.newChatPath(), Projects: a.projectPrefs, Attachments: a.attachments,
		SidebarWidth: a.sidebarWidth, InspectorWidth: a.inspectorWidth, InspectorTab: a.inspectorTab})
	if err != nil {
		log.Printf("save desktop workbench: %v", err)
		return
	}
	a.workbench.enqueue(a.statePath, data)
}

func (a *desktop) rememberThread() {
	// Do not let typing in the next session postpone this draft.
	dirty := a.workbench.timer != nil || (a.child == nil && a.views[a.focusID].Draft != a.input)
	a.captureThread()
	if a.child == nil && a.restoreAnchor == "" && a.thread != nil {
		a.saveReadingPlace()
	}
	if dirty {
		a.saveWorkbench()
	}
}

// ListState owns the exact inset of a partially visible row. Bound the
// retained layouts and keep the durable event anchor as the fallback.
type readingPlace struct {
	id     string
	index  int
	key    string
	list   *ui.ListState
	latest latestContent
}

func (a *desktop) takeReadingPlace(id string) readingPlace {
	for i, place := range a.readingPlaces {
		if place.id == id {
			a.readingPlaces = slices.Delete(a.readingPlaces, i, i+1)
			return place
		}
	}
	return readingPlace{}
}

func (a *desktop) saveReadingPlace() {
	first, _ := a.thread.Visible()
	anchor, _, ok := a.thread.Anchor()
	if !ok || anchor == nil {
		return
	}
	a.takeReadingPlace(a.focusID)
	key, _ := anchor.(string)
	if a.thread.AtEnd() || (a.views[a.focusID].Anchor == "" && !strings.HasPrefix(key, "l")) {
		return
	}
	const limit = 8
	if len(a.readingPlaces) >= limit {
		a.readingPlaces = slices.Delete(a.readingPlaces, 0, 1)
	}
	a.readingPlaces = append(a.readingPlaces, readingPlace{id: a.focusID, index: first, key: key, list: a.thread, latest: a.latest})
	a.thread.Key = nil // release the closure over the old transcript
}

func (a *desktop) captureThread() {
	if a.focusID == "" || a.child != nil {
		return
	}
	view := a.views[a.focusID]
	view.Draft = a.input
	if conv := a.conversation(); conv != nil && a.lastID == conv.ID && a.restoreAnchor == "" {
		// Use the key from the completed layout. An earlier page may
		// already have changed the indexes in transcriptRows.
		if anchor, inset, ok := a.thread.Anchor(); ok {
			view.Anchor, view.Inset = "", 0
			if !a.thread.AtEnd() {
				key, _ := anchor.(string)
				if strings.HasPrefix(key, "turn:") {
					for _, r := range a.transcriptRows(conv) {
						if r.group != nil && r.key() == key {
							key = r.group.anchor
							break
						}
					}
				}
				if strings.HasPrefix(key, "e") {
					view.Anchor, view.Inset = key, inset
				}
			}
		}
	}
	if view == (sessionView{}) {
		delete(a.views, a.focusID)
	} else {
		a.views[a.focusID] = view
	}
}

func (a *desktop) threadItem(conv *client.Conversation, i int) *client.Item {
	if i < len(a.history) {
		return a.history[i]
	}
	return conv.Items[i-len(a.history)]
}

func (a *desktop) restoreThread(conv *client.Conversation, rows []transcriptRow) {
	if a.restoreAnchor == "" {
		// A live block has no durable event key. Match only in memory, also
		// accepting the same turn/step/block if it finished while away.
		if a.child == nil && len(rows) > 0 {
			place := a.takeReadingPlace(conv.ID)
			if strings.HasPrefix(place.key, "l") && place.index < len(rows) {
				row := rows[place.index]
				if row.key() == place.key || completedLiveBlock(row.item, place.key) {
					a.latest = place.latest
					a.thread = place.list
				}
			}
		}
		return
	}
	// While waiting for older pages the list shows the recent snapshot.
	// A user who starts reading it supersedes the saved location.
	if a.thread.Scrolled() {
		a.restoreAnchor = ""
		a.takeReadingPlace(a.focusID)
		return
	}
	if a.paging || a.restoreFailed {
		return
	}
	for i, row := range rows {
		found := row.key() == a.restoreAnchor
		if row.group != nil && !a.expandedTurns[row.group.key] {
			for j := row.group.first; j < row.group.end; j++ {
				item := a.threadItem(conv, j)
				if item.Key == a.restoreAnchor && row.group.hides(item) {
					found = true
					break
				}
			}
		}
		if found {
			// Only reuse measured layout for the same row at the same index.
			place := a.takeReadingPlace(a.focusID)
			a.latest = place.latest
			if a.thread.Key == nil && place.list != nil && place.index == i && place.key == row.key() {
				a.thread = place.list
			} else {
				a.thread.ScrollToInset(i, a.views[a.focusID].Inset)
			}
			a.restoreAnchor = ""
			return
		}
	}
	// Only fetch pages that can contain the saved event. A deleted or
	// obsolete key must not cause a scan through the entire history.
	if seq, valid := transcriptEventSeq(a.restoreAnchor); valid && seq > 0 && a.more && seq < a.before {
		a.loadEarlier()
		return
	}
	a.thread.ScrollTo(0, ui.Start)
	a.restoreAnchor = ""
}

type sessionActivity struct {
	running bool
	known   bool
	failure string
}

func (a *desktop) onHostEvent(f client.EventFrame) {
	switch f.Event {
	case "schedule/changed":
		if p := a.schedules; p != nil {
			a.loadSchedules(p)
		}
	case "api-session/added", "api-session/removed":
		a.refresh = true
		if f.Event == "api-session/removed" && len(f.Args) > 0 {
			var id string
			if json.Unmarshal(f.Args[0], &id) == nil {
				a.forgetComposer(id)
				for k := range a.childViews {
					if k.session == id {
						delete(a.childViews, k)
					}
				}
				delete(a.activity, id)
				delete(a.childParents, id)
			}
		}
	case "api-session/status", "api-session/error":
		var id string
		if len(f.Args) != 2 || json.Unmarshal(f.Args[0], &id) != nil || id == "" {
			return
		}
		state := a.activity[id]
		if f.Event == "api-session/error" {
			// agent-loop also emits this notice for a canceled turn.
			// Leave the outcome to turn/end and preserve any actual failure.
			var message string
			if json.Unmarshal(f.Args[1], &message) == nil && message != "turn canceled" {
				state.failure = message
			}
		} else if json.Unmarshal(f.Args[1], &state.running) == nil {
			state.known = true
			if state.running {
				state.failure = ""
			} else {
				delete(a.stopping, id)
				a.refresh = true
			}
		}
		a.activity[id] = state
		a.activityDirty = true
	}
}

func (a *desktop) onProjection(f client.ProjectionFrame) {
	if f.Key == "title" {
		a.refresh = true
		return
	}
	if f.Key != "subagentCatalog" {
		return
	}
	conv := client.NewConversation(f.SessionID)
	conv.ApplyProjection(f.Key, f.Value)
	for _, child := range conv.Children {
		a.childParents[child.ID] = f.SessionID
	}
	a.activityDirty = true
}

func (a *desktop) askSession(ask *client.Ask) string {
	id := ask.AgentID
	for range len(a.childParents) {
		parent := a.childParents[id]
		if parent == "" {
			break
		}
		id = parent
	}
	return id
}

func (a *desktop) pending(id string, f func(*client.Ask) bool) *client.Ask {
	if a.store == nil || id == "" {
		return nil
	}
	i := slices.IndexFunc(a.store.Asks, func(ask *client.Ask) bool { return a.askSession(ask) == id && f(ask) })
	if i < 0 {
		return nil
	}
	return a.store.Asks[i]
}

func completedLiveBlock(item *client.Item, liveKey string) bool {
	if item == nil || item.Kind != client.ItemAssistant || item.Streaming {
		return false
	}
	_, block, ok := strings.Cut(item.Key, ".")
	return ok && liveKey == fmt.Sprintf("l%d.%d.%s", item.Turn, item.Step, block)
}
