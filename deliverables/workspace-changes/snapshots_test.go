package workspacechanges

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go-harness/core/session"
)

func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removal of %s: %v", path, err)
	}
}

func intact(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != "protected" {
		t.Fatalf("changed: %s", path)
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	file := filepath.Join(repo, "tracked")
	must(t, os.WriteFile(file, []byte("original"), 0600))
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	must(t, os.WriteFile(file, []byte("protected"), 0600))
	h := newHarness(t)
	start := func(id string) *recorder {
		sess := h.store.Prepare(id, session.PrepareOptions{Cwd: repo})
		sess.Append("turn/start", map[string]any{"turn": 1})
		r := h.svc.get(id)
		r.settled()
		if r.repository == nil || r.repository.ws.env["GIT_ALTERNATE_OBJECT_DIRECTORIES"] == "" {
			t.Fatalf("no alternate: %v", h.warns)
		}
		objs, err := filepath.Glob(filepath.Join(r.scratch, "objects", "*", "*"))
		must(t, err)
		if len(objs) == 0 {
			t.Fatalf("no objects: %v", h.warns)
		}
		return r
	}
	a, b := start("one"), start("two")
	first, second := a.scratch, b.scratch
	h.store.Dispose("one")
	h.svc.draining.Wait()
	absent(t, first)
	_, err := os.Stat(second)
	must(t, err)
	started := make(chan struct{})
	b.enqueue(func(ctx context.Context) error { close(started); <-ctx.Done(); return ctx.Err() })
	<-started
	var wg sync.WaitGroup
	wg.Go(func() { h.store.Dispose("two") })
	for range 8 {
		wg.Go(h.svc.Close)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("shutdown blocked")
	}
	<-b.enqueue(func(context.Context) error { t.Error("accepted after stop"); return nil })
	absent(t, filepath.Dir(second))
	intact(t, file)
	git(t, repo, "fsck", "--full")
	git(t, repo, "diff", "--cached", "--exit-code")
}

func newStorage(t *testing.T, temp string) *snapshots {
	t.Helper()
	s, err := openSnapshots(temp, func(msg string) { t.Log(msg) })
	must(t, err)
	return s
}

func makeCopy(t *testing.T, s *snapshots) string {
	dir, err := s.newSession()
	must(t, err)
	dir = filepath.Join(dir, "captures")
	must(t, os.Mkdir(dir, 0700))
	p := filepath.Join(dir, strings.Repeat("a", 40))
	must(t, os.WriteFile(p, []byte("protected"), 0600))
	return p
}

func TestSnapshotOwnership(t *testing.T) {
	temp := t.TempDir()
	fake := filepath.Join(temp, "dsh-workspace-changes-123")
	must(t, os.Mkdir(fake, 0700))
	sentinel := filepath.Join(fake, strings.Repeat("a", 40))
	must(t, os.WriteFile(sentinel, []byte("protected"), 0600))
	for _, mode := range []string{"missing", "corrupt", "version", "copied", "session", "link"} {
		t.Run(mode, func(t *testing.T) {
			s := newStorage(t, temp)
			file := makeCopy(t, s)
			dir := s.dir.Name()
			owner := filepath.Join(dir, "owner")
			s.lease.Close()
			s.dir.Close()
			s.base.Close()
			switch mode {
			case "missing":
				must(t, os.Remove(owner))
			case "corrupt":
				must(t, os.WriteFile(owner, []byte("invalid"), 0600))
			case "version":
				must(t, os.WriteFile(owner, []byte(strings.Replace(s.marker(), "/v1", "/v2", 1)), 0600))
			case "copied":
				must(t, os.Remove(owner))
				must(t, os.WriteFile(owner, []byte(s.marker()), 0600))
			case "session":
				must(t, os.Remove(filepath.Join(filepath.Dir(filepath.Dir(file)), "owner")))
			case "link":
				d := filepath.Dir(file)
				must(t, os.Rename(d, filepath.Join(temp, "saved")))
				if runtime.GOOS == "windows" {
					must(t, exec.Command("cmd", "/c", "mklink", "/J", d, fake).Run())
				} else {
					must(t, os.Symlink(fake, d))
				}
			}
			next := newStorage(t, temp)
			must(t, next.close())
			intact(t, file)
			intact(t, sentinel)
		})
	}
}

func TestSnapshotChild(t *testing.T) {
	signal := os.Getenv("GH_TEST_READY")
	if signal == "" {
		t.Skip("subprocess only")
	}
	s := newStorage(t, os.TempDir())
	file := makeCopy(t, s)
	must(t, os.WriteFile(signal, []byte(file), 0600))
	_, err := io.Copy(io.Discard, os.Stdin)
	must(t, err)
	intact(t, file)
	must(t, s.close())
}

func TestSnapshotProcesses(t *testing.T) {
	temp := t.TempDir()
	type child struct {
		cmd   *exec.Cmd
		input io.WriteCloser
		ready string
	}
	launch := func() *child {
		home := t.TempDir()
		c := &child{ready: filepath.Join(home, "ready")}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSnapshotChild$")
		cmd.Env = append(os.Environ(), "GOHARNESS_HOME="+home, "GH_TEST_READY="+c.ready, "TEMP="+temp, "TMP="+temp, "TMPDIR="+temp)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		var err error
		c.input, err = cmd.StdinPipe()
		must(t, err)
		must(t, cmd.Start())
		c.cmd = cmd
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		return c
	}
	ready := func(c *child) string {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			data, err := os.ReadFile(c.ready)
			if err == nil && len(data) > 0 {
				return string(data)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("child not ready")
		return ""
	}
	stop := func(c *child) { must(t, c.input.Close()); must(t, c.cmd.Wait()) }
	live := launch()
	saved := ready(live)
	dead := launch()
	lost := ready(dead)
	intact(t, saved)
	must(t, dead.cmd.Process.Kill())
	_ = dead.cmd.Wait()
	intact(t, lost)
	a, b := launch(), launch()
	x, y := ready(a), ready(b)
	absent(t, lost)
	intact(t, saved)
	intact(t, x)
	intact(t, y)
	stop(a)
	absent(t, x)
	intact(t, y)
	stop(b)
	stop(live)
	next := newStorage(t, temp)
	must(t, next.close())
	absent(t, saved)
	absent(t, y)
}
