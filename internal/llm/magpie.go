package llm

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

const Version = "0.1.0"

const (
	magpieCodexAstra = "codex/gpt-6.3-astra"
	magpieAutoAstra  = "auto/gpt-6.3-astra"
)

// EffortScopedCache uses the resolved provider and upstream ID. Selection
// aliases and pool members can have different checkpoint names for this route.
func (c *Client) EffortScopedCache(model string) bool {
	return c.magpieAstraCache(model)
}

// Auto has the same task and effort boundaries on Responses, but can
// advertise a different window. Never infer either from an ID suffix.
func (c *Client) magpieAstraCache(model string) bool {
	return c.Provider.Name == store.LocalMagpieProviderName &&
		(model == magpieCodexAstra || model == magpieAutoAstra && c.Provider.Protocol == ProtocolOpenAIResponses)
}

func magpieSettingsPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "magpie", "settings.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, ".config", "magpie", "settings.json")
	if testing.Testing() {
		if rel, relErr := filepath.Rel(os.TempDir(), path); relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			panic(fmt.Sprintf("test resolved the real user magpie settings %s; isolate it with store.IsolateUserDirsForTest", path))
		}
	}
	return path
}

var magpieCacheTTL = 5 * time.Minute

type magpieModelsCacheKey struct {
	baseURL    string
	instanceID string
	keyHash    [sha256.Size]byte
}

// Entries are immutable after publication. Internal consumers can borrow
// the catalog. ListMagpieModels returns a deep copy to external callers.
type magpieModelsCacheEntry struct {
	models  []MagpieModel
	index   map[string]int
	expires time.Time
}

func (entry magpieModelsCacheEntry) lookup(id string) (MagpieModel, bool) {
	if i, ok := entry.index[id]; ok {
		return entry.models[i], true
	}
	return MagpieModel{}, false
}

type magpieModelsCall struct {
	done    chan struct{}
	entry   magpieModelsCacheEntry
	err     error
	cancel  context.CancelFunc
	waiters int
}

var (
	magpieCacheMu   sync.Mutex
	magpieModelsMap = map[magpieModelsCacheKey]magpieModelsCacheEntry{}
	magpieModelsFly = map[magpieModelsCacheKey]*magpieModelsCall{}
)

func ResetMagpieCache() {
	magpieCacheMu.Lock()
	clear(magpieModelsMap)
	clear(magpieModelsFly)
	magpieCacheMu.Unlock()
}

func DetectMagpie(ctx context.Context) (Provider, bool) {
	path := magpieSettingsPath()
	if path == "" {
		return Provider{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Provider{}, false
	}
	var settings struct {
		Port       int    `json:"port"`
		APIKey     string `json:"api_key"`
		Token      string `json:"token"`
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return Provider{}, false
	}
	expectedInstanceID := strings.TrimSpace(settings.InstanceID)
	if expectedInstanceID == "" {
		return Provider{}, false
	}
	port := settings.Port
	if port == 0 {
		port = 3425
	}
	if port < 1 || port > 65535 {
		return Provider{}, false
	}
	key := strings.TrimSpace(settings.APIKey)
	if key == "" {
		key = strings.TrimSpace(settings.Token)
	}
	if key == "" {
		key = "magpie-margo"
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := verifyMagpieIdentity(ctx, base, expectedInstanceID, defaultHTTPClient); err != nil {
		return Provider{}, false
	}
	return Provider{Name: store.LocalMagpieProviderName, BaseURL: base, APIKey: key, InstanceID: expectedInstanceID}, true
}

var magpieProbeTimeout = 2 * time.Second

// MagpieIdentityError is a terminal refusal before the model request.
// An unverified gateway must not receive a prompt or supply its diagnostic.
type MagpieIdentityError struct{ Err error }

func (e *MagpieIdentityError) Error() string { return "verify local magpie identity: " + e.Err.Error() }
func (e *MagpieIdentityError) Unwrap() error { return e.Err }

type magpieProbeTimeoutError struct{ timeout time.Duration }

func (e magpieProbeTimeoutError) Error() string {
	return fmt.Sprintf("verify local magpie identity: no response within %s", e.timeout)
}
func (e magpieProbeTimeoutError) Timeout() bool   { return true }
func (e magpieProbeTimeoutError) Temporary() bool { return true }

func verifyMagpieIdentity(ctx context.Context, baseURL, expectedInstanceID string, httpClient *http.Client) error {
	return verifyMagpieIdentityWithTimeout(ctx, baseURL, expectedInstanceID, httpClient, magpieProbeTimeout)
}

func verifyMagpieIdentityWithTimeout(ctx context.Context, baseURL, expectedInstanceID string, httpClient *http.Client, timeout time.Duration) error {
	expected := strings.TrimSpace(expectedInstanceID)
	if expected == "" {
		return &MagpieIdentityError{Err: errors.New("local magpie instance_id is required")}
	}
	if httpClient == nil {
		httpClient = defaultHTTPClient
	}
	if timeout <= 0 {
		timeout = magpieProbeTimeout
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/hello", nil)
	if err != nil {
		return &MagpieIdentityError{Err: err}
	}
	req.Header.Set("User-Agent", "Margo/"+Version)
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() == context.DeadlineExceeded {
			return &TransportError{Err: magpieProbeTimeoutError{timeout: timeout}}
		}
		if isTransientTransportError(err) {
			return &TransportError{Err: fmt.Errorf("verify local magpie identity: %w", err)}
		}
		return &MagpieIdentityError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Keep status and backoff, but never use an unverified response
		// body for diagnostics, credentials or billing classification.
		status := newProviderHTTPError(resp.StatusCode, resp.Header, time.Now(), "", "")
		return fmt.Errorf("verify local magpie identity: %w", status)
	}
	// Separate transport truncation from a fully delivered but invalid
	// identity document. A JSON decoder can report unexpected EOF for both.
	const maxHello = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHello+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() == context.DeadlineExceeded {
			return &TransportError{Err: magpieProbeTimeoutError{timeout: timeout}}
		}
		if isTransientTransportError(err) || errors.Is(err, io.ErrUnexpectedEOF) {
			return &TransportError{Err: fmt.Errorf("verify local magpie identity: %w", err)}
		}
	}
	var hello struct {
		Name       string `json:"name"`
		InstanceID string `json:"instance_id"`
	}
	if err != nil || len(body) > maxHello || json.Unmarshal(body, &hello) != nil || hello.Name != "magpie" {
		return &MagpieIdentityError{Err: errors.New("endpoint is not a trusted magpie gateway")}
	}
	actual := strings.TrimSpace(hello.InstanceID)
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return &MagpieIdentityError{Err: errors.New("instance_id mismatch")}
	}
	return nil
}

type MagpieModel struct {
	ID              string   `json:"id"`
	ToolCall        bool     `json:"tool_call"`
	ContextWindow   int      `json:"context_window"`
	NativeEndpoints []string `json:"native_endpoints"`
}

var listModelsRetryBackoff = time.Second

func cloneMagpieModels(src []MagpieModel) []MagpieModel {
	out := make([]MagpieModel, len(src))
	for i, m := range src {
		m.NativeEndpoints = append([]string(nil), m.NativeEndpoints...)
		out[i] = m
	}
	return out
}

func ListMagpieModels(ctx context.Context, provider Provider) ([]MagpieModel, error) {
	entry, err := listMagpieModelsFor(ctx, provider, false, "")
	if err != nil {
		return nil, err
	}
	return cloneMagpieModels(entry.models), nil
}

// A cached catalog missing the requested model is stale for that caller.
// Join any ongoing read for such misses. Only explicit refreshes supersede it.
func listMagpieModelsFor(ctx context.Context, provider Provider, forceRefresh bool, modelID string) (magpieModelsCacheEntry, error) {
	if err := ctx.Err(); err != nil {
		return magpieModelsCacheEntry{}, err
	}
	provider.APIKey = apiKey(provider)
	if err := validateProviderCredentials(provider); err != nil {
		return magpieModelsCacheEntry{}, err
	}
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return magpieModelsCacheEntry{}, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
	key := magpieModelsCacheKey{
		baseURL:    strings.TrimRight(provider.BaseURL, "/"),
		instanceID: provider.InstanceID,
		keyHash:    sha256.Sum256([]byte(provider.APIKey)),
	}
	now := time.Now()
	magpieCacheMu.Lock()
	if !forceRefresh {
		if entry, ok := magpieModelsMap[key]; ok && now.Before(entry.expires) {
			if _, found := entry.index[modelID]; modelID == "" || found {
				magpieCacheMu.Unlock()
				return entry, nil
			}
		}
	}
	call := magpieModelsFly[key]
	if call == nil || forceRefresh {
		loadCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &magpieModelsCall{done: make(chan struct{}), cancel: cancel}
		magpieModelsFly[key] = call
		go call.fetch(loadCtx, provider, key)
	}
	call.waiters++
	magpieCacheMu.Unlock()
	select {
	case <-ctx.Done():
		magpieCacheMu.Lock()
		call.waiters--
		if call.waiters == 0 {
			if magpieModelsFly[key] == call {
				delete(magpieModelsFly, key)
			}
			call.cancel()
		}
		magpieCacheMu.Unlock()
		return magpieModelsCacheEntry{}, ctx.Err()
	case <-call.done:
		return call.entry, call.err
	}
}

func (call *magpieModelsCall) fetch(ctx context.Context, provider Provider, key magpieModelsCacheKey) {
	defer call.cancel()
	models, err := fetchMagpieModelsWithRetry(ctx, provider)
	call.err = err
	if err == nil {
		index := make(map[string]int, len(models))
		for i, m := range models {
			if _, seen := index[m.ID]; !seen {
				index[m.ID] = i
			}
		}
		call.entry = magpieModelsCacheEntry{models: models, index: index}
	}
	magpieCacheMu.Lock()
	// A reset or a newer refresh invalidates this flight for future callers.
	if magpieModelsFly[key] == call {
		delete(magpieModelsFly, key)
		if err == nil {
			now := time.Now()
			for k, entry := range magpieModelsMap {
				if !now.Before(entry.expires) {
					delete(magpieModelsMap, k)
				}
			}
			call.entry.expires = now.Add(magpieCacheTTL)
			magpieModelsMap[key] = call.entry
		}
	}
	close(call.done)
	magpieCacheMu.Unlock()
}

func fetchMagpieModelsWithRetry(ctx context.Context, provider Provider) ([]MagpieModel, error) {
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
		if errors.As(err, new(*MagpieIdentityError)) {
			return nil, err
		}
		// A catalog retry cannot resolve an account rejection or a long
		// provider cooldown. Keep the short retry for transient failures.
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && (!httpErr.Retryable() || httpErr.StatusCode == http.StatusTooManyRequests || httpErr.RetryAfter > listModelsRetryBackoff) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

type listModelsTimeoutError struct{ timeout time.Duration }

func (e listModelsTimeoutError) Error() string {
	return fmt.Sprintf("list models: no response within %s", e.timeout)
}
func (e listModelsTimeoutError) Timeout() bool   { return true }
func (e listModelsTimeoutError) Temporary() bool { return true }

var listModelsAttemptCap = 2 * time.Minute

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
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
	if provider.InstanceID != "" {
		if err := verifyMagpieIdentityWithTimeout(ctx, provider.BaseURL, provider.InstanceID, defaultHTTPClient, attemptTimeout(ctx)); err != nil {
			return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
		}
	}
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
	models, err := readModelCatalog[MagpieModel](ctx, child, resp, provider, timeout)
	if err != nil {
		return nil, err
	}
	out := models[:0]
	for _, m := range models {
		if m.ToolCall {
			out = append(out, m)
		}
	}
	clear(models[len(out):])
	return out, nil
}

func DefaultModelSelection(modelID string) string {
	if strings.Contains(modelID, "/") {
		return "//" + modelID
	}
	return modelID
}

func FormatModelSelection(provider, modelID string) string {
	if provider == "" {
		return DefaultModelSelection(modelID)
	}
	return provider + "/" + modelID
}

func ParseModelSelection(sel string) (provider, modelID string, err error) {
	return splitModelSelection(sel)
}

func splitModelSelection(model string) (string, string, error) {
	return store.ParseModelSelection(model)
}

func ResolveModel(model string, providers []Provider) (Provider, string, error) {
	if len(providers) == 0 {
		return Provider{}, "", fmt.Errorf("no model provider is configured or detected")
	}
	name, modelID, err := splitModelSelection(model)
	if err != nil {
		return Provider{}, "", err
	}
	if name == "" {
		return providers[0], modelID, nil
	}
	for _, p := range providers {
		if p.Name == name {
			return p, modelID, nil
		}
	}
	// When an unnamed single default provider is configured, treat vendor/model
	// without a "//" escape directly as the upstream model ID.
	if len(providers) == 1 && providers[0].Name == "" {
		return providers[0], model, nil
	}
	return Provider{}, "", store.UnknownModelProvider(name)
}

func hasEndpoint(endpoints []string, want string) bool {
	for _, endpoint := range endpoints {
		if endpoint == want {
			return true
		}
	}
	return false
}

func endpointForProtocol(protocol string) string {
	switch protocol {
	case ProtocolAnthropic:
		return "/v1/messages"
	case ProtocolOpenAIResponses:
		return "/v1/responses"
	case ProtocolOpenAIChat:
		return "/v1/chat/completions"
	default:
		return ""
	}
}

func protocolForEndpoint(endpoint string) string {
	switch endpoint {
	case "/v1/messages":
		return ProtocolAnthropic
	case "/v1/responses":
		return ProtocolOpenAIResponses
	case "/v1/chat/completions":
		return ProtocolOpenAIChat
	default:
		return ""
	}
}

func nativeProtocol(model string, endpoints []string) string {
	if len(endpoints) == 0 {
		return ""
	}
	if guessed := GuessProtocol(model); hasEndpoint(endpoints, endpointForProtocol(guessed)) {
		return guessed
	}
	for _, ep := range endpoints {
		if protocol := protocolForEndpoint(ep); protocol != "" {
			return protocol
		}
	}
	return ""
}

func NativeProtocol(model string, endpoints []string) string {
	return nativeProtocol(model, endpoints)
}

func GuessProtocol(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	base := lower
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	if strings.Contains(lower, "claude") || strings.Contains(lower, "minimax") {
		return ProtocolAnthropic
	}
	if strings.HasPrefix(base, "gpt-") || strings.HasPrefix(base, "chatgpt-") ||
		strings.HasPrefix(base, "codex") || strings.Contains(base, "-codex") ||
		base == "o1" || strings.HasPrefix(base, "o1-") ||
		base == "o3" || strings.HasPrefix(base, "o3-") ||
		base == "o4" || strings.HasPrefix(base, "o4-") ||
		strings.HasPrefix(base, "computer-use") {
		return ProtocolOpenAIResponses
	}
	return ProtocolOpenAIChat
}
