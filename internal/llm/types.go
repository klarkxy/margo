package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type Usage struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
	Reasoning     int `json:"reasoning"`
}

func (u *Usage) Add(o Usage) {
	u.UncachedInput += o.UncachedInput
	u.CacheRead += o.CacheRead
	u.CacheWrite += o.CacheWrite
	u.Output += o.Output
	u.Reasoning += o.Reasoning
}

func (u Usage) Total() int {
	return u.UncachedInput + u.CacheRead + u.CacheWrite + u.Output
}

// BudgetOutputTokens counts reasoning whether reported separately or as part
// of output. Apply it per request before adding usage from different requests.
func (u Usage) BudgetOutputTokens() int {
	return max(0, u.Output, u.Reasoning)
}

func (u Usage) CacheHitRate() float64 {
	den := u.UncachedInput + u.CacheRead + u.CacheWrite
	if den == 0 {
		return 0
	}
	return float64(u.CacheRead) / float64(den)
}

func (u Usage) ReasoningShare() float64 {
	den := u.Total()
	if den <= 0 || u.Reasoning <= 0 {
		return 0
	}
	if u.Reasoning > den {
		return 1
	}
	return float64(u.Reasoning) / float64(den)
}

type ReasoningBlock struct {
	Index            int             `json:"index,omitempty"`
	Protocol         string          `json:"protocol,omitempty"`
	Model            string          `json:"model,omitempty"`
	Text             string          `json:"text,omitempty"`
	Signature        string          `json:"signature,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	Raw              json.RawMessage `json:"raw,omitempty"`
	TextDelta        string          `json:"-"`
	SignatureDelta   string          `json:"-"`
	Complete         bool            `json:"-"`
}

type ToolUse struct {
	Index int             `json:"index,omitempty"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Args  json.RawMessage `json:"args"`
}

type ToolResult struct {
	ToolUseID string `json:"tool_use_id"`
	Content   string `json:"content"`
	IsError   bool   `json:"is_error,omitempty"`
}

type PartKind int

const (
	PartText PartKind = iota
	PartToolUse
	PartToolResult
	PartReasoning
)

type Part struct {
	Kind        PartKind        `json:"kind"`
	Index       int             `json:"index,omitempty"`
	HasIndex    bool            `json:"has_index,omitempty"`
	Text        string          `json:"text,omitempty"`
	Phase       string          `json:"phase,omitempty"`
	PhaseModel  string          `json:"phase_model,omitempty"`
	PhaseProto  string          `json:"phase_protocol,omitempty"`
	ToolUse     *ToolUse        `json:"tool_use,omitempty"`
	ToolResult  *ToolResult     `json:"tool_result,omitempty"`
	Reasoning   *ReasoningBlock `json:"reasoning,omitempty"`
	Cache       bool            `json:"-"`
	AttemptOnly bool            `json:"-"` // A local reminder, never part of a persisted transcript.
}

type Message struct {
	Role  string `json:"role"`
	Parts []Part `json:"parts"`
}

func TextMessage(role, text string) Message {
	return Message{Role: role, Parts: []Part{{Kind: PartText, Text: text}}}
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

const ToolChoiceNone = "none"

type Request struct {
	Model       string
	System      string
	Messages    []Message
	Tools       []ToolDef
	ToolChoice  string
	Effort      string
	SessionID   string
	MaxTokens   int
	IdleTimeout time.Duration
}

type EventKind int

const (
	EventTextDelta EventKind = iota
	EventReasoningDelta
	EventToolCallStart
	EventToolCallArgsDelta
	EventToolCallEnd
	EventUsage
	EventDone
)

type ToolCallDelta struct {
	Index int    `json:"index"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	// A fragment on EventToolCallArgsDelta. A nonempty value on
	// EventToolCallEnd is a complete snapshot replacing all fragments.
	Args string `json:"args,omitempty"`
}

type Event struct {
	Kind       EventKind       `json:"kind"`
	Index      int             `json:"index,omitempty"`
	HasIndex   bool            `json:"has_index,omitempty"`
	MessageID  string          `json:"-"`
	Text       string          `json:"text,omitempty"`
	Phase      string          `json:"phase,omitempty"`
	PhaseModel string          `json:"-"`
	PhaseProto string          `json:"-"`
	Reasoning  *ReasoningBlock `json:"reasoning,omitempty"`
	ToolCall   *ToolCallDelta  `json:"tool_call,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
}

type HTTPError struct {
	StatusCode    int
	Body          string
	RetryAfter    time.Duration
	RetryAfterAt  time.Time
	ExplicitReset bool // True when RetryAfter/RetryAfterAt came from a provider Retry-After header or dated reset timestamp.

	chatCacheKeyRejected        bool
	chatCacheKeyUnsupported     bool
	chatReasoningEffortRejected bool
	responsesReasoningRejected  bool
	anthropicThinkingRejected   bool
	quotaChecked                bool
	quotaExhausted              bool
	quotaHeaderOnly             bool
	longUsageWindow             bool
}

func (e *HTTPError) Error() string {
	body := e.Body
	if json.Valid([]byte(strings.TrimSpace(body))) && strings.HasPrefix(strings.TrimSpace(body), "{") {
		body = SanitizeErrorBody(body)
	} else {
		body = SanitizeErrorText(body)
	}
	if body == "" {
		return fmt.Sprintf("model API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("model API returned HTTP %d: %s", e.StatusCode, body)
}

// IsQuotaExhausted requires an explicit billing or usage allowance signal.
// A request-specific paid feature, bare 403 permission denial, bare billing_error,
// or a short rate limit is not enough.
func (e *HTTPError) IsQuotaExhausted() bool {
	if e == nil || (e.StatusCode != http.StatusPaymentRequired && e.StatusCode != http.StatusForbidden && e.StatusCode != http.StatusTooManyRequests) {
		return false
	}
	return e.quotaExhausted || !e.quotaChecked && isQuotaExhaustedBody(e.Body)
}

func quotaCode(typ, code, body string) bool {
	for _, token := range []string{typ, code} {
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "insufficient_quota", "billing_hard_limit_reached", "credits_exhausted", "insufficient_balance":
			return true
		case "usage_limit_reached":
			if !shortUsageRate.MatchString(body) {
				return true
			}
		}
	}
	return false
}

func isDefinitiveRequestErrorToken(token string) bool {
	switch strings.ToLower(strings.TrimSpace(token)) {
	case "content_policy_violation", "context_length_exceeded", "bad_request":
		return true
	}
	return false
}

func isInvalidRequestToken(token string) bool {
	return strings.ToLower(strings.TrimSpace(token)) == "invalid_request_error"
}

func hasExplicitExhaustionPhrase(text, fullRaw string) bool {
	lower := strings.ToLower(text)
	for _, phrase := range []string{
		"insufficient_quota",
		"billing_hard_limit_reached",
		"credits_exhausted",
		"credits exhausted",
		"insufficient balance",
		"insufficient_balance",
		"insufficient user balance",
		"insufficient account balance",
		"insufficient credit",
		"credit balance is too low",
		"account balance is insufficient",
		"balance is insufficient",
		"out of credits",
		"no remaining credits",
		"no remaining balance",
		"billing hard limit",
	} {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	if (strings.Contains(lower, "exceeded your current quota") || strings.Contains(lower, "quota_exhausted") || strings.Contains(lower, "quota exhausted")) &&
		!shortUsageRate.MatchString(fullRaw) && !shortUsageRate.MatchString(lower) {
		for _, rateHint := range []string{"requests per", "tokens per", "retry in "} {
			if strings.Contains(lower, rateHint) {
				return false
			}
		}
		return true
	}
	return false
}

func isQuotaExhaustedBody(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "{") {
		var top map[string]any
		if json.Unmarshal([]byte(trimmed), &top) == nil {
			var nestedObjs []map[string]any
			var errMsgs []string
			if respObj, ok := top["response"].(map[string]any); ok {
				if nested, ok := respObj["error"].(map[string]any); ok {
					nestedObjs = append(nestedObjs, nested)
				}
			}
			if nested, ok := top["error"].(map[string]any); ok {
				nestedObjs = append(nestedObjs, nested)
			} else if s, ok := top["error"].(string); ok && strings.TrimSpace(s) != "" {
				errMsgs = append(errMsgs, strings.TrimSpace(s))
			}

			// Precedence 1: definitive request-specific error codes on the nested
			// error object(s) never map to quota exhaustion.
			nestedInvalidReq := false
			for _, obj := range nestedObjs {
				typ, code := stringField(obj, "type"), codeField(obj, "code")
				if isDefinitiveRequestErrorToken(typ) || isDefinitiveRequestErrorToken(code) {
					return false
				}
				if isInvalidRequestToken(typ) || isInvalidRequestToken(code) {
					nestedInvalidReq = true
				}
			}

			// Precedence 2: structured quota codes across response.error, error,
			// and top-level envelope (checked before outer-envelope request tokens
			// so an outer bad_request cannot mask a nested insufficient_quota).
			for _, obj := range nestedObjs {
				if quotaCode(stringField(obj, "type"), codeField(obj, "code"), trimmed) {
					return true
				}
			}
			if quotaCode(stringField(top, "type"), codeField(top, "code"), trimmed) {
				return true
			}
			if nestedInvalidReq {
				return false
			}
			if len(nestedObjs) == 0 {
				topType, topCode := stringField(top, "type"), codeField(top, "code")
				if isDefinitiveRequestErrorToken(topType) || isDefinitiveRequestErrorToken(topCode) ||
					isInvalidRequestToken(topType) || isInvalidRequestToken(topCode) {
					return false
				}
			}

			// Precedence 3: explicit exhaustion wording inside structured error
			// description fields only (never fall through to scan echoed request
			// or prompt payloads in valid JSON objects).
			allObjs := append(nestedObjs, top)
			for _, obj := range allObjs {
				for _, field := range []string{"message", "detail", "reason", "description"} {
					if msg := stringField(obj, field); msg != "" {
						errMsgs = append(errMsgs, msg)
					}
				}
			}
			for _, msg := range errMsgs {
				if hasExplicitExhaustionPhrase(msg, trimmed) {
					return true
				}
			}
			return false
		}
	}
	if isUsageLimitSummary(trimmed) && !shortUsageRate.MatchString(trimmed) {
		return true
	}
	return hasExplicitExhaustionPhrase(trimmed, trimmed)
}

func (e *HTTPError) Retryable() bool {
	if e == nil || e.IsQuotaExhausted() {
		return false
	}
	return e.StatusCode == 408 || e.StatusCode == 429 || e.StatusCode >= 500
}

// RequestError is a permanent failure to send a model request, such as
// a certificate or redirect policy rejection. Preserve the underlying cause.
type RequestError struct{ Err error }

func (e *RequestError) Error() string { return e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

type TransportError struct{ Err error }

func (e *TransportError) Error() string {
	return "model API request failed: " + e.Err.Error()
}
func (e *TransportError) Unwrap() error { return e.Err }

// StreamProtocolError identifies a malformed provider event, before the
// model's completed reply is available for application-level validation.
type StreamProtocolError struct{ Err error }

func (e *StreamProtocolError) Error() string { return e.Err.Error() }
func (e *StreamProtocolError) Unwrap() error { return e.Err }

func streamProtocolErrorf(format string, args ...any) error {
	return &StreamProtocolError{Err: fmt.Errorf(format, args...)}
}

type StreamClosedError struct {
	Err       error
	Truncated bool
	Reason    string
}

func (e *StreamClosedError) Error() string {
	switch {
	case e.Err != nil && e.Reason != "":
		return "model stream closed before completion (" + e.Reason + "): " + e.Err.Error()
	case e.Err != nil:
		return "model stream closed before completion: " + e.Err.Error()
	case e.Reason != "":
		return "model stream closed before completion: " + e.Reason
	default:
		return "model stream closed before completion"
	}
}

func (e *StreamClosedError) Unwrap() error { return e.Err }

// StreamBreakerError reports that an agent tripped its consecutive empty or
// truncated SSE stream drop circuit breaker and stopped retrying the same
// endpoint. It is non-transient for same-endpoint retries, but remains
// failover-eligible so a pool with healthy backup endpoints can switch over.
type StreamBreakerError struct {
	Drops      int
	FailedTime time.Duration // Time spent in failed requests this turn, excluding backoff.
	Cause      error
}

func (e *StreamBreakerError) Error() string {
	if e == nil {
		return "model stream circuit breaker tripped"
	}
	if e.Cause == nil {
		return fmt.Sprintf("model stream circuit breaker tripped after %d consecutive empty/truncated SSE drops", e.Drops)
	}
	return fmt.Sprintf("model stream circuit breaker tripped after %d consecutive empty/truncated SSE drops: %v", e.Drops, e.Cause)
}

func (e *StreamBreakerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type StreamIdleError struct {
	Idle          time.Duration
	BeforeHeaders bool
	AfterOutput   bool // Includes generated content buffered before a public event.
}

func (e *StreamIdleError) Error() string {
	return fmt.Sprintf("model stream idle for %s", e.Idle)
}

// TurnTimeoutError reports that a single logical model turn (including any
// stream retries and backoff within that turn) exceeded its wall-time ceiling
// while the caller's context remained active. It intentionally does not unwrap
// to context.DeadlineExceeded so failover, pass stop-loss, and error
// classification distinguish a runaway/hung model turn from a caller deadline.
type TurnTimeoutError struct {
	Timeout time.Duration
	Elapsed time.Duration
	Retries int
}

func (e *TurnTimeoutError) Error() string {
	if e == nil {
		return "model turn timed out"
	}
	if e.Timeout > 0 {
		return fmt.Sprintf("model turn timed out after %s", e.Timeout)
	}
	return "model turn timed out"
}

type StreamError struct {
	Prefix  string
	Type    string
	Code    string
	Summary string
	status  *HTTPError
}

// Preserve the original stream diagnostic while letting the existing retry,
// failover and endpoint policies recognize explicit provider rejections.
func (e *StreamError) Unwrap() error {
	if e == nil || e.status == nil {
		return nil
	}
	return e.status
}

func (e *StreamError) Error() string {
	prefix := e.Prefix
	if prefix == "" {
		prefix = "model stream error"
	}
	if e.Summary == "" {
		return prefix
	}
	return prefix + ": " + e.Summary
}

func (e *StreamError) Retryable() bool {
	if e == nil {
		return false
	}
	if e.status != nil {
		if e.status.UsageWindowLimited() || e.status.hasLongReset(time.Now()) {
			return false
		}
		return e.status.Retryable()
	}
	for _, token := range []string{e.Code, e.Type} {
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "invalid_request_error", "context_length_exceeded", "authentication_error",
			"permission_error", "not_found_error", "invalid_api_key",
			"insufficient_quota", "billing_hard_limit_reached", "credits_exhausted", "insufficient_balance",
			"model_not_found", "bad_request", "content_policy_violation":
			return false
		case "server_error", "api_error", "overloaded_error", "internal_error",
			"internal_server_error", "upstream_error", "timeout_error",
			"service_unavailable", "rate_limit_exceeded", "rate_limit_error", "rate_limit",
			"timeout", "bad_gateway", "gateway_timeout", "stream_error",
			"500", "502", "503", "504", "529", "429", "408":
			return true
		}
	}
	lower := strings.ToLower(e.Summary)
	for _, marker := range []string{
		"server_error",
		"overloaded_error",
		"rate_limit",
		"service_unavailable",
		"temporarily unavailable",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
