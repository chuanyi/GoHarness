package crypto

// Mirrors the upstream contract test (packages/util/crypto/tests/uuid.spec.ts):
// the shape must be a canonical v4 UUID and repeated calls must differ.
// Uniqueness is the whole point — the durable message id depends on it.

import (
	"regexp"
	"testing"
)

var v4Shape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestRandomUUID_Shape(t *testing.T) {
	for range 100 {
		if id := RandomUUID(); !v4Shape.MatchString(id) {
			t.Fatalf("RandomUUID() = %q, not a canonical v4 UUID", id)
		}
	}
}

func TestRandomUUID_Distinct(t *testing.T) {
	const n = 10000
	seen := make(map[string]bool, n)
	for range n {
		id := RandomUUID()
		if seen[id] {
			t.Fatalf("duplicate UUID %q", id)
		}
		seen[id] = true
	}
}

func TestRandomUUIDCompact(t *testing.T) {
	const n = 10000
	seen := make(map[string]bool, n)
	for range n {
		id := RandomUUIDCompact()
		if len(id) != 32 {
			t.Fatalf("RandomUUIDCompact() = %q, want 32 hex chars", id)
		}
		if seen[id] {
			t.Fatalf("duplicate compact UUID %q", id)
		}
		seen[id] = true
	}
}
