package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func ValidateModelSelection(cfg store.Config, model string) error {
	return store.ValidateModelSelection(cfg, model)
}

func ProvidersForConfig(ctx context.Context, cfg store.Config) ([]Provider, error) {
	if len(cfg.Providers) > 0 {
		if err := store.ValidateProviders(cfg.Providers); err != nil {
			return nil, err
		}
		out := make([]Provider, 0, len(cfg.Providers))
		for _, p := range cfg.Providers {
			provider := Provider{Name: p.Name, Protocol: p.Protocol, BaseURL: p.BaseURL, APIKeyEnv: p.APIKeyEnv}
			key, err := secret.Get(p.Name)
			if err == nil {
				if trimmed := strings.TrimSpace(key); trimmed != "" {
					provider.APIKey = trimmed
				}
			}
			if resolved, ok := ApplyLocalMagpieAuth(ctx, cfg, provider); ok {
				provider = resolved
			}
			out = append(out, provider)
		}
		return out, nil
	}
	if !localMagpieAllowed(cfg) {
		return nil, fmt.Errorf("no providers configured; configure providers in config.json or set allow_local_magpie: true (or MARGO_ALLOW_LOCAL_MAGPIE=1) to authorize a local magpie gateway")
	}
	if magpie, ok := DetectMagpie(ctx); ok {
		return []Provider{magpie}, nil
	}
	return nil, fmt.Errorf("no providers configured and no verified local magpie gateway detected")
}

func localMagpieAllowed(cfg store.Config) bool {
	return store.AllowsLocalMagpie(cfg)
}

func ApplyLocalMagpieAuth(ctx context.Context, cfg store.Config, provider Provider) (Provider, bool) {
	if !localMagpieAllowed(cfg) || provider.Name != store.LocalMagpieProviderName || provider.APIKey != "" || strings.TrimSpace(provider.APIKeyEnv) != "" {
		return provider, false
	}
	magpie, ok := DetectMagpie(ctx)
	if !ok {
		return provider, false
	}
	raw := strings.TrimSpace(provider.BaseURL)
	if raw == "" {
		provider.BaseURL = magpie.BaseURL
		provider.APIKey = magpie.APIKey
		provider.InstanceID = magpie.InstanceID
		return provider, true
	}
	if sameLoopbackOrigin(raw, magpie.BaseURL) {
		provider.APIKey = magpie.APIKey
		provider.InstanceID = magpie.InstanceID
		return provider, true
	}
	return provider, false
}

func sameLoopbackOrigin(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || !strings.EqualFold(ua.Scheme, ub.Scheme) {
		return false
	}
	ha, hb := strings.ToLower(ua.Hostname()), strings.ToLower(ub.Hostname())
	if !isLoopbackHost(ha) || !isLoopbackHost(hb) {
		return false
	}
	pa, pb := ua.Port(), ub.Port()
	if pa == "" {
		pa = defaultSchemePort(ua.Scheme)
	}
	if pb == "" {
		pb = defaultSchemePort(ub.Scheme)
	}
	return pa != "" && pa == pb
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func defaultSchemePort(scheme string) string {
	switch strings.ToLower(scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

type ProviderModel struct {
	ID            string `json:"id"`
	ContextWindow int    `json:"context_window"`
	ToolCall      *bool  `json:"tool_call,omitempty"`
}

func ListProviderModels(ctx context.Context, provider Provider, refresh bool) ([]ProviderModel, error) {
	if provider.Name == store.LocalMagpieProviderName {
		models, _, err := listMagpieModels(ctx, provider, refresh)
		if err != nil {
			return nil, err
		}
		out := make([]ProviderModel, 0, len(models))
		for _, model := range models {
			toolCall := model.ToolCall
			out = append(out, ProviderModel{ID: model.ID, ContextWindow: model.ContextWindow, ToolCall: &toolCall})
		}
		return out, nil
	}
	return listRemoteProviderModels(ctx, provider)
}

var listProviderModelsTimeout = 20 * time.Second

func listRemoteProviderModels(ctx context.Context, provider Provider) ([]ProviderModel, error) {
	if err := validateProviderCredentials(provider); err != nil {
		return nil, err
	}
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
	timeout := listProviderModelsTimeout
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(child, http.MethodGet, endpoint(provider.BaseURL, "/v1/models"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Margo/"+Version)
	key := apiKey(provider)
	if provider.Protocol == ProtocolAnthropic {
		if key != "" {
			req.Header.Set("x-api-key", key)
		}
		req.Header.Set("anthropic-version", "2023-06-01")
	} else if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := defaultHTTPClient.Do(req)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || child.Err() == context.DeadlineExceeded) {
			return nil, &TransportError{Err: listModelsTimeoutError{timeout}}
		}
		if isTransientTransportError(err) {
			return nil, &TransportError{Err: err}
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		retryAfter, retryAfterAt := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return nil, fmt.Errorf("list models: %w", &HTTPError{
			StatusCode:   resp.StatusCode,
			Body:         SanitizeErrorBodyWithSecrets(string(body), apiKey(provider)),
			RetryAfter:   retryAfter,
			RetryAfterAt: retryAfterAt,
		})
	}
	var payload struct {
		Data []ProviderModel `json:"data"`
	}
	const maxModelsResponseBytes = 8 << 20
	lr := &io.LimitedReader{R: resp.Body, N: maxModelsResponseBytes + 1}
	if err := json.NewDecoder(lr).Decode(&payload); err != nil {
		if lr.N <= 0 {
			return nil, fmt.Errorf("list models: response exceeded %d bytes limit", maxModelsResponseBytes)
		}
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || child.Err() == context.DeadlineExceeded) {
			return nil, &TransportError{Err: listModelsTimeoutError{timeout}}
		}
		if isTransientTransportError(err) || (ctx.Err() == nil && errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, &TransportError{Err: err}
		}
		return nil, err
	}
	out := make([]ProviderModel, len(payload.Data))
	copy(out, payload.Data)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type ResolvedModel struct {
	Client        *Client
	Provider      Provider
	Model         string
	Protocol      string
	Doctor        []store.DoctorResult
	ContextWindow int
	Warnings      []string
}

func ClientForModel(ctx context.Context, cfg store.Config, model string) (*ResolvedModel, error) {
	providers, err := ProvidersForConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	provider, modelID, err := ResolveModel(model, providers)
	if err != nil {
		return nil, err
	}
	if err := validateProviderCredentials(provider); err != nil {
		return nil, err
	}
	modelSettings, _ := store.LookupModelSettings(cfg.Models, model, modelID)
	protocol := provider.Protocol
	if modelSettings.Protocol != "" {
		protocol = modelSettings.Protocol
	}
	contextWindow := 0
	var warnings []string
	if provider.Name == "magpie" {
		models, fromCache, err := listMagpieModels(ctx, provider, false)
		if err == nil {
			found := false
			for _, item := range models {
				if item.ID == modelID {
					if protocol == "" {
						protocol = nativeProtocol(modelID, item.NativeEndpoints)
					}
					contextWindow = item.ContextWindow
					found = true
					break
				}
			}
			if !found && fromCache {
				var fresh []MagpieModel
				fresh, _, err = listMagpieModels(ctx, provider, true)
				if err == nil {
					for _, item := range fresh {
						if item.ID == modelID {
							if protocol == "" {
								protocol = nativeProtocol(modelID, item.NativeEndpoints)
							}
							contextWindow = item.ContextWindow
							break
						}
					}
				}
			}
		}
		if err != nil {
			if protocol == "" {
				return nil, fmt.Errorf("magpie model list unavailable: %w (set the provider protocol explicitly to bypass)", err)
			}
			warnings = append(warnings, fmt.Sprintf("magpie model list unavailable: %v; context window unknown", err))
		}
	}
	var results []store.DoctorResult
	if protocol == "" {
		var err error
		protocol, results, err = ProtocolForModel(ctx, provider, modelID)
		if err != nil {
			return nil, err
		}
	} else if provider.Protocol == "" && modelSettings.Protocol == "" && provider.Name == "magpie" {
		if state, loadErr := store.LoadDoctorState(); loadErr == nil {
			if cachedNative, ok := store.FindDoctorResult(state, provider.Name, modelID, protocol, doctorCacheMaxAge); ok && !DoctorResultHealthy(cachedNative) {
				if probedProtocol, probedResults, probeErr := ProtocolForModel(ctx, provider, modelID); probeErr == nil {
					if resolvedProtocol, failedNative, fellBack := ResolveNativeProtocol(protocol, probedProtocol, probedResults); fellBack {
						warnings = append(warnings, fmt.Sprintf("magpie native_endpoints suggested %s, but doctor check failed (system=%v tools=%v); using %s", protocol, failedNative.SystemOK, failedNative.ToolsOK, resolvedProtocol))
						protocol = resolvedProtocol
						results = probedResults
					}
				} else {
					warnings = append(warnings, fmt.Sprintf("magpie native_endpoints suggested %s (cached doctor check failed: system=%v tools=%v), and fallback probing failed: %v", protocol, cachedNative.SystemOK, cachedNative.ToolsOK, probeErr))
				}
			}
		}
	}
	provider.Protocol = protocol
	client := &Client{Provider: provider, UserAgent: "Margo/" + Version, IdleTimeout: 120 * time.Second}
	return &ResolvedModel{Client: client, Provider: provider, Model: modelID, Protocol: protocol, Doctor: results, ContextWindow: contextWindow, Warnings: warnings}, nil
}
