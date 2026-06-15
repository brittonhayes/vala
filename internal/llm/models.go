package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/brittonhayes/vala/internal/auth"
	"github.com/brittonhayes/vala/internal/config"
)

const anthropicDefaultBaseURL = "https://api.anthropic.com"

// DiscoverModels asks the provider for its current model list. Provider APIs are
// the source of truth here; vala only falls back to a typed model when the
// provider cannot be queried.
func DiscoverModels(ctx context.Context, cfg config.Config, providerID string, cred auth.Credential) ([]string, error) {
	info, err := resolveProviderInfo(cfg, providerID)
	if err != nil {
		return nil, err
	}

	baseURL := info.BaseURL
	if cred.BaseURL != "" {
		baseURL = cred.BaseURL
	}

	switch info.Protocol {
	case ProtocolOpenAI:
		return discoverOpenAIModels(ctx, strings.TrimRight(baseURL, "/")+"/models", bearerToken(info, cred))
	case ProtocolAnthropic:
		if baseURL == "" {
			baseURL = anthropicDefaultBaseURL
		}
		return discoverAnthropicModels(ctx, strings.TrimRight(baseURL, "/")+"/v1/models?limit=1000", bearerToken(info, cred))
	default:
		return nil, fmt.Errorf("provider %q has unknown protocol %q", providerID, info.Protocol)
	}
}

// ToolCompatibleModels returns the subset of candidates that accepts a request
// containing Vala's tool schema. It is intended for small provider-local lists
// such as pulled Ollama models.
func ToolCompatibleModels(ctx context.Context, cfg config.Config, providerID string, cred auth.Credential, candidates []string) []string {
	out := make([]string, 0, len(candidates))
	for _, model := range candidates {
		if ValidateToolSupport(ctx, cfg, providerID, cred, model) == nil {
			out = append(out, model)
		}
	}
	return out
}

// ValidateToolSupport sends a tiny request with a no-op tool. A model that
// cannot accept tools is unusable for Vala's agent loop.
func ValidateToolSupport(ctx context.Context, cfg config.Config, providerID string, cred auth.Credential, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("model is required")
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}

	c := cfg
	c.Provider = providerID
	c.Model = model
	c.MaxTokens = 4
	p, err := NewWithCredential(c, providerID, model, cred)
	if err != nil {
		return err
	}
	_, err = p.Complete(ctx,
		"Validate that this model accepts tool definitions.",
		[]Message{UserText("Reply with ok.")},
		[]ToolDef{{
			Name:        "noop",
			Description: "A no-op tool used only to validate tool-call support.",
			Properties:  map[string]any{},
		}},
	)
	if err != nil {
		return fmt.Errorf("model %q does not support Vala tools: %w", model, err)
	}
	return nil
}

func bearerToken(info ProviderInfo, cred auth.Credential) string {
	if cred.IsOAuth() && cred.Access != "" {
		return cred.Access
	}
	if info.APIKeyEnv != "" {
		if v := os.Getenv(info.APIKeyEnv); v != "" {
			return v
		}
	}
	return cred.Key
}

type modelListResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func discoverOpenAIModels(ctx context.Context, url, token string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return decodeModelList(http.DefaultClient.Do(req))
}

func discoverAnthropicModels(ctx context.Context, url, token string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("anthropic-version", "2023-06-01")
	if token != "" {
		req.Header.Set("x-api-key", token)
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return decodeModelList(http.DefaultClient.Do(req))
}

func decodeModelList(resp *http.Response, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var decoded modelListResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, fmt.Errorf("decode model list: %w", err)
	}
	if decoded.Error != nil {
		return nil, fmt.Errorf("%s", decoded.Error.Message)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("list models: %s", resp.Status)
	}

	seen := map[string]bool{}
	var out []string
	for _, m := range decoded.Data {
		id := strings.TrimSpace(m.ID)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}
