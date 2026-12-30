// settings-controller: dsh @deepseek-ai/dsh-api-settings-controller.
//
// Step 6 scope: relocate host/apiproxy/settings.go into this controller,
// provide the settings service via Plugin(), expose wire namespaces.
package settingscontroller

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"gocordis/cordis"
	"gocordis/loader"

	settingssvc "go-harness/core/settings"
	gateway "go-harness/host/typert/gateway"
)

// ServiceName is declared in doc.go.

// CodeSettingsConflict is the client union code for revision mismatches.
const CodeSettingsConflict = "settings-confort"

// wireNamespaces: client-facing namespaces served to the official frontend.
// Mirrors apiproxy/settings.go wireNamespaces. The four "General Settings"
// rows (Language / Appearance / Enter behavior / Permission preset) and
// the welcome-notice flip all write to one of these; missing entries make
// the corresponding row silently revert (settings-scope.recover() re-reads
// the server snapshot on rejection).
//
// dsh's settings.describe lists every namespace the SettingsProvider has
// installed (settings.describe({ redactSecrets: true }) — no whitelist
// filter). The P0-1 hard-coded filter was a temporary simplification that
// suppressed plugin-installed namespaces such as agent-default-model and
// subagent-model-selection. installNamespaces installs the wire-side
// schemas/validates for the official-frontend namespaces (permission /
// ui-settings-general / ui-settings / locale / ui-theme / ui-conversation)
// and lets every other
// plugin install its own namespace.
var wireNamespaces = []string{
	"permission",
	// ui-settings-general: dsh 0.1.7 profile entry of
	// @deepseek-ai/dsh-client-ui-settings-general (volatile
	// welcomeNoticeVersion). The WelcomeNotice reads and acknowledges it;
	// without it the modal cannot save and blocks the UI. Formerly
	// "ui-onboarding" (imported, see renamedNamespaces).
	"ui-settings-general",
	// ui-settings: dsh 0.1.7 profile entry of @deepseek-ai/dsh-client-ui-
	// settings (volatile `enabled` = developer tools); formerly
	// "ui-developer-tools".
	"ui-settings",
	// locale: General Settings → Language row. LocaleSettingsSchema carries
	// an optional {preference} (BCP-47-ish). Absence delegates to the
	// browser. Default `{}` is correct — first-run mirrors "follow browser".
	"locale",
	// ui-theme: General Settings → Appearance (preference + fontSize).
	// ThemeSettingsSchema constrains preference to {light,dark,system} and
	// fontSize to [12,17]. Defaults mirror the dsh product copy.
	"ui-theme",
	// ui-conversation: General Settings → Enter behavior (busyEnter).
	// ConversationSettingsSchema constrains busyEnter to {queue,steer}.
	// Default preserves Enter-as-Queue for running conversations.
	"ui-conversation",
	// ui-chat: General Settings → Conversation display (transcript view).
	// ChatSettingsSchema constrains transcriptView to {normal,compact}.
	// Default preserves the compact process disclosure introduced by Chat.
	"ui-chat",
}

// permissionSettingsSchema builds the schemastery wire shape for the
// permission namespace.
func permissionSettingsSchema() map[string]any {
	consts := []any{
		map[string]any{"type": "const", "value": "read-only", "meta": map[string]any{"description": "read-only"}},
		map[string]any{"type": "const", "value": "workspace-write", "meta": map[string]any{"description": "workspace-write"}},
		map[string]any{"type": "const", "value": "danger-full-access", "meta": map[string]any{"description": "danger-full-access"}},
	}
	uids := []any{3, 4, 5}
	return map[string]any{
		"uid": 1,
		"refs": map[string]any{
			"1": map[string]any{"type": "object", "dict": map[string]any{"defaultPreset": 2}},
			"2": map[string]any{"type": "union", "list": uids},
			"3": consts[0],
			"4": consts[1],
			"5": consts[2],
		},
	}
}

// Controller holds settings-controller's state.
type Controller struct {
	ctx     *cordis.Context
	gateway *gateway.Gateway
	svc     *settingssvc.Service
}

func init() { loader.Register("settings-controller", Plugin()) }

// Plugin builds the controller; reads optional settings service.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "settings-controller",
		Inject: []string{"typertGateway", "settings"},
		Apply: func(ctx *cordis.Context, _ any) error {
			g, ok := cordis.GetAs[*gateway.Gateway](ctx, "typertGateway")
			if !ok {
				return missingErr("typertGateway")
			}
			svc, _ := cordis.GetAs[*settingssvc.Service](ctx, "settings")
			c := &Controller{ctx: ctx, gateway: g, svc: svc}
			if svc != nil {
				c.installNamespaces()
			}
			c.registerMethods()
			_, err := ctx.Provide(ServiceName, c, nil)
			return err
		},
	}
}

// installNamespaces installs the permission schema (which carries the
// type-checking the official frontend relies on). Every other namespace
// is installed by its owning plugin at composition time; settings.describe
// lists them all without a whitelist filter (matches dsh).
func (c *Controller) installNamespaces() {
	permissionOpts := settingssvc.RegisterOptions{
		Defaults: map[string]any{"defaultPreset": "workspace-write"},
		Applies:  "live",
		Schema:   permissionSettingsSchema(),
		Validate: func(value map[string]any) error {
			v, ok := value["defaultPreset"].(string)
			if !ok {
				return fmt.Errorf("defaultPreset must be a string")
			}
			switch v {
			case "read-only", "workspace-write", "danger-full-access":
				return nil
			}
			return fmt.Errorf("unknown permission preset %q", v)
		},
	}
	for _, ns := range wireNamespaces {
		opts := optsForNamespace(ns, permissionOpts)
		if _, err := c.svc.Register(c.ctx, ns, opts); err == nil {
			c.importRenamedSection(ns)
		} else {
			// Plugin-owned namespace already registered (web, web-search-*,
			// agent-default-model, subagent-model-selection, …) is the
			// benign duplicate case and is logged at Debug. Anything else
			// (validation failure on the loaded YAML section, type
			// mismatch between defaults and stored value, etc.) is a real
			// bug — the namespace silently won't be on s.regs and the
			// frontend's settings.mutate will be rejected with
			// "namespace not registered". Log those at Warn so the failure
			// is visible at default log levels.
			if c.svc.Get(ns) != nil {
				c.ctx.Logger().Debug(
					"settings-controller: namespace already installed, leaving plugin-owned schema in place",
					"ns", ns,
					"error", err.Error(),
				)
				continue
			}
			c.ctx.Logger().Warn(
				"settings-controller: failed to register wire namespace — frontend writes will be rejected",
				"ns", ns,
				"error", err.Error(),
			)
		}
	}
}

// renamedNamespaces maps a dsh 0.1.7 namespace to the name its section was
// stored under before (dsh settings imports a legacy settings.yaml section
// into the entry of the new id: ui-onboarding → ui-settings-general,
// ui-developer-tools → ui-settings).
var renamedNamespaces = map[string]string{
	"ui-settings-general": "ui-onboarding",
	"ui-settings":         "ui-developer-tools",
}

// importRenamedSection copies a section stored under the namespace's former
// name into the new one, once: only while the new name has no user section
// yet. The old section stays in the document untouched.
func (c *Controller) importRenamedSection(ns string) {
	old, ok := renamedNamespaces[ns]
	if !ok {
		return
	}
	if _, err := c.svc.ImportRenamed(ns, old); err != nil {
		c.ctx.Logger().Warn("settings-controller: could not import renamed settings section",
			"from", old, "to", ns, "error", err.Error())
	}
}

// autoGenerateOff lists namespaces whose plugin ships its own settings page
// (dsh settings.configure({auto: false})); every other descriptor reports
// autoGenerate true, the dsh default.
var autoGenerateOff = map[string]bool{
	"ui-settings-general": true,
	"ui-settings":         true,
}

// optsForNamespace picks RegisterOptions per namespace.
func optsForNamespace(ns string, permissionOpts settingssvc.RegisterOptions) settingssvc.RegisterOptions {
	if ns == "permission" {
		return permissionOpts
	}
	// ui-settings-general: ship a default that marks the user as having
	// seen the current welcome notice (dsh WELCOME_NOTICE_VERSION in
	// ui-settings-models/src/onboarding-copy.ts). Without this default the
	// value resolves to `{}` and the welcome modal sticks on screen because
	// scope.value[WELCOME_NOTICE_ACK_FIELD] !== current.
	if ns == "ui-settings-general" {
		return settingssvc.RegisterOptions{
			Applies: "live",
			Schema:  anySettingsSchema(),
			Defaults: map[string]any{
				"welcomeNoticeVersion": "2026-08-13.1",
			},
		}
	}
	// ui-settings: developer tools switch (dsh DeveloperToolsSettingsFields,
	// enabled defaults to true).
	if ns == "ui-settings" {
		return settingssvc.RegisterOptions{
			Applies:  "live",
			Schema:   anySettingsSchema(),
			Defaults: map[string]any{"enabled": true},
			Validate: func(value map[string]any) error {
				if v, ok := value["enabled"]; ok {
					if _, isBool := v.(bool); !isBool {
						return fmt.Errorf("ui-settings.enabled must be a boolean")
					}
				}
				return nil
			},
		}
	}
	// locale: General Settings → Language row. LocaleSettingsSchema
	// declares preference as an optional BCP-47-ish string; absent means
	// "follow browser", which is exactly the empty-section default.
	if ns == "locale" {
		return settingssvc.RegisterOptions{
			Applies:  "live",
			Defaults: map[string]any{},
			// Schema must round-trip through the browser SettingsSchemaService:
			// `new Schema({})` would carry no `type` and `Schema.resolve` would
			// throw `unsupported type "undefined"`, which the frontend's decode
			// catches and treats as "unavailable" — the persisted value would
			// silently disappear from the settings panel after a restart. Use
			// a permissive `{type: "any"}` envelope (Go Validate below holds
			// the real constraint) so the wire shape rehydrates cleanly.
			Schema: anySettingsSchema(),
			Validate: func(value map[string]any) error {
				if value == nil {
					return nil
				}
				if _, ok := value["preference"]; !ok {
					return nil
				}
				s, ok := value["preference"].(string)
				if !ok {
					return fmt.Errorf("locale.preference must be a string")
				}
				if s == "" {
					return nil
				}
				if !localeIDPattern.MatchString(s) {
					return fmt.Errorf("locale.preference %q is not a valid BCP-47-like id", s)
				}
				return nil
			},
		}
	}
	// ui-theme: General Settings → Appearance row. ThemeSettingsSchema
	// constrains preference to {light,dark,system} and fontSize to
	// [12,17]. Defaults mirror the dsh product copy. fontSize arrives
	// as float64 on the wire (encoding/json) but as int on the load path
	// (yaml.v3 preserves Go-native scalars — `fontSize: 16` decodes to
	// int); validate accepts both so a YAML integer survives Register
	// and the namespace actually appears in settings.describe after
	// restart.
	if ns == "ui-theme" {
		return settingssvc.RegisterOptions{
			Applies: "live",
			Schema:  anySettingsSchema(),
			Defaults: map[string]any{
				"preference": "system",
				"fontSize":   float64(14),
			},
			Validate: func(value map[string]any) error {
				pref, ok := value["preference"].(string)
				if !ok {
					return fmt.Errorf("ui-theme.preference must be a string")
				}
				switch pref {
				case "light", "dark", "system":
				default:
					return fmt.Errorf("ui-theme.preference %q is not one of {light,dark,system}", pref)
				}
				var size float64
				switch v := value["fontSize"].(type) {
				case float64:
					size = v
				case float32:
					size = float64(v)
				case int:
					size = float64(v)
				case int64:
					size = float64(v)
				default:
					return fmt.Errorf("ui-theme.fontSize must be a number")
				}
				if size < 12 || size > 17 {
					return fmt.Errorf("ui-theme.fontSize %v out of range [12,17]", size)
				}
				return nil
			},
		}
	}
	// ui-conversation: General Settings → Enter behavior row. Schema
	// constrains busyEnter to {queue,steer}; default preserves
	// Enter-as-Queue for running conversations.
	if ns == "ui-conversation" {
		return settingssvc.RegisterOptions{
			Applies: "live",
			Schema:  anySettingsSchema(),
			Defaults: map[string]any{
				"busyEnter": "queue",
			},
			Validate: func(value map[string]any) error {
				be, ok := value["busyEnter"].(string)
				if !ok {
					return fmt.Errorf("ui-conversation.busyEnter must be a string")
				}
				switch be {
				case "queue", "steer":
				default:
					return fmt.Errorf("ui-conversation.busyEnter %q is not one of {queue,steer}", be)
				}
				return nil
			},
		}
	}
	// ui-chat: General Settings → Conversation display row. Schema
	// constrains transcriptView to {normal,compact}; default preserves
	// the compact process disclosure introduced by Chat.
	if ns == "ui-chat" {
		return settingssvc.RegisterOptions{
			Applies: "live",
			Schema:  anySettingsSchema(),
			Defaults: map[string]any{
				"transcriptView": "compact",
			},
			Validate: func(value map[string]any) error {
				tv, ok := value["transcriptView"].(string)
				if !ok {
					return fmt.Errorf("ui-chat.transcriptView must be a string")
				}
				switch tv {
				case "normal", "compact":
				default:
					return fmt.Errorf("ui-chat.transcriptView %q is not one of {normal,compact}", tv)
				}
				return nil
			},
		}
	}
	return settingssvc.RegisterOptions{Applies: "live"}
}

// localeIDPattern mirrors LOCALE_ID_PATTERN from
// web-frontend/packages/client/locale/src/locale-settings.ts: BCP-47-ish
// tags (lang + optional script/region/variant). Kept local to avoid a
// client-only import in the backend.
var localeIDPattern = regexp.MustCompile(`^[A-Za-z]{2,8}(?:-[A-Za-z0-9]{1,8})*$`)

// anySettingsSchema is the schemastery wire envelope for `{type: "any"}`:
// the rehydrated browser schema accepts every value (Schema.e("any") returns
// [data] unconditionally). Used for namespaces whose per-field validation
// already runs on the Go side via Validate; the wire schema only needs to
// round-trip without crashing the browser's SettingsSchemaService.rehydrate.
func anySettingsSchema() map[string]any {
	return map[string]any{"type": "any"}
}

// Typed request structs (gateway.RegisterTyped[T] consumers).
// DecodeEnvelope tries {args:{request:{...}}} first, then top-level —
// both shapes must satisfy the same struct, so json tags stay aligned
// with the dsh zod schema.
type settingsDescribeReq struct{}

type settingsUpdateReq struct {
	Ns               string         `json:"ns"`
	Patch            map[string]any `json:"patch"`
	ExpectedRevision *int           `json:"expectedRevision"`
}

type settingsReplaceReq struct {
	Ns               string         `json:"ns"`
	Section          map[string]any `json:"section"`
	ExpectedRevision *int           `json:"expectedRevision"`
}

type settingsMutateReq struct {
	Ns               string       `json:"ns"`
	Ops              []settingsOp `json:"ops"`
	ExpectedRevision *int         `json:"expectedRevision"`
}

type settingsOp struct {
	Op    string   `json:"op"`
	Path  []string `json:"path"`
	Value any      `json:"value"`
}

type settingsOpenDocumentReq struct{}

// settingsOpenSettingsDocumentReq is the request body for dsh
// settings.openSettingsDocument (v0.1.5-rc.2). Mirrors the wire shape
// `settings/openSettingsDocument` accepts; the dsh signature is
// `(signal: AbortSignal)` but the signal rides on the existing
// {args:{request:{}, signal:...}} envelope, not on the request struct,
// so the Go adapter takes an empty body. Kept separate from
// settingsOpenDocumentReq so a future expansion (path override,
// editor hint) lands in one place.
type settingsOpenSettingsDocumentReq struct{}

// settingsCanOpenAgentPresetDirectoryReq is the request body for dsh
// settings.canOpenAgentPresetDirectory. Returns a boolean describing
// whether this deployment can open a host-owned agent-preset directory
// natively (true when a host opener is available; false to fall back to
// a textual path display).
type settingsCanOpenAgentPresetDirectoryReq struct{}

// settingsOpenAgentPresetDirectoryReq is the request body for dsh
// settings.openAgentPresetDirectory. dsh signature:
//
//	openAgentPresetDirectory(agentPreset: string, signal: AbortSignal)
//
// The Go adapter accepts the preset id via the request body and runs
// the host opener through the cordis context; abort lands on the
// {args:{signal:...}} envelope, not on this struct.
type settingsOpenAgentPresetDirectoryReq struct {
	AgentPreset string `json:"agentPreset"`
}

// registerMethods binds settings.* methods on the typert-gateway.
// Phase 3 #1: all 5 handlers now go through gateway.RegisterTyped[T],
// which auto-decodes the {args:{request:{...}}} envelope + top-level
// fallback (mirroring the Phase 2 #5 migration in session-controller).
//
// v0.1.5-rc.2 added three more: settings.openSettingsDocument (renamed
// from settings.openDocument for dsh parity — the old name stays as an
// alias), settings.canOpenAgentPresetDirectory, and settings.
// openAgentPresetDirectory. All three are no-op on a deployment that
// doesn't have a host opener (returns opened:false / false), mirroring
// dsh's "missing host opener" graceful path.
func (c *Controller) registerMethods() {
	g := c.gateway
	gateway.RegisterTyped[settingsDescribeReq](g, "settings.describe", c.handleDescribe)
	gateway.RegisterTyped[settingsUpdateReq](g, "settings.update", c.handleUpdate)
	gateway.RegisterTyped[settingsReplaceReq](g, "settings.replace", c.handleReplace)
	gateway.RegisterTyped[settingsMutateReq](g, "settings.mutate", c.handleMutate)
	gateway.RegisterTyped[settingsOpenDocumentReq](g, "settings.openDocument", c.handleOpenDocument)
	// v0.1.5-rc.2: dsh renamed settings.openDocument → settings.openSettingsDocument.
	// Keep the old name as an alias for backward compatibility with the
	// pre-rename front-end bundle still in web-dist.
	gateway.RegisterTyped[settingsOpenSettingsDocumentReq](g, "settings.openSettingsDocument", c.handleOpenSettingsDocument)
	gateway.RegisterTyped[settingsCanOpenAgentPresetDirectoryReq](g, "settings.canOpenAgentPresetDirectory", c.handleCanOpenAgentPresetDirectory)
	gateway.RegisterTyped[settingsOpenAgentPresetDirectoryReq](g, "settings.openAgentPresetDirectory", c.handleOpenAgentPresetDirectory)
}

// handleDescribe returns every installed namespace + service flags. There
// is no whitelist filter — dsh's settings.describe lists every namespace
// the SettingsProvider knows about, including plugin-installed ones such
// as agent-default-model and subagent-model-selection.
func (c *Controller) handleDescribe(_ *cordis.Context, _ settingsDescribeReq) (any, *gateway.RpcError) {
	if c.svc == nil {
		return nil, settingsAbsent()
	}
	descriptors := c.svc.Describe(true)
	views := make([]map[string]any, 0, len(descriptors))
	for _, d := range descriptors {
		views = append(views, namespaceView(d))
	}
	return map[string]any{
		"writable":    c.svc.Writable(),
		"hasDocument": c.svc.DocumentPath() != "",
		"namespaces":  views,
	}, nil
}

// handleUpdate applies one patch to a namespace.
func (c *Controller) handleUpdate(_ *cordis.Context, req settingsUpdateReq) (any, *gateway.RpcError) {
	if req.Ns == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "settings.update: ns required"}
	}
	return c.write(req.Ns, "update", func(ns string, expected *int) error {
		return c.svc.Update(ns, req.Patch, expected)
	}, req.ExpectedRevision)
}

// handleReplace replaces a namespace section.
func (c *Controller) handleReplace(_ *cordis.Context, req settingsReplaceReq) (any, *gateway.RpcError) {
	if req.Ns == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "settings.replace: ns required"}
	}
	return c.write(req.Ns, "replace", func(ns string, expected *int) error {
		return c.svc.Replace(ns, req.Section, expected)
	}, req.ExpectedRevision)
}

// handleMutate runs one JSON-patch op list.
func (c *Controller) handleMutate(_ *cordis.Context, req settingsMutateReq) (any, *gateway.RpcError) {
	if req.Ns == "" {
		return nil, &gateway.RpcError{Code: gateway.CodeBadRequest, Message: "settings.mutate: ns required"}
	}
	ops := make([]settingssvc.PathOp, 0, len(req.Ops))
	for _, op := range req.Ops {
		ops = append(ops, settingssvc.PathOp{Op: op.Op, Path: op.Path, Value: op.Value})
	}
	return c.write(req.Ns, "mutate", func(ns string, expected *int) error {
		return c.svc.Mutate(ns, ops, expected)
	}, req.ExpectedRevision)
}

// handleOpenDocument prepares the backing settings file for editing.
func (c *Controller) handleOpenDocument(_ *cordis.Context, _ settingsOpenDocumentReq) (any, *gateway.RpcError) {
	if c.svc == nil {
		return nil, settingsAbsent()
	}
	path, err := c.svc.PrepareDocument()
	if err != nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "settings document preparation failed: "+err.Error())
	}
	if path == "" {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "settings document has no backing file")
	}
	return map[string]any{"opened": true}, nil
}

// handleOpenSettingsDocument is the v0.1.5-rc.2 rename target of
// settings.openDocument. The behavior is identical: prepare the
// settings document and confirm it's openable. The handler returns the
// same `{opened: true}` payload shape dsh emits (`SettingsDocumentOpenValue`).
//
// The previous name (settings.openDocument) stays as a separate
// RegisterTyped slot so the pre-rename front-end keeps working.
func (c *Controller) handleOpenSettingsDocument(_ *cordis.Context, _ settingsOpenSettingsDocumentReq) (any, *gateway.RpcError) {
	return c.handleOpenDocument(nil, settingsOpenDocumentReq{})
}

// handleCanOpenAgentPresetDirectory reports whether the host can open
// an authored agent-preset directory natively. go-harness has no host
// opener yet (no Phase 3 host module shipped); mirror dsh's
// graceful-degrade path and return false. The front-end falls back to
// displaying the resolved directory as a path.
func (c *Controller) handleCanOpenAgentPresetDirectory(_ *cordis.Context, _ settingsCanOpenAgentPresetDirectoryReq) (any, *gateway.RpcError) {
	return false, nil
}

// handleOpenAgentPresetDirectory opens an authored agent-preset
// directory or returns its resolved path when no native opener exists.
// Mirrors dsh settings.openAgentPresetDirectory (dsh/api/settings-controller/
// src/index.ts:226-258).
//
// go-harness has no host opener, so the handler resolves the preset via
// the agent-presets service (mounted as a cordis service in
// core/agent-presets) and returns `{opened: false, path: <dir>}`. The
// front-end renders the path as a clickable string when opened=false.
//
// Wire shape (dsh AgentPresetDirectoryOpenValue): { opened: boolean,
// path: string }.
func (c *Controller) handleOpenAgentPresetDirectory(ctx *cordis.Context, req settingsOpenAgentPresetDirectoryReq) (any, *gateway.RpcError) {
	if req.AgentPreset == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "agentPreset id must not be empty", nil)
	}
	// go-harness has no host opener; return the resolved path so the
	// front-end can show it. The dsh api proxy resolves the preset
	// through the agentPresets service; we look it up via cordis.
	if ctx != nil {
		if ps, ok := cordis.GetAs[interface {
			Resolve(id string) (any, error)
		}](ctx, "agentPresets"); ok {
			if resolved, err := ps.Resolve(req.AgentPreset); err == nil {
				return map[string]any{
					"opened": false,
					"path":   resolved,
				}, nil
			}
		}
	}
	// Graceful fallback: return empty path, opened=false. The frontend
	// shows an error toast for the missing preset.
	return map[string]any{
		"opened": false,
		"path":   "",
	}, nil
}

// write runs one write through the seam and returns the new namespace view.
// Any namespace installed on the SettingsProvider is writable through this
// path; an unknown namespace produces the SettingsProvider's own
// not-registered error, surfaced as settings-rejected (dsh behavior).
func (c *Controller) write(ns, mode string, run func(ns string, expected *int) error, expected *int) (any, *gateway.RpcError) {
	if c.svc == nil {
		return nil, settingsAbsent()
	}
	if err := run(ns, expected); err != nil {
		var ce *settingssvc.ConflictError
		if errors.As(err, &ce) {
			details, _ := json.Marshal(map[string]any{"ns": ns, "expected": ce.Expected, "actual": ce.Actual})
			return nil, &gateway.RpcError{Code: CodeSettingsConflict, Message: ce.Error(), Details: details}
		}
		details, _ := json.Marshal(map[string]any{"ns": ns})
		return nil, &gateway.RpcError{Code: "settings/rejected", Message: err.Error(), Details: details}
	}
	for _, d := range c.svc.Describe(true) {
		if d.NS == ns {
			return namespaceView(d), nil
		}
	}
	return nil, gateway.NewRpcError(gateway.CodeInternal, "settings namespace "+`"`+ns+`"`+" was disposed after the "+mode)
}

// namespaceView maps one descriptor to the wire view (dsh namespaceView).
func namespaceView(d settingssvc.Descriptor) map[string]any {
	schema := d.Schema
	if schema == nil {
		schema = map[string]any{}
	}
	v := map[string]any{
		"ns":           d.NS,
		"autoGenerate": !autoGenerateOff[d.NS],
		"schema":       schema,
		"value":        d.Value,
		"applies":      d.Applies,
		"secrets":      []any{},
		"revision":     d.Revision,
	}
	if d.Base != nil {
		v["base"] = d.Base
	}
	if d.User != nil {
		v["user"] = d.User
	}
	return v
}

// settingsAbsent mirrors the dsh missing-service report.
func settingsAbsent() *gateway.RpcError {
	return &gateway.RpcError{Code: gateway.CodeInternal, Message: "settings service is absent: this deployment does not mount a settings provider (e.g. settings-file) in its composition"}
}

func missingErr(name string) error {
	return fmt.Errorf("settings-controller: required cordis service missing: %s", name)
}
