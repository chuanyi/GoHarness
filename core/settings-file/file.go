// Package settingsfile is the Go port of @deepseek-ai/dsh-settings-file:
// the file-backed settings provider. One YAML (default) or JSON document
// under the harness home carries every namespace section; external edits
// hot-publish through the seam, and every write re-reads the document
// before patching it, then rewrites atomically.
//
// Go adaptations: no comment-preserving leaf diff (the whole document is
// re-marshaled on write), no cross-process writer lock (atomic temp+rename
// guards crash consistency within this process; two concurrent processes
// editing the same document are unsupported), and the external-edit watcher
// polls through fsnotify on the containing directory with a debounce window
// (chokidar in dsh).
package settingsfile

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"gocordis/cordis"
	"gocordis/loader"
	"gopkg.in/yaml.v3"

	"go-harness/core/settings"
)

// homeProvider is the boot home service shape (interface avoids a boot
// import cycle).
type homeProvider interface {
	DirPath() string
}

// Backend is the file-backed storage seam (dsh settings-file provider).
type Backend struct {
	path string

	mu sync.Mutex // serializes re-read + patch + write
}

// NewBackend creates the file backend for an explicit path.
func NewBackend(path string) *Backend { return &Backend{path: path} }

// Writable reports file write capability (always true).
func (b *Backend) Writable() bool { return true }

// DocumentPath is the settings document path (wire hasDocument).
func (b *Backend) DocumentPath() string { return b.path }

// PrepareDocument materializes an absent document for a native editor.
func (b *Backend) PrepareDocument() (string, error) {
	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(b.path, os.O_CREATE, 0o644)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return b.path, nil
}

// Load reads the current raw document; a missing file is an empty document
// (first-run state, dsh behavior).
func (b *Backend) Load() (map[string]any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loadLocked()
}

// loadLocked is the unlocked read (Persist re-reads under its own lock).
func (b *Backend) loadLocked() (map[string]any, error) {
	data, err := os.ReadFile(b.path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("settings-file: read: %w", err)
	}
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	doc := map[string]any{}
	switch filepath.Ext(b.path) {
	case ".json":
		err = json.Unmarshal(data, &doc)
	default: // .yaml / .yml
		err = yaml.Unmarshal(data, &doc)
	}
	if err != nil {
		return nil, fmt.Errorf("settings-file: parse: %w", err)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, nil
}

// Persist re-reads the document under the write lock, patches the namespace
// section in, and rewrites atomically (dsh write protocol minus the
// cross-process lock and the comment-preserving diff).
func (b *Backend) Persist(ns string, section any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur, err := b.loadLocked()
	if err != nil {
		return err
	}
	cur[ns] = section
	var raw []byte
	switch filepath.Ext(b.path) {
	case ".json":
		raw, err = json.MarshalIndent(cur, "", "  ")
	default:
		raw, err = yaml.Marshal(cur)
	}
	if err != nil {
		return fmt.Errorf("settings-file: marshal: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}
	return atomicWrite(b.path, raw)
}

// atomicWrite persists one file via temp + rename (crash-safe).
func atomicWrite(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		if werr != nil {
			return werr
		}
		return cerr
	}
	return os.Rename(tmpName, path)
}

// resolvePath derives the document path: an explicit config path wins,
// otherwise <home>/settings.yaml (dsh resolveSpec).
func resolvePath(home homeProvider, config map[string]any) (string, error) {
	if p, ok := config["path"].(string); ok && p != "" {
		return filepath.Abs(p)
	}
	return filepath.Join(home.DirPath(), "settings.yaml"), nil
}

// watchDocument hot-publishes external edits: fsnotify on the containing
// directory (the file itself is atomically replaced by writes), debounced,
// feeding each settled change into the service seam. Returns a stop func.
func watchDocument(backend *Backend, svc *settings.Service, debounce time.Duration) (func(), error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("settings-file: watcher: %w", err)
	}
	if err := w.Add(filepath.Dir(backend.path)); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("settings-file: watch dir: %w", err)
	}
	stop := make(chan struct{})
	base := filepath.Base(backend.path)
	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				// 目录级监听：只有目标文件的事件才值得重新加载。
				if filepath.Base(ev.Name) != base {
					continue
				}
				if timer == nil {
					timer = time.NewTimer(debounce)
					timerC = timer.C
				} else {
					timer.Reset(debounce)
				}
			case <-timerC:
				doc, err := backend.Load()
				if err != nil {
					svc.LogWarn(err)
					timer = nil
					timerC = nil
					continue
				}
				svc.Publish(doc)
				timer = nil
				timerC = nil
			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			case <-stop:
				return
			}
		}
	}()
	return func() {
		close(stop)
		_ = w.Close()
	}, nil
}

func init() { loader.Register("settings-file", Plugin()) }

// Plugin mounts the settings service over the file backend (dsh:
// settings-file provides SettingsProvider as the ctx service "settings").
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "settings-file",
		Inject: []string{"home"},
		Apply: func(ctx *cordis.Context, config any) error {
			home, ok := cordis.GetAs[homeProvider](ctx, "home")
			if !ok {
				return fmt.Errorf("settings-file: home service missing")
			}
			cfg := map[string]any{}
			if m, ok := config.(map[string]any); ok {
				cfg = m
			}
			path, err := resolvePath(home, cfg)
			if err != nil {
				return err
			}
			backend := NewBackend(path)
			svc, err := settings.NewService(ctx, backend)
			if err != nil {
				return err
			}
			if _, err = ctx.Provide("settings", svc, nil); err != nil {
				return err
			}

			watch := true
			if v, ok := cfg["watch"].(bool); ok {
				watch = v
			}
			debounce := 100 * time.Millisecond
			if ms, ok := cfg["debounceMs"].(int); ok && ms > 0 {
				debounce = time.Duration(ms) * time.Millisecond
			}
			var stopWatch func()
			if watch {
				if stopWatch, err = watchDocument(backend, svc, debounce); err != nil {
					return err
				}
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error {
					if stopWatch != nil {
						stopWatch()
					}
					svc.Stop()
					return nil
				}, nil
			})
		},
	}
}
