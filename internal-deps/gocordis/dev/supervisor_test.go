package dev_test

// M5 supervisor tests with injected Build/Run: a failing build keeps the
// old process, debounce collapses rapid changes, and a process that ignores
// the stop signal is killed after the grace period.

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/dev"
)

type fakeProc struct {
	stop   chan struct{}
	exited chan struct{}
	killed atomic.Bool
}

func newFakeProc() *fakeProc {
	return &fakeProc{stop: make(chan struct{}), exited: make(chan struct{})}
}

func (p *fakeProc) Stop() error {
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	return nil
}

func (p *fakeProc) Wait() error { <-p.exited; return nil }

func (p *fakeProc) Kill() error {
	p.killed.Store(true)
	select {
	case <-p.exited:
	default:
		close(p.exited)
	}
	return nil
}

// exit marks the process as exited (simulating the app shutting down).
func (p *fakeProc) exit() {
	select {
	case <-p.exited:
	default:
		close(p.exited)
	}
}

func (p *fakeProc) exitedClosed() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// newSupervisor builds a supervisor over a temp source dir with injected
// Build/Run plumbing and starts it.
func newSupervisor(t *testing.T, opts func(s *dev.Supervisor)) (*dev.Supervisor, string) {
	t.Helper()
	dir := t.TempDir()
	s := &dev.Supervisor{
		Dir:           dir,
		Out:           filepath.Join(dir, "app"),
		Debounce:      20 * time.Millisecond,
		ShutdownGrace: 2 * time.Second,
	}
	if opts != nil {
		opts(s)
	}
	go func() {
		_ = s.Start()
	}()
	return s, dir
}

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A failing build keeps the old process running; a fixed build restarts.
func TestSupervisorBuildFailureKeepsOldProcess(t *testing.T) {
	var builds atomic.Int32
	buildBroken := atomic.Bool{}
	var mu sync.Mutex
	var procs []*fakeProc
	s, dir := newSupervisor(t, func(s *dev.Supervisor) {
		s.Build = func(string) error {
			builds.Add(1)
			if buildBroken.Load() {
				return errors.New("boom")
			}
			return nil
		}
		s.Run = func(string, []string) (dev.Process, error) {
			p := newFakeProc()
			mu.Lock()
			procs = append(procs, p)
			mu.Unlock()
			return p, nil
		}
	})
	defer s.Close()

	// Initial build starts the first process.
	waitFor(t, "initial process", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(procs) == 1
	})

	// A change with a broken build: no restart.
	buildBroken.Store(true)
	touch(t, dir, "a.go")
	waitFor(t, "failed rebuild", func() bool { return builds.Load() == 2 })
	time.Sleep(200 * time.Millisecond) // debounce + rebuild settles
	mu.Lock()
	nProcs := len(procs)
	mu.Unlock()
	if nProcs != 1 || procs[0].exitedClosed() {
		t.Fatalf("old process must survive a failed build (procs=%d, exited=%v)", nProcs, procs[0].exitedClosed())
	}

	// A fixed build: the old process is gracefully stopped, the new starts.
	buildBroken.Store(false)
	touch(t, dir, "b.go")
	waitFor(t, "restart", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(procs) == 2
	})
	waitFor(t, "old process exit", func() bool { return procs[0].exitedClosed() })
}

// Rapid changes collapse into one rebuild (debounce).
func TestSupervisorDebounce(t *testing.T) {
	var builds atomic.Int32
	s, dir := newSupervisor(t, func(s *dev.Supervisor) {
		s.Build = func(string) error {
			builds.Add(1)
			return nil
		}
		s.Run = func(string, []string) (dev.Process, error) { return newFakeProc(), nil }
	})
	defer s.Close()
	waitFor(t, "initial build", func() bool { return builds.Load() == 1 })
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		touch(t, dir, name)
	}
	waitFor(t, "debounced rebuild", func() bool { return builds.Load() == 2 })
	time.Sleep(200 * time.Millisecond)
	if builds.Load() != 2 {
		t.Fatalf("builds = %d, want 2 (three rapid changes collapsed)", builds.Load())
	}
}

// A process that ignores the stop signal is killed after the grace period.
func TestSupervisorKillAfterGrace(t *testing.T) {
	var mu sync.Mutex
	var procs []*fakeProc
	s, dir := newSupervisor(t, func(s *dev.Supervisor) {
		s.ShutdownGrace = 50 * time.Millisecond
		s.Build = func(string) error { return nil }
		s.Run = func(string, []string) (dev.Process, error) {
			p := newFakeProc()
			mu.Lock()
			procs = append(procs, p)
			mu.Unlock()
			return p, nil
		}
	})
	defer s.Close()
	waitFor(t, "initial process", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(procs) == 1
	})
	touch(t, dir, "a.go") // the old process ignores Stop
	waitFor(t, "restart after kill", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(procs) == 2
	})
	if !procs[0].killed.Load() {
		t.Fatal("the unresponsive process must be killed after the grace period")
	}
	if !procs[0].exitedClosed() {
		t.Fatal("the killed process must be reaped")
	}
}
