package llm

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxSanitizedErrorRunes = 256

var (
	authSchemeRe   = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	tokenSchemeRe  = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Token)\s+[A-Za-z0-9._~+/=-]{6,}`)
	headerSecretRe = regexp.MustCompile(`(?i)\b(x-api-key|api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	phraseSecretRe = regexp.MustCompile(`(?i)\b(api\s*key(?:\s+provided)?|secret(?:\s+key)?|access\s+token|refresh\s+token|auth\s+token)\s*([:=])\s*("[^"]*"|'[^']*'|[^\s,;}\]"']+)`)
	tokenPrefixRe  = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|ghu_[A-Za-z0-9]{12,}|ghs_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{12,}|AIza[A-Za-z0-9_-]{16,})\b`)
	urlUserInfoRe  = regexp.MustCompile(`(https?://)[^/\s@]+@`)
	querySecretRe  = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|key|token|access[_-]?token|refresh[_-]?token|client[_-]?secret)=)([^&\s,;}\]#]+)`)
	ansiCSIRe      = regexp.MustCompile(`(?:\x1b\[|\x{009b})[0-9;?]*[ -/]*[@-~]`)
)

// stripControlChars removes ANSI CSI escapes and C0/C1/DEL control bytes before
// secret redaction so injected control bytes (e.g. "Bearer AAA\x00BBB") cannot
// split tokens and evade regexes. Normal whitespace controls (\t, \n, \r) and
// valid UTF-8 characters are preserved so line/token boundaries stay intact.
func stripControlChars(s string) string {
	if s == "" {
		return ""
	}
	if strings.ContainsAny(s, "\x1b\u009b") {
		s = ansiCSIRe.ReplaceAllString(s, "")
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			raw := s[i]
			i++
			// Drop stray raw C1 control bytes (0x80..0x9f); replace other
			// invalid UTF-8 bytes with the replacement rune.
			if raw >= 0x80 && raw <= 0x9f {
				continue
			}
			b.WriteRune(utf8.RuneError)
			continue
		}
		i += size
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(r)
		case r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func SanitizeErrorBody(raw string) string {
	return SanitizeErrorBodyWithSecrets(raw)
}

const minRedactedSecretLen = 4

func redactExplicitSecrets(s string, secrets ...string) string {
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if len(secret) < minRedactedSecretLen {
			continue
		}
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
		if escaped := url.QueryEscape(secret); escaped != "" && escaped != secret {
			s = strings.ReplaceAll(s, escaped, "[REDACTED]")
		}
	}
	return s
}

func SanitizeErrorBodyWithSecrets(raw string, secrets ...string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	summary, ok := extractJSONErrorSummary(trimmed)
	if !ok {
		return ""
	}
	return SanitizeErrorTextWithSecrets(summary, secrets...)
}

func SanitizeErrorTextWithSecrets(s string, secrets ...string) string {
	s = stripControlChars(s)
	s = redactExplicitSecrets(s, secrets...)
	return sanitizePreparedErrorText(s)
}

func SanitizeErrorText(s string) string {
	return sanitizePreparedErrorText(stripControlChars(s))
}

func sanitizePreparedErrorText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = urlUserInfoRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	s = querySecretRe.ReplaceAllString(s, `${1}[REDACTED]`)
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
