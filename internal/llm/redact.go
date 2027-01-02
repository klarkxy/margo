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
	authSchemeRe       = regexp.MustCompile(`(?i)\b(Bearer|Basic)[ \t]+([A-Za-z0-9._~+/=-]{6,})`)
	authSchemeSplitRe  = regexp.MustCompile(`(?i)\b(Bearer|Basic)[ \t]+([A-Za-z0-9._~+/=-]+(?:(?:[\t\r]+|\r?\n[ \t]*)[A-Za-z0-9._~+/=-]+)+)`)
	tokenSchemeRe      = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Token)[ \t]+([A-Za-z0-9._~+/=-]{6,})`)
	tokenSchemeSplitRe = regexp.MustCompile(`(?i)\b(Authorization\s*[:=]\s*Token)[ \t]+([A-Za-z0-9._~+/=-]+(?:(?:[\t\r]+|\r?\n[ \t]*)[A-Za-z0-9._~+/=-]+)+)`)
	headerSecretRe     = regexp.MustCompile(`(?i)\b(x-api-key|api[_-]?key|authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret)\s*([:=])\s*(\[REDACTED\]|"[^"]*"|'[^']*'|[^\s,;}\]]+(?:(?:\t+|\r?\n[ \t]+)[^\s,;}\]]+)*)`)
	phraseSecretRe     = regexp.MustCompile(`(?i)\b(api\s*key(?:\s+provided)?|secret(?:\s+key)?|access\s+token|refresh\s+token|auth\s+token)\s*([:=])\s*(\[REDACTED\]|"[^"]*"|'[^']*'|[^\s,;}\]"']+(?:(?:\t+|\r?\n[ \t]+)[^\s,;}\]"']+)*)`)
	tokenPrefixRe      = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|ghu_[A-Za-z0-9]{12,}|ghs_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{12,}|AIza[A-Za-z0-9_-]{16,})\b`)
	tokenPrefixSplitRe = regexp.MustCompile(`\b(?:sk-ant-|sk-|ghp_|gho_|ghu_|ghs_|github_pat_|AIza)[A-Za-z0-9_-]*(?:[\t\r\n]+[A-Za-z0-9_-]+)+\b`)
	urlUserInfoRe      = regexp.MustCompile(`(https?://)[^/\s@]+@`)
	querySecretRe      = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|key|token|access[_-]?token|refresh[_-]?token|client[_-]?secret)=)(\[REDACTED\]|[^&\s,;}\]#]+)`)
)

// skipECMA48CSI advances past ECMA-48 CSI parameter (0x30..0x3f), intermediate
// (0x20..0x2f), and final (0x40..0x7e) bytes starting at index i.
func skipECMA48CSI(s string, i int) int {
	for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		i++
	}
	return i
}

// stripControlChars removes ANSI CSI escapes (ESC [, raw 0x9b, UTF-8 U+009B,
// covering full ECMA-48 parameter range 0x30..0x3f and intermediate 0x20..0x2f)
// and C0/C1/DEL control bytes so injected control bytes cannot split tokens and
// evade redaction. Normal whitespace (\t, \n, and \r in \r\n) and valid UTF-8
// characters are preserved so readable line/token boundaries stay intact.
func stripControlChars(s string) string {
	if s == "" {
		return ""
	}
	// Pass 1: drop non-ESC C0 controls (except \t, \n, and \r in \r\n), DEL,
	// and non-CSI C1 controls so intervening controls inside ESC [ ... are
	// collapsed before CSI parsing.
	var mid strings.Builder
	mid.Grow(len(s))
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			i++
			switch {
			case b == '\t' || b == '\n' || b == 0x1b:
				mid.WriteByte(b)
			case b == '\r':
				if i < len(s) && s[i] == '\n' {
					mid.WriteByte(b)
				}
			case b < 0x20 || b == 0x7f:
				continue
			default:
				mid.WriteByte(b)
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			if b == 0x9b {
				mid.WriteByte(b)
				continue
			}
			if b >= 0x80 && b <= 0x9f {
				continue
			}
			mid.WriteRune(utf8.RuneError)
			continue
		}
		i += size
		switch {
		case r == '\u009b':
			mid.WriteRune(r)
		case r == '\u2028' || r == '\u2029':
			mid.WriteByte(' ')
		case r >= 0x80 && r <= 0x9f:
			continue
		default:
			mid.WriteRune(r)
		}
	}
	cleaned := mid.String()
	if !strings.ContainsAny(cleaned, "\x1b\x9b") && !strings.Contains(cleaned, "\u009b") {
		return cleaned
	}

	// Pass 2: byte-aware ECMA-48 CSI removal for ESC [, raw 0x9b, and UTF-8 U+009B.
	var out strings.Builder
	out.Grow(len(cleaned))
	for i := 0; i < len(cleaned); {
		csiBody := -1
		switch {
		case cleaned[i] == 0x1b:
			if i+1 < len(cleaned) && cleaned[i+1] == '[' {
				csiBody = i + 2
			} else {
				i++
				continue
			}
		case cleaned[i] == 0x9b:
			csiBody = i + 1
		case cleaned[i] == 0xc2 && i+1 < len(cleaned) && cleaned[i+1] == 0x9b:
			csiBody = i + 2
		}
		if csiBody >= 0 {
			i = skipECMA48CSI(cleaned, csiBody)
			continue
		}
		out.WriteByte(cleaned[i])
		i++
	}
	return out.String()
}

// stripRawC1BeforeJSON removes stray raw single-byte C1 controls (0x80..0x9f,
// including raw 0x9b CSI sequences) before json.Decoder runs so JSON decoding
// cannot convert them into U+FFFD replacement runes that survive later passes.
// Valid UTF-8 sequences and JSON syntax remain intact.
func stripRawC1BeforeJSON(raw string) string {
	var out strings.Builder
	changed := false
	for i := 0; i < len(raw); {
		b := raw[i]
		if b < 0x80 {
			if changed {
				out.WriteByte(b)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == utf8.RuneError && size == 1 && b >= 0x80 && b <= 0x9f {
			if !changed {
				out.Grow(len(raw))
				out.WriteString(raw[:i])
				changed = true
			}
			i++
			if b == 0x9b {
				i = skipECMA48CSI(raw, i)
			}
			continue
		}
		if changed {
			out.WriteString(raw[i : i+size])
		}
		i += size
	}
	if !changed {
		return raw
	}
	return out.String()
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
		s = replaceSecretVariant(s, secret)
		if escaped := url.QueryEscape(secret); escaped != "" && escaped != secret {
			s = replaceSecretVariant(s, escaped)
		}
	}
	return s
}

func replaceSecretVariant(s, secret string) string {
	s = strings.ReplaceAll(s, secret, "[REDACTED]")
	if !strings.ContainsAny(s, "\t\r\n") || strings.ContainsAny(secret, "\t\r\n") {
		return s
	}
	return replaceWhitespaceSplitSecret(s, secret)
}

func replaceWhitespaceSplitSecret(s, secret string) string {
	if len(secret) == 0 || len(s) < len(secret) {
		return s
	}
	var out strings.Builder
	changed := false
	for i := 0; i < len(s); {
		if s[i] == secret[0] {
			end := matchWhitespaceSplit(s, i, secret)
			if end > i {
				if !changed {
					out.Grow(len(s))
					out.WriteString(s[:i])
					changed = true
				}
				out.WriteString("[REDACTED]")
				i = end
				continue
			}
		}
		if changed {
			out.WriteByte(s[i])
		}
		i++
	}
	if !changed {
		return s
	}
	return out.String()
}

func matchWhitespaceSplit(s string, start int, secret string) int {
	si, pi := start, 0
	for pi < len(secret) && si < len(s) {
		if s[si] == secret[pi] {
			si++
			pi++
			continue
		}
		if pi > 0 && (s[si] == '\t' || s[si] == '\r' || s[si] == '\n') {
			si++
			continue
		}
		return -1
	}
	if pi == len(secret) {
		return si
	}
	return -1
}

func SanitizeErrorBodyWithSecrets(raw string, secrets ...string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = stripRawC1BeforeJSON(trimmed)
	summary, ok := extractJSONErrorSummary(trimmed)
	if !ok {
		return ""
	}
	return SanitizeErrorTextWithSecrets(summary, secrets...)
}

func SanitizeErrorTextWithSecrets(s string, secrets ...string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	// Pass 1 (before control-char stripping): preserve word boundaries and match
	// raw secrets before control bytes are removed and adjacent letters merge.
	s = redactExplicitSecrets(s, secrets...)
	s = redactCredentialPatterns(s)

	// Control-char neutralization before Pass 2.
	s = stripControlChars(s)
	var cleanedSecrets []string
	for _, secret := range secrets {
		if c := stripControlChars(secret); c != "" {
			cleanedSecrets = append(cleanedSecrets, c)
		}
	}

	// Pass 2 (after control-char stripping): catch secrets that had embedded
	// C0/C1/CSI bytes removed.
	s = redactExplicitSecrets(s, cleanedSecrets...)
	s = redactCredentialPatterns(s)
	return finalizeSanitizedErrorText(s)
}

func SanitizeErrorText(s string) string {
	return SanitizeErrorTextWithSecrets(s)
}

func redactCredentialPatterns(s string) string {
	s = urlUserInfoRe.ReplaceAllString(s, `${1}[REDACTED]@`)
	s = querySecretRe.ReplaceAllString(s, `${1}[REDACTED]`)
	s = redactSplitAuthScheme(s, authSchemeSplitRe)
	s = authSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = redactSplitAuthScheme(s, tokenSchemeSplitRe)
	s = tokenSchemeRe.ReplaceAllString(s, `$1 [REDACTED]`)
	s = headerSecretRe.ReplaceAllString(s, `$1$2[REDACTED]`)
	s = phraseSecretRe.ReplaceAllString(s, `$1$2 [REDACTED]`)
	s = redactSplitTokenPrefix(s)
	s = tokenPrefixRe.ReplaceAllString(s, `[REDACTED]`)
	return s
}

func redactSplitAuthScheme(s string, re *regexp.Regexp) string {
	if !strings.ContainsAny(s, "\t\r\n") {
		return s
	}
	return re.ReplaceAllStringFunc(s, func(match string) string {
		parts := re.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		prefix, val := parts[1], parts[2]
		firstEnd := strings.IndexAny(val, "\t\r\n")
		if firstEnd < 0 {
			return match
		}
		sep := val[firstEnd:]
		// If the first chunk is already a full token (>=6 chars) and the next
		// line is an unindented plain newline (not \t, bare \r, or folded header),
		// keep the following line intact and let authSchemeRe redact line 1.
		if firstEnd >= 6 && (strings.HasPrefix(sep, "\n") || strings.HasPrefix(sep, "\r\n")) {
			afterNL := strings.TrimPrefix(strings.TrimPrefix(sep, "\r"), "\n")
			if afterNL != "" && afterNL[0] != ' ' && afterNL[0] != '\t' {
				return match
			}
		}
		joined := strings.NewReplacer("\t", "", "\r", "", "\n", "", " ", "").Replace(val)
		if len(joined) < 6 {
			return match
		}
		return prefix + " [REDACTED]"
	})
}

func redactSplitTokenPrefix(s string) string {
	if !strings.ContainsAny(s, "\t\r\n") {
		return s
	}
	return tokenPrefixSplitRe.ReplaceAllStringFunc(s, func(match string) string {
		joined := strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(match)
		if tokenPrefixRe.MatchString(joined) {
			return "[REDACTED]"
		}
		return match
	})
}

func finalizeSanitizedErrorText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxSanitizedErrorRunes {
		return string(runes[:maxSanitizedErrorRunes]) + "..."
	}
	return s
}

// decodeJSONErrorEnvelope decodes a JSON error object and extracts any nested
// response.error / error maps plus a string-valued top-level "error" field.
func decodeJSONErrorEnvelope(raw string) (top map[string]any, nested []map[string]any, hasErrObj bool, topErrStr string, ok bool) {
	if !strings.HasPrefix(raw, "{") {
		return nil, nil, false, "", false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil || top == nil {
		return nil, nil, false, "", false
	}
	if respObj, isMap := top["response"].(map[string]any); isMap {
		if errObj, isMap := respObj["error"].(map[string]any); isMap {
			nested = append(nested, errObj)
		}
	}
	if errObj, isMap := top["error"].(map[string]any); isMap {
		nested = append(nested, errObj)
		hasErrObj = true
	} else if s, isStr := top["error"].(string); isStr {
		topErrStr = strings.TrimSpace(s)
	}
	return top, nested, hasErrObj, topErrStr, true
}

func extractJSONErrorSummary(raw string) (string, bool) {
	top, nested, hasErrObj, topErrStr, ok := decodeJSONErrorEnvelope(raw)
	if !ok {
		return "", false
	}
	var errType, errCode, errMsg string
	for _, obj := range nested {
		errType = stringField(obj, "type")
		errCode = codeField(obj, "code")
		errMsg = stringField(obj, "message")
		if errType != "" || errCode != "" || errMsg != "" {
			break
		}
	}
	if errType == "" && errCode == "" && errMsg == "" && !hasErrObj {
		errMsg = topErrStr
		errType = stringField(top, "type")
		errCode = codeField(top, "code")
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
