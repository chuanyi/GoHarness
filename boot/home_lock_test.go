package boot

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func takeHome(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := lockHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestHomeLock(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	f := takeHome(t, dir)
	takeHome(t, filepath.Join(root, "other"))
	t.Chdir(root)
	aliases := []string{dir, "data", dir + string(os.PathSeparator), "." + string(os.PathSeparator) + "data"}
	if runtime.GOOS == "windows" {
		aliases = append(aliases, "DATA")
	}
	for _, alias := range aliases {
		if g, err := lockHome(alias); !errors.Is(err, ErrHomeBusy) {
			if g != nil {
				g.Close()
			}
			t.Fatalf("%q: %v", alias, err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	takeHome(t, dir)
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{file, filepath.Join(file, "child")} {
		if _, err := lockHome(bad); err == nil || errors.Is(err, ErrHomeBusy) {
			t.Fatalf("invalid directory %q: %v", bad, err)
		}
	}
}

// Each helper uses a real process. The parent keeps the input pipe open as a
// barrier, so the winner cannot release ownership before all contenders try.
func TestHomeLockHelper(t *testing.T) {
	mode := os.Getenv("GH_LOCK_TEST")
	if mode == "" {
		return
	}
	if mode == "child" {
		fmt.Println("child")
		io.Copy(io.Discard, os.Stdin)
		fmt.Println("done")
		os.Exit(0)
	}
	fmt.Println("ready")
	var b [1]byte
	if _, err := io.ReadFull(os.Stdin, b[:]); err != nil {
		t.Fatal(err)
	}
	if err := OwnHome(); err != nil {
		if !errors.Is(err, ErrHomeBusy) {
			t.Fatal(err)
		}
		fmt.Println("busy")
		os.Exit(0)
	}
	runtime.GC()
	fmt.Println("held")
	switch mode {
	case "failure":
		if _, _, err := Boot(filepath.Join(ResolveHome().Dir, "absent.yml")); err == nil {
			t.Fatal("expected startup failure")
		}
		os.Exit(7)
	case "spawn":
		cmd := exec.Command(os.Args[0], "-test.run=^TestHomeLockHelper$")
		cmd.Env = append(os.Environ(), "GH_LOCK_TEST=child")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	default:
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

type contender struct {
	cmd *exec.Cmd
	in  *os.File
	out *bufio.Reader
}

func startContender(t *testing.T, dir, mode string) *contender {
	t.Helper()
	// Use our own pipes so the grandchild can still signal after cmd.Wait.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	t.Cleanup(func() { w.Close() })
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	t.Cleanup(func() { reader.Close() })
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHomeLockHelper$")
	cmd.Env = append(os.Environ(), "GOHARNESS_HOME="+dir, "GH_LOCK_TEST="+mode)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r, writer, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		w.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	return &contender{cmd, w, bufio.NewReader(reader)}
}

func (c *contender) line(t *testing.T) string {
	t.Helper()
	result := make(chan string, 1)
	go func() { s, _ := c.out.ReadString('\n'); result <- strings.TrimSpace(s) }()
	select {
	case s := <-result:
		return s
	case <-time.After(20 * time.Second):
		t.Fatal("helper timed out")
		return ""
	}
}

func (c *contender) goAhead(t *testing.T) {
	t.Helper()
	if s := c.line(t); s != "ready" {
		t.Fatalf("expected ready, got %q", s)
	}
	if _, err := c.in.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
}

func TestHomeLockProcesses(t *testing.T) {
	for _, mode := range []string{"normal", "kill", "failure", "spawn"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			c := startContender(t, dir, mode)
			c.goAhead(t)
			if s := c.line(t); s != "held" {
				t.Fatal(s)
			}
			switch mode {
			case "normal", "kill":
				if _, err := lockHome(dir); !errors.Is(err, ErrHomeBusy) {
					t.Fatalf("second owner: %v", err)
				}
				if mode == "kill" {
					if err := c.cmd.Process.Kill(); err != nil {
						t.Fatal(err)
					}
				} else {
					c.in.Close()
				}
			case "spawn":
				if s := c.line(t); s != "child" {
					t.Fatal(s)
				}
			}
			err := c.cmd.Wait()
			if mode == "failure" {
				if c.cmd.ProcessState.ExitCode() != 7 {
					t.Fatal(err)
				}
			} else if mode != "kill" && err != nil {
				t.Fatal(err)
			}
			takeHome(t, dir)
			if mode == "spawn" {
				c.in.Close()
				if s := c.line(t); s != "done" {
					t.Fatal(s)
				}
			}
		})
	}
}

func TestHomeLockRace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	var cs [4]*contender
	for i := range cs {
		cs[i] = startContender(t, dir, "normal")
	}
	for _, c := range cs {
		if s := c.line(t); s != "ready" {
			t.Fatal(s)
		}
	}
	for _, c := range cs {
		if _, err := c.in.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
	}
	winners := 0
	for _, c := range cs {
		switch s := c.line(t); s {
		case "held":
			winners++
		case "busy":
		default:
			t.Fatalf("unexpected %q", s)
		}
	}
	if winners != 1 {
		t.Fatalf("owners: %d", winners)
	}
	for _, c := range cs {
		c.in.Close()
		if err := c.cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	takeHome(t, dir)
}
