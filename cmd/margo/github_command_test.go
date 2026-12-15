package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestGitHubCommandLoginImportUseAndLogout(t *testing.T) {
	secret.UseMemoryForTest(t)
	store.IsolateUserDirsForTest(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer gho_cli_bot":
			fmt.Fprint(w, `{"login":"cli-bot"}`)
		case "Bearer gho_cli_web":
			fmt.Fprint(w, `{"login":"cli-web"}`)
		case "Bearer gho_default_acc":
			fmt.Fprint(w, `{"login":"klarkxy"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"Bad credentials"}`)
		}
	}))
	defer srv.Close()

	oldBase, oldHTTP, oldRunner := githubVerifyBaseURL, githubVerifyHTTPClient, githubWebLoginRunner
	githubVerifyBaseURL = srv.URL
	githubVerifyHTTPClient = srv.Client()
	githubWebLoginRunner = func(_ context.Context, onCode func(code, uri string)) (string, error) {
		onCode("CAFE-1234", "https://github.com/login/device")
		return "gho_cli_web", nil
	}
	t.Cleanup(func() {
		githubVerifyBaseURL = oldBase
		githubVerifyHTTPClient = oldHTTP
		githubWebLoginRunner = oldRunner
	})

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
    echo 'gho_default_acc'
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
	t.Setenv("GH_TOKEN", "gho_default_acc")

	// 1. Token stdin login
	var out, errBuf bytes.Buffer
	code := runGitHubIO([]string{"login", "--token-stdin", "--json"}, strings.NewReader("gho_cli_bot\n"), &out, &errBuf)
	if code != 0 {
		t.Fatalf("login --token-stdin code=%d stderr=%s", code, errBuf.String())
	}
	var st api.GitHubAuthStatus
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Mode != "dedicated" || st.ConfiguredUser != "cli-bot" || st.VerifiedLogin != "cli-bot" || st.Source != "keyring" {
		t.Fatalf("post-token status = %+v", st)
	}

	// 2. Isolated web login
	out.Reset()
	errBuf.Reset()
	code = runGitHubIO([]string{"login", "--web", "--json"}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("login --web code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "CAFE-1234") {
		t.Fatalf("expected device code on stderr, got %q", errBuf.String())
	}
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.ConfiguredUser != "cli-web" {
		t.Fatalf("post-web status = %+v, err=%v", st, err)
	}

	// 3. Direct import from default gh
	if runtime.GOOS != "windows" {
		out.Reset()
		errBuf.Reset()
		code = runGitHubIO([]string{"import", "--json"}, strings.NewReader(""), &out, &errBuf)
		if code != 0 {
			t.Fatalf("github import code=%d stderr=%s", code, errBuf.String())
		}
		if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.ConfiguredUser != "klarkxy" || st.Source != "keyring" {
			t.Fatalf("post-import status = %+v, err=%v", st, err)
		}
	}

	// 4. Switch between accounts and --default, then logout
	out.Reset()
	errBuf.Reset()
	if code := runGitHubIO([]string{"use", "cli-bot", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("github use cli-bot failed: %s", errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runGitHubIO([]string{"logout", "--json"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("github logout failed: %s", errBuf.String())
	}
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.Mode != "default" {
		t.Fatalf("post-logout status = %+v, err=%v", st, err)
	}
	if _, kerr := secret.GetGitHub("cli-bot"); !errors.Is(kerr, secret.ErrNotFound) {
		t.Fatalf("expected cli-bot removed from keyring, got %v", kerr)
	}
}

func TestGitHubCommandLogoutRejectsEmptyTarget(t *testing.T) {
	secret.UseMemoryForTest(t)
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := runGitHubIO([]string{"logout", "@"}, strings.NewReader(""), &out, &errBuf); code != 2 {
		t.Fatalf("logout @ exit code = %d, want 2 (stderr=%s)", code, errBuf.String())
	}
	after, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !after.Watch.AutoPost {
		t.Fatal("logout @ must not clear watch.auto_post")
	}
}
