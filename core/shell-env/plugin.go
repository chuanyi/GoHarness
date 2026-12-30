// Package shellenv is the Go port of @deepseek-ai/dsh-shell-env: the
// trusted `DSH_*` environment that every model shell call runs with.
//
// Built-in facts (`DSH_HOME`, `DSH_SHELL=1`, and `DSH_SESSION_ID` for agent
// calls) are owned by the registry itself; other plugins contribute facts
// by registering a Contributor — declared key ownership is checked up
// front so duplicate ownership fails loudly. Each shell tool call asks the
// registry to `Collect()` a fresh overlay; ambient `DSH_*` values are
// discarded by the executor so nested harnesses cannot leak stale
// identities.
//
// P1-11 ships a built-in `DSH_WEB_URL` contributor so the bash / pwsh
// tools can discover the running webserver without env-var plumbing.
package shellenv

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"
)

// ServiceName is the cordis service key (dsh: `shellEnv`).
const ServiceName = "shellEnv"

// EnvPrefix is the trusted namespace (dsh DSH_ENV_PREFIX).
const EnvPrefix = "DSH_"

// Built-in keys reserved to the registry (dsh RESERVED_BASH_ENV_KEYS).
const (
	KeyHome      = "DSH_HOME"
	KeyShell     = "DSH_SHELL"
	KeySessionID = "DSH_SESSION_ID"
	// KeyWebURL is published by the built-in webserver contributor so
	// shell calls can find the running host.
	KeyWebURL = "DSH_WEB_URL"
)

var reservedKeys = map[string]bool{
	KeyHome:      true,
	KeyShell:     true,
	KeySessionID: true,
}

// envKeySuffix matches a DSH_* suffix: a single capital letter followed
// by zero or more [A-Z0-9_] (dsh BASH_ENV_KEY_SUFFIX).
var envKeySuffix = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// VariableMeta is the model-visible metadata for one managed env var
// (dsh BashEnvVariable).
type VariableMeta struct {
	Description string
}

// Contributor is a plugin-contributed set of DSH_* keys (dsh
// BashEnvContributor).
type Contributor struct {
	// Name is the stable contributor id used in diagnostics and
	// duplicate detection.
	Name string
	// Variables declares every DSH_* key this contributor may return.
	Variables map[string]VariableMeta
	// Resolve returns the values available for one execution. Undeclared
	// or non-string values fail the call (dsh validation rule).
	Resolve func(exec Execution) map[string]string
}

// Execution is the per-call context the resolver receives (dsh
// ToolExecution's shell-relevant fields).
type Execution struct {
	// SessionID is the calling agent's session id, "" when no agent.
	SessionID string
}

// Registry is the ctx service "shellEnv" (dsh ShellEnvRegistry).
type Registry struct {
	home string

	mu           sync.Mutex
	contributors map[string]*contributorState
	keyOwners    map[string]string
}

type contributorState struct {
	c    Contributor
	vars []string // sorted keys for stable diagnostics
}

// NewRegistry builds a registry rooted at home.
func NewRegistry(home string) *Registry {
	return &Registry{
		home:         home,
		contributors: map[string]*contributorState{},
		keyOwners:    map[string]string{},
	}
}

// Register adds a contributor. Returns a disposer that releases the keys.
// The caller is expected to dispose on plugin unload.
func (r *Registry) Register(c Contributor) (func() error, error) {
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return nil, fmt.Errorf("shell-env: contributor name must be non-empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.contributors[name]; dup {
		return nil, fmt.Errorf(`shell-env: contributor %q is already registered`, name)
	}
	keys := make([]string, 0, len(c.Variables))
	for k, v := range c.Variables {
		if !strings.HasPrefix(k, EnvPrefix) {
			return nil, fmt.Errorf(`shell-env: contributor %q declared invalid key %q (missing %s prefix)`, name, k, EnvPrefix)
		}
		suffix := strings.TrimPrefix(k, EnvPrefix)
		if !envKeySuffix.MatchString(suffix) {
			return nil, fmt.Errorf(`shell-env: contributor %q declared invalid key %q (suffix must match [A-Z][A-Z0-9_]*)`, name, k)
		}
		if reservedKeys[k] {
			return nil, fmt.Errorf(`shell-env: contributor %q cannot own reserved key %q`, name, k)
		}
		if strings.TrimSpace(v.Description) == "" {
			return nil, fmt.Errorf(`shell-env: contributor %q must describe %q`, name, k)
		}
		if owner, exists := r.keyOwners[k]; exists {
			return nil, fmt.Errorf(`shell-env: key %q is already owned by contributor %q; contributor %q cannot also own it`, k, owner, name)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	st := &contributorState{c: c, vars: keys}
	r.contributors[name] = st
	for _, k := range keys {
		r.keyOwners[k] = name
	}
	return func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		cur, ok := r.contributors[name]
		if !ok || cur != st {
			return nil
		}
		delete(r.contributors, name)
		for _, k := range st.vars {
			if r.keyOwners[k] == name {
				delete(r.keyOwners, k)
			}
		}
		return nil
	}, nil
}

// Collect returns the trusted DSH_* overlay for one execution (dsh
// ShellEnvRegistry.collect).
func (r *Registry) Collect(exec Execution) map[string]string {
	out := map[string]string{
		KeyHome:  r.home,
		KeyShell: "1",
	}
	if exec.SessionID != "" {
		out[KeySessionID] = exec.SessionID
	}

	r.mu.Lock()
	names := make([]string, 0, len(r.contributors))
	for name := range r.contributors {
		names = append(names, name)
	}
	r.mu.Unlock()
	sort.Strings(names)

	for _, name := range names {
		r.mu.Lock()
		st, ok := r.contributors[name]
		r.mu.Unlock()
		if !ok || st.c.Resolve == nil {
			continue
		}
		resolved := st.c.Resolve(exec)
		if resolved == nil {
			continue
		}
		for k, v := range resolved {
			if _, declared := st.c.Variables[k]; !declared {
				panic(fmt.Sprintf("shell-env: contributor %q returned undeclared key %q", name, k))
			}
			out[k] = v
		}
	}
	return out
}

// VariableInfo is the (contributor, key, description) snapshot returned
// by List (dsh BashEnvVariableInfo).
type VariableInfo struct {
	Contributor string
	Key         string
	Description string
}

// List enumerates plugin-contributed variables without executing their
// resolvers (dsh ShellEnvRegistry.list).
func (r *Registry) List() []VariableInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]VariableInfo, 0)
	names := make([]string, 0, len(r.contributors))
	for n := range r.contributors {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		st := r.contributors[n]
		for k, v := range st.c.Variables {
			out = append(out, VariableInfo{
				Contributor: n,
				Key:         k,
				Description: v.Description,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// webserverURLer is the minimal surface the built-in webserver contributor
// needs: the resolved "host:port" string. infra/httpserver.Server exposes
// this through AddrString() (an alias of Addr()).
type webserverURLer interface {
	AddrString() string
}

// Plugin is the registered Plugin (dsh: name 'shell-env', inject []).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "shell-env",
		Apply: func(ctx *cordis.Context, _ any) error {
			home := resolveHome(ctx)
			reg := NewRegistry(home)
			if _, err := ctx.Provide(ServiceName, reg, nil); err != nil {
				return err
			}
			// Built-in webserver contributor. The webserver is optional:
			// when absent, the resolver returns nil and shell calls simply
			// see no DSH_WEB_URL (mirrors dsh: contributor yields absent
			// for sessions without webserver context).
			_, err := reg.Register(Contributor{
				Name: "webserver",
				Variables: map[string]VariableMeta{
					KeyWebURL: {
						Description: "Absolute base URL of the running webserver (P1-11 unlock).",
					},
				},
				Resolve: func(_ Execution) map[string]string {
					// Lookup is deferred to call time so a port-0 binding
					// resolves to the real port by the time a tool runs.
					s, ok := cordis.GetAs[webserverURLer](ctx, "webServer")
					if !ok {
						return nil
					}
					addr := s.AddrString()
					if addr == "" {
						return nil
					}
					return map[string]string{KeyWebURL: "http://" + addr}
				},
			})
			return err
		},
	}
}

func init() { loader.Register("shell-env", Plugin()) }

// resolveHome picks the harness home via the home service (matches
// boot.ResolveHome contract: homeProvider exposes DirPath()).
func resolveHome(ctx *cordis.Context) string {
	type homeProvider interface {
		DirPath() string
	}
	if h, ok := cordis.GetAs[homeProvider](ctx, "home"); ok {
		return h.DirPath()
	}
	return ""
}
