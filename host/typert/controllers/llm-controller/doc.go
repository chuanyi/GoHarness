// Package llmcontroller wires the LLM catalog and selection methods onto
// the typertgateway. Read model = adapter-driven (provider/model catalog,
// consulting style) with a hardcoded fallback when the llm service is
// absent.
//
// Aligns with dsh @deepseek-ai/dsh-llm-models (and the selectModel
// counterpart) — these are the wire-layer twins of the host-plane
// dsh-llm and dsh-agent-default-model services.
//
// Methods (unary):
//
//	llm.models                            — list every model from every
//	                                        registered adapter.
//	llm.providers                         — list providers with metadata.
//	llm.discoverModels                    — privileged, on-demand catalog
//	                                        refresh (pi-ai mounts).
//	llm.selectModel                       — set the default for new agents.
//	session.models                        — same list scoped to a session
//	                                        (current + routable groups).
//	session.selectModel                   — pick one model for the session.
//
// P0-1 scope:
//   - relocate host/apiproxy/llm.go into this package.
//
// Inject: typertGateway, typertRegistry, llm, agents.
package llmcontroller

// ServiceName is the canonical cordis service name.
const ServiceName = "llmController"
