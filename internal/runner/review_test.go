package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func runRunnerGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func setupReviewPRRepo(t *testing.T) (localDir, baseSHA, headSHA string) {
	t.Helper()
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	local := filepath.Join(root, "local")
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, remote, "init", "--bare")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "init")
	runRunnerGit(t, seed, "config", "user.email", "test@example.com")
	runRunnerGit(t, seed, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(seed, "x.go"), []byte("package x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "add", "x.go")
	runRunnerGit(t, seed, "commit", "-m", "base")
	baseSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(seed, "x.go"), []byte("package x\n\n// head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, seed, "commit", "-am", "head")
	headSHA = runRunnerGit(t, seed, "rev-parse", "HEAD")
	runRunnerGit(t, seed, "remote", "add", "origin", remote)
	runRunnerGit(t, seed, "push", "origin", baseSHA+":refs/heads/main")
	runRunnerGit(t, seed, "push", "origin", headSHA+":refs/pull/7/head")
	oldCloneURL := repoCloneURL
	repoCloneURL = func(owner, repo string) string { return remote }
	t.Cleanup(func() { repoCloneURL = oldCloneURL })
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "init")
	runRunnerGit(t, local, "remote", "add", "origin", "https://github.com/o/r")
	runRunnerGit(t, local, "config", "url."+filepath.ToSlash(remote)+".insteadOf", "https://github.com/o/r")
	return local, baseSHA, headSHA
}

type runnerRouteStreamer struct {
	handler func(req llm.Request) []llm.Event
}

func (s *runnerRouteStreamer) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events := s.handler(req)
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func runnerTerminalEvents(args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventTextDelta, Text: args},
		{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 10, Output: 2}},
		{Kind: llm.EventDone, StopReason: "stop"},
	}
}

func runnerRequestText(req llm.Request) string {
	var b strings.Builder
	for _, message := range req.Messages {
		for _, part := range message.Parts {
			b.WriteString(part.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func TestReviewPRReturnsPartialResultOnReviewError(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReviewPRReturnsPartialResultOnReviewErrorBody(t, lf)
		})
	}
}

func testReviewPRReturnsPartialResultOnReviewErrorBody(t *testing.T, lf ledgerFactory) {
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
	}))
	defer ts.Close()
	db := lf.open(t)
	logDir := filepath.Join(t.TempDir(), "review-logs")
	oldExecuteReview := executeReview
	executeReview = func(context.Context, store.Config, ReviewOptions, *source.ReviewInput) (review.Result, error) {
		return review.Result{LogDir: logDir}, errors.New("injected review failure")
	}
	defer func() { executeReview = oldExecuteReview }()
	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
	result, err := reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err == nil || !strings.Contains(err.Error(), "injected review failure") {
		t.Fatalf("error %v", err)
	}
	if result.Review.LogDir != logDir {
		t.Fatalf("partial review %#v", result.Review)
	}
	if result.Model != "fake" || result.ModelSource != "config" {
		t.Fatalf("partial model fields %#v", result)
	}

	cfg.People = []store.PersonConfig{{Login: "alice", Model: "typo/model"}}
	result, err = reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "unknown model provider") {
		t.Fatalf("invalid author model: %v", err)
	}
	if result.Model != "typo/model" || result.ModelSource != "person alice" {
		t.Fatalf("partial model fields for invalid author model: %#v", result)
	}
}

func TestReviewPRUsesPostedBaselineAndThreadReplies(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReviewPRUsesPostedBaselineAndThreadRepliesBody(t, lf)
		})
	}
}

func testReviewPRUsesPostedBaselineAndThreadRepliesBody(t *testing.T, lf ledgerFactory) {
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	longReply := strings.Repeat("x", 2005)
	extraReplies := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
			if extraReplies {
				bodies := []string{"<!-- margo {\"resolved\":\"old\"} -->" + "\n" + "resolved", "<!-- margo note", "first", "second", "third", "fourth", "fifth", "sixth"}
				comments := make([]map[string]any, 0, len(bodies))
				for i, body := range bodies {
					comments = append(comments, map[string]any{
						"id": 10 + i, "in_reply_to_id": 42, "body": body,
						"created_at": time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC),
						"user":       map[string]any{"login": "alice"},
					})
				}
				data, _ := json.Marshal(comments)
				_, _ = w.Write(data)
				return
			}
			fmt.Fprintf(w, `[
			  {"id":10,"in_reply_to_id":42,"body":%q,"user":{"login":"margo"},"created_at":"2025-12-31T23:59:00Z"},
			  {"id":11,"in_reply_to_id":42,"body":%q,"user":{"login":"margo"},"created_at":"2026-01-01T00:00:00Z"},
			  {"id":12,"in_reply_to_id":42,"body":%q,"user":{"login":"alice"},"created_at":"2026-01-01T00:01:00Z"},
			  {"id":13,"in_reply_to_id":42,"body":"second","user":{"login":"bob"},"created_at":"2026-01-01T00:02:00Z"}
			]`, "<!-- margo {\"resolved\":\"old\"} -->\nresolved", "<!-- margo note", longReply)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	db := lf.open(t)
	prior := store.PRFinding{Repo: "o/r", Number: 7, Finding: postTestFinding(), Status: store.PRFindingOpen, CommentID: 42, PostedDraftID: "old", LastCheckedHead: baseSHA}
	if err := db.UpsertPRFindings([]store.PRFinding{prior}); err != nil {
		t.Fatal(err)
	}
	baseDraft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: baseSHA, BaseSHA: baseSHA, Model: "fake", Language: "en", Findings: []finding.Finding{}}
	if err := db.SaveDraft(&baseDraft); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftPosted(baseDraft.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	oldExecuteReview := executeReview
	var gotInput source.ReviewInput
	streamer := &runnerRouteStreamer{handler: func(req llm.Request) []llm.Event {
		if strings.Contains(runnerRequestText(req), "rechecker") {
			return runnerTerminalEvents(`{"rechecks":[{"id":"f1","status":"open","note":"still present"}]}`)
		}
		if extraReplies {
			return runnerTerminalEvents(`{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":3,"end_line":3,"title":"Rebutted finding","scenario":"scenario","evidence":[{"path":"x.go","start_line":3,"end_line":3,"note":"note"}]}]}`)
		}
		return runnerTerminalEvents(`{"findings":[]}`)
	}}
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		gotInput = *input
		return review.Run(ctx, review.Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Language: cfg.Language})
	}
	defer func() { executeReview = oldExecuteReview }()
	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
	prResult, err := reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if gotInput.Since != baseSHA || gotInput.Base != baseSHA || gotInput.Anchor == nil {
		t.Fatalf("incremental input %#v", gotInput)
	}
	if len(gotInput.Known) != 1 || len(gotInput.Prior) != 1 {
		t.Fatalf("known/prior %#v %#v", gotInput.Known, gotInput.Prior)
	}
	if gotInput.Prior[0].Finding.Severity != finding.SeverityError {
		t.Fatalf("prior severity %q", gotInput.Prior[0].Finding.Severity)
	}
	if len(prResult.Draft.Rechecks) != 1 || prResult.Draft.Rechecks[0].Status != finding.RecheckOpen || prResult.Draft.Rechecks[0].Severity != finding.SeverityError {
		t.Fatalf("rechecks %#v", prResult.Draft.Rechecks)
	}
	if verdict := sink.Verdict(prResult.Draft, nil); verdict != sink.VerdictChangesRequested {
		t.Fatalf("verdict %q", verdict)
	}
	if len(gotInput.Prior[0].Replies) != 3 || !strings.Contains(gotInput.Prior[0].Replies[1].Body, "[reply truncated]") {
		t.Fatalf("replies %#v", gotInput.Prior[0].Replies)
	}

	extraReplies = true
	rebutted := prior
	rebutted.Finding = finding.Finding{
		ID: finding.Fingerprint(finding.KindBug, "x.go", "Rebutted finding"), Kind: finding.KindBug,
		Severity: finding.SeverityError, Path: "x.go", StartLine: 3, EndLine: 3, Title: "Rebutted finding",
	}
	rebutted.Status = store.PRFindingRebutted
	rebutted.CommentID = 43
	if err := db.UpsertPRFindings([]store.PRFinding{rebutted}); err != nil {
		t.Fatal(err)
	}
	prResult, err = reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7, Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if gotInput.Since != "" {
		t.Fatalf("full passed since %q", gotInput.Since)
	}
	if len(gotInput.Prior) == 0 {
		t.Fatal("full review did not recheck prior findings")
	}
	if len(gotInput.Prior[0].Replies) != 5 || gotInput.Prior[0].Replies[0].Body != "second" || gotInput.Prior[0].Replies[4].Body != "sixth" {
		t.Fatalf("replies were not limited to the latest five: %#v", gotInput.Prior[0].Replies)
	}
	if len(gotInput.Prior) != 1 || gotInput.Prior[0].Finding.ID != prior.Finding.ID {
		t.Fatalf("rebutted finding sent for recheck: %#v", gotInput.Prior)
	}
	if len(prResult.Review.Candidates) != 1 || len(prResult.Draft.Findings) != 0 {
		t.Fatalf("rebutted duplicate was not filtered: candidates %#v, findings %#v", prResult.Review.Candidates, prResult.Draft.Findings)
	}
}

func TestPreviewDraftIncludesFullReason(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPreviewDraftIncludesFullReasonBody(t, lf)
		})
	}
}

func testPreviewDraftIncludesFullReasonBody(t *testing.T, lf ledgerFactory) {
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	d.FullReason = "merge commits since the last published review"
	preview, err := PreviewDraft(db, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(preview, "Full review: merge commits since the last published review\n") {
		t.Fatalf("preview missing full reason:\n%s", preview)
	}
}

type failingFindingsLedger struct {
	testLedger
	err   error
	calls int
}

func (l *failingFindingsLedger) PRFindings(repo string, number int) ([]store.PRFinding, error) {
	l.calls++
	if l.err != nil {
		return nil, l.err
	}
	return l.testLedger.PRFindings(repo, number)
}

func TestPreviewDraftFailsWhenPriorFindingsCannotBeRead(t *testing.T) {
	base := openBookLedger(t)
	db := &failingFindingsLedger{testLedger: base, err: errors.New("injected finding read failure")}
	draft := savePostTestDraft(t, db, nil)
	preview, err := PreviewDraft(db, draft, nil)
	if preview != "" || err == nil || !strings.Contains(err.Error(), "could not read prior findings") {
		t.Fatalf("got preview %q, error %v", preview, err)
	}
	if db.calls != 1 {
		t.Fatalf("finding reads=%d", db.calls)
	}
	draft.Posted = &store.PostRecord{Verdict: sink.VerdictApproved}
	preview, err = PreviewDraft(db, draft, nil)
	if err != nil || !strings.Contains(preview, "\nReview: approved\n") {
		t.Fatalf("posted draft without rechecks should not read prior findings: preview %q, error %v", preview, err)
	}
}

func TestReviewPRForwardsWorkerPool(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReviewPRForwardsWorkerPoolBody(t, lf)
		})
	}
}

func testReviewPRForwardsWorkerPoolBody(t *testing.T, lf ledgerFactory) {
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
	}))
	defer ts.Close()
	db := lf.open(t)

	pool := review.NewWorkerPool(5)
	var gotPool *review.WorkerPool
	origExec := executeReview
	defer func() { executeReview = origExec }()
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		gotPool = opts.Pool
		return review.Result{}, nil
	}

	cfg := store.Config{Model: "m", Concurrency: 5, Repos: []store.RepoConfig{{Name: "o/r"}}}
	ghClient := &gh.Client{BaseURL: ts.URL, Token: "t", HTTP: ts.Client()}
	if _, err := reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: ghClient, Pool: pool}, PRRequest{Owner: "o", Repo: "r", Number: 7}); err != nil {
		t.Fatal(err)
	}
	if gotPool != pool {
		t.Fatalf("forwarded pool = %p, want %p", gotPool, pool)
	}
}

func TestReviewPRRunsFullAfterGroupLimitSkips(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReviewPRRunsFullAfterGroupLimitSkipsBody(t, lf)
		})
	}
}

func testReviewPRRunsFullAfterGroupLimitSkipsBody(t *testing.T, lf ledgerFactory) {
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	db := lf.open(t)
	baseDraft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: baseSHA, BaseSHA: baseSHA, Model: "fake", Language: "en", Findings: []finding.Finding{},
		Excluded: []store.DraftExcluded{{Path: "big.go", Reason: diff.ExclusionGroupLimit}}}
	if err := db.SaveDraft(&baseDraft); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftPosted(baseDraft.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	oldExecuteReview := executeReview
	var gotInput source.ReviewInput
	streamer := &runnerRouteStreamer{handler: func(llm.Request) []llm.Event { return runnerTerminalEvents(`{"findings":[]}`) }}
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		gotInput = *input
		return review.Run(ctx, review.Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Language: cfg.Language})
	}
	defer func() { executeReview = oldExecuteReview }()
	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
	prResult, err := reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	if gotInput.Since != "" || !strings.Contains(gotInput.FullReason, "group limit") {
		t.Fatalf("since %q full reason %q", gotInput.Since, gotInput.FullReason)
	}
	if prResult.Draft.FullReason != gotInput.FullReason {
		t.Fatalf("draft full reason %q", prResult.Draft.FullReason)
	}
}

func TestReviewPRRunsFullAfterTimedOutSkips(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testReviewPRRunsFullAfterTimedOutSkipsBody(t, lf)
		})
	}
}

func testReviewPRRunsFullAfterTimedOutSkipsBody(t *testing.T, lf ledgerFactory) {
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	db := lf.open(t)
	baseDraft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: baseSHA, BaseSHA: baseSHA, Model: "fake", Language: "en", Findings: []finding.Finding{},
		Excluded: []store.DraftExcluded{{Path: "big.go", Reason: diff.ExclusionTimedOut}}}
	if err := db.SaveDraft(&baseDraft); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDraftPosted(baseDraft.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	oldExecuteReview := executeReview
	var gotInput source.ReviewInput
	streamer := &runnerRouteStreamer{handler: func(llm.Request) []llm.Event { return runnerTerminalEvents(`{"findings":[]}`) }}
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		gotInput = *input
		return review.Run(ctx, review.Options{Input: input, Client: streamer, Model: "fake", Plan: "groups", Language: cfg.Language})
	}
	defer func() { executeReview = oldExecuteReview }()
	cfg := store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}
	if _, err := reviewPRForTest(context.Background(), Deps{Config: cfg, Ledger: db, GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()}}, PRRequest{Owner: "o", Repo: "r", Number: 7}); err != nil {
		t.Fatal(err)
	}
	if gotInput.Since != "" || !strings.Contains(gotInput.FullReason, "timed out") {
		t.Fatalf("since %q full reason %q", gotInput.Since, gotInput.FullReason)
	}
}

func reviewPRForTest(ctx context.Context, d Deps, req PRRequest) (PRResult, error) {
	out, err := PreparePRReview(ctx, d, req)
	if err != nil {
		return out, err
	}
	err = d.Ledger.SaveDraft(&out.Draft)
	return out, err
}

func TestReviewPRRepoSettingsFlowToReviewAndDraft(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	_, baseSHA, headSHA := setupReviewPRRepo(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/7" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, headSHA, baseSHA)
	}))
	defer ts.Close()

	var llmBody string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if data, err := json.Marshal(payload); err == nil {
			llmBody = string(data)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"findings\\\":[]}\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer llmSrv.Close()

	t.Setenv("TEST_REPO_SETTINGS_KEY", "sk-test")
	cfg := store.DefaultConfig()
	cfg.Language = "en"
	cfg.Intensity = store.IntensityLight
	cfg.Plan = "survey"
	cfg.Timeout = "20m"
	cfg.IdleTimeout = "2m"
	cfg.Providers = []store.ProviderConfig{{
		Name:      "stub",
		Protocol:  store.ProtocolOpenAIChat,
		BaseURL:   llmSrv.URL + "/v1",
		APIKeyEnv: "TEST_REPO_SETTINGS_KEY",
	}}
	cfg.Model = "stub/default-model"
	cfg.Repos = []store.RepoConfig{{
		Name:        "o/r",
		Intensity:   store.IntensityHeavy,
		Plan:        "groups",
		Timeout:     "12m",
		IdleTimeout: "4m",
		Language:    "ja",
	}}

	var gotOpts ReviewOptions
	origExecute := executeReview
	executeReview = func(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
		gotOpts = opts
		return origExecute(ctx, cfg, opts, input)
	}
	defer func() { executeReview = origExecute }()

	db := ledgerFactories[0].open(t)
	res, err := reviewPRForTest(context.Background(), Deps{
		Config: cfg,
		Ledger: db,
		GitHub: &gh.Client{BaseURL: ts.URL, HTTP: ts.Client()},
	}, PRRequest{Owner: "o", Repo: "r", Number: 7})
	if err != nil {
		t.Fatalf("reviewPRForTest failed: %v", err)
	}
	if gotOpts.Language != "ja" || gotOpts.Intensity != store.IntensityHeavy || gotOpts.Plan != "groups" ||
		gotOpts.Timeout != 12*time.Minute || gotOpts.IdleTimeout != 4*time.Minute {
		t.Fatalf("unexpected ReviewOptions: %+v", gotOpts)
	}
	if res.Draft.Language != "ja" || res.Draft.Intensity != store.IntensityHeavy || res.Draft.Plan != "groups" {
		t.Fatalf("unexpected Draft settings: lang=%q intensity=%q plan=%q", res.Draft.Language, res.Draft.Intensity, res.Draft.Plan)
	}
	if !strings.Contains(llmBody, "Japanese") && !strings.Contains(llmBody, "日本語") {
		t.Fatalf("expected Japanese language instruction in LLM request, got: %s", llmBody)
	}
}

func TestExecuteReviewWarnsDeprecatedGroupsPlan(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		content := `{"findings":[]}`
		switch {
		case strings.Contains(body, "# Next task: review direction") || strings.Contains(body, "# Your task: review the change"):
			content = `{"findings":[]}`
		case strings.Contains(body, "# Next task: plan the review"):
			content = `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"a","focus":"check a.go","questions":["ok?"]}]}`
		case strings.Contains(body, "# Your task: survey the change"):
			content = "1. Purpose\nSmall change.\n2. Facts\na.go updated.\n3. Open questions\nNone."
		}
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(content)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", encoded)
	}))
	defer llmSrv.Close()

	t.Setenv("TEST_DEPRECATED_GROUPS_KEY", "sk-test")
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{
		Name:      "stub",
		Protocol:  store.ProtocolOpenAIChat,
		BaseURL:   llmSrv.URL + "/v1",
		APIKeyEnv: "TEST_DEPRECATED_GROUPS_KEY",
	}}
	cfg.Model = "stub/m1"

	var stderr bytes.Buffer
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: t.TempDir(),
		MainDir: t.TempDir(),
		Base:    "base",
		Diff: &diff.Set{Files: []*diff.File{{
			Path: "a.go", Status: diff.StatusModified, Added: 1,
			Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package a", HeadLine: 1}}}},
		}}},
	}
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:  cfg.Model,
		Plan:   "groups",
		Stderr: &stderr,
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview failed: %v", err)
	}
	if !strings.Contains(stderr.String(), `plan "groups" is deprecated and now aliases "survey"`) {
		t.Fatalf("expected deprecation warning on stderr, got: %q", stderr.String())
	}
	if res.Manifest == nil || res.Manifest.Mode != "survey" {
		t.Fatalf("expected legacy groups review to route via survey, got %+v", res.Manifest)
	}
	if len(res.Failures) != 0 {
		t.Fatalf("expected unified survey/planner execution without failures, got %+v", res.Failures)
	}
}

func TestExecuteReviewRecordsFailoverWaitInMetrics(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	llm.ResetPoolCursorsForTest()

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"insufficient_quota","code":"insufficient_quota","message":"quota exceeded"}}`))
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"findings\\\":[]}\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer backup.Close()

	t.Setenv("TEST_FAILOVER_PRIMARY_KEY", "sk-primary")
	t.Setenv("TEST_FAILOVER_BACKUP_KEY", "sk-backup")
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "primary", Protocol: store.ProtocolOpenAIChat, BaseURL: primary.URL + "/v1", APIKeyEnv: "TEST_FAILOVER_PRIMARY_KEY"},
		{Name: "backup", Protocol: store.ProtocolOpenAIChat, BaseURL: backup.URL + "/v1", APIKeyEnv: "TEST_FAILOVER_BACKUP_KEY"},
	}
	cfg.Pools = map[string]store.PoolConfig{
		"daily": {
			Strategy: store.PoolStrategyFailover,
			Models:   []string{"primary/m1", "backup/m2"},
		},
	}

	repoDir := t.TempDir()
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repoDir,
		MainDir: repoDir,
		Base:    "base",
		Diff: &diff.Set{Files: []*diff.File{{
			Path: "hello.go", Status: diff.StatusModified, Added: 1,
			Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package hello", HeadLine: 1}}}},
		}}},
	}

	var stderr bytes.Buffer
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:  "@daily",
		Plan:   "survey",
		Stderr: &stderr,
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if res.LogDir == "" {
		t.Fatal("expected non-empty res.LogDir")
	}
	raw, err := os.ReadFile(filepath.Join(res.LogDir, "metrics.json"))
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	var m review.RunMetrics
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal metrics.json: %v", err)
	}
	if m.SchemaVersion != review.MetricsSchemaVersion {
		t.Fatalf("SchemaVersion = %q, want %q", m.SchemaVersion, review.MetricsSchemaVersion)
	}
	if m.FailoverWaitMs < 20 {
		t.Fatalf("expected FailoverWaitMs >= 20 after primary quota failover, got %d", m.FailoverWaitMs)
	}
}

func TestExecuteReviewConservativeFilterDefaultOnAndOptOut(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("TEST_CF_KEY", "sk-test")

	bugTitle := "Unverified third-party library behavior"
	bugID := finding.Fingerprint(finding.KindBug, "a.go", bugTitle)
	var filterCalls int
	var filterEffort string
	var filterToolChoice any

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.NotFound(w, r)
			return
		}
		var payload struct {
			Effort     string `json:"reasoning_effort"`
			ToolChoice any    `json:"tool_choice"`
			Messages   []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &payload)
		body := string(raw)
		content := `{"findings":[]}`
		switch {
		case payload.ToolChoice == "none" || strings.Contains(body, "conservative secondary verification filter"):
			filterCalls++
			filterEffort = payload.Effort
			filterToolChoice = payload.ToolChoice
			content = fmt.Sprintf(`{"analysis":[{"id":%q,"protected_category":"none","repo_grounded_contradiction":false,"ground":"downgrade_unverified_dependency_or_asset","reasoning":"Dependency internals were not read."}],"comment_ids":[],"downgrade_to_investigate":[%q]}`, bugID, bugID)
		case strings.Contains(body, "# Next task: review direction") || strings.Contains(body, "# Your task: review the change"):
			content = fmt.Sprintf(`{"findings":[{"kind":"bug","severity":"error","path":"a.go","start_line":1,"end_line":1,"title":%q,"scenario":"speculates about third-party internals","evidence":[{"path":"a.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`, bugTitle)
		case strings.Contains(body, "# Next task: plan the review"):
			content = `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"a","focus":"check a.go","questions":["ok?"]}]}`
		case strings.Contains(body, "# Your task: survey the change"):
			content = "1. Purpose\nSmall change.\n2. Facts\na.go updated.\n3. Open questions\nNone."
		}
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(content)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", encoded)
	}))
	defer llmSrv.Close()

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: repoDir,
		MainDir: repoDir,
		Base:    "base",
		Diff: &diff.Set{Files: []*diff.File{{
			Path: "a.go", Status: diff.StatusModified, Added: 1,
			Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "package a", HeadLine: 1}}}},
		}}},
	}

	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{
		Name:      "stub",
		Protocol:  store.ProtocolOpenAIChat,
		BaseURL:   llmSrv.URL + "/v1",
		APIKeyEnv: "TEST_CF_KEY",
	}}
	cfg.Model = "stub/m1"

	// Default ON: filter inherits warm Survey history, aligns effort to high,
	// omits wire tool_choice on turn 1, and downgrades the unverified bug.
	res, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:  cfg.Model,
		Effort: "high",
		Plan:   "survey",
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview default ON failed: %v", err)
	}
	if filterCalls != 1 {
		t.Fatalf("expected conservative filter called once by default, got %d", filterCalls)
	}
	if filterEffort != "high" {
		t.Fatalf("expected filter effort aligned to high with inherited history, got %q", filterEffort)
	}
	if filterToolChoice != nil {
		t.Fatalf("expected filter turn 1 wire tool_choice omitted for cache stability, got %v", filterToolChoice)
	}
	if res.FilterReport == nil || !res.FilterReport.Enabled || len(res.FilterReport.Downgraded) != 1 {
		t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
	}
	if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindInvestigate {
		t.Fatalf("expected downgraded investigate finding, got %+v", res.Findings)
	}

	// Explicit opt-out via config disables filter.
	disable := false
	cfg.ConservativeFilter = &disable
	filterCalls = 0
	resOptOut, err := ExecuteReview(context.Background(), cfg, ReviewOptions{
		Model:  cfg.Model,
		Effort: "high",
		Plan:   "survey",
	}, input)
	if err != nil {
		t.Fatalf("ExecuteReview opt-out failed: %v", err)
	}
	if filterCalls != 0 {
		t.Fatalf("expected 0 filter calls when disabled in config, got %d", filterCalls)
	}
	if resOptOut.FilterReport != nil {
		t.Fatalf("expected nil FilterReport when disabled, got %+v", resOptOut.FilterReport)
	}
	if len(resOptOut.Findings) != 1 || resOptOut.Findings[0].Kind != finding.KindBug {
		t.Fatalf("expected original bug finding preserved when filter disabled, got %+v", resOptOut.Findings)
	}
}
