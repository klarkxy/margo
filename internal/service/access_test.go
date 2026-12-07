package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func TestStartupSchedulesOtherReposWhilePRPollIsStalled(t *testing.T) {
	f := newFixture(t, "all")
	pollStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`)
		case "/repos/o/r/pulls":
			pollStarted <- struct{}{}
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := f.svc
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	jobID, err := f.db.EnqueueJob(store.JobKindQueued, "o/other", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitForSignal(t, pollStarted, "initial PR poll")
	waitFor(t, func() bool {
		job, err := f.db.GetJob(jobID)
		return err == nil && job.Status == store.JobStatusDone
	})
}

func TestOwnerDiscoveryPreservesBlockedRepoWhenVisibilityIsLost(t *testing.T) {
	f := newFixture(t, "all")
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			if phase.Load() == 2 {
				fmt.Fprint(w, `[{"full_name":"o/r","name":"r","private":true}]`)
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/user/repository_invitations":
			if phase.Load() == 0 {
				fmt.Fprint(w, `[{"repository":{"full_name":"o/r","private":true}}]`)
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/users/o/repos":
			if phase.Load() == 0 {
				fmt.Fprint(w, `[{"full_name":"o/r","name":"r","private":true}]`)
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/graphql":
			switch phase.Load() {
			case 1:
				http.NotFound(w, r)
			case 2:
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
			default:
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":null}}}`)
			}
		case "/repos/o/r/pulls":
			fmt.Fprint(w, "["+prJSON(1, "other", "MEMBER", "a", false)+"]")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := f.svc
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all"}}
	s.loadConfig = func() (store.Config, error) { return cfg, nil }
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a", Tracked: true, Eligible: true}); err != nil {
		t.Fatal(err)
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "a"}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	jobID, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if !s.accessBlocked("o/r") {
		t.Fatal("initial access check should block o/r")
	}
	phase.Store(1)
	f.advance(time.Hour)
	f.poll(t)
	pull, pullErr := f.db.GetPull("o/r", 1)
	job, jobErr := f.db.GetJob(jobID)
	saved, draftErr := f.db.LoadDraft(draft.ID)
	if pullErr != nil || jobErr != nil || draftErr != nil || pull.State != "open" || job.Status != store.JobStatusQueued || saved.Status != store.DraftOpen || !s.accessBlocked("o/r") {
		t.Fatalf("visibility loss changed tracked work: pull=%s job=%s draft=%s access=%+v errors=%v/%v/%v", pull.State, job.Status, saved.Status, s.RepoAccess(), pullErr, jobErr, draftErr)
	}
	phase.Store(2)
	f.advance(blockedAccessInterval)
	f.poll(t)
	if err := s.CanWriteReview("o", "r"); err != nil {
		t.Fatalf("review remained blocked after access returned: %v", err)
	}
	if saved, err := f.db.LoadDraft(draft.ID); err != nil || saved.Status != store.DraftOpen {
		t.Fatalf("access recovery changed draft status: %s (%v)", saved.Status, err)
	}
	pull, pullErr = f.db.GetPull("o/r", 1)
	job, jobErr = f.db.GetJob(jobID)
	if pullErr != nil || jobErr != nil || pull.State != "open" || job.Status != store.JobStatusQueued {
		t.Fatalf("access recovery lost tracked work: pull=%s job=%s errors=%v/%v", pull.State, job.Status, pullErr, jobErr)
	}
	cfg.Watch.Owners = nil
	f.poll(t)
	pull, pullErr = f.db.GetPull("o/r", 1)
	job, jobErr = f.db.GetJob(jobID)
	if pullErr != nil || jobErr != nil || pull.State != "open" || job.Status != store.JobStatusCanceled || len(s.RepoAccess()) != 0 {
		t.Fatalf("unwatched repo retained: pull=%s job=%s access=%+v errors=%v/%v", pull.State, job.Status, s.RepoAccess(), pullErr, jobErr)
	}
}

func TestOwnerDiscoveryReconcilesConfirmedRenameOfBlockedRepo(t *testing.T) {
	f := newFixture(t, "all")
	var renamed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			fmt.Fprint(w, `[]`)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[{"repository":{"full_name":"o/old","private":true}}]`)
		case "/users/o/repos":
			if renamed.Load() {
				fmt.Fprint(w, `[{"full_name":"o/new","private":true}]`)
			} else {
				fmt.Fprint(w, `[{"full_name":"o/old","private":true}]`)
			}
		case "/graphql":
			if renamed.Load() {
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/new","isPrivate":true,"viewerPermission":"READ"}}}`)
			} else {
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/old","isPrivate":true,"viewerPermission":null}}}`)
			}
		case "/repos/o/new/pulls":
			fmt.Fprint(w, "["+prJSON(1, "other", "MEMBER", "a", false)+"]")
		case "/repos/o/old/pulls":
			t.Error("polled old name despite access block or confirmed rename")
			http.Redirect(w, r, "/repos/o/new/pulls", http.StatusMovedPermanently)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f.svc.github = &gh.Client{BaseURL: server.URL, HTTP: client}
	f.svc.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/old", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if !f.svc.accessBlocked("o/old") {
		t.Fatal("initial access check should block o/old")
	}
	renamed.Store(true)
	f.advance(time.Hour)
	f.poll(t)
	old, oldErr := f.db.GetPull("o/old", 1)
	current, currentErr := f.db.GetPull("o/new", 1)
	if oldErr != nil || currentErr != nil || old.State != "closed" || current.State != "open" {
		t.Fatalf("confirmed rename did not reconcile: old=%s new=%s errors=%v/%v", old.State, current.State, oldErr, currentErr)
	}
}

func TestAbsentUnblockedOwnerRepoIsReconciled(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	s.discovered["o"] = nil
	s.discoveryAt["o"] = f.now()
	s.discoveryAuthoritative["o"] = true
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", WriteReview: gh.AccessAvailable, CheckedAt: f.now()},
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	pull, err := f.db.GetPull("o/r", 1)
	if err != nil || pull.State != "closed" || len(s.RepoAccess()) != 0 {
		t.Fatalf("absent unblocked repository stayed watched: pull=%s access=%+v err=%v", pull.State, s.RepoAccess(), err)
	}
}

func TestOwnerDiscoveryChecksVanishedPrivateRepoBeforeReconciliation(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos", "/user/repos", "/user/repository_invitations":
			fmt.Fprint(w, `[]`)
		case "/graphql":
			if probes.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	s.discovered["o"] = []gh.Repo{{FullName: "o/private", Private: true}, {FullName: "o/public"}}
	for _, repo := range []string{"o/private", "o/public"} {
		if err := f.db.UpsertPull(store.Pull{Repo: repo, Number: 1, State: "open", HeadSHA: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	draft := store.Draft{Owner: "o", Repo: "private", Number: 1, HeadSHA: "a"}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	jobID, err := f.db.EnqueueJob(store.JobKindWatch, "o/private", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	status := s.RepoAccess()
	if err := s.WorkOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	private, privateErr := f.db.GetPull("o/private", 1)
	saved, draftErr := f.db.LoadDraft(draft.ID)
	job, jobErr := f.db.GetJob(jobID)
	if probes.Load() != 1 || len(status) != 1 || status[0].WriteReview != gh.AccessUndetermined || status[0].Blocked ||
		private.State != "open" || saved.Status != store.DraftOpen || job.Status != store.JobStatusQueued ||
		privateErr != nil || draftErr != nil || jobErr != nil {
		t.Fatalf("undetermined probe changed tracked work: access=%+v pull=%s draft=%s job=%s errors=%v/%v/%v",
			status, private.State, saved.Status, job.Status, privateErr, draftErr, jobErr)
	}
	f.advance(blockedAccessInterval)
	f.poll(t)
	status = s.RepoAccess()
	private, privateErr = f.db.GetPull("o/private", 1)
	public, publicErr := f.db.GetPull("o/public", 1)
	saved, draftErr = f.db.LoadDraft(draft.ID)
	if probes.Load() != 2 || len(status) != 1 || status[0].WriteReview != gh.AccessNoAccess || !status[0].Blocked || s.vanishedPrivate["o/private"] ||
		private.State != "open" || public.State != "closed" || saved.Status != store.DraftOpen ||
		privateErr != nil || publicErr != nil || draftErr != nil {
		t.Fatalf("unexpected reconciliation: probes=%d access=%+v private=%s public=%s draft=%s errors=%v/%v/%v",
			probes.Load(), status, private.State, public.State, saved.Status, privateErr, publicErr, draftErr)
	}
}

func TestVanishedPrivateRepoRecoversAfterTransientProbe(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	s.loadConfig = func() (store.Config, error) { return cfg, nil }
	s.discovered["o"] = []gh.Repo{{FullName: "o/r", Private: true}}
	s.repoAccess = map[string]gh.RepoAccess{"o/r": {Repo: "o/r", WriteReview: gh.AccessAvailable, CheckedAt: f.now()}}
	var probes, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos":
			fmt.Fprint(w, `[]`)
		case "/user/repos":
			if probes.Load() < 2 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"full_name":"o/r","private":true}]`)
			}
		case "/graphql":
			if probes.Add(1) == 1 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			} else {
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
			}
		case "/repos/o/r/pulls":
			polls.Add(1)
			fmt.Fprint(w, "["+prJSON(1, "other", "MEMBER", "a", false)+"]")
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "a"}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}

	s.refreshDiscoveredRepos(t.Context(), cfg, nil)
	if held := s.unclaimableRepos(); len(held) != 1 || held[0] != "o/r" || len(s.RepoAccess()) != 0 {
		t.Fatalf("stale access survived disappearance: held=%v access=%+v", held, s.RepoAccess())
	}
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || status[0].Blocked || status[0].WriteReview != gh.AccessUndetermined ||
		!s.vanishedPrivate["o/r"] || polls.Load() != 0 {
		t.Fatalf("transient probe did not keep the repo held: access=%+v private=%v polls=%d", status, s.vanishedPrivate, polls.Load())
	}
	f.poll(t)
	pull, pullErr := f.db.GetPull("o/r", 1)
	saved, draftErr := f.db.LoadDraft(draft.ID)
	watched := s.WatchedRepoNames(cfg)
	if probes.Load() != 2 || polls.Load() != 1 || len(watched) != 1 || watched[0] != "o/r" ||
		s.vanishedPrivate["o/r"] || len(s.unclaimableRepos()) != 0 ||
		pullErr != nil || pull.State != "open" || draftErr != nil || saved.Status != store.DraftOpen {
		t.Fatalf("recovered repo did not resume safely: probes=%d polls=%d watched=%v private=%v held=%v pull=%s draft=%s errors=%v/%v",
			probes.Load(), polls.Load(), watched, s.vanishedPrivate, s.unclaimableRepos(), pull.State, saved.Status, pullErr, draftErr)
	}
}

func TestFirstOwnerDiscoveryRejectsPartialOpenPullRead(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos", "/user/repos":
			fmt.Fprint(w, `[]`)
		case "/graphql":
			probes.Add(1)
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	// This pull would be reconciled if the incomplete DB read were accepted.
	s.discovered["o"] = []gh.Repo{{FullName: "o/public", Archived: true}}
	for _, repo := range []string{"o/missing", "o/public", "o/zbad"} {
		if err := f.db.UpsertPull(store.Pull{Repo: repo, Number: 1, State: "open", HeadSHA: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	draft := store.Draft{Owner: "o", Repo: "public", Number: 1, HeadSHA: "a"}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(cache, "state", "margo.db")), "/")}
	raw, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE pulls SET draft = 'invalid integer' WHERE repo = 'o/zbad'`); err != nil {
		t.Fatal(err)
	}
	if pulls, err := f.db.AllOpenPulls(); err == nil || len(pulls) != 0 {
		t.Fatalf("expected a failed complete-list read, got pulls=%+v err=%v", pulls, err)
	}

	f.poll(t)

	pull, pullErr := f.db.GetPull("o/public", 1)
	saved, draftErr := f.db.LoadDraft(draft.ID)
	if s.discoveryAuthoritative["o"] || probes.Load() != 0 ||
		pullErr != nil || draftErr != nil || pull.State != "open" || saved.Status != store.DraftOpen {
		t.Fatalf("partial read triggered reconciliation: authoritative=%t probes=%d pull=%s draft=%s errors=%v/%v",
			s.discoveryAuthoritative["o"], probes.Load(), pull.State, saved.Status, pullErr, draftErr)
	}
	if summary := s.Health().PollSummary; summary == nil || summary.FailureKind != "open_pulls" || summary.FailedOwners != 0 {
		t.Fatalf("discovery DB read reported as owner failure: %+v", summary)
	}
	s.discoveryAt["o"] = f.now()
	f.poll(t)
	if summary := s.Health().PollSummary; summary == nil || summary.FailureKind != "open_pulls" || summary.FailedOwners != 0 {
		t.Fatalf("reconciliation DB read reported as owner failure: %+v", summary)
	}
}

func TestFirstOwnerDiscoveryChecksMissingReposWithOpenPulls(t *testing.T) {
	for _, tc := range []struct {
		name, graphql string
		write         gh.AccessState
		preserve      bool
	}{
		{"ambiguous", "", gh.AccessUndetermined, true},
		{"not found without prior visibility", `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`, gh.AccessUndetermined, true},
		{"readable private without listing", `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":true,"viewerPermission":"READ"}}}`, gh.AccessAvailable, true},
		{"confirmed public", `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":false,"pullRequests":{"totalCount":0}}}}`, gh.AccessUndetermined, false},
		{"confirmed private fork", `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":true,"isFork":true}}}`, gh.AccessUndetermined, false},
		{"confirmed private archived", `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":true,"isArchived":true}}}`, gh.AccessUndetermined, false},
		{"confirmed private disabled", `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":true,"isDisabled":true}}}`, gh.AccessUndetermined, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "all")
			s := f.svc
			s.loadConfig = func() (store.Config, error) {
				return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all"}}, nil
			}
			var probes atomic.Int32
			var recovered atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/users/o":
					fmt.Fprint(w, `{"type":"User"}`)
				case "/users/o/repos":
					if recovered.Load() {
						fmt.Fprint(w, `[{"full_name":"o/missing","name":"missing","private":true}]`)
					} else {
						fmt.Fprint(w, `[]`)
					}
				case "/user/repos", "/user/repository_invitations":
					fmt.Fprint(w, `[]`)
				case "/graphql":
					probes.Add(1)
					if recovered.Load() {
						fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/missing","isPrivate":true,"viewerPermission":"READ"}}}`)
					} else if tc.graphql == "" {
						http.NotFound(w, r)
					} else {
						fmt.Fprint(w, tc.graphql)
					}
				case "/repos/o/missing/pulls":
					fmt.Fprint(w, "["+prJSON(1, "other", "MEMBER", "a", false)+"]")
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			if err := f.db.UpsertPull(store.Pull{Repo: "o/missing", Number: 1, State: "open", HeadSHA: "a", AuthorAssociation: "MEMBER", Tracked: true, Eligible: true}); err != nil {
				t.Fatal(err)
			}
			draft := store.Draft{Owner: "o", Repo: "missing", Number: 1, HeadSHA: "a"}
			if err := f.db.SaveDraft(&draft); err != nil {
				t.Fatal(err)
			}
			jobID, err := f.db.EnqueueJob(store.JobKindWatch, "o/missing", 1, "a", "")
			if err != nil {
				t.Fatal(err)
			}

			f.poll(t)

			status := s.RepoAccess()
			if probes.Load() != 1 || len(status) != 1 || status[0].WriteReview != tc.write || status[0].Blocked {
				t.Fatalf("first discovery did not diagnose the missing repo: probes=%d, access=%+v", probes.Load(), status)
			}
			cfg, _ := s.loadConfig()
			if watched := s.WatchedRepoNames(cfg); len(watched) != 0 || s.vanishedPrivate["o/missing"] || (!s.vanishedUnknown["o/missing"].IsZero()) != tc.preserve {
				t.Fatalf("restart probe altered visibility: watched=%v private=%v unknown=%v", watched, s.vanishedPrivate, s.vanishedUnknown)
			}
			if tc.preserve {
				f.advance(blockedAccessInterval / 2)
				f.poll(t)
				if probes.Load() != 1 {
					t.Fatalf("upgrade probe was not throttled: probes=%d", probes.Load())
				}
				f.advance(time.Minute)
				f.poll(t)
				if probes.Load() != 2 || s.accessBlocked("o/missing") {
					t.Fatalf("later poll did not keep the candidate unblocked: probes=%d access=%+v", probes.Load(), s.RepoAccess())
				}
				unrelatedID, err := f.db.EnqueueJob(store.JobKindQueued, "other/ready", 1, "", "")
				if err != nil {
					t.Fatal(err)
				}
				if err := s.WorkOnce(t.Context()); err != nil {
					t.Fatal(err)
				}
				s.wg.Wait()
				if unrelated, err := f.db.GetJob(unrelatedID); err != nil || unrelated.Status != store.JobStatusDone {
					t.Fatalf("unrelated job did not run: status=%s err=%v", unrelated.Status, err)
				}
			}
			pull, pullErr := f.db.GetPull("o/missing", 1)
			saved, draftErr := f.db.LoadDraft(draft.ID)
			job, jobErr := f.db.GetJob(jobID)
			wantJob := store.JobStatusCanceled
			if tc.preserve {
				wantJob = store.JobStatusQueued
				if tc.write == gh.AccessAvailable {
					wantJob = store.JobStatusDone
				}
			}
			if pullErr != nil || draftErr != nil || jobErr != nil ||
				(pull.State == "open") != tc.preserve || (saved.Status == store.DraftOpen) != tc.preserve ||
				job.Status != wantJob {
				t.Fatalf("unexpected work state: pull=%s draft=%s job=%s errors=%v/%v/%v",
					pull.State, saved.Status, job.Status, pullErr, draftErr, jobErr)
			}
			if tc.name == "not found without prior visibility" {
				f.advance(unknownVisibilityGrace)
				s = New(Options{DB: f.db, GitHub: s.github, LoadConfig: s.loadConfig, Now: f.now})
				f.svc = s
				f.poll(t)
				pull, pullErr := f.db.GetPull("o/missing", 1)
				saved, draftErr := f.db.LoadDraft(draft.ID)
				if pullErr != nil || draftErr != nil || pull.State != "closed" || saved.Status != store.DraftStale ||
					probes.Load() != 2 || len(s.RepoAccess()) != 0 {
					t.Fatalf("upgrade grace did not expire across restart: probes=%d access=%+v pull=%s draft=%s errors=%v/%v",
						probes.Load(), s.RepoAccess(), pull.State, saved.Status, pullErr, draftErr)
				}
			} else if wantJob == store.JobStatusQueued {
				recovered.Store(true)
				f.advance(time.Hour)
				f.poll(t)
				if err := s.WorkOnce(t.Context()); err != nil {
					t.Fatal(err)
				}
				s.wg.Wait()
				if resumed, err := f.db.GetJob(jobID); err != nil || resumed.Status != store.JobStatusDone {
					t.Fatalf("held job did not resume after rediscovery: status=%s err=%v", resumed.Status, err)
				}
			}
		})
	}
}

func TestOwnerVisibilitySnapshotPreservesOnlyEligiblePrivateReposAcrossRestarts(t *testing.T) {
	f := newFixture(t, "all")
	var missing atomic.Bool
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos":
			if missing.Load() {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"full_name":"o/private","private":true},{"full_name":"o/public"},{"full_name":"o/fork","private":true,"fork":true},{"full_name":"o/archived","private":true,"archived":true},{"full_name":"o/disabled","private":true,"disabled":true}]`)
			}
		case "/user", "/user/repos", "/user/repository_invitations", "/graphql":
			switch r.URL.Path {
			case "/user":
				fmt.Fprint(w, `{"login":"reviewer"}`)
			case "/graphql":
				probes.Add(1)
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
			default:
				fmt.Fprint(w, `[]`)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	github := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	opts := Options{DB: f.db, GitHub: github, LoadConfig: func() (store.Config, error) { return cfg, nil }, Now: f.now}
	f.svc = New(opts)
	names := []string{"o/private", "o/public", "o/fork", "o/archived", "o/disabled"}
	for _, name := range names {
		if err := f.db.UpsertPull(store.Pull{Repo: name, Number: 1, State: "open", HeadSHA: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	f.svc.refreshDiscoveredRepos(t.Context(), cfg, nil)
	missing.Store(true)
	for restarts := 1; restarts <= 2; restarts++ {
		f.svc = New(opts)
		f.poll(t)
		if statuses := f.svc.RepoAccess(); probes.Load() != int32(restarts) || len(statuses) != 1 ||
			statuses[0].Repo != "o/private" || !statuses[0].Blocked || statuses[0].WriteReview != gh.AccessNoAccess {
			t.Fatalf("restart %d: protected the wrong repositories, probes=%d access=%+v", restarts, probes.Load(), statuses)
		}
		for _, name := range names {
			pull, err := f.db.GetPull(name, 1)
			if err != nil || (pull.State == "open") != (name == "o/private") {
				t.Fatalf("restart %d: %s has state %s (err=%v)", restarts, name, pull.State, err)
			}
		}
	}
}

func TestReadableUnknownPrivateRepoRefreshesAffiliationAndPollsImmediately(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	s.loadConfig = func() (store.Config, error) { return cfg, nil }
	var readable atomic.Bool
	var affiliations, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos":
			fmt.Fprint(w, `[]`)
		case "/user/repos":
			affiliations.Add(1)
			if readable.Load() {
				fmt.Fprint(w, `[{"full_name":"o/r","private":true}]`)
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/graphql":
			readable.Store(true)
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
		case "/repos/o/r/pulls":
			polls.Add(1)
			fmt.Fprint(w, "["+prJSON(1, "other", "MEMBER", "a", false)+"]")
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if affiliations.Load() != 2 || polls.Load() != 1 || len(s.vanishedUnknown) != 0 ||
		strings.Join(s.WatchedRepoNames(cfg), ",") != "o/r" {
		t.Fatalf("readable repo did not rejoin discovery: affiliations=%d polls=%d watched=%v unknown=%v",
			affiliations.Load(), polls.Load(), s.WatchedRepoNames(cfg), s.vanishedUnknown)
	}
	select {
	case <-s.wakeCh:
	default:
		t.Fatal("rediscovery did not wake the worker")
	}
}

func TestRevokedPrivateInvitationDropsLinkAndConfirmsMissing(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	var revoked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos", "/user/repos":
			fmt.Fprint(w, `[]`)
		case "/user/repository_invitations":
			if revoked.Load() {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"repository":{"full_name":"o/r","private":true},"html_url":"https://github.com/o/r/invitations"}]`)
			}
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "a"}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || status[0].WriteReview != gh.AccessPending || status[0].InviteURL == "" ||
		!s.vanishedPrivate["o/r"] || !s.vanishedUnknown["o/r"].IsZero() {
		t.Fatalf("pending invitation did not establish prior private visibility: access=%+v private=%v unknown=%v",
			status, s.vanishedPrivate, s.vanishedUnknown)
	}
	revoked.Store(true)
	f.advance(blockedAccessInterval)
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || !status[0].Blocked || status[0].WriteReview != gh.AccessNoAccess || status[0].InviteURL != "" {
		t.Fatalf("revoked invitation did not converge to no_access without its old link: %+v", status)
	}

	f.advance(unknownVisibilityGrace)
	f.svc = New(Options{DB: f.db, GitHub: s.github, LoadConfig: s.loadConfig, Now: f.now})
	f.poll(t)
	status := f.svc.RepoAccess()
	pull, pullErr := f.db.GetPull("o/r", 1)
	saved, draftErr := f.db.LoadDraft(draft.ID)
	if len(status) != 1 || status[0].WriteReview != gh.AccessNoAccess || !status[0].Blocked ||
		pullErr != nil || pull.State != "open" || draftErr != nil || saved.Status == store.DraftStale {
		t.Fatalf("restart lost private invitation evidence: access=%+v pull=%s draft=%s errors=%v/%v",
			status, pull.State, saved.Status, pullErr, draftErr)
	}
}

func TestUnknownVisibilityKeepsInvitationBlockPastGrace(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}, nil
	}
	const link = "https://github.com/o/r/invitations"
	var phase atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/users/o/repos", "/user/repos":
			fmt.Fprint(w, `[]`)
		case "/graphql":
			if phase.Load() == 2 {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
		case "/user/repository_invitations":
			switch phase.Load() {
			case 0:
				fmt.Fprint(w, `[{"repository":{"full_name":"o/r"},"html_url":"`+link+`"}]`)
			case 1:
				http.Error(w, "insufficient scope", http.StatusForbidden)
			default:
				fmt.Fprint(w, `[]`)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	for step := int32(0); step < 3; step++ {
		phase.Store(step)
		if step != 0 {
			f.advance(unknownVisibilityGrace)
			f.poll(t)
		}
		status := s.RepoAccess()
		pull, err := f.db.GetPull("o/r", 1)
		if len(status) != 1 || !status[0].Blocked || status[0].InviteURL != link ||
			s.vanishedUnknown["o/r"].IsZero() || err != nil || pull.State != "open" {
			t.Fatalf("phase %d lost pending invitation hold: access=%+v pull=%s err=%v", step, status, pull.State, err)
		}
	}
	phase.Store(3)
	f.advance(blockedAccessInterval)
	f.poll(t)
	pull, err := f.db.GetPull("o/r", 1)
	if status := s.RepoAccess(); len(status) != 1 || status[0].Blocked || status[0].InviteURL != "" ||
		!s.vanishedUnknown["o/r"].IsZero() || err != nil || pull.State != "closed" {
		t.Fatalf("definitive revocation did not release the hold: access=%+v pull=%s err=%v", status, pull.State, err)
	}
}

func TestExplicitWatchStaysBlockedAfterInvitationDisappears(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	cfg := store.Config{
		Repos: []store.RepoConfig{{Name: "O/R", Watch: true}},
		Watch: store.WatchConfig{Owners: []string{"o"}},
	}
	s.loadConfig = func() (store.Config, error) { return cfg, nil }
	s.vanishedUnknown = map[string]time.Time{"o/r": f.now().Add(unknownVisibilityGrace)}
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", Reviewer: "reviewer", Blocked: true, WriteReview: gh.AccessPending, CheckedAt: f.now()},
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	f.advance(unknownVisibilityGrace)
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || !status[0].Blocked || status[0].WriteReview != gh.AccessNoAccess {
		t.Fatalf("explicit watch lost its block on NOT_FOUND: %+v", status)
	}
}

func TestExplicitWatchResumesJobsWhenRepoBecomesPublicWhilePaused(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{
			Repos: []store.RepoConfig{{Name: "o/r", Watch: true}},
			Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all"},
		}, nil
	}
	s.vanishedUnknown = map[string]time.Time{"o/r": f.now().Add(unknownVisibilityGrace)}
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", Reviewer: "reviewer", Blocked: true, WriteReview: gh.AccessPending, CheckedAt: f.now()},
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	seedWatchPull(t, f.db, "o/r", 1, "a")
	id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"pullRequests":{"totalCount":1}}}}`)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("paused access recheck unexpectedly requested %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	f.advance(blockedAccessInterval)
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || status[0].Blocked || !status[0].KnownPublic {
		t.Fatalf("paused access probe did not confirm public access: %+v", status)
	}
	if err := s.WorkOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if job, err := f.db.GetJob(id); err != nil || job.Status != store.JobStatusDone {
		t.Fatalf("public explicit watch stayed held while paused: status=%s err=%v holds=%v", job.Status, err, s.unclaimableRepos())
	}
}

func TestNonAuthoritativeDiscoveryKeepsPendingAccess(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.vanishedPrivate = map[string]bool{"o/private": true}
	s.vanishedUnknown = map[string]time.Time{"o/unknown": f.now().Add(unknownVisibilityGrace)}
	s.repoAccess = map[string]gh.RepoAccess{
		"o/private": {Repo: "o/private", WriteReview: gh.AccessUndetermined},
		"o/unknown": {Repo: "o/unknown", Blocked: true, InviteURL: "https://github.com/o/unknown/invitations"},
		"other/r":   {Repo: "other/r", Blocked: true},
	}
	private, unknown := s.repoAccess["o/private"], s.repoAccess["o/unknown"]
	s.checkRepoAccess(t.Context(), store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}})
	if status := s.RepoAccess(); len(status) != 2 || status[0] != private || status[1] != unknown {
		t.Fatalf("cleanup discarded access without authoritative discovery: %+v", status)
	}
}

func TestVanishedRepoIsUnclaimableUntilReconciled(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
	s.discovered["o"] = nil
	s.discoveryAuthoritative["o"] = true
	s.vanishedPrivate = map[string]bool{"o/r": true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"isArchived":true,"viewerPermission":"READ"}}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, State: "open", HeadSHA: "a"}); err != nil {
		t.Fatal(err)
	}
	id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	s.checkRepoAccess(t.Context(), cfg)
	if job, claimed, err := f.db.ClaimNextJob(f.now(), true, s.unclaimableRepos()...); err != nil || claimed {
		t.Fatalf("job became claimable between probe and reconciliation: job=%+v claimed=%t err=%v", job, claimed, err)
	}
	if failed, err := s.reconcileVanishedRepos(t.Context(), nil, cfg); err != nil || len(failed) != 0 {
		t.Fatalf("reconcile failed: %v / %v", failed, err)
	}
	job, err := f.db.GetJob(id)
	if err != nil || job.Status != store.JobStatusCanceled || len(s.unclaimableRepos()) != 0 {
		t.Fatalf("reconciliation did not cancel the job and release the hold: status=%s err=%v holds=%v", job.Status, err, s.unclaimableRepos())
	}
}

func TestPausedAccessRecoveryReleasesUnknownRepoJobs(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	s.loadConfig = func() (store.Config, error) {
		return store.Config{Watch: store.WatchConfig{Owners: []string{"o"}, Who: "all"}}, nil
	}
	s.vanishedUnknown = map[string]time.Time{"o/r": f.now().Add(unknownVisibilityGrace)}
	s.discovered["o"] = nil
	s.discoveryAuthoritative["o"] = true
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", Reviewer: "reviewer", Blocked: true, WriteReview: gh.AccessPending, CheckedAt: f.now()},
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	seedWatchPull(t, f.db, "o/r", 1, "a")
	jobID, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
		default:
			t.Errorf("paused recovery should not run owner discovery or pull polling: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}

	f.advance(blockedAccessInterval)
	f.poll(t)
	if status := s.RepoAccess(); len(status) != 1 || status[0].Blocked || status[0].WriteReview != gh.AccessAvailable {
		t.Fatalf("paused access probe did not confirm recovery: %+v", status)
	}
	if err := s.WorkOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	if job, err := f.db.GetJob(jobID); err != nil || job.Status != store.JobStatusDone {
		t.Fatalf("restored access did not resume held job while paused: status=%s err=%v", job.Status, err)
	}
}

func TestBlockedAccessRecheckBacksOffWhenRateLimited(t *testing.T) {
	f := newFixture(t, "all")
	var requests atomic.Int32
	reset := f.now().Add(3 * time.Minute)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "3")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
		fmt.Fprint(w, `{"login":"reviewer"}`)
	}))
	defer server.Close()
	s := f.svc
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := s.github.CurrentUser(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", WriteReview: gh.AccessPending, Blocked: true, CheckedAt: f.now()},
	}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	f.advance(blockedAccessInterval)
	f.poll(t)
	attemptedAt := f.now()
	f.advance(blockedAccessInterval / 2)
	f.poll(t)
	status := s.RepoAccess()[0]
	if !status.Blocked || status.WriteReview != gh.AccessPending || !status.CheckedAt.Equal(attemptedAt) || requests.Load() != 1 {
		t.Fatalf("rate-limited recheck: status=%+v requests=%d", status, requests.Load())
	}
}

func TestRepoAccessRoundStopsAfterGraphQLRateLimit(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newFixture(t, "all")
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/graphql":
					probes.Add(1)
					w.Header().Set("X-RateLimit-Resource", "graphql")
					w.WriteHeader(code)
					fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED"}]}`)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			s := f.svc
			s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
			var repos []store.RepoConfig
			for i := range 3 * maxPollConcurrency {
				repos = append(repos, store.RepoConfig{Name: fmt.Sprintf("o/r%d", i)})
			}
			s.probeRepoAccess(t.Context(), repos, nil, nil)
			if got := probes.Load(); got < 1 || got > maxPollConcurrency {
				t.Fatalf("sent %d GraphQL probes, want at most %d in-flight requests", got, maxPollConcurrency)
			}
		})
	}
}

func TestRepoAccessDoesNotInheritBlockAcrossReviewers(t *testing.T) {
	f := newFixture(t, "all")
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"new-reviewer"}`)
		case "/graphql":
			probes.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s := f.svc
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", Reviewer: "old-reviewer", Blocked: true, CheckedAt: f.now()},
	}
	s.probeRepoAccess(t.Context(), []store.RepoConfig{{Name: "o/r"}}, nil, nil)
	got := s.RepoAccess()[0]
	if probes.Load() != 1 || got.Reviewer != "new-reviewer" || got.WriteReview != gh.AccessUndetermined || got.Blocked {
		t.Fatalf("prior account's block leaked: probes=%d status=%+v", probes.Load(), got)
	}
}

func TestUndeterminedBlockedRecheckKeepsInvitationAndReviewer(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	const invite = "https://github.com/o/r/invitations"
	s.repoAccess = map[string]gh.RepoAccess{
		"o/r": {Repo: "o/r", Reviewer: "reviewer", InviteURL: invite, Blocked: true, CheckedAt: f.now()},
	}
	f.advance(blockedAccessInterval)
	s.recheckBlockedAccess(t.Context(), store.Config{})
	got := s.RepoAccess()[0]
	if got.WriteReview != gh.AccessUndetermined || !got.Blocked || got.Reviewer != "reviewer" || got.InviteURL != invite || !got.CheckedAt.Equal(f.now()) {
		t.Fatalf("undetermined recheck lost diagnostics: %+v", got)
	}
}

func TestPausedStartupDoesNotDelayDueAccessRecheck(t *testing.T) {
	f := newFixture(t, "all")
	s := f.svc
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			if probes.Add(1) == 1 {
				f.advance(blockedAccessInterval)
				http.NotFound(w, r)
			} else {
				fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
			}
		case "/user/repository_invitations":
			fmt.Fprint(w, `[{"repository":{"full_name":"o/r","private":true}}]`)
		default:
			t.Errorf("unexpected request during paused startup: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	s.github = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, func() bool {
		status := s.RepoAccess()
		return len(status) == 1 && status[0].WriteReview == gh.AccessAvailable && !status[0].Blocked
	})
}

func TestReviewerAccessStartupRevocationAndRecovery(t *testing.T) {
	f := newFixture(t, "all")
	var phase, revokedChecks, workingPolls, goodPolls, blockedPolls, mutatingCalls atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer reviewer-token" {
			t.Error("request didn't use daemon review credentials")
		}
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"Reviewer"}`)
		case "/graphql":
			var in struct {
				Query     string
				Variables map[string]string
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !strings.HasPrefix(in.Query, "query(") || strings.Contains(in.Query, "mutation") {
				t.Errorf("expected read-only access query: %#v, %v", in, err)
			}
			name := in.Variables["name"]
			role := `"WRITE"`
			switch name {
			case "missing":
				role = "null"
			case "invited":
				http.NotFound(w, r)
				return
			case "working":
				revokedChecks.Add(1)
				switch phase.Load() {
				case 1:
					fmt.Fprint(w, `{"data":{"viewer":{"login":"Reviewer"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
					return
				case 2:
					w.Header().Set("Retry-After", "1")
					http.Error(w, "rate limited", http.StatusForbidden)
					return
				}
			}
			fmt.Fprintf(w, `{"data":{"viewer":{"login":"Reviewer"},"repository":{"nameWithOwner":"o/%s","isPrivate":true,"viewerPermission":%s,"pullRequests":{"totalCount":0}}}}`, name, role)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[{"repository":{"full_name":"O/Invited"},"html_url":"https://github.com/o/invited/invitations"}]`)
		case "/repos/o/working/pulls":
			workingPolls.Add(1)
			if phase.Load() == 3 {
				fmt.Fprint(w, "["+prJSON(2, "other", "MEMBER", "a", false)+"]")
			} else {
				fmt.Fprint(w, `[]`)
			}
		case "/repos/o/good/pulls":
			goodPolls.Add(1)
			fmt.Fprint(w, `[]`)
		case "/repos/o/missing/pulls":
			fmt.Fprint(w, `[]`)
		default:
			if strings.HasSuffix(r.URL.Path, "/pulls") {
				blockedPolls.Add(1)
			}
			if r.Method != http.MethodGet {
				mutatingCalls.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer github.Close()
	s := f.svc
	s.github = &gh.Client{BaseURL: github.URL, HTTP: github.Client(), Token: "reviewer-token", User: "Reviewer"}
	cfg := store.Config{
		Repos: []store.RepoConfig{{Name: "o/working", Watch: true}, {Name: "o/good", Watch: true}, {Name: "o/missing", Watch: true}, {Name: "o/invited", Watch: true}},
		Watch: store.WatchConfig{Who: "all"},
	}
	s.loadConfig = func() (store.Config, error) { return cfg, nil }
	h := api.NewServer(f.db, s.github, s.loadConfig, nil)
	h.SetRepoAccess(s.RepoAccess, s.CanWriteReview)
	h.SetWatchedRepos(s.WatchedRepoNames)
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, stop, err := api.ListenIn(ctx, h, "", state)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	apiClient, err := api.DiscoverIn(state)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stopRun := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(runCtx) }()
	defer func() {
		if done != nil {
			stopRun()
			<-done
		}
	}()
	waitFor(t, func() bool {
		return len(s.RepoAccess()) == 4 && workingPolls.Load() == 1 && goodPolls.Load() == 1
	})
	if status, err := apiClient.Status(ctx); err != nil || strings.Join(status.WatchedRepos, ",") != "o/good,o/invited,o/missing,o/working" {
		t.Fatalf("status omitted watched repositories: %+v (%v)", status.WatchedRepos, err)
	}
	stopRun()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	done = nil
	statusFor := func(repo string, read, write gh.AccessState, blocked bool) gh.RepoAccess {
		t.Helper()
		viaAPI, err := apiClient.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, status := range viaAPI.RepoAccess {
			if status.Repo == "o/"+repo {
				if status.Reviewer != "Reviewer" || status.ReadPulls != read || status.WriteReview != write ||
					status.Blocked != blocked || status.SettingsURL != "https://github.com/o/"+repo+"/settings/access" || !status.CheckedAt.Equal(f.now()) {
					t.Fatalf("unexpected access status: %+v", status)
				}
				return status
			}
		}
		t.Fatalf("missing access status for %s", repo)
		return gh.RepoAccess{}
	}
	statusFor("working", gh.AccessAvailable, gh.AccessAvailable, false)
	statusFor("missing", gh.AccessAvailable, gh.AccessUndetermined, false)
	if status := statusFor("invited", gh.AccessUndetermined, gh.AccessPending, true); status.InviteURL != "https://github.com/o/invited/invitations" {
		t.Fatal(status)
	}

	phase.Store(1)
	f.advance(2 * time.Minute)
	f.poll(t)
	statusFor("working", gh.AccessNoAccess, gh.AccessNoAccess, true)
	draft := store.Draft{Owner: "o", Repo: "working", Number: 1, HeadSHA: "a", Findings: nil}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := apiClient.PostDraft(ctx, draft.ID, nil); err == nil || !strings.Contains(err.Error(), "review access for o/working is blocked") {
			t.Fatalf("post was not blocked: %v", err)
		}
	}
	if got, err := f.db.LoadDraft(draft.ID); err != nil || got.Status != store.DraftOpen {
		t.Fatalf("blocked publishing changed draft: %+v, %v", got, err)
	}
	seedWatchPull(t, f.db, "o/working", 2, "a")
	seedWatchPull(t, f.db, "o/good", 2, "a")
	badID, err := f.db.EnqueueJob(store.JobKindWatch, "o/working", 2, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	goodID, err := f.db.EnqueueJob(store.JobKindWatch, "o/good", 2, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	s.review = func(context.Context, runner.Deps, runner.PRRequest) (runner.PRResult, error) {
		return runner.PRResult{}, nil
	}
	if err := s.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	job, _ := f.db.GetJob(goodID)
	blocked, _ := f.db.GetJob(badID)
	if job.Status != store.JobStatusDone || blocked.Status != store.JobStatusQueued || blocked.StartedAt != nil {
		t.Fatalf("jobs: good=%+v blocked=%+v", job, blocked)
	}
	f.poll(t)
	if revokedChecks.Load() != 2 {
		t.Fatal("rechecked a blocked repo before the retry interval")
	}
	phase.Store(2)
	f.advance(2 * time.Minute)
	f.poll(t)
	statusFor("working", gh.AccessUndetermined, gh.AccessUndetermined, true)
	if workingPolls.Load() != 1 || blockedPolls.Load() != 0 || mutatingCalls.Load() != 0 || goodPolls.Load() < 3 {
		t.Fatalf("unexpected calls: working=%d blocked=%d review writes=%d good=%d", workingPolls.Load(), blockedPolls.Load(), mutatingCalls.Load(), goodPolls.Load())
	}
	phase.Store(3)
	f.advance(2 * time.Minute)
	if err := f.db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	statusFor("working", gh.AccessAvailable, gh.AccessAvailable, false)
	if workingPolls.Load() != 1 {
		t.Fatal("paused polling fetched pull requests during access recovery")
	}
	if err := f.db.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	f.poll(t)
	if workingPolls.Load() != 2 {
		t.Fatal("recovered repository didn't resume PR polling")
	}
	if err := s.WorkOnce(ctx); err != nil {
		t.Fatal(err)
	}
	s.wg.Wait()
	job, _ = f.db.GetJob(badID)
	if job.Status != store.JobStatusDone {
		t.Fatalf("recovered job: %+v", job)
	}
}
