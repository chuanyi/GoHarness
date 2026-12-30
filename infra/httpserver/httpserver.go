// Package httpserver is the Go port of @deepseek-ai/dsh-host-webserver
// (325 LOC, node:http): the ctx service "webServer" — a bare net/http
// server with exact/prefix route tables, upgrade routes, a single fallback
// seat, and index.html transform taps.
//
// Route precedence (dsh webserver semantics):
//  1. upgrade routes (exact path)
//  2. exact routes
//  3. longest-prefix match
//  4. the fallback seat (single registration; the frontend-static SPA
//     server claims it)
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"gocordis/cordis"
	"gocordis/loader"
)

// Server is the ctx service "webServer".
type Server struct {
	mu       sync.RWMutex
	exact    map[string]http.HandlerFunc
	prefix   []prefixRoute
	upgrades map[string]http.HandlerFunc
	fallback http.HandlerFunc
	taps     []func(b []byte) []byte

	host   string
	port   int
	http   *http.Server
	listen net.Listener
	ready  chan struct{}
}

type prefixRoute struct {
	prefix  string
	handler http.HandlerFunc
}

// New builds a server for host:port (port 0 = OS-assigned).
func New(host string, port int) *Server {
	return &Server{
		exact:    map[string]http.HandlerFunc{},
		upgrades: map[string]http.HandlerFunc{},
		host:     host,
		port:     port,
		ready:    make(chan struct{}),
	}
}

// RegisterExact registers an exact-path route.
func (s *Server) RegisterExact(path string, h http.HandlerFunc) {
	s.mu.Lock()
	s.exact[path] = h
	s.mu.Unlock()
}

// RegisterPrefix registers a prefix route; the longest prefix wins.
func (s *Server) RegisterPrefix(prefix string, h http.HandlerFunc) {
	s.mu.Lock()
	s.prefix = append(s.prefix, prefixRoute{prefix: prefix, handler: h})
	s.mu.Unlock()
}

// RegisterUpgrade registers a route for protocol upgrades (websocket); it
// takes precedence over normal routes. The handler owns the connection
// upgrade (hijack / gorilla) and the full response lifecycle.
func (s *Server) RegisterUpgrade(path string, h http.HandlerFunc) {
	s.mu.Lock()
	s.upgrades[path] = h
	s.mu.Unlock()
}

// RegisterFallback claims the single fallback seat (dsh webserver contract:
// a second claim is an error).
func (s *Server) RegisterFallback(h http.HandlerFunc) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fallback != nil {
		return fmt.Errorf("webserver: fallback seat already claimed")
	}
	s.fallback = h
	return nil
}

// TapIndex registers an index.html transform (dsh applyIndexTaps: the boot
// manifest injection runs every tap over every index response).
func (s *Server) TapIndex(fn func(b []byte) []byte) (func(), error) {
	s.mu.Lock()
	s.taps = append(s.taps, fn)
	s.mu.Unlock()
	fnPtr := reflect.ValueOf(fn).Pointer()
	return func() {
		s.mu.Lock()
		for i, t := range s.taps {
			if reflect.ValueOf(t).Pointer() == fnPtr {
				s.taps = append(s.taps[:i], s.taps[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
	}, nil
}

// ApplyIndexTaps runs the registered transforms (called by the fallback
// handler serving index.html).
func (s *Server) ApplyIndexTaps(data []byte) []byte {
	s.mu.RLock()
	taps := append([]func(b []byte) []byte(nil), s.taps...)
	s.mu.RUnlock()
	out := data
	for _, t := range taps {
		out = t(out)
	}
	return out
}

// Start binds and serves until the context is canceled. Loopback hosts bind
// BOTH 127.0.0.1 and ::1: browsers resolving "localhost" often prefer IPv6,
// and a single-stack listener breaks the websocket handshake.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", s.host, s.port))
	if err != nil {
		return fmt.Errorf("webserver: %w", err)
	}
	s.listen = ln
	port := s.Port()

	var ln6 net.Listener
	if s.host == "127.0.0.1" || s.host == "localhost" {
		// ::1 绑定失败不致命（无 IPv6 栈的环境继续单栈服务）。
		ln6, _ = net.Listen("tcp", fmt.Sprintf("[::1]:%d", port))
	}

	close(s.ready)
	s.http = &http.Server{
		Handler:           http.HandlerFunc(s.route),
		ReadHeaderTimeout: 30 * time.Second,
	}
	context.AfterFunc(ctx, func() {
		shutCtx, cancel := context.WithTimeoutCause(
			context.Background(), 5*time.Second, errors.New("http graceful-shutdown deadline"))
		defer cancel()
		_ = s.http.Shutdown(shutCtx)
	})
	if ln6 != nil {
		go func() {
			_ = s.http.Serve(ln6)
		}()
	}
	err = s.http.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Addr returns the bound address (valid after Start; port 0 resolves).
func (s *Server) Addr() string {
	if s.listen == nil {
		return fmt.Sprintf("%s:%d", s.host, s.port)
	}
	return s.listen.Addr().String()
}

// AddrString is the Addr() method published under a stable name so the
// shell-env webserver contributor (and other registry adapters) can pick
// it up via a minimal interface without importing infra/httpserver.
func (s *Server) AddrString() string { return s.Addr() }

// Port returns the bound port.
func (s *Server) Port() int {
	if s.listen == nil {
		return s.port
	}
	if a, ok := s.listen.Addr().(*net.TCPAddr); ok {
		return a.Port
	}
	return s.port
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// 1. Upgrades first — but only for genuine upgrade handshakes. A plain
	// GET to the same path (the SSE downlinks share /api/events.mux with the
	// websocket upgrade) falls through to the exact routes.
	s.mu.RLock()
	up, ok := s.upgrades[path]
	s.mu.RUnlock()
	if ok && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		up(w, r)
		return
	}

	// 2. Exact.
	s.mu.RLock()
	ex, ok := s.exact[path]
	s.mu.RUnlock()
	if ok {
		ex(w, r)
		return
	}

	// 3. Longest prefix.
	s.mu.RLock()
	best := ""
	var bestH http.HandlerFunc
	for _, pr := range s.prefix {
		if strings.HasPrefix(path, pr.prefix) && len(pr.prefix) > len(best) {
			best = pr.prefix
			bestH = pr.handler
		}
	}
	s.mu.RUnlock()
	if bestH != nil {
		bestH(w, r)
		return
	}

	// 4. Fallback seat.
	s.mu.RLock()
	fb := s.fallback
	s.mu.RUnlock()
	if fb != nil {
		fb(w, r)
		return
	}
	http.NotFound(w, r)
}

// Ready returns a channel closed once the listener is bound (port 0
// resolves then).
func (s *Server) Ready() <-chan struct{} { return s.ready }

func init() { loader.Register("webserver", Plugin()) }

// Plugin provides the webServer service and serves until the fiber unloads
// (dsh: webserver plugin, host/port config, ready = bound listener).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "webserver",
		Apply: func(ctx *cordis.Context, config any) error {
			host, port := "127.0.0.1", 3080
			if m, ok := config.(map[string]any); ok {
				if h, ok := m["host"].(string); ok && h != "" {
					host = h
				}
				if p, ok := m["port"].(int); ok && p >= 0 {
					port = p
				}
			}
			// 安全约束（dsh web-startup 同款）：非 loopback 监听拒绝。
			if host != "127.0.0.1" && host != "localhost" && host != "::1" {
				return fmt.Errorf("webserver: host %q rejected (loopback only)", host)
			}
			srv := New(host, port)
			if err := ctx.Go(func(gctx context.Context) error {
				return srv.Start(gctx)
			}); err != nil {
				return err
			}
			_, err := ctx.Provide("webServer", srv, nil)
			return err
		},
	}
}
