package workspacechanges

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"go-harness/core/session"
	"go-harness/core/tools"
)

// recorderEnv holds the facts shared by every recorder of one plugin
// instance (dsh RecorderEnvironment).
type recorderEnv struct {
	git          func() *gitRunner // nil when git is unavailable
	storage      *snapshots
	maxFiles     int
	maxFileBytes int
	diffTimeout  time.Duration
	warn         func(msg string)
}

// resolvedPaths are the canonical paths every comparison and display uses,
// resolved once per Session.
type resolvedPaths struct {
	cwd            string
	home           string
	temporaryRoots []string
}

type repository struct {
	git *gitRunner
	ws  *gitWorkspace
}

type baseline struct {
	repository
	tree string
}

// contentSource is where one readable side of a listed file lives: a path
// in a snapshot tree, an absent file, or a captured copy.
type contentSource struct {
	kind string // "snapshot" | "absent" | "file"
	repo repository
	tree string
	path string
	file string
}

// fileSources is what a listed file's comparison is served from: a refusal
// decided at record time, or the two sides to read when asked for.
type fileSources struct {
	refusal       string // "binary" | "oversized" | ""
	before, after contentSource
}

type turnRecord struct {
	summary Summary
	sources []fileSources // index-aligned with summary.Files
}

type capturedPath struct {
	absolute string
	capture  capture
}

// turnState is everything one turn accumulates; a new turn gets a new
// object so queued work for an older turn keeps its own.
type turnState struct {
	turn     int
	evidence writeEvidence // accessed only on the recorder queue
	// baseline is the turn-start snapshot; nil means no repository or no
	// git (file-tool captures only). baselineFailed means the repository
	// exists but its snapshot failed, so the turn records nothing.
	baseline          *baseline
	baselineFailed    bool
	captureFailed     bool // serialized recorder queue
	failureReported   bool
	captures          map[string]capturedPath // by pathKey of the canonical absolute path
	lastToolResultSeq int64
	attemptedAfterSeq int64
	recordedAfterSeq  int64
}

func freshState(turn int) *turnState {
	return &turnState{turn: turn, captures: map[string]capturedPath{}, lastToolResultSeq: -1, attemptedAfterSeq: -1, recordedAfterSeq: -1}
}

type listed struct {
	file    ChangedFile
	sources fileSources
}

// recorder serializes one Session's recording work: the turn-start
// snapshot, the capture before each file-tool mutation, the turn-end
// snapshot with its diff, and the appended `workspace/changes` event whose
// summary and comparisons it keeps (dsh TurnRecorder). Work runs on one
// worker goroutine; enqueueing never blocks, so a scheduler-locked
// session/event listener can queue work safely.
type recorder struct {
	sess *session.Session
	cwd  string
	env  *recorderEnv

	lifetime context.Context
	cancel   context.CancelFunc

	mu         sync.Mutex
	state      *turnState
	paths      *resolvedPaths
	repository *repository
	scratch    string
	records    map[int64]*turnRecord
	appending  chan struct{} // closed once the in-flight record append is registered

	readers sync.RWMutex
	qmu     sync.Mutex
	queue   []queuedTask
	running bool
	idle    chan struct{} // closed when the worker drains; replaced on restart
}

type queuedTask struct {
	run  func(ctx context.Context) error
	done chan struct{}
}

func newRecorder(sess *session.Session, cwd string, env *recorderEnv) *recorder {
	ctx, cancel := context.WithCancel(context.Background())
	idle := make(chan struct{})
	close(idle)
	return &recorder{sess: sess, cwd: cwd, env: env, lifetime: ctx, cancel: cancel, state: freshState(0), records: map[int64]*turnRecord{}, idle: idle}
}

// enqueue appends a task to the serialized chain; the returned channel
// closes once it settled.
func (r *recorder) enqueue(run func(ctx context.Context) error) <-chan struct{} {
	done := make(chan struct{})
	r.qmu.Lock()
	if r.lifetime.Err() != nil {
		close(done)
		r.qmu.Unlock()
		return done
	}
	r.queue = append(r.queue, queuedTask{run: run, done: done})
	if !r.running {
		r.running = true
		r.idle = make(chan struct{})
		go r.work(r.idle)
	}
	r.qmu.Unlock()
	return done
}

func (r *recorder) work(idle chan struct{}) {
	for {
		r.qmu.Lock()
		if len(r.queue) == 0 {
			r.running = false
			close(idle)
			r.qmu.Unlock()
			return
		}
		t := r.queue[0]
		r.queue = r.queue[1:]
		r.qmu.Unlock()
		if r.lifetime.Err() == nil {
			if err := r.run(t.run); err != nil && r.lifetime.Err() == nil {
				r.env.warn("workspace-changes: " + err.Error())
			}
		}
		close(t.done)
	}
}

func (r *recorder) run(fn func(ctx context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = panicError{p}
		}
	}()
	return fn(r.lifetime)
}

type panicError struct{ v any }

func (p panicError) Error() string { return "panic: " + stringOf(p.v) }

func stringOf(v any) string {
	if e, ok := v.(error); ok {
		return e.Error()
	}
	if s, ok := v.(string); ok {
		return s
	}
	return "unexpected panic"
}

// settled waits until every task queued so far has settled.
func (r *recorder) settled() {
	<-r.enqueue(func(context.Context) error { return nil })
}

// start opens a turn with fresh state and queues its baseline snapshot.
func (r *recorder) start(turn int) {
	state := freshState(turn)
	r.mu.Lock()
	r.state = state
	r.mu.Unlock()
	r.enqueue(func(ctx context.Context) error {
		p, err := r.resolvePaths()
		if err == nil {
			var repo *repository
			if repo, err = r.locate(ctx, p.cwd); err == nil && repo != nil {
				var tree string
				if tree, err = snapshotTree(ctx, repo.git, repo.ws); err == nil {
					r.mu.Lock()
					state.baseline = &baseline{repository: *repo, tree: tree}
					r.mu.Unlock()
				}
			}
		}
		if err != nil {
			// A repository whose snapshot failed must not be summarized as if it had none.
			r.mu.Lock()
			state.baselineFailed = true
			r.mu.Unlock()
		}
		return err
	})
}

func (r *recorder) resolvePaths() (*resolvedPaths, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths != nil {
		return r.paths, nil
	}
	real, err := filepath.EvalSymlinks(r.cwd)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(real)
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		home = canonicalPath(home)
	}
	r.paths = &resolvedPaths{cwd: abs, home: home, temporaryRoots: temporaryRoots()}
	return r.paths, nil
}

// capture queues the capture of the path a file tool is about to mutate;
// only the turn's first mutation of a path captures it. Call settled
// afterwards so the tool cannot overtake the capture.
func (r *recorder) capture(input tools.ExecutionInput) {
	path := mutationPath(input.Name, input.Arguments)
	if path == "" {
		return
	}
	r.mu.Lock()
	state := r.state
	r.mu.Unlock()
	r.enqueue(func(context.Context) (err error) {
		defer func() {
			if err != nil {
				state.captureFailed = true
			}
		}()
		r.mu.Lock()
		p := r.paths
		r.mu.Unlock()
		if p == nil {
			return nil
		}
		target := path
		if !filepath.IsAbs(target) {
			target = filepath.Join(p.cwd, target)
		}
		absolute := canonicalPath(filepath.Clean(target))
		key := pathKey(absolute)
		r.mu.Lock()
		_, seen := state.captures[key]
		r.mu.Unlock()
		if seen {
			if state.baseline != nil {
				state.evidence.begin(input, absolute, diskID(absolute, r.env.maxFileBytes), r.env)
			}
			return nil
		}
		// Reuse the initial capture. A failed capture leaves a permanent
		// gap, even if another call to the same path succeeds later.
		var before string
		if state.baseline != nil {
			defer func() { state.evidence.begin(input, absolute, before, r.env) }()
		}
		dir, err := r.scratchDir()
		if err != nil {
			return err
		}
		c, ok, err := captureFileAt(absolute, filepath.Join(dir, "captures"), r.env.maxFileBytes)
		if err != nil || !ok {
			return err
		}
		r.mu.Lock()
		before = c.oid
		state.captures[key] = capturedPath{absolute: absolute, capture: c}
		r.mu.Unlock()
		return nil
	})
}

// observe remembers a settled tool result of the open turn, so a record
// after turn/end covers it.
func (r *recorder) observe(turn int, seq int64, data map[string]any) {
	r.mu.Lock()
	if turn == r.state.turn {
		state := r.state
		state.lastToolResultSeq = seq
		if name, _ := data["name"].(string); name == "write" || name == "edit" || name == "str_replace_editor" {
			r.enqueue(func(context.Context) error {
				state.evidence.finish(data, r.cwd, r.env.maxFileBytes)
				return nil
			})
		}
	}
	r.mu.Unlock()
}

// stopping records the turn's changes inside the turn, before turn/end
// commits; it returns once the record settled.
func (r *recorder) stopping(turn int) {
	r.mu.Lock()
	state := r.state
	// A turn without a settled tool result records nothing (record returns
	// early), so it need not wait behind its baseline snapshot; a steered
	// continuation that runs tools stops again later.
	idle := turn != state.turn || state.lastToolResultSeq < 0
	r.mu.Unlock()
	if idle {
		return
	}
	<-r.enqueue(func(ctx context.Context) error { return r.record(ctx, state) })
}

// end records after turn/end unless a record was already attempted after
// the turn's last tool result.
func (r *recorder) end(turn int) {
	r.mu.Lock()
	state := r.state
	skip := state.attemptedAfterSeq >= state.lastToolResultSeq
	r.mu.Unlock()
	if turn != state.turn {
		return
	}
	r.enqueue(func(ctx context.Context) error {
		// A fallback record (e.g. interruption) lacks a normal stopping
		// boundary. Keep its files visible without attesting to their source.
		state.evidence = writeEvidence{}
		if skip {
			return nil
		}
		return r.record(ctx, state)
	})
}

// summary is the summary one `workspace/changes` event announced.
func (r *recorder) summary(seq int64) (Summary, bool) {
	rec := r.lookup(seq)
	if rec == nil {
		return Summary{}, false
	}
	return rec.summary, true
}

// lookup finds a record, waiting out an append in flight.
func (r *recorder) lookup(seq int64) *turnRecord {
	r.mu.Lock()
	rec, gate := r.records[seq], r.appending
	r.mu.Unlock()
	if rec == nil && gate != nil {
		<-gate
		r.mu.Lock()
		rec = r.records[seq]
		r.mu.Unlock()
	}
	return rec
}

// oversizedSide marks a snapshot side beyond the byte cap.
type oversizedSide struct{}

// diff compares one listed file's contents at turn start and turn end; nil
// for an unknown sequence or index, or once disposed.
func (r *recorder) diff(ctx context.Context, seq int64, index int) (*FileDiff, error) {
	r.readers.RLock()
	defer r.readers.RUnlock()
	if r.lifetime.Err() != nil {
		return nil, nil
	}
	rec := r.lookup(seq)
	if rec == nil || index < 0 || index >= len(rec.summary.Files) {
		return nil, nil
	}
	file, sources := rec.summary.Files[index], rec.sources[index]
	if sources.refusal != "" {
		return &FileDiff{Kind: sources.refusal, Path: file.Path, Display: file.Display}, nil
	}
	combined, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(r.lifetime, cancel)
	defer stop()
	before, berr := r.readSide(combined, sources.before)
	after, aerr := r.readSide(combined, sources.after)
	if berr != nil || aerr != nil {
		// Disposal cancels in-flight reads.
		if r.lifetime.Err() != nil {
			return nil, nil
		}
		if berr != nil {
			return nil, berr
		}
		return nil, aerr
	}
	if _, o := before.(oversizedSide); o {
		return &FileDiff{Kind: "oversized", Path: file.Path, Display: file.Display}, nil
	}
	if _, o := after.(oversizedSide); o {
		return &FileDiff{Kind: "oversized", Path: file.Path, Display: file.Display}, nil
	}
	b, _ := before.(*string)
	a, _ := after.(*string)
	c := compareText(b, a, r.env.diffTimeout)
	return &FileDiff{Kind: "text", Path: file.Path, Display: file.Display, Before: b != nil, After: a != nil, Hunks: c.hunks, Coarse: c.coarse}, nil
}

// dispose aborts queued work, forgets every record, and removes the
// temporary directory.
func (r *recorder) dispose() {
	r.cancel()
	r.qmu.Lock()
	idle := r.idle
	r.qmu.Unlock()
	<-idle
	r.readers.Lock()
	defer r.readers.Unlock()
	r.mu.Lock()
	r.records = nil
	scratch := r.scratch
	r.scratch = ""
	r.mu.Unlock()
	if scratch != "" {
		if err := r.env.storage.removeSession(filepath.Base(scratch)); err != nil {
			r.env.warn("workspace-changes: session cleanup: " + err.Error())
		}
	}
}

func (r *recorder) scratchDir() (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.scratch == "" {
		dir, err := r.env.storage.newSession()
		if err != nil {
			return "", err
		}
		r.scratch = dir
	}
	return r.scratch, nil
}

// locate finds the repository enclosing the working directory once; nil
// keeps retrying each turn.
func (r *recorder) locate(ctx context.Context, cwd string) (*repository, error) {
	r.mu.Lock()
	repo := r.repository
	r.mu.Unlock()
	if repo != nil {
		return repo, nil
	}
	git := r.env.git()
	if git == nil {
		return nil, nil
	}
	ws, err := locateGitWorkspace(ctx, git, cwd, r.scratchDir)
	if err != nil || ws == nil {
		return nil, err
	}
	ws.storage = r.env.storage
	repo = &repository{git: git, ws: ws}
	r.mu.Lock()
	r.repository = repo
	r.mu.Unlock()
	return repo, nil
}

// readSide returns one side's text (*string), nil for an absent file, or
// oversizedSide for a snapshot side beyond the byte cap.
func (r *recorder) readSide(ctx context.Context, s contentSource) (any, error) {
	switch s.kind {
	case "absent":
		return (*string)(nil), nil
	case "file":
		data, err := os.ReadFile(s.file)
		if err != nil {
			return nil, err
		}
		text := string(data)
		return &text, nil
	}
	blob, err := blobAt(ctx, s.repo.git, s.repo.ws, s.tree, s.path)
	if err != nil {
		return nil, err
	}
	if blob == nil {
		return (*string)(nil), nil
	}
	if blob.size > r.env.maxFileBytes {
		return oversizedSide{}, nil
	}
	text, err := blobText(ctx, s.repo.git, s.repo.ws, blob.oid, r.env.maxFileBytes)
	if err != nil {
		return nil, err
	}
	return &text, nil
}

type counts struct {
	added, deleted    int
	binary, oversized bool
}

func changedFile(p *resolvedPaths, root, absolute string, c counts) ChangedFile {
	return ChangedFile{
		Path:      durablePathOf(absolute, p.cwd),
		Display:   displayPathOf(absolute, p.cwd, root, p.home),
		Added:     c.added,
		Deleted:   c.deleted,
		Binary:    c.binary,
		Oversized: c.oversized,
	}
}

func (r *recorder) record(ctx context.Context, state *turnState) (err error) {
	r.mu.Lock()
	p := r.paths
	base, failed := state.baseline, state.baselineFailed
	if state.lastToolResultSeq < 0 || state.attemptedAfterSeq >= state.lastToolResultSeq {
		r.mu.Unlock()
		return nil
	}
	state.attemptedAfterSeq = state.lastToolResultSeq
	missing := failed || p == nil
	// A failed attempt has no summary. Keep its replayable notice separate
	// from tool results and from the last successful change sequence.
	defer func() {
		if (missing || err != nil) && !state.failureReported && ctx.Err() == nil {
			state.failureReported = true
			r.sess.Append("workspace/changes-failed", map[string]any{"turn": state.turn})
		}
	}()
	if missing {
		r.mu.Unlock()
		return nil
	}
	captures := make([]capturedPath, 0, len(state.captures))
	for _, c := range state.captures {
		captures = append(captures, c)
	}
	recordedAfter := state.recordedAfterSeq
	r.mu.Unlock()

	// Without a snapshot the working directory itself bounds the workspace.
	root := p.cwd
	if base != nil {
		root = base.ws.root
	}
	files := map[string]listed{}
	var snap *Snapshot
	if base != nil {
		after, err := snapshotTree(ctx, base.git, base.ws)
		if err != nil {
			return err
		}
		snap = &Snapshot{Before: base.tree, After: after}
		entries, err := diffTrees(ctx, base.git, base.ws, base.tree, after)
		if err != nil {
			return err
		}
		verified := state.evidence.verified(ctx, base, after, r.env.maxFileBytes)
		for _, e := range entries {
			absolute := filepath.Join(root, filepath.FromSlash(e.path))
			src := fileSources{refusal: "binary"}
			if !e.binary {
				oldPath := e.oldPath
				if oldPath == "" {
					oldPath = e.path
				}
				src = fileSources{
					before: contentSource{kind: "snapshot", repo: base.repository, tree: base.tree, path: oldPath},
					after:  contentSource{kind: "snapshot", repo: base.repository, tree: after, path: e.path},
				}
			}
			file := changedFile(p, root, absolute, counts{added: e.added, deleted: e.deleted, binary: e.binary})
			file.Status, file.SameContent = e.status, e.sameContent
			if e.status == "renamed" {
				file.OldDisplay = displayPathOf(filepath.Join(root, filepath.FromSlash(e.oldPath)), p.cwd, root, p.home)
			}
			file.ToolVerified = !e.binary && e.oldPath == "" && verified[e.path]
			files[pathKey(absolute)] = listed{file: file, sources: src}
		}
	}
	// Captured paths the snapshots do not cover are compared from their copies.
	var captured []capturedPath
	for _, c := range captures {
		if _, ok := files[pathKey(c.absolute)]; !ok {
			captured = append(captured, c)
		}
	}
	workTreePath := func(absolute string) string { return toPosix(relPath(root, absolute)) }
	var inWorkspace []string
	for _, c := range captured {
		if isInside(root, c.absolute) {
			inWorkspace = append(inWorkspace, c.absolute)
		}
	}
	if base != nil && len(inWorkspace) > 0 {
		// Nested repositories and submodules are gitlinks: their contents never enter the summary.
		links, err := gitlinkPaths(ctx, base.git, base.ws)
		if err != nil {
			return err
		}
		kept := inWorkspace[:0]
		for _, a := range inWorkspace {
			linked := false
			for _, l := range links {
				if isInside(filepath.Join(root, filepath.FromSlash(l)), a) {
					linked = true
					break
				}
			}
			if !linked {
				kept = append(kept, a)
			}
		}
		inWorkspace = kept
	}
	// A snapshot covers every workspace file except the ignored ones; without one, every file-tool edit counts.
	uncovered := map[string]bool{}
	rels := make([]string, 0, len(inWorkspace))
	for _, a := range inWorkspace {
		rels = append(rels, workTreePath(a))
	}
	if base == nil {
		for _, rel := range rels {
			uncovered[rel] = true
		}
	} else {
		ignored, err := ignoredPaths(ctx, base.git, base.ws, rels)
		if err != nil {
			return err
		}
		uncovered = ignored
	}
	for _, c := range captured {
		var counted bool
		if isInside(root, c.absolute) {
			counted = uncovered[workTreePath(c.absolute)]
		} else {
			// Outside the workspace, scratch files under a temporary root stay out.
			counted = !isTemporaryPath(c.absolute, p.temporaryRoots)
		}
		if !counted {
			continue
		}
		dir, err := r.scratchDir()
		if err != nil {
			return err
		}
		after, ok, err := captureFileAt(c.absolute, filepath.Join(dir, "captures"), r.env.maxFileBytes)
		if err != nil {
			return err
		}
		if !ok || sameCapture(c.capture, after) {
			continue
		}
		entry, err := r.compared(p, root, c.absolute, c.capture, after)
		if err != nil {
			return err
		}
		switch {
		case c.capture.kind == captureAbsent:
			entry.file.Status = "added"
		case after.kind == captureAbsent:
			entry.file.Status = "deleted"
		default:
			entry.file.Status = "modified"
		}
		files[pathKey(c.absolute)] = entry
	}
	sorted := make([]listed, 0, len(files))
	for _, f := range files {
		sorted = append(sorted, f)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].file.Display < sorted[j].file.Display })
	// An empty list after an earlier in-turn record supersedes that record.
	if len(sorted) == 0 && recordedAfter < 0 {
		missing = state.captureFailed
		return nil
	}
	kept := sorted
	if len(kept) > r.env.maxFiles {
		kept = kept[:r.env.maxFiles]
	}
	summary := Summary{Turn: state.turn, Cwd: r.cwd, Files: make([]ChangedFile, 0, len(kept)), Total: len(sorted), Snapshot: snap}
	sources := make([]fileSources, 0, len(kept))
	for _, f := range sorted {
		summary.Added += f.file.Added
		summary.Deleted += f.file.Deleted
	}
	for _, f := range kept {
		summary.Files = append(summary.Files, f.file)
		sources = append(sources, f.sources)
	}
	if ctx.Err() != nil {
		return nil
	}
	// The append runs without r.mu (a scheduler-locked session/event
	// listener may be waiting for r.mu); the gate makes a summary lookup
	// that races the append wait for the record instead of missing it.
	gate := make(chan struct{})
	r.mu.Lock()
	r.appending = gate
	r.mu.Unlock()
	ev := r.sess.Append("workspace/changes", map[string]any{"turn": state.turn, "total": summary.Total})
	r.mu.Lock()
	r.records[ev.Seq] = &turnRecord{summary: summary, sources: sources}
	state.recordedAfterSeq = ev.Seq
	r.appending = nil
	r.mu.Unlock()
	close(gate)
	return nil
}

// compared lists a captured pair: an oversized or binary side lists the
// file without counts and refuses its comparison; two text sides carry the
// counts of their line comparison.
func (r *recorder) compared(p *resolvedPaths, root, absolute string, before, after capture) (listed, error) {
	if before.kind == captureOversized || after.kind == captureOversized {
		return listed{file: changedFile(p, root, absolute, counts{oversized: true}), sources: fileSources{refusal: "oversized"}}, nil
	}
	if (before.kind == captureFile && before.binary) || (after.kind == captureFile && after.binary) {
		return listed{file: changedFile(p, root, absolute, counts{binary: true}), sources: fileSources{refusal: "binary"}}, nil
	}
	text := func(c capture) (*string, error) {
		if c.kind != captureFile {
			return nil, nil
		}
		data, err := os.ReadFile(c.file)
		if err != nil {
			return nil, err
		}
		s := string(data)
		return &s, nil
	}
	b, err := text(before)
	if err != nil {
		return listed{}, err
	}
	a, err := text(after)
	if err != nil {
		return listed{}, err
	}
	c := compareText(b, a, r.env.diffTimeout)
	side := func(c capture) contentSource {
		if c.kind == captureAbsent {
			return contentSource{kind: "absent"}
		}
		return contentSource{kind: "file", file: c.file}
	}
	return listed{file: changedFile(p, root, absolute, counts{added: c.added, deleted: c.deleted}), sources: fileSources{before: side(before), after: side(after)}}, nil
}
