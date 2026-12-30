package jobs

import (
	"gocordis/cordis"
	"gocordis/loader"
)

// ServiceName is the cordis service key (dsh `ctx.jobs`).
const ServiceName = "jobs"

// LoaderName is the cordis.yml entry / loader.Register key.
// dsh has no equivalent — the abstract seam ships no plugin row.
// The Go port adds one so cordis.yml can keep the loader's name
// validation symmetric across all packages.
const LoaderName = "jobs"

// abstractMarker is the type this package provides when no concrete
// implementation is mounted. It satisfies JobRegistry but every
// method returns ErrNotImplemented. Concrete implementations
// (core/jobs-local) replace it via `cordis.Provide("jobs", reg, nil)`
// later in the loader order.
//
// The placeholder is intentionally NOT nil so a `cordis.GetAs` lookup
// returns the typed value rather than failing; consumers see a clear
// "no registry" error rather than a panic.
type abstractMarker struct{}

// Plugin returns a no-op cordis plugin whose sole job is to reserve
// the `jobs` service key. The concrete implementation is installed
// by `core/jobs-local` (which calls `Provide("jobs", ...)` and
// shadows this stub). When jobs-local is not mounted, the placeholder
// remains and every JobRegistry method returns ErrNotImplemented.
//
// No Inject list: the placeholder has no dependencies. The concrete
// jobs-local plugin requires `agents` (declared on its own plugin).
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:  LoaderName,
		Apply: apply,
	}
}

func apply(ctx *cordis.Context, _ any) error {
	if _, err := ctx.Provide(ServiceName, &abstractMarker{}, nil); err != nil {
		return err
	}
	return nil
}

func init() { loader.Register(LoaderName, Plugin()) }

// Compile-time assertion: abstractMarker must satisfy JobRegistry.
// (The marker is a zero-cost placeholder; it returns
// ErrNotImplemented for every method, so callers should treat its
// presence as "no implementation mounted".)
var _ JobRegistry = (*abstractMarker)(nil)

// abstractMarker method stubs: every JobRegistry method returns
// ErrNotImplemented. These satisfy the interface declaration above.
func (*abstractMarker) Start(JobStart) (JobID, error) {
	return "", ErrNotImplemented
}
func (*abstractMarker) List(AgentRef) []JobSnapshot { return nil }
func (*abstractMarker) Get(JobID, AgentRef) (JobSnapshot, error) {
	return JobSnapshot{}, ErrNotImplemented
}
func (*abstractMarker) Read(JobID, AgentRef) (JobRead, error) {
	return JobRead{}, ErrNotImplemented
}
func (*abstractMarker) ReadAt(JobID, int64, AgentRef) (JobOutputRead, error) {
	return JobOutputRead{}, ErrNotImplemented
}
func (*abstractMarker) Remove(JobID, AgentRef) error { return ErrNotImplemented }
func (*abstractMarker) Kill(JobID, AgentRef, string) (string, error) {
	return "", ErrNotImplemented
}
func (*abstractMarker) Wait(JobID, *WaitOption, AgentRef) (JobSnapshot, error) {
	return JobSnapshot{}, ErrNotImplemented
}
func (*abstractMarker) OnJobDone(JobDoneListener) func()         { return func() {} }
func (*abstractMarker) OnJobsChanged(JobsChangedListener) func() { return func() {} }
func (*abstractMarker) OnJobOutput(JobOutputListener) func()     { return func() {} }
func (*abstractMarker) AttachController(string) func()           { return func() {} }
