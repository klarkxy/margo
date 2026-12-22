package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestBatchPreviewFullHistory(t *testing.T) {
	e := &Engine{prs: map[state.PRKey]*prState{}, attempts: map[string]*AttemptView{}, book: &state.Book{}}
	from := time.Unix(1000, 0)
	until := from.Add(time.Hour)
	params := state.ReviewParams{Model: "m", Effort: "high", Plan: "p", Timeout: "5m", Full: true, Fresh: true, Intensity: "high"}
	add := func(id string, n int, at time.Time) *AttemptView {
		key := state.NewPRKey("A", "R", n)
		pr := e.prs[key]
		if pr == nil {
			pr = &prState{key: key, obs: &policy.Observation{State: "open", HeadSHA: "abc"}}
			e.prs[key] = pr
		}
		a := &AttemptView{ID: id, PR: fmt.Sprintf("A/R#%d", n), Head: "ABC", Stage: "prepare", StartedAt: from.Add(-time.Minute), FinishedAt: at, Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassGitHubTransient, Error: "503", Params: &params}
		e.indexStartedAttempt(a)
		e.indexFinishedAttempt(pr, a)
		return a
	}
	for n := 1; n <= 327; n++ {
		add(fmt.Sprint(n), n, from)
	}
	add("before", 328, from.Add(-time.Nanosecond))
	add("until", 329, until)
	add("other-stage", 330, from).Stage = "review"
	add("other-class", 331, from).ErrorClass = policy.ErrClassInternal
	add("latest", 1, until.Add(-time.Nanosecond)).Head = "abc"
	f := BatchFilter{Repo: "a/R", Stage: "prepare", ErrorType: "github_transient", From: from, Until: until}
	preview := func(f BatchFilter) BatchPreview {
		t.Helper()
		p, err := e.batchPreview(f)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := preview(f)
	if p.Hits != 328 || p.PRs != 327 || p.Retryable != 327 || len(p.Items) != 327 {
		t.Fatalf("hits=%d prs=%d ready=%d items=%d", p.Hits, p.PRs, p.Retryable, len(p.Items))
	}
	item := p.Items[0]
	want := params
	want.Fresh = false
	if item.AttemptID != "latest" || item.Hits != 2 || item.Params != want || !params.Fresh || item.Status != "ready" {
		t.Fatalf("latest = %+v", item)
	}
	f.ErrorType = "github_503"
	if preview(f).Hits != 0 {
		t.Fatal("legacy error text matched structured HTTP status")
	}
	f = BatchFilter{AttemptIDs: []string{"1"}}
	if p := preview(f); p.Hits != 1 || p.Skipped["stale"] != 1 {
		t.Fatalf("old selection = %+v", p)
	}
	pr := e.prs[item.Key]
	pr.obs = nil
	f.AttemptIDs = []string{"latest"}
	if p := preview(f); p.Verify != 1 || p.Retryable != 0 {
		t.Fatalf("unknown = %+v", p)
	}
	pr.obs = &policy.Observation{State: "open", HeadSHA: "new"}
	if got := e.batchReason(item); got != "head_changed" {
		t.Fatal(got)
	}
	pr.obs.HeadSHA = "abc"
	add("stop", 1, until).Outcome = state.OutcomeStopped
	pr.summaries = []policy.AttemptSummary{{ID: "stop", UserCanceled: true}}
	if got := e.batchReason(item); got != "canceled" {
		t.Fatal(got)
	}
	add("success", 1, until).Outcome = state.OutcomeSucceeded
	if got := e.batchReason(item); got != "succeeded" {
		t.Fatal(got)
	}
	e.attempts["success"].Publish = &state.Publication{Status: "failed"}
	if p := preview(BatchFilter{AttemptIDs: []string{"success"}}); p.Skipped["publish_failed"] != 1 {
		t.Fatalf("publish = %+v", p)
	}
}
