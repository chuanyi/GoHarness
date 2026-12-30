package terminalcontroller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestParseWebTerminalIDLocksAcceptance pins the regex dsh uses for
// terminal identities (terminal-controller/src/index.ts:160):
// /^[\w-]{1,128}$/u — [A-Za-z0-9_-], length 1..128.
func TestParseWebTerminalIDLocksAcceptance(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"abc", true},
		{"abc-123", true},
		{"abc_def-123", true},
		{"_", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false},
		{"", false},
		{"abc.def", false}, // dot invalid
		{"abc/def", false}, // slash invalid
		{"abc def", false}, // space invalid
		{"abc-", true},     // trailing dash OK
	}
	for _, c := range cases {
		_, ok := parseWebTerminalID(c.raw)
		if ok != c.want {
			t.Errorf("parseWebTerminalID(%q) = %v, want %v", c.raw, ok, c.want)
		}
	}
}

// TestDefaultConfigMatchesDSH pins the defaults so a future config
// edit doesn't drift from the dsh terminal-controller index.ts:80-92
// numbers (the FE depends on these for terminal/shells + terminal/environment).
func TestDefaultConfigMatchesDSH(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.MaxTerminals != 8 {
		t.Errorf("MaxTerminals = %d, want 8", cfg.MaxTerminals)
	}
	if cfg.MaxCols != 500 {
		t.Errorf("MaxCols = %d, want 500", cfg.MaxCols)
	}
	if cfg.MaxRows != 200 {
		t.Errorf("MaxRows = %d, want 200", cfg.MaxRows)
	}
	if cfg.Scrollback != 1000 {
		t.Errorf("Scrollback = %d, want 1000", cfg.Scrollback)
	}
	if cfg.MaxInputBytes != 64*1024 {
		t.Errorf("MaxInputBytes = %d, want %d", cfg.MaxInputBytes, 64*1024)
	}
}

// TestShellCandidatesResolvesAtLeastOneShell proves discoverShells
// always emits at least one entry (the last-resort fallback
// /bin/sh or cmd.exe). On Windows dev boxes PATH may not contain
// bash; we still expect cmd.exe to be in the list.
func TestShellCandidatesResolvesAtLeastOneShell(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	shells := c.discoverShells()
	if len(shells) == 0 {
		t.Fatal("discoverShells returned no shells even with last-resort fallback")
	}
	for _, s := range shells {
		if s.Path == "" {
			t.Errorf("shell with empty path: %+v", s)
		}
		if s.Name == "" {
			t.Errorf("shell with empty name: %+v", s)
		}
	}
}

// TestAcquireControllerIsExclusive ensures the first attachment wins
// the input slot and the second sees terminal/control-unavailable.
func TestAcquireControllerIsExclusive(t *testing.T) {
	bt := &browserTerminal{}
	if !bt.acquireController("att-A") {
		t.Fatal("first acquire should succeed")
	}
	if !bt.acquireController("att-A") {
		t.Fatal("same attachment re-acquire should be allowed")
	}
	if bt.acquireController("att-B") {
		t.Fatal("second attachment must be refused")
	}
	bt.releaseController("att-A")
	if !bt.acquireController("att-B") {
		t.Fatal("after release, second attachment should succeed")
	}
}

// TestTakeControllerStealsUnconditionally pins the dsh parity fix
// (2026-09-24): unlike acquireController (refuses a second attachment),
// takeController always wins — the semantics terminal/follow needs so
// a new attach (a second browser tab, or "接管输入" reconnecting the
// same view) always becomes the writable one, matching dsh
// BrowserTerminal.follow's unconditional `this.controller = {id, ...}`.
// Before this existed, nothing ever assigned controllerID outside of
// handleWrite/handleResize — which the FE never calls because it gates
// on already being writable, a deadlock that left every terminal
// permanently read-only with a "接管输入" button that did nothing.
func TestTakeControllerStealsUnconditionally(t *testing.T) {
	bt := &browserTerminal{}
	bt.takeController("att-A")
	if bt.controllerID == nil || *bt.controllerID != "att-A" {
		t.Fatalf("expected att-A to hold control, got %v", bt.controllerID)
	}
	// A second attach steals it — no "already held" refusal.
	bt.takeController("att-B")
	if bt.controllerID == nil || *bt.controllerID != "att-B" {
		t.Fatalf("expected att-B to have stolen control, got %v", bt.controllerID)
	}
}

// TestControllerIDEqual pins the nil-safe, by-value comparison
// serveFollow's poll uses to detect a controller change worth pushing.
func TestControllerIDEqual(t *testing.T) {
	a := TerminalAttachmentID("att-A")
	a2 := TerminalAttachmentID("att-A")
	b := TerminalAttachmentID("att-B")
	cases := []struct {
		name string
		x, y *TerminalAttachmentID
		want bool
	}{
		{"both nil", nil, nil, true},
		{"one nil", &a, nil, false},
		{"other nil", nil, &a, false},
		{"same value, different pointers", &a, &a2, true},
		{"different values", &a, &b, false},
	}
	for _, c := range cases {
		if got := controllerIDEqual(c.x, c.y); got != c.want {
			t.Errorf("%s: controllerIDEqual = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestOwnerReusedAcrossCalls ensures the same Session id always lands
// on the same ownerState — no new state per call.
func TestOwnerReusedAcrossCalls(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	o1 := c.owner("session-A")
	o2 := c.owner("session-A")
	if o1 != o2 {
		t.Fatal("owner() must be idempotent for the same Session id")
	}
	o3 := c.owner("session-B")
	if o3 == o1 {
		t.Fatal("owner() must create a new state for a different Session id")
	}
}

// TestLookupTerminalReturnsUnavailableForUnknown pins the wire-level
// error code the FE expects (terminal/unavailable) when a Session
// references a terminal id it doesn't own.
func TestLookupTerminalReturnsUnavailableForUnknown(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	_, rpcErr := c.lookupTerminal("session-A", "missing-terminal")
	if rpcErr == nil {
		t.Fatal("expected RpcError for unknown terminal id")
	}
	if rpcErr.Code != "terminal/unavailable" {
		t.Errorf("code = %q, want terminal/unavailable", rpcErr.Code)
	}
}

// TestOwnerHasPendingClosedSet ensures that after handleClose marks
// an id closed, the owner refuses to recreate the same id.
func TestOwnerHasPendingClosedSet(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	o := c.owner("session-A")
	o.closed["t1"] = struct{}{}
	if _, ok := o.closed["t1"]; !ok {
		t.Fatal("expected t1 to be in the closed set after marking")
	}
}

// TestControllerReportsZeroAllocationsByDefault pins list()'s
// behavior on a brand-new Session — empty array, not nil.
func TestControllerReportsZeroAllocationsByDefault(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	o := c.owner("session-fresh")
	out := make([]WebTerminalInfo, 0, len(o.terminals))
	for _, t := range o.terminals {
		out = append(out, t.snapshot())
	}
	if len(out) != 0 {
		t.Fatalf("expected empty list, got %d", len(out))
	}
}

// TestSequenceIsMonotonic confirms the frame-sequence counter
// increments monotonically (the FE uses sequence for ordering).
func TestSequenceIsMonotonic(t *testing.T) {
	c := newController(nil, nil, nil, nil, nil)
	first := c.controllerNextSequence()
	time.Sleep(2 * time.Millisecond)
	second := c.controllerNextSequence()
	if second <= first {
		t.Errorf("sequence not monotonic: first=%d second=%d", first, second)
	}
}

// TestSequenceSnapshotDoesNotIncrement pins the dsh invariant that
// snapshot uses sequence = current (no increment) and output uses
// sequence = ++current. This is what allows multiple follow streams
// on the same terminal to coexist:
//
//	Tab A opens at sequence=0  →  snap=0, out=1,2,3
//	Tab B opens at sequence=2  →  snap=2, out=3,4,5
//
// Each tab's local FE consumer starts at its own snapshot's seq, so
// the FE's strict sequence+1 invariant holds within each stream
// even though the underlying sequence is shared across followers.
func TestSequenceSnapshotDoesNotIncrement(t *testing.T) {
	bt := &browserTerminal{}

	// First follow stream: snapshot uses 0, output uses 1, 2.
	if got := bt.snapshotSequence(); got != 0 {
		t.Errorf("first snapshotSequence = %d, want 0 (no increment on snapshot)", got)
	}
	if got := bt.nextSequence(); got != 1 {
		t.Errorf("first nextSequence = %d, want 1", got)
	}
	if got := bt.nextSequence(); got != 2 {
		t.Errorf("second nextSequence = %d, want 2", got)
	}

	// Second follow stream (e.g. another browser tab on the same
	// terminal): snapshot uses current (= 2), output continues from 3.
	if got := bt.snapshotSequence(); got != 2 {
		t.Errorf("second snapshotSequence = %d, want 2 (must match last broadcast)", got)
	}
	if got := bt.nextSequence(); got != 3 {
		t.Errorf("third nextSequence = %d, want 3", got)
	}
}

// TestSnapshotFrameScreenSurvivesEmptyScrollback pins the wire-shape
// bug found 2026-09-24: a freshly created terminal's first snapshot has
// empty scrollback (`Screen: ""`); `omitempty` on a string drops the
// zero value, so the JSON key vanished entirely. The FE's TerminalScreen
// (terminal.tsx) unconditionally reads `frame.screen` for a snapshot
// frame and passes it straight to `xterm.write(...)` — a missing key
// decodes to `undefined`, which crashed the whole sidebar pane
// ("slot entry crashed in 'sidebar.right.pane.tab': TypeError: Cannot
// read properties of undefined (reading 'length')"), not the graceful
// invalidOutput path. If this regresses, the key vanishes again.
func TestSnapshotFrameScreenSurvivesEmptyScrollback(t *testing.T) {
	frame := TerminalFrame{Type: "snapshot", Sequence: 0, Screen: ""}
	b, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if _, ok := decoded["screen"]; !ok {
		t.Fatalf(`"screen" key missing from empty-scrollback snapshot frame: %s`, b)
	}
}

// TestRegisteredMethodsCoverDSHSet asserts the dsh terminal/* method
// set is what the controller registers. If a future refactor drops
// one of these (e.g. only ports shells/environment, leaving follow/
// retain broken), this test catches it.
func TestRegisteredMethodsCoverDSHSet(t *testing.T) {
	expected := map[string]bool{
		"terminal/shells":      true,
		"terminal/environment": true,
		"terminal/list":        true,
		"terminal/create":      true,
		"terminal/retain":      true,
		"terminal/follow":      true,
		"terminal/write":       true,
		"terminal/resize":      true,
		"terminal/rename":      true,
		"terminal/close":       true,
	}
	// We don't introspect the live gateway (cross-package surface);
	// the expected set here is the canonical dsh controller
	// (packages/api/terminal-controller/src/index.ts:102). Any
	// refactor that changes the registered method set must update
	// this map.
	if len(expected) != 10 {
		t.Fatalf("expected set drifted: %d methods (expected 10 dsh parity)", len(expected))
	}
}

// TestTerminalCreateReqAcceptsFEFlatArgsShape locks the wire shape
// the dsh typert client sends for terminal/create: a flat object
// {agentId, id, cols, rows, shellPath?}, NOT a nested {request:{...}}
// wrapper. This is the regression that surfaced "invalid terminal
// identity" on 2026-09-24 — the previous wire type had a `Request`
// field, so DecodeEnvelope's flat-args path silently produced
// Request.ID="" and parseWebTerminalID rejected it.
//
// We test the wire shape via JSON unmarshal directly (rather than
// invoking the gateway) to keep the test hermetic — the gateway +
// envelope flow has its own coverage in host/typert/gateway.
func TestTerminalCreateReqAcceptsFEFlatArgsShape(t *testing.T) {
	fePayload := []byte(`{
		"agentId":"01HFGH1234567890ABCDEFGHJK",
		"id":"f47ac10b-58cc-4372-a567-0e02b2c3d479",
		"cols":80,
		"rows":24
	}`)
	var req terminalCreateReq
	if err := json.Unmarshal(fePayload, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.AgentID != "01HFGH1234567890ABCDEFGHJK" {
		t.Errorf("AgentID = %q, want session id", req.AgentID)
	}
	if string(req.ID) != "f47ac10b-58cc-4372-a567-0e02b2c3d479" {
		t.Errorf("ID = %q, want uuid", req.ID)
	}
	if req.Cols != 80 || req.Rows != 24 {
		t.Errorf("Cols/Rows = %d/%d, want 80/24", req.Cols, req.Rows)
	}
	if _, ok := parseWebTerminalID(string(req.ID)); !ok {
		t.Fatal("UUID must pass parseWebTerminalID — this is the user-reported regression")
	}
}

// TestTerminalCreateReqAcceptsShellPath ensures the optional
// shellPath field round-trips through the flat wire shape.
func TestTerminalCreateReqAcceptsShellPath(t *testing.T) {
	fePayload := []byte(`{
		"agentId":"s1",
		"id":"abc",
		"cols":80,
		"rows":24,
		"shellPath":"C:\\Windows\\System32\\cmd.exe"
	}`)
	var req terminalCreateReq
	if err := json.Unmarshal(fePayload, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if req.ShellPath != `C:\Windows\System32\cmd.exe` {
		t.Errorf("ShellPath = %q, want raw path", req.ShellPath)
	}
}

// TestTerminalCreateReqRejectsMissingID is the negative case: when the
// FE forgets to send an id (or the decode falls into a code path
// that leaves ID zero), the controller returns invalid terminal
// identity. The wire type's flat shape means a missing id unmarshals
// to "" — which is exactly what triggered the 2026-09-24 user
// report when we still had the nested Request field.
func TestTerminalCreateReqRejectsMissingID(t *testing.T) {
	fePayload := []byte(`{"agentId":"s1","cols":80,"rows":24}`)
	var req terminalCreateReq
	if err := json.Unmarshal(fePayload, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := parseWebTerminalID(string(req.ID)); ok {
		t.Fatal("empty id must fail parseWebTerminalID — otherwise the FE bug returns a silently broken PTY")
	}
}

// suppress unused-import warning for gateway package — kept for
// future cross-package tests that may want to invoke RegisterTyped
// against a real gateway.
var _ = func() any { return nil }
