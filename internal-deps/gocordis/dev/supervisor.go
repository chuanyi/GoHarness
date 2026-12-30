// Package dev provides the development supervisor: watch Go sources,
// rebuild, and restart the app binary — the Go replacement for the
// upstream code-level HMR (docs/01-loader-design.md §7). Config-level hot
// reload stays in-process (loader.Watch); code changes restart the whole
// process, which is seconds in Go.
//
// The loop: recursively watch *.go under Dir, debounce the changes, run the
// build, and only on success gracefully stop the running app (stop signal,
// then kill after the grace period) and start the fresh binary. A failing
// build logs and keeps the old process alive.
package dev

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Process is the handle the supervisor keeps on the running app.
type Process interface {
	// Stop asks the process to exit (SIGTERM / os.Interrupt).
	Stop() error
	// Wait blocks until the process exits.
	Wait() error
	// Kill terminates the process forcefully.
	Kill() error
}

// Supervisor rebuilds and restarts the app on source changes.
type Supervisor struct {
	// Dir is the source root watched recursively (default ".").
	Dir string
	// Out is the build output path (default: <os temp>/gocordis-dev-app).
	Out string
	// Args are passed to the app binary.
	Args []string
	// Debounce collapses rapid source changes (default 300ms).
	Debounce time.Duration
	// ShutdownGrace is how long the old process gets to exit after Stop
	// before it is killed (default 3s).
	ShutdownGrace time.Duration

	// Build compiles the sources; injectable for tests. The default runs
	// `go build -o Out .` with Dir as the working directory.
	Build func(out string) error
	// Run starts the built binary; injectable for tests. The default wires
	// stdout/stderr to the supervisor's.
	Run func(out string, args []string) (Process, error)

	mu     sync.Mutex
	proc   Process
	exited chan struct{}
	fs     *fsnotify.Watcher
	timer  *time.Timer
	closed chan struct{}
	done   chan struct{}
}

// Start builds once, starts the app, then watches for changes until Close.
// It blocks; run it from the main goroutine (or a dedicated one).
func (s *Supervisor) Start() error {
	if s.Dir == "" {
		s.Dir = "."
	}
	if s.Out == "" {
		s.Out = filepath.Join(os.TempDir(), "gocordis-dev-app")
	}
	if s.Debounce <= 0 {
		s.Debounce = 300 * time.Millisecond
	}
	if s.ShutdownGrace <= 0 {
		s.ShutdownGrace = 3 * time.Second
	}
	if s.Build == nil {
		s.Build = func(out string) error {
			cmd := exec.Command("go", "build", "-o", out, ".")
			cmd.Dir = s.Dir
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			return cmd.Run()
		}
	}
	if s.Run == nil {
		s.Run = func(out string, args []string) (Process, error) {
			cmd := exec.Command(out, args...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			return &osProcess{cmd: cmd}, nil
		}
	}
	fs, err := s.watchSources()
	if err != nil {
		return err
	}
	s.fs = fs
	s.closed = make(chan struct{})
	s.done = make(chan struct{})
	defer close(s.done)

	// Initial build + start; a failing initial build just waits for edits.
	s.rebuild()

	for {
		select {
		case <-s.closed:
			return nil
		case ev, ok := <-fs.Events:
			if !ok {
				return nil
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
				continue
			}
			if !strings.HasSuffix(ev.Name, ".go") {
				continue
			}
			s.mu.Lock()
			if s.timer != nil {
				s.timer.Stop()
			}
			s.timer = time.AfterFunc(s.Debounce, func() { s.rebuild() })
			s.mu.Unlock()
		case err, ok := <-fs.Errors:
			if !ok {
				return nil
			}
			if err != nil {
				slog.Warn("supervisor watch error", "error", err)
			}
		}
	}
}

// Close stops watching and shuts the app down.
func (s *Supervisor) Close() error {
	if s.closed != nil {
		close(s.closed)
	}
	if s.fs != nil {
		_ = s.fs.Close()
	}
	if s.done != nil {
		<-s.done
	}
	s.stopProc()
	return nil
}

// rebuild compiles the sources and restarts the app on success.
func (s *Supervisor) rebuild() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Build(s.Out); err != nil {
		slog.Error("build failed, keeping the old process", "error", err)
		return
	}
	s.stopProcLocked()
	proc, err := s.Run(s.Out, s.Args)
	if err != nil {
		slog.Error("failed to start the app", "error", err)
		return
	}
	s.proc = proc
	s.exited = make(chan struct{})
	go func() {
		// Close exited BEFORE taking the lock: stopProcLocked holds the
		// mutex while waiting on it, and this goroutine must not block on
		// the mutex before closing.
		if err := proc.Wait(); err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				slog.Warn("app exited", "error", err)
			}
		}
		close(s.exited)
		s.mu.Lock()
		if s.proc == proc { // a restart may already have replaced it
			s.proc = nil
		}
		s.mu.Unlock()
	}()
	slog.Info("app started", "binary", s.Out)
}

func (s *Supervisor) stopProc() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopProcLocked()
}

// stopProcLocked gracefully stops the running app: Stop first, kill after
// the grace period. The supervisor lock must be held.
func (s *Supervisor) stopProcLocked() {
	if s.proc == nil {
		return
	}
	proc, exited := s.proc, s.exited
	s.proc = nil
	_ = proc.Stop()
	select {
	case <-exited:
	case <-time.After(s.ShutdownGrace):
		slog.Warn("app did not exit in time, killing it", "grace", s.ShutdownGrace)
		_ = proc.Kill()
		<-exited
	}
}

// watchSources adds every directory under Dir to the fsnotify watcher.
func (s *Supervisor) watchSources() (*fsnotify.Watcher, error) {
	fs, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	err = filepath.WalkDir(s.Dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == ".git" || name == "vendor" || name == "node_modules" {
			return filepath.SkipDir
		}
		return fs.Add(path)
	})
	if err != nil {
		fs.Close()
		return nil, err
	}
	return fs, nil
}

// osProcess adapts an exec.Cmd to the Process interface.
type osProcess struct {
	cmd *exec.Cmd
}

func (p *osProcess) Stop() error {
	// os.Interrupt maps to SIGTERM on POSIX; on Windows the app may not
	// receive it, in which case the supervisor kills after the grace
	// period — graceful shutdown is wired by the app via signal.Notify.
	return p.cmd.Process.Signal(os.Interrupt)
}

func (p *osProcess) Wait() error { return p.cmd.Wait() }

func (p *osProcess) Kill() error { return p.cmd.Process.Kill() }
