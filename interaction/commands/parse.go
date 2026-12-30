package commands

import "regexp"

// commandNamePattern matches just the slash + name. The dsh regex
// uses a `(?=$|[\t\n\r ])` lookahead that Go's regexp engine does
// not support; we accept any trailing byte (including space) and
// trim it manually when computing RawInput.
var commandNamePattern = regexp.MustCompile(`^/([a-z][a-z0-9_-]*)`)

// parseCommand parses an exact slash command without normalizing its
// trailing input. Returns nil when the line is not a command.
func parseCommand(line string) *ParseResult {
	m := commandNamePattern.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	name := m[1]
	if name == "" {
		return nil
	}
	raw := line[len(m[0]):]
	// dsh's lookahead restricts the trailing byte to whitespace or
	// end-of-input. Mirror that here so lines like "/ab" don't match
	// when they're actually "/abc" — we require the next byte (if any)
	// to be whitespace or end-of-input.
	if raw != "" {
		c := raw[0]
		if c != '\t' && c != '\n' && c != '\r' && c != ' ' {
			return nil
		}
	}
	return &ParseResult{Name: name, RawInput: raw}
}

// ParseCommandForTest exposes parseCommand to the test package
// (commands_test is an external test package).
func ParseCommandForTest(line string) *ParseResult {
	return parseCommand(line)
}
