package loader

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// WatchOptions tunes the config watcher.
type WatchOptions struct {
	// Debounce collapses rapid file changes (default 100ms).
	Debounce time.Duration
}

// Watcher reloads the configuration when the config file or an included
// file changes on disk — the upstream plugin-hmr's config branch, the part
// of HMR that ports directly (docs/01-loader-design.md §7). Changes to the
// main file go through the id-based Reconcile; changes to an included file
// remount its entry (include content is read at mount time). Write-backs
// that persist through atomic renames reconcile to a no-op.
//
// Directories are watched instead of files because atomic writes replace
// files on disk; events are filtered by the exact paths collected at Watch
// time and refreshed after every reload.
type Watcher struct {
	loader   *Loader
	debounce time.Duration
	fs       *fsnotify.Watcher
	paths    map[string]string // absolute path → entry id ("" for the main file)

	mu     sync.Mutex
	timer  *time.Timer
	closed chan struct{}
	done   chan struct{}
}

// Watch starts watching the config file and every included file of the
// loader (a config file must have been loaded via LoadFile). Call Close to
// stop.
func (l *Loader) Watch(opts WatchOptions) (*Watcher, error) {
	if opts.Debounce <= 0 {
		opts.Debounce = 100 * time.Millisecond
	}
	l.mu.Lock()
	if l.path == "" {
		l.mu.Unlock()
		return nil, fmt.Errorf("cannot watch: no config file loaded")
	}
	l.mu.Unlock()
	fs, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &Watcher{
		loader:   l,
		debounce: opts.Debounce,
		fs:       fs,
		paths:    map[string]string{},
		closed:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	if err := w.refreshPaths(); err != nil {
		fs.Close()
		return nil, err
	}
	go w.run()
	return w, nil
}

// refreshPaths collects the main file and every include file, watching
// their directories.
func (w *Watcher) refreshPaths() error {
	l := w.loader
	l.mu.Lock()
	main := l.path
	dir := l.dir
	entries := l.entries
	l.mu.Unlock()
	add := func(path string) error {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		w.paths[abs] = ""
		return w.fs.Add(filepath.Dir(abs))
	}
	if main != "" {
		if err := add(main); err != nil {
			return err
		}
	}
	var collect func(es []Entry)
	collect = func(es []Entry) {
		for _, e := range es {
			switch {
			case e.Include != "":
				abs, err := filepath.Abs(filepath.Join(dir, e.Include))
				if err == nil {
					w.paths[abs] = e.ID
					_ = w.fs.Add(filepath.Dir(abs))
				}
			}
			if e.Group {
				collect(e.Entries)
			}
		}
	}
	collect(entries)
	return nil
}

func (w *Watcher) run() {
	defer close(w.done)
	for {
		select {
		case <-w.closed:
			return
		case ev, ok := <-w.fs.Events:
			if !ok {
				return
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			if _, watched := w.paths[ev.Name]; !watched {
				continue
			}
			w.schedule(ev.Name)
		case err, ok := <-w.fs.Errors:
			if !ok {
				return
			}
			if err != nil {
				slog.Warn("config watch error", "error", err)
			}
		}
	}
}

// schedule debounces the reload for a changed path.
func (w *Watcher) schedule(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timer = time.AfterFunc(w.debounce, func() { w.reload(path) })
}

func (w *Watcher) reload(trigger string) {
	l := w.loader
	// An included file changed: remount its entry (include content is read
	// at mount time).
	if id, ok := w.paths[trigger]; ok && id != "" {
		if err := l.Remount(id); err != nil {
			slog.Warn("watched file reload failed", "id", id, "error", err)
		}
		return
	}
	// The main config changed: re-read and reconcile by id.
	l.mu.Lock()
	path := l.path
	l.mu.Unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("config reload failed to read, keeping the current tree", "error", err)
		return
	}
	entries, err := ParseEntries(data)
	if err != nil {
		slog.Warn("config reload parse failed, keeping the current tree", "error", err)
		return
	}
	if err := l.Reconcile(entries); err != nil {
		slog.Warn("config reload reconcile failed", "error", err)
	}
	// Pick up newly referenced includes.
	if err := w.refreshPaths(); err != nil {
		slog.Warn("config reload failed to refresh watches", "error", err)
	}
}

// Close stops the watcher and waits for its loop to exit.
func (w *Watcher) Close() error {
	close(w.closed)
	if err := w.fs.Close(); err != nil {
		return err
	}
	<-w.done
	return nil
}
