package fsobservationpolicy

import (
	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/fs"
)

// Plugin provides the fsobservationpolicy service and attaches three
// event listeners:
//
//   - fs/observed (emit) → record the observation in the per-actor
//     cache so the two waterfalls below can answer authoritatively;
//   - fs/write-intent (waterfall) → consult the cache and return an
//     FsWriteIntent (createIfAbsent / replaceIfVersion);
//   - fs/edit-intent (waterfall) → consult the cache and return an
//     FsVersion, or veto via FS_NOT_OBSERVED / FS_NOT_FOUND.
//
// The plugin must mount AFTER core/fs (so the events exist) and
// BEFORE the tool runtime begins dispatching writes (so the cache is
// warm by the time any write runs). cordis.yml places it between
// fs and the rest of the writing stack — see docs/migration.md
// for the exact order.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   LoaderName,
		Inject: []string{},
		Apply: func(ctx *cordis.Context, _ any) error {
			p := newPolicy()
			if _, err := ctx.Provide(ServiceName, p, nil); err != nil {
				return err
			}

			// fs/observed (emit) — record.
			if _, err := cordis.On(ctx, fs.Observed, func(payload fs.ObservedPayload) {
				p.remember(payload.Target, payload.Observation, payload.AgentID)
			}); err != nil {
				return err
			}

			// fs/write-intent (waterfall) — answer with the
			// observed-state cache. next() is the chain below
			// (none in go-harness today, but reserved for
			// downstream policy overlays such as a quarantine
			// plugin); the policy always returns its answer so
			// the executor's fallback is never reached.
			if _, err := cordis.OnWaterfall(ctx, fs.WriteIntent,
				func(payload fs.IntentPayload, next func() (*fs.FsWriteIntent, error)) (*fs.FsWriteIntent, error) {
					intent := p.PreWrite(payload.Target, payload.AgentID)
					return &intent, nil
				}); err != nil {
				return err
			}

			// fs/edit-intent (waterfall) — answer with the
			// observed version, or veto via FS_NOT_OBSERVED /
			// FS_NOT_FOUND. Vetoes propagate through the
			// waterfall error channel so the executor never
			// runs the body.
			if _, err := cordis.OnWaterfall(ctx, fs.EditIntent,
				func(payload fs.IntentPayload, next func() (*fs.FsVersion, error)) (*fs.FsVersion, error) {
					v, veto := p.PreEdit(payload.Target, payload.AgentID)
					if veto != nil {
						return nil, veto
					}
					return v, nil
				}); err != nil {
				return err
			}

			return nil
		},
	}
}

func init() { loader.Register(LoaderName, Plugin()) }
