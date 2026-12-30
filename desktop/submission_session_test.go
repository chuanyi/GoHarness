package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubmissionErrorFollowsSession(t *testing.T) {
	a, tt, _ := focusDesktop(t)
	a.create(a.cwd)
	finishCreation(t, a)
	a.submissionErrors = map[string]string{"A": "发送失败：A"}
	check := func(want bool) {
		t.Helper()
		a.store.Conv.Header.ID = a.focusID
		tt.Frame()
		if _, ok := tt.Find("发送失败：A"); ok != want {
			t.Fatalf("session %s error visible=%v", a.focusID, ok)
		}
	}
	check(true)
	for _, id := range []string{"B", "A"} {
		if err := tt.Click(id); err != nil {
			t.Fatal(err)
		}
		check(id == "A")
	}
	a.forgetComposer("A")
	check(false)
}

func TestUploadRejectedBeforeSubmission(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	receipts := map[string]string{}
	_, err := preparePrompt(context.Background(), srv.Listener.Addr().(*net.TCPAddr).Port, "A", "draft", []draftAttachment{{Path: path, Name: "file.txt"}}, receipts)
	if err == nil || !strings.Contains(err.Error(), "503") || len(receipts) != 0 {
		t.Fatalf("upload: %v %v", err, receipts)
	}
}
