package mcpclient

import (
	"cmp"
	"slices"
	"sync"

	"gocordis/cordis"
)

// ServerStatus is a credential-free view of a mounted MCP client.
type ServerStatus struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	State     string   `json:"state"`
	Tools     []string `json:"tools"`
	Scoped    bool     `json:"scoped,omitempty"`
}

type inventoryEntry struct {
	root      *cordis.Context
	transport string
	sup       *supervisor
}

var mountedInventory sync.Map

// Inventory reports live connection and tool registration state for one host.
// Connection parameters, headers, environment and error bodies stay private.
func Inventory(ctx *cordis.Context) []ServerStatus {
	out := []ServerStatus{}
	mountedInventory.Range(func(_, value any) bool {
		row := value.(inventoryEntry)
		if row.root != ctx.Root() || row.sup.disposed.Load() {
			return true
		}
		s := row.sup
		status := ServerStatus{Name: s.cfg.ServerName, Transport: row.transport, State: "connecting",
			Tools: []string{}, Scoped: s.cfg.VisibleTo != nil}
		if gen := s.current.Load(); gen != nil {
			select {
			case <-gen.transportDone:
				status.State = "disconnected"
			case <-gen.closeCh:
				status.State = "disconnected"
			default:
				if gen.initialized.Load() {
					status.State = "connected"
					gen.toolsMu.Lock()
					for name := range gen.toolsByName {
						status.Tools = append(status.Tools, name)
					}
					gen.toolsMu.Unlock()
					slices.Sort(status.Tools)
				}
			}
		} else if s.firstAttemptDone.Load() {
			status.State = "disconnected"
		}
		out = append(out, status)
		return true
	})
	slices.SortFunc(out, func(a, b ServerStatus) int { return cmp.Compare(a.Name, b.Name) })
	return out
}
