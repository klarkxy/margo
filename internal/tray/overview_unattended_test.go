package tray

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func newOverviewFixture(t *testing.T, client *fakeClient) *Model {
	t.Helper()
	m := NewModel(client)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}
	return m
}

func TestOverviewNavQuietAndNoAttentionBadge(t *testing.T) {
	now := time.Now()
	failed := testAttempt("a-fail", "o/r", 12, state.OutcomeFailed)
	failed.FinishedAt = now.Add(-2 * time.Minute)
	draft := store.Draft{
		ID: "r-12-abc-1", Owner: "o", Repo: "r", Number: 12,
		Title: "Fix flaky retry", HeadSHA: "abc", Status: store.DraftOpen,
		CreatedAt: now.Add(-time.Minute),
	}
	pr := testPRView("o/r", 12)
	pr.Title = "Fix flaky retry"
	pr.Head = "abc"
	pr.Last = &failed

	st := api.Status{
		Running:      0,
		Concurrency:  2,
		Version:      "v1.2.3",
		APIVersion:   api.APIVersion,
		WatchedRepos: []string{"o/r"},
		RepoAccess:   []gh.RepoAccess{{Repo: "o/r", ReadPulls: gh.AccessNoAccess, WriteReview: gh.AccessNoAccess, Blocked: true}},
		Health:       &api.DaemonHealth{Readiness: api.DaemonReady},
	}
	st.Watch.Hour = 2
	st.Watch.HourLimit = 20
	st.Watch.Day = 10
	st.Watch.DayLimit = 100

	m := newOverviewFixture(t, &fakeClient{
		status:   st,
		attempts: []engine.AttemptView{failed},
		prs:      []engine.PRView{pr},
		drafts:   []store.Draft{draft},
		cfg:      store.Config{Model: "provider/model-a", GitHub: store.GitHubConfig{User: "alice"}, Watch: store.WatchConfig{AutoPost: true}},
		hasCfg:   true,
	})

	if got := m.TrayState(); got != StateIdle {
		t.Fatalf("TrayState = %v, want StateIdle (per-PR failures/drafts/access must not alert)", got)
	}
	if tip := m.Tooltip(); !strings.Contains(tip, fmt.Sprintf(m.Text("tipCounts"), 0, 0)) {
		t.Fatalf("Tooltip = %q, want quiet running/queued count", tip)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	for _, want := range []string{m.Text("navWorkbench"), m.Text("navRuns"), m.Text("navRepos"), m.Text("subModel"), m.Text("navTelemetry"), m.Text("navConfig"), m.Text("ovRecentRuns"), "o/r#12"} {
		if !v.HasText(want) {
			t.Fatalf("overview missing %q: %q", want, v.Texts())
		}
	}
	for _, forbidden := range []string{m.Text("customLinkToggle"), m.Text("draftPreviewPublish"), m.Text("discardDraft"), m.Text("batchRetry")} {
		if v.HasText(forbidden) {
			t.Fatalf("overview must not render interrupting action %q: %q", forbidden, v.Texts())
		}
	}
}

func TestTrayStateOnlyErrorsOnDaemonRecoveryFailure(t *testing.T) {
	m := newOverviewFixture(t, &fakeClient{
		status: api.Status{
			Health: &api.DaemonHealth{Readiness: api.DaemonRecoveryFailed},
		},
	})
	if got := m.TrayState(); got != StateError {
		t.Fatalf("TrayState on DaemonRecoveryFailed = %v, want StateError", got)
	}
}

func TestRefreshEmitsZeroPerPRNotifications(t *testing.T) {
	now := time.Now()
	client := &fakeClient{
		status: api.Status{Health: &api.DaemonHealth{Readiness: api.DaemonReady}},
	}
	m := NewModel(client)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	failed := testAttempt("a-err", "o/r", 9, state.OutcomeFailed)
	failed.FinishedAt = now
	failed.Error = "boom"
	done := testAttempt("a-done", "o/r", 10, state.OutcomeSucceeded)
	done.FinishedAt = now
	done.DraftID = "r-10-abc-1"
	client.attempts = []engine.AttemptView{failed, done}
	client.drafts = []store.Draft{{ID: "r-10-abc-1", Owner: "o", Repo: "r", Number: 10, Status: store.DraftOpen}}
	events, err := m.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected zero per-PR notifications, got %#v", events)
	}
	if defaultNotificationsEnabledForOS("darwin") || defaultNotificationsEnabledForOS("linux") || defaultNotificationsEnabledForOS("windows") {
		t.Fatal("default desktop notifications must be disabled on all platforms")
	}
}

func TestRunsPageIsStrictlyReadOnly(t *testing.T) {
	now := time.Now()
	failed := testAttempt("a-fail", "o/r", 5, state.OutcomeFailed)
	failed.FinishedAt = now.Add(-time.Minute)
	failed.ErrorClass = policy.ErrClassGitHubTransient
	failed.Error = "HTTP 503"
	pr := testPRView("o/r", 5)
	pr.Title = "Transient failure"
	pr.Head = "abc"
	pr.Last = &failed
	pr.Reason = policy.ReasonFailed

	m := newOverviewFixture(t, &fakeClient{
		status:   api.Status{Health: &api.DaemonHealth{Readiness: api.DaemonReady}},
		attempts: []engine.AttemptView{failed},
		prs:      []engine.PRView{pr},
	})
	m.navigate(navRuns)
	m.openJob(failed)
	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	for _, forbidden := range []string{m.Text("customLinkToggle"), m.Text("batchRetry"), m.Text("jobRetryOriginal"), m.Text("jobRerunCurrent"), m.Text("draftPreviewPublish"), m.Text("discardDraft")} {
		if v.HasText(forbidden) {
			t.Fatalf("runs page rendered interactive/interrupting button %q: %q", forbidden, v.Texts())
		}
	}
}

func TestWatchMaxRetriesConfigFormRoundTrip(t *testing.T) {
	base := store.Config{Model: "p/m"}
	f := newConfigForm(base)
	if f.WatchMaxRetries != "" {
		t.Fatalf("default form WatchMaxRetries = %q, want empty", f.WatchMaxRetries)
	}
	f.WatchMaxRetries = "0"
	cfgZero, err := f.toConfig(base)
	if err != nil || cfgZero.Watch.MaxRetries == nil || *cfgZero.Watch.MaxRetries != 0 {
		t.Fatalf("toConfig(0) = %#v err=%v", cfgZero.Watch.MaxRetries, err)
	}
	f.WatchMaxRetries = "5"
	cfgFive, err := f.toConfig(base)
	if err != nil || cfgFive.Watch.MaxRetries == nil || *cfgFive.Watch.MaxRetries != 5 {
		t.Fatalf("toConfig(5) = %#v err=%v", cfgFive.Watch.MaxRetries, err)
	}
	fields, err := f.changedFields(base)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, field := range fields {
		if field == "watch.max_retries" {
			found = true
		}
	}
	if !found {
		t.Fatalf("changedFields missing watch.max_retries: %v", fields)
	}
}
