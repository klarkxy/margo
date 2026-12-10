package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestListProviderModelsRedactsActiveAPIKeyWithCustomPrefix(t *testing.T) {
	secretKey := "mp_9f8e7d6c5b4a3210abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid credential ` + secretKey + `"}}`))
	}))
	defer srv.Close()

	_, err := ListProviderModels(context.Background(), Provider{
		Name:    "custom",
		BaseURL: srv.URL + "/v1",
		APIKey:  secretKey,
	}, true)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("raw API key leaked in error: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in error: %v", err)
	}
}

func TestVerifyMagpieIdentityCapsResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"` + strings.Repeat("a", 128<<10) + `"}`))
	}))
	defer srv.Close()

	err := verifyMagpieIdentityWithTimeout(context.Background(), srv.URL, "", srv.Client(), 2*time.Second)
	if err == nil {
		t.Fatal("expected oversized /api/hello response to fail decoding")
	}
}
