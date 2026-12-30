// Package mcpclient is the Go port of @deepseek-ai/dsh-mcp-client: a
// bridge that connects to one external Model Context Protocol (MCP) server
// and registers its tools on ctx.tools under stable server-qualified public
// names (`mcp__<serverName>__<rawName>`). One plugin instance owns one MCP
// server; multiple instances mount as multiple cordis.yml entries.
//
// Design notes (vs dsh):
//
//   - Naming is a pure Go function of (serverName, rawName): when character
//     replacement or truncation to the DeepSeek function-name contract
//     (64 chars, [A-Za-z0-9_-]) rewrites the name, a 12-hex-char SHA-256
//     identity hash is appended so distinct MCP identities never collide.
//     The raw MCP name is the only name ever sent on the wire (tools/call);
//     the public name is never parsed to recover the raw name.
//   - Tools capability only: MCP resources and prompts have no harness
//     consumer; this port mirrors dsh and explicitly omits them.
//   - The supervisor owns the live MCP client + transport generation,
//     serializes every sync (initial / notification / reconnect) through
//     one queue, and runs an exponential-backoff reconnect loop with a
//     shared attempt budget per outage.
//
// See docs/plugin-port-manifest.md §2.23.
package mcpclient

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
)

// MaxPublicNameLength is the DeepSeek function-name budget (dsh wire
// constant): public tool names must fit in 64 characters.
const MaxPublicNameLength = 64

// invalidNameChars matches any character outside [A-Za-z0-9_-] (dsh parity).
var invalidNameChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// HashLength is the number of hex chars of the SHA-256 identity hash
// appended on lossy normalization (dsh parity). Distinct MCP identities
// are guaranteed to produce distinct hashes; the 12-char prefix keeps the
// collision probability negligible while staying within the 64-char budget.
const HashLength = 12

// PublicToolName derives the model-facing public name for one MCP tool.
//
// Deterministic pure function of (serverName, rawName):
//
//   - Clean case: `mcp__<serverName>__<rawName>` verbatim.
//   - Lossy case (illegal chars replaced with `_` AND/OR truncated to 64
//     chars): append `_<12 hex chars of SHA-256(serverName \x00 rawName)>`
//     so two different (serverName, rawName) pairs never collapse into the
//     same public name.
//
// Session history and permission rules therefore survive HMR swaps,
// re-syncs, and other servers' changes.
func PublicToolName(serverName, rawName string) string {
	joined := "mcp__" + serverName + "__" + rawName
	normalized := invalidNameChars.ReplaceAllString(joined, "_")
	if normalized == joined && len(normalized) <= MaxPublicNameLength {
		return normalized
	}
	sum := sha256.Sum256([]byte(serverName + "\x00" + rawName))
	suffix := hex.EncodeToString(sum[:])[:HashLength]
	// Trim normalized to leave room for `_<12 hex>` suffix.
	if len(normalized) > MaxPublicNameLength-HashLength-1 {
		normalized = normalized[:MaxPublicNameLength-HashLength-1]
	}
	return normalized + "_" + suffix
}
