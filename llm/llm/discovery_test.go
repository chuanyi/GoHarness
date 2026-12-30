package llm

import (
	"context"
	"testing"

	"gocordis/cordis"
)

func TestRuntimeDiscoverModels(t *testing.T) {
	rt := NewRuntime(cordis.New())
	ctx := context.Background()
	if _, err := rt.DiscoverModels(ctx, "ns", ModelDiscoveryRequest{Provider: "p"}); err == nil {
		t.Fatal("unregistered namespace accepted")
	}
	stop, err := rt.RegisterModelDiscovery("ns", func(context.Context, ModelDiscoveryRequest) ([]DiscoveredModel, error) {
		return []DiscoveredModel{{ID: "a"}, {ID: ""}, {ID: "a"}, {ID: "b"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.RegisterModelDiscovery("ns", nil); err == nil {
		t.Fatal("second registration accepted")
	}
	if _, err := rt.DiscoverModels(ctx, "ns", ModelDiscoveryRequest{}); err == nil {
		t.Fatal("request without provider or baseURL accepted")
	}
	got, err := rt.DiscoverModels(ctx, "ns", ModelDiscoveryRequest{Provider: "p"})
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("models = %+v, %v (want deduped a, b)", got, err)
	}
	stop()
	if _, err := rt.DiscoverModels(ctx, "ns", ModelDiscoveryRequest{Provider: "p"}); err == nil {
		t.Fatal("disposed discovery still answered")
	}
}
