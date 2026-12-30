package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go-harness/core/credentials"
	credentialslocal "go-harness/core/credentials-local"
	"go-harness/llm/llm"
)

func TestQuickConnection(t *testing.T) {
	t.Chdir(t.TempDir())
	vault, e := credentialslocal.NewForTest(filepath.Join(t.TempDir(), ".credentials.yaml"))
	if e != nil {
		t.Fatal(e)
	}
	s := Setup{rt: llm.NewRuntime(nil), vault: vault}
	key := rand.Text()
	d := Connection{Compatible: true, Address: " http://localhost:8080/模型/v1/ ", Key: key, Model: " id "}
	v := s.Destination(d)
	if v.Validate(d) != nil || v.Address != "http://localhost:8080/模型/v1" || v.Model != "id" {
		t.Fatal("normalization")
	}
	b, _ := json.Marshal(d)
	if strings.Contains(string(b), key) {
		t.Fatal("draft serialization")
	}
	id, ref, _ := s.allocate(setupSection{}, v, false)
	r := credentials.Ref(ref)
	if vault.Create(r, key) != nil || vault.Create(r, rand.Text()) == nil {
		t.Fatal("overwrite")
	}
	id2, ref2, _ := s.allocate(setupSection{}, v, false)
	if id2 == id || ref == ref2 {
		t.Fatal("occupied reference")
	}
	v.Address += "x"
	id3, _, _ := s.allocate(setupSection{}, v, false)
	if id3 == id2 {
		t.Fatal("same model different endpoint")
	}
	for _, addr := range []string{"localhost", "http://", "https://user@host", "https://host?token=x", "https://host/chat/completions/", "http://localhost:77777"} {
		d.Address = addr
		if s.Destination(d).Validate(d) == nil {
			t.Fatal("address accepted")
		}
	}
	if LocalSetup(&WS{}) != nil {
		t.Fatal("remote setup available")
	}
}
func TestConnectionProbe(t *testing.T) {
	s := Setup{}
	key := rand.Text()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed redirect") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" {
			t.Error("unexpected endpoint")
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), key) || strings.Contains(string(b), "tools") || !strings.Contains(string(b), "Reply OK") {
			t.Error("probe payload")
		}
		if strings.Contains(string(b), "redirect") {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			return
		}
		if strings.Contains(string(b), "anonymous") {
			if r.Header.Get("Authorization") != "" {
				t.Error("anonymous header")
			}
		} else if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("auth")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	d := Connection{Compatible: true, Address: srv.URL + "/v1", Key: key, Model: "m"}
	if err := s.Test(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	d.Model = "redirect"
	if s.Test(t.Context(), d) == nil {
		t.Fatal("redirect accepted")
	}
	d.Anonymous = true
	d.Model = "anonymous"
	if err := s.Test(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s.Test(ctx, d) == nil {
		t.Fatal("cancel ignored")
	}
}

func TestProbeResponses(t *testing.T) {
	key := rand.Text()
	for _, tc := range []struct {
		name, body, want string
	}{
		{"text", "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n", ""},
		{"reason", "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private\"}}]}\n\n", "推理内容"},
		{"limit", "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private\"},\"finish_reason\":\"length\"}]}\n\n", "输出上限"},
		{"empty", "", "未收到有效文本"},
		{"blank", "data: {\"choices\":[{\"delta\":{\"content\":\"  \"}}]}\n\n", "未收到有效文本"},
		{"html", "<html>hello</html>", "未收到有效文本"},
		{"auth", "", "401"},
		{"network", "", "网络连接失败"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "auth" {
					http.Error(w, key, http.StatusUnauthorized)
					return
				}
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			if tc.name == "network" {
				srv.Close()
			}
			err := (&Setup{}).Test(t.Context(), Connection{Compatible: true, Address: srv.URL, Key: key, Model: "demo"})
			if (err == nil) != (tc.want == "") || err != nil && (!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private")) {
				t.Errorf("unexpected probe classification, want %q", tc.want)
			}
		})
	}
}
