package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const Version = "0.1.0"

func magpieSettingsPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "magpie", "settings.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "magpie", "settings.json")
}

func DetectMagpie(ctx context.Context) (Provider, bool) {
	port := 3425
	if path := magpieSettingsPath(); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			var settings struct {
				Port int `json:"port"`
			}
			if json.Unmarshal(data, &settings) == nil && settings.Port != 0 {
				port = settings.Port
			}
		}
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/hello", nil)
	if err != nil {
		return Provider{}, false
	}
	req.Header.Set("User-Agent", "Margo/"+Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Provider{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Provider{}, false
	}
	var hello struct {
		Name string `json:"name"`
	}
	if json.NewDecoder(resp.Body).Decode(&hello); err != nil || hello.Name != "magpie" {
		return Provider{}, false
	}
	return Provider{Name: "magpie", BaseURL: base, APIKey: "magpie-margo"}, true
}

type MagpieModel struct {
	ID              string   `json:"id"`
	ToolCall        bool     `json:"tool_call"`
	ContextWindow   int      `json:"context_window"`
	NativeEndpoints []string `json:"native_endpoints"`
}

var listModelsRetryBackoff = time.Second

func ListMagpieModels(ctx context.Context, provider Provider) ([]MagpieModel, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(listModelsRetryBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		models, err := listMagpieModelsOnce(ctx, provider)
		if err == nil {
			return models, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		lastErr = err
	}
	return nil, lastErr
}

// listModelsTimeoutError reports the per-attempt cap expiring while the
// caller's context is still valid. It implements net.Error so the service
// classifies it as transient, and deliberately does not unwrap to
// context.DeadlineExceeded, which the service treats as the job's own
// deadline and never retries.
type listModelsTimeoutError struct{ timeout time.Duration }

func (e listModelsTimeoutError) Error() string {
	return fmt.Sprintf("list models: no response within %s", e.timeout)
}
func (e listModelsTimeoutError) Timeout() bool   { return true }
func (e listModelsTimeoutError) Temporary() bool { return true }

// listModelsAttemptCap bounds one listing attempt even when the caller's
// own deadline is further out. /v1/models is a small JSON listing: two
// minutes covers very cold gateway startups, and a response taking longer
// is indistinguishable from a hang. Bounding the attempt keeps a hung
// gateway from consuming an entire service job timeout, so the failure
// stays classified as transient and the job gets retried.
var listModelsAttemptCap = 2 * time.Minute

// attemptTimeout caps one listing attempt. The caller's deadline always
// rules when it is tighter; otherwise the attempt may run up to
// listModelsAttemptCap, so responses arriving well after the old fixed
// 15 second cap but within a realistic gateway startup time are accepted.
func attemptTimeout(ctx context.Context) time.Duration {
	timeout := listModelsAttemptCap
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	return timeout
}

func listMagpieModelsOnce(ctx context.Context, provider Provider) ([]MagpieModel, error) {
	timeout := attemptTimeout(ctx)
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(child, http.MethodGet, endpoint(provider.BaseURL, "/v1/models"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Margo/"+Version)
	if key := apiKey(provider); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, listModelsTimeoutError{timeout}
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: "list models: " + strings.TrimSpace(string(body))}
	}
	var payload struct {
		Data []MagpieModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, listModelsTimeoutError{timeout}
		}
		return nil, err
	}
	out := payload.Data[:0]
	for _, m := range payload.Data {
		if m.ToolCall {
			out = append(out, m)
		}
	}
	return out, nil
}

func ResolveModel(model string, providers []Provider) (Provider, string, error) {
	if len(providers) == 0 {
		return Provider{}, "", fmt.Errorf("no model provider is configured or detected")
	}
	first := model
	if idx := strings.IndexByte(model, '/'); idx >= 0 {
		first = model[:idx]
	}
	for _, p := range providers {
		if p.Name == first {
			return p, strings.TrimPrefix(model, first+"/"), nil
		}
	}
	return providers[0], model, nil
}

func hasEndpoint(endpoints []string, want string) bool {
	for _, endpoint := range endpoints {
		if endpoint == want {
			return true
		}
	}
	return false
}

func nativeProtocol(model string, endpoints []string) string {
	if len(endpoints) == 0 {
		return ""
	}
	if GuessProtocol(model) == ProtocolAnthropic && hasEndpoint(endpoints, "/v1/messages") {
		return ProtocolAnthropic
	}
	for _, candidate := range []struct {
		endpoint string
		protocol string
	}{
		{"/v1/responses", ProtocolOpenAIResponses},
		{"/v1/messages", ProtocolAnthropic},
		{"/v1/chat/completions", ProtocolOpenAIChat},
	} {
		if hasEndpoint(endpoints, candidate.endpoint) {
			return candidate.protocol
		}
	}
	return ""
}

func NativeProtocol(model string, endpoints []string) string {
	return nativeProtocol(model, endpoints)
}

func GuessProtocol(model string) string {
	lower := strings.ToLower(model)
	if strings.Contains(lower, "claude") || strings.Contains(lower, "minimax") {
		return ProtocolAnthropic
	}
	return ProtocolOpenAIResponses
}
