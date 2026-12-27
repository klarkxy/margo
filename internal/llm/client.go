package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

const (
	ProtocolOpenAIChat      = store.ProtocolOpenAIChat
	ProtocolOpenAIResponses = store.ProtocolOpenAIResponses
	ProtocolAnthropic       = store.ProtocolAnthropic
)

type Provider struct {
	Name       string `json:"name"`
	Protocol   string `json:"protocol,omitempty"`
	BaseURL    string `json:"base_url"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	APIKey     string `json:"-"`
	InstanceID string `json:"-"`
}

type Client struct {
	Provider    Provider
	HTTPClient  *http.Client
	UserAgent   string
	IdleTimeout time.Duration

	rejectedFields sync.Map
}

type rejectedFieldKey struct {
	baseURL  string
	protocol string
	field    string
	model    string
}

var (
	rejectedFieldsMu    sync.RWMutex
	rejectedFieldsCache = map[rejectedFieldKey]struct{}{}
)

func ResetRejectedFieldsForTest() {
	rejectedFieldsMu.Lock()
	clear(rejectedFieldsCache)
	rejectedFieldsMu.Unlock()
}

func rejectedFieldBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return ""
	}
	if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1")
		u.RawPath = ""
		return u.String()
	}
	return strings.TrimSuffix(base, "/v1")
}

func rejectedFieldCacheKey(baseURL, protocol, field, model string) rejectedFieldKey {
	return rejectedFieldKey{
		baseURL:  rejectedFieldBaseURL(baseURL),
		protocol: protocol,
		field:    field,
		model:    strings.ToLower(strings.TrimSpace(model)),
	}
}

func (c *Client) isFieldRejected(protocol, field, model string) bool {
	key := rejectedFieldCacheKey(c.Provider.BaseURL, protocol, field, model)
	if _, ok := c.rejectedFields.Load(key); ok {
		return true
	}
	if key.baseURL == "" {
		return false
	}
	rejectedFieldsMu.RLock()
	_, ok := rejectedFieldsCache[key]
	rejectedFieldsMu.RUnlock()
	return ok
}

func (c *Client) markFieldRejected(protocol, field, model string) {
	key := rejectedFieldCacheKey(c.Provider.BaseURL, protocol, field, model)
	c.rejectedFields.Store(key, struct{}{})
	if key.baseURL == "" {
		return
	}
	rejectedFieldsMu.Lock()
	rejectedFieldsCache[key] = struct{}{}
	rejectedFieldsMu.Unlock()
}

var defaultHTTPTransport = newSharedTransport()

var defaultHTTPClient = &http.Client{
	Transport:     defaultHTTPTransport,
	CheckRedirect: checkRedirectPolicy,
}

func newSharedTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}
	tr := base.Clone()
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 32
	tr.IdleConnTimeout = 90 * time.Second
	return tr
}

func rawSchema(schema json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(schema)
	if len(trimmed) == 0 {
		return json.RawMessage("{}")
	}
	return trimmed
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		if c.HTTPClient.CheckRedirect != nil {
			return c.HTTPClient
		}
		cl := *c.HTTPClient
		cl.CheckRedirect = checkRedirectPolicy
		return &cl
	}
	return defaultHTTPClient
}

func (c *Client) idleTimeout(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	if c.IdleTimeout > 0 {
		return c.IdleTimeout
	}
	return 120 * time.Second
}

func apiKey(p Provider) string {
	key := p.APIKey
	if key == "" && p.APIKeyEnv != "" {
		key = strings.TrimSpace(os.Getenv(p.APIKeyEnv))
	}
	return key
}

var ErrMissingAPIKey = errors.New("missing provider API key")

func validateProviderCredentials(p Provider) error {
	if p.APIKeyEnv != "" && apiKey(p) == "" {
		return fmt.Errorf("%w: provider %q: no API key is stored in the OS credential store and environment variable %q is not set or is empty", ErrMissingAPIKey, p.Name, p.APIKeyEnv)
	}
	return nil
}

func endpoint(base, path string) string {
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(path, "/v1/") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

func effectiveSessionID(req Request) string {
	if req.SessionID != "" {
		return req.SessionID
	}
	return PromptCacheKey(req.System, firstUserText(req.Messages))
}

func (c *Client) newRequest(ctx context.Context, protocol string, payload any, sessionID string) (*http.Request, error) {
	var path string
	switch protocol {
	case ProtocolOpenAIChat:
		path = "/v1/chat/completions"
	case ProtocolOpenAIResponses:
		path = "/v1/responses"
	case ProtocolAnthropic:
		path = "/v1/messages"
	default:
		return nil, fmt.Errorf("unknown protocol %q", protocol)
	}
	if _, err := ValidateBaseURL(c.Provider.BaseURL); err != nil {
		return nil, fmt.Errorf("provider %q: %w", c.Provider.Name, err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(c.Provider.BaseURL, path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if key := apiKey(c.Provider); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		if protocol == ProtocolAnthropic {
			req.Header.Set("x-api-key", key)
		}
	}
	if sessionID != "" {
		req.Header.Set("session_id", sessionID)
		req.Header.Set("X-Session-Id", sessionID)
	}
	if protocol == ProtocolAnthropic {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	return req, nil
}

type streamBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *streamBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

type streamAuthKey struct{}
type streamAuth struct{ accepted, denied func() }

// WithStreamAuth ties authentication observations to the model response,
// before logging, usage callbacks or cleanup can reorder them.
func WithStreamAuth(ctx context.Context, accepted, denied func()) context.Context {
	return context.WithValue(ctx, streamAuthKey{}, streamAuth{accepted: accepted, denied: denied})
}

func notifyUnauthorized(ctx context.Context) {
	if auth, ok := ctx.Value(streamAuthKey{}).(streamAuth); ok && auth.denied != nil {
		auth.denied()
	}
}

// ObserveStreamResult also covers streamers that do not use Client.post.
// A late completion is billed by the caller but cannot signal recovery.
func ObserveStreamResult(ctx context.Context, err error) {
	if err != nil {
		var rejection *HTTPError
		if errors.As(err, &rejection) && rejection.StatusCode == http.StatusUnauthorized {
			notifyUnauthorized(ctx)
		}
		return
	}
	if auth, ok := ctx.Value(streamAuthKey{}).(streamAuth); ok && auth.accepted != nil && ctx.Err() == nil {
		auth.accepted()
	}
}

func (c *Client) post(ctx context.Context, protocol string, payload any, sessionID string, idle time.Duration) (*http.Response, error) {
	req, err := c.newRequest(ctx, protocol, payload, sessionID)
	if err != nil {
		return nil, &RequestError{Err: err}
	}
	if c.Provider.InstanceID != "" {
		if err := verifyMagpieIdentity(ctx, c.Provider.BaseURL, c.Provider.InstanceID, c.httpClient()); err != nil {
			return nil, fmt.Errorf("provider %q: %w", c.Provider.Name, err)
		}
	}
	resp, _, err := c.doModelRequest(ctx, protocol, req, idle)
	return resp, err
}

func (c *Client) doModelRequest(ctx context.Context, protocol string, req *http.Request, idle time.Duration) (*http.Response, context.CancelFunc, error) {
	httpClient := c.httpClient()
	// The SSE reader cannot detect silence before the first response
	// headers. The caller's turn deadline still covers the response body.
	sendCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(idle, cancel)
	resp, err := httpClient.Do(req.WithContext(sendCtx))
	expired := !timer.Stop()
	if err != nil || expired {
		cancel()
		if err == nil {
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if expired {
			return nil, nil, &StreamIdleError{Idle: idle, BeforeHeaders: true}
		}
		if isTransientTransportError(err) {
			return nil, nil, &TransportError{Err: err}
		}
		return nil, nil, &RequestError{Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// A stalled error body must not conceal an explicit rejection or
		// move a Retry-After deadline forward by the time spent reading it.
		received := time.Now()
		defer cancel()
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			notifyUnauthorized(ctx)
		}
		bodyTimer := time.AfterFunc(idle, cancel)
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		bodyTimer.Stop()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		e := newProviderHTTPError(resp.StatusCode, resp.Header, received, string(b), apiKey(c.Provider))
		classifyHTTPFieldRejection(e, protocol, b)
		return nil, nil, e
	}
	resp.Body = &streamBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, cancel, nil
}

func classifyHTTPFieldRejection(e *HTTPError, protocol string, rawBody []byte) {
	if e == nil || (e.StatusCode != 400 && e.StatusCode != 422) {
		return
	}
	lowerBody := strings.ToLower(e.Body)
	switch protocol {
	case ProtocolOpenAIChat:
		e.chatCacheKeyRejected = strings.Contains(lowerBody, "prompt_cache_key") || fieldRejectedError(rawBody, "prompt_cache_key")
		e.chatReasoningEffortRejected = isUnsupportedFieldError(rawBody, lowerBody, "reasoning_effort")
	case ProtocolOpenAIResponses:
		if !strings.Contains(lowerBody, "encrypted_content") && !strings.Contains(lowerBody, "include") {
			e.responsesReasoningRejected = isUnsupportedFieldError(rawBody, lowerBody, "reasoning.effort", "reasoning")
		} else if strings.Contains(lowerBody, "reasoning.effort") {
			e.responsesReasoningRejected = isUnsupportedFieldError(rawBody, lowerBody, "reasoning.effort")
		}
	case ProtocolAnthropic:
		e.anthropicThinkingRejected = isUnsupportedFieldError(rawBody, lowerBody, "thinking", "budget_tokens")
	}
}

func fieldRejectedError(body []byte, field string) bool {
	var failure struct {
		Error struct {
			Param string `json:"param"`
		} `json:"error"`
		Detail []struct {
			Loc []any `json:"loc"`
		} `json:"detail"`
	}
	if json.Unmarshal(body, &failure) != nil {
		return false
	}
	if failure.Error.Param == field {
		return true
	}
	for _, detail := range failure.Detail {
		for _, loc := range detail.Loc {
			if loc == field {
				return true
			}
		}
	}
	return false
}

// isUnsupportedFieldError reports whether an HTTP 400/422 error body indicates
// that one of fields is unknown/unsupported as a request parameter (rather than
// an invalid enum value or a combination conflict with another parameter such
// as tool_choice or max_tokens).
func isUnsupportedFieldError(body []byte, sanitizedLower string, fields ...string) bool {
	var failure struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
		Detail []struct {
			Type string `json:"type"`
			Loc  []any  `json:"loc"`
			Msg  string `json:"msg"`
		} `json:"detail"`
	}
	parsed := json.Unmarshal(body, &failure) == nil

	matchesField := func(s string) bool {
		lower := strings.ToLower(s)
		for _, f := range fields {
			if lower == f || strings.Contains(lower, f) {
				return true
			}
		}
		return false
	}

	paramMatch := false
	locMatch := false
	locExtra := false
	locValueErr := false
	msgLower := sanitizedLower
	if parsed {
		if failure.Error.Message != "" {
			msgLower = strings.ToLower(failure.Error.Message)
		}
		if failure.Error.Param != "" && matchesField(failure.Error.Param) {
			paramMatch = true
		}
		for _, detail := range failure.Detail {
			hit := false
			for _, loc := range detail.Loc {
				if s, ok := loc.(string); ok && matchesField(s) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			locMatch = true
			dType := strings.ToLower(detail.Type)
			dMsg := strings.ToLower(detail.Msg)
			if strings.Contains(dType, "enum") || strings.Contains(dType, "literal") || strings.Contains(dType, "value_error") {
				locValueErr = true
			}
			if dType == "extra_forbidden" || containsAnySubstr(dMsg,
				"extra", "not permitted", "unknown", "unsupported", "unrecognized", "not allowed", "unexpected",
			) {
				locExtra = true
			}
		}
	}

	if !paramMatch && !locMatch && !matchesField(msgLower) {
		return false
	}
	if locValueErr {
		return false
	}
	if parsed {
		switch strings.ToLower(strings.TrimSpace(failure.Error.Code)) {
		case "invalid_value", "invalid_enum", "enum":
			return false
		}
	}
	// Reject value/range errors and cross-parameter conflicts so they never
	// disable effort/thinking permanently for the model.
	if containsAnySubstr(msgLower,
		"invalid value",
		"must be one of",
		"supported values",
		"allowed values",
		"valid values",
		"expected one of",
		"tool_choice",
		"cannot be used with",
		"cannot be combined",
		"max_tokens",
		"must be greater than",
		"must be less than",
		"at least",
		"minimum",
		"maximum",
	) {
		return false
	}

	if locExtra {
		return true
	}
	if parsed {
		switch strings.ToLower(strings.TrimSpace(failure.Error.Code)) {
		case "unknown_parameter", "unsupported_parameter", "extra_forbidden", "unrecognized_request_argument":
			return true
		}
	}
	return containsAnySubstr(msgLower,
		"unknown parameter",
		"unknown field",
		"unrecognized",
		"extra field",
		"extra inputs are not permitted",
		"unexpected keyword",
		"unexpected field",
		"additional properties are not allowed",
		"unsupported parameter",
		"unsupported field",
		"unsupported option",
		"not supported",
		"does not support",
		"not allowed",
		"not permitted",
	)
}

func containsAnySubstr(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func parseRetryAfter(header http.Header, now time.Time) time.Duration {
	if header == nil {
		return 0
	}
	if text := strings.TrimSpace(header.Get("Retry-After")); text != "" {
		if seconds, err := strconv.ParseUint(text, 10, 64); err == nil {
			if seconds > 0 && seconds <= math.MaxInt64/uint64(time.Second) {
				return time.Duration(seconds) * time.Second
			}
		} else if date, err := http.ParseTime(text); err == nil && date.After(now) {
			d := date.Sub(now)
			if date.Equal(now.Add(d)) {
				return d
			}
		}
	}
	if msText := strings.TrimSpace(header.Get("Retry-After-Ms")); msText != "" {
		if ms, err := strconv.ParseUint(msText, 10, 64); err == nil && ms > 0 && ms <= math.MaxInt64/uint64(time.Millisecond) {
			return time.Duration(ms) * time.Millisecond
		}
	}
	return 0
}

func (c *Client) Stream(ctx context.Context, req Request) iter.Seq2[Event, error] {
	protocol := c.Provider.Protocol
	if protocol == "" {
		protocol = ProtocolOpenAIChat
	}
	switch protocol {
	case ProtocolOpenAIChat:
		return c.streamOpenAIChat(ctx, req)
	case ProtocolOpenAIResponses:
		return c.streamOpenAIResponses(ctx, req)
	case ProtocolAnthropic:
		return c.streamAnthropic(ctx, req)
	default:
		return func(yield func(Event, error) bool) {
			yield(Event{}, fmt.Errorf("unknown protocol %q", protocol))
		}
	}
}
