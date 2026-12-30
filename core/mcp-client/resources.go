package mcpclient

import (
	"context"
	"fmt"

	mcpresources "go-harness/core/mcp-resources"
	"go-harness/util/losslessjson"
)

// resourceProvider is one server's resource access over its live
// connection generation (dsh connection.ts `resources.request`): each call
// runs against the current generation with the per-call tool timeout and
// fails when the server is disconnected.
type resourceProvider struct {
	sup *supervisor
}

// RequestResource implements mcpresources.Provider.
func (p resourceProvider) RequestResource(ctx context.Context, req mcpresources.Request) (losslessjson.Value, error) {
	label := fmt.Sprintf("MCP server %q", p.sup.cfg.ServerName)
	gen := p.sup.current.Load()
	if gen == nil {
		return nil, fmt.Errorf("%s: server is disconnected", label)
	}
	var params map[string]any
	switch req.Method {
	case mcpresources.MethodList, mcpresources.MethodTemplatesList:
		if req.Cursor != "" {
			params = map[string]any{"cursor": req.Cursor}
		}
	case mcpresources.MethodRead:
		params = map[string]any{"uri": req.URI}
	default:
		return nil, fmt.Errorf("%s: unsupported resource method %q", label, req.Method)
	}
	callCtx, cancel := context.WithTimeout(ctx, p.sup.cfg.ToolTimeout)
	defer cancel()
	rpc := jsonrpcRequest{JSONRPC: "2.0", ID: p.sup.nextID.Add(1), Method: req.Method}
	if params != nil {
		rpc.Params = params
	}
	resp, err := gen.request(callCtx, rpc)
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %w", label, req.Method, err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("MCP error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	if len(resp.Result) == 0 {
		return map[string]any{}, nil
	}
	return losslessjson.Unmarshal(resp.Result)
}
