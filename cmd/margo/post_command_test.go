package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func saveCLIClaimableDraft(t *testing.T) (*store.DB, store.Draft) {
	t.Helper()
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40),
		CreatedAt: time.Now(), Findings: []finding.Finding{{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug"}},
	}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	return db, d
}

func TestPostNonTerminalWithoutYesDoesNotClaimDraft(t *testing.T) {
	db, d := saveCLIClaimableDraft(t)
	var stdout, stderr bytes.Buffer
	code := runPostIO([]string{d.ID}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "stdin is not a terminal; pass --yes to post") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("draft was claimed: %v", err)
	}
}

func TestPostJSONWithoutYesIsUsageErrorAndDoesNotClaimDraft(t *testing.T) {
	db, d := saveCLIClaimableDraft(t)
	var stdout, stderr bytes.Buffer
	code := runPostIO([]string{d.ID, "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--json requires --yes") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("draft was claimed: %v", err)
	}
}

func TestPostRefusesConfirmedRepositoryBlocksWithoutWriting(t *testing.T) {
	for _, tc := range []struct {
		name, daemonReviewer string
		daemon               bool
		daemonRepo           string
		invite               string
		unblocked            bool
		active, saved        string
		wantProbes           int32
	}{
		{name: "daemon snapshot", daemonReviewer: "Reviewer", daemon: true, daemonRepo: "O/R"},
		{name: "daemon block for different reviewer", daemonReviewer: "someone-else", daemon: true, daemonRepo: "O/R", invite: "[]", wantProbes: 1},
		{name: "daemon block for unknown reviewer", daemon: true, daemonRepo: "O/R", invite: "[]", wantProbes: 1},
		{name: "daemon unblocked for different reviewer", daemonReviewer: "someone-else", daemon: true, daemonRepo: "O/R", unblocked: true, invite: "[]", wantProbes: 1},
		{name: "daemon restart required", daemonReviewer: "reviewer", daemon: true, daemonRepo: "O/R", saved: "someone-else", unblocked: true, invite: "[]", wantProbes: 1},
		{name: "daemon active user differs from CLI config", daemonReviewer: "reviewer", daemon: true, daemonRepo: "O/R", active: "reviewer", saved: "reviewer", unblocked: true, invite: "[]", wantProbes: 1},
		{name: "daemon snapshot without draft repo", daemonReviewer: "reviewer", daemon: true, daemonRepo: "o/watched", invite: `[{"repository":{"full_name":"o/r","private":true}}]`, wantProbes: 1},
		{name: "confirmed missing access", invite: "[]", wantProbes: 1},
		{name: "pending invitation", invite: `[{"repository":{"full_name":"o/r","private":true}}]`, wantProbes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, draft := saveCLIClaimableDraft(t)
			if tc.daemon {
				h := api.NewServer(db, &gh.Client{User: tc.active}, nil, &api.ConfigFile{
					Load: func() (store.Config, string, error) {
						cfg := store.DefaultConfig()
						cfg.GitHub.User = tc.saved
						return cfg, "revision", nil
					},
				})
				h.SetRepoAccess(func() []gh.RepoAccess {
					return []gh.RepoAccess{{Repo: tc.daemonRepo, Reviewer: tc.daemonReviewer, Blocked: !tc.unblocked, WriteReview: gh.AccessUndetermined, SettingsURL: "https://github.com/o/r/settings/access"}}
				}, nil)
				_, stop, err := api.ListenIn(t.Context(), h, "", "")
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
			}
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/graphql":
					probes.Add(1)
					fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
				case "/user/repository_invitations":
					fmt.Fprint(w, tc.invite)
				default:
					t.Errorf("access refusal must precede PR reads and review writes, got %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			old := newGitHubClient
			defer func() { newGitHubClient = old }()
			newGitHubClient = func(context.Context, string) (*gh.Client, error) {
				return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
			}
			var stdout, stderr bytes.Buffer
			if code := runPostIO([]string{draft.ID, "--yes"}, nil, &stdout, &stderr); code != 3 ||
				!strings.Contains(strings.ToLower(stderr.String()), "review access for o/r is blocked") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
			}
			if got := probes.Load(); got != tc.wantProbes {
				t.Fatalf("local access probes = %d, want %d", got, tc.wantProbes)
			}
			if saved, err := db.LoadDraft(draft.ID); err != nil || saved.Status != store.DraftOpen {
				t.Fatalf("blocked post changed draft: %+v (%v)", saved, err)
			}
		})
	}
}

func TestDraftsShowsPostingBeforeReconciliation(t *testing.T) {
	db, draft := saveCLIClaimableDraft(t)
	_, token, err := db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginPublish(draft.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	draftsOutput := func(args ...string) string {
		t.Helper()
		var code int
		out := captureStdout(t, func() { code = runDrafts(args) })
		if code != 0 {
			t.Fatalf("drafts %v exited %d", args, code)
		}
		return out
	}
	checkJSON := func(posting bool, status string) {
		t.Helper()
		type row struct {
			Status        string `json:"status"`
			Posting       *bool  `json:"posting"`
			DisplayStatus string `json:"display_status"`
		}
		var detail row
		var list []row
		if out := draftsOutput(draft.ID, "--json"); json.Unmarshal([]byte(out), &detail) != nil || detail.Posting == nil ||
			*detail.Posting != posting || detail.Status != store.DraftOpen || detail.DisplayStatus != status {
			t.Fatalf("JSON draft detail: %q", out)
		}
		if out := draftsOutput("--json"); json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 || list[0].Posting == nil ||
			*list[0].Posting != posting || list[0].Status != store.DraftOpen || list[0].DisplayStatus != status {
			t.Fatalf("JSON draft list: %q", out)
		}
	}
	checkJSON(true, "posting")
	if out := draftsOutput(draft.ID); !strings.Contains(out, "posting lease active") || strings.Contains(out, "--reconcile") {
		t.Fatalf("live draft detail: %q", out)
	}
	if out := draftsOutput(); !strings.Contains(out, "posting") || strings.Contains(out, "reconciliation pending") {
		t.Fatalf("live draft list: %q", out)
	}
	if err := db.ReleaseDraft(draft.ID, token); err != nil {
		t.Fatal(err)
	}
	checkJSON(false, "reconciliation pending")
	if out := draftsOutput(draft.ID); !strings.Contains(out, "margo post "+draft.ID+" --reconcile") {
		t.Fatalf("released draft detail: %q", out)
	}
	if out := draftsOutput(); !strings.Contains(out, "reconciliation pending") {
		t.Fatalf("released draft list: %q", out)
	}
}

func TestPostOutputsKnownReceiptOnReadbackError(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprint("json=", asJSON), func(t *testing.T) {
			db, draft := saveCLIClaimableDraft(t)
			draft.Findings[0].Inline = true
			if err := db.SaveDraft(&draft); err != nil {
				t.Fatal(err)
			}
			const url = "https://example.test/review/123"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/o/r/pulls/7":
					fmt.Fprintf(w, `{"state":"open","head":{"sha":%q}}`, draft.HeadSHA)
				case "/repos/o/r/pulls/7/reviews":
					fmt.Fprintf(w, `{"id":123,"html_url":%q,"submitted_at":"2026-01-03T03:04:05Z"}`, url)
				default:
					fmt.Fprint(w, "[]")
				}
			}))
			defer server.Close()
			oldNewClient := newGitHubClient
			newGitHubClient = func(context.Context, string) (*gh.Client, error) {
				return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
			}
			defer func() { newGitHubClient = oldNewClient }()
			args := []string{draft.ID, "--yes"}
			if asJSON {
				args = append(args, "--json")
			}
			var stdout, stderr bytes.Buffer
			code := runPostIO(args, strings.NewReader(""), &stdout, &stderr)
			if code != 3 || !strings.Contains(stderr.String(), "not all posted inline comments are available") || !strings.Contains(stdout.String(), url) {
				t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if asJSON {
				var receipt struct {
					ID       int64    `json:"review_id"`
					Warnings []string `json:"warnings"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &receipt); err != nil || receipt.ID != 123 || len(receipt.Warnings) != 1 {
					t.Fatalf("receipt %q: %v", stdout.String(), err)
				}
			}
		})
	}
}

func TestPostReconcileUsesCLITokenDespiteDaemonAccessBlock(t *testing.T) {
	db, draft := saveCLIClaimableDraft(t)
	_, token, err := db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := db.BeginPublish(draft.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseDraft(draft.ID, token); err != nil {
		t.Fatal(err)
	}
	h := api.NewServer(db, &gh.Client{}, nil, &api.ConfigFile{
		Load: func() (store.Config, string, error) { return store.DefaultConfig(), "revision", nil },
	})
	h.SetRepoAccess(func() []gh.RepoAccess {
		return []gh.RepoAccess{{Repo: "o/r", Reviewer: "reviewer", Blocked: true, SettingsURL: "https://github.com/o/r/settings/access"}}
	}, nil)
	_, stop, err := api.ListenIn(t.Context(), h, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			fmt.Fprintf(w, `[{"id":123,"commit_id":%q,"body":%q,"state":"COMMENTED","submitted_at":"2026-01-03T03:04:05Z","user":{"login":"reviewer"}}]`,
				draft.HeadSHA, "<!-- margo-publish:"+intent.ID+" -->")
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	old := newGitHubClient
	defer func() { newGitHubClient = old }()
	newGitHubClient = func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runPostIO([]string{draft.ID, "--reconcile", "--json"}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
	var result struct {
		ReviewID   int64 `json:"review_id"`
		Reconciled bool  `json:"reconciled"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.ReviewID != 123 || !result.Reconciled {
		t.Fatalf("reconciled receipt = %q, %v", stdout.String(), err)
	}
	saved, err := db.LoadDraft(draft.ID)
	if err != nil || saved.Posted == nil || saved.Posted.ReviewID != 123 || saved.PublishIntent != nil {
		t.Fatalf("reconciled draft = %+v, %v", saved, err)
	}
}

func TestPostReconcilePreservesForbiddenWritesForRetry(t *testing.T) {
	for _, kind := range []string{"label", "reply"} {
		t.Run(kind, func(t *testing.T) {
			db, draft := saveCLIClaimableDraft(t)
			seed := store.PublishIntent{Dropped: []string{"f1"}}
			if kind == "label" {
				cfg := store.DefaultConfig()
				cfg.Labels.Reviewer = "reviewed-by/margo"
				if err := store.SaveConfig(cfg); err != nil {
					t.Fatal(err)
				}
			} else {
				draft.Rechecks = []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Note: "fixed"}}
				if err := db.SaveDraft(&draft); err != nil {
					t.Fatal(err)
				}
				seed.ResolutionCommentIDs = map[string]int64{"old": 42}
			}
			_, token, err := db.ClaimDraft(draft.ID)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := db.BeginPublish(draft.ID, token, seed)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.ReleaseDraft(draft.ID, token); err != nil {
				t.Fatal(err)
			}

			var writes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "GET /repos/o/r/pulls/7/reviews":
					fmt.Fprintf(w, `[{"id":123,"commit_id":%q,"body":%q,"state":"COMMENTED","submitted_at":"2026-01-03T03:04:05Z","user":{"login":"reviewer"}}]`,
						draft.HeadSHA, "<!-- margo-publish:"+intent.ID+" -->")
				case "GET /repos/o/r/labels":
					fmt.Fprint(w, `[{"name":"reviewed-by/margo"}]`)
				case "GET /repos/o/r/issues/7/labels", "GET /repos/o/r/pulls/7/comments":
					fmt.Fprint(w, "[]")
				case "POST /graphql":
					fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`)
				case "POST /repos/o/r/issues/7/labels", "POST /repos/o/r/pulls/7/comments/42/replies":
					writes.Add(1)
					if r.Header.Get("Authorization") == "Bearer read-only" {
						http.Error(w, `{"message":"Resource not accessible by personal access token"}`, http.StatusForbidden)
					} else if kind == "label" {
						fmt.Fprint(w, `[{"name":"reviewed-by/margo"}]`)
					} else {
						fmt.Fprint(w, `{"id":456}`)
					}
				default:
					t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			old := newGitHubClient
			defer func() { newGitHubClient = old }()
			credential := "read-only"
			newGitHubClient = func(context.Context, string) (*gh.Client, error) {
				return &gh.Client{Token: credential, BaseURL: server.URL, HTTP: server.Client()}, nil
			}

			var stdout, stderr bytes.Buffer
			args := []string{draft.ID, "--reconcile", "--json"}
			if code := runPostIO(args, nil, &stdout, &stderr); code == 0 || !strings.Contains(stdout.String(), `"review_id":123`) ||
				!strings.Contains(stderr.String(), "Resource not accessible by personal access token") {
				t.Fatalf("read-only reconcile exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
			}
			saved, err := db.LoadDraft(draft.ID)
			if err != nil || saved.Posted == nil || saved.Posted.ReviewID != 123 || saved.PublishIntent == nil {
				t.Fatalf("receipt or pending intent missing: %+v, %v", saved, err)
			}
			if kind == "label" && saved.PublishIntent.LabelsSynced || kind == "reply" && saved.PublishIntent.ResolutionCommentIDs["old"] != 42 {
				t.Fatalf("denied %s write not preserved: %+v", kind, saved.PublishIntent)
			}
			credential = "write-capable"
			stdout.Reset()
			stderr.Reset()
			if code := runPostIO(args, nil, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), `"reconciled":true`) {
				t.Fatalf("write-capable reconcile exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
			}
			saved, err = db.LoadDraft(draft.ID)
			if err != nil || saved.PublishIntent != nil || writes.Load() != 2 {
				t.Fatalf("recovery attempted %d writes, pending draft = %+v, %v", writes.Load(), saved, err)
			}
		})
	}
}

func TestPostRejectedIntentCleanupDoesNotAuthorizeFreshPublish(t *testing.T) {
	db, draft := saveCLIClaimableDraft(t)
	seedRejectedIntent := func() {
		t.Helper()
		_, token, err := db.ClaimDraft(draft.ID)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := db.BeginPublish(draft.ID, token, store.PublishIntent{Dropped: []string{"f1"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.MarkPublishRejected422(draft.ID, token, intent.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.ReleaseDraft(draft.ID, token); err != nil {
			t.Fatal(err)
		}
	}
	posts := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case r.URL.Path == "/repos/o/r/pulls/7" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"state":"open","head":{"sha":%q}}`, draft.HeadSHA)
		case r.URL.Path == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodGet:
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/repos/o/r/pulls/7/reviews" && r.Method == http.MethodPost:
			posts <- struct{}{}
			if len(posts) == 2 {
				http.Error(w, "review rejected", http.StatusUnprocessableEntity)
				return
			}
			fmt.Fprint(w, `{"id":123,"submitted_at":"2026-01-03T03:04:05Z"}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer server.Close()
	oldNewClient := newGitHubClient
	newGitHubClient = func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
	}
	defer func() { newGitHubClient = oldNewClient }()
	for _, tc := range []struct {
		args       []string
		code       int
		note       string
		seedIntent bool
	}{
		{[]string{"--yes", "--drop="}, 3, "cannot change exclusions on an existing publish intent", true},
		{[]string{"--yes"}, 3, "warning: rejected publish intent cleared; no review was sent", false},
		{[]string{"--reconcile"}, 0, "no review was sent", true},
		{[]string{"--reconcile", "--json"}, 0, "no review was sent", true},
		{[]string{"--reconcile"}, 3, "No publish intent to reconcile", false},
		{[]string{"--yes"}, 3, "preview and confirm with the saved exclusions", false},
		{[]string{"--yes", "--drop="}, 0, "", false},
	} {
		if tc.seedIntent {
			seedRejectedIntent()
		}
		var stdout, stderr bytes.Buffer
		code := runPostIO(append([]string{draft.ID}, tc.args...), strings.NewReader(""), &stdout, &stderr)
		if code != tc.code || !strings.Contains(stderr.String(), tc.note) {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.args, code, stdout.String(), stderr.String())
		}
		if tc.note != "" && (len(posts) != 0 || strings.Contains(stdout.String(), "Posted review:")) {
			t.Fatalf("%v unexpectedly posted a review", tc.args)
		}
		if len(tc.args) == 2 && tc.args[1] == "--json" {
			var result map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result["reconciled"] != false || result["review_id"] != float64(0) ||
				!strings.Contains(stdout.String(), "no review was sent") {
				t.Fatalf("cleanup JSON should indicate no recovered review: %q, %v", stdout.String(), err)
			}
		} else if tc.args[0] == "--reconcile" && code == 0 &&
			(!strings.Contains(stdout.String(), "no review was sent") || strings.Contains(stdout.String(), "Reconciled review:")) {
			t.Fatalf("cleanup should report no recovered review: %q", stdout.String())
		}
	}
	loaded, err := db.LoadDraft(draft.ID)
	if len(posts) != 1 || err != nil || loaded.Posted == nil || len(loaded.Posted.Dropped) != 0 {
		t.Fatalf("fresh publish did not use the explicit empty drop list: posts=%d draft=%+v err=%v", len(posts), loaded, err)
	}
	var alreadyOut, alreadyErr bytes.Buffer
	if code := runPostIO([]string{draft.ID, "--reconcile"}, strings.NewReader(""), &alreadyOut, &alreadyErr); code != 3 ||
		!strings.Contains(alreadyErr.String(), "review 123 is already recorded") || strings.Contains(alreadyErr.String(), "no review was sent") {
		t.Fatalf("reconcile of an already recorded review: exit=%d stderr=%q", code, alreadyErr.String())
	}
	fresh := draft
	fresh.ID = ""
	if err := db.SaveDraft(&fresh); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runPostIO([]string{fresh.ID, "--yes", "--drop=f1"}, strings.NewReader(""), &stdout, &stderr)
	if code != 3 || !strings.Contains(stderr.String(), "422") || !strings.Contains(stderr.String(), "no review was sent") || stdout.Len() == 0 || strings.Contains(stdout.String(), "Posted review:") {
		t.Fatalf("fresh rejected publish: exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	loaded, err = db.LoadDraft(fresh.ID)
	if err != nil || len(posts) != 2 || loaded.Posted != nil || loaded.PublishIntent != nil || len(loaded.RetryDrops) != 1 || loaded.RetryDrops[0] != "f1" {
		t.Fatalf("fresh rejection should clear intent but save drops: posts=%d draft=%+v err=%v", len(posts), loaded, err)
	}
}

func TestExitCodeMapping(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("x: %w", runner.ErrUsage), 2},
		{fmt.Errorf("x: %w", runner.ErrRefused), 3},
		{store.ErrDraftPosted, 3},
		{store.ErrDraftBusy, 3},
		{store.ErrDraftNotOpen, 3},
		{fmt.Errorf("x: %w", store.ErrPublishPending), 3},
		{context.Canceled, 3},
		{store.ErrSchemaTooNew, 1},
		{io.EOF, 1},
	}
	for _, tc := range tests {
		if got := exitCode(tc.err); got != tc.want {
			t.Fatalf("exitCode(%v)=%d want %d", tc.err, got, tc.want)
		}
	}
	if !errors.Is(fmt.Errorf("x: %w", runner.ErrUsage), runner.ErrUsage) {
		t.Fatal("test error wrapping broken")
	}
}

func TestPRInvalidRunOptionsDoNotStartDirectJob(t *testing.T) {
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restoreCache)
	if err := store.SaveConfig(store.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"owner/repo#1", "--timeout", "not-a-duration"},
		{"owner/repo#1", "--plan", "missing"},
	} {
		if code := runPR(args); code != 2 {
			t.Fatalf("runPR(%q) exit %d", args, code)
		}
	}
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	jobs, err := db.ListJobs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("validation failure started jobs: %#v", jobs)
	}
}

func ExampleparseDropIDs() {
	fmt.Println(parseDropIDs("f1, f2,,f1"))
	// Output: [f1 f2]
}

func TestPostCommandPrintsAndReturnsWarnings(t *testing.T) {
	head := strings.Repeat("a", 40)
	labelAdds := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"sha":"cccc"}}`, head)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_, _ = w.Write([]byte(`{"id":123,"html_url":"https://example.test/review/123","submitted_at":"2026-01-03T03:04:05Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/123/comments":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			_, _ = w.Write([]byte(`[{"name":"reviewed-by/other"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
			var payload struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			for _, name := range payload.Labels {
				labelAdds <- name
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/"):
			http.Error(w, "reply failed", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldNewClient := newGitHubClient
	var clientUsers []string
	newGitHubClient = func(_ context.Context, user string) (*gh.Client, error) {
		clientUsers = append(clientUsers, user)
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
	}
	defer func() { newGitHubClient = oldNewClient }()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	defer restoreConfig()
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "margorita114514"
	cfg.Labels.Reviewer = "reviewed-by/other"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, jsonMode := range []bool{false, true} {
		func() {
			restore := store.SetCacheDirForTest(t.TempDir())
			defer restore()
			db, err := store.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, BaseSHA: "cccc", CreatedAt: time.Now(), Findings: []finding.Finding{}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old", Path: "x.go"}}}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			old := finding.Finding{ID: "old", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "old"}
			if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
				t.Fatal(err)
			}
			args := []string{d.ID, "--yes"}
			if jsonMode {
				args = append(args, "--json")
			}
			var stdout, stderr bytes.Buffer
			code := runPostIO(args, strings.NewReader(""), &stdout, &stderr)
			if code != 3 || !strings.Contains(stderr.String(), "--reconcile") {
				t.Fatalf("json=%v exit %d stderr %q", jsonMode, code, stderr.String())
			}
			select {
			case name := <-labelAdds:
				if name != "reviewed-by/other" {
					t.Fatalf("added label %q", name)
				}
			default:
				t.Fatal("reviewer label was not added")
			}
			if !strings.Contains(stderr.String(), "warning: could not reply") {
				t.Fatalf("json=%v stderr %q", jsonMode, stderr.String())
			}
			if jsonMode && !strings.Contains(stdout.String(), `"warnings":["could not reply`) {
				t.Fatalf("json stdout %q", stdout.String())
			}
		}()
	}
	if len(clientUsers) != 2 || clientUsers[0] != "margorita114514" || clientUsers[1] != "margorita114514" {
		t.Fatalf("client users %v", clientUsers)
	}
}
