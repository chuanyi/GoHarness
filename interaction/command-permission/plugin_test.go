// Wire + behavior tests for the /permission slash command.
package commandpermission_test

import (
	"strings"
	"testing"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	approval "go-harness/interaction/user-approval"

	commandpermission "go-harness/interaction/command-permission"
	commands "go-harness/interaction/commands"
	presets "go-harness/interaction/permission-presets"
)

// mountAll wires session + commands + permission-presets +
// command-permission into a fresh cordis context so the
// Apply chains resolve in the documented order.
func mountAll(t *testing.T) (*cordis.Context, *session.Store, *commands.Runtime, *presets.Service) {
	t.Helper()
	ctx := cordis.New()
	store := session.NewStore(ctx)
	ssPlugin := &cordis.Plugin{
		Name: "session",
		Apply: func(c *cordis.Context, _ any) error {
			_, err := c.Provide("sessions", store, nil)
			return err
		},
	}
	if _, err := ctx.Plugin(ssPlugin, nil); err != nil {
		t.Fatalf("mount session: %v", err)
	}
	// Commands must mount before command-permission (commands runtime
	// is the registry target).
	if _, err := ctx.Plugin(commands.Plugin(), nil); err != nil {
		t.Fatalf("mount commands: %v", err)
	}
	// permission-presets needs sandbox-policy + approval — wire those
	// inline so the test doesn't pull the live composition.
	pol := sandboxpolicy.NewPolicy(ctx, store)
	app := approval.New(ctx, store)
	pst := presets.New(ctx, store, pol, app)
	if _, err := ctx.Provide("permission", pst, nil); err != nil {
		t.Fatalf("provide permission: %v", err)
	}
	if _, err := ctx.Plugin(commandpermission.Plugin(), nil); err != nil {
		t.Fatalf("mount command-permission: %v", err)
	}
	rt, ok := cordis.GetAs[*commands.Runtime](ctx, commands.ServiceName)
	if !ok {
		t.Fatal("commands service missing")
	}
	return ctx, store, rt, pst
}

// getSession wraps Store.Get with a t.Fatal so each test keeps its
// single-line Execute call.
func getSession(t *testing.T, store *session.Store) *session.Session {
	t.Helper()
	sess, ok := store.Get("agent_1")
	if !ok {
		t.Fatal("agent_1 session not prepared")
	}
	return sess
}

// TestSlashPermissionAppliesPreset drives /permission workspace-write
// end-to-end and verifies the same SelectFor-visible state the Web
// PermissionSelect reads after the round-trip.
func TestSlashPermissionAppliesPreset(t *testing.T) {
	_, store, rt, pst := mountAll(t)
	store.Prepare("agent_1", session.PrepareOptions{})
	// PinInitial would normally be fired by the SessionCreated hook —
	// simulate the same effect so SelectFor has a baseline to overwrite.
	pst.PinInitial("agent_1")

	exec, err := rt.Execute(getSession(t, store), "/permission workspace-write")
	if err != nil {
		t.Fatalf("Execute /permission workspace-write: %v", err)
	}
	if exec == nil {
		t.Fatal("nil execution")
	}
	if exec.Result.Kind != commands.ResultSuccess {
		t.Fatalf("result kind = %q, want success; text=%q", exec.Result.Kind, exec.Result.Text)
	}
	if !strings.Contains(exec.Result.Text, "preset workspace-write") {
		t.Errorf("text = %q", exec.Result.Text)
	}
	// SelectFor must now report workspace-write.
	sel, ok := pst.SelectFor("agent_1")
	if !ok {
		t.Fatal("SelectFor: session not found")
	}
	if cur, _ := sel["currentValue"].(string); cur != presets.PresetWorkspaceWrite {
		t.Fatalf("currentValue = %q, want %q", cur, presets.PresetWorkspaceWrite)
	}
}

// TestSlashPermissionBareCall confirms a bare `/permission` echoes the
// current preset + the available names (dsh parity; same as the legacy
// apiproxy/permission.go:73-83 path).
func TestSlashPermissionBareCall(t *testing.T) {
	_, store, rt, pst := mountAll(t)
	store.Prepare("agent_1", session.PrepareOptions{})
	pst.PinInitial("agent_1")

	exec, err := rt.Execute(getSession(t, store), "/permission")
	if err != nil {
		t.Fatalf("Execute bare /permission: %v", err)
	}
	if exec == nil {
		t.Fatal("nil execution")
	}
	if exec.Result.Kind != commands.ResultSuccess {
		t.Fatalf("result kind = %q, want success; text=%q", exec.Result.Kind, exec.Result.Text)
	}
	for _, want := range []string{"current preset", "available:", "workspace-write"} {
		if !strings.Contains(exec.Result.Text, want) {
			t.Errorf("text missing %q: %q", want, exec.Result.Text)
		}
	}
}

// TestSlashPermissionUnknownPreset confirms a bad preset name produces
// a kind:error result (not a runtime panic and not a silent drop).
func TestSlashPermissionUnknownPreset(t *testing.T) {
	_, store, rt, _ := mountAll(t)
	store.Prepare("agent_1", session.PrepareOptions{})

	exec, err := rt.Execute(getSession(t, store), "/permission nope")
	if err != nil {
		t.Fatalf("Execute /permission nope: %v", err)
	}
	if exec == nil {
		t.Fatal("nil execution")
	}
	if exec.Result.Kind != commands.ResultError {
		t.Fatalf("result kind = %q, want error; text=%q", exec.Result.Kind, exec.Result.Text)
	}
	if !strings.Contains(exec.Result.Text, "unknown preset") {
		t.Errorf("text missing 'unknown preset': %q", exec.Result.Text)
	}
}

// TestSlashPermissionSwitchRoundTrip applies two switches in sequence
// to make sure each ApplyPreset call observes the previous one (the
// exact symptom the Web dropdown exhibits in production).
func TestSlashPermissionSwitchRoundTrip(t *testing.T) {
	_, store, rt, pst := mountAll(t)
	store.Prepare("agent_1", session.PrepareOptions{})
	pst.PinInitial("agent_1")

	for _, preset := range []string{presets.PresetReadOnly, presets.PresetDangerFullAccess, presets.PresetWorkspaceWrite} {
		exec, err := rt.Execute(getSession(t, store), "/permission "+preset)
		if err != nil {
			t.Fatalf("Execute /permission %s: %v", preset, err)
		}
		if exec.Result.Kind != commands.ResultSuccess {
			t.Fatalf("switch to %s: kind=%q text=%q", preset, exec.Result.Kind, exec.Result.Text)
		}
		sel, ok := pst.SelectFor("agent_1")
		if !ok {
			t.Fatalf("SelectFor after %s: not found", preset)
		}
		if cur, _ := sel["currentValue"].(string); cur != preset {
			t.Fatalf("after switch, currentValue = %q, want %q", cur, preset)
		}
	}
}

// TestRegisteredWithLoader verifies the plugin is reachable via the
// process-wide loader registry — the blank import in boot/register.go
// is what wires init()'s loader.Register into Resolve(). Without it,
// cordis.yml's `- id: command-permission` entry would log "cannot
// resolve plugin" and the slash command would never mount.
func TestRegisteredWithLoader(t *testing.T) {
	p, ok := loader.Resolve(commandpermission.PluginName)
	if !ok {
		t.Fatalf("loader.Resolve(%q) returned not-registered; blank import in boot/register.go missing?",
			commandpermission.PluginName)
	}
	if p == nil {
		t.Fatal("resolved plugin is nil")
	}
}
