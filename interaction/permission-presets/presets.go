// Package presets is the Go port of @deepseek-ai/dsh-permission-presets:
// the ctx service "permission" that applies permission presets — each preset
// drives the sandbox mode AND the approval policy together (dsh contract):
//
//	read-only          → sandbox read-only   + approval ask   (only sandbox escalations ask)
//	workspace-write    → sandbox workspace-write + approval ask   (default)
//	danger-full-access → sandbox danger-full-access + approval never (no asks)
//
// The preset is durable (permission/preset session event, in the dsh
// vocabulary) and announced via the permission/preset emit. The
// permission_preset tool lets the model request a switch — itself gated by
// approval, so a headless or unapproved session cannot escalate.
package presets

import (
	"context"
	"encoding/json"
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	"go-harness/core/tools"
	approval "go-harness/interaction/user-approval"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Presets (dsh permission presets).
const (
	PresetReadOnly         = "read-only"
	PresetWorkspaceWrite   = "workspace-write"
	PresetDangerFullAccess = "danger-full-access"
)

// PresetCustom is the derived not-a-preset state (dsh CUSTOM_PRESET): the
// effective knobs match no table entry. Never a switch target.
const PresetCustom = "custom"

// presetSpec is one preset's knob bundle + presentation.
type presetSpec struct {
	sandbox     string
	approval    approval.Policy
	name        string
	description string
}

// presetTable is the deployment's preset table, in declaration order (dsh
// Config.presets default + the read-only entry go-harness ships).
var presetTable = map[string]presetSpec{
	PresetReadOnly: {
		sandbox: sandboxpolicy.ModeReadOnly,
		// dsh shipped composition: read-only + ask, so a sandbox
		// escalation (sandbox_permissions) can still ask the user.
		approval:    approval.PolicyAsk,
		name:        "read-only",
		description: "只读：文件写入与命令执行被拒绝（可逐次申请提权）。",
	},
	PresetWorkspaceWrite: {
		sandbox:     sandboxpolicy.ModeWorkspaceWrite,
		approval:    approval.PolicyAsk,
		name:        "workspace-write",
		description: "工作区内读写：写改与命令执行需逐次审批。",
	},
	PresetDangerFullAccess: {
		sandbox:     sandboxpolicy.ModeDangerFullAccess,
		approval:    approval.PolicyNever,
		name:        "danger-full-access",
		description: "完全权限：所有操作免审批（危险）。",
	},
}

// presetNames returns the table keys in declaration order.
func presetNames() []string {
	return []string{PresetReadOnly, PresetWorkspaceWrite, PresetDangerFullAccess}
}

// PresetEvent is the permission/preset emit (dsh).
var PresetEvent = cordis.NewEmitEvent[PresetPayload]("permission/preset")

// PresetPayload is the permission/preset payload.
type PresetPayload struct {
	AgentID string
	Preset  string
}

// Service is the ctx service "permission" (dsh PermissionPresetService).
type Service struct {
	ctx      *cordis.Context
	ss       *session.Store
	sandbox  *sandboxpolicy.Policy
	approval *approval.Service
	settings interface {
		Get(ns string) map[string]any
	}
}

// New creates the service.
func New(ctx *cordis.Context, ss *session.Store, pol *sandboxpolicy.Policy, app *approval.Service) *Service {
	return &Service{ctx: ctx, ss: ss, sandbox: pol, approval: app}
}

// SetSettingsSource installs the optional settings reader (dsh: the default
// preset lives in the "permission" settings namespace).
func (s *Service) SetSettingsSource(svc interface {
	Get(ns string) map[string]any
}) {
	s.settings = svc
}

// DefaultPreset resolves the preset for newly created sessions: the
// "permission" settings namespace's defaultPreset, else workspace-write.
func (s *Service) DefaultPreset() string {
	if s.settings != nil {
		if v, ok := s.settings.Get("permission")["defaultPreset"].(string); ok && s.validPreset(v) {
			return v
		}
	}
	return PresetWorkspaceWrite
}

// Catalog is the dsh 0.1.7 permissionPresets.catalog value: every
// selectable preset, the presets eligible as a future-session default (the
// same table here — go-harness has no session-only "auto" preset), and the
// default a composition uses when its Config omits one.
func (s *Service) Catalog() map[string]any {
	options := make([]map[string]any, 0, len(presetNames()))
	for _, name := range presetNames() {
		spec := presetTable[name]
		options = append(options, map[string]any{"value": name, "name": spec.name, "description": spec.description})
	}
	return map[string]any{
		"options":        options,
		"defaultOptions": options,
		"defaultPreset":  PresetWorkspaceWrite,
	}
}

// Names returns the switchable preset names in declaration order.
func (s *Service) Names() []string { return presetNames() }

func (s *Service) validPreset(name string) bool {
	_, ok := presetTable[name]
	return ok
}

// derive resolves the effective preset for folded knob values (dsh derive):
// a still-matching last selection wins, else the first table match, else
// "custom".
func (s *Service) derive(preset, mode, policy string) string {
	if preset != "" {
		if spec, ok := presetTable[preset]; ok && spec.sandbox == mode && spec.approval == policy {
			return preset
		}
	}
	for _, name := range presetNames() {
		spec := presetTable[name]
		if spec.sandbox == mode && spec.approval == policy {
			return name
		}
	}
	return PresetCustom
}

// SelectFor builds the "permissions" projection value for a session (dsh
// PermissionPresetService.selectFor): every table option plus the current
// value. Returns ok=false when the session is unknown.
func (s *Service) SelectFor(agentID string) (map[string]any, bool) {
	sess, ok := s.ss.Get(agentID)
	if !ok {
		return nil, false
	}
	preset := ""
	mode := sandboxpolicy.ModeWorkspaceWrite
	policy := approval.PolicyAsk
	for _, ev := range sess.Events() {
		switch ev.Type {
		case "permission/preset":
			var p struct {
				Preset string `json:"preset"`
			}
			if decodeEvent(ev, &p) {
				preset = p.Preset
			}
		case "sandbox/mode":
			var m struct {
				Mode string `json:"mode"`
			}
			if decodeEvent(ev, &m) && m.Mode != "" {
				mode = m.Mode
			}
		case "approval/policy":
			var a struct {
				Policy string `json:"policy"`
			}
			if decodeEvent(ev, &a) && a.Policy != "" {
				policy = a.Policy
			}
		}
	}
	current := s.derive(preset, mode, policy)
	options := make([]map[string]any, 0, 4)
	for _, name := range presetNames() {
		spec := presetTable[name]
		options = append(options, map[string]any{"value": name, "name": spec.name, "description": spec.description})
	}
	if current == PresetCustom {
		options = append(options, map[string]any{
			"value": PresetCustom, "name": "Custom",
			"description": "当前沙箱与审批设置不匹配任何预设。",
		})
	}
	return map[string]any{"options": options, "currentValue": current}, true
}

// PinInitial fills every missing permission fact for a session (dsh
// pinInitialPermission): a genuinely fresh session gets the current default
// preset + both knob events; a partially initialized one only gains the
// missing facts.
func (s *Service) PinInitial(agentID string) {
	sess, ok := s.ss.Get(agentID)
	if !ok {
		return
	}
	hasPreset, hasMode, hasPolicy := false, false, false
	for _, ev := range sess.Events() {
		switch ev.Type {
		case "permission/preset":
			hasPreset = true
		case "sandbox/mode":
			hasMode = true
		case "approval/policy":
			hasPolicy = true
		}
	}
	if !hasPreset && !hasMode && !hasPolicy {
		name := s.DefaultPreset()
		spec := presetTable[name]
		sess.Append("permission/preset", map[string]any{"preset": name})
		_ = s.sandbox.SetMode(agentID, spec.sandbox)
		_ = s.approval.SetPolicy(agentID, spec.approval)
		return
	}
	if !hasMode {
		_ = s.sandbox.SetMode(agentID, sandboxpolicy.ModeWorkspaceWrite)
	}
	if !hasPolicy {
		_ = s.approval.SetPolicy(agentID, approval.PolicyAsk)
	}
}

// decodeEvent unmarshals a log event's data into v.
func decodeEvent(ev session.Event, v any) bool {
	raw, err := losslessjson.Marshal(ev.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

// ApplyPreset is the trusted user command. Model calls must use requestPreset.
func (s *Service) ApplyPreset(agentID, preset string) error {
	sess, ok := s.ss.Get(agentID)
	if !ok {
		return fmt.Errorf("permission: session not found")
	}
	return s.commit(context.Background(), sess, -1, preset, "")
}

func (s *Service) requestPreset(ctx context.Context, rc tools.RunContext, preset string) error {
	if !s.validPreset(preset) {
		return fmt.Errorf("permission: unknown preset %q", preset)
	}
	sess, ok := s.ss.Get(rc.AgentID)
	if !ok || sess != rc.Session || rc.AgentID == "" || rc.CallID == "" || s.approval == nil {
		return fmt.Errorf("permission: missing approval scope or service")
	}
	cursor := sess.EventsCount()
	// Freeze the displayed target. Never reread model arguments after the ask.
	outcome, id := s.approval.RequestWithID(approval.Request{
		AgentID: rc.AgentID, CallID: rc.CallID, ToolName: "permission_preset",
		Arguments: map[string]any{"preset": preset}, Signal: ctx,
	})
	if outcome != approval.OutcomeAllowedOnce {
		return fmt.Errorf("permission: approval %s", outcome)
	}
	return s.commit(ctx, sess, cursor, preset, id)
}

func (s *Service) commit(ctx context.Context, sess *session.Session, cursor int, preset, approvalID string) error {
	spec, ok := presetTable[preset]
	if !ok {
		return fmt.Errorf("permission: unknown preset %q", preset)
	}
	if err := s.ss.CommitPermissions(ctx, sess, cursor, spec.sandbox, spec.approval, preset, approvalID); err != nil {
		return err
	}
	cordis.Emit(s.ctx, sandboxpolicy.ModeEvent, sandboxpolicy.ModePayload{AgentID: sess.ID(), Mode: spec.sandbox})
	cordis.Emit(s.ctx, PresetEvent, PresetPayload{AgentID: sess.ID(), Preset: preset})
	return nil
}

func init() { loader.Register("permission-presets", Plugin()) }

// Plugin provides the permission service and the permission_preset tool
// (dsh: permission-presets inject = ['shell','approval','sessions'] subset;
// the shell/sandbox providers arrive with Phase 2c-3b confinement).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "permission-presets",
		Inject: []string{"sessions", "sandboxPolicy", "approval", "tools"},
		Apply: func(ctx *cordis.Context, config any) error {
			ss, ok := cordis.GetAs[*session.Store](ctx, "sessions")
			if !ok {
				return fmt.Errorf("permission-presets: sessions service missing")
			}
			pol, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy")
			if !ok {
				return fmt.Errorf("permission-presets: sandboxPolicy service missing")
			}
			app, ok := cordis.GetAs[*approval.Service](ctx, "approval")
			if !ok {
				return fmt.Errorf("permission-presets: approval service missing")
			}
			svc := New(ctx, ss, pol, app)
			// 审批门禁的沙箱模式分层（dsh sandbox-policy/approval 集成）：
			// danger-full-access 免审批、read-only 不弹框。
			app.SetSandboxPolicy(pol)
			if _, err := ctx.Provide("permission", svc, nil); err != nil {
				return err
			}
			// 可选依赖：settings 服务（默认预设住在 "permission" 命名空间，
			// 该命名空间由 apiproxy 注册——挂载顺序晚于本插件，运行时读）。
			if settingsSvc, ok := cordis.GetAs[interface {
				Get(ns string) map[string]any
			}](ctx, "settings"); ok {
				svc.SetSettingsSource(settingsSvc)
			}
			// 会话创建即补齐权限事实（dsh pinInitialPermission）：
			// permission/preset + sandbox/mode + approval/policy。
			disposePin, err := cordis.On(ctx, session.SessionCreated, func(p session.CreatedPayload) {
				svc.PinInitial(p.Session.ID())
			})
			if err != nil {
				return err
			}
			if err := registerPresetTool(ctx, svc); err != nil {
				disposePin()
				return err
			}
			return ctx.Effect(func() (func() error, error) {
				return func() error { disposePin(); return nil }, nil
			})
		},
	}
}

// registerPresetTool registers permission_preset (approval-gated escalation).
func registerPresetTool(ctx *cordis.Context, svc *Service) error {
	toolls, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("permission-presets: tools service missing")
	}
	dispose, err := toolls.Register(&tools.ToolDefinition{
		Name:            "permission_preset",
		Description:     "切换当前会话的权限预设（read-only / workspace-write / danger-full-access），影响文件写入、命令执行与审批策略。",
		Parameters:      losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{"preset":{"type":"string","enum":["read-only","workspace-write","danger-full-access"]}},"required":["preset"],"additionalProperties":false}`)),
		ConcurrencySafe: true,
		// A single mandatory in-body ask replaces the sandbox-dependent hook.
		RequiresApproval: false,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			m, _ := args.(map[string]any)
			preset, _ := m["preset"].(string)
			if len(m) != 1 {
				return nil, fmt.Errorf("permission: expected only preset")
			}
			if err := svc.requestPreset(ctx, rc, preset); err != nil {
				return nil, err
			}
			return map[string]any{"preset": preset}, nil
		},
		Render: func(_ losslessjson.Value, value losslessjson.Value) ([]llm.ContentBlock, error) {
			m, _ := value.(map[string]any)
			return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("权限预设已切换为 %v", m["preset"]))}, nil
		},
	})
	if err != nil {
		return err
	}
	return ctx.Effect(func() (func() error, error) {
		return func() error { dispose(); return nil }, nil
	})
}
