// helpers_test.go — exposes runResultLike to the test package and
// provides the bootSearchCtx helper for the cordis wiring test.
package toolfssearch_test

import (
	"path/filepath"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	"go-harness/core/tools"
)

// bootSearchCtx wires a minimal cordis context for the plugin test:
// sessions + tools. The live ripgrep spawn path is exercised by the
// integration tests below; the plugin Apply itself only reads the
// cordis.GetAs of tools + subprocess.
func bootSearchCtx(t *testing.T) *cordis.Context {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	_ = store
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// filepathFromSlash converts "/" to the OS-native separator. Used
// to make path-relativization tests portable across Windows and
// POSIX (filepath.Rel returns OS-native separators).
func filepathFromSlash(p string) string {
	if filepath.Separator != '/' {
		return strings.ReplaceAll(p, "/", string(filepath.Separator))
	}
	return p
}
