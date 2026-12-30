// Delegation-depth accounting: the recursion budget a parent passes to its
// children (dsh dsh-subagent/depth). Kept apart from the service so
// composition helpers can read it without importing the registry.
package subagent

import (
	"fmt"

	"go-harness/core/agent"
)

// DelegationDepthOf reads an agent's delegation depth, treating absence as
// top-level depth zero (dsh delegationDepthOf). The persisted session
// header is authoritative and monotone: runtime
// AgentOptions.SubagentDepth may DEEPEN the count but can never lower it —
// a resumed child arrives with fresh options, and counting it from zero
// would let it delegate as if it were top-level.
func DelegationDepthOf(a agent.Agent) (int, error) {
	runtime := a.Options().SubagentDepth
	if runtime < 0 {
		return 0, fmt.Errorf("agent subagentDepth must be a non-negative safe integer")
	}
	header := a.Session().Header().DelegationDepth
	if runtime > header {
		return runtime, nil
	}
	return header, nil
}

// SubagentDepthError reports that starting a child would exceed the
// requested depth cap (dsh SubagentDepthError).
type SubagentDepthError struct {
	AttemptedDepth int
	MaxDepth       int
}

func (e *SubagentDepthError) Error() string {
	return fmt.Sprintf("subagent depth %d exceeds maxDepth %d", e.AttemptedDepth, e.MaxDepth)
}

// ResolveChildDepth resolves the child's delegation depth from its parent
// and enforces an optional cap (dsh resolveChildDepth).
//
// A nil parent is treated as the implicit top-level caller (depth 0)
// — callers like the workflow / ralph tools don't currently inject
// the parent agent into the StartRequest, but the depth budget still
// applies (one level for this child). Without this fallback the
// caller panics with a nil-deref inside DelegationDepthOf.
func ResolveChildDepth(parent agent.Agent, maxDepth *int) (int, error) {
	var parentDepth int
	if parent != nil {
		d, err := DelegationDepthOf(parent)
		if err != nil {
			return 0, err
		}
		parentDepth = d
	}
	childDepth := parentDepth + 1
	if childDepth < 0 {
		return 0, fmt.Errorf("subagent child depth exceeds the safe-integer range")
	}
	if maxDepth != nil && childDepth > *maxDepth {
		return 0, &SubagentDepthError{AttemptedDepth: childDepth, MaxDepth: *maxDepth}
	}
	return childDepth, nil
}

// AssertMaxDepth rejects a recursion cap that cannot represent an exact
// delegation depth (dsh assertSubagentMaxDepth). Non-negative ints are the
// only representable values in Go.
func AssertMaxDepth(maxDepth *int) error {
	if maxDepth != nil && *maxDepth < 0 {
		return fmt.Errorf("subagent maxDepth must be a non-negative safe integer")
	}
	return nil
}
