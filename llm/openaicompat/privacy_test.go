package openaicompat

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-harness/llm/llm"
)

func TestProviderErrorsAreSafe(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{401, "unauthorized", llm.CodeAuth}, {401, "key=%s", llm.CodeAuth}, {403, "<html>%s", llm.CodeAuth},
		{429, "busy %s", llm.CodeRateLimit}, {400, "maximum context length %s", llm.CodeContextWindowExceeded},
		{502, "%s", llm.CodeServer}, {200, "data: {\"error\":{\"message\":\"%s\"}}\n\n", llm.CodeProvider},
		{200, "event: error\ndata: %s\n\n", llm.CodeProvider}, {200, "{\"error\":\"%s\"}", llm.CodeProvider},
		{200, "data: [DONE]\n\n", ""},
	} {
		key := rand.Text()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Request-Id", key)
			w.Header().Set("Retry-After", "2")
			if strings.HasPrefix(tc.body, "{") {
				w.Header().Set("Content-Type", "application/json")
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, strings.ReplaceAll(tc.body, "%s", key))
		}))
		call := func() error {
			return Stream(t.Context(), srv.Client(), Request{APIKey: key, BaseURL: srv.URL + "?token=" + key}, func(llm.StreamChunk) error { return nil })
		}
		err := call()
		srv.Close()
		if tc.code == "" {
			if err != nil {
				t.Fatal("success rejected")
			}
			continue
		}
		for i, e := range []error{err, call()} {
			le, ok := llm.AsLlmError(e)
			if !ok {
				t.Fatal("missing error")
			}
			b, _ := json.Marshal(le.Failure)
			if strings.Contains(string(b), key) || strings.Contains(e.Error(), key) {
				t.Fatal("unsafe failure")
			}
			if i == 0 && (le.Failure.Code != tc.code || tc.status != 200 && (le.Failure.Status != tc.status || le.Failure.ProviderRetryAfterMs != 2000)) {
				t.Fatal("classification or retry changed")
			}
		}
	}
}
