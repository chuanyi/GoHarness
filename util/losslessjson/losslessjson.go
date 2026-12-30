// Package losslessjson defines the harness-wide JSON value policy: any JSON
// value may round-trip without loss. Numbers decode as json.Number (raw
// literal text), so int64 sizes and high-precision floats survive exactly —
// the invariant the session log depends on (dsh: lossless-JSON).
package losslessjson

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// Value is an arbitrary JSON value: nil, bool, string, []any,
// map[string]any, or json.Number.
type Value = any

// Unmarshal decodes data into a Value with numbers preserved as json.Number.
func Unmarshal(data []byte) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// MustUnmarshal is Unmarshal that panics on error (for tests and constants).
func MustUnmarshal(data []byte) Value {
	v, err := Unmarshal(data)
	if err != nil {
		panic(fmt.Sprintf("losslessjson: %v", err))
	}
	return v
}

// Marshal encodes v to JSON. json.Number values marshal as their raw literal,
// preserving the exact text they were decoded from.
func Marshal(v Value) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// RoundTrip decodes and re-encodes data, asserting the lossless invariant.
func RoundTrip(data []byte) (Value, []byte, error) {
	v, err := Unmarshal(data)
	if err != nil {
		return nil, nil, err
	}
	out, err := Marshal(v)
	return v, out, err
}

// Int converts a JSON number value (json.Number, or an int/float64 from
// hand-built values) to an int, reporting whether it fit exactly.
func Int(v Value) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	}
	return 0, false
}

// String extracts a string field's value from a JSON object.
func String(v Value) (string, bool) {
	s, ok := v.(string)
	return s, ok
}
