package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

func TestClientHolderReadsFullDispatch(t *testing.T) {
	key := state.NewPRKey("acme", "app", 42)
	h := &clientHolder{}
	if _, err := h.PR(t.Context(), key); err == nil {
		t.Fatal("expected disconnected client error")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/pulls/acme/app/42" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]engine.PRView{"pull": {
			Key: key, Head: "head", Dispatch: &engine.DispatchView{Candidates: []engine.DispatchCandidate{{Model: "provider/model-a", Health: "open"}}},
		}})
	}))
	defer srv.Close()
	h.set(api.NewClient(srv.URL, "test"))
	v, err := h.PR(t.Context(), key)
	if err != nil || v.Key != key || v.Dispatch == nil || len(v.Dispatch.Candidates) != 1 || v.Dispatch.Candidates[0].Health != "open" {
		t.Fatalf("full PR response: %+v, error: %v", v, err)
	}
}
