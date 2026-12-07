package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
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
