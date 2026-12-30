package tuihost

import (
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"

	gotui "github.com/grindlemire/go-tui"

	"go-harness/tui/client"
	"go-harness/tui/view"
)

// Run starts the full-screen terminal UI and blocks until the user quits.
func (h *Host) Run(opts RunOptions) error {
	cwd := cwdOr(opts.Cwd)
	store := client.NewStore(h.transport, cwd)
	if err := store.Start(); err != nil {
		return fmt.Errorf("tui: subscribe events: %w", err)
	}
	defer store.Close()

	root := view.NewRoot(store, view.Options{ResumeID: opts.ResumeID, Continue: opts.Continue, Cwd: cwd})
	app, err := gotui.NewApp(
		gotui.WithRootComponent(root),
		gotui.WithMouse(),
		gotui.WithFrameRate(30),
		gotui.WithPostRenderHook(root.AfterRender),
	)
	if err != nil {
		return fmt.Errorf("tui: start terminal: %w", err)
	}
	restoreTitle := saveConsoleTitle()
	defer func() {
		_ = app.Close()
		restoreTitle()
	}()
	defer root.CloseConnection()
	root.Start()
	return app.Run()
}

// An empty home selects a private temporary log for remote clients.
// RedirectLogs points slog, the std logger and os.Stderr at
// <home>/logs/tui.log so nothing scribbles over the full-screen UI
// (GOHARNESS_TUI_LOG=debug enables diagnostic events). It never leaves logging on
// the console: when tui.log cannot be opened (e.g. held by another
// process) it falls back to a temp file, and as a last resort discards
// logs. err reports why the preferred file was not used; path is where
// logs actually go ("" when discarded). The closer restores os.Stderr.
func RedirectLogs(home string) (path string, closeLog func(), err error) {
	w := io.Discard
	var f *os.File
	dir := filepath.Join(home, "logs")
	if home == "" {
		f, err = os.CreateTemp("", "go-harness-attach-*.log")
		if err == nil {
			path = f.Name()
		}
	} else if err = os.MkdirAll(dir, 0o755); err == nil {
		path = filepath.Join(dir, "tui.log")
		f, err = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	}
	if err != nil {
		path = ""
		if tmp, terr := os.CreateTemp("", "go-harness-tui-*.log"); terr == nil {
			f, path = tmp, tmp.Name()
		}
	}
	if f != nil {
		w = f
	}
	level := slog.LevelInfo
	if os.Getenv("GOHARNESS_TUI_LOG") == "debug" {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
	log.SetOutput(w)
	prevErr := os.Stderr
	if f != nil {
		os.Stderr = f
	}
	return path, func() {
		os.Stderr = prevErr
		log.SetOutput(io.Discard)
		if f != nil {
			_ = f.Close()
		}
	}, err
}
