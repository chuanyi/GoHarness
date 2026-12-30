package sessioncontroller

// session.* 一元方法（dsh api/contracts/sessions 的 Go 移植）。
// wire 字段名以 dsh zod schema 为准（W1b 探索报告 + 后续联调校准）。

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/agent-presets"
	"go-harness/core/attachment"
	"go-harness/core/credentials"
	filereference "go-harness/core/file-reference"
	"go-harness/core/session"
	sessiontitle "go-harness/core/session-title"
	"go-harness/core/skill"
	skillfilesystem "go-harness/core/skill-filesystem"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
)

// Distinguish simultaneous workspace requests in the same millisecond.
var webSeq atomic.Int64

func nextWebSessionID() string {
	for {
		last := webSeq.Load()
		next := max(time.Now().UnixMilli(), last+1)
		if webSeq.CompareAndSwap(last, next) {
			return fmt.Sprintf("web-%d", next)
		}
	}
}

// defaultRouting picks provider/model for a freshly created Session.
// dsh parity: an Agent without an explicit model consults
// ctx.agentDefaultModel.currentSelection() — the deployment's
// persisted default (settings `agent-default-model` namespace) or the
// composition entry when no settings provider is mounted.
func (sc *Controller) defaultRouting() (string, string) {
	sel := sc.defaultModel.SessionDefault()
	return sel.Provider, sel.Model
}

// Typed request structs for the dispatcher-migrated handlers
// (gateway.RegisterTyped[T]). The framework's DecodeEnvelope tries
// {args:{request:{...}}} first, then top-level — both shapes must satisfy
// the same struct, so json tags must stay aligned with the dsh zod schema.
type sessionCreateReq struct {
	SessionID   string `json:"sessionId"`
	Cwd         string `json:"cwd"`
	WorkspaceID string `json:"workspaceId"`
	// AgentPreset is optional. dsh SessionCreateRequest.agentPreset
	// (packages/api/session-controller/src/types.ts:42-45) carries the
	// caller-chosen preset id (or undefined to inherit from the source
	// session / workspace). Without this field the front-end silently
	// drops the preset id on session-create wire calls — Phase B.2
	// wire-diff mismatch `missing-on-go=agentPreset`.
	AgentPreset string `json:"agentPreset,omitempty"`
}

type sessionPromptReq struct {
	// A precondition, never a client-side override. Older callers omit it.
	ExpectedRoute *struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	} `json:"expectedRoute,omitempty"`
	SessionID string `json:"sessionId"`
	// RequestID is the SessionRequestId minted by the browser at
	// beginSubmission (dsh session.prompt envelope `requestId`). Forwarded
	// into the durable user/message event's source.rpcId so the front-end
	// echo retirement (Session.observeSubmissionEvent → scheduleObservedRetirement)
	// can drop the local echo once the durable node lands; without it every
	// browser prompt renders twice (echo + durable fold node).
	RequestID string `json:"requestId"`
	Mode      string `json:"mode"`
	// Content mirrors dsh PromptContentPart (packages/attachment/
	// attachment/src/types.ts:61). Each entry is either a text part
	// or an image part carrying base64-encoded bytes; admission
	// (core/attachment/admission.go) replaces image parts with
	// durable ImageAttachmentRefs before the message lands in the
	// session log. The dsh decoder rejects unknown fields, so the
	// host wire shape stays byte-for-byte compatible.
	Content []attachment.PromptContentPart `json:"content"`
	// ClientTimeZone is the IANA TZ string (e.g. "America/Los_Angeles")
	// the browser captured at submit time (dsh SessionPromptRequest.
	// clientTimeZone, packages/api/session-controller/src/types.ts:142).
	// Optional — older clients omit it; the host only needs it for
	// server-side date rendering hints.
	//
	// Phase B.2 wire-diff mismatch `missing-on-go=clientTimeZone`.
	ClientTimeZone string `json:"clientTimeZone,omitempty"`
}

type sessionCancelReq struct {
	SessionID string `json:"sessionId"`
}

type skillsListReq struct {
	// SessionID is optional. When present, the catalog is filtered to
	// the providers visible from that session's cwd (dsh
	// SessionSkillCatalog.list, packages/api/session-controller/src/
	// skill-catalog.ts:35-89). When absent, the host-global merged
	// catalog is returned — useful for tooling that has no session
	// context (e.g. the settings UI enumerating available skills).
	SessionID string `json:"sessionId"`
}

// fileReferencesListReq mirrors dsh SessionFileReferences.list — wire
// is flat-args (agentId, query). The browser's @-trigger source
// (client/ui-reference/src/client/index.ts:49) passes the sessionId as
// the first arg; dsh names that wire key `agentId` because Typert
// remotes declare `agent: Agent` parameters which the generator
// projects as `agentId` on the wire.
type fileReferencesListReq struct {
	AgentID string `json:"agentId"`
	Query   string `json:"query,omitempty"`
}

type hostListDirectoryReq struct {
	Path string `json:"path"`
}

// dsh 0.1.7 session/* additions.
type sessionProjectionsReq struct {
	SessionID string `json:"sessionId"`
}

type workspacePathApplicationsReq struct {
	Path string `json:"path"`
}

type initializeDefaultModelReq struct{}

// agentPresetsSelectReq: dsh 0.1.7 agentPresets/select (agent scope).
type agentPresetsSelectReq struct {
	AgentID     string `json:"agentId"`
	AgentPreset string `json:"agentPreset"`
}

// permissionCatalogReq: dsh 0.1.7 permissionPresets/catalog takes no args.
type permissionCatalogReq struct{}

// commandsListReq: dsh 0.1.7 scopes commands/list to the agent (`agentId`).
// go-harness serves one global command catalog, so the scope is accepted
// but does not filter.
type commandsListReq struct {
	AgentID string `json:"agentId"`
}

// commandsExecuteReq mirrors the dsh typed-remote commands/execute
// wire: the first param carries the wire key `agentId` (the remote's
// scope is agent-context per web-dist/plugins/remotes/client.js:4553-
// 4585), not `sessionId`. The older apiproxy
// commands/execute (host/apiproxy/permission.go:55-58) already used
// `agentId`; the typert migration initially typed it as `sessionId`
// and the resulting mismatch made every `commands.execute` from the
// Web PermissionSelect fail with `invalid-args: sessionId required`
// (DecodeEnvelope's Shape 2 — flat-args — populated AgentID with "").
//
// The third parameter on the browser side is `images` (an attachment
// array, always `[]` from the Session.command path) — we don't model
// it; the typed remote's flat-args decoder ignores unknown keys.
type commandsExecuteReq struct {
	AgentID string `json:"agentId"`
	Line    string `json:"line"`
	// SubmittedAttachments are encoded images / staged file receipts sent
	// with the slash line (dsh 0.1.7 CommandSubmitAttachment[]).
	SubmittedAttachments []json.RawMessage `json:"submittedAttachments"`
}

type credentialsDescribeReq struct {
	Refs []string `json:"refs"`
}

type credentialsSetReq struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

type credentialsUnsetReq struct {
	Ref string `json:"ref"`
}

// sessionListReq is the request body for dsh session.list. The dsh
// wire carries an opaque pagination cursor (SessionListRequest.cursor,
// packages/api/session-controller/src/types.ts:215). go-harness
// currently returns the full live+cold merged list without using the
// cursor — Phase B.2 wire-diff mandates we accept the field anyway so
// the dsh cursor-based pagination loop doesn't trip a "bad-request:
// cursor required" guard when callers add it. Accept and ignore.
type sessionListReq struct {
	Cursor string `json:"cursor,omitempty"`
}

// sessionAttachmentReq is the structured-args form of session.attachment
// (dsh SessionAttachmentRequest, packages/api/session-controller/src/
// types.ts:317). The handler authorizes the request by scanning the
// session event log for any image block referencing attachmentId
// (recursively into tool-result content) — only references from the
// owning session count, so a session cannot fetch images stored by
// another session even if it knows the content hash.
type sessionAttachmentReq struct {
	SessionID    string `json:"sessionId"`
	AttachmentID string `json:"attachmentId"`
}

// sessionAttachmentValue mirrors dsh SessionAttachmentValue
// (types.ts:323). The data field is base64 (no data: prefix); the
// browser decodes via atob → Uint8Array → blob URL.
type sessionAttachmentValue struct {
	Attachment attachment.ImageAttachmentRef `json:"attachment"`
	Data       string                        `json:"data"`
}

type sessionHistoryReq struct {
	// Frontend dsh schema (`SessionPageRequest`) nests the target session
	// id under `address.sessionId` (new) or `address.id` (legacy);
	// DecodeEnvelope tries three wrapper shapes against one struct, so all
	// wire fields live here.
	Address struct {
		Kind      string `json:"kind"`
		ID        string `json:"id"`
		AddressID string `json:"sessionId"`
		// dsh SessionAddress {kind:'subagent', parentSessionId,
		// childSessionId, mode}: a direct child's own durable log. The
		// browser pages older child history through this address.
		ParentSessionID string `json:"parentSessionId,omitempty"`
		ChildSessionID  string `json:"childSessionId,omitempty"`
		Mode            string `json:"mode,omitempty"`
	} `json:"address"`
	ThroughSeq  int64       `json:"throughSeq"`
	BeforeSeq   int64       `json:"beforeSeq"`
	MaxMessages int         `json:"maxMessages"`
	TurnWindow  *turnWindow `json:"turnWindow,omitempty"`
	// legacySessionID is the pre-typed-remote top-level `sessionId` alias
	// (e.g. wirecheck-phase1.mjs hand-written probes). Phase B.2 wire-diff
	// confirmed the dsh schema dropped this sibling (canonical key is now
	// address.sessionId), so we hide it from the contract dump with `json:"-"`
	// and recover it via UnmarshalJSON for backward compatibility.
	legacySessionID string `json:"-"`
}

// UnmarshalJSON accepts the canonical dsh shape (address.sessionId) AND
// the legacy top-level sessionId alias. The legacy shape predates the
// typed-remote envelope migration and is still emitted by some
// hand-written callers (e.g. wirecheck-phase1.mjs probes).
func (r *sessionHistoryReq) UnmarshalJSON(data []byte) error {
	type alias sessionHistoryReq // avoid recursion into this method
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = sessionHistoryReq(a)
	// Recover the dropped top-level sessionId if the caller used the
	// legacy shape (dsh doesn't emit it anymore, but DecodeEnvelope's
	// Shape 3 top-level fallback may carry it from old hand-written
	// callers).
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err == nil {
		if v, ok := probe["sessionId"]; ok && len(v) > 0 && v[0] == '"' {
			_ = json.Unmarshal(v, &r.legacySessionID)
		}
	}
	return nil
}

type sessionRenameReq struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
}

type skillsGetReq struct {
	SessionID string `json:"sessionId,omitempty"`
	Name      string `json:"name"`
}

type agentPresetsListReq struct{}

// sessionSearchReq is the request body for dsh session.search. Carries
// the literal message-content query (dsh SessionSearchRequest).
//
// v0.1.5-rc.2 parity: session.search is the model-facing tool that
// session-query mounts; go-harness previously shipped only the
// session_query tool (live-first corpus merge). The RPC stub here lets
// the front-end settings menu enumerate installed providers; the actual
// search falls back to the session_query tool until session-query-sqlite
// lands (docs/plugin-port-manifest.md §2.4).
type sessionSearchReq struct {
	// session.search sends flat args: `{args:{query,limit,...}}`. dsh's
	// SessionSearchRequest has only a `query` field at the top level;
	// the optional filter fields listed here mirror the full
	// SessionSearchRequest shape (api/session-controller/src/types.ts)
	// but most are unused by the SQLite backend — we accept them and
	// ignore. Future filters can read them directly off this struct.
	Query            string   `json:"query"`
	Limit            int      `json:"limit,omitempty"`
	SessionIDs       []string `json:"session_ids,omitempty"`
	CreatedAtFrom    string   `json:"created_at_from,omitempty"`
	CreatedAtTo      string   `json:"created_at_to,omitempty"`
	ParentSessionIDs []string `json:"parent_session_ids,omitempty"`
	IncludeRoot      bool     `json:"include_root_sessions,omitempty"`
	Availability     []string `json:"availability,omitempty"`
	EventSeqFrom     *int     `json:"event_seq_from,omitempty"`
	EventSeqTo       *int     `json:"event_seq_to,omitempty"`
	EventTimeFrom    string   `json:"event_time_from,omitempty"`
	EventTimeTo      string   `json:"event_time_to,omitempty"`
	EventTypes       []string `json:"event_types,omitempty"`
	EventSurfaces    []string `json:"event_surfaces,omitempty"`
}

// sessionForkReq is the request body for dsh session.fork. Carries
// the source Session identity and optional event anchor.
//
// v0.1.5-rc.2 parity: go-harness's subagent module already implements
// fork at the descriptor level (subagent-fork-in-process). session.fork
// at the controller level is a Session-level convenience that the
// dsh commands.ts wraps around the subagent provider. For now we
// resolve to the source session's most recent agent; a future revision
// can route through the subagent-inprocess driver.
type sessionForkReq struct {
	SessionID string `json:"sessionId"`
	// AtSeq is the canonical dsh wire key for the fork anchor (dsh
	// SessionForkRequest.atSeq, packages/api/session-controller/src/
	// types.ts:178). Previously named anchorEventId — that was a
	// go-harness-local alias that drifted from dsh; wire-diff Phase B.2
	// caught the mismatch (`extra-on-go=anchorEventId missing-on-go=atSeq`).
	// Pointer: atSeq 0 is a valid cut distinct from "omitted" (the latest
	// completed-turn prefix).
	AtSeq *int64 `json:"atSeq,omitempty"`
}

// sessionUpdateQueueReq is the request body for dsh session.updateQueue
// — mutates one still-pending queue occurrence on a live Agent.
//
// The wire key for the queue occurrence id is `itemId` (dsh
// SessionUpdateQueueRequest.itemId, packages/api/session-controller/src/
// types.ts:267). Previously named `queueItemId` — that was a
// go-harness-local alias that drifted from dsh; wire-diff Phase B.2
// caught the mismatch (`extra-on-go=queueItemId missing-on-go=itemId`).
type sessionUpdateQueueReq struct {
	SessionID string          `json:"sessionId"`
	ItemID    string          `json:"itemId"`
	Action    queueActionJSON `json:"action"`
}

// queueActionJSON keeps the dsh QueueAction object ({kind, content?}) as its
// raw JSON text; the handler decodes it after validating presence. The field
// used to be a plain string, so the browser's object payload failed request
// decoding and every queue remove / edit / steer came back bad-request.
type queueActionJSON string

// UnmarshalJSON captures the raw action JSON; null reads as absent.
func (q *queueActionJSON) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*q = ""
		return nil
	}
	*q = queueActionJSON(b)
	return nil
}

// MarshalJSON emits the captured action verbatim (null when absent).
func (q queueActionJSON) MarshalJSON() ([]byte, error) {
	if q == "" {
		return []byte("null"), nil
	}
	return []byte(q), nil
}

// sessionOpenWorkspacePathReq is the request body for dsh
// session.openWorkspacePath. dsh signature:
//
//	openWorkspacePath(request: SessionOpenWorkspacePathRequest, signal: AbortSignal)
//
// go-harness has no native opener (Phase 3 host module not shipped);
// the handler resolves the path and returns `{opened: false, path}`
// so the front-end can fall back to a textual display.
type sessionOpenWorkspacePathReq struct {
	Path   string `json:"path"`
	Action string `json:"action,omitempty"`
	// Application is the registered application to open with (dsh
	// SessionOpenWorkspacePathRequest.application). Accepted for wire
	// parity: the Web host lists no applications and opens nothing.
	Application any `json:"application,omitempty"`
}

// sessionCanOpenWorkspacePathReq is the request body for dsh
// session.canOpenWorkspacePath — boolean capability probe.
type sessionCanOpenWorkspacePathReq struct{}

// agentPresetsReadReq mirrors dsh AgentPresets.readDocument(agentPreset:
// string) — the wire carries the preset id as a flat string under
// `args.agentPreset`, NOT a nested {id, trust} object. An earlier
// draft typed AgentPreset as a nested struct (matching dsh's
// internal AgentPresetIdentity record), but the JS bridge emits a
// flat string and Go's DecodeEnvelope Shape 3 silently zeroed the
// nested struct, surfacing as the misleading "agentPreset.id is
// required" guard at the handler entry. Keep this string in lock-
// step with the @Remote('read') declaration in web-frontend/
// packages/preset/agent-presets/src/index.ts:512.
type agentPresetsReadReq struct {
	AgentPreset string `json:"agentPreset"`
}

// registerMethods binds session.* unary methods on the typert-gateway.
// Phase 2 #5 + Phase 3 #5: every handler now goes through gateway.RegisterTyped[T],
// which auto-decodes the {args:{request:{...}}} envelope + top-level
// fallback. Phase 3 #5 closes the loop on the remaining 12 handlers in
// this controller (host.listDirectory / commands.* / credentials.* /
// session.list|history|rename / skills.get / agentPresets.*).
func (sc *Controller) registerMethods() {
	g := sc.gateway

	gateway.RegisterTyped[hostListDirectoryReq](g, "host.listDirectory", sc.handleHostListDirectory)
	gateway.RegisterTyped[sessionCreateReq](g, "session.create", sc.handleSessionCreate)
	gateway.RegisterTyped[sessionListReq](g, "session.list", sc.handleSessionList)
	gateway.RegisterTyped[sessionHistoryReq](g, "session.history", sc.handleSessionHistory)
	// Slash-form alias for dsh parity. The typert generator formats wire
	// methods as `${namespace}/${method}` (web-frontend/packages/typert/
	// generator/src/analyzer.ts:1860), so the dsh browser sends
	// `session/page` for the historical page RPC. Both forms reach the
	// same handler through gateway.Register's dotted+slash aliasing.
	gateway.RegisterTyped[sessionHistoryReq](g, "session/page", sc.handleSessionHistory)
	gateway.RegisterTyped[sessionRenameReq](g, "session.rename", sc.handleSessionRename)
	gateway.RegisterTyped[sessionPromptReq](g, "session.prompt", sc.handleSessionPrompt)
	gateway.RegisterTyped[sessionCancelReq](g, "session.cancel", sc.handleSessionCancel)
	// session.attachment reads back a previously-admitted image by
	// attachmentId (dsh SessionCommandController.attachment, packages/
	// api/session-controller/src/commands.ts:343). structured-args
	// mirrors dsh SessionAttachmentRequest, and the handler enforces
	// the same "attachment must be referenced by THIS session" rule
	// the dsh version does (referencedImage + imageBlockIn walk).
	gateway.RegisterTyped[sessionAttachmentReq](g, "session.attachment", sc.handleSessionAttachment)
	gateway.RegisterTyped[commandsListReq](g, "commands.list", sc.handleCommandsList)
	gateway.RegisterTyped[fileUploadReq](g, "fileUploads.upload", sc.handleFileUpload)
	gateway.RegisterTyped[permissionCatalogReq](g, "permissionPresets.catalog", sc.handlePermissionCatalog)
	gateway.RegisterTyped[sessionProjectionsReq](g, "session.projections", sc.handleSessionProjections)
	gateway.RegisterTyped[workspacePathApplicationsReq](g, "session.workspacePathApplications", sc.handleWorkspacePathApplications)
	gateway.RegisterTyped[initializeDefaultModelReq](g, "session.initializeDefaultModel", sc.handleInitializeDefaultModel)
	gateway.RegisterTyped[agentPresetsSelectReq](g, "agentPresets.select", sc.handleAgentPresetsSelect)
	gateway.RegisterTyped[commandsExecuteReq](g, "commands.execute", sc.handleCommandsExecute)
	gateway.RegisterTyped[credentialsDescribeReq](g, "credentials.describe", sc.handleCredentialsDescribe)
	gateway.RegisterTyped[credentialsSetReq](g, "credentials.set", sc.handleCredentialsSet)
	gateway.RegisterTyped[credentialsUnsetReq](g, "credentials.unset", sc.handleCredentialsUnset)
	gateway.RegisterTyped[skillsListReq](g, "skills.list", sc.handleSkillsList)
	// fileReferences.list is the @-trigger's "files" source (dsh
	// SessionFileReferences.list, packages/api/session-controller/src/
	// file-references.ts:32-39). The dsh wire is flat-args (agentId,
	// query) — see DecodeEnvelope's Shape 2; the legacy top-level
	// fallback also works for hand-written callers. The frontend
	// (web-frontend/packages/client/ui-reference/src/client/index.ts:49)
	// calls ctx.remote.fileReferences.list(sessionId, query, signal)
	// and consumes r.value as a bare array of {path,kind}.
	gateway.RegisterTyped[fileReferencesListReq](g, "fileReferences.list", sc.handleFileReferencesList)
	gateway.RegisterTyped[skillsGetReq](g, "skills.get", sc.handleSkillsGet)
	gateway.RegisterTyped[agentPresetsListReq](g, "agentPresets.list", sc.handleAgentPresetsList)
	gateway.RegisterTyped[agentPresetsReadReq](g, "agentPresets.read", sc.handleAgentPresetsRead)
	// v0.1.5-rc.2 additions (P0 wire-shape parity; behavior is stub —
	// the front-end only learns the slot is present so it can call it):
	//   - session.search        — cross-session query; falls back to
	//                            session_query tool until
	//                            session-query-sqlite lands
	//                            (manifest §2.4)
	//   - session.fork          — Session-level convenience around the
	//                            subagent fork provider
	//   - session.updateQueue   — still-pending queue mutation
	//   - session.openWorkspacePath / session.canOpenWorkspacePath
	//                          — path opener probe + open
	gateway.RegisterTyped[sessionSearchReq](g, "session.search", sc.handleSessionSearch)
	gateway.RegisterTyped[sessionForkReq](g, "session.fork", sc.handleSessionFork)
	gateway.RegisterTyped[sessionUpdateQueueReq](g, "session.updateQueue", sc.handleSessionUpdateQueue)
	gateway.RegisterTyped[sessionOpenWorkspacePathReq](g, "session.openWorkspacePath", sc.handleSessionOpenWorkspacePath)
	gateway.RegisterTyped[sessionCanOpenWorkspacePathReq](g, "session.canOpenWorkspacePath", sc.handleSessionCanOpenWorkspacePath)
}

// handleHostListDirectory serves the host.listDirectory wire method.
// Implements dsh host.listDirectory: read a directory and produce the
// breadcrumb + entries payload.
func (sc *Controller) handleHostListDirectory(_ *cordis.Context, req hostListDirectoryReq) (any, *gateway.RpcError) {
	path := req.Path
	if path == "" {
		path = sc.cwd()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, gateway.RpcErr("directory-picker/unreadable", err.Error(), map[string]any{"path": path})
	}
	entries := []map[string]any{}
	if des, derr := readDir(abs); derr == nil {
		for _, de := range des {
			entries = append(entries, map[string]any{
				"name":   de.Name,
				"path":   filepath.Join(abs, de.Name),
				"hidden": strings.HasPrefix(de.Name, "."),
			})
		}
	}
	var crumbs []map[string]any
	for cur := abs; ; {
		crumbs = append([]map[string]any{{"name": filepath.Base(cur), "path": cur, "hidden": false}}, crumbs...)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return map[string]any{
		"path": abs, "home": sc.cwd(), "crumbs": crumbs, "entries": entries, "truncated": false,
	}, nil
}

// cwd returns the process working directory; failures collapse to "".
func (sc *Controller) cwd() string {
	cwd, err := osGetwd()
	if err != nil {
		return ""
	}
	return cwd
}

// handleCommandsList serves commands.list — discovery over the
// registered slash-command set (dsh commands.list).
//
// Wire shape: the result is a top-level array of CommandDescription
// objects (dsh @deepseek-ai/dsh-commands#commands/list:result schema).
// Earlier P0/P1 returned {items: [...]} which broke the client's
// candidates() loop (it iterated the envelope as if it were an array).
func (sc *Controller) handleCommandsList(_ *cordis.Context, _ commandsListReq) (any, *gateway.RpcError) {
	if sc.commands == nil {
		return []any{}, nil
	}
	descs := sc.commands.List()
	items := make([]map[string]any, 0, len(descs))
	for _, d := range descs {
		row := map[string]any{"name": d.Name, "description": d.Description}
		if d.Input != nil {
			row["input"] = map[string]any{"hint": d.Input.Hint}
		}
		items = append(items, row)
	}
	return items, nil
}

// handleSessionProjections serves session.projections (dsh 0.1.7): every
// projection value of one live or persisted session at its log tail, or
// null (not undefined, as in dsh) for an unknown session.
func (sc *Controller) handleSessionProjections(_ *cordis.Context, req sessionProjectionsReq) (any, *gateway.RpcError) {
	if req.SessionID == "" {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "sessionId must not be empty")
	}
	sess, ok := sc.sessions.Get(req.SessionID)
	if !ok && sc.index != nil {
		if loaded, err := sc.index.materialize(req.SessionID); err == nil {
			sess, ok = loaded, true
		}
	}
	if !ok {
		return nil, nil
	}
	return map[string]any{"asOfSeq": tailSeq(sess), "values": sc.projectionValues(sess)}, nil
}

// handleWorkspacePathApplications serves session.workspacePathApplications:
// the native applications that can open a path. That is a desktop-only
// capability (dsh returns [] when the deployment cannot open native paths),
// so the web port always answers [].
func (sc *Controller) handleWorkspacePathApplications(_ *cordis.Context, req workspacePathApplicationsReq) (any, *gateway.RpcError) {
	if req.Path == "" {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "A non-empty file path is required")
	}
	return []any{}, nil
}

// handleInitializeDefaultModel serves session.initializeDefaultModel (dsh
// 0.1.7): after a DeepSeek account login, pick the account provider's first
// model unless a provider API key is configured. go-harness has no
// `deepseek-account` provider (account login is not ported), so with an
// API key it keeps the existing default and otherwise reports the account
// provider's models unavailable, as dsh does for an empty catalog.
func (sc *Controller) handleInitializeDefaultModel(_ *cordis.Context, _ initializeDefaultModelReq) (any, *gateway.RpcError) {
	if sc.credentials != nil && sc.credentials.Describe(credentials.Ref("DEEPSEEK_API_KEY")).Configured {
		return gateway.OmitValue, nil
	}
	return nil, gateway.RpcErr("session/provider-models-unavailable",
		`provider "deepseek-account" has no available models`, map[string]any{"provider": "deepseek-account"})
}

// handleAgentPresetsSelect serves agentPresets.select (dsh 0.1.7): choose a
// session's preset before its first turn and record agent-preset/selected.
// A session that has started is agent-preset/locked; an unknown preset is
// agent-preset/not-found. The agent's composition is fixed at creation in
// this port, so re-selecting its current preset is accepted but switching
// to another one before the first turn is refused (only the shipped
// standard preset exists and the picker is hidden unless mode selection is
// enabled).
func (sc *Controller) handleAgentPresetsSelect(_ *cordis.Context, req agentPresetsSelectReq) (any, *gateway.RpcError) {
	if sc.agentPresets == nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "this deployment composes no agent presets")
	}
	sess, ok := sc.sessions.Get(req.AgentID)
	if !ok {
		return nil, gateway.RpcErr("session/not-found", "session "+req.AgentID+" is not live", map[string]any{"sessionId": req.AgentID})
	}
	for _, ev := range sess.Events() {
		if ev.Type == "turn/start" {
			return nil, gateway.RpcErr("agent-preset/locked", "This session has already started",
				map[string]any{"sessionId": req.AgentID, "agentPreset": req.AgentPreset})
		}
	}
	if _, err := sc.agentPresets.Get(req.AgentPreset); err != nil {
		available := []string{}
		for _, p := range sc.agentPresets.List() {
			available = append(available, p.ID)
		}
		return nil, gateway.RpcErr("agent-preset/not-found", "Unknown agent preset: "+req.AgentPreset,
			map[string]any{"agentPreset": req.AgentPreset, "available": available})
	}
	current := sess.Header().AgentPreset
	if current == "" {
		current = sc.agentPresets.CurrentDefault()
	}
	if req.AgentPreset != current {
		return nil, gateway.RpcErr("gateway/internal",
			"switching agent presets before the first turn is not supported by go-harness",
			map[string]any{"sessionId": req.AgentID, "agentPreset": req.AgentPreset, "current": current})
	}
	sess.Append("agent-preset/selected", map[string]any{"agentPreset": req.AgentPreset})
	return req.AgentPreset, nil
}

// handlePermissionCatalog serves permissionPresets.catalog (dsh 0.1.7): the
// General Settings permission row reads its options from here, and showed
// "unknown method" (row unavailable) without it.
func (sc *Controller) handlePermissionCatalog(_ *cordis.Context, _ permissionCatalogReq) (any, *gateway.RpcError) {
	if sc.permissions == nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "permission presets are not composed")
	}
	return sc.permissions.Catalog(), nil
}

// handleCommandsExecute serves commands.execute — run one slash line
// against the receiving session (dsh commands.execute).
func (sc *Controller) handleCommandsExecute(_ *cordis.Context, req commandsExecuteReq) (any, *gateway.RpcError) {
	if sc.commands == nil {
		return nil, gateway.RpcErr("gateway/internal", "no commands service is mounted", nil)
	}
	if req.AgentID == "" || req.Line == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "agentId and line are required", nil)
	}
	sess, ok := sc.sessions.Get(req.AgentID)
	if !ok && sc.index != nil {
		// Try materializing from persistence so /compact works on
		// resumed sessions without an in-memory copy.
		if loaded, err := sc.index.materialize(req.AgentID); err == nil {
			sess = loaded
			ok = true
		}
	}
	if !ok {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, fmt.Sprintf("session %q not found", req.AgentID), map[string]any{"sessionId": req.AgentID})
	}
	// Auto-ensure the agent for slash commands run on a fresh session
	// (e.g. a user types `/plan` as the very first action of a brand
	// new session — there's no agent yet, but the dsh web-frontend
	// composer is happy to dispatch the slash command anyway). Without
	// this, /plan (and /goal, /compact, …) all return "agent X not
	// live" and the user has to send a regular message first. We use
	// the session header's persisted cwd (when available) and fall
	// back to the controller's default routing for provider/model.
	cwd := sess.Header().Cwd
	if sc.agents != nil {
		if _, ok := sc.agents.Get(req.AgentID); !ok {
			provider, model := sc.defaultRouting()
			if _, err := sc.ensureAgentWithCwd(req.AgentID, cwd, provider, model); err != nil {
				return nil, err
			}
		}
	}
	// Attachments on a command that does not accept them settle as an
	// error CommandResult with its lifecycle records (dsh commands.execute).
	exec, err := sc.commands.ExecuteSubmitted(sess, req.Line, len(req.SubmittedAttachments))
	if err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	if exec == nil {
		// dsh resolves an unparsed or unknown command to undefined; the
		// client reports it as "unknown or malformed command".
		return gateway.OmitValue, nil
	}
	return map[string]any{
		"commandId": exec.CommandID,
		"result":    exec.Result,
	}, nil
}

// handleCredentialsDescribe serves credentials.describe — list
// configured/writable info for one or more references (dsh
// credentials.describe).
func (sc *Controller) handleCredentialsDescribe(_ *cordis.Context, req credentialsDescribeReq) (any, *gateway.RpcError) {
	if sc.credentials == nil {
		return map[string]any{"items": []any{}}, nil
	}
	items := make([]map[string]any, 0, len(req.Refs))
	for _, ref := range req.Refs {
		info := sc.credentials.Describe(credentials.Ref(ref))
		items = append(items, map[string]any{
			"ref":        ref,
			"configured": info.Configured,
			"source":     info.Source,
			"writable":   info.Writable,
		})
	}
	return map[string]any{"items": items}, nil
}

// handleCredentialsSet serves credentials.set — store one non-empty
// value in the managed file. Returns a structured error when the
// reference is read-only (inherited from the launch environment).
func (sc *Controller) handleCredentialsSet(_ *cordis.Context, req credentialsSetReq) (any, *gateway.RpcError) {
	if sc.credentials == nil {
		return nil, gateway.RpcErr("gateway/internal", "no credentials provider is mounted", nil)
	}
	if req.Ref == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "ref is required", nil)
	}
	if err := sc.credentials.Set(credentials.Ref(req.Ref), req.Value); err != nil {
		return nil, gateway.RpcErr("credential/rejected", err.Error(), nil)
	}
	return map[string]any{"ok": true}, nil
}

// handleCredentialsUnset serves credentials.unset — remove one
// reference from the managed file.
func (sc *Controller) handleCredentialsUnset(_ *cordis.Context, req credentialsUnsetReq) (any, *gateway.RpcError) {
	if sc.credentials == nil {
		return nil, gateway.RpcErr("gateway/internal", "no credentials provider is mounted", nil)
	}
	if req.Ref == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "ref is required", nil)
	}
	if err := sc.credentials.Unset(credentials.Ref(req.Ref)); err != nil {
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	return map[string]any{"ok": true}, nil
}

// handleSkillsList serves skills.list — discovery over the
// registered provider catalog.
//
// Wire shape (dsh parity, @deepseek-ai/dsh-skill#skills/list:result):
//
//	{ skills: [{name, description?, whenToUse?, modelInvocable}] }
//
// Earlier P0/P1 returned {items:[{name, description, invocation,
// source, provider}]} which broke ui-skill's `await skills.list(...).then(r => r.value.skills)`
// — front-end read result.value.skills and got undefined, then .filter threw
// TypeError. The dsh schema uses `skills` as the array key and flattens
// invocation.modelInvocable to the top level; source/provider are server
// fields the client never displays. Phase 2 #2 fix.
//
// Phase 2 #5: typed via gateway.RegisterTyped[skillsListReq] (empty body,
// but the typed registration is the framework-consistent choice).
//
// S2-4: when sessionId is provided, the catalog is filtered to the
// providers visible from that session's cwd (project roots only show
// up when the cwd actually has the corresponding directory). When
// sessionId is omitted the host-global merged catalog is returned —
// useful for tooling without a session.
func (sc *Controller) handleSkillsList(_ *cordis.Context, req skillsListReq) (any, *gateway.RpcError) {
	if sc.skills == nil {
		return map[string]any{"skills": []any{}}, nil
	}
	var summaries []skill.Summary
	if req.SessionID != "" {
		summaries = sc.sessionSkills(req.SessionID).List()
	} else {
		summaries = sc.skills.List()
	}
	rows := make([]map[string]any, 0, len(summaries))
	for _, s := range summaries {
		rows = append(rows, rowFor(s))
	}
	return map[string]any{"skills": rows}, nil
}

func rowFor(s skill.Summary) map[string]any {
	row := map[string]any{
		"name":           s.Name,
		"modelInvocable": s.Invocation.ModelInvocable,
		"userInvocable":  s.Invocation.UserInvocable,
	}
	if s.Description != "" {
		row["description"] = s.Description
	}
	// dsh v0.1.6-alpha.2 parity (skill-catalog.ts:81 + types.ts:226):
	// wire the absolute SKILL.md path when the filesystem provider
	// supplies one. Omit when empty so in-memory providers (test
	// stubs, non-filesystem catalog plugins) don't pollute the wire
	// shape with empty strings.
	if s.Path != "" {
		row["path"] = s.Path
	}
	return row
}

// sessionSkills never substitutes the startup project for an unknown session.
// A reopened session may have a persisted header before it is materialized.
func (sc *Controller) sessionSkills(id string) skill.Catalog {
	var cwd string
	if sc.sessions != nil {
		if sess, ok := sc.sessions.Get(id); ok && sess != nil {
			cwd = sess.Header().Cwd
		} else if sc.index != nil && filepath.IsLocal(id) && filepath.Base(id) == id {
			if header, ok := sc.index.header(id); ok && header.ID == id {
				cwd = header.Cwd
			}
		}
	}
	catalog := skillfilesystem.SessionCatalog(sc.skills, cwd)
	// Keep the session RPC limited to filesystem providers as before.
	for name, def := range catalog {
		if def.Provider != "user-dsh" && !skill.IsProjectProvider(def.Provider) {
			delete(catalog, name)
		}
	}
	return catalog
}

// handleSkillsGet serves skills.get — return the full definition
// for one skill by name.
func (sc *Controller) handleSkillsGet(_ *cordis.Context, req skillsGetReq) (any, *gateway.RpcError) {
	if sc.skills == nil {
		return nil, gateway.RpcErr("gateway/internal", "no skills service is mounted", nil)
	}
	if req.Name == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "name is required", nil)
	}
	var def skill.Definition
	var err error
	if req.SessionID != "" {
		def, err = sc.sessionSkills(req.SessionID).Get(req.Name)
	} else {
		def, err = sc.skills.Get(req.Name)
	}
	if err != nil {
		return nil, gateway.RpcErr("gateway/bad-request", fmt.Sprintf("skill %q not found", req.Name), nil)
	}
	out := map[string]any{
		"name":        def.Name,
		"description": def.Description,
		"invocation":  def.Invocation,
		"source":      def.Source,
		"provider":    def.Provider,
		"content":     def.Content,
	}
	if def.ResourceBase != "" {
		out["resourceBase"] = def.ResourceBase
	}
	return out, nil
}

// handleAgentPresetsList serves agentPresets.list — enumerate every
// discovered preset (shipped + user roots). Wire shape (dsh parity, see
// web-dist/plugins/ui-agent-preset/client.js EMPTY_ROSTER +
// dsh v0.1.6-alpha.2 AgentPresetRoster at packages/preset/agent-presets/
// src/types.ts:31-34):
//
//	{
//	  presets:               [...],
//	  authorable:            bool,
//	  modeSelectionEnabled:  bool,    // dsh v0.1.6: gates the seat picker
//	}
//
// The front-end (AgentPresetSeatController.load /
// AgentPresetSettingsController.load) does `const {presets} = roster.value;
// presets.find(...)` and `presets.length`. So the array key must be
// `presets`, not `items`. `modeSelectionEnabled` is read by
// seat-store.ts:93-111 to hide the picker when the user has opted out
// (and clear the staged pick + introduce flag in the same load) —
// without the field, a user who toggles mode-selection off still sees
// the picker because `!undefined` evaluates true.
//
// Each preset row carries `isDefault` (resolved through CurrentDefault
// so a hot-reloaded settings change between two reads cannot pick a
// stale user override when mode selection has been disabled — dsh
// safe-default boundary) and `broken` (omit when false — client treats
// `undefined !== true` as the live marker).
func (sc *Controller) handleAgentPresetsList(_ *cordis.Context, _ agentPresetsListReq) (any, *gateway.RpcError) {
	if sc.agentPresets == nil {
		return map[string]any{"presets": []any{}, "authorable": false, "modeSelectionEnabled": true}, nil
	}
	roster := sc.agentPresets.List()
	defaultID := sc.agentPresets.CurrentDefault()
	rows := make([]map[string]any, 0, len(roster))
	for _, p := range roster {
		row := map[string]any{
			"id":        p.ID,
			"trust":     string(p.Trust),
			"isDefault": p.ID == defaultID,
		}
		if p.Name != "" {
			row["name"] = p.Name
		}
		if p.Description != "" {
			row["description"] = p.Description
		}
		if p.Broken {
			row["broken"] = true
		}
		rows = append(rows, row)
	}
	return map[string]any{
		"presets":              rows,
		"authorable":           false, // Phase 1: no user-authored CRUD yet (P2 follow-up).
		"modeSelectionEnabled": sc.agentPresets.ModeSelectionEnabled(),
	}, nil
}

// handleAgentPresetsRead serves agentPresets.read — load the
// composition document for one preset. Payload is
// `{agentPreset: <string>}` (a flat preset id, matching dsh
// readDocument(agentPreset: string)). Returns the AgentPreset
// record + raw composition text in `{agentPreset, trust, content}`
// shape. The `agentPreset` field in the response is an object
// (Go adds the full identity; dsh's TS returns just the id string
// — section-store.ts only consumes `name` and `content`, so the
// extra Go fields are inert here; a future parity tightening may
// collapse them).
func (sc *Controller) handleAgentPresetsRead(_ *cordis.Context, req agentPresetsReadReq) (any, *gateway.RpcError) {
	if sc.agentPresets == nil {
		return nil, gateway.RpcErr("gateway/internal", "no agent-presets service is mounted", nil)
	}
	if req.AgentPreset == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "agentPreset is required", nil)
	}
	doc, err := sc.agentPresets.Read(req.AgentPreset)
	if err != nil {
		if err == agentpresets.ErrNotFound || err == agentpresets.ErrInvalid {
			return nil, gateway.RpcErr("agent-preset/not-found", err.Error(), map[string]any{"id": req.AgentPreset})
		}
		return nil, gateway.RpcErr("gateway/internal", err.Error(), nil)
	}
	return map[string]any{
		"agentPreset": map[string]any{
			"id":          doc.AgentPreset.ID,
			"trust":       string(doc.AgentPreset.Trust),
			"path":        doc.AgentPreset.Path,
			"name":        doc.AgentPreset.Name,
			"description": doc.AgentPreset.Description,
			"order":       doc.AgentPreset.Order,
			"broken":      doc.AgentPreset.Broken,
		},
		"trust":       string(doc.Trust),
		"content":     doc.Content,
		"name":        doc.Name,
		"description": doc.Description,
	}, nil
}

// sessionCreateCwd resolves only new creation input. A workspace is an
// association, not a sandbox: explicit absolute directories remain valid.
func (sc *Controller) sessionCreateCwd(req sessionCreateReq) (string, error) {
	cwd := req.Cwd
	if req.WorkspaceID == "" {
		if cwd == "" {
			cwd = sc.cwd()
		}
		return filepath.Abs(cwd)
	}
	if sc.workspaces == nil {
		return "", fmt.Errorf("workspace service unavailable")
	}
	root, ok := sc.workspaces.WorkspacePath(req.WorkspaceID)
	if !ok || !filepath.IsAbs(root) {
		return "", fmt.Errorf("unknown or invalid workspace %q", req.WorkspaceID)
	}
	if !filepath.IsAbs(cwd) {
		// Windows drive-relative and root-relative paths are ambiguous here.
		if filepath.VolumeName(cwd) != "" || (cwd != "" && os.IsPathSeparator(cwd[0])) {
			return "", fmt.Errorf("ambiguous cwd %q", cwd)
		}
		cwd = filepath.Join(root, cwd)
	}
	cwd = filepath.Clean(cwd)
	info, err := os.Stat(cwd)
	if err != nil {
		return "", fmt.Errorf("invalid cwd: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", cwd)
	}
	return cwd, nil
}

// handleSessionCreate serves session.create.
// Phase 2 #5: payload is already decoded into sessionCreateReq by the
// dispatcher (gateway.RegisterTyped), so this body has no envelope fallback
// — the typed-remote {args:{request:{workspaceId}}} shape and the legacy
// top-level shape both arrive as req.WorkspaceID.
func (sc *Controller) handleSessionCreate(_ *cordis.Context, req sessionCreateReq) (any, *gateway.RpcError) {
	id := req.SessionID
	if id == "" {
		id = nextWebSessionID()
	}
	if _, busy := sc.creating.LoadOrStore(id, struct{}{}); busy {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "session.create: creation already in progress for this session")
	}
	defer sc.creating.Delete(id)
	cwd, err := sc.sessionCreateCwd(req)
	if err != nil {
		return nil, gateway.NewRpcError(gateway.CodeBadRequest, "session.create: "+err.Error())
	}
	if req.WorkspaceID != "" {
		if owner, ok := sc.workspaces.WorkspaceOfSession(id); ok && owner != req.WorkspaceID {
			return nil, gateway.NewRpcError(gateway.CodeBadRequest, "session.create: session belongs to another workspace")
		}
	}
	// Reconnects retain the stored header. Never attach a historical session
	// under a new workspace on the strength of a conflicting creation request.
	if sess, err := sc.materialize(id); err == nil {
		stored := sess.Header().Cwd
		if req.WorkspaceID != "" {
			// Rel honors platform path semantics, including Windows case folding.
			if rel, err := filepath.Rel(stored, cwd); err != nil || rel != "." {
				return nil, gateway.NewRpcError(gateway.CodeBadRequest, "session.create: cwd conflicts with existing session")
			}
		}
		if stored != "" {
			cwd = stored
		}
	} else if sc.index != nil && sc.index.pst != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "session.create: cannot restore session: "+err.Error())
	}
	provider, model := sc.defaultRouting()
	if _, err := sc.ensureAgentWithCwd(id, cwd, provider, model); err != nil {
		return nil, err
	}
	if req.WorkspaceID != "" {
		sc.workspaces.AttachSession(req.WorkspaceID, id)
	}
	// Seed the FE's per-session projectionStore with init frames so
	// the composer ModelDirectory leaves "loading" as soon as the FE
	// navigates to the new session — without waiting for the follow
	// stream's opening snapshot (see projections.go:broadcastProjectionInitFor).
	// api-session/added is published by the session/created bridge in
	// plugin.go — the agent was created above (via ensureAgentWithCwd),
	// which fired session/created and reached the bridge. Re-emitting
	// here would double-fire (FE mergeSummary is idempotent but the
	// dirty mark would race).
	if sess, ok := sc.sessions.Get(id); ok {
		sc.broadcastProjectionInitFor(sess)
	}
	return map[string]any{"sessionId": id}, nil
}

// ResolveAgent returns the live Agent of a Session, restoring a persisted
// one on demand with the default routing (dsh
// sessionController.resolveAgent). The Host schedule runtime delivers
// reminders through it.
func (sc *Controller) ResolveAgent(sessionID string) (agent.Agent, error) {
	if sc.agents != nil {
		if a, ok := sc.agents.Get(sessionID); ok {
			return a, nil
		}
	}
	sess, err := sc.materialize(sessionID)
	if err != nil {
		return nil, fmt.Errorf("session %q not found: %w", sessionID, err)
	}
	cwd := sess.Header().Cwd
	if cwd == "" {
		cwd = sc.cwd()
	}
	provider, model := sc.defaultRouting()
	a, rpcErr := sc.ensureAgentWithCwd(sessionID, cwd, provider, model)
	if rpcErr != nil {
		return nil, fmt.Errorf("%s", rpcErr.Message)
	}
	return a, nil
}

// ensureAgentWithCwd returns the existing agent for id or creates one
// with the given cwd and routing.
func (sc *Controller) ensureAgentWithCwd(id, cwd, provider, model string) (agent.Agent, *gateway.RpcError) {
	if sc.agents == nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "session-controller: agents service missing")
	}
	if a, ok := sc.agents.Get(id); ok {
		return a, nil
	}
	return sc.createAgent(agent.CreateAgentOptions{ID: id, Provider: provider, Model: model, Cwd: cwd})
}

// createAgent creates one ordinary agent and installs the settings-live
// model-selection fallback (shared by lazy activation and session.fork). A
// seeded creation (fork) goes through CreateWith, the full transaction that
// stages the seed and header lineage; Create reuses or prepares a plain
// session and ignores both.
func (sc *Controller) createAgent(opts agent.CreateAgentOptions) (agent.Agent, *gateway.RpcError) {
	create := sc.agents.Create
	if len(opts.Seed) > 0 || opts.ParentSession != "" {
		create = sc.agents.CreateWith
	}
	a, err := create(sc.ctx, opts)
	if err != nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "agent create failed: "+err.Error())
	}
	// Upgrade the factory-installed model-selection ref with a
	// settings-live fallback so a session.selectModel write (or direct
	// settings.yaml edit) is observed on the next turn. Without this the
	// agent falls back to the creation options — see 2026-09 model-switch
	// bug. The fallback is only installed when the agent actually exposes
	// a ref (the factory's InstallModelSelection call must have succeeded).
	if ref := a.Selection(); ref != nil {
		ref.SetFallback(func() agent.ModelSelection {
			sel := sc.defaultModel.SessionDefault()
			return agent.ModelSelection{Provider: sel.Provider, Model: sel.Model, ReasoningEffort: sel.ReasoningEffort}
		})
		if sel := agent.ModelSelectionOverride(a.Session()); sel != nil {
			ref.Set(agent.ModelSelection{Provider: sel.Provider, Model: sel.Model, ReasoningEffort: sel.ReasoningEffort})
		}
	}
	return a, nil
}

// liveSummary is the session.list row (dsh SessionSummary) for one live
// session; api-session/added re-publishes it when an agent attaches or
// goes away so agentAvailable stays current in the browser.
func (sc *Controller) liveSummary(s *session.Session) map[string]any {
	updatedAt := s.Header().CreatedAt
	blank := true
	for _, ev := range s.Events() {
		if ev.Time > updatedAt {
			updatedAt = ev.Time
		}
		if ev.Type == "turn/start" {
			blank = false
		}
	}
	running, agentAvailable := false, false
	if sc.agents != nil {
		if a, ok := sc.agents.Get(s.ID()); ok {
			// dsh list.ts: agentAvailable ⟺ a live Agent is attached. A
			// continuable child's view is writable only while its parent
			// is available ("父会话当前不在线" otherwise).
			agentAvailable = true
			running = a.Status() == "running"
		}
	}
	item := map[string]any{
		"sessionId":      s.ID(),
		"updatedAt":      updatedAt,
		"running":        running,
		"agentAvailable": agentAvailable,
		"blank":          blank,
	}
	if cwd := s.Header().Cwd; cwd != "" {
		item["cwd"] = cwd
	}
	addLineage(item, s.Header())
	// Every client-visible fold unit (modelSelection + title + todos +
	// permissions + …) must ride the list row — the frontend's
	// handleSessionAdded only seeds the per-session projectionStore
	// when `summary.projections` is present, and a brand-new session
	// (no title event yet) used to skip the field entirely. modelSelection
	// lives in projectionValues, not just title, so the model selector's
	// `faceOf('modelSelection').getSnapshot()` would stay undefined and
	// the trigger would pin at "正在加载模型…" until a much later
	// session/follow snapshot arrived. Returning the full block up
	// front matches dsh projectionBaseline and closes that timing
	// race.
	if proj, ok := sc.listProjectionHints(s); ok {
		item["projections"] = proj
	}
	return item
}

// handleSessionList serves session.list (live + cold persisted).
func (sc *Controller) handleSessionList(_ *cordis.Context, _ sessionListReq) (any, *gateway.RpcError) {
	items := make([]map[string]any, 0)
	liveIDs := make(map[string]bool)
	for _, s := range sc.sessions.List() {
		item := sc.liveSummary(s)
		items = append(items, item)
		liveIDs[s.ID()] = true
	}
	if sc.index != nil && sc.persistence != nil {
		if ids, err := sc.persistence.IDs(); err == nil {
			for _, id := range ids {
				if liveIDs[id] {
					continue
				}
				header, ok := sc.index.header(id)
				if !ok {
					continue
				}
				updatedAt := header.CreatedAt
				blank := true
				title := ""
				asOfSeq := int64(-1)
				if sum, err := sc.persistence.ReadSummary(id); err == nil {
					if sum.UpdatedAt > updatedAt {
						updatedAt = sum.UpdatedAt
					}
					blank = sum.TurnCount == 0
					title = sum.Title
					asOfSeq = sum.LastSeq
				}
				item := map[string]any{
					"sessionId":      id,
					"updatedAt":      updatedAt,
					"running":        false,
					"agentAvailable": false,
					"blank":          blank,
				}
				if header.Cwd != "" {
					item["cwd"] = header.Cwd
				}
				addLineage(item, header)
				addTitleProjection(item, title, asOfSeq)
				items = append(items, item)
			}
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		return items[i]["updatedAt"].(int64) > items[j]["updatedAt"].(int64)
	})
	return map[string]any{"items": items}, nil
}

// handleSessionHistory serves session.history / session.page (lazy
// materialize). Both names map to the same handler: gateway.Register
// stores dotted + slash aliases for the registered name, so `session.page`
// (the dsh wire method — web-frontend/packages/api/session-controller/
// lib/typert.remote-client.js:938) and `session.history` (go-harness's
// legacy dotted alias) reach this body.
//
// Wire shape (dsh SessionPage, packages/api/session-controller/src/
// types.ts:432-436):
//
//	{ records: [{type:'event', event:SessionWireEvent}], hasMore: false }
//
// The browser's historyEntries() helper reads frame.records and the
// JournalCarrier iterates frame.records[].event. The previous wire
// shape ({events:[{event:...}]}) is silently ignored — entries() returns
// `[]` and the page renders empty.
func (sc *Controller) handleSessionHistory(_ *cordis.Context, req sessionHistoryReq) (any, *gateway.RpcError) {
	// Frontend's typed-remote sends {address: {kind:'session', sessionId:id},
	// throughSeq, maxMessages} (SessionPageRequest); the legacy dsh shape
	// also accepts address.id. Try the nested address first, then fall
	// back to the top-level legacy alias (recovered via UnmarshalJSON).
	sessionID := req.Address.ChildSessionID
	if sessionID == "" {
		sessionID = req.Address.AddressID
	}
	if sessionID == "" {
		sessionID = req.Address.ID
	}
	if sessionID == "" {
		sessionID = req.legacySessionID
	}
	if sessionID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.history: address required", map[string]any{"issues": []any{}})
	}
	addr := sessionAddress{
		Kind: req.Address.Kind, ID: req.Address.ID, SessionID: req.Address.AddressID,
		ParentSessionID: req.Address.ParentSessionID, ChildSessionID: req.Address.ChildSessionID, Mode: req.Address.Mode,
	}
	sess, err := sc.materialize(sessionID)
	if err != nil {
		if addr.isSubagent() {
			ae := addressNotFound(addr, sessionID)
			return nil, gateway.RpcErr(ae.Code, ae.Message, ae.Details)
		}
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, sessionID, map[string]any{"sessionId": sessionID})
	}
	// The legacy top-level sessionId alias has no address to validate.
	if req.legacySessionID == "" || sessionID != req.legacySessionID {
		if ae := validateAddress(addr, sess); ae != nil {
			return nil, gateway.RpcErr(ae.Code, ae.Message, ae.Details)
		}
	}
	events := sess.Events()
	// throughSeq is inclusive; an unset/short client value means "through
	// the tail". beforeSeq is the exclusive bound the client sends when
	// prepending an older page (absent → -1).
	throughSeq := int64(len(events)) - 1
	if req.ThroughSeq > 0 && req.ThroughSeq < throughSeq {
		throughSeq = req.ThroughSeq
	}
	beforeSeq := int64(-1)
	if req.BeforeSeq > 0 {
		beforeSeq = req.BeforeSeq
	}
	if msg := validateTurnWindow(req.MaxMessages, req.TurnWindow); msg != "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, msg, map[string]any{})
	}
	window, hasMore := paginateByMessages(events, beforeSeq, req.MaxMessages, throughSeq, req.TurnWindow)
	records := make([]map[string]any, 0, len(window))
	for _, ev := range window {
		records = append(records, map[string]any{
			"type":  "event",
			"event": normalizeHistoryEvent(ev),
		})
	}
	out := map[string]any{"records": records, "hasMore": hasMore}
	if proj, ok := sc.projectionsFor(sess); ok {
		out["projections"] = proj
	}
	return out, nil
}

// handleSessionRename serves session.rename with title normalization.
func (sc *Controller) handleSessionRename(_ *cordis.Context, req sessionRenameReq) (any, *gateway.RpcError) {
	if req.SessionID == "" {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "session.rename: sessionId required", map[string]any{"issues": []any{}})
	}
	sess, err := sc.materialize(req.SessionID)
	if err != nil {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, req.SessionID, map[string]any{"sessionId": req.SessionID})
	}
	title := normalizeSessionTitle(req.Title, maxTitleBytes)
	if title == "" {
		details, _ := json.Marshal(map[string]any{"sessionId": req.SessionID})
		return nil, &gateway.RpcError{Code: "session/title-invalid", Message: "session title must contain visible characters", Details: details}
	}
	ev := sess.Append(sessiontitle.EventType,
		sessiontitle.EventData(title, nil, sessiontitle.Source{Kind: sessiontitle.SourceUser}))
	return map[string]any{"title": title, "seq": ev.Seq}, nil
}

// handleSessionPrompt serves session.prompt.
// Phase 2 #5: typed via gateway.RegisterTyped[sessionPromptReq].
// Phase 2 #N (image admission): the inbound content array now includes
// image parts; admission produces durable ContentBlocks before the
// message lands in the session log (dsh SessionCommandController.prompt
// → admitPromptContent → createUserMessage path).
func (sc *Controller) handleSessionPrompt(ctx *cordis.Context, req sessionPromptReq) (any, *gateway.RpcError) {
	if len(req.Content) == 0 {
		return nil, gateway.RpcErr("gateway/bad-request", "session.prompt: content is empty", nil)
	}
	// Resolve staged uploads first (dsh resolvePromptFileReceipts).
	receipts, rpcErr := sc.resolvePromptFileReceipts(req.SessionID, req.Content)
	if rpcErr != nil {
		return nil, rpcErr
	}
	store := attachment.Provider(sc.ctx)
	admitted, admErr := attachment.AdmitPromptContent(sc.ctx.Std(), store, attachment.DefaultImageLimits(), req.Content)
	if admErr != nil {
		// Map dsh admission error codes onto the wire. Closed
		// session/prompt-invalid code with a `reason` details key
		// mirrors the dsh details contract (types.ts:194).
		reason, _ := attachment.IsAdmissionError(admErr)
		if reason == "" {
			reason = "ADMISSION_FAILED"
		}
		return nil, gateway.RpcErr("session/attachment-invalid", admErr.Error(), map[string]any{"reason": reason})
	}
	// Translate admitted parts into llm.ContentBlocks (text → text
	// block; image → image block carrying the durable ref).
	blocks := make([]llm.ContentBlock, 0, len(admitted))
	for _, p := range admitted {
		switch p.Type {
		case "text":
			blocks = append(blocks, llm.NewTextBlock(p.Text))
		case "image":
			if p.Attachment == nil {
				continue
			}
			blocks = append(blocks, llm.NewImageBlock(llm.ImageAttachmentRef{
				AttachmentID: p.Attachment.AttachmentID,
				MediaType:    string(p.Attachment.MediaType),
				Bytes:        p.Attachment.Bytes,
				Width:        p.Attachment.Width,
				Height:       p.Attachment.Height,
				Name:         p.Attachment.Name,
			}))
		case "file":
			blocks = append(blocks, llm.NewFileBlock(p.File.AttachmentID, p.File.Name, int(p.File.Bytes)))
		}
	}
	provider, model := sc.defaultRouting()
	cwd := sc.cwd()
	if sess, err := sc.materialize(req.SessionID); err == nil && sess.Header().Cwd != "" {
		cwd = sess.Header().Cwd
	}
	a, aErr := sc.ensureAgentWithCwd(req.SessionID, cwd, provider, model)
	if aErr != nil {
		return nil, aErr
	}
	msg := llm.NewMessage(llm.RoleUser, blocks, llm.Source{Kind: llm.SourceUser})
	if want := req.ExpectedRoute; want != nil {
		ref := a.Selection()
		if ref == nil {
			return nil, gateway.RpcErr("session/model-unavailable", "无法确认会话模型，请重新打开会话", nil)
		}
		live := ref.Current()
		if live.Provider != want.Provider || live.Model != want.Model || want.Provider == "" || want.Model == "" {
			return nil, gateway.RpcErr("session/model-changed", "模型已变化，请重新确认后发送", nil)
		}
		if err := sc.llmrt.CheckInteractiveModel(ctx.Std(), want.Provider, want.Model, sc.defaultModel.Configured(want.Provider, want.Model)); err != nil {
			return nil, gateway.RpcErr("session/model-unavailable", err.Error(), nil)
		}
		msg.Source.Metadata = map[string]any{"expectedProvider": want.Provider, "expectedModel": want.Model}
	}
	if req.RequestID != "" {
		// Browser prompt echo correlation (dsh MessageSourceMap['user-rpc']):
		// surface the SessionRequestId on the durable event so the front-end
		// Session.observeSubmissionEvent can retire pendingSubmissions.
		msg.Source.RpcID = req.RequestID
	}
	// Receipts stay staged until this prompt is observed (its user/message
	// in history, or its queue occurrence removed); a refused prompt
	// restores their prior bindings (dsh bindPrompt + commit).
	rollback := sc.uploads.BindPrompt(req.SessionID, receipts, req.RequestID)
	// dsh commands.ts prompt: mode 'steer' joins the running turn's next
	// step (idle: wakes a turn that claims it); every other mode queues a
	// follow-up turn.
	deliver := a.Send
	if req.Mode == "steer" {
		if steerer, ok := a.(agent.FollowupAgent); ok {
			deliver = steerer.Steer
		}
	}
	if err := deliver(msg); err != nil {
		rollback()
		return nil, gateway.RpcErr("session/agent-busy", err.Error(), map[string]any{"reason": err.Error()})
	}
	if req.RequestID == "" {
		// Nothing can name this prompt later: retire at admission.
		sc.uploads.Retire(req.SessionID, receipts)
	}
	return map[string]any{"accepted": true}, nil
}

// handleSessionCancel serves session.cancel.
// Phase 2 #5: typed via gateway.RegisterTyped[sessionCancelReq].
func (sc *Controller) handleSessionCancel(_ *cordis.Context, req sessionCancelReq) (any, *gateway.RpcError) {
	if sc.agents == nil {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, req.SessionID, map[string]any{"sessionId": req.SessionID})
	}
	a, ok := sc.agents.Get(req.SessionID)
	if !ok {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, req.SessionID, map[string]any{"sessionId": req.SessionID})
	}
	// dsh session.cancel: agent.cancel({kind:'user'}, {keepInbox: true}) —
	// Stop ends the running turn but keeps queued input pending.
	if err := a.CancelKeepInboxWithCause(agent.AgentCancelCause{Kind: "user"}); err != nil {
		return nil, gateway.NewRpcError(gateway.CodeInternal, "cancel failed: "+err.Error())
	}
	// dsh SessionCancelValue (types.ts:344-348): { accepted: true }.
	// The browser's RemoteJournalDispatcher.onCancel reads result.ok then
	// drops the local echo; the previous `canceled` field name left
	// cancel un-confirmed in the UI.
	return map[string]any{"accepted": true}, nil
}

// osGetwd + readDir are stdlib forwarders so this file doesn't import
// os/io/fs directly (testability + future stubbing).
var (
	osGetwd = func() (string, error) { return "", nil }
	readDir = func(path string) ([]dirEntry, error) { return nil, nil }
)

type dirEntry struct{ Name string }

// handleFileReferencesList serves fileReferences.list — the @-trigger's
// "files" source. The wire contract is:
//
//	POST /api/fileReferences.list  {args:{agentId,query?}}
//	resp {ok:true, value: [{path,kind}, …]}              ← value IS the bare array
//
// dsh parity: dsh SessionFileReferences.list returns
// Promise<FileReferenceCandidate[]> directly; the gateway marshals any
// return value into envelope.value verbatim, so a bare slice here
// arrives as the bare array the browser's ui-reference expects
// (web-frontend/packages/client/ui-reference/src/client/index.ts:50
// reads r.value as the candidate list — wrapping it in {candidates:[…]}
// would render the menu empty, same shape mismatch as the historical
// skills.list items-vs-skills incident at methods.go:362-371).
//
// Missing or unknown agentId → empty array, not an error. The frontend
// treats an empty menu as "no completions" and renders gracefully; a
// 4xx here would crash the @-trigger controller.
func (sc *Controller) handleFileReferencesList(ctx *cordis.Context, req fileReferencesListReq) (any, *gateway.RpcError) {
	if sc.ctx == nil {
		return []filereference.Candidate{}, nil
	}
	svc := filereference.Provider(sc.ctx)
	if svc == nil {
		// No implementation mounted (file-reference-local not in the
		// boot bundle). Degrade to an empty list — the @ menu shows no
		// candidates, but the host is otherwise functional.
		return []filereference.Candidate{}, nil
	}
	cwd := ""
	if req.AgentID != "" && sc.sessions != nil {
		if sess, ok := sc.sessions.Get(req.AgentID); ok && sess != nil {
			cwd = sess.Header().Cwd
		}
	}
	if cwd == "" {
		// Fall back to the process cwd so dev-time callsites (no session
		// yet, or session not yet bound) still get useful completions.
		if w, err := osGetwd(); err == nil {
			cwd = w
		}
	}
	candidates, err := svc.List(sc.ctx.Std(), filereference.AgentCtx{Cwd: cwd}, req.Query)
	if err != nil {
		// Best-effort like the dsh referenceRemotes.files stub:
		// surface the failure as an empty list rather than a hard RPC
		// error, so a transient walk failure does not freeze the UI.
		return []filereference.Candidate{}, nil
	}
	if candidates == nil {
		// Force a non-nil slice so json.Marshal emits `[]` rather than
		// `null` (dsh ui-reference/handler filters out null on the way
		// in, but `[]` keeps wire shape identical across mounts).
		return []filereference.Candidate{}, nil
	}
	return candidates, nil
}

// handleSessionAttachment serves session.attachment.
//
// Authorization (the whole reason this method is not just a Store.Read):
// the dsh version rejects attachment reads unless the session has
// referenced this attachmentId somewhere in its own event log
// (commands.ts:357 referencedImage → imageBlockIn). We mirror the
// walk: scan Surface() for any block with AttachmentID == req.AttachmentID,
// recursing into tool-result blocks (dsh imageBlockIn is recursive over
// tool-result content too).
//
// Failures map onto the dsh wire error code 'session/attachment-invalid'
// with a reason details key (types.ts:194). An unknown sessionId is
// session-not-found (the standard code, not the attachment-invalid code).
func (sc *Controller) handleSessionAttachment(_ *cordis.Context, req sessionAttachmentReq) (any, *gateway.RpcError) {
	if req.SessionID == "" || req.AttachmentID == "" {
		return nil, gateway.RpcErr("gateway/bad-request", "session.attachment: sessionId and attachmentId required", nil)
	}
	if sc.sessions == nil {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, req.SessionID, map[string]any{"sessionId": req.SessionID})
	}
	sess, ok := sc.sessions.Get(req.SessionID)
	if !ok || sess == nil {
		return nil, gateway.RpcErr(gateway.CodeSessionNotFound, req.SessionID, map[string]any{"sessionId": req.SessionID})
	}
	if !sessionReferencesAttachment(sess, req.AttachmentID) {
		return nil, gateway.RpcErr("session/attachment-invalid", "image is not referenced by this session", map[string]any{"reason": "ATTACHMENT_NOT_REFERENCED"})
	}
	store := attachment.Provider(sc.ctx)
	if store == nil {
		return nil, gateway.RpcErr("session/attachment-invalid", "no attachment store mounted", map[string]any{"reason": "ATTACHMENT_UNAVAILABLE"})
	}
	raw, mime, err := store.ReadBytes(sc.ctx.Std(), attachment.AttachmentRef{Kind: attachment.KindImage, ID: req.AttachmentID})
	if err != nil {
		if err == attachment.ErrNotFound {
			return nil, gateway.RpcErr("session/attachment-invalid", "attachment not found", map[string]any{"reason": "ATTACHMENT_NOT_FOUND"})
		}
		return nil, gateway.RpcErr("session/attachment-invalid", err.Error(), map[string]any{"reason": "ATTACHMENT_READ_FAILED"})
	}
	return sessionAttachmentValue{
		Attachment: attachment.ImageAttachmentRef{
			AttachmentID: req.AttachmentID,
			MediaType:    mime,
			Bytes:        len(raw),
		},
		Data: base64.StdEncoding.EncodeToString(raw),
	}, nil
}

// sessionReferencesAttachment scans the live session's surface for any
// image block whose AttachmentID matches. Recurses into tool-result
// blocks so a tool-emitted image (e.g. read_image in dsh) counts too.
// Pure in-memory walk — no disk I/O — so it stays cheap.
func sessionReferencesAttachment(sess *session.Session, attachmentID string) bool {
	if sess == nil {
		return false
	}
	for _, m := range sess.Surface() {
		if messageReferencesAttachment(m.Content, attachmentID) {
			return true
		}
	}
	return false
}

func messageReferencesAttachment(blocks []llm.ContentBlock, attachmentID string) bool {
	for _, b := range blocks {
		if b.Type == llm.BlockImage && b.AttachmentID == attachmentID {
			return true
		}
		if b.Type == llm.BlockToolResult && messageReferencesAttachment(b.Content, attachmentID) {
			return true
		}
	}
	return false
}
