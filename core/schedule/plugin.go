package schedule

import (
	"fmt"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/session"
	"go-harness/core/storage"
	"go-harness/core/tools"
)

// PluginName is the cordis plugin id.
const PluginName = "schedule"

func init() { loader.Register(PluginName, Plugin()) }

// Plugin mounts the Host schedule service: storage-backed tasks, the
// delivery runtime, the four model tools and the legacy-history warning.
// The browser Remote (`schedule/*`) and the `schedule/changed` wire
// bridge live in host/typert/controllers/schedule-controller.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   PluginName,
		Inject: []string{"agents", "sessions", "tools", "storage", "sessionPersistence"},
		Apply:  apply,
	}
}

func intConfig(cfg any, key string, def, min, max int) (int, error) {
	m, _ := cfg.(map[string]any)
	v, present := m[key]
	if !present || v == nil {
		return def, nil
	}
	n, ok := asInt(v)
	if !ok || int(n) < min || int(n) > max {
		return 0, fmt.Errorf("schedule: %s must be an integer from %d through %d", key, min, max)
	}
	return int(n), nil
}

func apply(ctx *cordis.Context, cfg any) error {
	days, err := intConfig(cfg, "deliveryHistoryDays", DefaultDeliveryHistoryDays, 1, 3650)
	if err != nil {
		return err
	}
	records, err := intConfig(cfg, "deliveryHistoryRecords", DefaultDeliveryHistoryRecords, 1, 10_000)
	if err != nil {
		return err
	}
	st, ok := cordis.GetAs[*storage.Store](ctx, "storage")
	if !ok {
		return fmt.Errorf("schedule: storage service missing")
	}
	toolRt, ok := cordis.GetAs[*tools.ToolRuntime](ctx, "tools")
	if !ok {
		return fmt.Errorf("schedule: tools runtime missing")
	}
	domain, err := st.Domain(StorageDomain)
	if err != nil {
		return fmt.Errorf("schedule: open storage: %w", err)
	}
	svc, err := newService(ctx, domain, RetentionBounds{Days: days, Records: records})
	if err != nil {
		return err
	}
	svc.runtime = newHostRuntime(svc)
	if _, err := ctx.Provide(ServiceName, svc, nil); err != nil {
		return err
	}
	if err := registerTools(ctx, toolRt, svc); err != nil {
		return err
	}
	// Historical schedule/change events stay readable but never populate
	// Host tasks: warn once per loaded Session carrying active legacy
	// reminders (dsh session/created listener; no implicit migration).
	if _, err := cordis.OnWithOptions(ctx, session.SessionCreated, cordis.ListenerOptions{Global: true},
		func(p session.CreatedPayload) {
			if p.Session == nil {
				return
			}
			active, err := FoldLegacyEvents(p.Session.Events())
			if err != nil {
				ctx.Logger().Warn(fmt.Sprintf("schedule: Session %q historical events could not be read (%s); the legacy reminder is ignored.", p.Session.ID(), err))
				return
			}
			if len(active) > 0 {
				ctx.Logger().Warn(fmt.Sprintf("schedule: Session %q contains legacy reminders; recreate active reminders with schedule_create.", p.Session.ID()))
			}
		}); err != nil {
		return err
	}
	if err := ctx.Effect(func() (func() error, error) {
		return func() error { svc.stop(); return nil }, nil
	}); err != nil {
		return err
	}
	svc.runtime.requestDrive()
	return nil
}
