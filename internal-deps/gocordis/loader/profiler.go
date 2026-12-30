// Package loader — mount-time memory profiler (gocordis/loader).
//
// The profiler wraps each Plugin.Apply with a runtime.ReadMemStats pair
// so a host can attribute boot-time heap growth to specific plugin
// entries. Output is exposed via host.bootProfile (sorted by
// deltaHeapAlloc descending) so an operator can answer "which plugin
// cost the most memory at startup?" without manual `go tool pprof`
// comparison.
//
// Activation contract:
//
//   - Profiler.Set(recorder) installs a recorder (typically DefaultRecorder).
//   - Set(nil) disables profiling (no-op in mountPlugin).
//   - The recorder is called from inside the loader's mount path, so the
//     Record call must NOT block or allocate heavily (see DefaultRecorder
//     for the lightweight contract).
//
// Cost: per plugin Apply → 2 × runtime.ReadMemStats calls (~tens of µs
// each, includes a Stop-The-World pause). Across the full cordis.yml
// boot (~50 plugins), total overhead is sub-millisecond.
package loader

import (
	"runtime"
	"sort"
	"sync"
	"time"
)

// PluginCost is one entry in the boot profile: a single Plugin.Apply's
// heap delta + wall-clock duration.
type PluginCost struct {
	Name              string `json:"name"`
	ID                string `json:"id"`
	DeltaHeapAlloc    int64  `json:"deltaHeapAlloc"`
	DeltaHeapInuse    int64  `json:"deltaHeapInuse"`
	DeltaHeapObjects  int64  `json:"deltaHeapObjects"`
	DurationMs        int64  `json:"durationMs"`
	ApplyErrored      bool   `json:"applyErrored"`
}

// BootProfile is the full snapshot — every plugin Apply recorded in
// mount order plus sorted views for presentation.
type BootProfile struct {
	Total    PluginCost     `json:"total"`
	ByOrder  []PluginCost   `json:"byOrder"`
	ByCost   []PluginCost   `json:"byCost"`
	Finished bool           `json:"finished"`
}

// Recorder is the hook the loader uses to capture per-plugin Apply
// memory deltas. Implementations must be cheap (the call sits on the
// boot critical path) and safe to call from the loader's mount
// goroutine. Snapshot returns the accumulated records for inspection.
type Recorder interface {
	// Record is invoked inside mountPlugin, immediately after
	// parent.Plugin(...) returns. err is whatever mountPlugin
	// observed (non-nil → the entry was skipped).
	Record(cost PluginCost, err error)
	// Snapshot returns a sorted, summarized view of all recorded
	// entries. Safe to call from any goroutine after boot completes.
	Snapshot() BootProfile
	// Reset clears the recorder (used by reconcile / re-mount paths
	// that re-run Apply on existing entries).
	Reset()
}

// DefaultRecorder is the in-memory implementation. Thread-safe; backed
// by a mutex-protected slice. Allocation profile: 1 × PluginCost per
// plugin (≈120 B) — negligible across the full boot.
type DefaultRecorder struct {
	mu       sync.Mutex
	entries  []PluginCost
	startMem runtime.MemStats
	finished bool
}

// NewDefaultRecorder returns an empty recorder. Boot-time construction
// happens in cmd/go-harness/main.go (or any other embedder); pass to
// loader.SetRecorder before LoadFile.
func NewDefaultRecorder() *DefaultRecorder {
	return &DefaultRecorder{}
}

// Record captures one plugin's Apply cost.
func (r *DefaultRecorder) Record(cost PluginCost, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cost.ApplyErrored = err != nil
	r.entries = append(r.entries, cost)
}

// Snapshot returns a BootProfile: by-order (mount order) and by-cost
// (deltaHeapAlloc descending). The Total row aggregates every entry.
func (r *DefaultRecorder) Snapshot() BootProfile {
	r.mu.Lock()
	defer r.mu.Unlock()
	byOrder := make([]PluginCost, len(r.entries))
	copy(byOrder, r.entries)
	byCost := make([]PluginCost, len(byOrder))
	copy(byCost, byOrder)
	sort.Slice(byCost, func(i, j int) bool {
		return byCost[i].DeltaHeapAlloc > byCost[j].DeltaHeapAlloc
	})
	var total PluginCost
	total.Name = "TOTAL"
	for _, c := range byOrder {
		total.DeltaHeapAlloc += c.DeltaHeapAlloc
		total.DeltaHeapInuse += c.DeltaHeapInuse
		total.DeltaHeapObjects += c.DeltaHeapObjects
		total.DurationMs += c.DurationMs
	}
	return BootProfile{
		Total:    total,
		ByOrder:  byOrder,
		ByCost:   byCost,
		Finished: r.finished,
	}
}

// Reset clears the recorder.
func (r *DefaultRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = nil
	r.finished = false
}

// MarkFinished flips the finished flag (call after LoadFile returns so
// host.bootProfile can report whether the snapshot is "complete" vs
// "in-progress").
func (r *DefaultRecorder) MarkFinished() {
	r.mu.Lock()
	r.finished = true
	r.mu.Unlock()
}

// --- loader integration ---

// globalRecorder is the package-level recorder installed via
// SetRecorder. Nil means "do not profile" (the default).
var (
	globalRecorderMu sync.RWMutex
	globalRecorder   Recorder
)

// SetRecorder installs (or clears) the boot profiler. Pass nil to
// disable. Must be called before LoadFile.
func SetRecorder(r Recorder) {
	globalRecorderMu.Lock()
	globalRecorder = r
	globalRecorderMu.Unlock()
}

// GetRecorder returns the active recorder (or nil if profiling is
// disabled). Used by host.bootProfile to read the accumulated cost
// table at runtime.
func GetRecorder() Recorder {
	globalRecorderMu.RLock()
	r := globalRecorder
	globalRecorderMu.RUnlock()
	return r
}

// currentRecorder returns the active recorder (or nil).
func currentRecorder() Recorder {
	globalRecorderMu.RLock()
	r := globalRecorder
	globalRecorderMu.RUnlock()
	return r
}

// recordPluginApply is the wrapper called from mountPlugin: snapshots
// MemStats before + after parent.Plugin, computes the delta, hands it
// to the active recorder. Zero overhead when no recorder is installed.
func recordPluginApply(name, id string, started time.Time, before, after *runtime.MemStats, err error) {
	r := currentRecorder()
	if r == nil {
		return
	}
	cost := PluginCost{
		Name:             name,
		ID:               id,
		DeltaHeapAlloc:   int64(after.HeapAlloc) - int64(before.HeapAlloc),
		DeltaHeapInuse:   int64(after.HeapInuse) - int64(before.HeapInuse),
		DeltaHeapObjects: int64(after.HeapObjects) - int64(before.HeapObjects),
		DurationMs:       time.Since(started).Milliseconds(),
	}
	r.Record(cost, err)
}
