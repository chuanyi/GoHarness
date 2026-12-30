package fs

// The model-facing file tools read / write / edit (dsh 0.1.7
// @deepseek-ai/dsh-tool-fs read.ts / write.ts / edit.ts): dsh parameter
// names, output values, model-facing envelopes, and the presentationMeta
// the client read / diff cards render from (tool/result data.meta).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"go-harness/core/sandbox"
	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// Read caps (dsh tool-fs config defaults readLimit / readMaxLineLength /
// readMaxBytes).
const (
	readLimit         = 2000
	readMaxLineLength = 2000
	readMaxBytes      = 50 * 1024
	// binarySampleBytes is the prefix scanned for NUL bytes (dsh
	// BINARY_SAMPLE_BYTES).
	binarySampleBytes = 8 * 1024
	// diffBasisMaxBytes bounds the prior content a write keeps as its
	// diff basis; a larger file diffs as a whole-file create.
	diffBasisMaxBytes = 10 * 1024 * 1024
)

// Error codes the file tools add beyond types.go (dsh FsErrorCode).
const (
	CodeFsNotText       = "FS_NOT_TEXT"
	CodeFsEditNotFound  = "FS_EDIT_NOT_FOUND"
	CodeFsAmbiguousEdit = "FS_AMBIGUOUS_EDIT"
)

// FileTextLine is one numbered line of a read window (dsh FileTextLine).
type FileTextLine struct {
	Number int    `json:"number"`
	Text   string `json:"text"`
}

// readValue is the read tool's canonical value.
type readValue struct {
	Path       string         `json:"path"`
	Offset     int            `json:"offset"`
	Lines      []FileTextLine `json:"lines"`
	TotalLines int            `json:"totalLines"`
}

// writeValue is the write tool's canonical value; Before is nil for a
// created file.
type writeValue struct {
	Path      string  `json:"path"`
	Operation string  `json:"operation"`
	Before    *string `json:"before"`
	After     string  `json:"after"`
}

// editValue is the edit tool's canonical value.
type editValue struct {
	Path   string `json:"path"`
	Before string `json:"before"`
	After  string `json:"after"`
}

var (
	readParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
		`"file_path":{"type":"string","description":"Path to read, resolved by the filesystem backend."},` +
		`"offset":{"type":"number","description":"1-based first line to return. Defaults to 1."},` +
		`"limit":{"type":"number","description":"Maximum number of lines to return. Defaults to 2000."}},` +
		`"required":["file_path"]}`))
	writeParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
		`"file_path":{"type":"string","description":"Path to write, resolved by the filesystem backend."},` +
		`"content":{"type":"string","description":"Full UTF-8 text content to write."}},` +
		`"required":["file_path","content"]}`))
	editParams = losslessjson.MustUnmarshal([]byte(`{"type":"object","properties":{` +
		`"file_path":{"type":"string","description":"Path to edit, resolved by the filesystem backend."},` +
		`"old_string":{"type":"string","description":"Literal text to replace."},` +
		`"new_string":{"type":"string","description":"Literal replacement text. Use an empty string to delete the match."},` +
		`"replace_all":{"type":"boolean","description":"Replace all matches. Defaults to false; when false, old_string must appear exactly once."}},` +
		`"required":["file_path","old_string","new_string"]}`))
)

// Tool guidance sections (dsh tool:read / tool:write / tool:edit).
const (
	readGuidance  = "Use the read tool — not shell commands like cat — to inspect text files. Use offset and limit to continue reading large files."
	writeGuidance = "Read an existing file before overwriting it with write (the default fs-observation-policy requires it) and prefer edit for targeted changes."
	editGuidance  = "Read a file before editing it (the default fs-observation-policy requires it), unless you just created or edited it in this session."
)

// fileToolHooks are the plugin-bound seams the file tools drive.
type fileToolHooks struct {
	// sb is the filesystem sandbox controller (nil = unconfined).
	sb              *fsSandbox
	emitObserved    func(target FsTarget, observation FsObservation, agentID string)
	emitWriteIntent func(target FsTarget, agentID string, size int) *FsWriteIntent
	emitEditIntent  func(target FsTarget, agentID string, size int) (*FsVersion, error)
}

// params advertises the escalation fields on a mutating tool when the
// filesystem confines.
func (h fileToolHooks) params(base losslessjson.Value) losslessjson.Value {
	if h.sb.confining() {
		return withEscalationFields(base)
	}
	return base
}

// toValue turns a tool's value struct into its canonical lossless-JSON
// form (maps / json.Number), the shape every runtime consumer sees.
func toValue(v any) (losslessjson.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return losslessjson.Unmarshal(raw)
}

// decodeValue converts a canonical value (a Go struct from Execute, or
// its decoded JSON form after a round trip) into T.
func decodeValue[T any](value losslessjson.Value) (T, error) {
	var out T
	if v, ok := value.(T); ok {
		return v, nil
	}
	raw, err := losslessjson.Marshal(value)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}

func argObject(args losslessjson.Value) map[string]any {
	m, _ := args.(map[string]any)
	return m
}

// requiredString reads a required string argument.
func requiredString(m map[string]any, name string) (string, error) {
	s, ok := m[name].(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	return s, nil
}

// positiveIntArg reads an optional positive-integer argument (dsh
// parsePositiveInteger); absent returns def.
func positiveIntArg(m map[string]any, name string, def int) (int, error) {
	raw, present := m[name]
	if !present || raw == nil {
		return def, nil
	}
	n, ok := losslessjson.Int(raw)
	if !ok || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

// parseReadArgs is dsh parseReadArgs.
func parseReadArgs(args losslessjson.Value) (filePath string, offset, limit int, err error) {
	m := argObject(args)
	if filePath, err = requiredString(m, "file_path"); err != nil {
		return
	}
	if strings.TrimSpace(filePath) == "" {
		err = errors.New("file_path must be a non-empty string")
		return
	}
	if offset, err = positiveIntArg(m, "offset", 1); err != nil {
		return
	}
	if limit, err = positiveIntArg(m, "limit", readLimit); err != nil {
		return
	}
	if limit > readLimit {
		err = fmt.Errorf("limit must be less than or equal to %d", readLimit)
	}
	return
}

// statRegularFile is dsh statRegularFile: FS_NOT_FOUND for a missing
// path, FS_NOT_REGULAR_FILE for anything but a file.
func statRegularFile(abs, displayPath, verb string) (os.FileInfo, error) {
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errFs(CodeFsNotFound, fmt.Sprintf("cannot %s %q: not found", verb, displayPath), nil)
		}
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errFs(CodeFsNotRegularFile, fmt.Sprintf("cannot %s %q: not a regular file", verb, displayPath), nil)
	}
	return info, nil
}

// truncateLine is dsh truncateLine (length in characters).
func truncateLine(line string, maxLen int) string {
	if utf8.RuneCountInString(line) <= maxLen {
		return line
	}
	runes := []rune(line)
	return fmt.Sprintf("%s... (line truncated to %d chars)", string(runes[:maxLen]), maxLen)
}

// buildReadWindow streams r line by line (dsh buildWindow): lines before
// offset are counted, at most limit lines are kept, each is cut to
// maxLineLength characters, and the kept output stops at maxBytes.
func buildReadWindow(r io.Reader, offset, limit int, displayPath string) (lines []FileTextLine, total int, truncatedByBytes bool, err error) {
	br := bufio.NewReaderSize(r, 64*1024)
	// Keep at most (maxLineLength+1) characters of any one line.
	lineCap := (readMaxLineLength + 1) * utf8.UTFMax
	var buf []byte
	outBytes := 0
	consume := func() {
		total++
		if truncatedByBytes || total < offset || len(lines) >= limit {
			return
		}
		raw := strings.TrimSuffix(string(buf), "\r")
		text := truncateLine(strings.ToValidUTF8(raw, "�"), readMaxLineLength)
		size := len(text)
		if len(lines) > 0 {
			size++
		}
		if outBytes+size > readMaxBytes {
			truncatedByBytes = true
			return
		}
		outBytes += size
		lines = append(lines, FileTextLine{Number: total, Text: text})
	}
	pending := false
	for {
		chunk, rerr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			pending = true
			body := chunk
			nl := body[len(body)-1] == '\n'
			if nl {
				body = body[:len(body)-1]
			}
			if room := lineCap - len(buf); room > 0 {
				buf = append(buf, body[:min(room, len(body))]...)
			}
			if nl {
				consume()
				buf = buf[:0]
				pending = false
			}
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, 0, false, rerr
		}
	}
	if pending && len(buf) > 0 {
		consume()
	}
	if !truncatedByBytes && offset > total && (total != 0 || offset != 1) {
		return nil, 0, false, errFs(CodeFsNotFound,
			fmt.Sprintf("offset %d is out of range for %q (%d lines)", offset, displayPath, total), nil)
	}
	return lines, total, truncatedByBytes, nil
}

// formatReadOutput is dsh formatReadOutput.
func formatReadOutput(v readValue, truncatedByBytes bool) string {
	endLine := max(0, v.Offset-1)
	if len(v.Lines) > 0 {
		endLine = v.Lines[len(v.Lines)-1].Number
	}
	var footer string
	switch {
	case truncatedByBytes:
		footer = fmt.Sprintf("(Output capped. Showing lines %d-%d. Use offset=%d to continue.)", v.Offset, endLine, endLine+1)
	case endLine < v.TotalLines:
		footer = fmt.Sprintf("(Showing lines %d-%d of %d. Use offset=%d to continue.)", v.Offset, endLine, v.TotalLines, endLine+1)
	default:
		footer = fmt.Sprintf("(End of file - total %d lines)", v.TotalLines)
	}
	body := footer
	if len(v.Lines) > 0 {
		var b strings.Builder
		for i, l := range v.Lines {
			if i > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%d: %s", l.Number, l.Text)
		}
		body = b.String() + "\n\n" + footer
	}
	return fmt.Sprintf("<path>%s</path>\n<type>file</type>\n<content>\n%s\n</content>", v.Path, body)
}

// formatWriteOutput is dsh formatWriteOutput.
func formatWriteOutput(displayPath, operation string) string {
	verb := "Updated"
	if operation == "create" {
		verb = "Created"
	}
	return fmt.Sprintf("<path>%s</path>\n<type>file</type>\n<content>\n%s file\n</content>", displayPath, verb)
}

// formatEditOutput is dsh formatEditOutput.
func formatEditOutput(displayPath string, replaceAll bool) string {
	if replaceAll {
		return fmt.Sprintf("The file %s has been updated. All occurrences were successfully replaced.", displayPath)
	}
	return fmt.Sprintf("The file %s has been updated successfully.", displayPath)
}

// remediateFsError is dsh remediateFsError: tell the model how to
// recover from an observation-policy rejection.
func remediateFsError(err error, displayPath string) error {
	var fe *FsError
	if !errors.As(err, &fe) {
		return err
	}
	switch fe.Code {
	case CodeFsNotObserved:
		return errFs(fe.Code, fmt.Sprintf("cannot modify %q: file has not been read — read the file, then retry", displayPath), fe.Details)
	case CodeFsStaleVersion:
		return errFs(fe.Code, fe.Message+" — re-read the file, then retry", fe.Details)
	}
	return err
}

// normalizeLineEndings turns CRLF / lone CR into LF (dsh
// normalizeLineEndings).
func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// usesCRLF is dsh detectLineEndings: CRLF when CRLF line breaks
// outnumber bare LF ones.
func usesCRLF(s string) bool {
	crlf := strings.Count(s, "\r\n")
	return crlf > strings.Count(s, "\n")-crlf
}

// readDiffBasis is dsh readTextForDiff: the LF-normalized prior content
// of a regular text file, or nil when absent, too large, or not text.
func readDiffBasis(abs string) *string {
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() || info.Size() >= diffBasisMaxBytes {
		return nil
	}
	data, err := os.ReadFile(abs)
	if err != nil || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return nil
	}
	s := normalizeLineEndings(string(data))
	return &s
}

// hunkMeta renders diff hunks as presentationMeta rows.
func hunkMeta(path, before, after string) []any {
	diffs := ComputeHunkDiffs(path, before, after)
	out := make([]any, 0, len(diffs))
	for _, d := range diffs {
		var old any
		if d.OldText != nil {
			old = *d.OldText
		}
		out = append(out, map[string]any{"path": d.Path, "oldText": old, "newText": d.NewText})
	}
	return out
}

// registerDshFileTools registers read / write / edit.
func registerDshFileTools(reg func(*tools.ToolDefinition) error, l *Local, h fileToolHooks) error {
	if err := reg(&tools.ToolDefinition{
		Name:            "read",
		Description:     "Read a UTF-8 text file and return line-numbered content.",
		Parameters:      readParams,
		ConcurrencySafe: true,
		Execute: func(_ context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			filePath, offset, limit, err := parseReadArgs(args)
			if err != nil {
				return nil, err
			}
			call := l.ForCall(rc)
			target, err := call.Resolve(filePath)
			if err != nil {
				// Outside the workspace: a registered read-only root
				// (uploaded-file copies), or any path under a standing
				// danger-full-access mode (dsh fences mutations only).
				ro, ok := readOnlyTarget(filePath)
				if !ok {
					if !h.sb.confining() || h.sb.mode(rc.AgentID) != sandbox.ModeDangerFullAccess {
						return nil, err
					}
					_, _, ro, err = mutationTarget(call, filePath, sandbox.ModeDangerFullAccess, true)
					if err != nil {
						return nil, err
					}
				}
				target = ro
			}
			info, err := statRegularFile(target.TargetKey, target.DisplayPath, "read")
			if err != nil {
				return nil, err
			}
			f, err := os.Open(target.TargetKey)
			if err != nil {
				return nil, err
			}
			defer func() { _ = f.Close() }()
			head := make([]byte, binarySampleBytes)
			n, _ := io.ReadFull(f, head)
			if bytes.IndexByte(head[:n], 0) >= 0 {
				return nil, errFs(CodeFsNotText, fmt.Sprintf("cannot read %q: binary file", target.DisplayPath), nil)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			lines, total, _, err := buildReadWindow(f, offset, limit, target.DisplayPath)
			if err != nil {
				return nil, err
			}
			if lines == nil {
				lines = []FileTextLine{}
			}
			h.emitObserved(target, FsObservation{Kind: ObservationPresent, Version: statVersion(info)}, rc.AgentID)
			return toValue(readValue{Path: target.DisplayPath, Offset: offset, Lines: lines, TotalLines: total})
		},
		Render: func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
			v, err := decodeValue[readValue](value)
			if err != nil {
				return nil, err
			}
			_, _, limit, _ := parseReadArgs(args)
			endLine := max(0, v.Offset-1)
			if len(v.Lines) > 0 {
				endLine = v.Lines[len(v.Lines)-1].Number
			}
			truncated := len(v.Lines) < limit && endLine < v.TotalLines
			return []llm.ContentBlock{llm.NewTextBlock(formatReadOutput(v, truncated))}, nil
		},
		PresentationMeta: func(_, value losslessjson.Value) losslessjson.Value {
			v, err := decodeValue[readValue](value)
			if err != nil {
				return nil
			}
			lines := make([]any, 0, len(v.Lines))
			for _, l := range v.Lines {
				lines = append(lines, map[string]any{"number": l.Number, "text": l.Text})
			}
			meta := map[string]any{"path": v.Path, "offset": v.Offset, "lines": lines, "totalLines": v.TotalLines}
			if lang := readLangHintForPath(v.Path); lang != "" {
				meta["lang"] = lang
			}
			return meta
		},
	}); err != nil {
		return err
	}

	if err := reg(&tools.ToolDefinition{
		Name:             "write",
		Description:      "Create or fully replace a UTF-8 text file.",
		Parameters:       h.params(writeParams),
		ConcurrencySafe:  true,
		RequiresApproval: true, // 文件写入经审批门控（dsh user-approval surface）
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			m := argObject(args)
			filePath, err := requiredString(m, "file_path")
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(filePath) == "" {
				return nil, errors.New("file_path must be a non-empty string")
			}
			content, err := requiredString(m, "content")
			if err != nil {
				return nil, err
			}
			mode, confined, err := h.sb.resolveMode(ctx, "write", m, rc)
			if err != nil {
				return nil, err
			}
			call, rel, target, err := mutationTarget(l.ForCall(rc), filePath, mode, confined)
			if err != nil {
				return nil, err
			}
			before := readDiffBasis(target.TargetKey)
			_, statErr := os.Stat(target.TargetKey)
			operation := "update"
			if os.IsNotExist(statErr) {
				operation = "create"
			}
			intent := h.emitWriteIntent(target, rc.AgentID, len(content))
			if err := call.Write(ctx, rel, []byte(content), *intent); err != nil {
				return nil, remediateFsError(err, target.DisplayPath)
			}
			info, _ := call.Stat(ctx, rel)
			h.emitObserved(target, FsObservation{Kind: ObservationPresent, Version: info.Info.Version}, rc.AgentID)
			if operation == "create" {
				before = nil
			}
			return toValue(writeValue{Path: target.DisplayPath, Operation: operation, Before: before, After: normalizeLineEndings(content)})
		},
		Render: func(_, value losslessjson.Value) ([]llm.ContentBlock, error) {
			v, err := decodeValue[writeValue](value)
			if err != nil {
				return nil, err
			}
			return []llm.ContentBlock{llm.NewTextBlock(formatWriteOutput(v.Path, v.Operation))}, nil
		},
		PresentationMeta: func(args, value losslessjson.Value) losslessjson.Value {
			v, err := decodeValue[writeValue](value)
			if err != nil {
				return nil
			}
			diffs := []any{}
			if v.Before != nil {
				path, _ := argObject(args)["file_path"].(string)
				diffs = hunkMeta(path, *v.Before, v.After)
			}
			return map[string]any{"operation": v.Operation, "diffs": diffs}
		},
	}); err != nil {
		return err
	}

	return reg(&tools.ToolDefinition{
		Name:             "edit",
		Description:      "Edit an existing UTF-8 text file by replacing literal text.",
		Parameters:       h.params(editParams),
		ConcurrencySafe:  true,
		RequiresApproval: true,
		Execute: func(ctx context.Context, args losslessjson.Value, rc tools.RunContext) (losslessjson.Value, error) {
			m := argObject(args)
			filePath, err := requiredString(m, "file_path")
			if err != nil {
				return nil, err
			}
			oldString, err := requiredString(m, "old_string")
			if err != nil {
				return nil, err
			}
			newString, err := requiredString(m, "new_string")
			if err != nil {
				return nil, err
			}
			replaceAll, _ := m["replace_all"].(bool)
			switch {
			case strings.TrimSpace(filePath) == "":
				return nil, errors.New("file_path must be a non-empty string")
			case oldString == "":
				return nil, errors.New("old_string must be a non-empty string")
			case oldString == newString:
				return nil, errors.New("old_string and new_string must differ")
			}
			mode, confined, err := h.sb.resolveMode(ctx, "edit", m, rc)
			if err != nil {
				return nil, err
			}
			call, rel, target, err := mutationTarget(l.ForCall(rc), filePath, mode, confined)
			if err != nil {
				return nil, err
			}
			// fs/edit-intent: the policy supplies the expected version or
			// vetoes (FS_NOT_OBSERVED / FS_NOT_FOUND) before any I/O.
			expected, err := h.emitEditIntent(target, rc.AgentID, 0)
			if err != nil {
				return nil, remediateFsError(err, target.DisplayPath)
			}
			info, err := statRegularFile(target.TargetKey, target.DisplayPath, "edit")
			if err != nil {
				return nil, remediateFsError(err, target.DisplayPath)
			}
			version := statVersion(info)
			if expected != nil && *expected != version {
				// Checked before matching so a changed file reports stale,
				// not a match failure against newer content.
				return nil, remediateFsError(errFs(CodeFsStaleVersion,
					fmt.Sprintf("cannot edit %q: file changed since it was read", target.DisplayPath), nil), target.DisplayPath)
			}
			data, err := os.ReadFile(target.TargetKey)
			if err != nil {
				return nil, err
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return nil, errFs(CodeFsNotText, fmt.Sprintf("cannot edit %q: binary file", target.DisplayPath), nil)
			}
			if !utf8.Valid(data) {
				return nil, errFs(CodeFsNotText, fmt.Sprintf("cannot edit %q: invalid UTF-8 text", target.DisplayPath), nil)
			}
			raw := string(data)
			before := normalizeLineEndings(raw)
			oldNorm, newNorm := normalizeLineEndings(oldString), normalizeLineEndings(newString)
			count := strings.Count(before, oldNorm)
			if count == 0 {
				return nil, errFs(CodeFsEditNotFound, fmt.Sprintf("old_string was not found in %q", target.DisplayPath), nil)
			}
			if !replaceAll && count > 1 {
				return nil, errFs(CodeFsAmbiguousEdit, fmt.Sprintf("old_string matched %d times in %q; provide a more specific old_string or set replace_all to true", count, target.DisplayPath), nil)
			}
			after := strings.ReplaceAll(before, oldNorm, newNorm)
			out := after
			if usesCRLF(raw) {
				out = strings.ReplaceAll(after, "\n", "\r\n")
			}
			intent := FsWriteIntent{Kind: IntentReplaceIfVersion, Version: version}
			if err := call.Write(ctx, rel, []byte(out), intent); err != nil {
				return nil, remediateFsError(err, target.DisplayPath)
			}
			info2, _ := call.Stat(ctx, rel)
			h.emitObserved(target, FsObservation{Kind: ObservationPresent, Version: info2.Info.Version}, rc.AgentID)
			return toValue(editValue{Path: target.DisplayPath, Before: before, After: after})
		},
		Render: func(args, value losslessjson.Value) ([]llm.ContentBlock, error) {
			v, err := decodeValue[editValue](value)
			if err != nil {
				return nil, err
			}
			replaceAll, _ := argObject(args)["replace_all"].(bool)
			return []llm.ContentBlock{llm.NewTextBlock(formatEditOutput(v.Path, replaceAll))}, nil
		},
		PresentationMeta: func(args, value losslessjson.Value) losslessjson.Value {
			v, err := decodeValue[editValue](value)
			if err != nil {
				return nil
			}
			path, _ := argObject(args)["file_path"].(string)
			return map[string]any{"diffs": hunkMeta(path, v.Before, v.After)}
		},
	})
}
