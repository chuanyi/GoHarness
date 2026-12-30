package tokenmeter_test

import (
	"encoding/json"
	"testing"

	tokenmeter "go-harness/llm/token-meter"
)

// dsh TokenUsageProjection has four required numbers; the client computes
// uncached + cacheRead + cacheWrite, so a zero bucket must still be sent.
func TestTokenUsageBuckets_AllFieldsOnWire(t *testing.T) {
	raw, err := json.Marshal(tokenmeter.TokenUsageBuckets{})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	for _, k := range []string{"uncachedInputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens"} {
		if v, ok := got[k]; !ok || v != float64(0) {
			t.Fatalf("%s = %v (present %v) in %s", k, v, ok, raw)
		}
	}
}
