package gh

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
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/secret"
)

func TestResolveTokenForUserPrefersDedicatedKeyringOverDefaultGHAndEnv(t *testing.T) {
	secret.UseMemoryForTest(t)
	t.Setenv("GH_TOKEN", "env-gh-token")
	t.Setenv("GITHUB_TOKEN", "env-github-token")

	old := ghAuthToken
	t.Cleanup(func() { ghAuthToken = old })
	ghCalled := false
	ghAuthToken = func(context.Context, string) (string, error) {
		ghCalled = true
		return "default-gh-token", nil
	}

	if err := secret.SetGitHub("Margo-Bot", "dedicated-margo-token"); err != nil {
		t.Fatal(err)
	}
	client, err := NewClientFor(context.Background(), "margo-bot")
	if err != nil {
		t.Fatal(err)
	}
	if client.Token != "dedicated-margo-token" {
		t.Fatalf("client.Token = %q, want dedicated-margo-token", client.Token)
	}
	if ghCalled {
		t.Fatal("default gh must not be called when Margo owns a dedicated keyring token")
	}
	tok, src, err := ResolveTokenForUser(context.Background(), "margo-bot")
	if err != nil || tok != "dedicated-margo-token" || src != "keyring" {
		t.Fatalf("ResolveTokenForUser = (%q, %q, %v)", tok, src, err)
	}

	if err := secret.DeleteGitHub("margo-bot"); err != nil {
		t.Fatal(err)
	}
	tok, src, err = ResolveTokenForUser(context.Background(), "margo-bot")
	if err != nil || tok != "default-gh-token" || src != "gh" || !ghCalled {
		t.Fatalf("fallback ResolveTokenForUser = (%q, %q, %v), ghCalled=%v", tok, src, err, ghCalled)
	}
}

func TestCleanDefaultGHEnvAndIsolatedWebLoginEnv(t *testing.T) {
	base := []string{
		"HOME=/Users/dev",
		"PATH=/usr/bin:/bin",
		"GH_TOKEN=leaked-gh-token",
		"GITHUB_TOKEN=leaked-github-token",
		"GH_ENTERPRISE_TOKEN=leaked-ent",
		"GH_CONFIG_DIR=/custom/gh",
		"GIT_CONFIG_GLOBAL=/Users/dev/.gitconfig",
	}
	clean := strings.Join(CleanDefaultGHEnv(base), "\n")
	for _, forbidden := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "GH_ENTERPRISE_TOKEN=", "GH_CONFIG_DIR="} {
		if strings.Contains(clean, forbidden) {
			t.Fatalf("CleanDefaultGHEnv retained %s:\n%s", forbidden, clean)
		}
	}
	if !strings.Contains(clean, "HOME=/Users/dev") || !strings.Contains(clean, "GIT_CONFIG_GLOBAL=/Users/dev/.gitconfig") {
		t.Fatalf("CleanDefaultGHEnv dropped user home env:\n%s", clean)
	}

	tmp := filepath.Join(t.TempDir(), "isolated-gh")
	isolated := strings.Join(IsolatedWebLoginEnv(base, tmp), "\n")
	for _, forbidden := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "GH_ENTERPRISE_TOKEN=", "GH_CONFIG_DIR=/custom/gh", "GIT_CONFIG_GLOBAL=/Users/dev/.gitconfig"} {
		if strings.Contains(isolated, forbidden) {
			t.Fatalf("IsolatedWebLoginEnv retained %s:\n%s", forbidden, isolated)
		}
	}
	if !strings.Contains(isolated, "GH_CONFIG_DIR="+tmp) || !strings.Contains(isolated, "GIT_CONFIG_GLOBAL="+filepath.Join(tmp, "gitconfig")) {
		t.Fatalf("IsolatedWebLoginEnv missing isolated paths:\n%s", isolated)
	}
}

func TestParseDeviceFlowLineHandlesANSICodesAndClipboardFormat(t *testing.T) {
	cases := []struct {
		line     string
		wantCode string
		wantURI  string
	}{
		{"\x1b[33m!\x1b[0m First copy your one-time code: \x1b[1m7701-C5F6\x1b[0m", "7701-C5F6", ""},
		{"! One-time code (ABCD-1234) copied to clipboard", "ABCD-1234", ""},
		{"Open this URL to continue in your web browser: https://github.com/login/device", "", "https://github.com/login/device"},
	}
	for _, tc := range cases {
		code, uri := ParseDeviceFlowLine(tc.line)
		if code != tc.wantCode || uri != tc.wantURI {
			t.Fatalf("ParseDeviceFlowLine(%q) = (%q, %q), want (%q, %q)", tc.line, code, uri, tc.wantCode, tc.wantURI)
		}
	}
}

func TestDefaultGHAccountsJSONAndLegacyFallback(t *testing.T) {
	oldRun := runDefaultGHCommand
	t.Cleanup(func() { runDefaultGHCommand = oldRun })

	runDefaultGHCommand = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
			return []byte(`{
				"hosts": {
					"github.com": [
						{"state": "success", "active": false, "host": "github.com", "login": "margo-bot"},
						{"state": "success", "active": true, "host": "github.com", "login": "reviewer"}
					]
				}
			}`), nil
		}
		t.Fatalf("unexpected command: %v", args)
		return nil, nil
	}
	accounts, err := DefaultGHAccounts(context.Background(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 || accounts[0].Login != "reviewer" || !accounts[0].Active || accounts[1].Login != "margo-bot" || accounts[1].Active {
		t.Fatalf("DefaultGHAccounts ordering = %+v", accounts)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" && r.Header.Get("Authorization") == "Bearer legacy-token" {
			fmt.Fprint(w, `{"login":"legacy-user"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	runDefaultGHCommand = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
			return []byte("unknown flag: --json"), fmt.Errorf("exit status 1")
		}
		if len(args) >= 2 && args[0] == "auth" && args[1] == "token" {
			return []byte("legacy-token\n"), nil
		}
		return nil, fmt.Errorf("unexpected %v", args)
	}
	accounts, err = DefaultGHAccounts(context.Background(), srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || accounts[0].Login != "legacy-user" || !accounts[0].Active {
		t.Fatalf("legacy fallback accounts = %+v", accounts)
	}
}

func TestDefaultWebLoginRunnerIsolatesAndCleansUpEphemeralGHConfigDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub used for subprocess isolation check")
	}
	homeDir := t.TempDir()
	defaultGHDir := filepath.Join(homeDir, ".config", "gh")
	if err := os.MkdirAll(defaultGHDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinelHosts := filepath.Join(defaultGHDir, "hosts.yml")
	if err := os.WriteFile(sentinelHosts, []byte("github.com:\n    user: untouched-user\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(t.TempDir(), "observed-config-dir.txt")
	binDir := t.TempDir()
	fakeGH := filepath.Join(binDir, "gh")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${GH_TOKEN:-}" != "" ] || [ "${GITHUB_TOKEN:-}" != "" ]; then
  echo "environment token leaked into gh subprocess" >&2
  exit 2
fi
if [ "${GH_CONFIG_DIR:-}" = "" ] || [ "${GH_CONFIG_DIR}" = %q ]; then
  echo "GH_CONFIG_DIR was not isolated: ${GH_CONFIG_DIR:-empty}" >&2
  exit 3
fi
case "$1 $2" in
  "auth login")
    printf '%%s' "$GH_CONFIG_DIR" > %q
    echo "! First copy your one-time code: 9F2A-88BC" >&2
    echo "Open this URL to continue in your web browser: https://github.com/login/device" >&2
    printf 'gho_ephemeral_token\n' > "$GH_CONFIG_DIR/token.txt"
    exit 0
    ;;
  "auth token")
    cat "$GH_CONFIG_DIR/token.txt"
    exit 0
    ;;
esac
exit 1
`, defaultGHDir, recordPath)
	if err := os.WriteFile(fakeGH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("GH_TOKEN", "ambient-shell-token")
	t.Setenv("GITHUB_TOKEN", "ambient-github-token")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var gotCode, gotURI string
	token, err := DefaultWebLoginRunner(context.Background(), func(code, uri string) {
		gotCode, gotURI = code, uri
	})
	if err != nil {
		t.Fatalf("DefaultWebLoginRunner failed: %v", err)
	}
	if token != "gho_ephemeral_token" {
		t.Fatalf("token = %q, want gho_ephemeral_token", token)
	}
	if gotCode != "9F2A-88BC" || gotURI != "https://github.com/login/device" {
		t.Fatalf("device callback = (%q, %q)", gotCode, gotURI)
	}
	ephemeralDirBytes, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(string(ephemeralDirBytes)); !os.IsNotExist(statErr) {
		t.Fatalf("ephemeral GH_CONFIG_DIR %q was not wiped: %v", string(ephemeralDirBytes), statErr)
	}
	afterHosts, err := os.ReadFile(sentinelHosts)
	if err != nil || !strings.Contains(string(afterHosts), "untouched-user") {
		t.Fatalf("default gh hosts.yml was modified: %q, %v", string(afterHosts), err)
	}
}

func TestWebLoginManagerLifecycleAndCancel(t *testing.T) {
	secret.UseMemoryForTest(t)
	unblock := make(chan struct{})
	var completedMu sync.Mutex
	var completedLogin string

	mgr := &WebLoginManager{
		Runner: func(ctx context.Context, onCode func(code, uri string)) (string, error) {
			onCode("1122-3344", "https://github.com/login/device")
			select {
			case <-unblock:
				return "gho_verified_bot", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
		Verify: func(_ context.Context, token string) (string, error) {
			if token != "gho_verified_bot" {
				return "", fmt.Errorf("unexpected token")
			}
			return "margo-bot", nil
		},
		OnComplete: func(_ context.Context, login, token string) error {
			if err := secret.SetGitHub(login, token); err != nil {
				return err
			}
			completedMu.Lock()
			completedLogin = login
			completedMu.Unlock()
			return nil
		},
	}

	snap := mgr.Start(context.Background(), time.Second)
	if snap.State != WebLoginAwaiting || snap.UserCode != "1122-3344" || snap.VerificationURI != "https://github.com/login/device" {
		t.Fatalf("initial awaiting snapshot = %+v", snap)
	}
	close(unblock)
	deadline := time.Now().Add(2 * time.Second)
	for {
		cur := mgr.Snapshot()
		if cur.State == WebLoginSucceeded {
			if cur.Login != "margo-bot" || cur.UserCode != "" {
				t.Fatalf("succeeded snapshot = %+v", cur)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for WebLoginSucceeded; last=%+v", cur)
		}
		time.Sleep(5 * time.Millisecond)
	}
	completedMu.Lock()
	gotLogin := completedLogin
	completedMu.Unlock()
	if gotLogin != "margo-bot" {
		t.Fatalf("completedLogin = %q", gotLogin)
	}

	// Verify Cancel aborts an in-flight session cleanly.
	blockForever := make(chan struct{})
	defer close(blockForever)
	mgr.Runner = func(ctx context.Context, onCode func(code, uri string)) (string, error) {
		onCode("5566-7788", "https://github.com/login/device")
		select {
		case <-blockForever:
			return "", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	snap2 := mgr.Start(context.Background(), time.Second)
	canceled := mgr.Cancel(snap2.SessionID)
	if canceled.State != WebLoginCanceled {
		t.Fatalf("Cancel snapshot = %+v", canceled)
	}
}

func TestCleanupTempAuthDirRemovesSensitiveFiles(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ephemeral")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	hostsPath := filepath.Join(target, "hosts.yml")
	if err := os.WriteFile(hostsPath, []byte("github.com:\n  oauth_token: gho_secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanupTempAuthDir(target)
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp auth dir removed, stat err = %v", err)
	}
}

func TestDefaultWebLoginRunnerWaitDelayAndTempCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture uses POSIX sh")
	}
	binDir := t.TempDir()
	fakeGH := filepath.Join(binDir, "gh")
	markerFile := filepath.Join(binDir, "tmp-config-dir.txt")
	script := `#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "login" ]; then
  printf '%s' "$GH_CONFIG_DIR" > ` + markerFile + `
  printf 'github.com:
  oauth_token: gho_wait_delay_ok
' > "$GH_CONFIG_DIR/hosts.yml"
  echo "! First copy your one-time code: 1234-ABCD"
  echo "Open https://github.com/login/device"
  (sleep 15) &
  exit 0
fi
if [ "$1" = "auth" ] && [ "$2" = "token" ]; then
  echo "gho_wait_delay_ok"
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeGH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prevBin, prevDelay := webLoginGHBinary, webLoginWaitDelay
	webLoginGHBinary = fakeGH
	webLoginWaitDelay = 150 * time.Millisecond
	t.Cleanup(func() {
		webLoginGHBinary = prevBin
		webLoginWaitDelay = prevDelay
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var gotCode, gotURI string
	tok, err := DefaultWebLoginRunner(ctx, func(code, uri string) {
		gotCode, gotURI = code, uri
	})
	if err != nil {
		t.Fatalf("DefaultWebLoginRunner returned error: %v", err)
	}
	if tok != "gho_wait_delay_ok" {
		t.Fatalf("token = %q, want gho_wait_delay_ok", tok)
	}
	if gotCode != "1234-ABCD" || gotURI != "https://github.com/login/device" {
		t.Fatalf("device flow parsed = (%q, %q)", gotCode, gotURI)
	}
	rawDir, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(rawDir))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temporary GH_CONFIG_DIR %q removed, stat err = %v", string(rawDir), err)
	}
}
