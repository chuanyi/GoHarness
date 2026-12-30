package fs

import "gocordis/cordis"

// WriteIntent is the fs/write-intent waterfall (dsh fs/write-intent).
// Listeners return an FsWriteIntent that the executor hands to
// Local.Write; returning nil means "no constraint" (the executor
// falls back to createIfAbsent). fs-observation-policy's listener
// supplies the real intent based on the actor's prior observations.
var WriteIntent = cordis.NewWaterfallEvent[IntentPayload, *FsWriteIntent]("fs/write-intent")

// EditIntent is the fs/edit-intent waterfall (dsh fs/edit-intent).
// Listeners return an FsVersion that the executor hands to
// Local.Edit as the expected version guard; returning nil means
// "no constraint". fs-observation-policy's listener returns the
// version from the actor's prior observation, or vetoes via
// FS_NOT_OBSERVED / FS_NOT_FOUND.
var EditIntent = cordis.NewWaterfallEvent[IntentPayload, *FsVersion]("fs/edit-intent")

// Observed is the fs/observed emit (dsh fs/observed). It is a fire-
// and-forget record event consumed by fs-observation-policy's
// listener to maintain the per-actor, per-target observation map.
var Observed = cordis.NewEmitEvent[ObservedPayload]("fs/observed")

// IntentPayload is the write/edit-intent payload (dsh FsWriteIntent /
// FsEditIntent's caller args). Target identifies the file; AgentID
// resolves to the actor's observation owner key; Size is the proposed
// payload size (write tools) or the proposed result size (edit).
type IntentPayload struct {
	Target  FsTarget
	AgentID string
	Size    int
}

// ObservedPayload is the fs/observed payload (dsh FsObservation
// carrier). Target identifies the file; Observation is the recorded
// fact; AgentID resolves to the actor's observation owner key.
type ObservedPayload struct {
	Target      FsTarget
	Observation FsObservation
	AgentID     string
}
