// Shared in-process child composition (dsh dsh-subagent/child-agent): the
// delegation-depth budget, the durable session metadata, the resolved
// child options, the delegated policy seed, and the scoped composition a
// child agent needs. Both the one-shot provider driver and the
// continuation manager compose children this way, so depth accounting,
// lineage stamping, and delegation policy have one home.
package subagent

import (
	"fmt"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	"go-harness/core/tools"
)

// SubagentDelegationContext is the model-facing delegation-scope statement
// for every in-process child (dsh SUBAGENT_DELEGATION_CONTEXT, verbatim).
// A runtime-context contribution rather than a system-prompt section, so
// the deployment's system prompt stays uniform across parents and
// children.
const SubagentDelegationContext = "You are a delegated subagent: your permission scope was fixed when you were started and cannot be " +
	"widened from inside this session — operations that require approval are rejected automatically. " +
	"When the task needs access beyond that scope, do not retry the denied operation; state the " +
	"limitation in your reply so the delegating agent can handle it."

// ResolveChildAgentOptions resolves the child's AgentOptions: the parent's
// provider/model/maxTokens route unless the request overrides it, stamped
// with the child's own delegation depth (dsh resolveChildAgentOptions).
//
// Cwd is inherited from the parent's session header when the parent has
// one — dsh childSessionMeta copies parentHeader.cwd into meta.cwd so the
// child's tools resolve paths against the delegating session's workspace,
// not the server launch directory. A nil parent (workflow / ralph tool
// path) leaves Cwd empty: the child becomes a top-level origin and its
// tools fall back to host defaults, matching dsh's loud-fail-then-loud-
// silent policy.
func ResolveChildAgentOptions(parent agent.Agent, requested *AgentOptionsOverrides, childDepth int) agent.CreateAgentOptions {
	out := agent.CreateAgentOptions{
		SubagentDepth:   childDepth,
		DelegationDepth: childDepth,
	}
	// parent may be nil for calls from workflow / ralph tools (the tool
	// runtime does not currently inject an agent). In that case the
	// caller is the implicit top-level agent — leave provider/model
	// unset and let the child resolve from the host defaults.
	if parent != nil {
		parentOpts := parent.Options()
		out.Provider = parentOpts.Provider
		out.Model = parentOpts.Model
		out.MaxTokens = parentOpts.MaxTokens
		// Dsh parity: childSessionMeta(parent).cwd === parentHeader.cwd.
		// Without this, the child's Header().Cwd is empty and tools fall
		// back to plugin root / shell runtime cwd instead of the
		// delegating session's workspace — the wire-level symptom of
		// "subagent doesn't see parent dir".
		out.Cwd = parent.Session().Header().Cwd
	}
	if requested != nil {
		if requested.Provider != "" {
			out.Provider = requested.Provider
		}
		if requested.Model != "" {
			out.Model = requested.Model
		}
		if requested.MaxTokens > 0 {
			out.MaxTokens = requested.MaxTokens
		}
		if requested.ReasoningEffort != "" {
			out.ReasoningEffort = requested.ReasoningEffort
		}
	}
	return out
}

// ChildSessionMeta builds the child session's durable creation metadata
// (dsh childSessionMeta): the parent's workspace, its direct lineage, the
// coarse product origin, and the recursion budget that must survive
// persistence. The preset field is omitted — go-harness composes no agent
// presets (documented deviation in docs/migration.md §11.2).
func ChildSessionMeta(parent agent.Agent, childDepth, lineageSeedLength int) (parentSession, origin, cwd string, delegationDepth, seedLength int) {
	// A nil parent produces empty parentSession/cwd — the child session
	// is recorded as a top-level origin without explicit lineage (dsh
	// accepts this when the caller is the implicit top-level agent,
	// e.g. the workflow / ralph tool path).
	if parent != nil {
		header := parent.Session().Header()
		return header.ID, "subagent", header.Cwd, childDepth, lineageSeedLength
	}
	return "", "subagent", "", childDepth, lineageSeedLength
}

// DelegatedPolicyOverrides is the policy seeded onto a child session's log
// at the delegation boundary (dsh DelegatedPolicyOverrides).
type DelegatedPolicyOverrides struct {
	// SandboxMode is the parent session's explicit sandbox-mode override,
	// or "" without one.
	SandboxMode string
	// ApprovalNever is true whenever the approval capability is composed:
	// a delegated child acts only within the sandbox scope fixed at
	// delegation, so its asks are rejected deterministically.
	ApprovalNever bool
}

// CaptureDelegatedPolicyOverrides captures the policy to seed into one
// delegation (dsh captureDelegatedPolicyOverrides). Call synchronously
// before the child start's first await: a later parent switch belongs to
// the parent's future, not to this child. Only the parent session's
// explicit sandbox override is captured — never deployment defaults — and
// the approval policy is pinned to 'never' regardless of the parent's own
// policy.
func CaptureDelegatedPolicyOverrides(ctx *cordis.Context, parent agent.Agent) DelegatedPolicyOverrides {
	out := DelegatedPolicyOverrides{}
	// parent may be nil for calls coming from the workflow / ralph
	// tools (the tool runtime does not inject an agent). Skip the
	// parent-scoped sandbox lookup; the cordis ctx already carries
	// the active policy the host should apply.
	if parent != nil {
		if policy, ok := cordis.GetAs[*sandboxpolicy.Policy](ctx, "sandboxPolicy"); ok {
			if mode, has := policy.OverrideFor(parent.ID()); has {
				out.SandboxMode = mode
			}
		}
	}
	if _, ok := ctx.Get("approval"); ok {
		out.ApprovalNever = true
	}
	return out
}

// AppendDelegatedPolicyOverrides appends the captured delegation policy
// onto the child's own log as source: 'delegation' events inside the
// unpublished creation window (dsh appendDelegatedPolicyOverrides), so the
// child's effective policy is reconstructable from its log alone. Appends
// land after any fork seed, so fresh policy wins stale seed state; later
// child switches still win over these events.
func AppendDelegatedPolicyOverrides(childSession *session.Session, overrides DelegatedPolicyOverrides) {
	if overrides.SandboxMode != "" {
		childSession.Append("sandbox/mode", map[string]any{"mode": overrides.SandboxMode, "source": "delegation"})
	}
	if overrides.ApprovalNever {
		childSession.Append("approval/policy", map[string]any{"policy": "never", "source": "delegation"})
	}
}

// ChildComposition is the scoped composition a child agent's creation
// window applies (dsh ChildComposition).
type ChildComposition struct {
	Persona    string
	ToolFilter *ToolFilter
}

// ApplyChildComposition composes one child inside its creation window (dsh
// applyChildComposition): the fixed delegation-scope statement, the
// per-child shadowing persona, and the tool restriction — all owned by the
// child's per-agent overlays and therefore invisible to its parent and
// siblings. Creation and cold resume both pass through here.
//
// Go adaptation (docs/migration.md §11.2.1): the scoped registrations
// become per-agent overlays on the loop agent; unknown filter names fail
// loud here, at the earliest point the global registry is known.
func ApplyChildComposition(childCtx *cordis.Context, child agent.Agent, parent agent.Agent, composition ChildComposition) error {
	overlays, err := BuildChildComposition(childCtx, composition)
	if err != nil {
		return err
	}
	fa, ok := child.(agent.FollowupAgent)
	if !ok {
		return fmt.Errorf("subagent: child agent does not support scoped composition")
	}
	return fa.SetOverlays(overlays)
}

// BuildChildComposition builds the child's overlays without installing
// them, so a caller can merge further per-child registrations (the
// structured-output tool) before the single SetOverlays call.
func BuildChildComposition(childCtx *cordis.Context, composition ChildComposition) (agent.Overlays, error) {
	overlays := agent.Overlays{}
	if composition.Persona != "" {
		// order 0：persona 遮蔽部署级 persona。
		overlays.ExtraPrompt = append(overlays.ExtraPrompt, composition.Persona)
	}
	// order 120：位于 sandbox/approval 策略句之后（Go 侧拼在既有提示
	// 末尾，见 §4.4 适配说明）。
	overlays.ExtraPrompt = append(overlays.ExtraPrompt, SubagentDelegationContext)
	if composition.ToolFilter != nil {
		toolls, ok := cordis.GetAs[*tools.ToolRuntime](childCtx, "tools")
		if !ok {
			return overlays, fmt.Errorf("subagent: tools service missing for tool filter validation")
		}
		for _, name := range composition.ToolFilter.Allow {
			if _, ok := toolls.Get(name); !ok {
				return overlays, fmt.Errorf("subagent: toolFilter allow names unknown tool %q", name)
			}
		}
		for _, name := range composition.ToolFilter.Deny {
			if _, ok := toolls.Get(name); !ok {
				return overlays, fmt.Errorf("subagent: toolFilter deny names unknown tool %q", name)
			}
		}
		overlays.ToolAllow = append([]string(nil), composition.ToolFilter.Allow...)
		overlays.ToolDeny = append([]string(nil), composition.ToolFilter.Deny...)
	}
	return overlays, nil
}
