// Package uideliverables is the Go port of the host half of
// @deepseek-ai/dsh-client-ui-deliverables: the Web file-reference prompt
// section and the authenticated deliverables routes the browser half reads
// — desktop metadata, a turn's change summary and per-file comparison, and
// the native open of declared or changed files.
//
// go-harness has no Host desktop opener (session.canOpenWorkspacePath is
// false), so /api/present.host reports available:false and both open routes
// answer 409 after validating their coordinates, exactly as dsh does on a
// Host whose desktop cannot open paths. The browser then offers only the
// in-app preview.
package uideliverables

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"

	"gocordis/cordis"
	"gocordis/loader"

	systemprompt "go-harness/core/system-prompt"
	workspacechanges "go-harness/deliverables/workspace-changes"
	gateway "go-harness/host/typert/gateway"
	"go-harness/infra/httpserver"
)

// Route paths (dsh PRESENT_HOST_PATH / PRESENT_OPEN_PATH / CHANGED_FILES_PATH /
// CHANGES_DIFF_PATH / CHANGES_OPEN_PATH).
const (
	PresentHostPath  = "/api/present.host"
	PresentOpenPath  = "/api/present.open"
	ChangedFilesPath = "/api/changes.summary"
	ChangesDiffPath  = "/api/changes.diff"
	ChangesOpenPath  = "/api/changes.open"
)

// filePromptSection is the dsh FILE_REFERENCE_PROMPT, verbatim.
const filePromptSection = "Prefer showing the primary results within your final response alongside a brief explanation. " +
	"Use ![Description](<path/to/image.png>) when an image supports an explanation or comparison. Use [Description](<path/to/image.png>) when referring to an image or listing files. Enclose Markdown file destinations in angle brackets, especially paths containing spaces. " +
	"Do not call present just to list edited source files, or run commands to check whether a diff view will appear. " +
	"Use present when a separate file card helps the user open the complete deliverable, including images, Office documents, spreadsheets, and slide decks. Each presented file adds a card below the reply, with preview and native-open actions. " +
	"Avoid repeating results already shown inline unless the separate card adds useful access. " +
	"Outside commands, configuration expressions, and code blocks, link every mention of an existing file, including repeats and tables, to its full path relative to the working directory or absolute; append #L24 or #L24-L30 to the target for known lines. " +
	"Use the filename or a clear alias as the label, adding only enough parent directories to distinguish files; keep full paths out of labels. Default to the name alone; when precise locations matter, append :24 or :24–30, with no # or L in the line suffix."

// SectionName is the prompt section name (dsh ui:deliverable-file-references).
const SectionName = "ui:deliverable-file-references"

// Changes is the workspace-changes surface the routes serve.
type Changes interface {
	Summary(sessionID string, seq int64) (workspacechanges.Summary, bool)
	Diff(r *http.Request, sessionID string, seq int64, index int) (*workspacechanges.FileDiff, error)
}

type serviceChanges struct{ svc *workspacechanges.Service }

func (s serviceChanges) Summary(id string, seq int64) (workspacechanges.Summary, bool) {
	return s.svc.Summary(id, seq)
}

func (s serviceChanges) Diff(r *http.Request, id string, seq int64, index int) (*workspacechanges.FileDiff, error) {
	return s.svc.Diff(r.Context(), id, seq, index)
}

// Routes holds the route dependencies.
type Routes struct {
	Authorize func(r *http.Request, route string) bool
	Changes   Changes
	// DesktopAvailable reports whether the Host can open native paths.
	DesktopAvailable func() bool
}

// presentedHost is dsh PresentedHost.
type presentedHost struct {
	Name        string  `json:"name"`
	Available   bool    `json:"available"`
	FileManager *string `json:"fileManager"`
}

func nativeFileManager() *string {
	var fm string
	switch runtime.GOOS {
	case "darwin":
		fm = "finder"
	case "windows":
		fm = "explorer"
	case "linux":
		fm = "directory"
	default:
		return nil
	}
	return &fm
}

var numeric = regexp.MustCompile(`^\d+$`)

// maxSafeInteger is JavaScript Number.MAX_SAFE_INTEGER.
const maxSafeInteger = 1<<53 - 1

func coordinate(values map[string][]string, key string) (int64, bool) {
	v, ok := values[key]
	if !ok || len(v) == 0 || !numeric.MatchString(v[0]) {
		return 0, false
	}
	n, err := strconv.ParseInt(v[0], 10, 64)
	if err != nil || n > maxSafeInteger {
		return 0, false
	}
	return n, true
}

func text(w http.ResponseWriter, status int, body string) {
	w.Header().Set("content-type", "text/plain;charset=UTF-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func jsonReply(w http.ResponseWriter, v any) {
	w.Header().Set("content-type", "application/json")
	w.Header().Set("cache-control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// guard applies the method set and the /api trust fence.
func (rt *Routes) guard(route string, methods []string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		allowed := false
		for _, m := range methods {
			if r.Method == m {
				allowed = true
			}
		}
		if !allowed {
			text(w, http.StatusMethodNotAllowed, "Method not allowed.")
			return
		}
		if rt.Authorize != nil && !rt.Authorize(r, route) {
			text(w, http.StatusForbidden, "Forbidden.")
			return
		}
		h(w, r)
	}
}

// Handlers returns the five routes by path.
func (rt *Routes) Handlers() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		PresentHostPath:  rt.guard("present.host", []string{http.MethodGet}, rt.presentHost),
		ChangedFilesPath: rt.guard("changes.summary", []string{http.MethodGet}, rt.changesSummary),
		PresentOpenPath:  rt.guard("present.open", []string{http.MethodGet, http.MethodPost}, rt.presentOpen),
		ChangesOpenPath:  rt.guard("changes.open", []string{http.MethodGet, http.MethodPost}, rt.changesOpen),
		ChangesDiffPath:  rt.guard("changes.diff", []string{http.MethodGet}, rt.changesDiff),
	}
}

func (rt *Routes) desktop() bool { return rt.DesktopAvailable != nil && rt.DesktopAvailable() }

func (rt *Routes) presentHost(w http.ResponseWriter, _ *http.Request) {
	name, _ := os.Hostname()
	fm := nativeFileManager()
	jsonReply(w, presentedHost{Name: name, Available: fm != nil && rt.desktop(), FileManager: fm})
}

// changesSummary serves the summary one workspace/changes event announced,
// without the Host working directory; 404 once the Host no longer serves it.
func (rt *Routes) changesSummary(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("sessionId")
	seq, ok := coordinate(q, "seq")
	if id == "" || !ok {
		text(w, http.StatusBadRequest, "Invalid change summary coordinates.")
		return
	}
	s, found := rt.Changes.Summary(id, seq)
	if !found {
		text(w, http.StatusNotFound, "Change summary unavailable.")
		return
	}
	jsonReply(w, map[string]any{"turn": s.Turn, "files": s.Files, "total": s.Total, "added": s.Added, "deleted": s.Deleted})
}

func changedFileCoordinates(r *http.Request) (string, int64, int, bool) {
	q := r.URL.Query()
	id := q.Get("sessionId")
	seq, okSeq := coordinate(q, "seq")
	index, okIndex := coordinate(q, "index")
	if id == "" || !okSeq || !okIndex {
		return "", 0, 0, false
	}
	return id, seq, int(index), true
}

// changesDiff serves one listed file's comparison; 404 once the Host no
// longer serves the summary or the index names no file.
func (rt *Routes) changesDiff(w http.ResponseWriter, r *http.Request) {
	id, seq, index, ok := changedFileCoordinates(r)
	if !ok {
		text(w, http.StatusBadRequest, "Invalid changed file coordinates.")
		return
	}
	d, err := rt.Changes.Diff(r, id, seq, index)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		text(w, status, "Change comparison unavailable.")
		return
	}
	if d == nil {
		text(w, http.StatusNotFound, "Change comparison unavailable.")
		return
	}
	jsonReply(w, d.Wire())
}

func validAction(r *http.Request) bool {
	a := r.URL.Query().Get("action")
	return a == "" || a == "open" || a == "reveal"
}

// presentOpen opens a declared file on the Host desktop (dsh
// handlePresentOpen); without a desktop it answers 409.
func (rt *Routes) presentOpen(w http.ResponseWriter, r *http.Request) {
	if !validAction(r) {
		text(w, http.StatusBadRequest, "Invalid file action.")
		return
	}
	if _, _, _, ok := changedFileCoordinates(r); !ok {
		text(w, http.StatusBadRequest, "Invalid Presented file coordinates.")
		return
	}
	if !rt.desktop() {
		text(w, http.StatusConflict, "Host desktop unavailable.")
		return
	}
	text(w, http.StatusNotImplemented, "Host desktop opener is not available.")
}

// changesOpen opens a changed file on the Host desktop (dsh
// handleChangesOpen); without a desktop it answers 409.
func (rt *Routes) changesOpen(w http.ResponseWriter, r *http.Request) {
	if !validAction(r) {
		text(w, http.StatusBadRequest, "Invalid file action.")
		return
	}
	if _, _, _, ok := changedFileCoordinates(r); !ok {
		text(w, http.StatusBadRequest, "Invalid changed file coordinates.")
		return
	}
	if !rt.desktop() {
		text(w, http.StatusConflict, "Host desktop unavailable.")
		return
	}
	text(w, http.StatusNotImplemented, "Host desktop opener is not available.")
}

// Plugin mounts the prompt section and the routes.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "ui-deliverables",
		Inject: []string{"systemPrompt", "typertGateway", "webServer", workspacechanges.ServiceName},
		Apply: func(ctx *cordis.Context, _ any) error {
			sp, ok := cordis.GetAs[*systemprompt.SystemPrompt](ctx, "systemPrompt")
			if !ok {
				return errors.New("ui-deliverables: systemPrompt service missing")
			}
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return errors.New("ui-deliverables: typertGateway service missing")
			}
			ws, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer")
			if !ok {
				return errors.New("ui-deliverables: webServer service missing")
			}
			changes, ok := cordis.GetAs[*workspacechanges.Service](ctx, workspacechanges.ServiceName)
			if !ok {
				return errors.New("ui-deliverables: workspaceChanges service missing")
			}
			routes := &Routes{
				Authorize:        func(r *http.Request, route string) bool { return g.Authorized(r, route) == nil },
				Changes:          serviceChanges{changes},
				DesktopAvailable: func() bool { return false },
			}
			for path, h := range routes.Handlers() {
				ws.RegisterExact(path, h)
			}
			dispose, err := sp.Section(SectionName, filePromptSection)
			if err != nil {
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					dispose()
					return nil
				}, nil
			})
		},
	}
}

func init() { loader.Register("ui-deliverables", Plugin()) }
