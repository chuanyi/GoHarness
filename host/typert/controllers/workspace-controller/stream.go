package workspacecontroller

// workspace/follow stream-mode Remote handler.
// Was in host/apiproxy/gateway_hub.go (serveWorkspaceFollow).

import (
	"encoding/json"

	gateway "go-harness/host/typert/gateway"
)

// registerStream installs the workspace/follow handler.
func (c *Controller) registerStream() {
	c.gateway.RegisterStream("workspace/follow", c.serveFollow)
}

// serveFollow pushes baseline + forwards workspace increment frames.
func (c *Controller) serveFollow(_ json.RawMessage, abort <-chan struct{}, write func(any) error) {
	c.mu.Lock()
	c.loadWorkspaces()
	archived := append([]string{}, c.wsState.Archived...)
	pinned := append([]string{}, c.pinned()...)
	baselineItems := c.workspaceBaselineItems()
	c.mu.Unlock()

	baseline := map[string]interface{}{
		"items":              baselineItems,
		"archivedSessionIds": archived,
		"pinnedSessionIds":   pinned,
	}
	_ = write(map[string]interface{}{"type": "baseline", "value": baseline})

	ch, unsub := gateway.HostFrameSubscribe()
	defer unsub()
	for {
		select {
		case raw, ok := <-ch:
			if !ok {
				return
			}
			var frame map[string]interface{}
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			inc := translateWorkspaceIncrement(frame)
			if inc == nil {
				continue
			}
			_ = write(inc)
		case <-abort:
			return
		}
	}
}

// translateWorkspaceIncrement converts legacy host/workspace-* frames into
// dsh workspace-controller increment frames (upsert / remove / order /
// archived).
func translateWorkspaceIncrement(frame map[string]interface{}) map[string]interface{} {
	t, _ := frame["type"].(string)
	switch t {
	case "host/workspace-changed":
		ws, _ := frame["workspace"].(map[string]interface{})
		if ws == nil {
			return nil
		}
		return map[string]interface{}{"type": "upsert", "workspace": ws}
	case "host/workspace-removed":
		id, _ := frame["workspaceId"].(string)
		return map[string]interface{}{"type": "remove", "workspaceId": id}
	case "host/workspace-order-changed":
		ids, _ := frame["workspaceIds"].([]interface{})
		strs := make([]string, 0, len(ids))
		for _, v := range ids {
			if s, ok := v.(string); ok {
				strs = append(strs, s)
			}
		}
		return map[string]interface{}{"type": "order", "workspaceIds": strs}
	case "host/archived-sessions-changed":
		ids, _ := frame["archivedSessionIds"].([]interface{})
		strs := make([]string, 0, len(ids))
		for _, v := range ids {
			if s, ok := v.(string); ok {
				strs = append(strs, s)
			}
		}
		return map[string]interface{}{"type": "archived", "archivedSessionIds": strs}
	case "host/pinned-sessions-changed":
		ids, _ := frame["pinnedSessionIds"].([]interface{})
		strs := make([]string, 0, len(ids))
		for _, v := range ids {
			if s, ok := v.(string); ok {
				strs = append(strs, s)
			}
		}
		return map[string]interface{}{"type": "pinned", "pinnedSessionIds": strs}
	}
	return nil
}
