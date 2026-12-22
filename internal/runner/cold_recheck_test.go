package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestColdRecheckFetchesOriginalHead(t *testing.T) {
	testColdRecheck(t, false)
}

func TestColdRecheckRetriesUnavailableOriginalHead(t *testing.T) {
	testColdRecheck(t, true)
}

func testColdRecheck(t *testing.T, initiallyMissing bool) {
	local, base, h2 := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")
	cache, err := ensureCachedRepoClone(t.Context(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	// H1 and H2 are siblings. Line 1 matches base on H2, so only a
	// comparison against the published H1 can validate this citation.
	runRunnerGit(t, local, "fetch", remote, "refs/heads/main")
	runRunnerGit(t, local, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(local, "x.go"), []byte("package wrong\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runRunnerGit(t, local, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-am", "wrong package")
	h1 := runRunnerGit(t, local, "rev-parse", "HEAD")
	publish := func() {
		runRunnerGit(t, local, "push", remote, h1+":refs/archive/original")
	}
	if !initiallyMissing {
		publish()
	}
	if err := exec.Command("git", "-C", cache, "cat-file", "-e", h1).Run(); err == nil {
		t.Fatal("original head already in cache")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, h2, base)
		case "/repos/o/r/pulls/7/comments":
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	book := openBookLedger(t).(bookLedger).Book
	k := state.NewPRKey("o", "r", 7)
	at := time.Now().UTC()
	f := postTestFinding()
	f.Title, f.StartLine, f.EndLine = "Wrong package declaration", 1, 1
	f.Evidence = []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "package wrong"}}
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: h1, Model: "fake", Findings: []finding.Finding{f}}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 1, PostedAt: at, RootCommentIDs: map[string]int64{f.ID: 42}}); err != nil {
		t.Fatal(err)
	}
	row := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, CommentID: 42, PostedDraftID: d.ID, Status: store.PRFindingOpen, LastCheckedHead: h1}
	if err := book.UpsertPRFindings([]store.PRFinding{row}); err != nil {
		t.Fatal(err)
	}
	finish := func(id, head string) state.AttemptEvent {
		return state.AttemptEvent{Ev: state.EvFinished, ID: id, At: at, Head: head, PR: k.String(), Outcome: state.OutcomeSucceeded}
	}
	q := followup.Recheck{ID: 25, PR: k, RootID: 42, DraftID: d.ID, FindingID: f.ID, Head: h1, Triggers: []followup.Trigger{{CommentID: 25, UpdatedAt: at, Body: "Package is intentional"}}}
	before, ok := book.RecheckTarget(k, q.Key())
	if !ok {
		t.Fatal("initial target unavailable")
	}
	if ok, err := book.ApplyRecheck(k, q.Key(), before, finding.Recheck{ID: f.ID, Status: finding.RecheckRebutted}, finish("first", h1)); !ok || err != nil {
		t.Fatal(ok, err)
	}
	q.Triggers = append(q.Triggers, followup.Trigger{CommentID: 29, UpdatedAt: at.Add(time.Minute), Body: "Check the new package declaration"})
	push := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: h2, Model: "fake"}
	if err := book.SaveDraftWithRecheckHandoff(&push, finish("push", h2), nil, []state.RecheckKey{q.Key()}); err != nil {
		t.Fatal(err)
	}

	deps := Deps{Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}}, Ledger: book, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, Target: &q, ExpectedHead: h2}
	calls := 0
	streamer := &runnerRouteStreamer{handler: func(llm.Request) []llm.Event {
		calls++
		if calls == 1 {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_file"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"x.go","start_line":1,"end_line":1}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		return runnerTerminalEvents(fmt.Sprintf(`{"rechecks":[{"id":%q,"status":"resolved","note":"The declaration now uses package x","evidence":{"path":"x.go","line":1}}]}`, f.ID))
	}}
	old := executeReview
	defer func() { executeReview = old }()
	executeReview = func(ctx context.Context, _ store.Config, opts ReviewOptions, in *source.ReviewInput) (review.Result, error) {
		return review.Run(ctx, review.Options{TargetOnly: opts.TargetOnly, OriginalHead: opts.OriginalHead, Input: in, Client: streamer, Model: opts.Model, Artifacts: &review.Artifacts{Dir: t.TempDir()}})
	}
	if initiallyMissing {
		res, err := PreparePRReview(t.Context(), deps, req)
		if err == nil || !strings.Contains(err.Error(), "target recheck incomplete") || errors.Is(err, ErrRefused) || calls != 0 || len(res.Review.Rechecks) != 0 || res.Draft.HeadSHA != "" {
			t.Fatalf("missing H1: err=%v calls=%d rechecks=%+v draft=%s", err, calls, res.Review.Rechecks, res.Draft.HeadSHA)
		}
		if _, ok := book.RecheckResult(k, q.Key()); ok {
			t.Fatal("failed recheck recorded a result")
		}
		if _, _, err := book.ClaimDraft(push.ID); !errors.Is(err, store.ErrRecheckPending) {
			t.Fatalf("claim pending draft: %v", err)
		}
		publish()
	}
	before, ok = book.RecheckTarget(k, q.Key())
	if !ok || before.RecheckHead(q.Key()) != h2 {
		t.Fatal("expanded target unavailable at H2")
	}
	res, err := PreparePRReview(t.Context(), deps, req)
	checks := res.Review.Rechecks
	if err != nil || calls != 2 || len(checks) != 1 || checks[0].ID != f.ID || checks[0].Status != finding.RecheckResolved || res.Draft.HeadSHA != "" {
		t.Fatalf("available H1: err=%v calls=%d rechecks=%+v draft=%s", err, calls, checks, res.Draft.HeadSHA)
	}
	if ok, err := book.ApplyRecheck(k, q.Key(), before, checks[0], finish("retry", h2)); !ok || err != nil {
		t.Fatal(ok, err)
	}
	claimed, _, err := book.ClaimDraft(push.ID)
	if err != nil || len(claimed.Rechecks) != 1 || claimed.Rechecks[0].Status != finding.RecheckResolved {
		t.Fatalf("claim after resolution: %v, rechecks=%+v", err, claimed.Rechecks)
	}
}
