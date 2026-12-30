package workflowruntime

import (
	"fmt"
	"strings"

	"go-harness/core/workflow"
)

// ValidateMeta enforces the dsh WorkflowMeta shape.
// dsh: packages/workflow/workflow-worker-thread/src/meta.ts validateMeta.
//
// All violations are reported in one throw (not just the first), so
// the caller sees a complete failure list.
func ValidateMeta(meta workflow.WorkflowMeta) error {
	var violations []string

	if meta.Name == "" {
		violations = append(violations, "meta.name must be a non-empty string")
	}
	if meta.Description == "" {
		violations = append(violations, "meta.description must be a non-empty string")
	}
	// WhenToUse is optional.

	for i, p := range meta.Phases {
		if p.Title == "" {
			violations = append(violations, fmt.Sprintf("meta.phases[%d].title must be a non-empty string", i))
		}
	}

	if len(violations) > 0 {
		return workflow.NewWorkflowError(workflow.ErrCodeMetaInvalid,
			"invalid meta: "+strings.Join(violations, "; "))
	}
	return nil
}
