package pluginmanagercontroller

// The Go-implementable subset of dsh plugin management: go-harness mounts
// one static profile (cordis.yml) and cannot install npm bundles (a Go host
// cannot load TypeScript plugins), so
//
//   - listPlugins answers the loader's top-level entries with their
//     runtime state; each row's patchId is its cordis.yml entry id, or a
//     readOnlyReason (management-required for the hosting/management
//     plumbing, unaddressable when the entry is not a top-level row);
//   - listBundles answers one read-only pseudo bundle ("go-harness", the
//     cordis.yml profile) whose rows are those entries — the Web plugin
//     page shows plugin switches only inside bundle cards;
//   - setPluginEnabled rewrites that entry's `disabled:` line in place
//     (comments and layout survive; the loader's own write-back would
//     re-marshal the whole file) and answers restart-required: the running
//     composition keeps its entries until restart, as dsh does without HMR.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	gateway "go-harness/host/typert/gateway"
	"go-harness/util/atomicfile"
)

// ProfileBundle is the pseudo bundle naming the cordis.yml profile.
const ProfileBundle = "go-harness"

// protectedModules mirrors dsh protectedModules with go-harness names: the
// plumbing that serves the management page itself.
var protectedModules = map[string]bool{
	"boot": true, "plugin-manager-controller": true, "plugin-inventory": true,
	"typert-gateway": true, "typert-registry": true, "typert-loader": true,
	"webserver": true, "frontend-static": true, "tools": true,
}

// profile reads and writes the static composition.
type profile struct {
	entries    func() []loader.Entry
	phase      func(id string) any
	configPath func() string
	mu         sync.Mutex // serializes config writes (dsh profile lock)
}

// PluginInfo is dsh PluginInfo (PluginInventoryEntry + patch target).
type PluginInfo struct {
	EntryID           string `json:"entryId"`
	ModuleName        string `json:"moduleName"`
	Enabled           bool   `json:"enabled"`
	ConfiguredEnabled bool   `json:"configuredEnabled"`
	IncludeID         string `json:"includeId,omitempty"`
	MCPServer         string `json:"mcpServer,omitempty"`
	MCPTransport      string `json:"mcpTransport,omitempty"`
	FiberPhase        any    `json:"fiberPhase"`
	PatchID           string `json:"patchId,omitempty"`
	ReadOnlyReason    string `json:"readOnlyReason,omitempty"`
}

func newProfile(ctx *cordis.Context) *profile {
	ld := func() *loader.Loader {
		if ctx == nil {
			return nil
		}
		l, _ := cordis.GetAs[*loader.Loader](ctx, "pluginLoader")
		return l
	}
	return &profile{
		entries: func() []loader.Entry {
			if l := ld(); l != nil {
				return l.Entries()
			}
			return nil
		},
		phase: func(id string) any {
			l := ld()
			if l == nil {
				return nil
			}
			f := l.Fiber(id)
			if f == nil || f.State() == cordis.Disposed {
				return nil
			}
			return f.State().String()
		},
		configPath: func() string {
			if ctx == nil {
				return ""
			}
			p, _ := cordis.GetAs[string](ctx, "pluginConfigPath")
			return p
		},
	}
}

// listPlugins answers every top-level plugin entry (dsh listPlugins).
func (p *profile) listPlugins() []PluginInfo {
	var data []byte
	if path := p.configPath(); path != "" {
		data, _ = os.ReadFile(path)
	}
	out := []PluginInfo{}
	for _, e := range profileEntries(p.configPath(), data, p.entries()) {
		info := PluginInfo{EntryID: e.ID, ModuleName: e.Name, Enabled: !e.Disabled,
			ConfiguredEnabled: e.desired, IncludeID: e.include}
		if e.include == "" {
			info.FiberPhase = p.phase(e.ID)
		}
		if e.Name == "mcp-client" {
			info.MCPServer, _ = e.Config["serverName"].(string)
			info.MCPTransport, _ = e.Config["transport"].(string)
			if info.MCPTransport == "" {
				if _, ok := e.Config["url"]; ok {
					info.MCPTransport = "streamable-http"
				} else if _, ok := e.Config["command"]; ok {
					info.MCPTransport = "stdio"
				}
			}
		}
		switch {
		case protectedModules[e.Name]:
			info.ReadOnlyReason = "management-required"
		case !e.writable:
			info.ReadOnlyReason = "unaddressable"
		default:
			info.PatchID = e.ID
		}
		out = append(out, info)
	}
	return out
}

// listBundles answers the read-only profile pseudo bundle.
func (p *profile) listBundles() []map[string]any {
	plugins := p.listPlugins()
	if len(plugins) == 0 {
		return []map[string]any{}
	}
	rows := make([]map[string]any, 0, len(plugins))
	for _, pl := range plugins {
		rows = append(rows, map[string]any{"rowId": pl.EntryID, "moduleName": pl.ModuleName, "entryId": pl.EntryID})
	}
	return []map[string]any{{
		"name":           ProfileBundle,
		"description":    "go-harness 静态组合（cordis.yml）；插件开关写入配置文件，重启后生效",
		"enabled":        true,
		"installed":      true,
		"optional":       false,
		"removable":      false,
		"readOnlyReason": "management-required",
		"rows":           rows,
		"overrides":      []any{},
	}}
}

// managementFailure is a dsh ManagementError code carried to the result.
type managementFailure struct{ code, diagnostic string }

func (m *managementFailure) Error() string { return m.code }

// setPluginEnabled persists one entry's desired enablement (dsh
// setPluginEnabled) and answers the dsh ChangeResult.
func (p *profile) setPluginEnabled(id string, enabled bool) map[string]any {
	result := map[string]any{"changed": false, "application": "restart-required", "stage": "enable", "target": id, "enabled": enabled}
	changed, err := p.write(id, enabled)
	if err != nil {
		result["application"] = "failed"
		var mf *managementFailure
		if errors.As(err, &mf) {
			e := map[string]any{"code": mf.code}
			if mf.diagnostic != "" {
				e["diagnostic"] = mf.diagnostic
			}
			result["error"] = e
		} else {
			result["error"] = map[string]any{"code": "operation-error", "diagnostic": err.Error()}
		}
	}
	result["changed"] = changed
	gateway.GlobalEventForwarder().PublishEmit("plugin-manager/changed", []any{map[string]any{"reason": "plugin"}})
	return result
}

func (p *profile) write(id string, enabled bool) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var row *PluginInfo
	for _, pl := range p.listPlugins() {
		if pl.EntryID == id {
			row = &pl
			break
		}
	}
	if row == nil {
		return false, &managementFailure{code: "unknown-plugin"}
	}
	if row.ReadOnlyReason != "" {
		return false, &managementFailure{code: row.ReadOnlyReason}
	}
	path := p.configPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var next []byte
	if row.IncludeID != "" {
		if row.ConfiguredEnabled == enabled {
			return false, nil
		}
		next, err = setIncludeDisabled(data, row.IncludeID, id, !enabled)
	} else {
		next, err = SetEntryDisabled(data, id, !enabled)
	}
	if err != nil {
		return false, &managementFailure{code: "unaddressable", diagnostic: err.Error()}
	}
	if bytes.Equal(next, data) {
		return false, nil
	}
	if err := atomicfile.WriteFile(path, next); err != nil {
		return false, err
	}
	return true, nil
}

// splitLines splits keeping each line's own "\r" (mixed CRLF/LF files).
func splitLines(data []byte) []string { return strings.Split(string(data), "\n") }

// entryBlocks returns [start, end) line ranges of the top-level entries
// with this id: the `- id: <id>` line through the line before the next
// column-0 line.
func entryBlocks(lines []string, id string) [][2]int {
	var out [][2]int
	head := "- id: " + id
	for i, l := range lines {
		if strings.TrimRight(l, "\r \t") != head {
			continue
		}
		end := i + 1
		for end < len(lines) {
			t := strings.TrimRight(lines[end], "\r")
			if t != "" && t[0] != ' ' && t[0] != '\t' {
				break
			}
			end++
		}
		out = append(out, [2]int{i, end})
	}
	return out
}

var disabledLine = regexp.MustCompile(`^  disabled:\s*(true|false)\s*$`)
var nameLine = regexp.MustCompile(`^  name:`)

// SetEntryDisabled rewrites one top-level entry's `disabled:` line,
// inserting `disabled: true` after its name line when absent; the rest of
// the file is untouched byte for byte.
func SetEntryDisabled(data []byte, id string, disabled bool) ([]byte, error) {
	lines := splitLines(data)
	blocks := entryBlocks(lines, id)
	if len(blocks) != 1 {
		return nil, fmt.Errorf("entry %q is not exactly one top-level cordis.yml row", id)
	}
	start, end := blocks[0][0], blocks[0][1]
	eol := ""
	if strings.HasSuffix(lines[start], "\r") {
		eol = "\r"
	}
	want := fmt.Sprintf("  disabled: %t", disabled)
	for i := start + 1; i < end; i++ {
		t := strings.TrimRight(lines[i], "\r")
		if disabledLine.MatchString(t) {
			if t == want {
				return data, nil
			}
			lines[i] = want + eol
			return []byte(strings.Join(lines, "\n")), nil
		}
	}
	if !disabled {
		return data, nil // absent means enabled
	}
	at := start + 1
	for i := start + 1; i < end; i++ {
		if nameLine.MatchString(lines[i]) {
			at = i + 1
			break
		}
	}
	lines = append(lines[:at], append([]string{want + eol}, lines[at:]...)...)
	return []byte(strings.Join(lines, "\n")), nil
}
