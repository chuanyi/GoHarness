package settings

import (
	"bytes"

	"go-harness/util/losslessjson"
)

// marshalRoundTrip rejects values that cannot survive a JSON round-trip
// (NaN/Inf, funcs, chans, non-string-keyed maps) — the Go analog of the
// dsh $-rooted JSON-compatibility check.
func marshalRoundTrip(v any) error {
	raw, err := losslessjson.Marshal(v)
	if err != nil {
		return err
	}
	_, err = losslessjson.Unmarshal(raw)
	return err
}

// deepEqualJSON compares two values through canonical JSON bytes.
func deepEqualJSON(a, b any) bool {
	ra, errA := losslessjson.Marshal(a)
	rb, errB := losslessjson.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ra, rb)
}
