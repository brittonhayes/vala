package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/brittonhayes/vala/internal/auth"
	"github.com/brittonhayes/vala/internal/config"
)

func TestDiscoverModelsOpenAICompatible(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"z-model"},{"id":"a-model"}]}`))
	}))
	defer srv.Close()

	cfg := config.Config{Providers: map[string]config.ProviderConfig{
		"local": {BaseURL: srv.URL + "/v1", Local: true},
	}}
	got, err := DiscoverModels(context.Background(), cfg, "local", auth.Credential{})
	if err != nil {
		t.Fatalf("DiscoverModels() error = %v", err)
	}
	want := []string{"a-model", "z-model"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

func TestValidateToolSupportSendsTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("path = %q, want /v1/chat/completions", r.URL.Path)
		}
		var body struct {
			Tools []any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if len(body.Tools) != 1 {
			t.Fatalf("tools len = %d, want 1", len(body.Tools))
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	cfg := config.Config{Providers: map[string]config.ProviderConfig{
		"local": {BaseURL: srv.URL + "/v1", Local: true},
	}}
	if err := ValidateToolSupport(context.Background(), cfg, "local", auth.Credential{}, "tool-model"); err != nil {
		t.Fatalf("ValidateToolSupport() error = %v", err)
	}
}

func TestValidateToolSupportRejectsToolError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"message":"model does not support tools"}}`))
	}))
	defer srv.Close()

	cfg := config.Config{Providers: map[string]config.ProviderConfig{
		"local": {BaseURL: srv.URL + "/v1", Local: true},
	}}
	err := ValidateToolSupport(context.Background(), cfg, "local", auth.Credential{}, "text-only")
	if err == nil {
		t.Fatal("ValidateToolSupport() error = nil, want tool-support error")
	}
	if !strings.Contains(err.Error(), "does not support Vala tools") {
		t.Fatalf("error = %q, want Vala tools context", err.Error())
	}
}
