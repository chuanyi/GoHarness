package jobs

// AgentRef is the minimal agent reference the registry needs to
// associate a job with an owner (for cleanup-on-disposal and
// caller-scoped visibility). `core/agent.Agent` implements this
// naturally; tests can supply a fake without dragging in the
// agent package (which has its own Initialize ordering).
//
// dsh equivalent: the `caller?: Agent` parameter on every JobRegistry
// method.
type AgentRef interface {
	// ID is the durable session-scoped agent id (dsh SessionId branded).
	ID() string
}
