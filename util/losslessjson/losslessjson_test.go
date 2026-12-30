package losslessjson

import (
	"encoding/json"
	"reflect"
	"testing"
)

// roundTrip asserts the semantic invariant: the value decoded from data
// survives a marshal/unmarshal cycle with identical content (numbers
// compared by raw literal text).
func roundTrip(t *testing.T, src string) Value {
	t.Helper()
	v, err := Unmarshal([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := Unmarshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v, v2) {
		t.Fatalf("round-trip changed value: %v -> %v (json %s)", v, v2, out)
	}
	return v
}

func TestRoundTripLargeInt64(t *testing.T) {
	// 2^53+1: exceeds float64 precision, JSON.stringify in JS would corrupt it.
	roundTrip(t, `{"n": 9007199254740993}`)
	v := roundTrip(t, `{"n": 9007199254740993}`)
	n := v.(map[string]any)["n"].(json.Number)
	if n.String() != "9007199254740993" {
		t.Fatalf("number literal corrupted: %s", n)
	}
}

func TestRoundTripHighPrecisionFloat(t *testing.T) {
	roundTrip(t, `{"x": 0.30000000000000004, "y": 1e308}`)
}

func TestRoundTripNestedAndNegative(t *testing.T) {
	v := roundTrip(t, `{"a": [1, -9223372036854775808, "s", null, true], "b": {"c": 2.5}}`)
	arr := v.(map[string]any)["a"].([]any)
	if arr[1].(json.Number).String() != "-9223372036854775808" {
		t.Fatalf("negative int64 corrupted: %v", arr[1])
	}
}

func TestNumberIsJsonNumber(t *testing.T) {
	v := MustUnmarshal([]byte(`{"n": 42}`))
	m := v.(map[string]any)
	if _, ok := m["n"].(json.Number); !ok {
		t.Fatalf("number not preserved as json.Number: %T", m["n"])
	}
}

func TestMarshalStable(t *testing.T) {
	// Marshaling twice yields byte-identical output (no map ordering drift).
	v := MustUnmarshal([]byte(`{"n": 9007199254740993, "s": "x"}`))
	out1, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out2, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(out1) != string(out2) {
		t.Fatalf("re-marshal unstable: %s vs %s", out1, out2)
	}
}
