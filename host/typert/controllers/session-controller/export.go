package sessioncontroller

// session.export (dsh downloads 域 sessionLog) — bare GET download route.
// Was in host/apiproxy/session-export.go (registerSessionExport). Lives
// here in session-controller since the export endpoint is a session
// surface.

import (
	"archive/zip"
	"net/http"
	"os"
	"path/filepath"
)

// registerExport installs the GET /api/session.export route on the
// webserver. Idempotent against repeated Apply() calls (httpserver
// routes overwriting same path is OK).
func (sc *Controller) registerExport() {
	if sc.webserver == nil {
		return
	}
	sc.webserver.RegisterExact("/api/session.export", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		id := q.Get("sessionId")
		if id == "" {
			http.Error(w, "sessionId required", http.StatusBadRequest)
			return
		}
		if inc := q.Get("includeDescendants"); inc != "" && inc != "true" && inc != "false" {
			http.Error(w, "includeDescendants accepts exactly true/false", http.StatusBadRequest)
			return
		}
		if sc.persistence == nil {
			http.Error(w, "session log export is unavailable: missing session-persistence service", http.StatusInternalServerError)
			return
		}
		// 活会话先落盘（dsh flushLiveSessionLog）。
		if _, ok := sc.sessions.Get(id); ok {
			if err := sc.persistence.Checkpoint(id); err != nil {
				http.Error(w, "session log export failed to prepare the stored artifact", http.StatusInternalServerError)
				return
			}
		}
		raw, err := os.ReadFile(sc.persistence.FilePath(id))
		if err != nil {
			if os.IsNotExist(err) {
				http.Error(w, "session not found", http.StatusNotFound)
				return
			}
			http.Error(w, "session log export failed to prepare the stored artifact", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="dsh-session-`+safeSessionIDSegment(id)+`.zip"`)
		zw := zip.NewWriter(w)
		f, err := zw.Create(filepath.Base(sc.persistence.FilePath(id)))
		if err != nil {
			http.Error(w, "session log export failed to build the archive", http.StatusInternalServerError)
			return
		}
		if _, err := f.Write(raw); err != nil {
			http.Error(w, "session log export failed to build the archive", http.StatusInternalServerError)
			return
		}
		_ = zw.Close()
	})
}
