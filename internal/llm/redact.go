package llm

import (
	"encoding/json"
	"regexp"
	"strings"
)

const maxSanitizedErrorRunes = 256

var (
	authSchemeRe   = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	tokenSchemeRe  = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Token)\s+[A-Za-z0-9._~+/=-]{6,}`)
	headerSecretRe = regexp.MustCompile(`(?i)\b(x-api-key|api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	tokenPrefixRe  = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|ghu_[A-Za-z0-9]{12,}|ghs_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{12,}|AIza[A-Za-z0-9_-]{16,})\b`)
	urlUserInfoRe  = regexp.MustCompile(`(https?://)[^/\s@]+@`)
)

// SanitizeErrorBody extracts a short, safe error summary from a raw provider
// HTTP response body, discarding echoed prompts/headers/secrets and bounding
// output length.
func SanitizeErrorBody(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if summary, ok := extractJSONErrorSummary(trimmed); ok {
		return SanitizeErrorText(summary)
	}
	return SanitizeErrorText(trimmed)
}

// SanitizeErrorText redacts credentials/tokens, collapses whitespace, and
// truncates long error strings so raw provider payloads or code snippets are
// not persisted in job status or failure summaries.
func SanitizeErrorText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = urlUserInfoRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	s = authSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = tokenSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = headerSecretRe.ReplaceAllString(s, `$1$2[REDACTED]`)
	s = tokenPrefixRe.ReplaceAllString(s, `[REDACTED]`)
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxSanitizedErrorRunes {
		return string(runes[:maxSanitizedErrorRunes]) + "..."
	}
	return s
}

func extractJSONErrorSummary(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "{") {
		return "", false
	}
	var top map[string]any
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return "", false
	}
	var errType, errCode, errMsg string
	if nested, ok := top["error"].(map[string]any); ok {
		errType = stringField(nested, "type")
		errCode = stringField(nested, "code")
		errMsg = stringField(nested, "message")
	} else {
		if s, ok := top["error"].(string); ok {
			errMsg = strings.TrimSpace(s)
		}
		errType = stringField(top, "type")
		errCode = stringField(top, "code")
		if msg := stringField(top, "message"); msg != "" {
			errMsg = msg
		}
	}
	var parts []string
	if errType != "" {
		parts = append(parts, errType)
	}
	if errCode != "" && errCode != errType {
		parts = append(parts, errCode)
	}
	if len(parts) == 0 && errMsg == "" {
		return "", false
	}
	if len(parts) > 0 && errMsg != "" {
		return strings.Join(parts, "/") + ": " + errMsg, true
	}
	if errMsg != "" {
		return errMsg, true
	}
	return strings.Join(parts, "/"), true
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}
