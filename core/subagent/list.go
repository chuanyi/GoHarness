// Read-only enumeration of durable subagent children and descendant trees
// straight from the live session store and optional session persistence
// (the Go port of dsh-subagent/list-children.ts).
//
// Go adaptation (docs/migration.md §11.2.5): go-harness mounts no
// sessionProjections registry, so the three-rung projection ladder
// collapses to one classification authority — FoldDescriptor over the
// child's own suffix (events at and after header.seedLength). A fork seed
// that replays an ancestor's descriptor is therefore never attributed to
// the child. Absent persistence, enumeration is live-only (a cold child
// cannot be resumed then either, so its absence is capability absence,
// not an error).
package subagent

import (
	"cmp"
	"slices"

	"gocordis/cordis"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

// SubagentListEntry is one entry of a ListChildren result, ordered by
// header createdAt with ties broken on id (dsh SubagentListEntry). A
// served descriptor produces a child row; a settled candidate whose fold
// served no identity produces a diagnostic; a running candidate without
// one is omitted (its descriptor may not be appended yet — the creation
// window).
type SubagentListEntry struct {
	Kind string `json:"kind"` // child | diagnostic
	// ID is the durable child session id.
	ID string `json:"id"`
	// Activity is the catalog row's reported status. This struct field
	// is now informational only — the wire-level "running" / "inactive"
	// decision lives in the subagent-controller layer, which checks the
	// live agent registry (AgentRegistry.Get + Status()) as the
	// authoritative source. ListChildren always returns "inactive"
	// here; the controller overrides per-row to "running" only when
	// the agent is actually running. See resolveCandidateRows for the
	// rationale (and the regression: stale "running" after one-shot
	// teardown made the FE dropdown show "正在运行" forever).
	Activity string `json:"activity,omitempty"`
	// HasChildren reports whether a direct descendant has durable
	// origin: 'subagent'.
	HasChildren bool `json:"hasChildren"`
	// Mode is "one-shot" or "continuable" (child rows only).
	Mode string `json:"mode,omitempty"`
	// Label is the durable creation label (child rows only).
	Label string `json:"label,omitempty"`
	// Reason is why the candidate has no child row: "corrupt" (the fold
	// served no identity or a deterministic data damage) or
	// "unavailable" (the persistence read failed; retried on the next
	// listing). "unsupported" is never produced but remains in the union
	// for consumers that route on it (diagnostic rows only).
	Reason string `json:"reason,omitempty"`
}

// SubagentDescendantListEntry adds the tree position to an interpreted
// subagent (dsh SubagentDescendantListEntry).
type SubagentDescendantListEntry struct {
	SubagentListEntry
	// ParentID is the durable direct parent of this candidate in the
	// enumerated tree.
	ParentID string `json:"parentId"`
	// Depth counts edges from the requested root; direct children are 1.
	Depth int `json:"depth"`
}

// corpusRecord is one merged live-preferred corpus entry.
type corpusRecord struct {
	header session.Header
	live   *session.Session // nil for cold records
}

// ListChildren enumerates one parent's origin-classified direct children
// from the live-preferred merge of ctx.sessions and optional session
// persistence (dsh listChildren).
func (r *Runtime) ListChildren(parentSessionID string) ([]SubagentListEntry, error) {
	return listSubagentChildren(r.ctx, parentSessionID)
}

// ListDescendants enumerates every session-backed subagent below one root
// in stable pre-order (dsh listDescendants). Ordinary sessions and
// one-shot children remain traversal nodes, so a continuable child below
// either is still discovered; no Agent is loaded or resumed.
func (r *Runtime) ListDescendants(rootSessionID string) ([]SubagentDescendantListEntry, error) {
	return listSubagentDescendants(r.ctx, rootSessionID)
}

// listSubagentChildren builds the listing for one parent.
func listSubagentChildren(ctx *cordis.Context, parentSessionID string) ([]SubagentListEntry, error) {
	corpus, err := prepareListing(ctx)
	if err != nil {
		return nil, err
	}
	var candidates []corpusRecord
	for _, record := range corpus {
		if record.header.ParentSession == parentSessionID && record.header.Origin == "subagent" {
			candidates = append(candidates, record)
		}
	}
	sortCorpus(candidates)
	return resolveCandidateRows(ctx, corpus, candidates)
}

// listSubagentDescendants builds the pre-order tree listing below a root.
func listSubagentDescendants(ctx *cordis.Context, rootSessionID string) ([]SubagentDescendantListEntry, error) {
	corpus, err := prepareListing(ctx)
	if err != nil {
		return nil, err
	}
	positioned := descendantCandidates(corpus, rootSessionID)
	records := make([]corpusRecord, 0, len(positioned))
	for _, p := range positioned {
		records = append(records, p.record)
	}
	rows, err := resolveCandidateRows(ctx, corpus, records)
	if err != nil {
		return nil, err
	}
	out := make([]SubagentDescendantListEntry, 0, len(positioned))
	for i, p := range positioned {
		if i >= len(rows) || rows[i].Kind == "" {
			continue
		}
		out = append(out, SubagentDescendantListEntry{
			SubagentListEntry: rows[i],
			ParentID:          p.parentID,
			Depth:             p.depth,
		})
	}
	return out, nil
}

// prepareListing resolves the corpus once: live store records win their
// id wholesale over persisted headers (dsh live-preferred merge).
func prepareListing(ctx *cordis.Context) (map[string]corpusRecord, error) {
	store, ok := cordis.GetAs[*session.Store](ctx, "sessions")
	if !ok {
		return nil, newSubagentError("SUBAGENT_CONTROL_SESSION_STORE_UNAVAILABLE",
			"listing subagents requires the session store (load @deepseek-ai/dsh-session)")
	}
	corpus := map[string]corpusRecord{}
	pst, hasPst := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
	if hasPst {
		ids, err := pst.IDs()
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			header, err := pst.ReadHeader(id)
			if err != nil {
				// 冷头读失败：跳过该记录（行级诊断在 resolve 阶段给出）。
				continue
			}
			corpus[id] = corpusRecord{header: header}
		}
	}
	for _, sess := range store.List() {
		corpus[sess.Header().ID] = corpusRecord{header: sess.Header(), live: sess}
	}
	return corpus, nil
}

// resolveCandidateRows resolves projection-backed rows for aligned
// candidates (dsh resolveCandidateRows; Go adaptation — one fold
// authority).
func resolveCandidateRows(ctx *cordis.Context, corpus map[string]corpusRecord, candidates []corpusRecord) ([]SubagentListEntry, error) {
	subagentParents := map[string]bool{}
	for _, record := range corpus {
		if record.header.Origin == "subagent" && record.header.ParentSession != "" {
			subagentParents[record.header.ParentSession] = true
		}
	}
	rows := make([]SubagentListEntry, 0, len(candidates))
	pst, hasPst := cordis.GetAs[*persistence.Store](ctx, "sessionPersistence")
	for _, candidate := range candidates {
		id := candidate.header.ID
		var events []session.Event
		if candidate.live != nil {
			events = candidate.live.Events()
		} else {
			if !hasPst {
				continue // 冷记录无持久化能力：不可能出现
			}
			loaded, err := pst.LoadCached(id)
			if err != nil {
				rows = append(rows, SubagentListEntry{Kind: "diagnostic", ID: id, Reason: "unavailable"})
				continue
			}
			// 会话 id 命名的是一段生命周期：枚举与读取之间被删了又
			// 重建的会话不得泄漏进旧父的 listing。
			if !sameLifecycle(loaded.Header(), candidate.header) {
				rows = append(rows, SubagentListEntry{Kind: "diagnostic", ID: id, Reason: "corrupt"})
				continue
			}
			events = loaded.Events()
		}
		desc, ok, err := FoldDescriptor(events, candidate.header.SeedLength)
		if err != nil {
			// 确定性数据损坏：行级诊断，不打断整个 listing。
			rows = append(rows, SubagentListEntry{Kind: "diagnostic", ID: id, Reason: "corrupt"})
			continue
		}
		if !ok {
			// 创建窗口（descriptor 尚未追加）：省略。
			continue
		}
		// Activity is reported as "inactive" here. The live agent
		// registry (AgentRegistry.Get + Status()) is the authoritative source
		// of running state — the controller layer (subagent-controller/
		// plugin.go handleList) overrides to "running" only when the agent
		// is actually live and Status() reports "running". Setting "running"
		// based on store-presence alone was a stale-state bug: the session
		// stays in the live store after the agent is disposed (one-shot
		// subagent teardown: continuation.go:942 calls agents.Dispose but
		// does not dispose the session), so the dropdown would forever show
		// "正在运行" for a child that had actually finished.
		activity := "inactive"
		rows = append(rows, SubagentListEntry{
			Kind:        "child",
			ID:          id,
			Activity:    activity,
			HasChildren: subagentParents[id],
			Mode:        desc.Mode,
			Label:       desc.Label,
		})
	}
	return rows, nil
}

// positionedCandidate is one tree position (dsh PositionedCandidate).
type positionedCandidate struct {
	record   corpusRecord
	parentID string
	depth    int
}

// descendantCandidates walks the complete session tree in stable pre-order
// without recursion (dsh descendantCandidates).
func descendantCandidates(corpus map[string]corpusRecord, rootSessionID string) []positionedCandidate {
	children := map[string][]corpusRecord{}
	for _, record := range corpus {
		if record.header.ParentSession == "" {
			continue
		}
		children[record.header.ParentSession] = append(children[record.header.ParentSession], record)
	}
	for _, siblings := range children {
		sortCorpus(siblings)
	}
	stack := make([]positionedCandidate, 0, len(children[rootSessionID]))
	for i := len(children[rootSessionID]) - 1; i >= 0; i-- {
		stack = append(stack, positionedCandidate{record: children[rootSessionID][i], parentID: rootSessionID, depth: 1})
	}
	visited := map[string]bool{rootSessionID: true}
	var out []positionedCandidate
	for len(stack) > 0 {
		position := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		id := position.record.header.ID
		if visited[id] {
			continue
		}
		visited[id] = true
		if position.record.header.Origin == "subagent" {
			out = append(out, position)
		}
		descendants := children[id]
		for i := len(descendants) - 1; i >= 0; i-- {
			stack = append(stack, positionedCandidate{record: descendants[i], parentID: id, depth: position.depth + 1})
		}
	}
	return out
}

// sortCorpus sorts siblings by durable creation time, then id (dsh
// compareCorpusRecords).
func sortCorpus(records []corpusRecord) {
	slices.SortFunc(records, func(a, b corpusRecord) int {
		return cmp.Or(
			cmp.Compare(a.header.CreatedAt, b.header.CreatedAt),
			cmp.Compare(a.header.ID, b.header.ID),
		)
	})
}

// sameLifecycle reports whether an inspected log still belongs to the
// enumerated lifecycle (dsh sameLifecycle — immutable header fields).
func sameLifecycle(got, expected session.Header) bool {
	return got.Version == expected.Version &&
		got.ID == expected.ID &&
		got.CreatedAt == expected.CreatedAt &&
		got.Cwd == expected.Cwd &&
		got.ParentSession == expected.ParentSession &&
		got.SeedLength == expected.SeedLength &&
		got.DelegationDepth == expected.DelegationDepth
}
