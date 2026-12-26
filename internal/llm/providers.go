package llm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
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
		entry, err := listMagpieModelsFor(ctx, provider, refresh, "")
		if err != nil {
			return nil, err
		}
		out := make([]ProviderModel, 0, len(entry.models))
		for _, model := range entry.models {
			toolCall := model.ToolCall
			out = append(out, ProviderModel{ID: model.ID, ContextWindow: model.ContextWindow, ToolCall: &toolCall})
		}
		return out, nil
	}
	mode := catalogList
	if refresh {
		mode = catalogRefresh
	}
	models, err := loadRemoteCatalog(ctx, provider, mode)
	if err != nil {
		return nil, err
	}
	// Only internal lookups can borrow the immutable catalog. Public
	// callers may reorder it or change the optional tool support flag.
	out := slices.Clone(models)
	for i := range out {
		if flag := out[i].ToolCall; flag != nil {
			value := *flag
			out[i].ToolCall = &value
		}
	}
	return out, nil
}

var (
	listProviderModelsTimeout        = 20 * time.Second
	remoteContextWindowLookupTimeout = 3 * time.Second
	remoteModelsCacheMu              sync.Mutex
	remoteModelsCache                = map[string]remoteModelsCacheEntry{}
	remoteModelsFly                  = map[string]*remoteModelsCall{}
)

type remoteModelsCacheEntry struct {
	fetchedAt time.Time
	models    []ProviderModel
	failed    bool
}

type catalogMode uint8

const (
	catalogList catalogMode = iota
	catalogRefresh
	catalogWindow
)

type remoteModelsCall struct {
	mode    catalogMode
	waiters int
	cancel  context.CancelFunc
	done    chan struct{}
	models  []ProviderModel
	err     error
}

const (
	remoteModelsCacheTTL    = 10 * time.Minute
	remoteModelsNegativeTTL = 2 * time.Minute
)

type rawProviderModel struct {
	ID               string `json:"id"`
	ContextWindow    int    `json:"context_window"`
	ContextLength    int    `json:"context_length"`
	MaxContextLength int    `json:"max_context_length"`
	InputTokenLimit  int    `json:"input_token_limit"`
	MaxInputTokens   int    `json:"max_input_tokens"`
	MaxModelLen      int    `json:"max_model_len"`
	ToolCall         *bool  `json:"tool_call,omitempty"`
}

func (m rawProviderModel) toProviderModel() ProviderModel {
	cw := m.ContextWindow
	if cw <= 0 {
		cw = m.ContextLength
	}
	if cw <= 0 {
		cw = m.MaxContextLength
	}
	if cw <= 0 {
		cw = m.InputTokenLimit
	}
	if cw <= 0 {
		cw = m.MaxInputTokens
	}
	if cw <= 0 {
		cw = m.MaxModelLen
	}
	return ProviderModel{
		ID:            m.ID,
		ContextWindow: cw,
		ToolCall:      m.ToolCall,
	}
}

func remoteModelsCacheKey(provider Provider) string {
	base := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	sum := sha256.Sum256([]byte(apiKey(provider)))
	return provider.Name + "|" + provider.Protocol + "|" + base + "|" + hex.EncodeToString(sum[:8])
}

func ResetRemoteModelsCacheForTest() {
	remoteModelsCacheMu.Lock()
	remoteModelsCache = map[string]remoteModelsCacheEntry{}
	remoteModelsFly = map[string]*remoteModelsCall{}
	remoteModelsCacheMu.Unlock()
}

func lookupModelContextWindow(models []ProviderModel, modelID string) int {
	for _, item := range models {
		if item.ID == modelID && item.ContextWindow > 0 {
			return item.ContextWindow
		}
	}
	return 0
}

func cachedRemoteProviderContextWindow(provider Provider, modelID string) int {
	if strings.TrimSpace(provider.BaseURL) == "" {
		return 0
	}
	cacheKey := remoteModelsCacheKey(provider)
	remoteModelsCacheMu.Lock()
	entry, ok := remoteModelsCache[cacheKey]
	remoteModelsCacheMu.Unlock()
	if !ok || entry.failed || time.Since(entry.fetchedAt) > remoteModelsCacheTTL {
		return 0
	}
	return lookupModelContextWindow(entry.models, modelID)
}

// LookupRemoteContextWindow returns the declared context window for a non-Magpie
// provider model, populating the TTL cache via a singleflight best-effort
// GET /v1/models request when the cache is cold or expired. Failures are
// non-fatal and return 0.
func LookupRemoteContextWindow(ctx context.Context, provider Provider, modelID string) int {
	if provider.Name == store.LocalMagpieProviderName || strings.TrimSpace(provider.BaseURL) == "" || modelID == "" {
		return 0
	}
	// A lookup may join a longer catalog fetch started by the tray. Keep
	// the shorter deadline even when this caller did not start the read.
	ctx, cancel := context.WithTimeout(ctx, remoteContextWindowLookupTimeout)
	defer cancel()
	models, err := loadRemoteCatalog(ctx, provider, catalogWindow)
	if err != nil {
		return 0
	}
	return lookupModelContextWindow(models, modelID)
}

// Share only successful catalogs between model listing and best-effort
// context sizing. A failed short lookup never hides a full listing error.
// The caller may read the returned slice but must not mutate it.
func loadRemoteCatalog(ctx context.Context, provider Provider, mode catalogMode) ([]ProviderModel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	provider.APIKey = apiKey(provider)
	if err := validateProviderCredentials(provider); err != nil {
		return nil, err
	}
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
	key := remoteModelsCacheKey(provider)
	remoteModelsCacheMu.Lock()
	if mode != catalogRefresh {
		if entry, ok := remoteModelsCache[key]; ok {
			age := time.Since(entry.fetchedAt)
			if !entry.failed && age <= remoteModelsCacheTTL {
				remoteModelsCacheMu.Unlock()
				return entry.models, nil
			}
			if entry.failed && mode == catalogWindow && age <= remoteModelsNegativeTTL {
				remoteModelsCacheMu.Unlock()
				return nil, nil
			}
		}
	}
	call := remoteModelsFly[key]
	// Full catalog reads get their own timeout. Refresh always supersedes
	// an older flight, which can still complete for its original callers.
	if call == nil || mode == catalogRefresh || mode == catalogList && call.mode == catalogWindow {
		loadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &remoteModelsCall{done: make(chan struct{}), mode: mode, cancel: cancel}
		remoteModelsFly[key] = call
		go call.fetch(loadCtx, provider, key)
	}
	call.waiters++
	remoteModelsCacheMu.Unlock()
	select {
	case <-ctx.Done():
		remoteModelsCacheMu.Lock()
		call.waiters--
		// A best-effort lookup has its own short lifetime. Let it finish
		// recording a negative result even if the caller's timer wins.
		if call.waiters == 0 && call.mode != catalogWindow {
			if remoteModelsFly[key] == call {
				delete(remoteModelsFly, key)
			}
			call.cancel()
		}
		remoteModelsCacheMu.Unlock()
		return nil, ctx.Err()
	case <-call.done:
		return call.models, call.err
	}
}

func (call *remoteModelsCall) fetch(ctx context.Context, provider Provider, key string) {
	defer call.cancel()
	if call.mode == catalogWindow {
		call.models, call.err = fetchRemoteProviderModels(ctx, provider, remoteContextWindowLookupTimeout)
	} else {
		call.models, call.err = listRemoteProviderModels(ctx, provider)
	}
	remoteModelsCacheMu.Lock()
	if remoteModelsFly[key] == call {
		delete(remoteModelsFly, key)
		if call.err == nil || call.mode == catalogWindow {
			remoteModelsCache[key] = remoteModelsCacheEntry{fetchedAt: time.Now(), models: call.models, failed: call.err != nil}
		}
	}
	close(call.done)
	remoteModelsCacheMu.Unlock()
}

func listRemoteProviderModels(ctx context.Context, provider Provider) ([]ProviderModel, error) {
	return fetchRemoteProviderModels(ctx, provider, listProviderModelsTimeout)
}

// An HTTP 200 with a missing or null data field is not an empty catalog.
// Never let an error envelope seed the successful model-list cache.
func readModelCatalog[T any](ctx, child context.Context, resp *http.Response, provider Provider, timeout time.Duration) ([]T, error) {
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		received := time.Now()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("list models: %w", newProviderHTTPError(resp.StatusCode, resp.Header, received, string(body), apiKey(provider)))
	}
	var payload struct {
		Data  []T             `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	const maxModelsResponseBytes = 8 << 20
	lr := &io.LimitedReader{R: resp.Body, N: maxModelsResponseBytes + 1}
	dec := json.NewDecoder(lr)
	if err := dec.Decode(&payload); err != nil {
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
	// Only a single JSON document followed by whitespace is a catalog.
	// Read to EOF within the same byte bound, including trailing bytes.
	endErr := dec.Decode(new(json.RawMessage))
	if lr.N <= 0 {
		return nil, fmt.Errorf("list models: response exceeded %d bytes limit", maxModelsResponseBytes)
	}
	if endErr != io.EOF || payload.Data == nil || len(payload.Error) > 0 && string(payload.Error) != "null" {
		return nil, errors.New("list models: invalid catalog response")
	}
	return payload.Data, nil
}

func fetchRemoteProviderModels(ctx context.Context, provider Provider, timeout time.Duration) ([]ProviderModel, error) {
	if err := validateProviderCredentials(provider); err != nil {
		return nil, err
	}
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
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
	models, err := readModelCatalog[rawProviderModel](ctx, child, resp, provider, timeout)
	if err != nil {
		return nil, err
	}
	out := make([]ProviderModel, len(models))
	for i, item := range models {
		out[i] = item.toProviderModel()
	}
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
		catalog, err := listMagpieModelsFor(ctx, provider, false, modelID)
		if item, found := catalog.lookup(modelID); found {
			if protocol == "" {
				protocol = nativeProtocol(modelID, item.NativeEndpoints)
			}
			contextWindow = item.ContextWindow
		}
		// A gateway can serve a configured direct Codex model while listing
		// only its auto and group routes. Use the native standard window for
		// this exact route, never a sibling route's extended-context limit.
		if contextWindow <= 0 && modelID == magpieCodexAstra {
			contextWindow = 272_000
		}
		if err != nil {
			if protocol == "" {
				return nil, fmt.Errorf("magpie model list unavailable: %w (set the provider protocol explicitly to bypass)", err)
			}
			if contextWindow > 0 {
				warnings = append(warnings, fmt.Sprintf("magpie model list unavailable: %v; using fallback context window %d", err, contextWindow))
			} else {
				warnings = append(warnings, fmt.Sprintf("magpie model list unavailable: %v; context window unknown", err))
			}
		}
	} else {
		contextWindow = cachedRemoteProviderContextWindow(provider, modelID)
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
