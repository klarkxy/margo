package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
