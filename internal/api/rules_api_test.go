package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestScopedConfigurationRequiresAPI4(t *testing.T) {
	if APIVersion != 4 || (Status{APIVersion: 3}).Compatibility() != ServiceSchemaOlder {
		t.Fatalf("expected incompatible unscoped API, current version %d", APIVersion)
	}
}

func TestAccountSwitchClearsRouteAutoPost(t *testing.T) {
	secret.UseMemoryForTest(t)
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))

	on := true
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "alice"
	cfg.GitHub.Accounts = []string{"alice"}
	cfg.Routes = []store.RouteConfig{
		{Name: "auto-mine", Who: []string{store.RouteWhoMe}, Action: store.RouteActionReview, AutoPost: &on},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") == "Bearer tok-bob" {
			fmt.Fprint(w, `{"login":"bob"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer githubSrv.Close()

	h := enginetest.New(t, enginetest.Options{})
	srv := NewServer(Backend{
		Engine:        h.Engine,
		GitHubBaseURL: githubSrv.URL,
		GitHubHTTP:    githubSrv.Client(),
		OnGitHubChanged: func(context.Context, *gh.Client, store.GitHubConfig) {
		},
	})
	ctx := context.Background()
	addr, stop, err := ListenIn(ctx, srv, "127.0.0.1:0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := NewClient("http://"+addr, srv.token)
	if _, err := client.LoginGitHubToken(ctx, "tok-bob"); err != nil {
		t.Fatalf("LoginGitHubToken: %v", err)
	}
	saved, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if saved.AnyAutoPostEnabled() {
		t.Fatalf("route auto_post survived account switch: %+v", saved.Routes)
	}
	if saved.Routes[0].AutoPost != nil {
		t.Fatalf("expected route auto_post cleared to nil, got %v", *saved.Routes[0].AutoPost)
	}
}
