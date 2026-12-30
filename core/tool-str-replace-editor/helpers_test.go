package toolstrreplaceeditor_test

import (
	"gocordis/cordis"

	"go-harness/core/fs"
	"go-harness/core/tools"
)

// cordisContextForApply builds a minimal cordis context for the
// ApplyForTest path: tools + fs (no subprocess, no sessions).
func cordisContextForApply() *cordis.Context {
	ctx := cordis.New()
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		panic(err)
	}
	if _, err := ctx.Provide("fs", fs.NewLocal("."), nil); err != nil {
		panic(err)
	}
	return ctx
}
