package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
