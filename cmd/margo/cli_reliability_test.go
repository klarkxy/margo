package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestListToolModelsSupportsStandardOpenAIProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-reasoner"},{"id":"deepseek-chat"}]}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_DEEPSEEK_KEY", "sk-test-123456789012")
	cfg := store.Config{
		Providers: []store.ProviderConfig{
			{Name: "deepseek", BaseURL: srv.URL + "/v1", APIKeyEnv: "TEST_DEEPSEEK_KEY"},
		},
	}
	models, err := listToolModelsFiltered(context.Background(), cfg, "", "")
	if err != nil {
		t.Fatalf("listToolModels error: %v", err)
	}
	if len(models) != 2 || models[0].ID != "deepseek-chat" || models[1].ID != "deepseek-reasoner" {
		t.Fatalf("unexpected models: %+v", models)
	}
}

func TestDoctorAccessCoversRespectsWatchModeInclude(t *testing.T) {
	cfg := store.Config{
		Watch: store.WatchConfig{Owners: []string{"acme"}},
		Repos: []store.RepoConfig{
			{Name: "other/included", WatchMode: store.RepoWatchInclude, Watch: false},
		},
	}
	status := api.Status{
		WatchedRepos: []string{"acme/app"},
		RepoAccess:   []gh.RepoAccess{{Repo: "acme/app"}},
	}
	if doctorAccessCovers(cfg, status) {
		t.Fatal("expected doctorAccessCovers to return false when watch_mode=include repo is missing from status")
	}
}
