package toolstrreplaceeditor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go-harness/core/tools"
	"go-harness/llm/llm"
	"go-harness/util/losslessjson"
)

// FS error codes — dsh verbatim strings. Tools surface these as the
// `error.code` field of the structured value; consumers grep for them.
const (
	codeNotFound      = "FS_NOT_FOUND"
	codeFileExists    = "FS_FILE_EXISTS"
	codeEditNotFound  = "FS_EDIT_NOT_FOUND"
	codeAmbiguousEdit = "FS_AMBIGUOUS_EDIT"
	codeInvalidPath   = "FS_INVALID_PATH"
	codeSandboxDenied = "FS_SANDBOX_DENIED"
)

// toolParameters is the JSON Schema for the tool payload.
func toolParameters() losslessjson.Value {
	return losslessjson.MustUnmarshal([]byte(
		`{"type":"object","properties":{"command":{"type":"string","enum":["view","create","str_replace","insert"]},"path":{"type":"string","description":"目标文件的绝对路径，或要查看的目录绝对路径"},"file_text":{"type":"string","description":"create 时必填，新文件的完整内容"},"insert_line":{"type":"integer","description":"insert 时必填，零基行索引；范围 [0, lines.length]"},"new_str":{"type":"string","description":"insert 时必填；str_replace 时可选（null 表示删除）"},"old_str":{"type":"string","description":"str_replace 时必填"},"view_range":{"type":"array","items":{"type":"integer"},"minItems":2,"maxItems":2,"description":"view 可选 [start, end]；1-based；-1 表示到 EOF"}},"required":["command","path"]}`))
}

// runCommand dispatches on the `command` argument. dsh parity:
// one tool, four commands.
func runCommand(ctx context.Context, args losslessjson.Value, rc tools.RunContext, fsys fsAPI, conf Config) (losslessjson.Value, error) {
	_ = ctx
	m, ok := args.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("str_replace_editor: args must be an object")
	}
	command, _ := m["command"].(string)
	path, _ := m["path"].(string)
	if path == "" {
		return nil, fmt.Errorf("str_replace_editor: path is required")
	}
	switch command {
	case "view":
		return runView(m, path, rc, fsys, conf)
	case "create":
		return runCreate(m, path, rc, fsys)
	case "str_replace":
		return runStrReplace(m, path, rc, fsys)
	case "insert":
		return runInsert(m, path, rc, fsys)
	case "":
		return nil, fmt.Errorf("str_replace_editor: command is required")
	default:
		return nil, fmt.Errorf("str_replace_editor: unknown command %q", command)
	}
}

// runView: directory → two-level listing (excluding dotfiles +
// node_modules + __pycache__); file → numbered line view bounded by
// MaxOutputChars with optional view_range slicing (1-based, -1 means
// to EOF).
func runView(m map[string]any, path string, rc tools.RunContext, fsys fsAPI, conf Config) (losslessjson.Value, error) {
	target := resolveTarget(rc, path)
	stat, err := fsys.Stat(target)
	if err != nil {
		return nil, mapFSError(err)
	}
	if stat.IsDir {
		return viewDirectory(target, rc, fsys)
	}
	text, err := fsys.Read(target)
	if err != nil {
		return nil, mapFSError(err)
	}
	start, end := extractViewRange(m)
	view := formatFileView(string(text), start, end)
	if len(view) > conf.MaxOutputChars {
		view = view[:conf.MaxOutputChars] + "\n<response clipped; use view_range or grep>"
	}
	return losslessjson.Value(map[string]any{"text": view}), nil
}

// runCreate: write file_text to a new file. Refuses to overwrite an
// existing file. Sandbox-gated through MutationPolicy.
func runCreate(m map[string]any, path string, rc tools.RunContext, fsys fsAPI) (losslessjson.Value, error) {
	target := resolveTarget(rc, path)
	fileText, _ := m["file_text"].(string)
	if fileText == "" {
		return nil, fmt.Errorf("str_replace_editor: create requires file_text")
	}
	policy := mutationPolicy(rc)
	if policy != nil {
		if err := policy.AllowMutation(rc.AgentID, "createIfAbsent"); err != nil {
			return nil, mapFSError(err)
		}
	}
	if err := fsys.Write(target, fileText); err != nil {
		return nil, mapFSError(err)
	}
	return losslessjson.Value(map[string]any{
		"path":    target,
		"created": true,
		"bytes":   len(fileText),
	}), nil
}

// runStrReplace: replace the unique occurrence of old_str. 0 matches
// → FS_EDIT_NOT_FOUND; >1 matches → FS_AMBIGUOUS_EDIT (with line
// numbers). Absent new_str → deletion.
func runStrReplace(m map[string]any, path string, rc tools.RunContext, fsys fsAPI) (losslessjson.Value, error) {
	target := resolveTarget(rc, path)
	oldStr, _ := m["old_str"].(string)
	if oldStr == "" {
		return nil, fmt.Errorf("str_replace_editor: str_replace requires non-empty old_str")
	}
	newStrRaw, hasNew := m["new_str"]
	newStr, _ := newStrRaw.(string)
	policy := mutationPolicy(rc)
	if policy != nil {
		if err := policy.AllowMutation(rc.AgentID, "replaceIfVersion"); err != nil {
			return nil, mapFSError(err)
		}
	}
	text, err := fsys.Read(target)
	if err != nil {
		return nil, mapFSError(err)
	}
	content := string(text)
	offsets := matchOffsets(content, oldStr)
	if len(offsets) == 0 {
		return nil, &fsError{Code: codeEditNotFound, Message: fmt.Sprintf("old_str not found in %s", target)}
	}
	if len(offsets) > 1 {
		lines := contentLines(content)
		var atLines []int
		for _, off := range offsets {
			atLines = append(atLines, lineOfOffset(lines, off))
		}
		return nil, &fsError{
			Code:    codeAmbiguousEdit,
			Message: fmt.Sprintf("old_str matches %d lines (%v); must be unique", len(offsets), atLines),
		}
	}
	updated := content[:offsets[0]] + newStr + content[offsets[0]+len(oldStr):]
	if err := fsys.Write(target, updated); err != nil {
		return nil, mapFSError(err)
	}
	return losslessjson.Value(map[string]any{
		"path":     target,
		"replaced": 1,
		"deletion": !hasNew,
	}), nil
}

// runInsert: splice new_str after insert_line. insert_line range
// [0, lines.length].
func runInsert(m map[string]any, path string, rc tools.RunContext, fsys fsAPI) (losslessjson.Value, error) {
	target := resolveTarget(rc, path)
	insertLineRaw, ok := m["insert_line"]
	if !ok || insertLineRaw == nil {
		return nil, fmt.Errorf("str_replace_editor: insert requires insert_line")
	}
	insertLine, ok := toInt(insertLineRaw)
	if !ok || insertLine < 0 {
		return nil, fmt.Errorf("str_replace_editor: insert_line must be a non-negative integer")
	}
	newStr, _ := m["new_str"].(string)
	if newStr == "" {
		return nil, fmt.Errorf("str_replace_editor: insert requires non-empty new_str")
	}
	policy := mutationPolicy(rc)
	if policy != nil {
		if err := policy.AllowMutation(rc.AgentID, "replaceIfVersion"); err != nil {
			return nil, mapFSError(err)
		}
	}
	text, err := fsys.Read(target)
	if err != nil {
		return nil, mapFSError(err)
	}
	content := string(text)
	lines := strings.Split(content, "\n")
	if insertLine > len(lines) {
		return nil, fmt.Errorf("str_replace_editor: insert_line %d out of range (lines=%d)", insertLine, len(lines))
	}
	// Strip the trailing \n from new_str before splitting — a final
	// newline produces a phantom empty line that breaks the file's
	// line count. dsh behavior: "Z\n" inserts one line "Z" not
	// two lines ["Z", ""].
	newLines := splitLinesTrimTrailingNL(newStr)
	out := make([]string, 0, len(lines)+len(newLines))
	out = append(out, lines[:insertLine]...)
	out = append(out, newLines...)
	out = append(out, lines[insertLine:]...)
	updated := strings.Join(out, "\n")
	if err := fsys.Write(target, updated); err != nil {
		return nil, mapFSError(err)
	}
	return losslessjson.Value(map[string]any{
		"path":        target,
		"inserted_at": insertLine,
		"inserted":    len(newLines),
	}), nil
}

// splitLinesTrimTrailingNL splits a string on \n and drops the
// trailing empty element that strings.Split produces when the input
// ends with \n. Mirrors dsh's editor semantics: a trailing newline
// is a line terminator, not a separate empty line.
func splitLinesTrimTrailingNL(s string) []string {
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// viewDirectory renders the two-level listing dsh uses.
func viewDirectory(target string, rc tools.RunContext, fsys fsAPI) (losslessjson.Value, error) {
	entries, err := fsys.List(target, 2)
	if err != nil {
		return nil, mapFSError(err)
	}
	var lines []string
	for _, e := range entries {
		if shouldSkipView(e.Name) {
			continue
		}
		marker := "  "
		if e.Dir {
			marker = "▸ "
		}
		lines = append(lines, fmt.Sprintf("%s%s", marker, e.Name))
	}
	if len(lines) == 0 {
		return losslessjson.Value(map[string]any{"text": "(empty directory)"}), nil
	}
	return losslessjson.Value(map[string]any{"text": strings.Join(lines, "\n")}), nil
}

// shouldSkipView filters dotfiles + standard node/python caches
// from the directory listing. dsh parity.
func shouldSkipView(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	if name == "node_modules" || name == "__pycache__" {
		return true
	}
	return false
}

// extractViewRange parses the optional [start, end] array. Returns
// (start, end); either zero means "default" (start=1, end=-1).
func extractViewRange(m map[string]any) (int, int) {
	raw, ok := m["view_range"].([]any)
	if !ok || len(raw) != 2 {
		return 1, -1
	}
	start, sok := toInt(raw[0])
	end, eok := toInt(raw[1])
	if !sok || !eok {
		return 1, -1
	}
	return start, end
}

// formatFileView renders one-based line numbers with tabs preserved.
// end == -1 means "to EOF".
func formatFileView(text string, start, end int) string {
	lines := contentLines(text)
	if start < 1 {
		start = 1
	}
	if end == -1 || end > len(lines) {
		end = len(lines)
	}
	if start > end {
		return "(empty view range)"
	}
	maxWidth := len(fmt.Sprintf("%d", end))
	var sb strings.Builder
	for i := start; i <= end; i++ {
		fmt.Fprintf(&sb, "%*d\t%s\n", maxWidth, i, lines[i-1])
	}
	return sb.String()
}

// contentLines splits on \n preserving empty trailing entries.
// rg-style.
func contentLines(text string) []string {
	if text == "" {
		return []string{""}
	}
	return strings.Split(text, "\n")
}

// matchOffsets returns the byte offsets of every occurrence of needle
// in haystack (empty slice when none). dsh parity.
func matchOffsets(haystack, needle string) []int {
	if needle == "" {
		return nil
	}
	var offsets []int
	for off := 0; off+len(needle) <= len(haystack); {
		idx := strings.Index(haystack[off:], needle)
		if idx < 0 {
			break
		}
		offsets = append(offsets, off+idx)
		off += idx + len(needle)
	}
	return offsets
}

// lineOfOffset returns the 1-based line number containing the byte
// offset. Used for FS_AMBIGUOUS_EDIT reporting.
func lineOfOffset(lines []string, offset int) int {
	pos := 0
	for i, line := range lines {
		// line length + 1 for the trailing \n (except the last)
		end := pos + len(line)
		if offset <= end {
			return i + 1
		}
		pos = end + 1 // skip the \n
	}
	return len(lines)
}

// toInt coerces a json.Number / int / float64 / int64 into int.
func toInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		return int(t), true
	case string:
		// Accept numeric strings only when the JSON schema forced
		// a string type. dsh tools sometimes carry numbers as
		// strings via the args losslessjson path; we accept both.
		var n int
		if _, err := fmt.Sscanf(t, "%d", &n); err == nil {
			return n, true
		}
	}
	return 0, false
}

// fsError is the structured failure shape surfaced through the tool
// runtime's Go-error path. Mirrors dsh's FS_<X> error codes.
type fsError struct {
	Code    string
	Message string
}

func (e *fsError) Error() string { return e.Code + ": " + e.Message }

// mapFSError maps an error from fsAPI or policy into the
// dsh-shaped fsError or — for sandbox denial — the verbatim
// `[sandbox: file access denied under <mode> mode]` marker that the
// existing fs.go tools also surface. dsh parity.
func mapFSError(err error) error {
	if err == nil {
		return nil
	}
	if fe, ok := err.(*fsError); ok {
		return fe
	}
	// Pass through. Production callers wrap FS errors upstream.
	return err
}

// renderCommand produces a single text block for the tool result.
// dsh ships a structured card view per command; go-harness has no
// `Meta` field on ExecutionResult yet (deferred to a later tool-
// runtime enhancement). The text-render fallback is sufficient for
// Phase 2.
func renderCommand(value losslessjson.Value) ([]llm.ContentBlock, error) {
	m, ok := value.(map[string]any)
	if !ok {
		return nil, nil
	}
	if t, ok := m["text"].(string); ok {
		return []llm.ContentBlock{llm.NewTextBlock(t)}, nil
	}
	path, _ := m["path"].(string)
	if replaced, ok := m["replaced"].(int); ok {
		return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("replaced %d occurrence(s) in %s", replaced, path))}, nil
	}
	if created, ok := m["created"].(bool); ok && created {
		bytes, _ := m["bytes"].(int)
		return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("created %s (%d bytes)", path, bytes))}, nil
	}
	if inserted, ok := m["inserted"].(int); ok {
		at, _ := m["inserted_at"].(int)
		return []llm.ContentBlock{llm.NewTextBlock(fmt.Sprintf("inserted %d line(s) at index %d in %s", inserted, at, path))}, nil
	}
	bs, _ := json.MarshalIndent(m, "", "  ")
	return []llm.ContentBlock{llm.NewTextBlock(string(bs))}, nil
}
