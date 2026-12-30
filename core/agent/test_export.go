package agent

// RegisterForTest inserts a into r's live-agent map under id, bypassing
// the Create/Resume factory machinery. Production callers only ever
// reach r.agents through Create/Resume/CreateWith/ResumeWith; this
// exists so external _test packages (e.g. terminal-controller's
// resolveCwd tests) can pin "agents.Get returns a live agent" without
// standing up a full AgentFactory.
func (r *AgentRegistry) RegisterForTest(id string, a Agent) {
	r.mu.Lock()
	r.agents[id] = a
	r.mu.Unlock()
}
