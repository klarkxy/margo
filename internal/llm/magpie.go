package llm

import (
	"context"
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
	baseURL string
	apiKey  string
}

type magpieModelsCacheEntry struct {
	models  []MagpieModel
	expires time.Time
}

type magpieModelsCall struct {
	done   chan struct{}
	models []MagpieModel
	err    error
}

var (
	magpieCacheMu   sync.Mutex
	magpieCacheGen  uint64
	magpieModelsMap = map[magpieModelsCacheKey]magpieModelsCacheEntry{}
	magpieModelsFly = map[magpieModelsCacheKey]*magpieModelsCall{}
)

// ResetMagpieCache clears in-process Magpie model-list caches and advances
// the cache generation so in-flight requests cannot write stale snapshots back.
func ResetMagpieCache() {
	magpieCacheMu.Lock()
	magpieCacheGen++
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

// magpieProbeTimeoutError reports an internal /api/hello identity-probe timeout
// while the caller's context is still valid. It implements net.Error so the
// service classifies it as transient and retries, without unwrapping to
// context.DeadlineExceeded.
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
		return errors.New("local magpie instance_id is required")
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
		return err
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
		wrapped := fmt.Errorf("verify local magpie identity: %w", err)
		if isTransientTransportError(err) {
			return &TransportError{Err: wrapped}
		}
		return wrapped
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("verify local magpie identity: unexpected status %d", resp.StatusCode)
	}
	var hello struct {
		Name       string `json:"name"`
		InstanceID string `json:"instance_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&hello); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() == context.DeadlineExceeded {
			return &TransportError{Err: magpieProbeTimeoutError{timeout: timeout}}
		}
		return errors.New("verify local magpie identity: endpoint is not a trusted magpie gateway")
	}
	if hello.Name != "magpie" {
		return errors.New("verify local magpie identity: endpoint is not a trusted magpie gateway")
	}
	actual := strings.TrimSpace(hello.InstanceID)
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return errors.New("verify local magpie identity: instance_id mismatch")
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
	models, _, err := listMagpieModels(ctx, provider, false)
	return models, err
}

func listMagpieModels(ctx context.Context, provider Provider, forceRefresh bool) ([]MagpieModel, bool, error) {
	if err := validateProviderCredentials(provider); err != nil {
		return nil, false, err
	}
	if _, err := ValidateBaseURL(provider.BaseURL); err != nil {
		return nil, false, fmt.Errorf("provider %q: %w", provider.Name, err)
	}
	key := magpieModelsCacheKey{
		baseURL: strings.TrimRight(provider.BaseURL, "/"),
		apiKey:  apiKey(provider),
	}
	now := time.Now()
	magpieCacheMu.Lock()
	if !forceRefresh {
		if entry, ok := magpieModelsMap[key]; ok && now.Before(entry.expires) {
			models := cloneMagpieModels(entry.models)
			magpieCacheMu.Unlock()
			return models, true, nil
		}
	}
	if !forceRefresh {
		if call, ok := magpieModelsFly[key]; ok {
			magpieCacheMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, false, ctx.Err()
			case <-call.done:
				if call.err != nil {
					return nil, false, call.err
				}
				return cloneMagpieModels(call.models), false, nil
			}
		}
	}
	gen := magpieCacheGen
	call := &magpieModelsCall{done: make(chan struct{})}
	magpieModelsFly[key] = call
	magpieCacheMu.Unlock()

	go func() {
		// Decouple the shared in-flight request from the first caller's
		// cancellation so aborting one review never poisons concurrent healthy
		// callers awaiting the same /v1/models fetch. Per-attempt timeouts are
		// governed by listModelsAttemptCap (2m) so cold startups succeed and
		// timeouts remain classified as transient listModelsTimeoutError.
		models, err := fetchMagpieModelsWithRetry(context.WithoutCancel(ctx), provider)
		magpieCacheMu.Lock()
		if magpieModelsFly[key] == call {
			delete(magpieModelsFly, key)
		}
		if err == nil && magpieCacheGen == gen {
			magpieModelsMap[key] = magpieModelsCacheEntry{
				models:  cloneMagpieModels(models),
				expires: time.Now().Add(magpieCacheTTL),
			}
		}
		call.models = models
		call.err = err
		close(call.done)
		magpieCacheMu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-call.done:
		if call.err != nil {
			return nil, false, call.err
		}
		return cloneMagpieModels(call.models), false, nil
	}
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, fmt.Errorf("list models: %w", &HTTPError{StatusCode: resp.StatusCode, Body: SanitizeErrorBody(string(body))})
	}
	var payload struct {
		Data []MagpieModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || child.Err() == context.DeadlineExceeded) {
			return nil, &TransportError{Err: listModelsTimeoutError{timeout}}
		}
		if isTransientTransportError(err) || (ctx.Err() == nil && errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, &TransportError{Err: err}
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

func DefaultModelSelection(modelID string) string {
	if strings.Contains(modelID, "/") {
		return "//" + modelID
	}
	return modelID
}

func splitModelSelection(model string) (string, string, error) {
	if model == "" || strings.TrimSpace(model) != model {
		return "", "", fmt.Errorf("model ID must be nonempty with no surrounding whitespace")
	}
	if modelID, ok := strings.CutPrefix(model, "//"); ok {
		if modelID == "" || strings.TrimSpace(modelID) != modelID {
			return "", "", fmt.Errorf("model ID must be nonempty with no surrounding whitespace")
		}
		return "", modelID, nil
	}
	name, modelID, qualified := strings.Cut(model, "/")
	if !qualified {
		return "", model, nil
	}
	if name == "" || strings.TrimSpace(name) != name || modelID == "" || strings.TrimSpace(modelID) != modelID {
		return "", "", fmt.Errorf("expected model selection in provider/model format")
	}
	return name, modelID, nil
}

func unknownModelProvider(name string) error {
	return fmt.Errorf("unknown model provider %q; use a configured provider name before the first slash", name)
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
	return Provider{}, "", unknownModelProvider(name)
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
