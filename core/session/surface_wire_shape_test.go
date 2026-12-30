package session

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSurfaceOp_JSONKeysAreDshCanonical locks the wire shape of
// SurfaceOp.replace to the dsh canonical envelope (packages/core/session/
// src/types.ts:436 + packages/core/session/src/surface.ts:229-237
// isReplaceOp). The FE fold's isReplaceOp hard-codes three keys:
// {op, startSeq, endSeq} — any producer that drifts to {op, start, end}
// is silently rejected by the browser with "carries an invalid replace
// surfaceOp".
//
// Field-order in the marshaled JSON is non-deterministic for map[string]any,
// so we parse the result back into a structure and compare keys
// semantically — byte-equality is not the invariant.
//
// Source of the latent-bug pattern: go-harness-wire-shape-bug-family
// §E (latent producer wire shape + strict FE fold path = exposed).
func TestSurfaceOp_JSONKeysAreDshCanonical(t *testing.T) {
	cases := []struct {
		name    string
		op      SurfaceOp
		wantObj map[string]any // decoded back from json.Marshal; nil for "append"/"null"
		wantRaw string         // exact wire for the non-object variants
	}{
		{
			name:    "append",
			op:      SurfaceOp{Append: true},
			wantRaw: `"append"`,
		},
		{
			name:    "zero",
			op:      SurfaceOp{},
			wantRaw: `null`,
		},
		{
			name:    "replace single node",
			op:      SurfaceOp{Replace: true, Start: 7, End: 7},
			wantObj: map[string]any{"op": "replace", "startSeq": float64(7), "endSeq": float64(7)},
		},
		{
			name:    "replace range",
			op:      SurfaceOp{Replace: true, Start: 5, End: 9},
			wantObj: map[string]any{"op": "replace", "startSeq": float64(5), "endSeq": float64(9)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.op)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if tc.wantObj == nil {
				if string(got) != tc.wantRaw {
					t.Fatalf("scalar wire shape mismatch:\n  got  %s\n  want %s",
						string(got), tc.wantRaw)
				}
				return
			}
			var decoded map[string]any
			if err := json.Unmarshal(got, &decoded); err != nil {
				t.Fatalf("Unmarshal of own marshal: %v (raw=%s)", err, string(got))
			}
			if len(decoded) != len(tc.wantObj) {
				t.Fatalf("key count mismatch: got %v want %v", decoded, tc.wantObj)
			}
			for k, v := range tc.wantObj {
				if gotV, ok := decoded[k]; !ok || gotV != v {
					t.Fatalf("key %q: got %v want %v (full got=%v) — FE isReplaceOp requires exactly {op,startSeq,endSeq}, see packages/core/session/src/surface.ts:229",
						k, gotV, v, decoded)
				}
			}
			// Defense-in-depth: forbid legacy drift keys. Catches
			// future regressions that swap startSeq back to start
			// without anyone noticing the unit test fail mode.
			raw := string(got)
			if strings.Contains(raw, `"start":`) || strings.Contains(raw, `"end":`) {
				t.Fatalf("wire JSON contains legacy drift keys (start/end): %s — FE isReplaceOp will reject", raw)
			}
		})
	}
}

// TestSurfaceOp_RoundTripThroughDshCanonicalKeys confirms the
// UnmarshalJSON accepts the dsh wire shape {op,startSeq,endSeq} and
// rejects the legacy drift shape {op,start,end} — a producer-side
// helper that emits "start" silently dropping the seq field would
// fall through here.
func TestSurfaceOp_RoundTripThroughDshCanonicalKeys(t *testing.T) {
	canonical := []byte(`{"op":"replace","startSeq":11,"endSeq":14}`)
	var op SurfaceOp
	if err := json.Unmarshal(canonical, &op); err != nil {
		t.Fatalf("canonical wire shape rejected: %v", err)
	}
	if !op.Replace || op.Start != 11 || op.End != 14 {
		t.Fatalf("unmarshalled wrong: %+v", op)
	}

	drift := []byte(`{"op":"replace","start":11,"end":14}`)
	var op2 SurfaceOp
	if err := json.Unmarshal(drift, &op2); err == nil {
		t.Fatalf("legacy drift wire shape MUST be rejected by UnmarshalJSON; got %+v (this means a future regression silently passes through to the FE fold, which then throws 'carries an invalid replace surfaceOp')", op2)
	}
}
