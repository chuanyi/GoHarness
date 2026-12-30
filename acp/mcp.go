package acphost

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"gocordis/cordis"

	acp "github.com/coder/acp-go-sdk"

	mcpclient "go-harness/core/mcp-client"
)

// mcpConnectWait bounds the initial connection of a client-named server.
const mcpConnectWait = 30 * time.Second

// mcpPool mounts the MCP servers ACP sessions name. Tools live in the
// global tool runtime, so one server name maps to one mounted client:
// sessions naming the same server with the same configuration share it
// (its tools are visible to exactly those sessions); a different
// configuration under a taken name replaces the mount (the newest
// session wins, e.g. a rotated token).
type mcpPool struct {
	ctx *cordis.Context
	log *slog.Logger

	mu     sync.Mutex
	byName map[string]*mcpMount
}

type mcpMount struct {
	key      string
	dispose  func()
	sessions map[string]bool
}

func newMCPPool(ctx *cordis.Context, log *slog.Logger) *mcpPool {
	return &mcpPool{ctx: ctx, log: log, byName: map[string]*mcpMount{}}
}

// mcpConfig converts one ACP server entry. SSE (not advertised) and ACP
// transports are refused.
func mcpConfig(s acp.McpServer) (mcpclient.Config, error) {
	switch {
	case s.Http != nil:
		headers := map[string]string{}
		for _, h := range s.Http.Headers {
			headers[h.Name] = h.Value
		}
		return mcpclient.Config{StreamableHTTP: &mcpclient.StreamableHTTPConfig{
			Transport: "streamable-http", ServerName: s.Http.Name, URL: s.Http.Url, Headers: headers,
		}}, nil
	case s.Stdio != nil:
		env := map[string]string{}
		for _, e := range s.Stdio.Env {
			env[e.Name] = e.Value
		}
		args := s.Stdio.Args
		if args == nil {
			args = []string{}
		}
		return mcpclient.Config{Stdio: &mcpclient.StdioConfig{
			Transport: "stdio", ServerName: s.Stdio.Name, Command: s.Stdio.Command, Args: args, Env: env,
		}}, nil
	case s.Sse != nil:
		return mcpclient.Config{}, fmt.Errorf("MCP server %q: sse transport is not supported (use http)", s.Sse.Name)
	default:
		return mcpclient.Config{}, fmt.Errorf("unsupported MCP server transport")
	}
}

// acquire mounts (or joins) every server for one session. On failure the
// servers acquired so far are released again.
func (p *mcpPool) acquire(sessionID string, servers []acp.McpServer) error {
	var done []string
	for _, s := range servers {
		cfg, err := mcpConfig(s)
		if err != nil {
			p.release(sessionID, done...)
			return err
		}
		name := serverName(cfg)
		if err := p.join(sessionID, name, cfg); err != nil {
			p.release(sessionID, done...)
			return err
		}
		done = append(done, name)
	}
	// Servers this session named before (session/load) but not now.
	p.mu.Lock()
	keep := map[string]bool{}
	for _, n := range done {
		keep[n] = true
	}
	var stale []string
	for name, m := range p.byName {
		if m.sessions[sessionID] && !keep[name] {
			stale = append(stale, name)
		}
	}
	p.mu.Unlock()
	p.release(sessionID, stale...)
	return nil
}

func serverName(cfg mcpclient.Config) string {
	if cfg.Stdio != nil {
		return cfg.Stdio.ServerName
	}
	return cfg.StreamableHTTP.ServerName
}

// configKey identifies a configuration (map keys marshal sorted).
func configKey(cfg mcpclient.Config) string {
	b, _ := json.Marshal(cfg)
	return string(b)
}

func (p *mcpPool) join(sessionID, name string, cfg mcpclient.Config) error {
	key := configKey(cfg)
	p.mu.Lock()
	if m := p.byName[name]; m != nil {
		if m.key == key {
			m.sessions[sessionID] = true
			p.mu.Unlock()
			return nil
		}
		delete(p.byName, name)
		p.mu.Unlock()
		p.log.Warn("acp: MCP server reconfigured by a newer session; replacing it", "server", name, "session", sessionID)
		m.dispose()
	} else {
		p.mu.Unlock()
	}
	m := &mcpMount{key: key, sessions: map[string]bool{sessionID: true}}
	visible := func(agentID string) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return m.sessions[agentID]
	}
	dispose, err := mcpclient.Mount(p.ctx, cfg, visible, mcpConnectWait)
	if err != nil {
		return err
	}
	m.dispose = dispose
	p.mu.Lock()
	old := p.byName[name]
	p.byName[name] = m
	p.mu.Unlock()
	if old != nil { // a concurrent join mounted it too
		old.dispose()
	}
	return nil
}

// release drops a session from the named servers; a server nobody uses
// any more is unmounted.
func (p *mcpPool) release(sessionID string, names ...string) {
	var gone []func()
	p.mu.Lock()
	for _, name := range names {
		m := p.byName[name]
		if m == nil {
			continue
		}
		delete(m.sessions, sessionID)
		if len(m.sessions) == 0 {
			delete(p.byName, name)
			gone = append(gone, m.dispose)
		}
	}
	p.mu.Unlock()
	for _, d := range gone {
		d()
	}
}

// releaseAll drops a session from every server.
func (p *mcpPool) releaseAll(sessionID string) {
	p.mu.Lock()
	var names []string
	for name, m := range p.byName {
		if m.sessions[sessionID] {
			names = append(names, name)
		}
	}
	p.mu.Unlock()
	p.release(sessionID, names...)
}

// close unmounts everything.
func (p *mcpPool) close() {
	p.mu.Lock()
	all := p.byName
	p.byName = map[string]*mcpMount{}
	p.mu.Unlock()
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		all[name].dispose()
	}
}
