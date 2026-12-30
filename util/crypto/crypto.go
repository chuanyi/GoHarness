// Package crypto is the harness-wide source of random identifiers (the Go
// port of @deepseek-ai/dsh-util-crypto).
//
// One implementation, one place. The port previously carried five
// copy-pasted UUID helpers — and three separate process-global counters
// that also minted ids — which is how the durable message id ended up
// non-unique: with the minting logic scattered, no single place owned the
// uniqueness contract. Anything that needs a random id calls RandomUUID.
package crypto

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// RandomUUID returns one RFC 9562 version-4 UUID in the canonical
// 8-4-4-4-12 hyphenated form (upstream packages/util/crypto/src/index.ts:33).
func RandomUUID() string {
	h := randomHex()
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// RandomUUIDCompact returns the same 122 bits of entropy without the
// hyphens, for ids that are embedded in a prefixed identifier.
func RandomUUIDCompact() string { return randomHex() }

// randomHex draws 16 bytes, pins the version-4 and RFC 4122 variant bits,
// and hex-encodes them.
func randomHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is near-impossible. Degrade to a timestamp,
		// which is still monotonic across process restarts — unlike the
		// counters this package exists to replace.
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return hex.EncodeToString(b[:])
}
