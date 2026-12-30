package httpserver

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// startTest boots a server on an OS-assigned port and returns its base URL.
func startTest(t *testing.T) (*Server, string) {
	t.Helper()
	s := New("127.0.0.1", 0)
	go func() {
		if err := s.Start(t.Context()); err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("server did not bind")
	}
	return s, "http://" + s.Addr()
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestExactAndPrefixRouting(t *testing.T) {
	s, base := startTest(t)
	s.RegisterExact("/api/host.describe", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("exact"))
	})
	s.RegisterPrefix("/api/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("prefix"))
	})
	// 更长的前缀优先。
	s.RegisterPrefix("/api/session/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("longer"))
	})

	if code, body := get(t, base+"/api/host.describe"); code != 200 || body != "exact" {
		t.Fatalf("exact: %d %q", code, body)
	}
	if code, body := get(t, base+"/api/other"); code != 200 || body != "prefix" {
		t.Fatalf("prefix: %d %q", code, body)
	}
	if code, body := get(t, base+"/api/session/list"); code != 200 || body != "longer" {
		t.Fatalf("longest prefix: %d %q", code, body)
	}
}

func TestFallbackSeatSingleClaim(t *testing.T) {
	s, base := startTest(t)
	if err := s.RegisterFallback(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("spa"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterFallback(func(w http.ResponseWriter, r *http.Request) {}); err == nil {
		t.Fatal("second fallback claim must fail")
	}
	if code, body := get(t, base+"/some/spa/route"); code != 200 || body != "spa" {
		t.Fatalf("fallback: %d %q", code, body)
	}
}

func TestIndexTapsAppliedToFallback(t *testing.T) {
	s, base := startTest(t)
	_ = s.RegisterFallback(func(w http.ResponseWriter, r *http.Request) {
		data := s.ApplyIndexTaps([]byte("<html><head></head></html>"))
		w.Write(data)
	})
	if _, err := s.TapIndex(func(b []byte) []byte {
		return []byte(strings.Replace(string(b), "</head>", "<script>BOOT</script></head>", 1))
	}); err != nil {
		t.Fatal(err)
	}
	_, body := get(t, base+"/")
	if !strings.Contains(body, "<script>BOOT</script>") {
		t.Fatalf("index tap not applied: %q", body)
	}
}

func TestUpgradeRoutePrecedesNormalRoutes(t *testing.T) {
	s, _ := startTest(t)
	s.RegisterExact("/ws", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("should-not-hit"))
	})
	s.RegisterUpgrade("/ws", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("not hijackable")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		// 原样回复握手（客户端将收到 101）。
		conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: test\r\nConnection: Upgrade\r\n\r\n"))
		conn.Close()
	})

	// websocket 升级握手 → 升级路由优先。
	conn, err := net.Dial("tcp", strings.TrimPrefix(baseURL(s), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"))
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, "101") {
		t.Fatalf("upgrade response: %q err=%v", line, err)
	}

	// 普通 GET 不带升级头 → 落到同路径的 exact 路由（SSE 下行通道与
	// WebSocket 升级共享路径时依赖此行为）。
	resp, err := http.Get(baseURL(s) + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "should-not-hit") {
		t.Fatalf("plain GET must hit the exact route, got %q", body)
	}
}

func baseURL(s *Server) string { return "http://" + s.Addr() }
