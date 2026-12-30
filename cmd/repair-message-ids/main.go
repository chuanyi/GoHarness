// Command repair-message-ids rewrites duplicate durable message ids in
// persisted session logs.
//
// Why this exists: message ids used to come from process-global counters
// (`w_%d` in the session-controller, `msg_%d` in the agent loop). Those
// counters reset to zero when the host restarts, so a session that spanned
// a restart got ids that already existed earlier in its own log:
//
//	seq=449  assistant/message  id="msg_4"  ┐ collide
//	seq=1220 tool/result        id="msg_4"  ┘
//	seq=4    user/message       id="w_2"    ┐ collide
//	seq=875  user/message       id="w_2"    ┘
//
// The browser keys each conversation node by message id, so the second
// occurrence collapses onto the first and the restored transcript
// truncates from that point on. The mint sites are fixed (both now use
// UUIDv4, matching dsh's randomUUID), but logs written before the fix
// still carry the collisions — this command repairs them in place.
//
// The repair keeps the FIRST occurrence's id and mints a fresh UUIDv4 for
// every later duplicate. Lines that need no change are copied through
// byte-for-byte, so packed chunk rows and every other event are untouched.
//
// Usage:
//
//	repair-message-ids                 # dry run over the default dir
//	repair-message-ids -apply          # rewrite, backing each file up first
//	repair-message-ids -dir DIR -apply
//
// Stop the harness before running with -apply: a live checkpoint rewrites
// the whole log from memory and would clobber the repair.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/klauspost/compress/zstd"

	"go-harness/util/losslessjson"
)

func main() {
	home, _ := os.UserHomeDir()
	dir := flag.String("dir", filepath.Join(home, ".go-harness", "sessions"), "session log directory")
	apply := flag.Bool("apply", false, "rewrite the files (default: dry run, report only)")
	flag.Parse()

	paths, err := filepath.Glob(filepath.Join(*dir, "*.jsonl.zst"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "glob: %v\n", err)
		os.Exit(1)
	}
	if len(paths) == 0 {
		fmt.Printf("no session logs under %s\n", *dir)
		return
	}
	sort.Strings(paths)

	if !*apply {
		fmt.Println("DRY RUN — no file is modified. Re-run with -apply to rewrite.")
	} else {
		fmt.Println("APPLY — stop the harness first; a live checkpoint would clobber the repair.")
	}
	fmt.Printf("scanning %s (%d logs)\n", *dir, len(paths))

	totalFiles, totalFixed := 0, 0
	for _, path := range paths {
		fixed, err := repair(path, *apply)
		if err != nil {
			fmt.Printf("\n== %s\n   ERROR: %v\n", filepath.Base(path), err)
			continue
		}
		fmt.Printf("\n== %s\n", filepath.Base(path))
		if len(fixed) == 0 {
			fmt.Println("   no duplicate message ids")
			continue
		}
		totalFiles++
		totalFixed += len(fixed)
		for _, f := range fixed {
			fmt.Printf("   seq=%-5d %-18s %s -> %s\n", f.seq, f.typ, f.oldID, f.newID)
		}
	}

	fmt.Printf("\n%d duplicate id(s) across %d log(s)\n", totalFixed, totalFiles)
	if totalFixed > 0 && !*apply {
		fmt.Println("re-run with -apply to rewrite")
	}
}

// fix records one rewritten id, for the report.
type fix struct {
	seq          int64
	typ          string
	oldID, newID string
}

// repair rewrites duplicate message ids in one log. It returns what it
// changed (or would change, when apply is false).
func repair(path string, apply bool) ([]fix, error) {
	header, lines, err := readLines(path)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(lines))
	var fixes []fix
	changed := false
	for i, raw := range lines {
		var env struct {
			Seq  int64           `json:"seq"`
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			// A line we cannot parse is left exactly as it is.
			continue
		}
		id, ok := readMessageID(env.Type, env.Data)
		if !ok || id == "" {
			continue
		}
		if !seen[id] {
			seen[id] = true
			continue
		}
		// Duplicate: keep the first occurrence, re-mint this one.
		newID := newMessageID(id)
		for seen[newID] {
			newID = newMessageID(id)
		}
		seen[newID] = true
		rewritten, err := rewriteMessageID(raw, env.Type, newID)
		if err != nil {
			return nil, fmt.Errorf("seq %d: %w", env.Seq, err)
		}
		lines[i] = rewritten
		changed = true
		fixes = append(fixes, fix{seq: env.Seq, typ: env.Type, oldID: id, newID: newID})
	}

	if !changed || !apply {
		return fixes, nil
	}

	backup := fmt.Sprintf("%s.bak-%s", path, time.Now().Format("20060102-150405"))
	if err := copyFile(path, backup); err != nil {
		return nil, fmt.Errorf("backup: %w", err)
	}
	if err := writeLines(path, header, lines); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	// Read the result back: the repair must not have broken the log.
	if _, verify, err := readLines(path); err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	} else if len(verify) != len(lines) {
		return nil, fmt.Errorf("verify: %d lines after write, want %d", len(verify), len(lines))
	}
	return fixes, nil
}

// readMessageID extracts the durable message id an event carries, if any.
// Note the two shapes: user/message holds it at the top level, while
// assistant/message and tool/result nest it under `message`. Nothing else
// is touched — in particular tool-call block ids and tool/result callId
// correlate a call with its result and must survive verbatim.
func readMessageID(typ string, data json.RawMessage) (string, bool) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return "", false
	}
	switch typ {
	case "user/message":
		s, ok := m["id"].(string)
		return s, ok
	case "assistant/message", "tool/result":
		inner, ok := m["message"].(map[string]any)
		if !ok {
			return "", false
		}
		s, ok := inner["id"].(string)
		return s, ok
	}
	return "", false
}

// rewriteMessageID returns the event line with its message id replaced.
// The line round-trips through the lossless-JSON policy, the same decode
// the session log itself uses, so json.Number literals survive exactly.
func rewriteMessageID(raw []byte, typ, newID string) ([]byte, error) {
	v, err := losslessjson.Unmarshal(raw)
	if err != nil {
		return nil, err
	}
	env, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("event line is not a JSON object")
	}
	data, ok := env["data"].(map[string]any)
	if !ok {
		return nil, errors.New("event data is not a JSON object")
	}
	switch typ {
	case "user/message":
		data["id"] = newID
	case "assistant/message", "tool/result":
		inner, ok := data["message"].(map[string]any)
		if !ok {
			return nil, errors.New("message field is not a JSON object")
		}
		inner["id"] = newID
	default:
		return nil, fmt.Errorf("unexpected event type %q", typ)
	}
	return losslessjson.Marshal(env)
}

// newMessageID mints a replacement id keeping the original's prefix, so a
// repaired log still reads as `w_…` for browser prompts and `msg_…` for
// loop-minted messages. Shape matches the live mint sites: prefix + UUIDv4.
func newMessageID(old string) string {
	prefix := "msg"
	if len(old) > 0 {
		for i := 0; i < len(old); i++ {
			if old[i] == '_' {
				prefix = old[:i]
				break
			}
		}
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return prefix + "_" + hex.EncodeToString(b[:])
}

// readLines returns the header line and every event line of a log, as raw
// bytes. Lines the repair does not touch are written back unchanged.
func readLines(path string) (header []byte, lines [][]byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return nil, nil, err
	}
	defer zr.Close()

	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 0, 1<<20), 1<<22)
	first := true
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		cp := append([]byte(nil), line...)
		if first {
			header = cp
			first = false
			continue
		}
		lines = append(lines, cp)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if first {
		return nil, nil, errors.New("empty log file")
	}
	return header, lines, nil
}

// writeLines rewrites the log atomically (temp + rename), matching the
// durability shape session-persistence uses.
func writeLines(path string, header []byte, lines [][]byte) error {
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(zw, "%s\n", header); err != nil {
		return err
	}
	for _, line := range lines {
		if _, err = fmt.Fprintf(zw, "%s\n", line); err != nil {
			return err
		}
	}
	if err = zw.Close(); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
