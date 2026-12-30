package sessionreference

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Scheme is the URI scheme reserved for session snapshots (dsh
// SESSION_REFERENCE_SCHEME).
const Scheme = "dsh-session:"

// Input is one source session selected by a host (dsh SessionReferenceInput).
type Input struct {
	SessionID string
	Label     string
}

// EncodeURI encodes a session id as its canonical lossless URI: base64url
// (unpadded) of the JSON string (dsh encodeSessionReferenceUri).
func EncodeURI(sessionID string) string {
	return Scheme + base64.RawURLEncoding.EncodeToString(stringify(sessionID))
}

// stringify is JS JSON.stringify: encoding/json without HTML escaping and
// without the encoder's trailing newline.
func stringify(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

var payloadRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// DecodeURI decodes and canonicalizes one session-reference URI (dsh
// decodeSessionReferenceUri).
func DecodeURI(uri string) (string, error) {
	payload, ok := strings.CutPrefix(uri, Scheme)
	if !ok || !payloadRE.MatchString(payload) {
		return "", invalidURI(uri)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", invalidURI(uri)
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", invalidURI(uri)
	}
	if EncodeURI(id) != uri {
		return "", invalidURI(uri)
	}
	return id, nil
}

func invalidURI(uri string) error {
	return &Error{Code: CodeInvalidReference, Message: fmt.Sprintf("invalid session reference URI %s", stringify(uri))}
}

// FormatMention renders the canonical `@[label](uri)` mention (dsh
// formatSessionReferenceMention).
func FormatMention(in Input) string {
	label := in.Label
	if label == "" {
		label = in.SessionID
	}
	escaped := strings.NewReplacer(`\`, `\\`, `]`, `\]`).Replace(label)
	return "@[" + escaped + "](" + EncodeURI(in.SessionID) + ")"
}

var mentionRE = regexp.MustCompile(`@\[((?:\\.|[^\\\]])*)\]\((dsh-session:[^\s)]*)\)|(dsh-session:[A-Za-z0-9_-]+)`)

var unescapeRE = regexp.MustCompile(`\\(.)`)

// ParseText extracts Markdown mentions and bare canonical URIs from one text
// value, replacing each with a readable `@label` span (dsh
// parseSessionReferenceText). References come back in appearance order,
// before deduplication. Any malformed URI fails the whole parse.
func ParseText(text string) (string, []Input, error) {
	var refs []Input
	var firstErr error
	rendered := mentionRE.ReplaceAllStringFunc(text, func(match string) string {
		if firstErr != nil {
			return match
		}
		sub := mentionRE.FindStringSubmatch(match)
		uri := sub[2]
		markdown := uri != ""
		if !markdown {
			uri = sub[3]
		}
		id, err := DecodeURI(uri)
		if err != nil {
			firstErr = err
			return match
		}
		label := id
		if markdown {
			label = unescapeRE.ReplaceAllString(sub[1], "$1")
		}
		refs = append(refs, Input{SessionID: id, Label: label})
		return "@" + label
	})
	if firstErr != nil {
		return "", nil, firstErr
	}
	return rendered, refs, nil
}
