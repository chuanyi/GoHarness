package sessioncontroller

// Message-aligned backwards pagination, ported from dsh
// web-frontend/packages/api/session-controller/src/history.ts:290-313
// (`paginate`).
//
// Bug history: both the session/follow snapshot and session.page used to
// window the log by RAW EVENT COUNT — `records` was simply the last
// `maxMessages` entries of the log. But `maxMessages` counts MESSAGES,
// not events, and the client opens a session with maxMessages=50
// (PAGE_MESSAGES, client/sessions/session.ts:39).
//
// A single assistant turn emits dozens of non-message events
// (request/header, step/start, assistant/chunk×N, step/end, turn/end), so
// the last 50 events of a restored session are almost entirely the tail of
// the final turn. The user's own prompt — and every earlier message — fell
// outside the window. A live session looked fine because its messages
// arrive incrementally on the event stream instead of through this window,
// which is why the bug only showed after a backend restart: the restored
// conversation collapsed to the one trailing assistant/message.
//
// The dsh window instead counts append-surface messages and cuts at the
// GROUP START of the oldest one kept (min of its sourceEventSeqs), so a
// replacement's shadowed sources travel with it.

import "go-harness/core/session"

// defaultMaxMessages mirrors dsh DEFAULT_MAX_MESSAGES (history.ts:25).
const defaultMaxMessages = 50

// paginationMessageTypes mirrors dsh MESSAGE_TYPES (history.ts:26). Note
// this is NARROWER than the surface-eligible set: tool/result is a surface
// event but does not count toward the message budget.
var paginationMessageTypes = map[string]bool{
	"user/message":      true,
	"assistant/message": true,
}

// paginateByMessages returns the contiguous tail window of events holding
// at most maxMessages append-surface messages, and whether older events
// remain before it.
//
// throughSeq is the inclusive upper bound (pass the log's last seq for a
// cold open); beforeSeq is the exclusive upper bound used when the client
// prepends an older page (pass a negative value when unset). Events are
// indexed by seq, which session.FromLog renumbers to 0..N-1, so seq and
// slice index coincide.
// turnWindow is dsh SessionPageRequest.turnWindow: once the page holds at
// least MinMessages messages and MinTurns turn starts, it is cut at the
// turn/start that completes both, so a page begins on a turn boundary.
type turnWindow struct {
	MinMessages int `json:"minMessages"`
	MinTurns    int `json:"minTurns"`
}

// validateTurnWindow is dsh validateHistoryWindow's turnWindow half.
func validateTurnWindow(maxMessages int, tw *turnWindow) string {
	if tw == nil {
		return ""
	}
	if maxMessages <= 0 {
		maxMessages = defaultMaxMessages
	}
	if tw.MinMessages <= 0 || tw.MinMessages > maxMessages {
		return "turnWindow.minMessages must be a positive safe integer no greater than maxMessages"
	}
	if tw.MinTurns <= 0 {
		return "turnWindow.minTurns must be a positive safe integer"
	}
	return ""
}

func paginateByMessages(events []session.Event, beforeSeq int64, maxMessages int, throughSeq int64, tw *turnWindow) (window []session.Event, hasMore bool) {
	if maxMessages <= 0 {
		maxMessages = defaultMaxMessages
	}
	end := throughSeq + 1
	if beforeSeq >= 0 && beforeSeq < end {
		end = beforeSeq
	}
	if end > int64(len(events)) {
		end = int64(len(events))
	}
	if end <= 0 {
		return nil, false
	}

	count := 0
	turns := 0
	cut := int64(0)
	for index := end - 1; index >= 0; index-- {
		ev := events[index]
		if tw != nil && ev.Type == "turn/start" {
			turns++
			if count >= tw.MinMessages && turns >= tw.MinTurns {
				cut = index
				break
			}
		}
		if !paginationMessageTypes[ev.Type] || !ev.SurfaceOp.Append {
			continue
		}
		count++
		// The window must start at the group head so a replacement never
		// ships without the entries it shadows.
		groupStart := ev.Seq
		for _, src := range ev.SourceEventSeqs {
			if src < groupStart {
				groupStart = src
			}
		}
		if count >= maxMessages {
			cut = groupStart
			break
		}
	}
	if cut < 0 {
		cut = 0
	}
	if cut > end {
		cut = end
	}
	return events[cut:end], cut > 0
}
