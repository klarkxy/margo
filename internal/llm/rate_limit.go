package llm

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Keep bounded upstream text local to classification. Errors and logs carry
// only the sanitized diagnostic and typed limits.
func newProviderHTTPError(status int, header http.Header, received time.Time, raw, key string) *HTTPError {
	e := &HTTPError{StatusCode: status, Body: SanitizeErrorBodyWithSecrets(raw, key)}
	e.setLimits(header, received, raw)
	return e
}

func (e *HTTPError) setLimits(header http.Header, received time.Time, raw string) {
	if e.StatusCode == http.StatusTooManyRequests || e.StatusCode == http.StatusPaymentRequired {
		// Classify the entire envelope before selecting its nested message.
		// Remember a negative result too: the redacted prefix can omit a
		// per-minute qualifier and look like a billing error on its own.
		e.quotaChecked = true
		e.quotaExhausted = e.quotaExhausted || isQuotaExhaustedBody(raw)
		if summary, ok := extractJSONErrorSummary(strings.TrimSpace(raw)); ok {
			raw = summary
		}
		e.quotaExhausted = e.quotaExhausted || isQuotaExhaustedBody(raw)
		e.longUsageWindow = longUsageWindow(raw)
	}
	if !e.Retryable() {
		return
	}
	delay := parseRetryAfter(header, received)
	if delay == 0 && e.StatusCode == http.StatusTooManyRequests {
		delay = usageResetDelay(raw, received)
	}
	if delay > 0 {
		e.RetryAfter = delay
		e.RetryAfterAt = received.Add(delay)
	}
}

// After sending HTTP 200, gateways can still deliver an error in the stream.
// Map only structured, endpoint-wide signals. Request validation and policy
// errors keep their original classification.
func newStreamError(prefix, typ, code, summary, key, raw string) *StreamError {
	e := &StreamError{Prefix: prefix, Type: SanitizeErrorTextWithSecrets(typ, key), Code: SanitizeErrorTextWithSecrets(code, key), Summary: summary}
	status := 0
	billing := isQuotaExhaustedCode(e.Code) || isQuotaExhaustedCode(e.Type)
	if billing {
		status = http.StatusTooManyRequests
	} else {
		for _, v := range []string{e.Code, e.Type} {
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "401", "invalid_api_key", "authentication_error":
				status = http.StatusUnauthorized
			case "402":
				status = http.StatusPaymentRequired
			case "404", "model_not_found":
				status = http.StatusNotFound
			case "429", "rate_limit", "rate_limit_error", "rate_limit_exceeded":
				status = http.StatusTooManyRequests
			case "content_policy_violation", "context_length_exceeded", "invalid_request_error", "permission_error":
				return e
			}
			if status != 0 {
				break
			}
		}
	}
	if status != 0 {
		e.status = &HTTPError{StatusCode: status, Body: summary, quotaExhausted: billing}
		e.status.setLimits(nil, time.Now(), raw)
	}
	return e
}

// A gateway may forward a provider's dated usage reset without Retry-After.
// Require a labeled timestamp and explicit zone. A bare date in a diagnostic
// or a per-minute limit must not put the endpoint on a long cooldown.
var usageReset = regexp.MustCompile(`(?i)\b(?:usage|quota) will reset at (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d) UTC(?:([+-])(\d{1,2})(?::(\d\d))?)?(?:$|[^a-z0-9_+:-])`)

func usageResetDelay(body string, now time.Time) time.Duration {
	m := usageReset.FindStringSubmatch(body)
	if m == nil {
		return 0
	}
	hours, _ := strconv.Atoi(m[3])
	minutes, _ := strconv.Atoi(m[4])
	if hours > 14 || minutes >= 60 || hours == 14 && minutes != 0 {
		return 0
	}
	offset := hours*3600 + minutes*60
	if m[2] == "-" {
		offset = -offset
	}
	reset, err := time.ParseInLocation(time.DateTime, m[1], time.FixedZone("", offset))
	if err != nil || !reset.After(now) {
		return 0
	}
	return reset.Sub(now)
}

// UsageWindowLimited identifies an hours-long limit without a concrete retry
// time. It remains a transient provider error, separate from billing failures.
func (e *HTTPError) UsageWindowLimited() bool {
	if e == nil || e.StatusCode != http.StatusTooManyRequests || e.RetryAfter > 0 {
		return false
	}
	return e.longUsageWindow || longUsageWindow(e.Body)
}

func longUsageWindow(raw string) bool {
	body := strings.ToLower(raw)
	return strings.Contains(body, "-hour usage limit") && strings.Contains(body, "-hour window ends")
}
