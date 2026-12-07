package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestDoctorChecksReviewerAccessWithoutModel(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "reviewer"
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Path: t.TempDir(), Watch: true}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer reviewer-token" {
			t.Error("doctor did not use reviewer credentials")
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"viewerPermission":null,"pullRequests":{"totalCount":0}}}}`)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[{"repository":{"full_name":"o/r"},"html_url":"https://github.com/o/r/invitations"}]`)
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	old := newGitHubClient
	t.Cleanup(func() { newGitHubClient = old })
	newGitHubClient = func(_ context.Context, user string) (*gh.Client, error) {
		if user != "reviewer" {
			t.Fatalf("requested identity %q, want reviewer", user)
		}
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Token: "reviewer-token", User: user}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runDoctorIO(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor exit %d: %s", code, stderr.String())
	}
	for _, want := range []string{"o/r (reviewer: reviewer, checked:", "read pull requests: available; submit review: pending_invitation", "https://github.com/o/r/settings/access", "https://github.com/o/r/invitations"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing %q in %q", want, stdout.String())
		}
	}
	if !strings.Contains(stderr.String(), "model probe skipped") {
		t.Errorf("missing model skip: %s", stderr.String())
	}
}

func TestDoctorDaemonDiscoveryHonorsCancellation(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "serve.json"), []byte(fmt.Sprintf(`{"addr":%q,"token":"test"}`, server.Listener.Addr().String())), 0o600); err != nil {
		t.Fatal(err)
	}
	old := newGitHubClient
	defer func() { newGitHubClient = old }()
	newGitHubClient = func(ctx context.Context, _ string) (*gh.Client, error) { return nil, ctx.Err() }
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := doctorRepoAccess(ctx, cfg); !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("daemon discovery ignored cancellation: calls=%d err=%v", calls.Load(), err)
	}
}

func TestDoctorOnlyUsesCurrentCompleteDaemonAccess(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	for _, tc := range []struct {
		name, active, repo, owner string
		watched                   []string
		local                     bool
	}{
		{"complete", "reviewer", "O/R", "", []string{"o/r"}, false},
		{"empty", "reviewer", "", "", []string{"o/r"}, true},
		{"restart required", "old-reviewer", "o/r", "", []string{"o/r"}, true},
		{"missing repo", "reviewer", "o/old", "", []string{"o/r"}, true},
		{"missing owner", "reviewer", "o/r", "another", []string{"o/r"}, true},
		{"missing a repo for a covered owner", "reviewer", "o/r", "o", []string{"o/r", "o/second"}, true},
		{"older daemon omits watch list", "reviewer", "o/r", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
			db, err := store.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			cfg := store.DefaultConfig()
			cfg.GitHub.User = "reviewer"
			cfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true}}
			if tc.owner != "" {
				cfg.Watch.Owners = []string{tc.owner}
			}
			h := api.NewServer(db, &gh.Client{User: tc.active}, func() (store.Config, error) { return cfg, nil }, &api.ConfigFile{
				Load: func() (store.Config, string, error) { return cfg, "revision", nil },
			})
			h.SetRepoAccess(func() []gh.RepoAccess {
				if tc.repo == "" {
					return []gh.RepoAccess{}
				}
				return []gh.RepoAccess{{Repo: tc.repo}}
			}, nil)
			h.SetWatchedRepos(func(store.Config) []string { return tc.watched })
			_, stop, err := api.ListenIn(t.Context(), h, "", "")
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			local := errors.New("local access check requested")
			old := newGitHubClient
			defer func() { newGitHubClient = old }()
			newGitHubClient = func(context.Context, string) (*gh.Client, error) { return nil, local }
			status, err := doctorRepoAccess(t.Context(), cfg)
			if tc.local {
				if !errors.Is(err, local) {
					t.Fatalf("wanted local check, got status=%+v err=%v", status, err)
				}
			} else if err != nil || len(status) != 1 || status[0].Repo != tc.repo {
				t.Fatalf("wanted daemon snapshot, got status=%+v err=%v", status, err)
			}
		})
	}
}

func TestDoctorAccessErrorFailsDespiteSuccessfulModelProbe(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	cfg := store.DefaultConfig()
	cfg.Model = "test/example"
	cfg.Providers = []store.ProviderConfig{{Name: "test", BaseURL: "https://example.test"}}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Path: t.TempDir(), Watch: true}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var state store.DoctorState
	for _, protocol := range []string{llm.ProtocolAnthropic, llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat} {
		state.Results = append(state.Results, store.DoctorResult{
			Provider: "test", Model: "example", Protocol: protocol, CheckedAt: time.Now(), SystemOK: true,
		})
	}
	if err := store.SaveDoctorState(state); err != nil {
		t.Fatal(err)
	}
	old := newGitHubClient
	defer func() { newGitHubClient = old }()
	newGitHubClient = func(context.Context, string) (*gh.Client, error) { return nil, errors.New("reviewer unavailable") }
	var stdout, stderr bytes.Buffer
	if code := runDoctorIO(nil, &stdout, &stderr); code != 1 ||
		!strings.Contains(stdout.String(), "selected protocol:") || !strings.Contains(stderr.String(), "reviewer unavailable") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
}
