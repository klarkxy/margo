package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSanitizeErrorBodyJSONDropsEchoedPromptAndRedactsSecrets(t *testing.T) {
	raw := `{"error":{"type":"invalid_request_error","code":"bad_auth","message":"Invalid key sk-1234567890abcdef and Bearer secretToken123456 at https://user:pass@api.example.com/v1"},"request":{"messages":[{"role":"user","content":"SECRET_SOURCE_CODE_SNIPPET"}]}}`
	got := SanitizeErrorBody(raw)
	if !strings.Contains(got, "invalid_request_error/bad_auth") {
		t.Fatalf("expected structured type/code in summary, got %q", got)
	}
	for _, leaked := range []string{"sk-1234567890abcdef", "secretToken123456", "user:pass", "SECRET_SOURCE_CODE_SNIPPET"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("sanitized error leaked %q: %q", leaked, got)
		}
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected redaction marker in %q", got)
	}
}

func TestSanitizeErrorTextTruncatesAndRedactsHeaders(t *testing.T) {
	raw := "x-api-key: my-super-secret-value\nauthorization=Bearer tok_abcdef123456\n" + strings.Repeat("a", 400)
	got := SanitizeErrorText(raw)
	if strings.Contains(got, "my-super-secret-value") || strings.Contains(got, "tok_abcdef123456") {
		t.Fatalf("sanitized text leaked credentials: %q", got)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("expected single-line sanitized text, got %q", got)
	}
	if len([]rune(got)) > maxSanitizedErrorRunes+3 {
		t.Fatalf("expected truncated output <= %d runes, got %d: %q", maxSanitizedErrorRunes+3, len([]rune(got)), got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected ellipsis suffix for truncated error, got %q", got)
	}
}

func TestClientPostSanitizesHTTPErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"bad header x-api-key=sk-ant-secretvalue1234"},"prompt":"private diff content"}`))
	}))
	defer srv.Close()

	c := &Client{
		Provider: Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: srv.URL},
	}
	var gotErr error
	for _, err := range c.Stream(context.Background(), Request{Model: "m"}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil {
		t.Fatal("expected HTTP error")
	}
	var httpErr *HTTPError
	if !errors.As(gotErr, &httpErr) {
		t.Fatalf("expected *HTTPError, got %T: %v", gotErr, gotErr)
	}
	if httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", httpErr.StatusCode)
	}
	msg := httpErr.Error()
	if strings.Contains(msg, "sk-ant-secretvalue1234") || strings.Contains(msg, "private diff content") {
		t.Fatalf("HTTPError leaked sensitive body: %q", msg)
	}
	if !strings.Contains(msg, "authentication_error") {
		t.Fatalf("expected error type preserved in %q", msg)
	}
}

func TestSanitizeErrorBodyNumericCodeAndNoRawFallback(t *testing.T) {
	got := SanitizeErrorBody(`{"error":{"code":401},"prompt":"SECRET_SOURCE_CODE"}`)
	if got != "401" {
		t.Fatalf("got %q, want 401", got)
	}
	gotPhrase := SanitizeErrorBody(`{"error":{"type":"authentication_error","message":"Incorrect API key provided: gateway-key-0123456789abcdef"}}`)
	if strings.Contains(gotPhrase, "gateway-key-0123456789abcdef") {
		t.Fatalf("leaked gateway key: %q", gotPhrase)
	}
	if !strings.Contains(gotPhrase, "[REDACTED]") {
		t.Fatalf("expected redaction in %q", gotPhrase)
	}
	if gotRaw := SanitizeErrorBody("<html>SECRET_SOURCE_CODE</html>"); gotRaw != "" {
		t.Fatalf("expected empty summary for unstructured body, got %q", gotRaw)
	}
	if gotTrunc := SanitizeErrorBody(`{"prompt":"SECRET_SOURCE_CODE"`); gotTrunc != "" {
		t.Fatalf("expected empty summary for truncated JSON, got %q", gotTrunc)
	}
	gotResp := SanitizeErrorBody(`{"type":"response.failed","response":{"error":{"type":"server_error","code":"500","message":"upstream failed Bearer topsecret123456"}},"prompt":"SECRET"}`)
	if strings.Contains(gotResp, "topsecret123456") || strings.Contains(gotResp, "SECRET") {
		t.Fatalf("response.failed leaked data: %q", gotResp)
	}
	if !strings.Contains(gotResp, "server_error/500") {
		t.Fatalf("expected response.failed error code/type, got %q", gotResp)
	}
}

func TestHTTPErrorKeepsBraceLeadingSummary(t *testing.T) {
	body := SanitizeErrorBody(`{"error":{"message":"{context length exceeded for this request}"}}`)
	got := (&HTTPError{StatusCode: 400, Body: body}).Error()
	if !strings.Contains(got, "context length exceeded") {
		t.Fatalf("HTTPError dropped sanitized summary: %q", got)
	}
}

func TestSanitizeErrorTextStripsControlCharsBeforeRedaction(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		leaked []string
	}{
		{
			name:   "nul byte inside bearer token",
			input:  "auth failed: Bearer AAA\x00BBB",
			leaked: []string{"AAA", "BBB", "\x00"},
		},
		{
			name:   "c0 bell and del inside basic token",
			input:  "auth failed: Basic sec\x07ret\x7fToken99",
			leaked: []string{"sec", "ret", "Token99", "\x07", "\x7f"},
		},
		{
			name:   "c1 utf8 control runes inside api key prefix",
			input:  "invalid key sk-123456\u00807890\u009fabcdef",
			leaked: []string{"sk-123456", "7890", "abcdef", "\u0080", "\u009f"},
		},
		{
			name:   "raw invalid c1 byte inside bearer token",
			input:  "header: Bearer AAA\x80BBB\x9fCCC",
			leaked: []string{"AAA", "BBB", "CCC", "\x80", "\x9f"},
		},
		{
			name:   "ansi csi escape inside bearer token",
			input:  "header: Bearer AAA\x1b[31mBBB\x1b[0m",
			leaked: []string{"AAA", "BBB", "\x1b"},
		},
		{
			name:   "nul byte inside header secret value",
			input:  "x-api-key: top\x00secret\x0bvalue\nkeep this readable message",
			leaked: []string{"top", "secret", "value", "\x00", "\x0b"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeErrorText(tc.input)
			if !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("expected [REDACTED] in %q", got)
			}
			for _, bad := range tc.leaked {
				if strings.Contains(got, bad) {
					t.Fatalf("sanitized text leaked %q in %q", bad, got)
				}
			}
		})
	}
}

func TestSanitizeErrorTextWithSecretsNeutralizesControlCharsFirst(t *testing.T) {
	got := SanitizeErrorTextWithSecrets("upstream rejected key my\x00custom\u0085secret", "mycustomsecret")
	if strings.Contains(got, "my") && strings.Contains(got, "secret") {
		t.Fatalf("explicit secret with control bytes leaked: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("expected redaction marker in %q", got)
	}

	jsonBody := `{"error":{"type":"auth_error","message":"bad token Bearer AAA\u0000BBB\u001b[31mCCC"}}`
	gotBody := SanitizeErrorBodyWithSecrets(jsonBody)
	if strings.Contains(gotBody, "AAA") || strings.Contains(gotBody, "BBB") || strings.Contains(gotBody, "CCC") {
		t.Fatalf("JSON error body leaked control-split token: %q", gotBody)
	}
	if !strings.Contains(gotBody, "auth_error") || !strings.Contains(gotBody, "[REDACTED]") {
		t.Fatalf("unexpected sanitized JSON error: %q", gotBody)
	}
}

func TestStripControlCharsPreservesNormalWhitespaceAndUTF8(t *testing.T) {
	in := "line 1\tcol 2\nline 2\r\n中文错误\x00\x07\x1b[31m\u0080\u009f!"
	got := stripControlChars(in)
	want := "line 1\tcol 2\nline 2\r\n中文错误!"
	if got != want {
		t.Fatalf("stripControlChars(%q) = %q, want %q", in, got, want)
	}
	// Multi-line error preserves readable non-secret text on subsequent lines.
	sanitized := SanitizeErrorText("x-api-key: sec\x00ret123\n中文提示\tok")
	if strings.Contains(sanitized, "sec") || strings.Contains(sanitized, "ret123") {
		t.Fatalf("leaked secret: %q", sanitized)
	}
	if !strings.Contains(sanitized, "中文提示 ok") {
		t.Fatalf("lost readable UTF-8 text after newline: %q", sanitized)
	}
}

func TestSanitizeErrorTextHardenedCSISplitsWordBoundariesAndRawJSONC1(t *testing.T) {
	// Finding #2: CSI with raw 0x9b, extended params (: < = > ?), and intervening controls.
	csiCases := []struct {
		name   string
		input  string
		leaked []string
	}{
		{
			name:   "csi truecolor colon params",
			input:  "auth: Bearer AAA\x1b[38:2:255:0:0mBBB",
			leaked: []string{"AAA", "BBB", "38:2", "255"},
		},
		{
			name:   "raw 0x9b csi with question param",
			input:  "auth: Bearer AAA\x9b?2004hBBB",
			leaked: []string{"AAA", "BBB", "2004h"},
		},
		{
			name:   "esc nul bracket csi",
			input:  "auth: Bearer AAA\x1b\x00[<=31mBBB",
			leaked: []string{"AAA", "BBB", "<=31m"},
		},
		// Finding #3: tab/CR/LF split credential values.
		{
			name:   "tab split bearer token",
			input:  "auth: Bearer AAA\tBBB",
			leaked: []string{"AAA", "BBB"},
		},
		{
			name:   "bare CR split bearer token",
			input:  "auth: Bearer AAAAAA\rBBBBBB",
			leaked: []string{"AAAAAA", "BBBBBB"},
		},
		{
			name:   "folded newline header continuation",
			input:  "auth: Bearer AAAAAA\r\n\tBBBBBB",
			leaked: []string{"AAAAAA", "BBBBBB"},
		},
		{
			name:   "short prefix newline split bearer token",
			input:  "auth: Bearer AAA\nBBB",
			leaked: []string{"AAA", "BBB"},
		},
		{
			name:   "tab split header secret",
			input:  "x-api-key: sec\tret123\nreadable tail",
			leaked: []string{"sec", "ret123"},
		},
		{
			name:   "newline split sk prefix token",
			input:  "bad key sk-123456\n7890abcdef",
			leaked: []string{"sk-123456", "7890abcdef"},
		},
		// Finding #4: leading word char + control byte before Bearer / sk- must not break \b.
		{
			name:   "word char plus nul before Bearer",
			input:  "err\x00Bearer secretToken123456",
			leaked: []string{"secretToken123456"},
		},
		{
			name:   "word char plus nul before api_key",
			input:  "foo\x00api_key=mySuperSecretValue",
			leaked: []string{"mySuperSecretValue"},
		},
		{
			name:   "word char plus nul before sk token",
			input:  "bad\x00sk-1234567890abcdef",
			leaked: []string{"sk-1234567890abcdef"},
		},
	}
	for _, tc := range csiCases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeErrorText(tc.input)
			if !strings.Contains(got, "[REDACTED]") {
				t.Fatalf("expected [REDACTED] in %q", got)
			}
			for _, bad := range tc.leaked {
				if strings.Contains(got, bad) {
					t.Fatalf("leaked %q in %q", bad, got)
				}
			}
			// Idempotency check (no doubled brackets on second pass).
			if again := SanitizeErrorText(got); again != got {
				t.Fatalf("not idempotent: first=%q second=%q", got, again)
			}
		})
	}

	// Finding #5: raw single-byte C1 (0x80 / 0x9b CSI) inside JSON body before JSON decoding.
	rawJSON := "{\"error\":{\"type\":\"auth\",\"message\":\"Bearer AAA\x80BBB and Bearer CCC\x9b?2004hDDD\"}}"
	gotJSON := SanitizeErrorBodyWithSecrets(rawJSON)
	for _, bad := range []string{"AAA", "BBB", "CCC", "DDD", "2004h", "\uFFFD"} {
		if strings.Contains(gotJSON, bad) {
			t.Fatalf("JSON body leaked %q in %q", bad, gotJSON)
		}
	}
	if !strings.Contains(gotJSON, "auth:") || !strings.Contains(gotJSON, "[REDACTED]") {
		t.Fatalf("unexpected JSON sanitized output: %q", gotJSON)
	}

	// Finding #11: explicit secret containing control bytes or split by whitespace.
	gotExplicit := SanitizeErrorTextWithSecrets("failed: tok\x00en123 and tok\ten123", "tok\x00en123")
	if strings.Contains(gotExplicit, "en123") {
		t.Fatalf("explicit secret with control char leaked: %q", gotExplicit)
	}
	if !strings.Contains(gotExplicit, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in %q", gotExplicit)
	}
}

func TestHTTPErrorParsesRetryAfterHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "180")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
	}))
	defer server.Close()
	c := &Client{
		Provider: Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: server.URL},
	}
	_, err := c.post(context.Background(), ProtocolOpenAIChat, map[string]any{}, "")
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected *HTTPError, got %T: %v", err, err)
	}
	if httpErr.StatusCode != 429 || httpErr.RetryAfter != 180*time.Second {
		t.Fatalf("got StatusCode=%d RetryAfter=%v, want 429 and 180s", httpErr.StatusCode, httpErr.RetryAfter)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if got := parseRetryAfterHeader(now.Add(90*time.Second).Format(http.TimeFormat), now); got != 90*time.Second {
		t.Fatalf("HTTP-date Retry-After = %v, want 90s", got)
	}
	if got := parseRetryAfterHeader("invalid", now); got != 0 {
		t.Fatalf("invalid Retry-After = %v, want 0", got)
	}
	// Huge Retry-After seconds must clamp cleanly without int64 multiplication overflow.
	if got := parseRetryAfterHeader("99999999999999999999", now); got != 24*time.Hour {
		t.Fatalf("overflow Retry-After = %v, want 24h", got)
	}
	if got := parseRetryAfterHeader("9223372036854775807", now); got != 24*time.Hour {
		t.Fatalf("max-int64 Retry-After = %v, want 24h", got)
	}
	if got := parseRetryAfterHeader("-99999999999999999999", now); got != 0 {
		t.Fatalf("negative overflow Retry-After = %v, want 0", got)
	}
	// ListModels also populates RetryAfter on HTTP 429.
	if _, err := ListProviderModels(context.Background(), Provider{Name: "test", Protocol: ProtocolOpenAIChat, BaseURL: server.URL}, false); err == nil {
		t.Fatal("expected ListProviderModels 429 error")
	} else {
		var listErr *HTTPError
		if !errors.As(err, &listErr) || listErr.StatusCode != 429 || listErr.RetryAfter != 180*time.Second {
			t.Fatalf("ListProviderModels HTTPError = %+v (err=%v), want 429 with 180s RetryAfter", listErr, err)
		}
	}
}
