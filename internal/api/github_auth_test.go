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
			fmt.Fprint(w, `{"login":"klarkxy"}`)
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
    echo '{"hosts":{"github.com":[{"state":"success","active":true,"host":"github.com","login":"klarkxy"}]}}'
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
	var liveChanges int
	h := NewServer(Backend{
		Engine:        harness.Engine,
		GitHubBaseURL: githubSrv.URL,
		GitHubHTTP:    githubSrv.Client(),
		WebLogin:      webMgr,
		OnGitHubChanged: func(_ context.Context, _ *gh.Client, _ store.GitHubConfig) {
			liveChanges++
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
		if len(disc.DefaultGH) != 1 || disc.DefaultGH[0].Login != "klarkxy" || !disc.DefaultGH[0].Active {
			t.Fatalf("DefaultGH discovery = %+v (err=%q)", disc.DefaultGH, disc.DefaultGHError)
		}
		imported, err := client.ImportDefaultGitHub(ctx, "klarkxy")
		if err != nil {
			t.Fatalf("ImportDefaultGitHub: %v", err)
		}
		if imported.ActiveUser != "klarkxy" || imported.VerifiedLogin != "klarkxy" || imported.Source != "keyring" {
			t.Fatalf("imported status = %+v", imported)
		}
		if stored, kerr := secret.GetGitHub("klarkxy"); kerr != nil || stored != "tok-default-same" {
			t.Fatalf("imported keyring token = %q, %v", stored, kerr)
		}
	}

	// 4. Ephemeral web login returns one-time device code, then hot-swaps to margo-web on completion.
	started, err := client.StartGitHubWebLogin(ctx)
	if err != nil {
		t.Fatalf("StartGitHubWebLogin: %v", err)
	}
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
		if cur.WebLogin.State == gh.WebLoginSucceeded {
			if cur.ActiveUser != "margo-web" || cur.VerifiedLogin != "margo-web" || cur.Source != "keyring" {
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
	if err != nil || defMode.Mode != "default" || defMode.ActiveUser != "" || defMode.VerifiedLogin != "klarkxy" {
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
	if liveChanges < 4 {
		t.Fatalf("expected OnGitHubChanged hook to fire across live switches, got %d", liveChanges)
	}
}
