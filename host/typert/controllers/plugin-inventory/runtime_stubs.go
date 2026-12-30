package plugininventory

// dynamicCordisRunner run-surface stubs (dsh cordis-host-runner). dsh keeps
// process-local dynamic Cordis definitions created only by programmatic
// callers ("no model tool creates dynamic definitions") and runs their
// host halves in a node:vm realm; go-harness cannot execute TypeScript
// plugins, so its definition registry is always empty. These methods
// therefore answer exactly as dsh does for a plugin that does not exist.
// The browser only calls them after a `cordis/request-run` event or for a
// running plugin, neither of which this host ever produces.

import (
	"encoding/json"

	"gocordis/cordis"

	gateway "go-harness/host/typert/gateway"
)

type runHostHalfReq struct {
	AgentID               string  `json:"agentId"`
	PluginID              string  `json:"pluginId"`
	PackageID             string  `json:"packageId"`
	Mode                  string  `json:"mode"`
	RequestID             *string `json:"requestId"`
	ApproveFutureVersions bool    `json:"approveFutureVersions"`
}

type getClientCodeReq struct {
	AgentID     string `json:"agentId"`
	PluginID    string `json:"pluginId"`
	PluginRunID string `json:"pluginRunId"`
}

type resolveRequestRunReq struct {
	RequestID  string          `json:"requestId"`
	Resolution json.RawMessage `json:"resolution"`
}

type settleUserRunReq struct {
	AgentID    string          `json:"agentId"`
	PluginID   string          `json:"pluginId"`
	Resolution json.RawMessage `json:"resolution"`
}

type runFailureReportReq struct {
	AgentID     string          `json:"agentId"`
	PluginID    string          `json:"pluginId"`
	PluginRunID string          `json:"pluginRunId"`
	Failure     json.RawMessage `json:"failure"`
}

type invokeReq struct {
	PluginID    string          `json:"pluginId"`
	PluginRunID string          `json:"pluginRunId"`
	Method      string          `json:"method"`
	Args        json.RawMessage `json:"args"`
}

// missingPluginMessage is dsh missingPluginMessage, verbatim.
func missingPluginMessage(id string) string {
	return `no dynamic plugin "` + id + `" in this process — it may have been removed or lost on DSH restart`
}

func (c *Controller) registerRuntimeStubs() {
	g := c.gateway
	gateway.RegisterTyped[runHostHalfReq](g, "dynamicCordisRunner/runHostHalf", c.handleRunHostHalf)
	gateway.RegisterTyped[getClientCodeReq](g, "dynamicCordisRunner/getClientCode", c.handleGetClientCode)
	gateway.RegisterTyped[resolveRequestRunReq](g, "dynamicCordisRunner/resolveRequestRun", c.handleResolveRequestRun)
	gateway.RegisterTyped[settleUserRunReq](g, "dynamicCordisRunner/settleUserRun", c.handleSettleUserRun)
	gateway.RegisterTyped[runFailureReportReq](g, "dynamicCordisRunner/reportRenderFailure", c.handleRunFailureReport)
	gateway.RegisterTyped[runFailureReportReq](g, "dynamicCordisRunner/reportClientGuardFailure", c.handleRunFailureReport)
	gateway.RegisterTyped[invokeReq](g, "dynamicCordisRunner/invoke", c.handleInvoke)
}

// handleRunHostHalf: dsh resolvePlan finds no owned plugin → {ok:false, message}.
func (c *Controller) handleRunHostHalf(_ *cordis.Context, req runHostHalfReq) (any, *gateway.RpcError) {
	return map[string]any{"ok": false, "message": missingPluginMessage(req.PluginID)}, nil
}

// handleGetClientCode: dsh throws for a plugin it does not own.
func (c *Controller) handleGetClientCode(_ *cordis.Context, req getClientCodeReq) (any, *gateway.RpcError) {
	return nil, gateway.NewRpcError(gateway.CodeInternal, missingPluginMessage(req.PluginID))
}

// handleResolveRequestRun: no pending request → {accepted:false}.
func (c *Controller) handleResolveRequestRun(_ *cordis.Context, _ resolveRequestRunReq) (any, *gateway.RpcError) {
	return map[string]any{"accepted": false}, nil
}

// handleSettleUserRun: no owned plugin → plugin-missing.
func (c *Controller) handleSettleUserRun(_ *cordis.Context, req settleUserRunReq) (any, *gateway.RpcError) {
	return map[string]any{"ok": false, "reason": "plugin-missing", "message": missingPluginMessage(req.PluginID)}, nil
}

// handleRunFailureReport: a report for a run that is not active is ignored
// (dsh reportRenderFailure / reportClientGuardFailure return null).
func (c *Controller) handleRunFailureReport(_ *cordis.Context, _ runFailureReportReq) (any, *gateway.RpcError) {
	return nil, nil
}

// handleInvoke: no running plugin → plugin-not-running.
func (c *Controller) handleInvoke(_ *cordis.Context, req invokeReq) (any, *gateway.RpcError) {
	return map[string]any{
		"ok": false, "code": "plugin-not-running",
		"message": `dynamic plugin "` + req.PluginID + `" is not running`,
	}, nil
}
