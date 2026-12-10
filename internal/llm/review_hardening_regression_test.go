package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListRemoteProviderModelsOversizedNotTransportError(t *testing.T) {
	big := `{"data":[{"id":"` + strings.Repeat("a", (8<<20)+1024) + `"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(big))
	}))
	defer srv.Close()

	_, err := listRemoteProviderModels(context.Background(), Provider{
		Name:    "test",
		BaseURL: srv.URL,
	})
	if err == nil {
		t.Fatalf("expected oversized response error")
	}
	var te *TransportError
	if errors.As(err, &te) {
		t.Fatalf("oversized response must not be classified as retryable TransportError: %v", err)
	}
	if !strings.Contains(err.Error(), "limit") {
		t.Fatalf("expected size limit error message, got: %v", err)
	}
}

func TestSanitizeErrorTextRedactsQueryParamsAndSkipsShortSecrets(t *testing.T) {
	got := SanitizeErrorText("GET https://api.example.com/v1?key=secretval123&foo=bar&token=tok987 failed")
	if strings.Contains(got, "secretval123") || strings.Contains(got, "tok987") {
		t.Fatalf("expected query secrets to be redacted, got: %s", got)
	}
	if !strings.Contains(got, "foo=bar") {
		t.Fatalf("expected non-secret query param preserved, got: %s", got)
	}

	gotShort := SanitizeErrorTextWithSecrets("bad key at line 1", "k", "1")
	if strings.Contains(gotShort, "[REDACTED]") {
		t.Fatalf("expected <4-char placeholder secrets not to corrupt normal text, got: %s", gotShort)
	}

	gotReal := SanitizeErrorTextWithSecrets("upstream rejected custom_unprefixed_secret_99", "custom_unprefixed_secret_99")
	if strings.Contains(gotReal, "custom_unprefixed_secret_99") || !strings.Contains(gotReal, "[REDACTED]") {
		t.Fatalf("expected active secret to be redacted, got: %s", gotReal)
	}
}
