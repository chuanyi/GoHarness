package sessioncontroller

import (
	"testing"

	"gocordis/cordis"

	agentpresets "go-harness/core/agent-presets"
	"go-harness/core/credentials"
	"go-harness/core/session"
	gateway "go-harness/host/typert/gateway"
)

// fakeCreds reports one configured reference.
type fakeCreds struct {
	credentials.Provider
	configured map[credentials.Ref]bool
}

func (f fakeCreds) Describe(ref credentials.Ref) credentials.Info {
	return credentials.Info{Configured: f.configured[ref]}
}

func TestSessionProjections_LiveUnknownAndEmptyID(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	sc := &Controller{sessions: store}
	sess := store.Prepare("p1", session.PrepareOptions{})

	v, rpcErr := sc.handleSessionProjections(nil, sessionProjectionsReq{SessionID: sess.ID()})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	m, _ := v.(map[string]any)
	if m["asOfSeq"] != int64(-1) || m["values"] == nil {
		t.Fatalf("projections = %v, want {asOfSeq: -1, values}", v)
	}
	// dsh returns null (not undefined) for an unknown session.
	if v, rpcErr := sc.handleSessionProjections(nil, sessionProjectionsReq{SessionID: "nope"}); v != nil || rpcErr != nil {
		t.Fatalf("unknown session = %v, %+v; want nil value", v, rpcErr)
	}
	if _, rpcErr := sc.handleSessionProjections(nil, sessionProjectionsReq{}); rpcErr == nil || rpcErr.Code != gateway.CodeBadRequest {
		t.Fatalf("empty id err = %+v", rpcErr)
	}
}

func TestWorkspacePathApplications_WebHasNone(t *testing.T) {
	sc := &Controller{}
	v, rpcErr := sc.handleWorkspacePathApplications(nil, workspacePathApplicationsReq{Path: "C:/x.txt"})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if list, ok := v.([]any); !ok || len(list) != 0 {
		t.Fatalf("applications = %#v, want []", v)
	}
	if _, rpcErr := sc.handleWorkspacePathApplications(nil, workspacePathApplicationsReq{}); rpcErr == nil {
		t.Fatal("empty path accepted")
	}
}

func TestInitializeDefaultModel(t *testing.T) {
	withKey := &Controller{credentials: fakeCreds{configured: map[credentials.Ref]bool{"DEEPSEEK_API_KEY": true}}}
	if v, rpcErr := withKey.handleInitializeDefaultModel(nil, initializeDefaultModelReq{}); rpcErr != nil || v != gateway.OmitValue {
		t.Fatalf("with API key = %v, %+v; want no value", v, rpcErr)
	}
	without := &Controller{credentials: fakeCreds{}}
	if _, rpcErr := without.handleInitializeDefaultModel(nil, initializeDefaultModelReq{}); rpcErr == nil || rpcErr.Code != "session/provider-models-unavailable" {
		t.Fatalf("without API key err = %+v", rpcErr)
	}
}

func TestAgentPresetsSelect(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	presets := agentpresets.NewServiceForTest(ctx, agentpresets.Config{Default: "standard"},
		[]agentpresets.AgentPreset{{ID: "standard", Trust: agentpresets.TrustSystem}, {ID: "reviewer", Trust: agentpresets.TrustSystem}})
	sc := &Controller{sessions: store, agentPresets: presets}
	sess := store.Prepare("sel", session.PrepareOptions{})

	v, rpcErr := sc.handleAgentPresetsSelect(nil, agentPresetsSelectReq{AgentID: "sel", AgentPreset: "standard"})
	if rpcErr != nil || v != "standard" {
		t.Fatalf("select current preset = %v, %+v", v, rpcErr)
	}
	evs := sess.Events()
	if last := evs[len(evs)-1]; last.Type != "agent-preset/selected" {
		t.Fatalf("last event = %s, want agent-preset/selected", last.Type)
	}
	if _, rpcErr := sc.handleAgentPresetsSelect(nil, agentPresetsSelectReq{AgentID: "sel", AgentPreset: "ghost"}); rpcErr == nil || rpcErr.Code != "agent-preset/not-found" {
		t.Fatalf("unknown preset err = %+v", rpcErr)
	}
	if _, rpcErr := sc.handleAgentPresetsSelect(nil, agentPresetsSelectReq{AgentID: "sel", AgentPreset: "reviewer"}); rpcErr == nil || rpcErr.Code != gateway.CodeInternal {
		t.Fatalf("switch preset err = %+v", rpcErr)
	}
	sess.Append("turn/start", map[string]any{"turn": 1})
	if _, rpcErr := sc.handleAgentPresetsSelect(nil, agentPresetsSelectReq{AgentID: "sel", AgentPreset: "standard"}); rpcErr == nil || rpcErr.Code != "agent-preset/locked" {
		t.Fatalf("started session err = %+v", rpcErr)
	}
}
