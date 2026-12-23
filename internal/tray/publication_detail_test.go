package tray

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Every temporary read hold and every new eligibility reason renders a real
// sentence in all three languages instead of the unknown placeholder.
func TestPublicationHoldReasonsAreLocalized(t *testing.T) {
	readCodes := []string{
		"github_read_server", "github_read_rate_limit", "github_read_timeout",
		"github_read_transport", "github_read_permit", "github_read_permission",
		"github_read_canceled",
	}
	eligibilityCodes := map[string]string{
		engine.ReasonCanceledHead:      "pubReason_canceled_head",
		engine.ReasonAccountChanged:    "pubReason_account_changed",
		engine.ReasonAccountUnverified: "pubReason_account_unverified",
		engine.ReasonDraftBusy:         "pubReason_draft_busy",
		engine.ReasonRepoMoved:         "pubReason_repo_moved",
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		for _, code := range readCodes {
			text := m.publicationReasonText(code)
			if text == "" || text == m.Text("serviceUnknownVersion") {
				t.Fatalf("%s %s = %q, want a localized reason", lang, code, text)
			}
		}
		// A kind neither layer knows still renders the generic wait text.
		if got := m.publicationReasonText("github_read_future_kind"); got != m.Text("pubReason_read_wait") {
			t.Fatalf("%s unknown read kind = %q, want the wait text", lang, got)
		}
		for code, key := range eligibilityCodes {
			if got, want := m.publicationReasonText(code), m.Text(key); got != want {
				t.Fatalf("%s %s = %q, want %q", lang, code, got, want)
			}
		}
		for _, key := range []string{"autoPostRetryAt", "autoPostRetryPending", "autoPostNoRetry", "autoPostNextOptional", "autoPostNextManual"} {
			if strings.TrimSpace(m.Text(key)) == "" {
				t.Fatalf("%s is missing %s", lang, key)
			}
		}
	}
}

// The publisher names the account on its own deferral, and a detail view shows
// the retry plan next to the reason.
func TestDeferredPublicationRendersRetryPlan(t *testing.T) {
	retryAt := time.Date(2026, 12, 22, 20, 5, 0, 0, time.UTC)
	attempt := engine.AttemptView{
		Trigger: "watch",
		Publish: &state.Publication{
			Status: engine.PublicationDeferred, Reason: "github_read_server", RetryAt: retryAt,
		},
	}
	if got := attempt.Publish.Status; got != engine.PublicationDeferred {
		t.Fatalf("publication status = %q", got)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		reason := m.publicationReasonText(attempt.Publish.Reason)
		if strings.Contains(reason, "github_read") || reason == m.Text("serviceUnknownVersion") {
			t.Fatalf("%s reason = %q, want a localized sentence", lang, reason)
		}
		retry := retryAt.Local().Format("01-02 15:04")
		line := fmt.Sprintf(m.Text("autoPostRetryAt"), retry)
		if !strings.Contains(line, retry) || strings.Contains(line, "%!") {
			t.Fatalf("%s retry line = %q, want the formatted time", lang, line)
		}
	}
}

func TestDraftViewShowsAutoPostSkipReasonFromSummary(t *testing.T) {
	d := draft("old-skipped-draft")
	sum := store.SummarizeDraft(d, false)
	sum.Trigger = string(policy.TriggerWatch)
	sum.PublishStatus = "skipped"
	sum.PublishReason = engine.ReasonAccountUnverified
	m := &Model{status: api.Status{Language: "zh"}}
	item := PRItem{
		Repo:        "o/r",
		Number:      d.Number,
		HasDraft:    true,
		Summary:     sum,
		Draft:       d,
		DraftOrigin: draftOriginForSummary(sum),
	}
	v := ui.NewTester(func(c *ui.Context) { m.draftView(c, item) }, 640, 480)
	if !v.HasText(m.Text("draftOriginNotPosted")) {
		t.Fatalf("draftView missing origin label %q; texts=%q", m.Text("draftOriginNotPosted"), v.Texts())
	}
	wantReason := m.publicationReasonText(engine.ReasonAccountUnverified)
	if !v.HasText(wantReason) {
		t.Fatalf("draftView missing skip reason %q; texts=%q", wantReason, v.Texts())
	}
}

// A pull request outside the newest page still has its own history: the detail
// asks the local API for it once and replaces the page records.
func TestDetailAttemptsLoadsPerPRHistory(t *testing.T) {
	pr := testPRView("o/r", 7)
	newest := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &newest
	older := testAttempt("older-record", "o/r", 7, state.OutcomeFailed)
	older.StartedAt = newest.StartedAt.Add(-time.Hour)
	f := &detailHistoryClient{
		fakeClient: &fakeClient{
			status:   api.Status{Language: "zh"},
			prs:      []engine.PRView{pr},
			attempts: []engine.AttemptView{newest},
		},
		history: []engine.AttemptView{newest, older},
	}
	m := NewModel(f)
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr, Attempts: []engine.AttemptView{newest}}

	// The first frame keeps the page records while the scoped read starts.
	if got := m.detailAttemptsFor(item); len(got) != 1 || got[0].ID != newest.ID {
		t.Fatalf("first detail history = %+v, want the page record", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.detailAttemptsFor(item); len(got) == 2 {
			if got[0].ID != newest.ID || got[1].ID != older.ID {
				t.Fatalf("detail history order = %+v", got)
			}
			m.mu.Lock()
			loading := m.detailAttemptsLoad["o/r#7"]
			m.mu.Unlock()
			if loading {
				t.Fatal("detail history stayed marked as loading")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the per-PR history never reached the detail")
}

type detailHistoryClient struct {
	*fakeClient
	mu      sync.Mutex
	history []engine.AttemptView
	calls   int
}

func (c *detailHistoryClient) PRAttempts(context.Context, state.PRKey, int) ([]engine.AttemptView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return append([]engine.AttemptView(nil), c.history...), nil
}

func (c *detailHistoryClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *detailHistoryClient) setHistory(attempts []engine.AttemptView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.history = attempts
}

// A cached history must refresh when the same attempt's publication changes,
// even though its ID and outcome stay the same, and must not refetch while the
// revision is unchanged.
func TestDetailAttemptsRefreshAfterPublicationChange(t *testing.T) {
	pr := testPRView("o/r", 7)
	deferred := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	deferred.Publish = &state.Publication{Status: engine.PublicationDeferred, Reason: "github_read_server"}
	pr.Last = &deferred
	pr.AttemptsRevision = 1
	f := &detailHistoryClient{
		fakeClient: &fakeClient{
			status:   api.Status{Language: "zh"},
			prs:      []engine.PRView{pr},
			attempts: []engine.AttemptView{deferred},
		},
		history: []engine.AttemptView{deferred},
	}
	m := NewModel(f)
	// The page holds no record for this pull request, so the rendered history
	// can only come from the per-PR read.
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr}

	waitFor := func(want func(engine.AttemptView) bool, what string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if got := m.detailAttemptsFor(item); len(got) == 1 && want(got[0]) {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("cached history never showed %s: %+v", what, m.detailAttemptsFor(item))
	}
	waitFor(func(a engine.AttemptView) bool {
		return a.Publish != nil && a.Publish.Status == engine.PublicationDeferred
	}, "the deferred publication")

	// The publication posts and the engine moves its revision. The page still
	// carries the deferred record, so only a refreshed history can show the
	// receipt.
	posted := deferred
	posted.Publish = &state.Publication{Status: "posted", ReviewID: 42}
	f.setHistory([]engine.AttemptView{posted})
	pr.AttemptsRevision = 2
	item.View = pr
	waitFor(func(a engine.AttemptView) bool {
		return a.Publish != nil && a.Publish.Status == "posted" && a.Publish.ReviewID == 42
	}, "the posted receipt")

	// A settled revision must not keep asking the service.
	settled := f.callCount()
	for range 5 {
		if got := m.detailAttemptsFor(item); len(got) != 1 || got[0].Publish == nil || got[0].Publish.Status != "posted" {
			t.Fatalf("settled history = %+v", got)
		}
	}
	if after := f.callCount(); after != settled {
		t.Fatalf("settled history issued %d extra requests", after-settled)
	}
}

// A record the newest page already shows must survive the per-PR read, which
// returns only the newest 50: an older unresolved publish failure stays.
func TestDetailAttemptsKeepPageRecordsOutsideThePerPRRead(t *testing.T) {
	pr := testPRView("o/r", 7)
	newest := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	newest.Publish = &state.Publication{Status: "posted", ReviewID: 7}
	pr.Last = &newest
	pr.AttemptsRevision = 3
	// The page keeps an older failed publication the 50-record read omits.
	older := testAttempt("older-failed", "o/r", 7, state.OutcomeSucceeded)
	older.Publish = &state.Publication{Status: "failed", Error: "cannot verify PR: HTTP 503"}
	older.StartedAt = newest.StartedAt.Add(-2 * time.Hour)
	f := &detailHistoryClient{
		fakeClient: &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{pr}},
		history:    []engine.AttemptView{newest},
	}
	m := NewModel(f)
	// The page shows only the older record; the newest attempt is what the
	// scoped read adds.
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr, Attempts: []engine.AttemptView{older}}

	deadline := time.Now().Add(2 * time.Second)
	for {
		got := m.detailAttemptsFor(item)
		if len(got) == 2 {
			if got[0].ID != newest.ID || got[1].ID != older.ID {
				t.Fatalf("merged history order = %+v", got)
			}
			// A page that repeats the scoped record must not duplicate it.
			item.Attempts = []engine.AttemptView{newest, older}
			if again := m.detailAttemptsFor(item); len(again) != 2 {
				t.Fatalf("merged history with an overlapping page = %+v", again)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("merged history = %+v, want the page record kept", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The next step follows the reason: a draft held by a manual publish asks the
// user to wait for that result, while a deferred read hold still offers a
// manual publish. All three languages keep both lines.
func TestPublicationNextStepFollowsTheReason(t *testing.T) {
	cases := []struct {
		name string
		pub  *state.Publication
		key  string
	}{
		{"draft busy", &state.Publication{Status: engine.PublicationDeferred, Reason: engine.ReasonDraftBusy}, "autoPostNextWaitManual"},
		{"read hold", &state.Publication{Status: engine.PublicationDeferred, Reason: "github_read_server"}, "autoPostNextOptional"},
		{"shutdown", &state.Publication{Status: engine.PublicationDeferred, Reason: engine.ReasonShutdown}, "autoPostNextOptional"},
		{"failed", &state.Publication{Status: "failed", Error: "cannot verify PR"}, "autoPostNextManual"},
		{"failed waiting for reconciliation", &state.Publication{Status: "failed", Reconcile: true}, "autoPostNextReconcile"},
		{"permission hold", &state.Publication{Status: "skipped", Reason: "github_read_permission"}, "autoPostNextPermission"},
		{"posted", &state.Publication{Status: "posted"}, ""},
		{"skipped", &state.Publication{Status: "skipped", Reason: engine.ReasonCanceledHead}, ""},
	}
	for _, tc := range cases {
		if got := publicationNextStepKey(tc.pub); got != tc.key {
			t.Fatalf("%s next step = %q, want %q", tc.name, got, tc.key)
		}
	}
	if got := publicationNextStepKey(nil); got != "" {
		t.Fatalf("nil publication next step = %q", got)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		for _, key := range []string{"autoPostNextOptional", "autoPostNextWaitManual", "autoPostNextManual", "autoPostNextReconcile", "autoPostNextPermission", "autoPostNoRetry", "autoPostRetryAt", "autoPostRetryPending"} {
			if strings.TrimSpace(m.Text(key)) == "" {
				t.Fatalf("%s is missing %s", lang, key)
			}
		}
		if m.Text("autoPostNextWaitManual") == m.Text("autoPostNextOptional") {
			t.Fatalf("%s: waiting for a manual publish reads like an offer to publish", lang)
		}
		if m.Text("autoPostNextReconcile") == m.Text("autoPostNextManual") {
			t.Fatalf("%s: reconciling reads like a manual publish", lang)
		}
		if m.Text("autoPostNextPermission") == m.Text("autoPostNextManual") {
			t.Fatalf("%s: a permission hold reads like a manual publish", lang)
		}
	}
}

// A persistent failure is remembered for the revision that produced it: a
// redraw must not re-request, and a new revision must try again.
func TestDetailAttemptsCacheAFailedRead(t *testing.T) {
	pr := testPRView("o/r", 7)
	last := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &last
	pr.AttemptsRevision = 4
	f := &failingDetailClient{
		fakeClient: &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{pr}},
		err:        errors.New("service unavailable"),
	}
	m := NewModel(f)
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr}

	deadline := time.Now().Add(2 * time.Second)
	for f.callCount() == 0 && time.Now().Before(deadline) {
		_ = m.detailAttemptsFor(item)
		time.Sleep(5 * time.Millisecond)
	}
	if got := f.callCount(); got != 1 {
		t.Fatalf("failed read issued %d requests, want 1", got)
	}
	time.Sleep(30 * time.Millisecond)
	for range 5 {
		if got := m.detailAttemptsFor(item); len(got) != 0 {
			t.Fatalf("failed read kept a history: %+v", got)
		}
	}
	// A request started by one of those draws would land after the last call.
	time.Sleep(100 * time.Millisecond)
	if got := f.callCount(); got != 1 {
		t.Fatalf("a persistent failure issued %d requests, want 1", got)
	}

	// A new revision is a new question.
	pr.AttemptsRevision = 5
	item.View = pr
	deadline = time.Now().Add(2 * time.Second)
	for f.callCount() < 2 && time.Now().Before(deadline) {
		_ = m.detailAttemptsFor(item)
		time.Sleep(5 * time.Millisecond)
	}
	if got := f.callCount(); got != 2 {
		t.Fatalf("a new revision issued %d requests in total, want 2", got)
	}
}

type failingDetailClient struct {
	*fakeClient
	mu      sync.Mutex
	calls   int
	err     error
	history []engine.AttemptView
}

func (c *failingDetailClient) PRAttempts(context.Context, state.PRKey, int) ([]engine.AttemptView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return append([]engine.AttemptView(nil), c.history...), c.err
}

func (c *failingDetailClient) setResult(err error, history []engine.AttemptView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
	c.history = history
}

func (c *failingDetailClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// A transient failure of the per-PR read must be retried after a cooldown with
// the same revision: the redraw stays quiet, but a recovered service is not
// blocked forever by the cached error.
func TestDetailAttemptsRetryAfterAFailedReadRecovers(t *testing.T) {
	pr := testPRView("o/r", 7)
	last := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &last
	pr.AttemptsRevision = 7
	recovered := testAttempt("recovered-record", "o/r", 7, state.OutcomeSucceeded)
	recovered.StartedAt = last.StartedAt.Add(-time.Hour)
	f := &failingDetailClient{
		fakeClient: &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{pr}},
		err:        errors.New("service unavailable"),
	}
	m := NewModel(f)
	m.mu.Lock()
	m.detailAttemptsRetryAfter = 40 * time.Millisecond
	m.mu.Unlock()
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr}

	deadline := time.Now().Add(2 * time.Second)
	for f.callCount() == 0 && time.Now().Before(deadline) {
		_ = m.detailAttemptsFor(item)
		time.Sleep(5 * time.Millisecond)
	}
	// Within the cooldown a redraw must not ask again.
	for range 5 {
		_ = m.detailAttemptsFor(item)
	}
	time.Sleep(10 * time.Millisecond)
	if got := f.callCount(); got != 1 {
		t.Fatalf("a redraw inside the cooldown issued %d requests, want 1", got)
	}

	// The service recovers without a new revision; the next draw retries once.
	f.setResult(nil, []engine.AttemptView{recovered})
	time.Sleep(60 * time.Millisecond)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.detailAttemptsFor(item); len(got) == 1 && got[0].ID == recovered.ID {
			if calls := f.callCount(); calls != 2 {
				t.Fatalf("recovery used %d requests, want exactly 2", calls)
			}
			for range 3 {
				_ = m.detailAttemptsFor(item)
			}
			if calls := f.callCount(); calls != 2 {
				t.Fatalf("a recovered history issued %d requests, want 2", calls)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the recovered history never reached the detail: %+v", m.detailAttemptsFor(item))
}

// A failure of a later read must not empty the detail: the last history that
// loaded stays visible while the newest page still contributes its records.
func TestDetailAttemptsKeepTheLastHistoryAfterAFailure(t *testing.T) {
	pr := testPRView("o/r", 7)
	last := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &last
	pr.AttemptsRevision = 3
	kept := testAttempt("kept-record", "o/r", 7, state.OutcomeSucceeded)
	kept.StartedAt = last.StartedAt.Add(-time.Hour)
	f := &failingDetailClient{
		fakeClient: &fakeClient{status: api.Status{Language: "zh"}, prs: []engine.PRView{pr}},
		history:    []engine.AttemptView{kept},
	}
	m := NewModel(f)
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr, Attempts: []engine.AttemptView{last}}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.detailAttemptsFor(item); len(got) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := m.detailAttemptsFor(item); len(got) != 2 || got[1].ID != kept.ID {
		t.Fatalf("loaded history = %+v, want kept-record merged with the page", got)
	}

	// The next read fails on a newer revision. The cooldown keeps it from
	// re-requesting, and the kept history must still describe the PR.
	f.setResult(errors.New("service unavailable"), nil)
	pr.AttemptsRevision = 4
	item.View = pr
	deadline = time.Now().Add(2 * time.Second)
	for f.callCount() < 2 && time.Now().Before(deadline) {
		_ = m.detailAttemptsFor(item)
		time.Sleep(5 * time.Millisecond)
	}
	for range 5 {
		got := m.detailAttemptsFor(item)
		if len(got) != 2 {
			t.Fatalf("a failed read dropped the kept history: %+v", got)
		}
		found := false
		for _, attempt := range got {
			if attempt.ID == kept.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("a failed read dropped %s: %+v", kept.ID, got)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if got := f.callCount(); got != 2 {
		t.Fatalf("the cached failure issued %d requests, want 2", got)
	}
}

// Coming back online clears the cached history failure, so the same revision
// reloads the records that sit outside the newest page.
func TestDetailAttemptsErrorClearedWhenTheServiceReturns(t *testing.T) {
	pr := testPRView("o/r", 7)
	last := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &last
	pr.AttemptsRevision = 6
	recovered := testAttempt("outside-the-page", "o/r", 7, state.OutcomeSucceeded)
	recovered.StartedAt = last.StartedAt.Add(-time.Hour)
	f := &failingDetailClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
			prs:    []engine.PRView{pr},
		},
		err: errors.New("service unavailable"),
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr, Attempts: []engine.AttemptView{last}}

	deadline := time.Now().Add(2 * time.Second)
	for f.callCount() == 0 && time.Now().Before(deadline) {
		_ = m.detailAttemptsFor(item)
		time.Sleep(5 * time.Millisecond)
	}
	if got := f.callCount(); got != 1 {
		t.Fatalf("failed read issued %d requests, want 1", got)
	}
	m.mu.Lock()
	if _, ok := m.detailAttemptsErr["o/r#7"]; !ok {
		m.mu.Unlock()
		t.Fatal("the failed read was not cached")
	}
	// A restart interrupts the service, then it answers again.
	m.online = false
	m.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	if len(m.detailAttemptsErr) != 0 {
		m.mu.Unlock()
		t.Fatalf("online refresh kept %d cached history errors", len(m.detailAttemptsErr))
	}
	m.mu.Unlock()

	// The revision did not move; the detail still reaches the record.
	f.setResult(nil, []engine.AttemptView{recovered})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.detailAttemptsFor(item); len(got) == 2 && got[1].ID == recovered.ID {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the recovered history never reached the detail: %+v", m.detailAttemptsFor(item))
}
