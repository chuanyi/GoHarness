// Wire integration test: confirm the cordis plugin exposes the
// `deepseekLlmApiExtensions` service. This is §5.3 step 3 for the
// P1-1 entry — pin the wire shape the rest of P1 will depend on.
package deepseekllmapiext_test

import (
	"context"
	"testing"

	"gocordis/cordis"

	"go-harness/llm/deepseek-llm-api-extensions"
)

func TestPluginExposesRegistry(t *testing.T) {
	ctx := cordis.New()
	if _, err := ctx.Plugin(&cordis.Plugin{
		Name: "deepseek-llm-api-extensions",
		Apply: func(c *cordis.Context, _ any) error {
			r := deepseekllmapiext.NewRegistry()
			_, err := c.Provide(deepseekllmapiext.ServiceName, r, nil)
			return err
		},
	}, nil); err != nil {
		t.Fatalf("Plugin: %v", err)
	}

	reg, ok := cordis.GetAs[*deepseekllmapiext.Registry](ctx, deepseekllmapiext.ServiceName)
	if !ok {
		t.Fatalf("service %q not found after mount", deepseekllmapiext.ServiceName)
	}
	if reg == nil {
		t.Fatalf("service resolved to nil")
	}

	// Smoke: register a provider, prepare a request, verify the field
	// appears in the prepared map (matches dsh end-to-end contract).
	dispose, err := reg.Register("dsh_test_field", func(req deepseekllmapiext.ExtensionRequest) (*deepseekllmapiext.PreparedField, error) {
		return &deepseekllmapiext.PreparedField{Value: "wire-test-value"}, nil
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	defer dispose()

	prep, err := reg.Prepare(context.Background(), deepseekllmapiext.ExtensionRequest{
		Body: map[string]deepseekllmapiext.JSON{"model": "deepseek-chat"},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got, want := prep.Fields["dsh_test_field"], deepseekllmapiext.JSON("wire-test-value"); got != want {
		t.Fatalf("field mismatch: got %v want %v", got, want)
	}
}
