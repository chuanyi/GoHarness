package jobs_local

import (
	"unicode/utf8"

	"go-harness/core/jobs"
)

// outputRing is the bounded output ring behind one job (dsh jobs-local
// OutputRing): chunks at absolute UTF-8 byte offsets, head eviction that
// never moves an assigned offset, and non-consuming reads from any offset.
// Not synchronized; the owning trackedTask's mutex guards it.
type outputRing struct {
	chunks   []jobs.JobChunk
	retained int64
	// total is the offset the next chunk starts at.
	total int64
	// earliest is the oldest retained byte (== total when empty).
	earliest int64
}

// append adds one chunk and trims the head to cap. Returns false for an
// empty chunk (nothing changed, no observer should wake).
func (r *outputRing) append(text, channel string, gapBefore bool, cap int64) bool {
	if text == "" {
		return false
	}
	n := int64(len(text))
	r.chunks = append(r.chunks, jobs.JobChunk{At: r.total, Text: text, Channel: channel, GapBefore: gapBefore})
	r.total += n
	r.retained += n
	r.trim(cap)
	return true
}

// trim drops retained head chunks until the ring fits cap; a single
// oversized chunk keeps only its UTF-8-safe tail with a gap marker.
func (r *outputRing) trim(cap int64) {
	for r.retained > cap && len(r.chunks) > 1 {
		r.retained -= int64(len(r.chunks[0].Text))
		r.chunks = r.chunks[1:]
	}
	if len(r.chunks) == 1 && int64(len(r.chunks[0].Text)) > cap {
		c := &r.chunks[0]
		start := len(c.Text) - int(cap)
		for start < len(c.Text) && !utf8.RuneStart(c.Text[start]) {
			start++
		}
		c.At += int64(start)
		c.Text = c.Text[start:]
		c.GapBefore = true
		r.retained = int64(len(c.Text))
	}
	if len(r.chunks) > 0 {
		r.earliest = r.chunks[0].At
	} else {
		r.earliest = r.total
	}
}

// readFrom returns retained chunks overlapping [from, total) as fresh
// copies, the resume offset, and whether bytes before them were evicted.
func (r *outputRing) readFrom(from int64) jobs.JobOutputRead {
	out := make([]jobs.JobChunk, 0, len(r.chunks))
	for _, c := range r.chunks {
		if c.At+int64(len(c.Text)) <= from {
			continue
		}
		out = append(out, c)
	}
	return jobs.JobOutputRead{Chunks: out, Next: r.total, Lossy: from < r.earliest}
}
