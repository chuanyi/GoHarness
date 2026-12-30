package toolstrreplaceeditor

import (
	"context"
	"sync"

	"gocordis/cordis"

	"go-harness/core/fs"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"

	"go-harness/core/tools"
)

// Test-helper injection seams. Tests set these globals before
// invoking the closures; production code never touches them.
//
// Each has its own sync.RWMutex so the production closure can
// snapshot without holding the package mutex for the lifetime of
// the test.

var (
	testFSMu          sync.RWMutex
	testFSOverrideVal fsAPI
	testFSOverrideSet bool

	testPolMu          sync.RWMutex
	testPolOverrideVal *sandboxPolicy
	testPolOverrideSet bool
)

// SetTestFS installs a fake fsAPI for the duration of the test.
// Reset with SetTestFS(nil, false).
func SetTestFS(f fsAPI, on bool) {
	testFSMu.Lock()
	defer testFSMu.Unlock()
	testFSOverrideVal = f
	testFSOverrideSet = on
}

// SetTestPolicy installs a fake sandboxPolicy for the duration of
// the test. Reset with SetTestPolicy(nil, false).
func SetTestPolicy(p *sandboxPolicy, on bool) {
	testPolMu.Lock()
	defer testPolMu.Unlock()
	testPolOverrideVal = p
	testPolOverrideSet = on
}

func testFSOverride() (fsAPI, bool) {
	testFSMu.RLock()
	defer testFSMu.RUnlock()
	return testFSOverrideVal, testFSOverrideSet
}

func testPolicyOverride() (*sandboxPolicy, bool) {
	testPolMu.RLock()
	defer testPolMu.RUnlock()
	return testPolOverrideVal, testPolOverrideSet
}

// FsStatForTest is the test-export of the package-private fsStat.
type FsStatForTest = fsStat

// FsEntryForTest is the test-export of the package-private fsEntry.
type FsEntryForTest = fsEntry

// NewSandboxPolicyForTest constructs a sandboxPolicy for tests.
// Mode values: "read-only", "workspace-write", "danger-full-access".
func NewSandboxPolicyForTest(mode string) *sandboxPolicy {
	return &sandboxPolicy{mode: mode}
}

// RunForTest drives one tool invocation through the package's
// dispatch with the test-installed fakes. args is the JSON-shaped
// payload.
func RunForTest(args map[string]any) (losslessjson.Value, error) {
	rc := tools.RunContext{AgentID: "agent_1", Signal: context.Background()}
	return runCommand(context.Background(), losslessjson.Value(args), rc, testFSOrNil(), defaultConfig())
}

// testFSOrNil returns the test-installed fsAPI or nil. The dispatch
// reads this through testFSOverride(); nil means "no fs available"
// which would normally error, but RunForTest callers always set a
// fake first.
func testFSOrNil() fsAPI {
	if f, ok := testFSOverride(); ok {
		return f
	}
	return nil
}

// RenderForTest exposes the Render closure for tests.
func RenderForTest(value losslessjson.Value) ([]llm.ContentBlock, error) {
	return renderCommand(value)
}

// ApplyForTest runs the plugin's apply with a minimal cordis
// context (tools + fs only). It is the live plugin-instance test
// (Phase 2 doesn't mount subprocess). Use only in single-shot
// tests; the live plugin instance is left mounted.
func ApplyForTest() error {
	ctx := cordis.New()
	if _, err := ctx.Provide("tools", tools.NewRuntime(ctx), nil); err != nil {
		return err
	}
	if _, err := ctx.Provide("fs", fs.NewLocal("."), nil); err != nil {
		return err
	}
	_, err := ctx.Plugin(Plugin(), nil)
	return err
}
