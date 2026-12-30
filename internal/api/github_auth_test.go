package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubAuthEndToEndTokenImportWebSwitchAndLogout(t *testing.T) {
	secret.UseMemoryForTest(t)
	cfgDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(cfgDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))

	initial := store.DefaultConfig()
	initial.Watch.AutoPost = true
	if err := store.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}

	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer tok-default-same":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "Bearer tok-bot-pat":
			fmt.Fprint(w, `{"login":"margo-bot"}`)
		case "Bearer tok-web-reviewer":
			fmt.Fprint(w, `{"login":"margo-web"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, `{"message":"Bad credentials for %s"}`, r.Header.Get("Authorization"))
		}
	}))
	defer githubSrv.Close()

	// Mock default gh CLI on PATH for import & discovery without touching any real gh binary.
	if runtime.GOOS != "windows" {
		binDir := t.TempDir()
		fakeGH := filepath.Join(binDir, "gh")
		script := `#!/bin/sh
set -eu
case "$1 $2" in
  "auth status")
    echo '{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"reviewer"}]}}'
    exit 0
    ;;
  "auth token")
    echo 'tok-default-same'
    exit 0
    ;;
esac
exit 1
`
		if err := os.WriteFile(fakeGH, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	} else {
		// Windows uses the fixture token and memory keyring only.
		t.Setenv("PATH", t.TempDir())
	}
	t.Setenv("GH_TOKEN", "tok-default-same")
	t.Setenv("GITHUB_TOKEN", "")

	unblockWeb := make(chan struct{})
	webMgr := &gh.WebLoginManager{
		Runner: func(ctx context.Context, onCode func(code, uri string)) (string, error) {
			onCode("ABCD-9999", "https://github.com/login/device")
			select {
			case <-unblockWeb:
				return "tok-web-reviewer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}

	harness := enginetest.New(t, enginetest.Options{})
	var liveChanges atomic.Int32
	h := NewServer(Backend{
		Engine:        harness.Engine,
		GitHubBaseURL: githubSrv.URL,
		GitHubHTTP:    githubSrv.Client(),
		WebLogin:      webMgr,
		OnGitHubChanged: func(_ context.Context, _ *gh.Client, _ store.GitHubConfig) {
			liveChanges.Add(1)
		},
	})
	addr, stop, err := Listen(context.Background(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewClient("http://"+addr, h.token)
	ctx := context.Background()

	// 1. Invalid token fails without echoing the raw secret.
	const badSecret = "ghp_super_secret_bad_value"
	if _, err := client.LoginGitHubToken(ctx, badSecret); err == nil || strings.Contains(err.Error(), badSecret) {
		t.Fatalf("expected redacted bad-token failure, got %v", err)
	}

	// 2. Token login stores dedicated credential in Margo keyring, switches live identity, and resets AutoPost on identity change.
	st, err := client.LoginGitHubToken(ctx, "tok-bot-pat")
	if err != nil {
		t.Fatalf("LoginGitHubToken: %v", err)
	}
	if st.Mode != "dedicated" || st.ActiveUser != "margo-bot" || st.VerifiedLogin != "margo-bot" || st.Source != "keyring" || st.RestartRequired {
		t.Fatalf("unexpected post-token status: %+v", st)
	}
	if stored, kerr := secret.GetGitHub("margo-bot"); kerr != nil || stored != "tok-bot-pat" {
		t.Fatalf("keyring token = %q, %v", stored, kerr)
	}
	snap, err := client.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ActiveGitHubUser != "margo-bot" || snap.RestartRequired || snap.Config.Watch.AutoPost {
		t.Fatalf("ConfigSnapshot after identity switch = %+v (AutoPost must reset to false)", snap)
	}
	if id, err := client.GitHubIdentity(ctx); err != nil || id != "margo-bot" {
		t.Fatalf("GitHubIdentity = %q, %v", id, err)
	}

	// 3. Direct import from default gh (same account as user's default gh) creates an independent dedicated keyring copy.
	if runtime.GOOS != "windows" {
		disc, err := client.GitHubAuth(ctx, false, true)
		if err != nil {
			t.Fatal(err)
		}
		if len(disc.DefaultGH) != 1 || disc.DefaultGH[0].Login != "reviewer" || !disc.DefaultGH[0].Active {
			t.Fatalf("DefaultGH discovery = %+v (err=%q)", disc.DefaultGH, disc.DefaultGHError)
		}
		imported, err := client.ImportDefaultGitHub(ctx, "reviewer")
		if err != nil {
			t.Fatalf("ImportDefaultGitHub: %v", err)
		}
		if imported.ActiveUser != "reviewer" || imported.VerifiedLogin != "reviewer" || imported.Source != "keyring" {
			t.Fatalf("imported status = %+v", imported)
		}
		if stored, kerr := secret.GetGitHub("reviewer"); kerr != nil || stored != "tok-default-same" {
			t.Fatalf("imported keyring token = %q, %v", stored, kerr)
		}
	}

	// 4. Ephemeral web login returns one-time device code, then hot-swaps to margo-web on completion.
	started, err := client.StartGitHubWebLogin(ctx)
	if err != nil {
		t.Fatalf("StartGitHubWebLogin: %v", err)
	}
	defer webMgr.Cancel(started.WebLogin.SessionID)
	if started.WebLogin.State != gh.WebLoginAwaiting || started.WebLogin.UserCode != "ABCD-9999" {
		t.Fatalf("WebLogin start snapshot = %+v", started.WebLogin)
	}
	close(unblockWeb)
	deadline := time.Now().Add(2 * time.Second)
	for {
		cur, err := client.GitHubAuth(ctx, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if cur.WebLogin.State == gh.WebLoginFailed || cur.WebLogin.State == gh.WebLoginCanceled {
			t.Fatalf("web login ended in %s: %s", cur.WebLogin.State, cur.WebLogin.Error)
		}
		if cur.WebLogin.State == gh.WebLoginSucceeded {
			if cur.ConfiguredUser != "margo-web" || cur.ActiveUser != "margo-web" || cur.VerifiedLogin != "margo-web" || cur.Source != "keyring" || cur.RestartRequired {
				t.Fatalf("post-web-login status = %+v", cur)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for web login completion; last=%+v", cur.WebLogin)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 5. Switch between saved dedicated accounts, switch to default credentials, and delete dedicated account.
	switched, err := client.SelectGitHubAccount(ctx, "margo-bot")
	if err != nil || switched.ActiveUser != "margo-bot" || switched.VerifiedLogin != "margo-bot" {
		t.Fatalf("SelectGitHubAccount(margo-bot) = %+v, %v", switched, err)
	}
	defMode, err := client.SelectGitHubAccount(ctx, "")
	if err != nil || defMode.Mode != "default" || defMode.ActiveUser != "" || defMode.VerifiedLogin != "reviewer" {
		t.Fatalf("SelectGitHubAccount(default) = %+v, %v", defMode, err)
	}
	_, err = client.SelectGitHubAccount(ctx, "margo-web")
	if err != nil {
		t.Fatal(err)
	}
	afterDel, err := client.DeleteGitHubAccount(ctx, "margo-web")
	if err != nil {
		t.Fatalf("DeleteGitHubAccount: %v", err)
	}
	if afterDel.Mode != "default" || afterDel.ConfiguredUser != "" {
		t.Fatalf("status after deleting active dedicated account = %+v", afterDel)
	}
	if _, kerr := secret.GetGitHub("margo-web"); !errors.Is(kerr, secret.ErrNotFound) {
		t.Fatalf("expected margo-web keyring entry deleted, got %v", kerr)
	}
	if got := liveChanges.Load(); got < 4 {
		t.Fatalf("expected OnGitHubChanged hook to fire across live switches, got %d", got)
	}
}

func TestGitHubAuthStatusProbesInactiveGHFallbackAccount(t *testing.T) {
	// Keep the active account independent of the host's gh auth token command.
	t.Setenv("GH_TOKEN", "tok-default")
	secret.UseMemoryForTest(t)
	cfgDir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(cfgDir))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			writeJSON(w, http.StatusOK, map[string]string{"login": "default-user"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ghServer.Close()

	cfg := store.DefaultConfig()
	cfg.GitHub.Accounts = []string{"gh-fallback", "no-creds"}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	prevResolve := resolveGitHubTokenForUser
	resolveGitHubTokenForUser = func(_ context.Context, user string) (string, string, error) {
		if strings.EqualFold(user, "gh-fallback") {
			return "tok-gh-fallback", "gh", nil
		}
		return "", "none", errors.New("no token")
	}
	t.Cleanup(func() { resolveGitHubTokenForUser = prevResolve })

	defaultClient := &gh.Client{Token: "tok-default", BaseURL: ghServer.URL, HTTP: ghServer.Client()}
	harness := enginetest.New(t, enginetest.Options{})
	h := NewServer(Backend{
		Engine:        harness.Engine,
		GitHub:        defaultClient,
		GitHubBaseURL: ghServer.URL,
		GitHubHTTP:    ghServer.Client(),
	})
	addr, stop, err := Listen(context.Background(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := NewClient("http://"+addr, h.token)
	st, err := client.GitHubAuth(context.Background(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, acc := range st.Accounts {
		sources[acc.Login] = acc.Source
	}
	if sources["gh-fallback"] != "gh" {
		t.Fatalf("gh-fallback source = %q, want gh (accounts=%+v)", sources["gh-fallback"], st.Accounts)
	}
	if sources["no-creds"] != "missing" {
		t.Fatalf("no-creds source = %q, want missing (accounts=%+v)", sources["no-creds"], st.Accounts)
	}
}

func TestHandlerCurrentGitHubConcurrentSwapSafe(t *testing.T) {
	h := &Handler{}
	c1 := &gh.Client{Token: "tok-1", User: "u1"}
	c2 := &gh.Client{Token: "tok-2", User: "u2"}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if i%3 == 0 {
				h.swapGitHubClient(context.Background(), nil, store.GitHubConfig{}, "")
			} else if i%2 == 0 {
				h.swapGitHubClient(context.Background(), c1, store.GitHubConfig{User: "u1"}, "u1")
			} else {
				h.swapGitHubClient(context.Background(), c2, store.GitHubConfig{User: "u2"}, "u2")
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = h.currentGitHub()
		}
	}()
	wg.Wait()
}

func TestVerifiedIdentityDoesNotCacheTransientFailure(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"login": "recovered-user"})
	}))
	defer srv.Close()

	h := &Handler{github: &gh.Client{Token: "tok-1", BaseURL: srv.URL, HTTP: srv.Client()}}
	if login, errText := h.verifiedIdentity(context.Background(), false); login != "" || errText == "" {
		t.Fatalf("first call = (%q, %q), want error", login, errText)
	}
	if login, errText := h.verifiedIdentity(context.Background(), false); login != "recovered-user" || errText != "" {
		t.Fatalf("second call = (%q, %q), want recovered-user", login, errText)
	}
}

func TestDeleteGitHubAccountIgnoresMissingKeyringSecret(t *testing.T) {
	secret.UseMemoryForTest(t)
	harness := enginetest.New(t, enginetest.Options{})

	initial := store.DefaultConfig()
	initial.GitHub = store.GitHubConfig{User: "gh-only", Accounts: []string{"gh-only"}}
	initial.Watch.AutoPost = true
	if err := store.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Backend{
		Engine: harness.Engine,
		NewGitHub: func(_ context.Context, user string) (*gh.Client, error) {
			return &gh.Client{User: user, Token: "tok-default"}, nil
		},
	})
	addr, stop, err := Listen(context.Background(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewClient("http://"+addr, h.token)

	// gh-only has no keyring entry; DELETE must ignore secret.ErrNotFound and remove it cleanly.
	st, err := client.DeleteGitHubAccount(context.Background(), "gh-only")
	if err != nil {
		t.Fatalf("DeleteGitHubAccount(gh-only) failed: %v", err)
	}
	if st.Mode != "default" || len(st.Accounts) != 0 {
		t.Fatalf("post-delete status = %+v, want default mode with empty accounts", st)
	}
	after, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if after.GitHub.User != "" || len(after.GitHub.Accounts) != 0 || after.Watch.AutoPost {
		t.Fatalf("post-delete config = %+v, want cleared user/accounts and AutoPost=false", after)
	}
}

func TestPutConfigResetsAutoPostWhenActivatingFromNilClient(t *testing.T) {
	secret.UseMemoryForTest(t)
	harness := enginetest.New(t, enginetest.Options{})
	if err := secret.SetGitHub("bot-new", "gho_bot_new"); err != nil {
		t.Fatal(err)
	}
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			writeJSON(w, http.StatusOK, map[string]string{"login": "bot-new"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ghSrv.Close()

	initial := store.DefaultConfig()
	initial.GitHub.User = "bot-new"
	initial.Watch.AutoPost = true
	if err := store.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Backend{
		Engine: harness.Engine,
		GitHub: nil,
		NewGitHub: func(_ context.Context, user string) (*gh.Client, error) {
			return &gh.Client{User: user, Token: "gho_bot_new", BaseURL: ghSrv.URL, HTTP: ghSrv.Client()}, nil
		},
	})
	addr, stop, err := Listen(context.Background(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewClient("http://"+addr, h.token)

	snap, err := client.Config(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snap.Config.Language = "en"
	updated, err := client.SaveConfig(context.Background(), snap.Config, snap.Revision)
	if err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if updated.Config.Watch.AutoPost {
		t.Fatalf("expected Watch.AutoPost reset to false when activating dedicated user from nil client")
	}
	if cur := h.currentGitHub(); cur == nil || cur.User != "bot-new" {
		t.Fatalf("expected live client swapped to bot-new, got %+v", cur)
	}
}

func TestGitHubIdentitySwitchAndLogoutDisableRepoAutoPostTrueOnly(t *testing.T) {
	secret.UseMemoryForTest(t)
	boolPtr := func(v bool) *bool { return &v }
	harness := enginetest.New(t, enginetest.Options{})
	if err := secret.SetGitHub("bot-a", "tok-a"); err != nil {
		t.Fatal(err)
	}
	if err := secret.SetGitHub("bot-b", "tok-b"); err != nil {
		t.Fatal(err)
	}

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer tok-a":
			writeJSON(w, http.StatusOK, map[string]string{"login": "bot-a"})
		case "Bearer tok-b":
			writeJSON(w, http.StatusOK, map[string]string{"login": "bot-b"})
		default:
			writeJSON(w, http.StatusOK, map[string]string{"login": "default-user"})
		}
	}))
	defer ghSrv.Close()

	initial := store.DefaultConfig()
	initial.GitHub = store.GitHubConfig{User: "bot-a", Accounts: []string{"bot-a", "bot-b"}}
	initial.Watch.AutoPost = false
	initial.Repos = []store.RepoConfig{
		{Name: "o/on", AutoPost: boolPtr(true)},
		{Name: "o/off", AutoPost: boolPtr(false)},
	}
	if err := store.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Backend{
		Engine:        harness.Engine,
		GitHub:        &gh.Client{User: "bot-a", Token: "tok-a", BaseURL: ghSrv.URL, HTTP: ghSrv.Client()},
		GitHubBaseURL: ghSrv.URL,
		GitHubHTTP:    ghSrv.Client(),
		NewGitHub: func(_ context.Context, user string) (*gh.Client, error) {
			tok := "tok-default"
			if user == "bot-a" {
				tok = "tok-a"
			} else if user == "bot-b" {
				tok = "tok-b"
			}
			return &gh.Client{User: user, Token: tok, BaseURL: ghSrv.URL, HTTP: ghSrv.Client()}, nil
		},
	})
	addr, stop, err := Listen(context.Background(), h, "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client := NewClient("http://"+addr, h.token)
	ctx := context.Background()

	checkRepoFlags := func(step string, cfg store.Config) {
		t.Helper()
		if cfg.Watch.AutoPost {
			t.Fatalf("%s: expected global Watch.AutoPost=false", step)
		}
		on := store.FindRepo(cfg, "o/on")
		off := store.FindRepo(cfg, "o/off")
		if on == nil || on.AutoPost != nil {
			t.Fatalf("%s: expected o/on AutoPost cleared to nil, got %+v", step, on)
		}
		if off == nil || off.AutoPost == nil || *off.AutoPost {
			t.Fatalf("%s: expected o/off explicit AutoPost=false preserved, got %+v", step, off)
		}
	}

	reEnable := func(step string) {
		t.Helper()
		snap, err := client.Config(ctx)
		if err != nil {
			t.Fatalf("%s load: %v", step, err)
		}
		snap.Config.Repos = store.CloneRepos(snap.Config.Repos)
		snap.Config.Repos[0].AutoPost = boolPtr(true)
		if _, err := client.SaveConfig(ctx, snap.Config, snap.Revision); err != nil {
			t.Fatalf("%s re-enable: %v", step, err)
		}
	}

	// 1. PUT /api/config/v2 changing GitHub.User disables repo auto_post=true while keeping auto_post=false.
	snap, err := client.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap.Config.GitHub.User = "bot-b"
	updated, err := client.SaveConfig(ctx, snap.Config, snap.Revision)
	if err != nil {
		t.Fatalf("PUT /api/config/v2 switch user: %v", err)
	}
	checkRepoFlags("PUT /api/config/v2", updated.Config)

	// 2. SelectGitHubAccount (dedicated -> dedicated)
	reEnable("before select bot-a")
	if _, err := client.SelectGitHubAccount(ctx, "bot-a"); err != nil {
		t.Fatalf("SelectGitHubAccount(bot-a): %v", err)
	}
	afterSelect, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	checkRepoFlags("SelectGitHubAccount(bot-a)", afterSelect)

	// 3. SelectGitHubAccount (dedicated -> default)
	reEnable("before select default")
	if _, err := client.SelectGitHubAccount(ctx, ""); err != nil {
		t.Fatalf("SelectGitHubAccount(default): %v", err)
	}
	afterDefault, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	checkRepoFlags("SelectGitHubAccount(default)", afterDefault)

	// 4. DeleteGitHubAccount (active dedicated account)
	if _, err := client.SelectGitHubAccount(ctx, "bot-b"); err != nil {
		t.Fatalf("SelectGitHubAccount(bot-b): %v", err)
	}
	reEnable("before delete bot-b")
	if _, err := client.DeleteGitHubAccount(ctx, "bot-b"); err != nil {
		t.Fatalf("DeleteGitHubAccount(bot-b): %v", err)
	}
	afterDelete, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	checkRepoFlags("DeleteGitHubAccount(bot-b)", afterDelete)
}

func TestGitHubAutoPostFollowsActiveAccount(t *testing.T) {
	secret.UseMemoryForTest(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"login": "bot-b"})
	}))
	defer github.Close()

	for _, tc := range []struct {
		name, active, configured, target string
		keep                             bool
	}{
		{"disk already names target", "bot-a", "bot-b", "bot-b", false},
		{"disk already uses default", "bot-a", "", "", false},
		{"no active client", "", "bot-b", "bot-b", false},
		{"same login", "BOT-B", "bot-b", "bot-b", true},
		{"restore active login", "bot-b", "bot-a", "bot-b", true},
	} {
		for _, entry := range []string{"select", "save"} {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				harness := enginetest.New(t, enginetest.Options{})
				on, off := true, false
				cfg := store.DefaultConfig()
				cfg.GitHub.User = tc.configured
				cfg.Watch.AutoPost = true
				cfg.Repos = []store.RepoConfig{
					{Name: "acme/app", AutoPost: &on},
					{Name: "acme/lib", AutoPost: &off},
				}
				cfg.Routes = []store.RouteConfig{
					{Name: "app", Repos: []string{"acme/app"}, Action: store.RouteActionReview, AutoPost: &on},
					{Name: "lib", Repos: []string{"acme/lib"}, Action: store.RouteActionReview, AutoPost: &off},
				}
				if err := store.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
				var active *gh.Client
				if tc.active != "" {
					active = &gh.Client{User: tc.active, Token: "old-token", BaseURL: github.URL, HTTP: github.Client()}
				}
				h := NewServer(Backend{
					Engine: harness.Engine,
					GitHub: active,
					NewGitHub: func(_ context.Context, user string) (*gh.Client, error) {
						return &gh.Client{User: user, Token: "new-token", BaseURL: github.URL, HTTP: github.Client()}, nil
					},
				})
				ctx := t.Context()
				addr, stop, err := ListenIn(ctx, h, "", t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				client := NewClient("http://"+addr, h.token)
				if entry == "select" {
					_, err = client.SelectGitHubAccount(ctx, tc.target)
				} else {
					snap, loadErr := client.Config(ctx)
					if loadErr != nil {
						t.Fatal(loadErr)
					}
					snap.Config.GitHub.User = tc.target
					_, err = client.SaveConfig(ctx, snap.Config, snap.Revision)
				}
				if err != nil {
					t.Fatal(err)
				}
				saved, err := store.LoadConfig()
				if err != nil {
					t.Fatal(err)
				}
				if saved.GitHub.User != tc.target || h.currentGitHub() == nil || !strings.EqualFold(h.activeGitHubUser(), tc.target) {
					t.Fatalf("saved user = %q, active = %q", saved.GitHub.User, h.activeGitHubUser())
				}
				if saved.Watch.AutoPost != tc.keep {
					t.Errorf("watch.auto_post = %t, want %t", saved.Watch.AutoPost, tc.keep)
				}
				checkOverrides := func(scope string, enabled, disabled *bool) {
					t.Helper()
					if tc.keep && (enabled == nil || !*enabled) {
						t.Errorf("%s lost auto_post=true for the same account", scope)
					}
					if !tc.keep && enabled != nil {
						t.Errorf("%s auto_post = %t after switch, want nil", scope, *enabled)
					}
					if disabled == nil || *disabled {
						t.Errorf("%s lost explicit auto_post=false", scope)
					}
				}
				checkOverrides("repo", saved.Repos[0].AutoPost, saved.Repos[1].AutoPost)
				checkOverrides("route", saved.Routes[0].AutoPost, saved.Routes[1].AutoPost)
			})
		}
	}
}

func TestSelectDefaultGitHubAccountChecksVerifiedIdentity(t *testing.T) {
	secret.UseMemoryForTest(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer tok-a":
			writeJSON(w, http.StatusOK, map[string]string{"login": "bot-a"})
		case "Bearer tok-b":
			writeJSON(w, http.StatusOK, map[string]string{"login": "bot-b"})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer github.Close()

	for _, tc := range []struct {
		name       string
		configured string
		oldToken   string
		newToken   string
		keep       bool
	}{
		{"same default identity", "", "tok-a", "tok-a", true},
		{"default identity switched", "", "tok-a", "tok-b", false},
		{"named config switched to default with new identity", "bot-a", "tok-a", "tok-b", false},
		{"named config switched to default with same identity", "bot-a", "tok-a", "tok-a", false},
		{"unverifiable new default identity", "", "tok-a", "tok-bad", false},
		{"unverifiable old default identity", "", "tok-bad", "tok-a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := enginetest.New(t, enginetest.Options{})
			on, off := true, false
			cfg := store.DefaultConfig()
			cfg.GitHub.User = tc.configured
			cfg.Watch.AutoPost = true
			cfg.Repos = []store.RepoConfig{
				{Name: "acme/app", AutoPost: &on},
				{Name: "acme/lib", AutoPost: &off},
			}
			cfg.Routes = []store.RouteConfig{
				{Name: "app", Repos: []string{"acme/app"}, Action: store.RouteActionReview, AutoPost: &on},
				{Name: "lib", Repos: []string{"acme/lib"}, Action: store.RouteActionReview, AutoPost: &off},
			}
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			active := &gh.Client{User: "", Token: tc.oldToken, BaseURL: github.URL, HTTP: github.Client()}
			h := NewServer(Backend{
				Engine: harness.Engine,
				GitHub: active,
				NewGitHub: func(_ context.Context, user string) (*gh.Client, error) {
					return &gh.Client{User: user, Token: tc.newToken, BaseURL: github.URL, HTTP: github.Client()}, nil
				},
			})
			ctx := t.Context()
			addr, stop, err := ListenIn(ctx, h, "", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			client := NewClient("http://"+addr, h.token)
			if _, err := client.SelectGitHubAccount(ctx, ""); err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if saved.GitHub.User != "" {
				t.Fatalf("saved user = %q, want default", saved.GitHub.User)
			}
			if saved.Watch.AutoPost != tc.keep {
				t.Errorf("watch.auto_post = %t, want %t", saved.Watch.AutoPost, tc.keep)
			}
			if tc.keep {
				if saved.Repos[0].AutoPost == nil || !*saved.Repos[0].AutoPost {
					t.Errorf("repo auto_post=true lost when identity unchanged")
				}
				if saved.Routes[0].AutoPost == nil || !*saved.Routes[0].AutoPost {
					t.Errorf("route auto_post=true lost when identity unchanged")
				}
			} else {
				if saved.Repos[0].AutoPost != nil {
					t.Errorf("repo auto_post = %t, want nil", *saved.Repos[0].AutoPost)
				}
				if saved.Routes[0].AutoPost != nil {
					t.Errorf("route auto_post = %t, want nil", *saved.Routes[0].AutoPost)
				}
			}
			if saved.Repos[1].AutoPost == nil || *saved.Repos[1].AutoPost {
				t.Errorf("repo lost explicit auto_post=false")
			}
			if saved.Routes[1].AutoPost == nil || *saved.Routes[1].AutoPost {
				t.Errorf("route lost explicit auto_post=false")
			}
		})
	}
}
