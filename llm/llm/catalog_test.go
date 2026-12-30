package llm

import (
	"context"
	"errors"
	"testing"

	"gocordis/cordis"
)

// catalogAdapter is a test Adapter implementing CatalogAdapter.
type catalogAdapter struct {
	models []ModelInfo
	name   string
}

func (c *catalogAdapter) Stream(context.Context, GenerateOptions, func(StreamChunk) error) error {
	return nil
}
func (c *catalogAdapter) ProviderInfo(p string) ProviderInfo {
	n := c.name
	if n == "" {
		n = "Test"
	}
	return ProviderInfo{ID: p, Name: n}
}
func (c *catalogAdapter) ListModels(context.Context, string) ([]ModelInfo, error) {
	return c.models, nil
}
func (c *catalogAdapter) ResolveModel(_ context.Context, p, m string) (ResolvedModelInfo, error) {
	return ResolvedModelInfo{
		ModelInfo: ModelInfo{Provider: p, ID: m, Name: m},
		Reasoning: &ModelReasoningInfo{Efforts: []ReasoningEffortInfo{{ID: "high", Name: "High"}}, DefaultEffort: "high"},
	}, nil
}

// plainAdapter implements only Adapter.
type plainAdapter struct{}

func (plainAdapter) Stream(context.Context, GenerateOptions, func(StreamChunk) error) error {
	return nil
}

func newRT(t *testing.T) *LlmRuntime {
	t.Helper()
	return NewRuntime(cordis.New())
}

func TestListProvidersCarriesInfo(t *testing.T) {
	rt := newRT(t)
	rt.RegisterAdapter([]string{"p1"}, &catalogAdapter{name: "Pretty"})
	rt.RegisterAdapter([]string{"p2"}, plainAdapter{})

	got := rt.ListProviders()
	if len(got) != 2 {
		t.Fatalf("providers: %+v", got)
	}
	if got[0].ID != "p1" || got[0].Name != "Pretty" {
		t.Errorf("p1 info: %+v", got[0])
	}
	if got[1].ID != "p2" || got[1].Name != "p2" {
		t.Errorf("plain adapter should default name to id: %+v", got[1])
	}
}

func TestListModelsValidatesCatalog(t *testing.T) {
	rt := newRT(t)
	rt.RegisterAdapter([]string{"dup"}, &catalogAdapter{models: []ModelInfo{
		{Provider: "dup", ID: "m", Name: "M"},
		{Provider: "dup", ID: "m", Name: "M2"},
	}})
	rt.RegisterAdapter([]string{"wrongprov"}, &catalogAdapter{models: []ModelInfo{
		{Provider: "other", ID: "m", Name: "M"},
	}})
	rt.RegisterAdapter([]string{"empty"}, &catalogAdapter{models: []ModelInfo{
		{Provider: "empty", ID: "", Name: "M"},
	}})
	rt.RegisterAdapter([]string{"ok"}, &catalogAdapter{models: []ModelInfo{
		{Provider: "ok", ID: "a", Name: "A"}, {Provider: "ok", ID: "b", Name: "B"},
	}})

	for _, prov := range []string{"dup", "wrongprov", "empty"} {
		_, err := rt.ListModels(context.Background(), prov)
		var le *LlmError
		if !errors.As(err, &le) || le.Failure.Code != CodeInvalidCatalog {
			t.Errorf("ListModels(%s) err = %v; want INVALID_CATALOG", prov, err)
		}
	}
	models, err := rt.ListModels(context.Background(), "ok")
	if err != nil || len(models) != 2 {
		t.Fatalf("ListModels(ok) = %+v, %v", models, err)
	}

	if _, err := rt.ListModels(context.Background(), "missing"); err == nil {
		t.Errorf("unknown provider should error NO_ADAPTER")
	}
}

func TestListModelsPlainAdapterIsEmpty(t *testing.T) {
	rt := newRT(t)
	rt.RegisterAdapter([]string{"p"}, plainAdapter{})
	models, err := rt.ListModels(context.Background(), "p")
	if err != nil || len(models) != 0 {
		t.Fatalf("plain adapter catalog: %+v, %v", models, err)
	}
}

func TestResolveModelInfo(t *testing.T) {
	rt := newRT(t)
	rt.RegisterAdapter([]string{"c"}, &catalogAdapter{})
	rt.RegisterAdapter([]string{"p"}, plainAdapter{})

	got, err := rt.ResolveModelInfo(context.Background(), "c", "some-model")
	if err != nil || got.ID != "some-model" || got.Reasoning == nil || got.Reasoning.DefaultEffort != "high" {
		t.Fatalf("resolve (catalog): %+v, %v", got, err)
	}
	plain, err := rt.ResolveModelInfo(context.Background(), "p", "x")
	if err != nil || plain.Provider != "p" || plain.ID != "x" || plain.Name != "x" || plain.Reasoning != nil {
		t.Fatalf("resolve (plain): %+v, %v", plain, err)
	}
}

type brokenCatalog struct{ catalogAdapter }

func (*brokenCatalog) AllowsConfiguredModel() bool { return true }
func (*brokenCatalog) ListModels(context.Context, string) ([]ModelInfo, error) {
	return nil, errors.New("offline")
}

func TestInteractiveCatalogFailureIsNotFreeID(t *testing.T) {
	rt := newRT(t)
	for p, a := range map[string]Adapter{"plain": plainAdapter{}, "failed": &brokenCatalog{}, "empty": &catalogAdapter{}, "static": &catalogAdapter{models: []ModelInfo{{Provider: "static", ID: "Exact", Name: "alias"}}}} {
		if _, err := rt.RegisterAdapter([]string{p}, a); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"alias", "exact", "Exact"} {
			if err := rt.CheckInteractiveModel(context.Background(), p, id, true); (err == nil) != (p == "static" && id == "Exact") {
				t.Fatalf("%s/%s: %v", p, id, err)
			}
		}
	}
}
