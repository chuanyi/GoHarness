package subagent

import (
	"context"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/agent"
	"go-harness/core/sandbox-policy"
	"go-harness/core/session"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// stubAgent is a minimal Agent for seam tests.
type stubAgent struct {
	id   string
	actx *cordis.Context
	sess *session.Session
	opts agent.CreateAgentOptions
}

func (s *stubAgent) ID() string                                            { return s.id }
func (s *stubAgent) Ctx() *cordis.Context                                  { return s.actx }
func (s *stubAgent) Session() *session.Session                             { return s.sess }
func (s *stubAgent) Options() agent.CreateAgentOptions                     { return s.opts }
func (s *stubAgent) Selection() *agent.ModelSelectionRef                   { return nil }
func (s *stubAgent) Status() string                                        { return "idle" }
func (s *stubAgent) Send(llm.Message) error                                { return nil }
func (s *stubAgent) Followup(llm.Message) error                            { return nil }
func (s *stubAgent) Cancel() error                                         { return nil }
func (s *stubAgent) CancelWithCause(agent.AgentCancelCause) error          { return nil }
func (s *stubAgent) CancelKeepInbox() error                                { return nil }
func (s *stubAgent) CancelKeepInboxWithCause(agent.AgentCancelCause) error { return nil }
func (s *stubAgent) WhenIdle() <-chan struct{}                             { return nil }
func (s *stubAgent) RemoveInboxItem(string) bool                           { return false }
func (s *stubAgent) EditInboxItem(string, []llm.ContentBlock) bool         { return false }
func (s *stubAgent) RunMaintenance(func(context.Context) (bool, error)) (bool, error) {
	return false, nil
}

func newStubAgent(ctx *cordis.Context, id string) *stubAgent {
	store := session.NewStore(ctx)
	sess := store.Prepare(id, session.PrepareOptions{})
	return &stubAgent{id: id, actx: ctx, sess: sess}
}

// fakeProvider implements Provider with configurable capabilities.
type fakeProvider struct {
	name     string
	caps     Capabilities
	inherits bool
	run      *Run
	startErr error
}

func (p *fakeProvider) Name() string                { return p.name }
func (p *fakeProvider) Capabilities() Capabilities  { return p.caps }
func (p *fakeProvider) InheritsParentContext() bool { return p.inherits }
func (p *fakeProvider) Start(req *ResolvedStartRequest) (*Run, error) {
	if p.startErr != nil {
		return nil, p.startErr
	}
	return p.run, nil
}

func allCaps() Capabilities {
	return Capabilities{OutputSchema: true, DepthLimit: true, ToolFilter: true, Persona: true}
}

// TestSnapshotAndFoldDescriptor: snapshot → staged log → fold reproduces
// the data; an ancestor descriptor replayed by a seed is ignored.
func TestSnapshotAndFoldDescriptor(t *testing.T) {
	input := DescriptorData{
		Version:    SubagentDescriptorVersion,
		Mode:       DescriptorModeContinuable,
		Provider:   "spawn",
		Label:      "查资料",
		AgentModel: "deepseek-v4",
		ToolFilter: &ToolFilter{Deny: []string{"bash"}},
	}
	got, err := SnapshotDescriptor(input)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode != DescriptorModeContinuable || got.Label != "查资料" || got.ToolFilter == nil || len(got.ToolFilter.Deny) != 1 {
		t.Fatalf("snapshot lost fields: %+v", got)
	}

	ancestor := DescriptorData{Version: SubagentDescriptorVersion, Mode: DescriptorModeContinuable, Provider: "fork", Label: "祖先"}
	seed := SeedDescriptorTurn("child_1", nil, ancestor)
	own := SeedDescriptorTurn("child_1", seed, got)
	if len(own) != 2 {
		t.Fatalf("seed = %d events, want 2", len(own))
	}

	ctx := cordis.New()
	store := session.NewStore(ctx)
	// own = [祖先 descriptor, 子 descriptor]：前缀长度为 1（descriptor 是
	// 子自有事件，虽经创建 seed 进入）。
	sess := store.PrepareWithSeed("child_1", session.PrepareOptions{Seed: own}, 1)
	folded, ok, err := FoldDescriptor(sess.Events(), sess.Header().SeedLength)
	if err != nil || !ok {
		t.Fatalf("fold = %+v, %v, %v", folded, ok, err)
	}
	if folded.Provider != "spawn" || folded.Label != "查资料" || folded.AgentModel != "deepseek-v4" {
		t.Fatalf("fold served the ancestor descriptor: %+v", folded)
	}
}

// TestFoldDescriptorRejections: unknown field → error; wrong version →
// unclassified; non-object payload → error.
func TestFoldDescriptorRejections(t *testing.T) {
	stage := func(data losslessjson.Value) []session.Event {
		return []session.Event{{Type: "subagent/descriptor", Data: data}}
	}
	unknown := losslessjson.MustUnmarshal([]byte(`{"version":2,"mode":"one-shot","provider":"spawn","surprise":1}`))
	if _, _, err := FoldDescriptor(stage(unknown), 0); err == nil {
		t.Fatal("unknown field must reject")
	}
	oldVersion := losslessjson.MustUnmarshal([]byte(`{"version":1,"mode":"one-shot","provider":"spawn"}`))
	if _, ok, err := FoldDescriptor(stage(oldVersion), 0); ok || err != nil {
		t.Fatalf("old version must be unclassified: ok=%v err=%v", ok, err)
	}
	notRecord := losslessjson.MustUnmarshal([]byte(`"nope"`))
	if _, _, err := FoldDescriptor(stage(notRecord), 0); err == nil {
		t.Fatal("non-object payload must reject")
	}
}

// TestProviderRegistryLifecycle: duplicate registration fails loud; the
// disposer removes the provider and fires provider-removed.
func TestProviderRegistryLifecycle(t *testing.T) {
	ctx := cordis.New()
	r := NewRuntime(ctx)
	p := &fakeProvider{name: "spawn", caps: allCaps()}
	dispose, err := r.RegisterProvider(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RegisterProvider(&fakeProvider{name: "spawn"}); err == nil {
		t.Fatal("duplicate provider must fail loud")
	}
	removed := ""
	off, err := cordis.On(ctx, ProviderRemoved, func(name string) { removed = name })
	if err != nil {
		t.Fatal(err)
	}
	defer off()
	dispose()
	if removed != "spawn" {
		t.Fatalf("provider-removed = %q, want spawn", removed)
	}
	if _, ok := r.GetProvider("spawn"); ok {
		t.Fatal("provider still resolvable after removal")
	}
}

// TestStartCapabilityRejection: each requested capability the provider
// lacks rejects with UNSUPPORTED_CAPABILITY; an unknown provider name
// rejects with NO_PROVIDER.
func TestStartCapabilityRejection(t *testing.T) {
	ctx := cordis.New()
	r := NewRuntime(ctx)
	parent := newStubAgent(ctx, "parent_1")
	_, err := r.RegisterProvider(&fakeProvider{name: "bare", caps: Capabilities{}})
	if err != nil {
		t.Fatal(err)
	}
	maxDepth := 3
	schema := losslessjson.MustUnmarshal([]byte(`{"type":"object"}`))
	cases := []StartRequest{
		{OutputSchema: schema, MaxDepth: &maxDepth, ToolFilter: &ToolFilter{}, Persona: "x"},
		{OutputSchema: schema},
		{MaxDepth: &maxDepth},
		{ToolFilter: &ToolFilter{}},
		{Persona: "x"},
	}
	for i, req := range cases {
		req.Parent = parent
		req.Signal = context.Background()
		req.Prompt = []llm.ContentBlock{llm.NewTextBlock("hi")}
		if _, err := r.Start("bare", &req); err == nil {
			t.Fatalf("case %d: start succeeded without capabilities", i)
		}
	}
	if _, err := r.Start("missing", &StartRequest{Parent: parent, Prompt: []llm.ContentBlock{llm.NewTextBlock("hi")}}); err == nil {
		t.Fatal("unknown provider must fail with NO_PROVIDER")
	}
	// An unsupported schema rejects before any provider work.
	if _, err := r.RegisterProvider(&fakeProvider{name: "capable", caps: allCaps()}); err != nil {
		t.Fatal(err)
	}
	bad := StartRequest{
		Parent:       parent,
		Signal:       context.Background(),
		Prompt:       []llm.ContentBlock{llm.NewTextBlock("hi")},
		OutputSchema: losslessjson.MustUnmarshal([]byte(`{"type":"object","minimum":5}`)),
	}
	if _, err := r.Start("capable", &bad); err == nil {
		t.Fatal("unsupported schema must reject")
	}
}

// TestStartLifecycleEvents: a published run emits the scoped start edge
// and, after settlement, the paired end edge with stopReason and output.
func TestStartLifecycleEvents(t *testing.T) {
	ctx := cordis.New()
	r := NewRuntime(ctx)
	parent := newStubAgent(ctx, "parent_1")
	done := make(chan struct{})
	run := &Run{
		ID:         "child_1",
		LocalAgent: newStubAgent(ctx, "child_1"),
		Result: func() Result {
			<-done
			return Result{StopReason: StopReasonMaxTokens, Output: []llm.ContentBlock{llm.NewTextBlock("部分")}}
		},
		Done:    done,
		Dispose: func() error { return nil },
	}
	if _, err := r.RegisterProvider(&fakeProvider{name: "spawn", caps: allCaps(), run: run}); err != nil {
		t.Fatal(err)
	}
	var starts []RunInfo
	endCh := make(chan RunEndInfo, 1)
	off1, err := cordis.OnWithOptions(ctx, RunStart, cordis.ListenerOptions{Global: true}, func(i RunInfo) { starts = append(starts, i) })
	if err != nil {
		t.Fatal(err)
	}
	defer off1()
	off2, err := cordis.OnWithOptions(ctx, RunEnd, cordis.ListenerOptions{Global: true}, func(i RunEndInfo) { endCh <- i })
	if err != nil {
		t.Fatal(err)
	}
	defer off2()

	got, err := r.Start("spawn", &StartRequest{
		Parent: parent,
		Signal: context.Background(),
		Prompt: []llm.ContentBlock{llm.NewTextBlock("hi")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 1 || starts[0].ID != "child_1" || !starts[0].Local {
		t.Fatalf("start edge = %+v", starts)
	}
	select {
	case end := <-endCh:
		t.Fatalf("end edge fired before settlement: %+v", end)
	default:
	}
	close(done)
	select {
	case end := <-endCh:
		if end.StopReason != StopReasonMaxTokens || len(end.LastAssistantMessage) != 1 {
			t.Fatalf("end edge = %+v", end)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("end edge never fired")
	}
	_ = got
}

// TestDepthResolution: header is the monotone floor; the runtime option can
// deepen but never lower; the cap rejects exceeding children.
func TestDepthResolution(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	sess := store.Prepare("deep_1", session.PrepareOptions{DelegationDepth: 2})
	a := &stubAgent{id: "deep_1", actx: ctx, sess: sess, opts: agent.CreateAgentOptions{SubagentDepth: 1}}
	depth, err := DelegationDepthOf(a)
	if err != nil || depth != 2 {
		t.Fatalf("depth = %d, %v; want 2 (header floor)", depth, err)
	}
	a.opts.SubagentDepth = 3
	if depth, _ = DelegationDepthOf(a); depth != 3 {
		t.Fatalf("depth = %d, want 3 (runtime deepens)", depth)
	}
	childDepth, err := ResolveChildDepth(a, nil)
	if err != nil || childDepth != 4 {
		t.Fatalf("child depth = %d, %v; want 4", childDepth, err)
	}
	cap3 := 3
	if _, err := ResolveChildDepth(a, &cap3); err == nil {
		t.Fatal("child exceeding maxDepth must fail")
	}
	if err := AssertMaxDepth(&cap3); err != nil {
		t.Fatal(err)
	}
	neg := -1
	if err := AssertMaxDepth(&neg); err == nil {
		t.Fatal("negative maxDepth must fail")
	}
}

// TestCaptureAndAppendDelegatedPolicy: the parent's explicit sandbox
// override is captured and appended with source 'delegation'; the approval
// pin lands whenever the approval service is composed.
func TestCaptureAndAppendDelegatedPolicy(t *testing.T) {
	ctx := cordis.New()
	store := session.NewStore(ctx)
	store.Prepare("parent_1", session.PrepareOptions{})
	parent := &stubAgent{id: "parent_1", actx: ctx, sess: mustSession(t, store, "parent_1")}
	policy := sandboxpolicy.NewPolicy(ctx, store)
	if err := policy.SetMode("parent_1", sandboxpolicy.ModeReadOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("sandboxPolicy", policy, nil); err != nil {
		t.Fatal(err)
	}
	// 无 approval 服务：不 pin never。
	overrides := CaptureDelegatedPolicyOverrides(ctx, parent)
	if overrides.SandboxMode != sandboxpolicy.ModeReadOnly {
		t.Fatalf("sandbox override = %q", overrides.SandboxMode)
	}
	if overrides.ApprovalNever {
		t.Fatal("approval pin must not appear without the approval service")
	}
	// 挂上 approval 服务后 pin never。
	if _, err := ctx.Provide("approval", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	overrides = CaptureDelegatedPolicyOverrides(ctx, parent)
	if !overrides.ApprovalNever {
		t.Fatal("approval pin missing with the approval service")
	}

	child := store.Prepare("child_1", session.PrepareOptions{})
	AppendDelegatedPolicyOverrides(child, overrides)
	sawMode, sawPolicy := false, false
	for _, ev := range child.Events() {
		switch ev.Type {
		case "sandbox/mode":
			sawMode = true
		case "approval/policy":
			sawPolicy = true
		}
	}
	if !sawMode || !sawPolicy {
		t.Fatalf("delegation policy not appended: mode=%v policy=%v", sawMode, sawPolicy)
	}
	// 生效语义：ModeFor 折最新事件。
	if policy.ModeFor("child_1") != sandboxpolicy.ModeReadOnly {
		t.Fatal("child sandbox mode must fold the delegated override")
	}
}

func mustSession(t *testing.T, store *session.Store, id string) *session.Session {
	t.Helper()
	s, ok := store.Get(id)
	if !ok {
		t.Fatalf("session %q not prepared", id)
	}
	return s
}

// TestFinalAssistantOutput: the last non-empty assistant message wins; an
// empty usage-only message does not replace it; without any message the
// text-delta stream is the fallback.
func TestFinalAssistantOutput(t *testing.T) {
	msg := func(text string) session.Event {
		return session.Event{Type: "assistant/message", Data: losslessjson.MustUnmarshal([]byte(
			`{"message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"` + text + `"}],"source":{"kind":"model"}}}`))}
	}
	empty := session.Event{Type: "assistant/message", Data: losslessjson.MustUnmarshal([]byte(
		`{"message":{"id":"m2","role":"assistant","content":[],"source":{"kind":"model"}}}`))}
	delta := func(text string) session.Event {
		return session.Event{Type: "assistant/chunk", Data: losslessjson.MustUnmarshal([]byte(
			`{"chunk":{"type":"text-delta","text":"` + text + `"}}`))}
	}
	out := FinalAssistantOutput([]session.Event{msg("答案"), empty})
	if len(out) != 1 || out[0].Text != "答案" {
		t.Fatalf("empty message replaced output: %+v", out)
	}
	out = FinalAssistantOutput([]session.Event{delta("流式"), delta("文本")})
	if len(out) != 1 || out[0].Text != "流式文本" {
		t.Fatalf("text-delta fallback = %+v", out)
	}
	if out := FinalAssistantOutput(nil); out != nil {
		t.Fatalf("no output must fold to nil, got %+v", out)
	}
}
