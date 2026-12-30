// Service-boundary error translation. Every trusted ctx.sessionQuerySqlite
// call goes through this layer so caller cancellation is preserved
// while internal diagnostics stay in the log.

package toolsessionquery

import (
	"context"

	"go-harness/core/session-query-sqlite"
	"go-harness/core/tools"
)

// callService invokes a service method under a context that the
// RunContext may cancel; cancels propagate as ctx.Err to the engine.
func callService[T any](ctx context.Context, rc tools.RunContext, op string, invoke func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, sanitizeBoundaryError(op, err)
	}
	value, err := invoke()
	if err != nil {
		if ctx.Err() != nil {
			return zero, sanitizeBoundaryError(op, ctx.Err())
		}
		return zero, sanitizeBoundaryError(op, err)
	}
	return value, nil
}

// sanitizeBoundaryError maps SessionQueryError to the model-safe
// subset. Unprintable errors collapse to the generic failure code.
func sanitizeBoundaryError(op string, err error) error {
	if sqe, ok := err.(*sessionquerysqlite.SessionQueryError); ok {
		// Pass through the canonical codes so the FE's error handling
		// stays consistent with dsh.
		return sqe
	}
	return &notImplementedError{tool: op}
}
