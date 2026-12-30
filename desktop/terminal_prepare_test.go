package main

import (
	"errors"
	"strings"
	"testing"
)

func TestShellPreparation(t *testing.T) {
	first, second := &desktopShell{}, &desktopShell{}
	a := &desktop{shells: map[string]*desktopShell{"a": first, "b": second}}
	if !a.prepareShell(first) || a.prepareShell(second) || a.prepareShell(first) {
		t.Fatal("expected one loader")
	}
	a.focusID = "a"
	a.hideShell()
	if !first.preparing || first.id != "" || first.status == "" {
		t.Fatal("hide lost pending request or created PTY")
	}
	a.finishShellLoad(errors.New("offline"))
	for _, s := range a.shells {
		if s.preparing || s.busy || s.id != "" || !strings.Contains(s.status, "offline") {
			t.Fatalf("cannot retry: %+v", s)
		}
	}
	if a.shellReady || !a.prepareShell(first) || a.prepareShell(second) {
		t.Fatal("retry was not shared")
	}
	a.closeShell("a", first, false)
	a.finishShellLoad(nil)
	if !a.shellReady || a.shellLoading || a.shells["a"] != nil || !second.preparing || second.id != "" {
		t.Fatal("completion revived a closed or hidden shell")
	}
}

func TestShellPreparationAfterShutdown(t *testing.T) {
	s := &desktopShell{}
	a := &desktop{shells: map[string]*desktopShell{"a": s}}
	a.prepareShell(s)
	a.closed = true
	before := s.status
	a.finishShellLoad(errors.New("late"))
	a.finishShellLoad(nil)
	a.startShell("a", s)
	if a.shellReady || s.status != before || s.id != "" {
		t.Fatal("late completion changed closed window")
	}
}
