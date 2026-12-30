// Package subagent is the Go port of @deepseek-ai/dsh-subagent: the
// subagent capability seam (ctx service "subagents") — a named-provider
// registry plus a capability-validating start API, one-shot runs, durable
// descriptor identity, and (in continuation.go) the continuable-child
// orchestration manager.
//
// Same-process providers are trusted typed collaborators; requests and
// results are borrowed immutable values. Multiple providers coexist, each
// under a unique name (the LLM adapter registry shape, not the single
// bash executor).
package subagent

import (
	"context"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Stop reasons (dsh SubagentStopReasonMap). The known cases mirror the
// harness turn-end vocabulary so the tool layer maps a non-completed result
// to an isError tool result; a backend may add variants (consumers branch
// on the known cases and fall through default).
const (
	StopReasonCompleted = "completed"
	StopReasonAborted   = "aborted"
	StopReasonError     = "error"
	StopReasonMaxTokens = "max-tokens"
	StopReasonRefusal   = "refusal"
)

// SubagentError is the typed failure shared by subagent service and
// provider operations (dsh SubagentError, a HarnessError with a code).
type SubagentError struct {
	Code  string
	Msg   string
	Cause error
}

func (e *SubagentError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return "subagent: " + e.Code
}

func (e *SubagentError) Unwrap() error { return e.Cause }

func newSubagentError(code, msg string) *SubagentError {
	return &SubagentError{Code: code, Msg: msg}
}

// Error codes (dsh SubagentError codes, byte-for-byte).
const (
	ErrNoProvider               = "NO_PROVIDER"
	ErrDuplicateProvider        = "DUPLICATE_PROVIDER"
	ErrUnsupportedCapability    = "UNSUPPORTED_CAPABILITY"
	ErrContinuationUnavailable  = "CONTINUATION_UNAVAILABLE"
	ErrPersistenceUnavailable   = "PERSISTENCE_UNAVAILABLE"
	ErrNotResumable             = "NOT_RESUMABLE"
	ErrUnauthorized             = "UNAUTHORIZED"
	ErrDraining                 = "DRAINING"
	ErrActivationClosing        = "ACTIVATION_CLOSING"
	ErrActivationTeardownFailed = "ACTIVATION_TEARDOWN_FAILED"
	ErrActivationSetupRevoked   = "ACTIVATION_SETUP_REVOKED"
	ErrActivationSetupRelease   = "ACTIVATION_SETUP_RELEASE_FAILED"
	ErrCancelled                = "CANCELLED" //nolint:misspell
	ErrParentUnavailable        = "PARENT_UNAVAILABLE"
)

// Capabilities are the start-time features a provider supports (dsh
// SubagentCapabilities). Each flag corresponds one-to-one to a
// StartRequest option.
type Capabilities struct {
	OutputSchema bool
	DepthLimit   bool
	ToolFilter   bool
	Persona      bool
}

// ToolFilter is one child tool scoping (dsh ToolRestriction): allow keeps
// only the named global tools, deny removes them. Filtered tools vanish
// from the child's prompt AND refuse execution (one visibility).
type ToolFilter struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// AgentOptionsOverrides are the per-child agent option overrides (dsh
// AgentOptions subset the seam forwards): provider/model route and token
// budget; omitted fields use child-loop defaults.
//
// ReasoningEffort was added in P1-23 Phase B to carry the
// model-supplied effort override through to the child loop's LLM
// routing. Empty means inherit.
type AgentOptionsOverrides struct {
	Provider        string
	Model           string
	MaxTokens       int
	ReasoningEffort string
}

// StartRequest is what a caller asks for when starting a ONE-SHOT subagent
// (dsh SubagentStartRequest). The tool layer builds this from the model's
// {description, prompt} plus its own config; the service validates
// capabilities against the named provider and resolves the durable
// descriptor before dispatching to Provider.Start.
type StartRequest struct {
	// Label is an optional short display label persisted with a
	// session-backed child.
	Label string
	// Prompt is the content delivered as the child's user message.
	Prompt []llm.ContentBlock
	// Parent is the spawning agent; in-process providers derive workspace,
	// lineage, and delegation depth from its durable session state.
	Parent agent.Agent
	// Signal is the caller cancellation. A provider rejects Start after
	// cleaning partial resources when it fires before the run is
	// published, and cancels the published run's turn work afterwards.
	Signal context.Context
	// AgentOptions overrides the inherited parent route.
	AgentOptions *AgentOptionsOverrides
	// OutputSchema is an object-rooted JSON Schema within the enforced
	// subset (tools.AssertObjectJsonSchema). Start rejects unsupported
	// schemas or providers without the capability.
	OutputSchema losslessjson.Value
	// MaxDepth is an optional absolute delegation-depth cap for the child.
	MaxDepth *int
	// ToolFilter is optional child tool scoping.
	ToolFilter *ToolFilter
	// Persona is an optional per-child persona shadowing the deployment
	// persona.
	Persona string
}

// ResolvedStartRequest is the provider-facing one-shot request after the
// service resolves the durable child descriptor (dsh
// ResolvedSubagentStartRequest).
type ResolvedStartRequest struct {
	StartRequest
	// Descriptor is the detached descriptor a session-backed provider
	// persists in the child log.
	Descriptor DescriptorData
}

// ContinuableCreateRequest is what the continuation manager asks a provider
// for while materializing one continuable child's FIRST activation (dsh
// ContinuableCreateRequest). The manager owns identity reservation and
// every later operation.
type ContinuableCreateRequest struct {
	// SessionID is the reserved durable child session id.
	SessionID string
	// Parent is the delegating parent agent whose history a seeding
	// provider reads.
	Parent agent.Agent
	// Signal is caller cancellation, owning preparation only until the
	// manager accepts the initial prompt.
	Signal context.Context
}

// ContinuableCreateSpec is a provider's detached contribution to one
// continuable child's creation — DATA, never a capability (dsh
// ContinuableCreateSpec). Seed is the completed-turn prefix of the
// parent's log, or absent for a fresh child.
type ContinuableCreateSpec struct {
	Seed []session.Event
}

// Result is the terminal outcome of a subagent run (dsh SubagentResult).
type Result struct {
	// Output is the child's final assistant output: the content of its
	// last non-empty assistant message, else its accumulated assistant
	// text stream, or empty when the child produced neither.
	Output []llm.ContentBlock
	// Structured is the captured value after a requested OutputSchema was
	// satisfied; absent otherwise.
	Structured losslessjson.Value
	// StopReason is why the run ended; a non-completed reason means Output
	// may be partial.
	StopReason string
}

// Run is the one-shot child handle returned after publication (dsh
// SubagentRun). Consumers must always Dispose to cancel remaining work and
// reach quiescence.
type Run struct {
	// ID is the parent-scoped run id. For a local run this equals the
	// published child session id; a remote provider mints an id unique in
	// the parent namespace.
	ID string
	// LocalAgent is the exact published in-process child, or nil for a
	// remote run.
	LocalAgent agent.Agent
	// Result blocks until settlement and returns the terminal result. It
	// never errors — a child-level or infrastructure failure resolves
	// with StopReason 'error' (dsh result contract; Go adaptation of the
	// multi-consumer Promise: a stored value plus a done channel instead
	// of a single-consumer channel).
	Result func() Result
	// Done closes when the run settles (select-based waits).
	Done <-chan struct{}
	// Dispose cancels remaining work, reaches child quiescence, and
	// releases resources. Idempotent.
	Dispose func() error
}

// Provider is one registered transport for running child agents (dsh
// SubagentProvider). The service may call one provider concurrently for
// distinct children; providers isolate operation-local mutable state.
type Provider interface {
	// Name is the unique registry name (e.g. "spawn", "fork").
	Name() string
	// Capabilities are the start-time features this provider supports.
	Capabilities() Capabilities
	// InheritsParentContext reports whether the child sees the parent's
	// completed-turn prefix (descriptive — the model-facing tool derives
	// truthful wording from it).
	InheritsParentContext() bool
	// Start establishes a ONE-SHOT child and returns its handle after
	// publication. The service has already validated every requested
	// start-time capability and resolved the descriptor. Before
	// fulfillment the provider owns setup and cleans any unpublished
	// partial resources before failing; ownership transfers on
	// fulfillment.
	Start(req *ResolvedStartRequest) (*Run, error)
}

// ContinuableProvider extends Provider with the continuable-creation
// capability (dsh SubagentProvider.prepareContinuable — method presence IS
// the capability). The provider never sees the child's Agent, turns, or
// teardown: the continuation manager owns the child's whole lifecycle
// after preparation.
type ContinuableProvider interface {
	Provider
	PrepareContinuable(req *ContinuableCreateRequest) (ContinuableCreateSpec, error)
}

// RunInfo is the observe-only identifying detail of a published subagent
// run, carried by subagent/start (dsh SubagentRunInfo).
type RunInfo struct {
	RunID    string `json:"runId"`
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Local    bool   `json:"local"`
}

// RunEndInfo is the observe-only outcome detail of a settled subagent run,
// carried by subagent/end (dsh SubagentRunEndInfo).
type RunEndInfo struct {
	RunID    string `json:"runId"`
	Provider string `json:"provider"`
	ID       string `json:"id"`
	Local    bool   `json:"local"`
	// StopReason is the terminal stop reason.
	StopReason string `json:"stopReason"`
	// LastAssistantMessage is the child's final assistant output, selected
	// by the same rule as Result.Output; absent when the child produced
	// none.
	LastAssistantMessage []llm.ContentBlock `json:"lastAssistantMessage,omitempty"`
}

// ProviderAdded fires when a provider became resolvable in the registry
// (dsh subagent/provider-added, emit).
var ProviderAdded = cordis.NewEmitEvent[Provider]("subagent/provider-added")

// ProviderRemoved fires when a provider left the registry (dsh
// subagent/provider-removed, emit). Accepted runs remain holder-owned.
var ProviderRemoved = cordis.NewEmitEvent[string]("subagent/provider-removed")

// RunStart fires when a provider established a published child (dsh
// subagent/start). Scope-filtered dispatch keys the carrier by the
// delegating parent, so a parent-scoped listener observes only its own
// delegations; paired with RunEnd.
var RunStart = cordis.NewEmitEvent[RunInfo]("subagent/start")

// RunEnd fires when a published child settled (dsh subagent/end), paired
// with one RunStart by runId and dispatched to the same scoped audience.
var RunEnd = cordis.NewEmitEvent[RunEndInfo]("subagent/end")
