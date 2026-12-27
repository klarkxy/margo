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
	ID               string `json:"id"`
	ContextWindow    int    `json:"context_window"`
	MaxOutput        int    `json:"max_output,omitempty"`
	Reasoning        *bool  `json:"reasoning,omitempty"`
	ToolCall         *bool  `json:"tool_call,omitempty"`
	ToolCallSource   string `json:"tool_call_source,omitempty"`
	StructuredOutput *bool  `json:"structured_output,omitempty"`
}

// ProviderRejectsTools reports whether the provider itself explicitly marked
// this model as not supporting tool calls. Snapshot metadata alone never hides
// a model returned by a provider's catalog.
func (m ProviderModel) ProviderRejectsTools() bool {
	return m.ToolCall != nil && !*m.ToolCall && m.ToolCallSource != MetadataSourceSnapshot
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
			out = append(out, ProviderModel{ID: model.ID, ContextWindow: model.ContextWindow, ToolCall: &toolCall, ToolCallSource: MetadataSourceProvider})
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
	// callers may reorder it or change optional capability flags.
	out := slices.Clone(models)
	for i := range out {
		out[i] = enrichProviderModelWithSnapshot(provider, out[i])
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
	ID               string          `json:"id"`
	ContextWindow    int             `json:"context_window"`
	ContextLength    int             `json:"context_length"`
	MaxContextLength int             `json:"max_context_length"`
	InputTokenLimit  int             `json:"input_token_limit"`
	MaxInputTokens   int             `json:"max_input_tokens"`
	MaxModelLen      int             `json:"max_model_len"`
	MaxOutput        json.RawMessage `json:"max_output,omitempty"`
	MaxOutputTokens  json.RawMessage `json:"max_output_tokens,omitempty"`
	OutputTokenLimit json.RawMessage `json:"output_token_limit,omitempty"`
	TopProvider      json.RawMessage `json:"top_provider,omitempty"`
	Limit            json.RawMessage `json:"limit,omitempty"`
	Reasoning        json.RawMessage `json:"reasoning,omitempty"`
	ToolCall         *bool           `json:"tool_call,omitempty"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
}

func parseOptionalPositiveInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil || v <= 0 {
		return 0
	}
	return v
}

func parseOptionalBool(raw json.RawMessage) *bool {
	if len(raw) == 0 {
		return nil
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return &v
}

func parseOptionalTopProvider(raw json.RawMessage) (contextLength, maxCompletion int) {
	if len(raw) == 0 {
		return 0, 0
	}
	var tp struct {
		ContextLength       json.RawMessage `json:"context_length"`
		MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal(raw, &tp); err != nil {
		return 0, 0
	}
	return parseOptionalPositiveInt(tp.ContextLength), parseOptionalPositiveInt(tp.MaxCompletionTokens)
}

func parseOptionalLimit(raw json.RawMessage) (contextLimit, outputLimit int) {
	if len(raw) == 0 {
		return 0, 0
	}
	var lim struct {
		Context json.RawMessage `json:"context"`
		Output  json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &lim); err != nil {
		return 0, 0
	}
	return parseOptionalPositiveInt(lim.Context), parseOptionalPositiveInt(lim.Output)
}

func (m rawProviderModel) toProviderModel() ProviderModel {
	topCtx, topOut := parseOptionalTopProvider(m.TopProvider)
	limCtx, limOut := parseOptionalLimit(m.Limit)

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
	if cw <= 0 {
		cw = topCtx
	}
	if cw <= 0 {
		cw = limCtx
	}
	if cw < 0 {
		cw = 0
	}

	maxOut := parseOptionalPositiveInt(m.MaxOutput)
	if maxOut <= 0 {
		maxOut = parseOptionalPositiveInt(m.MaxOutputTokens)
	}
	if maxOut <= 0 {
		maxOut = parseOptionalPositiveInt(m.OutputTokenLimit)
	}
	if maxOut <= 0 {
		maxOut = topOut
	}
	if maxOut <= 0 {
		maxOut = limOut
	}

	toolCall := cloneBoolPtr(m.ToolCall)
	toolCallSource := ""
	if toolCall != nil {
		toolCallSource = MetadataSourceProvider
	}
	return ProviderModel{
		ID:               m.ID,
		ContextWindow:    cw,
		MaxOutput:        maxOut,
		Reasoning:        parseOptionalBool(m.Reasoning),
		ToolCall:         toolCall,
		ToolCallSource:   toolCallSource,
		StructuredOutput: parseOptionalBool(m.StructuredOutput),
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

// lookupProviderModel merges duplicate model ID entries field-by-field so an
// earlier entry without context_window or capability fields cannot shadow valid
// provider metadata reported by a later entry with the same ID.
func lookupProviderModel(models []ProviderModel, modelID string) (ProviderModel, bool) {
	var merged ModelMetadata
	found := false
	for _, item := range models {
		if item.ID != modelID {
			continue
		}
		found = true
		merged = mergeModelMetadata(merged, ModelMetadata{
			ContextWindow:    item.ContextWindow,
			MaxOutput:        item.MaxOutput,
			Reasoning:        item.Reasoning,
			ToolCall:         item.ToolCall,
			StructuredOutput: item.StructuredOutput,
		})
	}
	if !found {
		return ProviderModel{}, false
	}
	toolCallSource := ""
	if merged.ToolCall != nil {
		toolCallSource = MetadataSourceProvider
	}
	return ProviderModel{
		ID:               modelID,
		ContextWindow:    merged.ContextWindow,
		MaxOutput:        merged.MaxOutput,
		Reasoning:        merged.Reasoning,
		ToolCall:         merged.ToolCall,
		ToolCallSource:   toolCallSource,
		StructuredOutput: merged.StructuredOutput,
	}, true
}

func lookupModelContextWindow(models []ProviderModel, modelID string) int {
	if item, ok := lookupProviderModel(models, modelID); ok && item.ContextWindow > 0 {
		return item.ContextWindow
	}
	return 0
}

func cachedRemoteProviderModel(provider Provider, modelID string) (ProviderModel, bool) {
	if strings.TrimSpace(provider.BaseURL) == "" {
		return ProviderModel{}, false
	}
	cacheKey := remoteModelsCacheKey(provider)
	remoteModelsCacheMu.Lock()
	entry, ok := remoteModelsCache[cacheKey]
	remoteModelsCacheMu.Unlock()
	if !ok || entry.failed || time.Since(entry.fetchedAt) > remoteModelsCacheTTL {
		return ProviderModel{}, false
	}
	return lookupProviderModel(entry.models, modelID)
}

func cachedRemoteProviderContextWindow(provider Provider, modelID string) int {
	if item, ok := cachedRemoteProviderModel(provider, modelID); ok && item.ContextWindow > 0 {
		return item.ContextWindow
	}
	return 0
}

// LookupRemoteContextWindow returns the declared context window for a non-Magpie
// provider model, populating the TTL cache via a singleflight best-effort
// GET /v1/models request when the cache is cold or expired. When the provider
// omits context window metadata or the lookup fails while ctx is still active,
// it falls back to the offline models.dev snapshot before returning 0.
func LookupRemoteContextWindow(ctx context.Context, provider Provider, modelID string) int {
	if provider.Name == store.LocalMagpieProviderName || strings.TrimSpace(provider.BaseURL) == "" || modelID == "" {
		return 0
	}
	if ctx.Err() != nil {
		return 0
	}
	// A lookup may join a longer catalog fetch started by the tray. Keep
	// the shorter deadline even when this caller did not start the read.
	lookupCtx, cancel := context.WithTimeout(ctx, remoteContextWindowLookupTimeout)
	defer cancel()
	models, err := loadRemoteCatalog(lookupCtx, provider, catalogWindow)
	if ctx.Err() != nil {
		return 0
	}
	if err == nil {
		if cw := lookupModelContextWindow(models, modelID); cw > 0 {
			return cw
		}
	}
	if snap, ok := LookupModelSnapshot(provider, modelID); ok && snap.ContextWindow > 0 {
		return snap.ContextWindow
	}
	return 0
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
	Client              *Client
	Provider            Provider
	Model               string
	Protocol            string
	Doctor              []store.DoctorResult
	ContextWindow       int
	MaxOutput           int
	Reasoning           *bool
	ToolCall            *bool
	StructuredOutput    *bool
	ContextWindowSource string
	Warnings            []string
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
	explicitContextWindow, explicitMaxOutput := store.LookupModelLimits(cfg, model, modelID)
	protocol := provider.Protocol
	if modelSettings.Protocol != "" {
		protocol = modelSettings.Protocol
	}
	var meta ModelMetadata
	contextWindowSource := ""
	var warnings []string
	if provider.Name == store.LocalMagpieProviderName {
		catalog, err := listMagpieModelsFor(ctx, provider, false, modelID)
		if item, found := catalog.lookup(modelID); found {
			if protocol == "" {
				protocol = nativeProtocol(modelID, item.NativeEndpoints)
			}
			if item.ContextWindow > 0 {
				meta.ContextWindow = item.ContextWindow
				contextWindowSource = MetadataSourceProvider
			}
			toolCall := item.ToolCall
			meta.ToolCall = &toolCall
		}
		// A gateway can serve a configured direct Codex model while listing
		// only its auto and group routes. Use the native standard window for
		// this exact route, never a sibling route's extended-context limit.
		if meta.ContextWindow <= 0 && modelID == magpieCodexAstra {
			meta.ContextWindow = 272_000
			contextWindowSource = MetadataSourceProvider
		}
		var explicitContext bool
		meta, explicitContext = applyExplicitModelLimits(meta, explicitContextWindow, explicitMaxOutput)
		if explicitContext {
			contextWindowSource = MetadataSourceConfig
		}
		if err != nil {
			if protocol == "" {
				return nil, fmt.Errorf("magpie model list unavailable: %w (set the provider protocol explicitly to bypass)", err)
			}
			if meta.ContextWindow > 0 {
				warnings = append(warnings, fmt.Sprintf("magpie model list unavailable: %v; using fallback context window %d", err, meta.ContextWindow))
			} else {
				warnings = append(warnings, fmt.Sprintf("magpie model list unavailable: %v; context window unknown", err))
			}
		}
	}
	var results []store.DoctorResult
	if protocol == "" {
		var err error
		protocol, results, err = ProtocolForModel(ctx, provider, modelID)
		if err != nil {
			return nil, err
		}
	} else if provider.Protocol == "" && modelSettings.Protocol == "" && provider.Name == store.LocalMagpieProviderName {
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
	if provider.Name != store.LocalMagpieProviderName {
		if provModel, ok := cachedRemoteProviderModel(provider, modelID); ok {
			meta = ModelMetadata{
				ContextWindow:    provModel.ContextWindow,
				MaxOutput:        provModel.MaxOutput,
				Reasoning:        cloneBoolPtr(provModel.Reasoning),
				ToolCall:         cloneBoolPtr(provModel.ToolCall),
				StructuredOutput: cloneBoolPtr(provModel.StructuredOutput),
			}
			if meta.ContextWindow > 0 {
				contextWindowSource = MetadataSourceProvider
			}
		}
		if snap, ok := LookupModelSnapshot(provider, modelID); ok {
			if meta.ContextWindow <= 0 && snap.ContextWindow > 0 {
				contextWindowSource = MetadataSourceSnapshot
			}
			meta = mergeModelMetadata(meta, snap)
		}
		var explicitContext bool
		meta, explicitContext = applyExplicitModelLimits(meta, explicitContextWindow, explicitMaxOutput)
		if explicitContext {
			contextWindowSource = MetadataSourceConfig
		}
	}
	client := &Client{Provider: provider, UserAgent: "Margo/" + Version, IdleTimeout: 120 * time.Second}
	return &ResolvedModel{
		Client:              client,
		Provider:            provider,
		Model:               modelID,
		Protocol:            protocol,
		Doctor:              results,
		ContextWindow:       meta.ContextWindow,
		MaxOutput:           meta.MaxOutput,
		Reasoning:           meta.Reasoning,
		ToolCall:            meta.ToolCall,
		StructuredOutput:    meta.StructuredOutput,
		ContextWindowSource: contextWindowSource,
		Warnings:            warnings,
	}, nil
}
