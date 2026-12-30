package session

// Durable image offload decisions (dsh compaction-image-offload
// image-offload.ts / projection.ts / project-message.ts).
//
// One `image/offload` event {targets:[{seq, imageIndexes}]} permanently
// omits the selected input-image occurrences from every later model
// request: Surface() marks them offloaded and the llm runtime sends their
// placeholder text. Message events and their identities stay unchanged.
//
// Go adaptation: dsh registers the projection through
// sessions.registerMessageProjection from the image-offload plugin; the Go
// session has no pluggable message-projection seam, so the fold lives here
// and the plugin (core/compaction-image-offload) only decides when to
// record a decision.

import (
	"go-harness/llm/llm"
)

// ImageOffloadEventType is the durable image offload decision event.
const ImageOffloadEventType = "image/offload"

// ImageOffloadTarget names the input-image occurrences one decision selects
// in one message event: zero-based depth-first image indexes, strictly
// increasing, counting already offloaded occurrences too.
type ImageOffloadTarget struct {
	Seq          int64 `json:"seq"`
	ImageIndexes []int `json:"imageIndexes"`
}

// ImageOffloadData is the image/offload payload.
type ImageOffloadData struct {
	Targets []ImageOffloadTarget `json:"targets"`
}

// offloadMarks folds every valid image/offload decision into per-event
// index sets. A target must name a user/message or tool/result event with
// non-empty, strictly increasing, non-negative indexes (dsh validation);
// invalid targets are ignored rather than wedging request derivation.
func offloadMarks(events []Event) map[int64]map[int]bool {
	var marks map[int64]map[int]bool
	for _, ev := range events {
		if ev.Type != ImageOffloadEventType {
			continue
		}
		var data ImageOffloadData
		if !decodeEvent(ev, &data) {
			continue
		}
		for _, t := range data.Targets {
			if t.Seq < 0 || t.Seq >= int64(len(events)) || len(t.ImageIndexes) == 0 {
				continue
			}
			if typ := events[t.Seq].Type; typ != "user/message" && typ != "tool/result" {
				continue
			}
			valid, prev := true, -1
			for _, idx := range t.ImageIndexes {
				if idx <= prev {
					valid = false
					break
				}
				prev = idx
			}
			if !valid {
				continue
			}
			if marks == nil {
				marks = map[int64]map[int]bool{}
			}
			set := marks[t.Seq]
			if set == nil {
				set = map[int]bool{}
				marks[t.Seq] = set
			}
			for _, idx := range t.ImageIndexes {
				set[idx] = true
			}
		}
	}
	return marks
}

// markOffloaded returns content with the selected depth-first image
// occurrences marked offloaded (copying only what changes).
func markOffloaded(blocks []llm.ContentBlock, set map[int]bool, next *int) []llm.ContentBlock {
	var out []llm.ContentBlock
	for i, b := range blocks {
		changed := false
		if b.Type == llm.BlockImage {
			if set[*next] && !b.Offloaded {
				b.Offloaded = true
				changed = true
			}
			*next++
		}
		if len(b.Content) > 0 {
			inner := markOffloaded(b.Content, set, next)
			if len(inner) > 0 && &inner[0] != &b.Content[0] {
				b.Content = inner
				changed = true
			}
		}
		if changed && out == nil {
			out = append(make([]llm.ContentBlock, 0, len(blocks)), blocks[:i]...)
		}
		if out != nil {
			out = append(out, b)
		}
	}
	if out == nil {
		return blocks
	}
	return out
}

// applyOffloadMarks marks the offloaded occurrences of surface messages.
func applyOffloadMarks(msgs []llm.Message, seqs []int64, events []Event) []llm.Message {
	marks := offloadMarks(events)
	if len(marks) == 0 {
		return msgs
	}
	for i := range msgs {
		set := marks[seqs[i]]
		if set == nil {
			continue
		}
		next := 0
		msgs[i].Content = markOffloaded(msgs[i].Content, set, &next)
	}
	return msgs
}

// HasRetainedInputImages reports whether any current user/message or
// tool/result node still sends an image (a pure read: safe inside a
// waterfall listener).
func (s *Session) HasRetainedInputImages() bool {
	msgs, seqs := s.surfaceWithSeqs()
	s.mu.Lock()
	events := s.events
	s.mu.Unlock()
	found := false
	for i, m := range msgs {
		seq := seqs[i]
		if seq < 0 || seq >= int64(len(events)) {
			continue
		}
		if typ := events[seq].Type; typ != "user/message" && typ != "tool/result" {
			continue
		}
		var visit func(blocks []llm.ContentBlock)
		visit = func(blocks []llm.ContentBlock) {
			for _, b := range blocks {
				if b.Type == llm.BlockImage && !b.Offloaded {
					found = true
				}
				if len(b.Content) > 0 {
					visit(b.Content)
				}
			}
		}
		visit(m.Content)
		if found {
			return true
		}
	}
	return false
}

// OffloadOldestImages records one decision omitting the oldest count
// retained input-image occurrences in current model-request order (dsh
// offloadOldestImages). Assistant nodes carry model output and are
// skipped; image indexes count every occurrence within a message,
// including previously offloaded ones. Returns false when nothing remained
// to offload (the caller then delegates to ordinary error recovery).
func (s *Session) OffloadOldestImages(count int) bool {
	if count <= 0 {
		return false
	}
	msgs, seqs := s.surfaceWithSeqs()
	s.mu.Lock()
	events := s.events
	s.mu.Unlock()
	var targets []ImageOffloadTarget
	for i, m := range msgs {
		if count == 0 {
			break
		}
		seq := seqs[i]
		if seq < 0 || seq >= int64(len(events)) {
			continue
		}
		if typ := events[seq].Type; typ != "user/message" && typ != "tool/result" {
			continue
		}
		var indexes []int
		idx := 0
		var visit func(blocks []llm.ContentBlock)
		visit = func(blocks []llm.ContentBlock) {
			for _, b := range blocks {
				if count == 0 {
					return
				}
				if b.Type == llm.BlockImage {
					if !b.Offloaded {
						indexes = append(indexes, idx)
						count--
					}
					idx++
				}
				if len(b.Content) > 0 {
					visit(b.Content)
				}
			}
		}
		visit(m.Content)
		if len(indexes) > 0 {
			targets = append(targets, ImageOffloadTarget{Seq: seq, ImageIndexes: indexes})
		}
	}
	if len(targets) == 0 {
		return false
	}
	s.Append(ImageOffloadEventType, ImageOffloadData{Targets: targets})
	return true
}
