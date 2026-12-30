package toolfssearch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"gocordis/cordis"

	"go-harness/host/subprocess"
)

// SearchError codes — dsh verbatim. Consumers grep for the literal
// string in the wire JSON value's `error.code` field; drift here
// breaks every consumer.
const (
	CodeInvalidPattern = "SEARCH_INVALID_PATTERN"
	CodeFailed         = "SEARCH_FAILED"
	CodeRawOutputOver  = "SEARCH_RAW_OUTPUT_OVERFLOW"
	CodeAborted        = "SEARCH_ABORTED"
	CodeUnsupported    = "SEARCH_UNSUPPORTED_PLATFORM"
)

// MaxTimerDelayMs mirrors dsh MAX_TIMER_DELAY_MS — graceful
// subprocess terminate-escalation cannot exceed this cap.
const MaxTimerDelayMs int64 = 2147483647 // 2^31 - 1 (Int32 max)

// Defaults mirror dsh tool-jobs Config defaults.
const (
	DefaultSampleOverCapGlobResults = false
	DefaultGlobMaxResults           = 100
	DefaultGrepMaxMatches           = 250
	DefaultGrepMaxLineBytes         = 2000
	DefaultRawOutputMaxBytes        = 20_000_000
	DefaultGraceMs                  = 3000
	DefaultStderrMaxBytes           = 65536
	DefaultTimeoutMs                = 30000
	DefaultSearchMetaMaxBytes       = 65536
)

// SearchError is the structured failure shape. dsh parity — the wire
// `error.code` field is one of the Code* constants above.
type SearchError struct {
	Code    string
	Message string
}

func (e *SearchError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Code
}

// Config — dsh verbatim (no Go adaptation needed; dsh uses
// schemastery, Go uses struct fields with defaults). All numeric
// fields are int64 to match cordis's YAML decoding (which yields
// int64 for numbers); positive-int invariants are validated in
// validateConfig.
type Config struct {
	SampleOverCapGlobResults bool
	GlobMaxResults           int64
	GrepMaxMatches           int64
	GrepMaxLineBytes         int64
	RawOutputMaxBytes        int64
	GraceMs                  int64
	StderrMaxBytes           int64
	TimeoutMs                int64
	SearchMetaMaxBytes       int64
}

// DefaultConfig returns the dsh-default values.
func DefaultConfig() Config {
	return Config{
		SampleOverCapGlobResults: DefaultSampleOverCapGlobResults,
		GlobMaxResults:           DefaultGlobMaxResults,
		GrepMaxMatches:           DefaultGrepMaxMatches,
		GrepMaxLineBytes:         DefaultGrepMaxLineBytes,
		RawOutputMaxBytes:        DefaultRawOutputMaxBytes,
		GraceMs:                  DefaultGraceMs,
		StderrMaxBytes:           DefaultStderrMaxBytes,
		TimeoutMs:                DefaultTimeoutMs,
		SearchMetaMaxBytes:       DefaultSearchMetaMaxBytes,
	}
}

// resolveConfig decodes the loader config map (cordis.yml).
func resolveConfig(cfg any) Config {
	c := DefaultConfig()
	if m, ok := cfg.(map[string]any); ok {
		if v, ok := m["sampleOverCapGlobResults"].(bool); ok {
			c.SampleOverCapGlobResults = v
		}
		if v, ok := m["globMaxResults"].(int64); ok && v > 0 {
			c.GlobMaxResults = v
		} else if v, ok := m["globMaxResults"].(int); ok && v > 0 {
			c.GlobMaxResults = int64(v)
		}
		if v, ok := m["grepMaxMatches"].(int64); ok && v > 0 {
			c.GrepMaxMatches = v
		} else if v, ok := m["grepMaxMatches"].(int); ok && v > 0 {
			c.GrepMaxMatches = int64(v)
		}
		if v, ok := m["grepMaxLineBytes"].(int64); ok && v > 0 {
			c.GrepMaxLineBytes = v
		} else if v, ok := m["grepMaxLineBytes"].(int); ok && v > 0 {
			c.GrepMaxLineBytes = int64(v)
		}
		if v, ok := m["rawOutputMaxBytes"].(int64); ok && v > 0 {
			c.RawOutputMaxBytes = v
		} else if v, ok := m["rawOutputMaxBytes"].(int); ok && v > 0 {
			c.RawOutputMaxBytes = int64(v)
		}
		if v, ok := m["graceMs"].(int64); ok && v > 0 {
			c.GraceMs = v
		} else if v, ok := m["graceMs"].(int); ok && v > 0 {
			c.GraceMs = int64(v)
		}
		if v, ok := m["stderrMaxBytes"].(int64); ok && v > 0 {
			c.StderrMaxBytes = v
		} else if v, ok := m["stderrMaxBytes"].(int); ok && v > 0 {
			c.StderrMaxBytes = int64(v)
		}
		if v, ok := m["timeoutMs"].(int64); ok && v > 0 {
			c.TimeoutMs = v
		} else if v, ok := m["timeoutMs"].(int); ok && v > 0 {
			c.TimeoutMs = int64(v)
		}
		if v, ok := m["searchMetaMaxBytes"].(int64); ok && v > 0 {
			c.SearchMetaMaxBytes = v
		} else if v, ok := m["searchMetaMaxBytes"].(int); ok && v > 0 {
			c.SearchMetaMaxBytes = int64(v)
		}
	}
	return c
}

// validateConfig pins the dsh positive-int invariants.
func validateConfig(c Config) error {
	if c.GlobMaxResults <= 0 {
		return errors.New("tool-fs-search: globMaxResults must be > 0")
	}
	if c.GrepMaxMatches <= 0 {
		return errors.New("tool-fs-search: grepMaxMatches must be > 0")
	}
	if c.GrepMaxLineBytes <= 0 {
		return errors.New("tool-fs-search: grepMaxLineBytes must be > 0")
	}
	if c.RawOutputMaxBytes <= 0 {
		return errors.New("tool-fs-search: rawOutputMaxBytes must be > 0")
	}
	if c.StderrMaxBytes <= 0 {
		return errors.New("tool-fs-search: stderrMaxBytes must be > 0")
	}
	if c.TimeoutMs <= 0 {
		return errors.New("tool-fs-search: timeoutMs must be > 0")
	}
	if c.GraceMs <= 0 {
		return errors.New("tool-fs-search: graceMs must be > 0")
	}
	if c.GraceMs > MaxTimerDelayMs {
		return fmt.Errorf("tool-fs-search: graceMs (%d) > MaxTimerDelayMs (%d)", c.GraceMs, MaxTimerDelayMs)
	}
	if c.SearchMetaMaxBytes <= 0 {
		return errors.New("tool-fs-search: searchMetaMaxBytes must be > 0")
	}
	return nil
}

// runResult captures the post-spawn outcome. dsh src/search-core.ts
// has separate `Outcome` + `Run`; we collapse them for Go brevity.
type runResult struct {
	ExitCode    *int
	Signal      string
	Stdout      []byte
	Stderr      []byte
	StdoutLossy bool
}

// RipgrepSpawner abstracts the subprocess seam for testability.
// Production uses the live subprocess.Runtime; tests inject a fake.
type RipgrepSpawner interface {
	Spawn(ctx context.Context, rgPath string, argvExtra []string, cwd string, cfg Config, signal context.Context) (runResult, error)
}

// runRipgrep spawns ripgrep with the dsh-verbatim argv shape:
//
//	[rgPath, "--no-config", ...argvExtra, "--", target]
//
// The `--` separator is mandatory: a `path: "-evil"` would otherwise
// be parsed as an unknown flag, and (for the glob tool, which has no
// explicit regex PATTERN) a non-`-`-prefixed path is also rg's
// positional PATTERN. By putting the target behind `--` the model can
// hand us any string and rg will treat it as a search root, never as
// a regex or flag.
//
// Cwd: rc.Session.Header().Cwd (session cwd) or process.cwd().
// Bounded collect on stdout/stderr; lossy collection fails as
// SEARCH_RAW_OUTPUT_OVERFLOW. Exit-code classification runs on
// settle.
//
// argvExtra is the dsh `userArgs` — model-controlled flag values
// (e.g. --regexp=…, --glob=…). They ride as plain argv elements;
// no shell layer.
func runRipgrep(
	ctx context.Context,
	rgPath string,
	argvExtra []string,
	target string,
	cfg Config,
	cwd string,
	signal context.Context,
	spawner RipgrepSpawner,
) (runResult, error) {
	argv := make([]string, 0, len(argvExtra)+4)
	argv = append(argv, rgPath, "--no-config")
	argv = append(argv, argvExtra...)
	if target != "" {
		argv = append(argv, "--", target)
	}
	if cwd == "" {
		cwd, _ = osGetwd()
	}
	return spawner.Spawn(ctx, rgPath, argv, cwd, cfg, signal)
}

// rgSpawner is the production RipgrepSpawner (subprocess seam).
type rgSpawner struct {
	runtime subprocess.Runtime
}

func newRgSpawner(ctx *cordis.Context) (RipgrepSpawner, error) {
	if r, ok := cordis.GetAs[subprocess.Runtime](ctx, "subprocess"); ok {
		return &rgSpawner{runtime: r}, nil
	}
	return nil, errors.New("tool-fs-search: subprocess service missing")
}

func (s *rgSpawner) Spawn(ctx context.Context, rgPath string, argv []string, cwd string, cfg Config, signal context.Context) (runResult, error) {
	// argv[0] is rgPath; the subprocess seam uses runtime resolution,
	// but we pass the absolute path to skip PATH lookup (matches dsh's
	// "no PATH lookup" invariant).
	handle, err := s.runtime.Spawn(subprocess.SpawnSpec{
		Argv:    argv,
		Cwd:     cwd,
		GraceMs: int(cfg.GraceMs),
		Signal:  signal,
		Stdio: subprocess.Stdio{
			Stdin: subprocess.StdinDisposition{Mode: subprocess.StdinIgnore},
			Stdout: subprocess.OutputDisposition{
				Mode:    subprocess.OutputCollect,
				Collect: subprocess.CollectSpec{MaxBytes: int(cfg.RawOutputMaxBytes)},
			},
			Stderr: subprocess.OutputDisposition{
				Mode:    subprocess.OutputCollect,
				Collect: subprocess.CollectSpec{MaxBytes: int(cfg.StderrMaxBytes)},
			},
		},
	})
	if err != nil {
		// Pre-aborted spawn is reported as ABORTED (matches dsh).
		if signal != nil && signal.Err() != nil {
			return runResult{}, &SearchError{Code: CodeAborted, Message: signal.Err().Error()}
		}
		return runResult{}, &SearchError{Code: CodeFailed, Message: fmt.Sprintf("spawn: %v", err)}
	}
	// Wait for settlement.
	outcome := <-handle.Done()
	out := handle.Collected()
	stdoutRead := out.Stdout.ReadFrom(0)
	stderrRead := out.Stderr.ReadFrom(0)
	res := runResult{
		Stdout:      []byte(stdoutRead.Text),
		Stderr:      []byte(stderrRead.Text),
		StdoutLossy: stdoutRead.Lossy,
	}
	if outcome.ExitCode != nil {
		ec := *outcome.ExitCode
		res.ExitCode = &ec
	}
	res.Signal = outcome.Signal
	return res, nil
}

// classify maps rg exit + stderr + signal to a dsh SearchError or nil.
// 0 = success-with-results; 1 = success-with-zero-matches;
// 2 = failure (regex parse error → INVALID_PATTERN; other → FAILED);
// signal or null exit → FAILED; lossy stdout → RAW_OUTPUT_OVERFLOW.
func classify(res runResult) *SearchError {
	if res.StdoutLossy {
		return &SearchError{Code: CodeRawOutputOver, Message: "ripgrep stdout exceeded rawOutputMaxBytes"}
	}
	if res.Signal != "" {
		return &SearchError{Code: CodeFailed, Message: fmt.Sprintf("ripgrep killed by signal %s", res.Signal)}
	}
	if res.ExitCode == nil {
		return &SearchError{Code: CodeFailed, Message: "ripgrep exited without status"}
	}
	ec := *res.ExitCode
	switch ec {
	case 0, 1:
		return nil
	case 2:
		if isRegexParseError(res.Stderr) {
			return &SearchError{Code: CodeInvalidPattern, Message: tailExcerpt(res.Stderr, 200)}
		}
		return &SearchError{Code: CodeFailed, Message: tailExcerpt(res.Stderr, 200)}
	default:
		return &SearchError{Code: CodeFailed, Message: tailExcerpt(res.Stderr, 200)}
	}
}

var rgParseErrPattern = regexp.MustCompile(`(?i)(regex parse error|error parsing glob|error parsing regex)`)

func isRegexParseError(stderr []byte) bool {
	return rgParseErrPattern.Match(stderr)
}

// toWorkdirRelative makes an absolute path workdir-relative for
// display. Returns "." when the path equals the workdir.
func toWorkdirRelative(target, workdir string) string {
	if target == "" {
		return "."
	}
	rel, err := filepath.Rel(workdir, target)
	if err != nil || rel == "" {
		return target
	}
	if rel == "." {
		return "."
	}
	return rel
}

// previewLine truncates a single matched line to maxBytes, breaking
// at a UTF-8 rune boundary. Replaces the tail with "…" when the
// input exceeded the cap. dsh `previewLine` semantics.
func previewLine(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return strings.TrimRight(s, "\r\n")
	}
	// Walk rune boundaries until we hit maxBytes - 1 (for the "…").
	cut := maxBytes - 1
	if cut < 1 {
		cut = 1
	}
	for i := 0; i < len(s); {
		_, size := utf8.DecodeRuneInString(s[i:])
		if i+size > cut {
			return s[:i] + "…"
		}
		i += size
	}
	return s[:cut] + "…"
}

// tailExcerpt returns the last n bytes of b as a string, suitable
// for inclusion in a SearchError message.
func tailExcerpt(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[len(b)-n:])
}

// osGetwd wraps os.Getwd (kept as a thin indirection so tests can
// override if needed; production callers go through it).
func osGetwd() (string, error) {
	return os.Getwd()
}

// jsonRecord is one rg --json output line (matches dsh's parsed
// shape). dsh src/grep.ts:parseGrepMatches deserializes these into
// GrepMatch. We model the subset we need: match-type records.
type rgJsonRecord struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		LineNumber int `json:"line_number"`
		Lines      struct {
			Text string `json:"text"`
		} `json:"lines"`
	} `json:"data"`
}

// GrepMatch is the wire-shape match entry produced by the grep
// tool. dsh parity (subset of the full match fields).
type GrepMatch struct {
	Path       string `json:"path"`
	LineNumber int    `json:"lineNumber"`
	Line       string `json:"line"`
}

// parseGrepMatches walks the rg --json line stream and extracts
// matches. Lines that aren't valid JSON or aren't `match` type are
// silently skipped (rg may emit `begin`/`end`/`summary` lines).
func parseGrepMatches(raw []byte) []GrepMatch {
	var out []GrepMatch
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // up to 16 MiB lines
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec rgJsonRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if rec.Type != "match" {
			continue
		}
		out = append(out, GrepMatch{
			Path:       rec.Data.Path.Text,
			LineNumber: rec.Data.LineNumber,
			Line:       strings.TrimRight(rec.Data.Lines.Text, "\r\n"),
		})
	}
	return out
}
