package pluginmanagercontroller

import (
	"encoding/json"
	"testing"

	gateway "go-harness/host/typert/gateway"
)

func wire(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// Without a loader the page has nothing to list, and the install dialog
// stops at inspect's refusal.
func TestReadOnlyAnswers(t *testing.T) {
	c := &Controller{prof: newProfile(nil)}
	cases := []struct {
		name string
		got  func() (any, *gateway.RpcError)
		want string
	}{
		{"listBundles", func() (any, *gateway.RpcError) { return c.handleListBundles(nil, emptyReq{}) }, `[]`},
		{"listPlugins", func() (any, *gateway.RpcError) { return c.handleListPlugins(nil, emptyReq{}) }, `[]`},
		{"registries", func() (any, *gateway.RpcError) { return c.handleRegistries(nil, emptyReq{}) },
			`{"fallbackRegistries":[],"registry":null,"resolved":null}`},
		{"inspect", func() (any, *gateway.RpcError) { return c.handleInspect(nil, inspectReq{Spec: "x"}) },
			`{"problem":"unknown","reason":"go-harness 暂不支持安装插件","status":"refused"}`},
		{"cancelInstall", func() (any, *gateway.RpcError) { return c.handleCancelInstall(nil, requestIDReq{}) },
			`{"status":"not-running"}`},
		{"waitForInstall", func() (any, *gateway.RpcError) { return c.handleWaitForInstall(nil, requestIDReq{}) }, `null`},
		{"fastest", func() (any, *gateway.RpcError) { return c.handleFastest(nil, emptyReq{}) }, `null`},
	}
	for _, tc := range cases {
		v, err := tc.got()
		if err != nil {
			t.Fatalf("%s: rpc error %v", tc.name, err)
		}
		if got := wire(t, v); got != tc.want {
			t.Errorf("%s = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Mutations settle as a failed dsh ChangeResult, not an RPC error.
func TestMutationsSettleAsFailedChange(t *testing.T) {
	c := &Controller{prof: newProfile(nil)}
	v, e := c.handleSetBundleEnabled(nil, bundleToggleReq{Name: "b", Enabled: true})
	if e != nil {
		t.Fatalf("rpc error %v", e)
	}
	m := v.(map[string]any)
	if m["changed"] != false || m["application"] != "failed" || m["target"] != "b" {
		t.Fatalf("unexpected ChangeResult %v", m)
	}
	if code := m["error"].(map[string]any)["code"]; code != "operation-error" {
		t.Fatalf("error code = %v", code)
	}
}
