package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	workspacechanges "go-harness/deliverables/workspace-changes"
	"go-harness/infra/httpserver"
	"go-harness/tui/client"
)

type workspace struct {
	ID         string   `json:"workspaceId"`
	Path       string   `json:"path"`
	Title      string   `json:"title"`
	CreatedAt  string   `json:"createdAt"`
	SessionIDs []string `json:"sessionIds"`
}

type workspaceList struct {
	Items    []workspace `json:"items"`
	Archived []string    `json:"archivedSessionIds"`
}

type historyPage struct {
	Records []client.FollowRecord `json:"records"`
	HasMore bool                  `json:"hasMore"`
}

type desktop struct {
	win                          *mygo.Window
	store                        *client.Store
	flush                        func() error
	stop                         chan struct{}
	starting                     bool
	closed                       bool
	cwd                          string
	resume                       string
	status                       string
	focusPath                    string
	focusID                      string
	creating                     bool
	refresh                      bool
	listing                      bool
	projects                     workspaceList
	recent                       []client.SessionSummary
	search                       string
	searchOpen, searchFocus      bool
	sidebarWidth, inspectorWidth float32
	inspectorTab                 inspectorTab
	inspectorFocus               bool
	about, shortcuts             bool
	sidebar                      bool
	inspector                    bool
	workDetailsOpen              bool
	archived                     bool
	pendingOnly                  bool
	renaming                     string
	titleEdit                    string
	renameOpen                   bool
	projectHints                 map[string]string
	hintsIncludeHidden           bool
	projectPrefs                 map[string]projectPreference
	projectLimits                map[string]int
	projectDialog                *projectDialog

	input             string
	pendingComposer   *composerRequest
	positions         map[string]composerPosition
	attachments       map[string][]draftAttachment
	uploadReceipts    map[string]map[string]string
	references        referenceMenu
	slash             slashMenu
	attachmentPreview *draftImagePreview
	messageAnchorKey  string
	messageAnchor     string
	server            *httpserver.Server
	preview           *filePreview
	visiblePreview    *filePreview
	inspections       map[string]inspection
	shells            map[string]*desktopShell
	shellLoading      bool
	shellReady        bool
	shellFocus        bool
	shellInputFocused bool
	shellComposing    bool
	editorShortcuts   bool
	menuOpen          bool
	views             map[string]sessionView
	sending           map[string]bool
	submissionErrors  map[string]string
	stopping          map[string]bool
	models            []client.ModelInfo
	statePath         string
	workbench         workbenchSaver
	activity          map[string]sessionActivity
	childParents      map[string]string
	activityDirty     bool

	sideList, archivedList    ui.ListState
	pendingList, filteredList ui.ListState
	filterArchived            bool
	filterQuery, searchResult string

	composerComposing bool
	find              *bodyFind

	thread          *ui.ListState
	readingPlaces   []readingPlace
	latest          latestContent
	restoreAnchor   string
	restoreFailed   bool
	expanded        map[string]bool
	expandedTurns   map[turnGroupKey]bool
	childViews      map[childGroupKey]childExpansion
	childHover      childHover
	historyChildren []client.ChildEvent
	history         []*client.Item
	historyTiming   map[int]client.TurnTiming
	threadDisplay   transcriptDisplay
	holdTurnPlace   bool
	before          int64
	more            bool
	paging          bool
	lastID          string
	followStarted   time.Time
	changes         *workspacechanges.Service
	changeCards     map[changeKey]*changeCard
	review          *changeReview

	questionDrafts   map[*client.Ask]*questionDraft
	answering        string
	expandedApproval *client.Ask
	askID            string
	child            *childView
	goalEdit         *goalEditor
	goalBusy         map[string]bool
	jobLog           *jobLogView
	schedules        *schedulePanel
	systemSettings   *settingsPanel
	connection       *connectionPanel
	showConnect      bool
}

func newDesktop(cwd, resume string) *desktop {
	return &desktop{cwd: cwd, resume: resume, focusPath: cwd, starting: true, sidebar: true, sidebarWidth: 238, inspectorWidth: 360,
		stop: make(chan struct{}), views: make(map[string]sessionView), sending: make(map[string]bool),
		goalBusy: make(map[string]bool), stopping: make(map[string]bool), activity: make(map[string]sessionActivity), childParents: make(map[string]string),
		projectPrefs: make(map[string]projectPreference), projectLimits: make(map[string]int),
		thread: &ui.ListState{}, expanded: make(map[string]bool), expandedTurns: make(map[turnGroupKey]bool)}
}

func (a *desktop) start(t client.Transport, flush func() error) {
	a.flush = flush
	a.store = client.NewStore(t, a.cwd)
	a.store.SkipChildFollow = true
	a.store.IncludeArtifacts = true
	a.store.FollowOpenTimeout = 10 * time.Second
	if a.attachments == nil {
		a.attachments = make(map[string][]draftAttachment)
	}
	a.uploadReceipts = make(map[string]map[string]string)
	a.shells = make(map[string]*desktopShell)
	a.store.IncludeBlankSessions = true
	a.store.OnEvent = a.onHostEvent
	a.store.OnProjection = a.onProjection
	if err := a.store.Start(); err != nil {
		a.store.Close()
		a.store = nil
		a.status = err.Error()
		return
	}
	a.loadProjects()
	a.refreshSessions()
	if a.resume != "" {
		a.attach(a.resume, a.focusPath)
	}
	go a.consume(a.store)
	a.refreshConnection()
}

func (a *desktop) consume(store *client.Store) {
	tick := time.NewTicker(33 * time.Millisecond)
	defer tick.Stop()
	updates := store.Updates()
	for {
		select {
		case <-a.stop:
			return
		case first, ok := <-updates:
			if !ok {
				return
			}
			batch := []client.Update{first}
			select {
			case <-a.stop:
				return
			case <-tick.C:
			}
		drain:
			for len(batch) < 128 {
				select {
				case update, ok := <-updates:
					if !ok {
						break drain
					}
					batch = append(batch, update)
				default:
					break drain
				}
			}
			mygo.RunOnMain(func() {
				if a.closed {
					return
				}
				changed := false
				for _, update := range batch {
					changed = store.Handle(update) || changed
				}
				if a.refresh {
					a.refreshSessions()
				}
				a.observeFocus()
				if changed || a.activityDirty {
					a.activityDirty = false
					a.win.Invalidate()
				}
			})
		}
	}
}

func (a *desktop) close() {
	if a.closed {
		return
	}
	a.writeWorkbench()
	a.closed = true
	a.pendingComposer, a.positions = nil, nil
	a.workbench.finish()
	close(a.stop)
	a.closeJobLog()
	a.shutdownShells()
	if a.store != nil {
		a.store.Close()
	}
	if a.flush != nil {
		if err := a.flush(); err != nil {
			log.Printf("flush sessions: %v", err)
		}
	}
}

func (a *desktop) call(method string, payload, out any, done func(error)) {
	t := a.store.Transport()
	go func() {
		err := t.Call(method, payload, out)
		a.win.Update(func() {
			if !a.closed {
				done(err)
			}
		})
	}()
}

func (a *desktop) loadProjects() {
	var projects workspaceList
	a.call("workspace.list", map[string]any{}, &projects, func(err error) {
		if err == nil {
			a.projects = projects
			a.projectHints = nil
		} else {
			a.status = err.Error()
		}
	})
}

func (a *desktop) refreshSessions() {
	if a.listing {
		return
	}
	a.listing, a.refresh = true, false
	a.store.ListSessions(func(err error) {
		a.listing = false
		if err != nil {
			a.status = err.Error()
			return
		}
		a.recent = a.store.Sessions
		a.projectHints = nil
		if a.focusID != "" && slices.Contains(a.projects.Archived, a.focusID) {
			a.archived = true
		}
	})
}

func (a *desktop) pickFolder() {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent: a.win, Title: tr("打开项目文件夹"), DefaultPath: a.focusPath, Directory: true,
	})
	if err != nil {
		a.status = err.Error()
		return
	}
	if len(paths) == 0 {
		return
	}
	path := paths[0]
	previousID, previousPath := a.focusID, a.focusPath
	var res struct {
		Workspace workspace `json:"workspace"`
	}
	a.call("workspace.create", map[string]string{"path": path}, &res, func(err error) {
		if err != nil {
			a.status = err.Error()
			return
		}
		// A late registry response must not detach a newly selected session.
		if a.creating || a.focusID != previousID || a.focusPath != previousPath {
			a.upsertProject(res.Workspace)
			return
		}
		a.openProject(res.Workspace)
	})
}

func (a *desktop) openProject(w workspace) {
	a.upsertProject(w)
	pref := a.projectPrefs[pathKey(w.Path)]
	pref.Hidden, pref.Collapsed = false, false
	a.saveProjectPreference(w.Path, pref)
	a.pendingOnly, a.archived = false, false
	a.search = ""
	a.showProjectWelcome(w.Path)
}

func (a *desktop) showProjectWelcome(path string) {
	a.changeFocus(path)
	a.store.Detach()
	a.writeWorkbench()
}

func (a *desktop) changeFocus(path string) {
	a.rememberThread()
	a.saveInspection()
	a.hideShell()
	a.child = nil
	a.closeJobLog()
	a.schedules, a.goalEdit = nil, nil
	a.focusPath, a.focusID = path, ""
	a.projectHints = nil
	a.resetTranscript()
	a.input = ""
	a.models = nil
	a.renaming, a.askID, a.renameOpen = "", "", false
}

func (a *desktop) resetTranscript() {
	a.find = nil
	a.composerComposing = false
	a.pendingComposer = nil
	a.status, a.lastID = "", ""
	a.followStarted = time.Time{}
	a.store.Status = ""
	a.history, a.thread = nil, &ui.ListState{}
	a.latest = latestContent{}
	a.historyChildren = nil
	a.childHover = childHover{}
	a.historyTiming, a.threadDisplay = nil, transcriptDisplay{}
	a.holdTurnPlace = false
	a.expanded = make(map[string]bool)
	a.review = nil
	a.changeCards = nil
	a.preview = nil
	a.references = referenceMenu{}
	a.slash = slashMenu{}
	a.attachmentPreview = nil
	a.messageAnchorKey, a.messageAnchor = "", ""
	a.before, a.more, a.paging = 0, false, false
	a.restoreAnchor, a.restoreFailed = "", false
}

func (a *desktop) attach(id, path string) {
	if a.creating || (id == a.focusID && a.child == nil && a.store.FollowError == nil) {
		return
	}
	if path == "" {
		path = a.cwd
	}
	a.changeFocus(path)
	a.focusID = id
	a.restoreInspection(id)
	view := a.views[id]
	for _, item := range a.attachments[id] {
		if item.Thumb == nil && imageMedia(item.Name) != "" {
			a.loadThumbnail(id, item.Path, nil)
		}
	}
	a.input, a.restoreAnchor = view.Draft, view.Anchor
	a.followStarted = time.Now()
	_ = a.store.Attach(id)
	a.observeFollowOpen()
}

func (a *desktop) create(path string) {
	if a.creating {
		return
	}
	pref := a.projectPrefs[pathKey(path)]
	if path == "" || pref.Hidden {
		a.pickFolder()
		return
	}
	pref.Collapsed = false
	a.saveProjectPreference(path, pref)
	a.changeFocus(path)
	a.store.Detach()
	a.creating = true
	request := &composerRequest{}
	a.pendingComposer = request
	a.archived = false
	a.pendingOnly = false
	var workspaceID string
	for _, w := range a.projects.Items {
		if samePath(w.Path, path) {
			workspaceID = w.ID
			break
		}
	}
	a.store.NewSessionIn(path, workspaceID, func(err error) {
		a.creating = false
		if err != nil {
			a.pendingComposer = nil
			a.status = err.Error()
			return
		}
		a.focusID = a.store.Conv.ID
		request.id = a.focusID
		a.refresh = true
	})
}

func (a *desktop) conversation() *client.Conversation {
	id := a.focusID
	if a.child != nil {
		id = a.child.ref.ID
	}
	if a.store != nil && a.store.Conv != nil && id != "" && a.store.Conv.ID == id {
		return a.store.Conv
	}
	return nil
}

func (a *desktop) observeFollowOpen() {
	if a.followStarted.IsZero() {
		return
	}
	elapsed := time.Since(a.followStarted).Round(time.Millisecond)
	if err := a.store.FollowError; err != nil {
		log.Printf("打开会话失败 session=%s elapsed=%s error=%v", a.focusID, elapsed, err)
	} else if conv := a.conversation(); conv == nil || conv.Header.ID == "" {
		return
	} else if elapsed >= time.Second {
		log.Printf("打开会话首帧 session=%s elapsed=%s", a.focusID, elapsed)
	}
	a.followStarted = time.Time{}
}

func (a *desktop) observeFocus() {
	a.observeFollowOpen()
	conv := a.conversation()
	if conv == nil || conv.Header.ID == "" || a.lastID == conv.ID {
		return
	}
	a.lastID, a.before, a.more = conv.ID, conv.FirstSeq, conv.HasMore
	for _, child := range conv.Children {
		a.childParents[child.ID] = conv.ID
	}
	if a.child != nil {
		return
	}
	if conv.Header.Cwd != "" {
		a.focusPath = conv.Header.Cwd
		a.projectHints = nil
	}
	id := conv.ID
	var models []client.ModelInfo
	a.call("session.models", map[string]string{"sessionId": id}, &models, func(err error) {
		if err == nil && a.focusID == id {
			a.models = models
		}
	})
}

func submissionFailure(err error, prepared bool) string {
	if hint := client.AdmissionHint(err); hint != "" {
		return hint
	}
	var remote *client.RemoteError
	if prepared && !errors.As(err, &remote) {
		return fmt.Sprintf(tr("未确认是否受理，请先核对会话记录，避免重复发送。%v"), err)
	}
	return fmt.Sprintf(tr("发送失败：%v"), err)
}

func (a *desktop) submit(mode string) {
	if a.child != nil {
		a.promptChild(mode)
		return
	}
	conv := a.conversation()
	text := strings.TrimSpace(a.input)
	if conv == nil || conv.Header.ID == "" || (text == "" && len(a.attachments[conv.ID]) == 0) || a.sending[conv.ID] {
		return
	}
	id := conv.ID
	original := a.input
	if a.isComposerCommand(text) && len(a.attachments[id]) == 0 {
		a.slash.skill = ""
		a.store.Execute(text)
		a.input = ""
		a.trackDraft()
		return
	}
	if a.stopping[id] {
		return
	}
	delete(a.submissionErrors, id)
	a.sending[id] = true
	a.status = ""
	items := slices.Clone(a.attachments[id])
	receipts := make(map[string]string)
	maps.Copy(receipts, a.uploadReceipts[id])
	port := 0
	if a.server != nil {
		port = a.server.Port()
	}
	// Store queues the completion only after preparation and RPC return.
	prepared := false
	a.store.SubmitContent(id, mode, func() ([]client.PromptPart, error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-a.stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		parts, err := preparePrompt(ctx, port, id, text, items, receipts)
		prepared = err == nil
		return parts, err
	}, func(err error) {
		delete(a.sending, id)
		if err != nil {
			var remote *client.RemoteError
			if errors.As(err, &remote) && remote.Code == "session/attachment-invalid" {
				clear(receipts)
			}
			a.uploadReceipts[id] = receipts
			if a.submissionErrors == nil {
				a.submissionErrors = make(map[string]string)
			}
			a.submissionErrors[id] = submissionFailure(err, prepared)
			return
		}
		delete(a.uploadReceipts, id)
		for _, item := range items {
			a.discardAttachment(item)
		}
		delete(a.attachments, id)
		a.clearSentDraft(id, original)
		a.refresh = true
	})
}

func (a *desktop) loadEarlier() { a.loadHistoryPage(nil) }

func (a *desktop) loadHistoryPage(owner *bodyFind) {
	conv := a.conversation()
	if conv == nil || a.paging || !a.more || a.before <= 0 {
		return
	}
	id, before, list := conv.ID, a.before, a.thread
	a.paging = true
	var page historyPage
	address := map[string]string{"kind": "session", "sessionId": id}
	if a.child != nil {
		address = a.child.scope(a.focusID)
		address["kind"] = "subagent"
	}
	req := map[string]any{"address": address, "beforeSeq": before, "maxMessages": 100}
	a.call("session/page", req, &page, func(err error) {
		if a.thread != list || a.conversation() != conv {
			return
		}
		a.paging = false
		if owner != nil && !owner.acceptPage(a.find, before, page, err) {
			return
		}
		if err != nil {
			a.restoreFailed = a.restoreAnchor != ""
			a.status = err.Error()
			return
		}
		if len(page.Records) > 0 && page.Records[0].Event.Seq >= before {
			a.restoreFailed = a.restoreAnchor != ""
			a.more = false
			return
		}
		a.restoreFailed = false
		a.more = page.HasMore && len(page.Records) > 0
		if len(page.Records) == 0 {
			return
		}
		older := client.NewConversation(id)
		older.IncludeArtifacts = conv.IncludeArtifacts
		for _, r := range page.Records {
			if r.Event.Seq < before {
				older.Apply(r.Event)
			}
		}
		a.before = page.Records[0].Event.Seq
		a.historyChildren = slices.Concat(older.ChildEvents, a.historyChildren)
		a.history = slices.Concat(older.Items, a.history)
		if a.historyTiming == nil {
			a.historyTiming = make(map[int]client.TurnTiming)
		}
		for turn, timing := range older.TurnTimings {
			a.historyTiming[turn] = mergeTurnTiming(timing, a.historyTiming[turn])
		}
		a.threadDisplay = transcriptDisplay{}
	})
}

func (a *desktop) activeAsk() *client.Ask {
	if a.child != nil {
		return a.pending(a.focusID, func(ask *client.Ask) bool { return ask.AgentID == a.child.ref.ID })
	}
	if ask := a.pending(a.focusID, func(ask *client.Ask) bool { return ask.EventID == a.askID }); ask != nil {
		return ask
	}
	return a.pending(a.focusID, func(*client.Ask) bool { return true })
}

func (a *desktop) stopTurn(conv *client.Conversation) {
	id := conv.ID
	if !conv.Running || a.stopping[id] {
		return
	}
	a.stopping[id] = true
	a.call("session.cancel", map[string]string{"sessionId": id}, nil, func(err error) {
		if err != nil {
			delete(a.stopping, id)
			a.status = tr("停止失败：") + err.Error()
		}
	})
}

func (a *desktop) renameSession() {
	id, title := a.renaming, strings.TrimSpace(a.titleEdit)
	if id == "" || title == "" {
		return
	}
	a.renaming, a.renameOpen = "", false
	a.call("session.rename", map[string]string{"sessionId": id, "title": title}, nil, func(err error) {
		if err != nil {
			a.status = tr("重命名失败：") + err.Error()
			return
		}
		if conv := a.conversation(); conv != nil && conv.ID == id {
			conv.Title = title
		}
		a.refreshSessions()
	})
}

func (a *desktop) answer(ask *client.Ask, value any) {
	if a.answering != "" {
		return
	}
	a.answering = ask.EventID
	a.store.ResolveAsk(ask, value, func(err error) {
		a.answering = ""
		if err != nil && a.askSession(ask) == a.focusID && (a.child == nil || a.child.ref.ID == ask.AgentID) {
			a.status = err.Error()
		}
	})
}

func (a *desktop) archiveSession(id string, running bool) {
	if a.sessionBusy(id, running) {
		return
	}
	method := "workspace.archiveSession"
	alreadyArchived := slices.Contains(a.projects.Archived, id)
	if alreadyArchived {
		method = "workspace.unarchiveSession"
	}
	var res struct {
		Archived []string `json:"archivedSessionIds"`
	}
	a.call(method, map[string]string{"sessionId": id}, &res, func(err error) {
		if err != nil {
			a.status = err.Error()
			return
		}
		a.projects.Archived = res.Archived
		a.forgetComposer(id)
		if alreadyArchived {
			return
		}
		if a.focusID == id {
			a.store.Detach()
			a.changeFocus(a.focusPath)
		}
	})
}

func samePath(a, b string) bool {
	return pathKey(a) == pathKey(b)
}

func pathKey(path string) string {
	if path == "" {
		return ""
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

func displayReason(req client.ApprovalRequest) string {
	if reason := req.DisplayReason["zh-CN"]; reason != "" {
		return reason
	}
	return req.Reason
}
