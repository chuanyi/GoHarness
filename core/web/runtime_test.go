package web

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// fakeSearchProvider is a minimal WebSearchProvider for selection tests.
// Available / Search behavior is parameterized by the embedded flags so
// each test can stage the registry exactly as the dsh semantics demand.
type fakeSearchProvider struct {
	id        string
	available bool
	calls     int
	mu        sync.Mutex
}

func (f *fakeSearchProvider) ID() string      { return f.id }
func (f *fakeSearchProvider) Available() bool { return f.available }
func (f *fakeSearchProvider) Search(ctx context.Context, req WebSearchRequest) (WebSearchResult, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return WebSearchResult{Sources: []WebSearchSource{{URL: "https://example.com/" + req.Query}}}, nil
}

// fakeFetchProvider is the fetch analog.
type fakeFetchProvider struct {
	id        string
	available bool
}

func (f *fakeFetchProvider) ID() string      { return f.id }
func (f *fakeFetchProvider) Available() bool { return f.available }
func (f *fakeFetchProvider) Fetch(ctx context.Context, req WebFetchRequest) (WebFetchResult, error) {
	return WebFetchResult{URL: req.URL, StatusCode: 200, Body: WebFetchBody{Kind: BodyKindHTML, Content: "<html/>"}}, nil
}

// withEnv overrides the env var lookup for one test. Restores the
// previous value on cleanup so parallel tests don't race.
func withEnv(t *testing.T, key, value string) {
	t.Helper()
	prev, had := lookupEnv(key)
	setEnv(key, value)
	t.Cleanup(func() {
		if had {
			setEnv(key, prev)
		} else {
			unsetEnv(key)
		}
	})
}

func TestSelectSearchProvider_ConfiguredRegisteredAvailable(t *testing.T) {
	rt, err := NewWebRuntime(RuntimeConfig{SearchProvider: "a"})
	if err != nil {
		t.Fatalf("NewWebRuntime: %v", err)
	}
	a := &fakeSearchProvider{id: "a", available: true}
	b := &fakeSearchProvider{id: "b", available: true}
	rt.RegisterSearchProvider(a)
	rt.RegisterSearchProvider(b)
	got, err := rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.ID() != "a" {
		t.Fatalf("got %q, want a", got.ID())
	}
}

func TestSelectSearchProvider_ConfiguredMissing(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{SearchProvider: "missing"})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "a", available: true})
	_, err := rt.resolveSearchProvider()
	var we *WebError
	if !errors.As(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != CodeProviderConfiguredMissing {
		t.Fatalf("code = %q, want %q", we.Code, CodeProviderConfiguredMissing)
	}
}

func TestSelectSearchProvider_ConfiguredUnavailable(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{SearchProvider: "a"})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "a", available: false})
	_, err := rt.resolveSearchProvider()
	var we *WebError
	if !errors.As(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != CodeProviderConfiguredUnavailable {
		t.Fatalf("code = %q, want %q", we.Code, CodeProviderConfiguredUnavailable)
	}
}

func TestSelectSearchProvider_AutoSingle(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "only", available: true})
	got, err := rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.ID() != "only" {
		t.Fatalf("got %q, want only", got.ID())
	}
}

func TestSelectSearchProvider_AutoAmbiguous(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "a", available: true})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "b", available: true})
	_, err := rt.resolveSearchProvider()
	var we *WebError
	if !errors.As(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != CodeProviderAmbiguous {
		t.Fatalf("code = %q, want %q", we.Code, CodeProviderAmbiguous)
	}
}

func TestSelectSearchProvider_AutoNoUsable(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "a", available: false})
	_, err := rt.resolveSearchProvider()
	var we *WebError
	if !errors.As(err, &we) {
		t.Fatalf("expected WebError, got %v", err)
	}
	if we.Code != CodeProviderUnavailable {
		t.Fatalf("code = %q, want %q", we.Code, CodeProviderUnavailable)
	}
}

func TestSelectSearchProvider_EnvOverride(t *testing.T) {
	withEnv(t, EnvSearchProvider, "b")
	rt, _ := NewWebRuntime(RuntimeConfig{})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "a", available: true})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "b", available: true})
	got, err := rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.ID() != "b" {
		t.Fatalf("got %q, want b (env override)", got.ID())
	}
}

func TestSelectFetchProvider_MirrorsSearch(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{FetchProvider: "x"})
	rt.RegisterFetchProvider(&fakeFetchProvider{id: "x", available: true})
	rt.RegisterFetchProvider(&fakeFetchProvider{id: "y", available: true})
	got, err := rt.resolveFetchProvider()
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got.ID() != "x" {
		t.Fatalf("got %q, want x", got.ID())
	}
}

func TestRegisterSearchProvider_DuplicatePanics(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "dup", available: true})
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic on duplicate registration")
		}
		var we *WebError
		if !errors.As(r.(error), &we) {
			t.Fatalf("panicked value is not WebError: %v", r)
		}
		if we.Code != CodeDuplicateProvider {
			t.Fatalf("code = %q, want %q", we.Code, CodeDuplicateProvider)
		}
	}()
	rt.RegisterSearchProvider(&fakeSearchProvider{id: "dup", available: true})
}

func TestDispose_RemovesProvider(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	a := &fakeSearchProvider{id: "a", available: true}
	dispose := rt.RegisterSearchProvider(a)
	dispose()
	// After dispose, the registry is empty; auto-selection reports no
	// usable provider.
	_, err := rt.resolveSearchProvider()
	var we *WebError
	if !errors.As(err, &we) || we.Code != CodeProviderUnavailable {
		t.Fatalf("after dispose: got %v, want %q", err, CodeProviderUnavailable)
	}
}

func TestCapSources_TruncatesAndFlags(t *testing.T) {
	in := WebSearchResult{
		Sources: []WebSearchSource{
			{URL: "https://a/"},
			{URL: "https://b/"},
			{URL: "https://c/"},
		},
	}
	max := 2
	got := capSources(in, &max)
	if got.Truncated != true {
		t.Fatalf("Truncated = false, want true")
	}
	if len(got.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2", len(got.Sources))
	}
	if got.Sources[0].URL != "https://a/" || got.Sources[1].URL != "https://b/" {
		t.Fatalf("unexpected ordering/clip: %+v", got.Sources)
	}
}

func TestCapSources_NoBound(t *testing.T) {
	in := WebSearchResult{Sources: []WebSearchSource{{URL: "x"}}}
	got := capSources(in, nil)
	if got.Truncated {
		t.Fatalf("Truncated = true with nil bound")
	}
	if len(got.Sources) != 1 {
		t.Fatalf("len = %d, want 1", len(got.Sources))
	}
}

func TestWebError_IsMatchesByCode(t *testing.T) {
	a := NewWebError(CodeAborted, "aborted", nil)
	b := NewWebError(CodeAborted, "different message", nil)
	c := NewWebError(CodeProviderError, "other", nil)
	if !errors.Is(a, b) {
		t.Fatalf("a and b should match by code")
	}
	if errors.Is(a, c) {
		t.Fatalf("a and c should NOT match (different code)")
	}
}

func TestWebError_UnwrapExposesCause(t *testing.T) {
	cause := errors.New("root cause")
	we := NewWebError(CodeProviderError, "wrapped", cause)
	if !errors.Is(we, cause) {
		t.Fatalf("expected errors.Is to find cause through Unwrap")
	}
	if !strings.Contains(we.Error(), "wrapped") {
		t.Fatalf("Error() = %q, want to contain 'wrapped'", we.Error())
	}
	if !strings.Contains(we.Error(), CodeProviderError) {
		t.Fatalf("Error() = %q, want to contain code %q", we.Error(), CodeProviderError)
	}
}

func TestAsWebError(t *testing.T) {
	cause := NewWebError(CodeProviderUnavailable, "no provider", nil)
	wrapped := wrapError(cause)
	got, ok := AsWebError(wrapped)
	if !ok {
		t.Fatalf("AsWebError failed")
	}
	if got.Code != CodeProviderUnavailable {
		t.Fatalf("code = %q", got.Code)
	}
}

func TestSearch_TruncatesToMaxResults(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{})
	max := 2
	rt.RegisterSearchProvider(&providerReturningMany{max: 10})
	got, err := rt.Search(context.Background(), WebSearchRequest{Query: "q", MaxResults: &max})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2", len(got.Sources))
	}
	if !got.Truncated {
		t.Fatalf("Truncated = false, want true")
	}
}

// providerReturningMany is a provider that always returns max sources.
type providerReturningMany struct{ max int }

func (p *providerReturningMany) ID() string      { return "many" }
func (p *providerReturningMany) Available() bool { return true }
func (p *providerReturningMany) Search(ctx context.Context, req WebSearchRequest) (WebSearchResult, error) {
	sources := make([]WebSearchSource, p.max)
	for i := range sources {
		sources[i] = WebSearchSource{URL: "https://x/" + string(rune('a'+i))}
	}
	return WebSearchResult{Sources: sources}, nil
}

// wrapError is a tiny helper for AsWebError tests; using errors.Join
// would expose the cause in the chain but cause is non-WebError.
func wrapError(cause error) error {
	return &wrappedErr{cause: cause}
}

type wrappedErr struct{ cause error }

func (w *wrappedErr) Error() string { return "wrapped: " + w.cause.Error() }
func (w *wrappedErr) Unwrap() error { return w.cause }

// env lookup helpers — we use os.Setenv/Unsetenv via a thin wrapper so
// the test file doesn't have to import os at the top (keeps the test
// file focused on the runtime surface).
func lookupEnv(key string) (string, bool) {
	return osLookup(key)
}
func setEnv(key, value string) {
	osSetenv(key, value)
}
func unsetEnv(key string) {
	osUnsetenv(key)
}

// TestSetSearchProvider_RuntimeUpdatesConfiguredId covers the runtime
// surface introduced for runtime-mutable provider ids (core/web/plugin.go
// watcher feeds this from the `web` settings namespace). The contract:
// SetSearchProvider(id) takes effect on the next resolveSearchProvider
// call without re-registering providers; empty string is the "auto"
// sentinel and matches the dsh semantics of an unset configured id.
func TestSetSearchProvider_RuntimeUpdatesConfiguredId(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{SearchProvider: "a"})
	a := &fakeSearchProvider{id: "a", available: true}
	b := &fakeSearchProvider{id: "b", available: true}
	rt.RegisterSearchProvider(a)
	rt.RegisterSearchProvider(b)

	// Initial state: pinned to a.
	got, err := rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve (initial): %v", err)
	}
	if got.ID() != "a" {
		t.Fatalf("got %q, want a", got.ID())
	}

	// Runtime flip to b — no re-register, no restart.
	rt.SetSearchProvider("b")
	got, err = rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve (after set): %v", err)
	}
	if got.ID() != "b" {
		t.Fatalf("got %q, want b", got.ID())
	}

	// Empty pin returns to auto-select; only one usable → that one.
	// Disable `a` so auto-select resolves to b without ambiguity.
	a.available = false
	b.available = true
	rt.SetSearchProvider("")
	got, err = rt.resolveSearchProvider()
	if err != nil {
		t.Fatalf("resolve (after unset): %v", err)
	}
	if got.ID() != "b" {
		t.Fatalf("got %q, want b (auto-single)", got.ID())
	}
}

// TestSetFetchProvider_MirrorsSearch pins the fetch-side analog of
// SetSearchProvider so the runtime-mutable contract is symmetric.
func TestSetFetchProvider_MirrorsSearch(t *testing.T) {
	rt, _ := NewWebRuntime(RuntimeConfig{FetchProvider: "x"})
	x := &fakeFetchProvider{id: "x", available: true}
	y := &fakeFetchProvider{id: "y", available: true}
	rt.RegisterFetchProvider(x)
	rt.RegisterFetchProvider(y)

	got, err := rt.resolveFetchProvider()
	if err != nil {
		t.Fatalf("resolve (initial): %v", err)
	}
	if got.ID() != "x" {
		t.Fatalf("got %q, want x", got.ID())
	}

	rt.SetFetchProvider("y")
	got, err = rt.resolveFetchProvider()
	if err != nil {
		t.Fatalf("resolve (after set): %v", err)
	}
	if got.ID() != "y" {
		t.Fatalf("got %q, want y", got.ID())
	}
}
