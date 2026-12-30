package workspacechanges

import (
	"os"
	"testing"
	"time"
)

func TestSnapshotSharingViolation(t *testing.T) {
	temp := t.TempDir()
	s := newStorage(t, temp)
	file := makeCopy(t, s)
	// os.Open denies FILE_SHARE_DELETE.
	f, err := os.Open(file)
	must(t, err)
	defer f.Close()
	done := make(chan error, 1)
	go func() { done <- s.close() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected sharing violation")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("cleanup blocked")
	}
	intact(t, file)
	must(t, f.Close())
	retry := newStorage(t, temp)
	absent(t, file)
	must(t, retry.close())
}
