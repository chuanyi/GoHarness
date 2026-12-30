package cordis

import "errors"

// UpdateRequest is the payload of the InternalUpdate waterfall event: a
// fiber configuration change in flight.
type UpdateRequest struct {
	// Fiber is the fiber whose config is changing.
	Fiber *Fiber
	// Config is the candidate config; listeners may transform it before
	// the fallback applies it.
	Config any
	// NoSave tells config persistence (the loader) to skip the write-back.
	NoSave bool
}

// InternalUpdate wraps every fiber config change (the upstream
// internal/update waterfall, dsh hardening patch #6-5: the update's result
// is the waterfall result). Listeners may transform req.Config or veto the
// update by returning an error without calling next; the fallback validates
// the config, applies it and restarts the fiber.
var InternalUpdate = NewWaterfallEvent[*UpdateRequest, struct{}]("internal/update")

// Update changes the fiber's config and restarts it with the new config
// (the upstream fiber.update contract): the old effects are torn down and
// Apply runs again — or stays PENDING when dependencies are missing. The
// fiber keeps its identity. An invalid config (rejected by the plugin's
// Validate hook, or vetoed by an internal/update listener) is not applied
// and the fiber keeps running with its previous config.
func (f *Fiber) Update(config any) error {
	t := f.tree
	t.sched.Lock()
	defer t.sched.Unlock()
	if f.disposed {
		return ErrInactive
	}
	req := &UpdateRequest{Fiber: f, Config: config}
	_, err := Waterfall(f.ctx, InternalUpdate, req, func() (struct{}, error) {
		if err := f.validate(req.Config); err != nil {
			return struct{}{}, err
		}
		f.config = req.Config
		f.smu.Lock()
		f.err = nil // a failed plugin gets another chance with the new config
		f.smu.Unlock()
		f.setEpoch(epochInactive) // force unload...
		f.refresh()               // ...then reload with the new config
		return struct{}{}, nil
	})
	return err
}

// validate runs the plugin's config validation hook, if any.
func (f *Fiber) validate(config any) error {
	if f.plugin.Validate == nil {
		return nil
	}
	if err := f.plugin.Validate(config); err != nil {
		return fmtInvalidConfig(err)
	}
	return nil
}

// InvalidConfigError marks a config rejected by the plugin's Validate hook.
type InvalidConfigError struct{ err error }

func (e *InvalidConfigError) Error() string { return "invalid config: " + e.err.Error() }
func (e *InvalidConfigError) Unwrap() error { return e.err }

func fmtInvalidConfig(err error) error {
	if err == nil {
		return nil
	}
	var ice *InvalidConfigError
	if errors.As(err, &ice) {
		return err
	}
	return &InvalidConfigError{err: err}
}
