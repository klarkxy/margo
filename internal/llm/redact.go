package llm

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

const maxSanitizedErrorRunes = 256

var (
	authSchemeRe   = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	tokenSchemeRe  = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Token)\s+[A-Za-z0-9._~+/=-]{6,}`)
	headerSecretRe = regexp.MustCompile(`(?i)\b(x-api-key|api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	phraseSecretRe = regexp.MustCompile(`(?i)\b(api\s*key(?:\s+provided)?|secret(?:\s+key)?|access\s+token|refresh\s+token|auth\s+token)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;}\]"']+)`)
	tokenPrefixRe  = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|ghu_[A-Za-z0-9]{12,}|ghs_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{12,}|AIza[A-Za-z0-9_-]{16,})\b`)
	urlUserInfoRe  = regexp.MustCompile(`(https?://)[^/\s@]+@`)
)

// SanitizeErrorBody extracts a short, safe error summary from a raw provider
// HTTP or SSE JSON payload. Unstructured, malformed, or unrecognized payloads
// return an empty string instead of falling back to raw response text so echoed
// prompts, code snippets, or unknown credentials are never persisted.
func SanitizeErrorBody(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	summary, ok := extractJSONErrorSummary(trimmed)
	if !ok {
		return ""
	}
	return SanitizeErrorText(summary)
}

// SanitizeErrorText redacts credentials/tokens, collapses whitespace, and
// truncates long error strings so raw provider payloads or code snippets are
// not persisted in job status, stderr output, or failure summaries.
func SanitizeErrorText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = urlUserInfoRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	s = authSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = tokenSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = headerSecretRe.ReplaceAllString(s, `$1$2[REDACTED]`)
	s = phraseSecretRe.ReplaceAllString(s, `$1$2 [REDACTED]`)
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
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return "", false
	}
	var errType, errCode, errMsg string
	if respObj, ok := top["response"].(map[string]any); ok {
		if nested, ok := respObj["error"].(map[string]any); ok {
			errType = stringField(nested, "type")
			errCode = codeField(nested, "code")
			errMsg = stringField(nested, "message")
		}
	}
	if errType == "" && errCode == "" && errMsg == "" {
		if nested, ok := top["error"].(map[string]any); ok {
			errType = stringField(nested, "type")
			errCode = codeField(nested, "code")
			errMsg = stringField(nested, "message")
		} else {
			if s, ok := top["error"].(string); ok {
				errMsg = strings.TrimSpace(s)
			}
			errType = stringField(top, "type")
			errCode = codeField(top, "code")
			if msg := stringField(top, "message"); msg != "" {
				errMsg = msg
			}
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

func codeField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return strings.TrimSpace(x.String())
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}
