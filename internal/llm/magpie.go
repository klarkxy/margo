package llm

import (
	"context"
	"encoding/json"
	"fmt"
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
	ID            string `json:"id"`
	ToolCall      bool   `json:"tool_call"`
	ContextWindow int    `json:"context_window"`
}

func ListMagpieModels(ctx context.Context, provider Provider) ([]MagpieModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint(provider.BaseURL, "/v1/models"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Margo/"+Version)
	if provider.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list models: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Data []MagpieModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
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

func GuessProtocol(model string) string {
	lower := strings.ToLower(model)
	base := lower
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	if strings.Contains(lower, "claude") || strings.Contains(lower, "minimax") {
		return ProtocolAnthropic
	}
	if strings.Contains(lower, "gpt") || len(base) > 1 && base[0] == 'o' && base[1] >= '0' && base[1] <= '9' {
		return ProtocolOpenAIResponses
	}
	return ProtocolOpenAIChat
}
