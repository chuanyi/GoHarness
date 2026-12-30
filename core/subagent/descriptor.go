// The durable subagent-child descriptor: the versioned, model-hidden
// `subagent/descriptor` session event that identifies every session-backed
// subagent and records whether it is one-shot or continuable. Continuable
// descriptors additionally preserve the declared composition required for
// cold resume. Providers append it turn-enclosed in the child's initial
// turn.
//
// The descriptor deliberately snapshots explicit fields rather than a
// merge-extensible options object, and omits subagentDepth (cold resume
// trusts the persisted header's delegationDepth as the monotone floor) and
// outputSchema (one activation's result contract). Per-activation knobs
// such as maxTokens are omitted for the same reason: they budget one
// activation.
package subagent

import (
	"encoding/json"
	"fmt"

	"go-harness/core/session"
	"go-harness/util/losslessjson"
)

// SubagentDescriptorVersion is the current descriptor format version,
// stamped into every appended descriptor event and required verbatim by
// FoldDescriptor (dsh SUBAGENT_DESCRIPTOR_VERSION).
const SubagentDescriptorVersion = 2

// Descriptor modes (dsh descriptor mode union).
const (
	DescriptorModeOneShot     = "one-shot"
	DescriptorModeContinuable = "continuable"
)

// DescriptorData is the supported durable subagent identity and optional
// continuation composition (dsh SubagentDescriptorData). One-shot records
// carry only identity; continuable records also carry their resumable
// composition.
type DescriptorData struct {
	Version  int    `json:"version"`
	Mode     string `json:"mode"`
	Provider string `json:"provider"`
	// Label is the initial delegation's short description, kept as the
	// child's durable creation label. Optional for one-shot; required for
	// continuable.
	Label         string `json:"label,omitempty"`
	AgentProvider string `json:"agentProvider,omitempty"`
	AgentModel    string `json:"agentModel,omitempty"`
	Persona       string `json:"persona,omitempty"`
	// ToolFilter is the child tool scoping reapplied on resume; nil when
	// undeclared.
	ToolFilter *ToolFilter `json:"toolFilter,omitempty"`
}

var descriptorBaseKeys = map[string]bool{"version": true, "mode": true, "provider": true, "label": true}
var continuableDescriptorKeys = func() map[string]bool {
	keys := map[string]bool{}
	for k := range descriptorBaseKeys {
		keys[k] = true
	}
	for _, k := range []string{"agentProvider", "agentModel", "persona", "toolFilter"} {
		keys[k] = true
	}
	return keys
}()

// SnapshotDescriptor validates and detaches descriptor inputs into the
// durable payload before any tool or provider work begins (dsh
// snapshotSubagentDescriptor) — the same detached lossless-JSON boundary
// the session log itself enforces, applied early so a synchronous
// validation failure rejects the tool call without creating a child.
func SnapshotDescriptor(input DescriptorData) (DescriptorData, error) {
	// 无损往返校验：非法值在创建前拒绝，而不是把坏字节写进日志。
	raw, err := losslessjson.Marshal(input)
	if err != nil {
		return DescriptorData{}, fmt.Errorf("subagent descriptor is not losslessly JSON-serializable: %w", err)
	}
	value, err := losslessjson.Unmarshal(raw)
	if err != nil {
		return DescriptorData{}, fmt.Errorf("subagent descriptor is not losslessly JSON-serializable: %w", err)
	}
	var out DescriptorData
	if err := json.Unmarshal(raw, &out); err != nil {
		return DescriptorData{}, fmt.Errorf("subagent descriptor is not losslessly JSON-serializable: %w", err)
	}
	_ = value
	return out, nil
}

// FoldDescriptor folds a persisted child log to its supported descriptor
// (dsh foldSubagentDescriptor). The first `subagent/descriptor` event at or
// after seedLength is authoritative — the establishing provider appends
// exactly one in the child's own suffix, so a later same-type event cannot
// rewrite the declared composition, and an ancestor descriptor replayed by
// a fork seed is ignored. Returns ok=false when the suffix has no
// descriptor or its version is not the current one (the child cannot be
// classified by this runtime); an error means a current-version payload
// does not match its complete declared schema (deterministic data damage).
func FoldDescriptor(events []session.Event, seedLength int) (DescriptorData, bool, error) {
	for i := seedLength; i < len(events); i++ {
		if events[i].Type != "subagent/descriptor" {
			continue
		}
		return parseDescriptor(events[i].Data)
	}
	return DescriptorData{}, false, nil
}

// parseDescriptor validates one persisted descriptor payload (dsh
// parseSubagentDescriptor).
func parseDescriptor(data losslessjson.Value) (DescriptorData, bool, error) {
	rec, ok := data.(map[string]any)
	if !ok {
		return DescriptorData{}, false, fmt.Errorf("persisted subagent descriptor payload must be an object")
	}
	ver, err := numberInt64(rec["version"])
	if err != nil || int(ver) != SubagentDescriptorVersion {
		// 版本缺失/畸形/不符：本运行时无法分类（undefined 语义）。
		return DescriptorData{}, false, nil
	}
	mode, _ := rec["mode"].(string)
	if mode != DescriptorModeOneShot && mode != DescriptorModeContinuable {
		return DescriptorData{}, false, fmt.Errorf(`persisted subagent descriptor mode must be "one-shot" or "continuable"`)
	}
	keys := descriptorBaseKeys
	if mode == DescriptorModeContinuable {
		keys = continuableDescriptorKeys
	}
	for key := range rec {
		if !keys[key] {
			return DescriptorData{}, false, fmt.Errorf("persisted subagent descriptor payload has unknown field %q", key)
		}
	}
	provider, _ := rec["provider"].(string)
	if provider == "" {
		return DescriptorData{}, false, fmt.Errorf("persisted subagent descriptor provider must be a string")
	}
	if mode == DescriptorModeOneShot {
		out := DescriptorData{Version: SubagentDescriptorVersion, Mode: mode, Provider: provider}
		if label, has := rec["label"]; has {
			s, _ := label.(string)
			out.Label = s
		}
		return out, true, nil
	}
	label, _ := rec["label"].(string)
	if label == "" {
		return DescriptorData{}, false, fmt.Errorf("persisted subagent descriptor label must be a string")
	}
	out := DescriptorData{Version: SubagentDescriptorVersion, Mode: mode, Provider: provider, Label: label}
	if v, has := rec["agentProvider"]; has {
		out.AgentProvider, _ = v.(string)
	}
	if v, has := rec["agentModel"]; has {
		out.AgentModel, _ = v.(string)
	}
	if v, has := rec["persona"]; has {
		out.Persona, _ = v.(string)
	}
	if v, has := rec["toolFilter"]; has {
		filter, err := parseToolFilter(v)
		if err != nil {
			return DescriptorData{}, false, err
		}
		out.ToolFilter = filter
	}
	return out, true, nil
}

// parseToolFilter validates and reconstructs a persisted tool restriction
// (dsh parseToolFilter).
func parseToolFilter(value losslessjson.Value) (*ToolFilter, error) {
	rec, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("persisted subagent descriptor toolFilter must be an object")
	}
	for key := range rec {
		if key != "allow" && key != "deny" {
			return nil, fmt.Errorf("persisted subagent descriptor toolFilter has unknown field %q", key)
		}
	}
	filter := &ToolFilter{}
	if allow, has := rec["allow"]; has {
		arr, isArr := allow.([]any)
		if !isArr {
			return nil, fmt.Errorf("persisted subagent descriptor toolFilter.allow must be an array of strings")
		}
		for _, entry := range arr {
			s, isStr := entry.(string)
			if !isStr {
				return nil, fmt.Errorf("persisted subagent descriptor toolFilter.allow must be an array of strings")
			}
			filter.Allow = append(filter.Allow, s)
		}
	}
	if deny, has := rec["deny"]; has {
		arr, isArr := deny.([]any)
		if !isArr {
			return nil, fmt.Errorf("persisted subagent descriptor toolFilter.deny must be an array of strings")
		}
		for _, entry := range arr {
			s, isStr := entry.(string)
			if !isStr {
				return nil, fmt.Errorf("persisted subagent descriptor toolFilter.deny must be an array of strings")
			}
			filter.Deny = append(filter.Deny, s)
		}
	}
	if len(filter.Allow) == 0 && len(filter.Deny) == 0 {
		return nil, fmt.Errorf("persisted subagent descriptor toolFilter must declare allow and/or deny")
	}
	return filter, nil
}

// SeedDescriptorTurn builds the child's creation seed: any inherited
// parent-history prefix followed by one model-hidden, between-turn
// descriptor event (dsh seedDescriptorTurn). Staging through the session
// prepare path assigns sequence numbers and enforces the same lossless-JSON
// rules the durable log does.
func SeedDescriptorTurn(childID string, seed []session.Event, descriptor DescriptorData) []session.Event {
	out := append([]session.Event(nil), seed...)
	raw, err := losslessjson.Marshal(descriptor)
	if err != nil {
		// 快照阶段已校验；此处仅为防御。
		panic(fmt.Sprintf("subagent: descriptor not lossless: %v", err))
	}
	data, err := losslessjson.Unmarshal(raw)
	if err != nil {
		panic(fmt.Sprintf("subagent: descriptor round-trip failed: %v", err))
	}
	out = append(out, session.Event{Type: "subagent/descriptor", Data: data})
	return out
}

// numberInt64 reads one lossless number as an int64 (json.Number, int64,
// or float64 — the construction paths in this process).
func numberInt64(v losslessjson.Value) (int64, error) {
	switch n := v.(type) {
	case json.Number:
		return n.Int64()
	case int64:
		return n, nil
	case float64:
		return int64(n), nil
	case int:
		return int64(n), nil
	default:
		return 0, fmt.Errorf("not a number")
	}
}
