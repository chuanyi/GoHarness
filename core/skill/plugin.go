// Package skill is the Go port of @deepseek-ai/dsh-skill: the
// discovery-and-load seam for agent skills. Hosts provide one or more
// providers (e.g. skill-filesystem) that contribute a catalog of
// SkillSummaries; the registry dedupes by name and exposes the winning
// summaries + bodies to consumers (UI lists, model tools, command
// registries).
//
// Design notes (vs dsh):
//   - Host discovery includes startup project roots. Session consumers
//     start with Shared and overlay their own project providers.
//   - No frontmatter parser: providers feed plain SkillSummary +
//     SkillDefinition values. skill-filesystem derives the summary
//     from the file name + the first paragraph of the body.
//   - Rank wins, with later registration breaking ties.
//
// Lifecycle events:
//   - ChangeEvent fires every time the merged catalog is rebuilt (i.e.
//     once per Register call). It carries no payload — listeners that
//     need the new snapshot call Snapshot() to fetch the per-provider
//     view, or List()/Get() to fetch the merged view. Watcher
//     implementations should debounce BEFORE calling Register so the
//     firehose is not flooded.
package skill

import (
	"errors"
	"maps"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"
)

// PluginName is the cordis plugin name (dsh: 'skill').
const PluginName = "skill"

// ServiceName is the cordis service key (dsh ctx.skills).
const ServiceName = "skills"

// KindSkill is the wire kind discriminator.
const KindSkill = "skill"

// ChangeEvent is the cordis emit `skills/change` (dsh parity). It
// fires once per Register() call after the merged byName map is
// updated. Consumers (e.g. tool-skill) subscribe via
// `cordis.On(ctx, skill.ChangeEvent, …)`.
var ChangeEvent = cordis.NewEmitEvent[struct{}]("skills/change")

// InvocationPolicy mirrors dsh SkillInvocationPolicy.
type InvocationPolicy struct {
	ModelInvocable bool `json:"modelInvocable"`
	UserInvocable  bool `json:"userInvocable"`
}

// Summary is the discovery shape (dsh SkillSummary).
type Summary struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Invocation  InvocationPolicy `json:"invocation"`
	Source      string           `json:"source"`
	Provider    string           `json:"provider"`
	// Path is the absolute filesystem path to the SKILL.md file when
	// the provider has filesystem access (dsh SkillSummary.path, added
	// in v0.1.6-alpha.2; packages/api/session-controller/src/types.ts:226
	// + skill-catalog.ts:81). Omitted from JSON when empty so wire
	// shape stays clean for in-memory providers (test stubs,
	// non-filesystem catalog plugins).
	Path string `json:"path,omitempty"`
}

// Definition is the full shape with body (dsh SkillDefinition).
type Definition struct {
	Summary
	Content string `json:"content"`
	// ResourceBase is the absolute filesystem path to the directory
	// that contains the skill's auxiliary files (scripts, configs,
	// references). dsh tool-skill's execute returns this so the model
	// can read / fetch the supporting resources. The value is
	// the parent directory for single-file skills (foo.md) and the
	// skill folder itself for folder-style skills (foo/SKILL.md).
	ResourceBase string `json:"resourceBase,omitempty"`
}

// Provider contributes one catalog of skills (dsh SkillProvider).
type Provider interface {
	// ProviderName identifies this provider in discovery metadata.
	ProviderName() string
	// Rank controls winner selection when multiple providers expose
	// the same skill name. Higher rank wins (dsh parity). The default
	// (LocalProvider rank 0, the registry's own default) is the
	// lowest — every other rank beats it. Within equal rank, the
	// most-recently-registered provider wins (LIFO).
	Rank() int
	// List enumerates every skill the provider contributes. Called
	// once at registration; subsequent edits land via reload hooks
	// (P2 watcher work).
	List() []Definition
}

// CatalogSnapshot is the per-provider discovery view (dsh
// SkillCatalogSnapshot shape, packages/skill/skill/src/index.ts:483).
// Use it when a consumer needs to know which provider supplied each
// skill (e.g. the front-end's provider-pill badge); for the merged
// winning set prefer List().
type CatalogSnapshot struct {
	Providers  map[string][]Summary `json:"providers"`
	TotalCount int                  `json:"totalCount"`
}

// ErrUnknown is returned by Get when the name does not resolve.
var ErrUnknown = errors.New("skill: unknown")

// Registry is the ctx service.
type Registry struct {
	mu        sync.Mutex
	providers []Provider
	byName    Catalog
	shared    Catalog

	// Emit bookkeeping: ctx is set by BindContext; rebuildLocked
	// schedules a synchronous skills/change fire after merging. We do
	// not debounce here — the registry is on the hot path of plugin
	// Apply, and watcher code that wants debounce should coalesce
	// before calling Register.
	emitMu  sync.Mutex
	emitCtx *cordis.Context
}

// NewRegistry builds an empty registry.
func NewRegistry() *Registry {
	return &Registry{byName: Catalog{}, shared: Catalog{}}
}

// BindContext wires the host cordis context so subsequent Register
// calls can emit skills/change. Called by the skill plugin's Apply;
// safe to call exactly once.
func (r *Registry) BindContext(ctx *cordis.Context) {
	r.emitMu.Lock()
	r.emitCtx = ctx
	r.emitMu.Unlock()
}

// Register adds a provider's catalog. Provider-listener pair: each
// register rebuilds the merged byName map (last-provider-wins on
// duplicate names) and fires skills/change.
func (r *Registry) Register(p Provider) {
	r.mu.Lock()
	r.providers = append(r.providers, p)
	r.rebuildLocked()
	r.mu.Unlock()
	r.fireChange()
}

// rebuildLocked merges every provider's catalog. Winner selection
// honors Provider.Rank: a strictly higher-rank entry always wins; at
// equal rank, the LATER-registered provider wins. Reverse iteration
// (latest registered first) makes "first write at this rank" the LIFO
// winner; the rank check then lets an earlier-registered, strictly
// higher-rank provider overwrite a later-registered, lower-rank one.
//
// The merged map tracks the winning entry's rank alongside the
// Definition so the rank comparison does not depend on the
// Definition.Provider field (which consumers may not always set).
func (r *Registry) rebuildLocked() {
	r.byName, r.shared = Catalog{}, Catalog{}
	ranks, sharedRanks := map[string]int{}, map[string]int{}
	merge := func(dst Catalog, ranks map[string]int, def Definition, rank int) {
		if old, ok := ranks[def.Name]; !ok || rank > old {
			dst[def.Name], ranks[def.Name] = def, rank
		}
	}
	for i := len(r.providers) - 1; i >= 0; i-- {
		p := r.providers[i]
		rank := p.Rank()
		project := IsProjectProvider(p.ProviderName())
		for _, def := range p.List() {
			merge(r.byName, ranks, def, rank)
			// Filter before deduplication: a startup project can shadow a user skill.
			if !project && !IsProjectProvider(def.Provider) {
				merge(r.shared, sharedRanks, def, rank)
			}
		}
	}
}

// IsProjectProvider identifies the two roots relative to a project cwd.
func IsProjectProvider(name string) bool { return name == "project-dsh" || name == "project-agents" }

// Catalog holds one winning definition per name.
type Catalog map[string]Definition

// Shared returns a private copy of the non-project winners from the last reload.
func (r *Registry) Shared() Catalog {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.shared)
}

// fireChange emits skills/change if the registry has been bound to a
// cordis context. No-op when BindContext was not called (test fixtures
// that mount the registry directly without a host ctx).
func (r *Registry) fireChange() {
	r.emitMu.Lock()
	ctx := r.emitCtx
	r.emitMu.Unlock()
	if ctx == nil {
		return
	}
	cordis.Emit(ctx, ChangeEvent, struct{}{})
}

// Reload re-reads every provider's catalog and fires skills/change.
// The provider set is unchanged; both winning maps are
// rebuilt (so a freshly added or removed file in any registered root
// becomes visible to consumers). Watcher implementations call Reload
// from their debounced flush so a burst of fs events lands as one
// skills/change (S2-5) instead of N.
func (r *Registry) Reload() {
	r.mu.Lock()
	r.rebuildLocked()
	r.mu.Unlock()
	r.fireChange()
}

// List returns every winning summary sorted by name.
func (r *Registry) List() []Summary {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byName.List()
}

// List returns summaries in name order.
func (c Catalog) List() []Summary {
	out := make([]Summary, 0, len(c))
	for _, def := range c {
		out = append(out, def.Summary)
	}
	// in-place sort by name
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].Name > out[j].Name; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// Snapshot returns the per-provider view of the catalog (dsh
// SkillCatalogSnapshot). Provider keys are taken from each Provider's
// ProviderName(); the merged set is the same as List() in flat order.
func (r *Registry) Snapshot() CatalogSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	providers := map[string][]Summary{}
	total := 0
	for _, p := range r.providers {
		rows := make([]Summary, 0, len(p.List()))
		for _, def := range p.List() {
			rows = append(rows, def.Summary)
		}
		// per-provider alphabetical
		for i := 1; i < len(rows); i++ {
			for j := i; j > 0 && rows[j-1].Name > rows[j].Name; j-- {
				rows[j-1], rows[j] = rows[j], rows[j-1]
			}
		}
		providers[p.ProviderName()] = rows
		total += len(rows)
	}
	return CatalogSnapshot{Providers: providers, TotalCount: total}
}

// Get returns the full Definition for one name, or ErrUnknown.
func (r *Registry) Get(name string) (Definition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byName.Get(name)
}

// Get looks up a winner without falling back to the host registry.
func (c Catalog) Get(name string) (Definition, error) {
	def, ok := c[name]
	if !ok {
		return Definition{}, ErrUnknown
	}
	return def, nil
}

func init() { loader.Register(PluginName, Plugin()) }

// Plugin returns the cordis plugin factory.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: PluginName,
		Apply: func(ctx *cordis.Context, _ any) error {
			reg := NewRegistry()
			reg.BindContext(ctx)
			_, err := ctx.Provide(ServiceName, reg, nil)
			return err
		},
	}
}
