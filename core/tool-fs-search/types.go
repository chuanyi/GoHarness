package toolfssearch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"go-harness/util/losslessjson"
)

// runContextLite is a minimal projection of tools.RunContext that
// the search tools need (workdir + cancellation signal). Decoupling
// from the full RunContext lets tests pass a fixture without
// instantiating a session store + agent registry.
type runContextLite struct {
	Workdir string
	Signal  context.Context
}

// globInput / grepInput are the parsed model payloads. Kept
// package-private; the closure shapes drive validation.
type globInput struct {
	Pattern string
	Path    string
}

type grepInput struct {
	Pattern string
	Path    string
	Include string
}

// sampleResult is the closure return shape for glob + grep. Value
// is the canonical lossless JSON value (dsh parity).
type sampleResult struct {
	Value losslessjson.Value
}

// splitLines slices bytes on \n, trimming trailing \r. Empty lines
// are preserved (caller filters if needed). Used for rg
// --files-with-matches output (one path per line).
func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	raw := strings.Split(string(b), "\n")
	out := make([]string, 0, len(raw))
	for _, line := range raw {
		line = strings.TrimRight(line, "\r")
		out = append(out, line)
	}
	return out
}

// joinAbs resolves a relative path against the search target (or
// the workdir when target is "."). rg --files-with-matches emits
// paths relative to the search root, so we always anchor.
func joinAbs(target, rel string) string {
	if filepath.IsAbs(rel) {
		return rel
	}
	if target == "" || target == "." {
		return rel
	}
	return filepath.Join(target, rel)
}

// wrapUnsupported wraps the resolve-time unsupported error into a
// SearchError so the tools surface a uniform wire shape (vs. a
// raw Go error).
func wrapUnsupported(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrUnsupported) {
		return &SearchError{Code: CodeUnsupported, Message: err.Error()}
	}
	return err
}
