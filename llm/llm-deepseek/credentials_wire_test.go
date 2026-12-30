package deepseek

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go-harness/core/credentials"
	credentialslocal "go-harness/core/credentials-local"
	"go-harness/llm/llm"
)

// TestCredentialsSeamToWire is the end-to-end proof for the credentials port:
// a key that lives ONLY in $GOHARNESS_HOME/.credentials.yaml (no env var)
// must reach the provider request's Authorization header, resolved per call
// through ctx.credentials → the deepseek adapter's resolveKey closure.
func TestCredentialsSeamToWire(t *testing.T) {
	const ref = "GOHARNESS_WIRE_TEST_KEY"
	// The reference must NOT be present in the process environment: the file
	// is the only layer carrying it.
	os.Unsetenv(ref)

	home := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(home, credentialslocal.Filename),
		[]byte("version: 1\nrefs:\n  "+ref+": sk-from-credentials-file\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	// A real LocalCredentialProvider over that home (constructed directly,
	// bypassing the cordis plugin — its exported test seam).
	provider, err := credentialslocal.NewForTest(filepath.Join(home, credentialslocal.Filename))
	if err != nil {
		t.Fatalf("provider: %v", err)
	}
	if got, ok := provider.Resolve(credentials.Ref(ref)); !ok || got.Value != "sk-from-credentials-file" || got.Source != "file" {
		t.Fatalf("provider.Resolve = %+v ok=%v", got, ok)
	}

	// Capture the Authorization header the adapter sends.
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	cfg := Config{APIKeyEnv: ref, BaseURL: srv.URL, ReasoningEffort: "off", MaxTokens: DefaultMaxTokens}
	adapter := NewAdapter(cfg, func(env string) (string, bool) {
		if v, _, ok := credentials.ResolveWith(provider, env); ok {
			return v, true
		}
		return os.Getenv(env), os.Getenv(env) != ""
	})

	err = adapter.Stream(context.Background(), llm.GenerateOptions{
		Provider: Provider, Model: "deepseek-flash",
		Messages: []llm.Message{llm.NewUserMessage("hi")},
	}, func(llm.StreamChunk) error { return nil })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if gotAuth != "Bearer sk-from-credentials-file" {
		t.Fatalf("Authorization header = %q; want the key from .credentials.yaml", gotAuth)
	}
}
