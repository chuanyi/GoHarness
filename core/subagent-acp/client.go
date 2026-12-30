package subagentacp

import (
	"context"
	"errors"
	"sync"

	acp "github.com/coder/acp-go-sdk"
)

// acpClient is the package-internal implementation of acp.Client that
// wires ACP notifications/requests into go-harness state. It is the only
// piece in this package that needs to import the SDK; the rest of run.go
// speaks subagent / llm types.
//
// Field-set rationale (dsh parity, subagent-acp/run.ts):
//   - fold:   collects agent_message_chunk text. Other updates (thoughts,
//     tool calls, plans) are consumed but never surface.
//   - policy: the configured auto-answer policy for request_permission.
//   - mu+latest: serialize permission reads so the termination diagnostic
//     sees a single coherent value.
type acpClient struct {
	fold   *assistantFold
	policy PermissionPolicy

	mu     sync.Mutex
	latest *permissionDecision
}

// newAcpClient builds a fresh client with the supplied fold + policy.
// Tests and the integration code in run.go both go through here so the
// field initialisation stays in one place.
func newAcpClient(fold *assistantFold, policy PermissionPolicy) *acpClient {
	return &acpClient{fold: fold, policy: policy}
}

// SessionUpdate is the SDK's notification dispatch for streamed session
// updates. dsh parity: only AgentMessageChunk text is collected; every
// other variant is consumed but dropped (subagent-acp returns only its
// final answer, not intermediate tool calls or plans).
func (c *acpClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	u := n.Update
	if u.AgentMessageChunk != nil {
		if blk := u.AgentMessageChunk.Content.Text; blk != nil {
			c.fold.pushText(blk.Text)
		}
	}
	return nil
}

// RequestPermission auto-answers the child's permission request per the
// configured policy. dsh parity: 'allow' picks the first allow_* option
// (never an option whose kind is something else); 'reject' (or 'allow'
// with no allow_* option available) answers Canceled. The latest decision
// is recorded for the termination diagnostic.
//
// ACP SDK v0.13.5 surfaces the option kind via acp.PermissionOptionKind
// (typed string). Unknown kinds fall through to the reject branch.
func (c *acpClient) RequestPermission(_ context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var rawKind acp.ToolKind
	if p.ToolCall.Kind != nil {
		rawKind = *p.ToolCall.Kind
	}
	kind := permissionRequestKind(rawKind)

	if c.policy == PolicyAllow {
		for _, opt := range p.Options {
			if opt.Kind == acp.PermissionOptionKindAllowOnce ||
				opt.Kind == acp.PermissionOptionKindAllowAlways {
				c.latest = &permissionDecision{Policy: string(PolicyAllow), Kind: kind, Decision: "allowed"}
				return acp.RequestPermissionResponse{
					Outcome: acp.RequestPermissionOutcome{
						Selected: &acp.RequestPermissionOutcomeSelected{OptionId: opt.OptionId},
					},
				}, nil
			}
		}
	}

	c.latest = &permissionDecision{Policy: string(c.policy), Kind: kind, Decision: "denied"}
	return acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Cancelled: &acp.RequestPermissionOutcomeCancelled{}, //nolint:misspell
		},
	}, nil
}

// lastPermission returns the most recently recorded permission decision
// for use in the termination diagnostic. dsh parity: the diagnostic reads
// the latest decision at settlement time; concurrent updates don't
// matter because settlement runs after the child connection has closed.
func (c *acpClient) lastPermission() *permissionDecision {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.latest
}

// acpClosedToolKinds is the closed ACP ToolKind vocabulary (v0.13.5) the
// dsh run.ts:112-115 keeps verbatim. Anything outside it is reported as
// "unknown" — the diagnostic must never echo unknown values verbatim.
var acpClosedToolKinds = map[acp.ToolKind]struct{}{
	acp.ToolKindRead:       {},
	acp.ToolKindEdit:       {},
	acp.ToolKindDelete:     {},
	acp.ToolKindMove:       {},
	acp.ToolKindSearch:     {},
	acp.ToolKindExecute:    {},
	acp.ToolKindThink:      {},
	acp.ToolKindFetch:      {},
	acp.ToolKindSwitchMode: {},
	acp.ToolKindOther:      {},
}

// permissionRequestKind normalises an unknown / future ACP ToolKind to the
// closed vocabulary. dsh parity: never echo the raw value.
func permissionRequestKind(kind acp.ToolKind) string {
	if kind == "" {
		return "unknown"
	}
	if _, ok := acpClosedToolKinds[kind]; ok {
		return string(kind)
	}
	return "unknown"
}

// ---- fs / terminal stubs ----
//
// go-harness does NOT expose the ACP file-system or terminal capabilities
// (the in-process provider has its own tool surface). Every fs/terminal
// request from a remote ACP agent therefore fails loud — same shape as
// the SDK's example_client_test.go minimal stubs but with a recognizable
// error so a misconfigured deployment surfaces immediately.

func (c *acpClient) ReadTextFile(_ context.Context, _ acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, errors.New("subagent-acp: fs.read_text_file is not supported by go-harness")
}

func (c *acpClient) WriteTextFile(_ context.Context, _ acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, errors.New("subagent-acp: fs.write_text_file is not supported by go-harness")
}

func (c *acpClient) CreateTerminal(_ context.Context, _ acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, errors.New("subagent-acp: terminal/create is not supported by go-harness")
}

func (c *acpClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, errors.New("subagent-acp: terminal/kill is not supported by go-harness")
}

func (c *acpClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, errors.New("subagent-acp: terminal/release is not supported by go-harness")
}

func (c *acpClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, errors.New("subagent-acp: terminal/output is not supported by go-harness")
}

func (c *acpClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, errors.New("subagent-acp: terminal/wait_for_exit is not supported by go-harness")
}
