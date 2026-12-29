package tray

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// showScope opens one state of the unfiltered list.
func showScope(a *App, scope queueScope) {
	a.navigate(PagePRs)
	a.prs.filter, a.prs.scope = prFilterAll, ""
	a.toggleScope(scope)
}

func scopeButton(a *App, scope queueScope) string {
	for _, c := range a.scopeCounts() {
		if c.scope == scope {
			return a.scopeLabel(c)
		}
	}
	return string(scope)
}

func TestScopesNarrowTheChosenView(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	if rows := a.visiblePRs(); len(rows) != 2 {
		t.Fatalf("a routine rule skip should not require action: %d", len(rows))
	}
	a.prs.history.rows = []PRItem{{Kind: kindFailed, Key: "past/review#2", Historical: true}}
	for _, view := range []struct {
		label  string
		filter int
		scopes map[queueScope]int
	}{
		{"pr.attention", prFilterAttention, map[queueScope]int{queueFailed: 1, queueDraft: 1}},
		{"pr.active", prFilterActive, map[queueScope]int{queueRunning: 1, queueWaiting: 2}},
		{"pr.all", prFilterAll, map[queueScope]int{queueWaiting: 2, queueRunning: 1, queueFailed: 1, queueDraft: 1, queueDone: 1, queueSkipped: 1}},
	} {
		click(t, tt, a.T(view.label))
		if a.prs.filter != view.filter || a.prs.scope != "" {
			t.Fatalf("%s kept scope %q", view.label, a.prs.scope)
		}
		if got := a.scopeCounts(); len(got) != len(view.scopes) {
			t.Fatalf("%s offers %v", view.label, got)
		}
		for scope, count := range view.scopes {
			click(t, tt, scopeButton(a, scope))
			rows := a.visiblePRs()
			if a.prs.scope != scope || a.prs.filter != view.filter || len(rows) != count {
				t.Fatalf("%s/%s: scope=%q count=%d", view.label, scope, a.prs.scope, len(rows))
			}
			for _, row := range rows {
				if row.Historical || queueFor(row) != scope {
					t.Fatalf("unexpected %s in %q", row.Key, scope)
				}
			}
			if row, ok := a.selectedPR(); !ok || queueFor(row) != scope {
				t.Fatalf("detail and visible list differ: %s", row.Key)
			}
		}
	}
	scope := a.prs.scope
	click(t, tt, scopeButton(a, scope))
	if a.prs.scope != "" || a.prs.filter != prFilterAll {
		t.Fatal("choosing the active scope again did not clear it")
	}
	showScope(a, queueFailed)
	a.openPR("klarkxy/dorothy", 7)
	tt.Frame()
	if a.prs.scope != "" || a.prs.selected != "klarkxy/dorothy#7" {
		t.Fatalf("notification stuck under queue scope: %s", a.prs.selected)
	}
	showScope(a, queueWaiting)
	a.OpenInbox()
	tt.Frame()
	if a.prs.scope != "" || len(a.visiblePRs()) != 2 {
		t.Fatal("tray inbox did not exit the waiting queue")
	}
}

func TestEmptiedScopeCanBeCleared(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showScope(a, queueRunning)
	s := *a.snap
	s.Items = nil
	a.snap = &s
	syncFrame(a, tt)
	click(t, tt, a.T(string(queueRunning))+" 0")
	if a.prs.scope != "" {
		t.Fatal("an emptied scope trapped the list")
	}
}

func TestScopeCountsMatchActiveQuery(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	click(t, tt, a.T("pr.all"))
	a.prs.query = "fei-craft/ds-bot"
	syncFrame(a, tt)
	want := []scopeCount{{queueWaiting, 2}, {queueFailed, 1}}
	got := a.scopeCounts()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("scope counts under query = %v, want %v", got, want)
	}
	click(t, tt, scopeButton(a, queueWaiting))
	if rows := a.visiblePRs(); a.prs.scope != queueWaiting || len(rows) != 2 {
		t.Fatalf("waiting scope under query: scope=%q rows=%d", a.prs.scope, len(rows))
	}
	click(t, tt, scopeButton(a, queueFailed))
	if rows := a.visiblePRs(); a.prs.scope != queueFailed || len(rows) != 1 || rows[0].Key != "fei-craft/ds-bot#4616" {
		t.Fatalf("failed scope under query: scope=%q rows=%v", a.prs.scope, rows)
	}
	// When the query excludes every item in the active scope, the chip stays
	// visible at count 0 so the user can clear it.
	a.prs.query = "klarkxy/margo"
	syncFrame(a, tt)
	if rows := a.visiblePRs(); len(rows) != 0 {
		t.Fatalf("expected 0 visible rows under mismatched query+scope, got %d", len(rows))
	}
	click(t, tt, a.T(string(queueFailed))+" 0")
	if a.prs.scope != "" {
		t.Fatalf("active scope did not clear at count 0: %q", a.prs.scope)
	}
	if rows := a.visiblePRs(); len(rows) != 1 || rows[0].Key != "klarkxy/margo#414" {
		t.Fatalf("clearing scope under query showed unexpected rows: %v", rows)
	}
	if scopes := a.scopeCounts(); len(scopes) != 0 {
		t.Fatalf("single matching state should hide scope bar when unscoped, got %v", scopes)
	}
}

func TestQueueMatchesTrayAndExplainsBudget(t *testing.T) {
	f := sampleClient()
	v := f.prs[6]
	next := time.Now().Add(42 * time.Minute)
	v.At, v.Action, v.Reason = next, policy.ActionWait, policy.ReasonTokenBudgetRepo
	v.Current = &engine.RunStatus{State: "candidate", Reason: string(v.Reason), NextAt: next}
	item := classifyPRs([]engine.PRView{v}, nil)[0]
	a := NewApp(f)
	a.lang = "zh"
	if queueFor(item) != queueWaiting || item.Attention != attnBlocked || !strings.Contains(a.reason(item), fmtClock(next)) {
		t.Fatalf("budget wait missing: kind=%q, %q", item.Kind, a.reason(item))
	}
	f.status.Running = 0
	s := &Snapshot{Online: true, Status: f.status, Items: []PRItem{item}}
	summary := summarize(s)
	if summary.waiting != 1 || summary.attention != 1 || summary.state == StateIdle {
		t.Fatalf("tray misclassified blocked wait: %+v", summary)
	}
	s.Items[0].Attention = attnNone
	if got := summarize(s); got.state != StateBusy || got.waiting != 1 || got.attention != 0 {
		t.Fatalf("queue with available work reported idle: %+v", got)
	}
	s.Status.Paused, s.Status.Ready = true, 0
	s.Items[0].Reason = string(policy.ReasonPaused)
	if got := summarize(s); got.state != StateIdle || got.waiting != 1 {
		t.Fatalf("paused discovery alone looks busy: %+v", got)
	}
	s.Status.Running = 1
	if got := summarize(s); got.state != StateBusy {
		t.Fatalf("paused discovery hid a running job: %+v", got)
	}
}

func TestReviewFailureDiagnosticsForOldServiceRecords(t *testing.T) {
	for _, tc := range []struct {
		class policy.ErrorClass
		err   string
		want  string
	}{
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: usage_limit_reached", "provider_quota"},
		{policy.ErrClassProviderTransient, "stream error: the whole output spent on reasoning", "reasoning_limit"},
		{policy.ErrClassInternal, "final reply unusable after 2 retries: final reply was cut off at the output length limit", "output_limit"},
		{policy.ErrClassInternal, "agent reached turn limit without a final reply", "turn_limit"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: too many requests", "provider_transient"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 503: insufficient_quota", "provider_transient"},
		{policy.ErrClassProviderRejected, "model API returned HTTP 400: insufficient_quota", "provider_rejected"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 503: upstream HTTP 429: usage_limit_reached", "provider_transient"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 503: upstream model API returned HTTP 429: insufficient_quota", "provider_transient"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: usage_limit_reached: quota exceeded...", "provider_transient"},
		{policy.ErrClassProviderQuota, "redacted", "provider_quota"},
		{policy.ErrClassProviderTransient, "failed: model API returned HTTP 429: insufficient_quota", "provider_quota"},
		{policy.ErrClassProviderRejected, "model API returned HTTP 402: credits_exhausted", "provider_quota"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: rate_limit_error/insufficient_quota: account...", "provider_quota"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: You exceeded your current quota...", "provider_transient"},
		{policy.ErrClassProviderTransient, "details unavailable: insufficient_quota", "provider_transient"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: usage_limit_reached: requests per minute, retry in 10s", "provider_transient"},
		{policy.ErrClassProviderTransient, "model API returned HTTP 429: exceeded your current quota, tokens per minute", "provider_transient"},
	} {
		at := &engine.AttemptView{ErrorClass: tc.class, Error: tc.err}
		for _, lang := range []string{"zh", "en", "ja"} {
			a := NewApp(sampleClient())
			a.lang = lang
			if got := a.failureText(at); got != a.T("failure."+tc.want) || got == tc.err {
				t.Errorf("%s %q: %q", lang, tc.err, got)
			}
			if tc.want != "turn_limit" && !modelFailure(at) {
				t.Fatalf("missing link to model settings: %q", tc.want)
			}
		}
	}
}

func TestQueueJoinedLegacyQuota(t *testing.T) {
	for _, tc := range []struct {
		first, second llm.HTTPError
		want          string
	}{
		{llm.HTTPError{StatusCode: 500, Body: "internal server error"}, llm.HTTPError{StatusCode: 429, Body: "insufficient_quota"}, "provider_quota"},
		{llm.HTTPError{StatusCode: 400}, llm.HTTPError{StatusCode: 402, Body: "credits_exhausted"}, "provider_quota"},
		{llm.HTTPError{StatusCode: 429, Body: "requests per minute"}, llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached"}, "provider_quota"},
		{llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached"}, llm.HTTPError{StatusCode: 429, Body: "requests per minute"}, "provider_quota"},
		{llm.HTTPError{StatusCode: 429, Body: "too many requests"}, llm.HTTPError{StatusCode: 503, Body: "insufficient_quota"}, "provider_transient"},
		{llm.HTTPError{StatusCode: 503, Body: "upstream HTTP 429: insufficient_quota"}, llm.HTTPError{StatusCode: 429, Body: "usage_limit_reached: tokens per minute"}, "provider_transient"},
	} {
		for _, prefix := range []string{"every reviewer failed: ", "incomplete review (d1, d2): "} {
			message := llm.SanitizeErrorText(prefix + errors.Join(&tc.first, &tc.second).Error())
			at := &engine.AttemptView{ErrorClass: policy.ErrClassProviderTransient, Error: message}
			if got := failureKey(at); got != tc.want {
				t.Errorf("%q: got %s, want %s", message, got, tc.want)
			}
		}
	}
}

func TestQueueTruncatedRateLimitKeepsServiceClass(t *testing.T) {
	// The service classified the full response before redaction removed
	// the per-minute qualifier from the saved diagnostic.
	for _, code := range []string{"rate_limit_error", "usage_limit_reached", "rate_limit_error/usage_limit_reached"} {
		body := code + ": You exceeded your current quota. " + strings.Repeat("x", 310) + " Requests per minute. Retry in 12s."
		httpErr := &llm.HTTPError{StatusCode: 429, Body: body}
		at := &engine.AttemptView{ErrorClass: policy.ClassifyError(httpErr), Error: llm.SanitizeErrorText(httpErr.Error())}
		if at.ErrorClass != policy.ErrClassProviderTransient || strings.Contains(at.Error, "per minute") || !strings.HasSuffix(at.Error, "...") {
			t.Fatalf("invalid shortened diagnostic: %s %q", at.ErrorClass, at.Error)
		}
		if got := failureKey(at); got != string(at.ErrorClass) {
			t.Errorf("truncated %s reported as %q", code, got)
		}
	}
}

func TestQueueHealthShowsFailedScanAndRecovery(t *testing.T) {
	f := sampleClient()
	last := time.Now().Add(-time.Hour)
	f.status.Health = &api.DaemonHealth{LastSuccessfulPollAt: &last, PollSummary: &api.PollSummary{FailureKind: "identity"}}
	f.status.Alerts = api.ServiceAlerts(f.status, time.Now())
	a, tt := newWindow(t, f)
	if !tt.HasText(a.T("alert.poll_identity")) || !tt.HasText(fmtClock(last)) || !summarize(a.snap).degraded {
		t.Fatalf("failed scan not visible: %q", tt.Texts())
	}
	f.status.Health = &api.DaemonHealth{}
	f.status.Alerts = nil
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText(a.T("alert.poll_identity")) || summarize(a.snap).degraded {
		t.Fatal("stale failure after recovery")
	}
}

// Fail the workbench independently of Status, as can happen on a partial poll.
type queueRefreshClient struct {
	*fakeClient
	failPulls, failDrafts, mismatch bool
}

func (f *queueRefreshClient) Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error) {
	if f.failPulls {
		return nil, "", context.DeadlineExceeded
	}
	rows, version, err := f.fakeClient.Workbench(ctx)
	if f.mismatch {
		version = "older"
	}
	return rows, version, err
}

func (f *queueRefreshClient) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	if f.failDrafts {
		return nil, context.DeadlineExceeded
	}
	return f.fakeClient.Drafts(ctx)
}

func TestQueueFirstPartialRefreshKeepsReadableRows(t *testing.T) {
	for _, mode := range []string{"draft-timeout", "inventory-mismatch", "explicit-filter", "completed"} {
		t.Run(mode, func(t *testing.T) {
			f := &queueRefreshClient{fakeClient: sampleClient(), failDrafts: true}
			failure := f.prs[1]
			row, want := f.prs[6], prFilterActive
			if mode == "completed" {
				row, want = f.prs[4], prFilterAll
			}
			if mode == "inventory-mismatch" {
				f.failDrafts, f.mismatch = false, true
			}
			f.prs, f.drafts = []engine.PRView{row}, nil
			a := NewApp(f)
			a.SetWindowVisible(true)
			tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
			refresh := func() {
				t.Helper()
				if events, err := a.Refresh(t.Context()); err != nil || len(events) != 0 {
					t.Fatalf("unexpected refresh or notification: %v %v", err, events)
				}
				tt.Frame()
			}
			refresh()
			if !tt.HasText(a.T("pr.stale")) || tt.HasText(a.T("pr.noMatches")) || !tt.HasText(row.Title) ||
				a.prs.filter != want || a.prs.filterChosen || a.canAct() || a.notify.seeded {
				t.Fatalf("partial poll hid rows or enabled actions: filter=%d chosen=%v texts=%q", a.prs.filter, a.prs.filterChosen, tt.Texts())
			}
			if mode == "explicit-filter" {
				click(t, tt, a.T("pr.all"))
			}
			f.failDrafts, f.mismatch = false, false
			f.prs = append(f.prs, failure)
			refresh()
			want = prFilterAttention
			if mode == "explicit-filter" {
				want = prFilterAll
			}
			if a.prs.filter != want || !a.prs.filterChosen || !a.canAct() || !a.notify.seeded || tt.HasText(a.T("pr.stale")) {
				t.Fatalf("wrong recovered filter or freshness: filter=%d chosen=%v", a.prs.filter, a.prs.filterChosen)
			}
		})
	}
}

func TestQueueUnknownAttentionMenuAndBadge(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			f := &queueRefreshClient{fakeClient: sampleClient()}
			f.status.Language = lang
			a := NewApp(f)
			tt := openTester(t, a.navigation, 200, 820, ui.TesterOptions{})
			check := func(known bool, attention int) {
				t.Helper()
				if _, err := a.Refresh(t.Context()); err != nil && !f.offline {
					t.Fatal(err)
				}
				syncFrame(a, tt)
				_, inbox := a.MenuStatus()
				if !known {
					if inbox != a.T("tray.inboxUnknown") || strings.Count(strings.Join(tt.Texts(), ""), "—") != 1 {
						t.Errorf("unknown attention displayed as zero: menu=%q badges=%q", inbox, tt.Texts())
					}
				} else if inbox != a.Tf("tray.inbox", attention) || tt.HasText("—") {
					t.Errorf("failed to restore current counts: menu=%q badges=%q", inbox, tt.Texts())
				}
			}
			check(true, 2)
			f.failDrafts = true
			check(false, 0)
			f.failDrafts, f.failPulls = false, true
			check(false, 0)
			f.failPulls, f.mismatch = false, true
			check(false, 0)
			f.mismatch, f.offline = false, true
			check(false, 0)
			f.offline, f.drafts, f.prs = false, nil, nil
			check(true, 0)
		})
	}
}

func TestQueueRefreshRequiresCurrentWorkbench(t *testing.T) {
	f := &queueRefreshClient{fakeClient: sampleClient()}
	f.status.Running, f.drafts = 0, nil
	wait, failure := f.prs[3], f.prs[1]
	f.prs = []engine.PRView{wait}
	a := NewApp(f)
	a.SetWindowVisible(true)
	refresh := func(want State, current bool) []Event {
		t.Helper()
		events, err := a.Refresh(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		a.drain()
		if got := a.TrayState(); got != want || a.canAct() != current {
			t.Errorf("state=%v actions=%v, want %v/%v: %s", got, a.canAct(), want, current, a.Tooltip())
		}
		if current {
			if !strings.Contains(a.Tooltip(), a.Tf("tray.counts", f.status.Running, 1, 0)) {
				t.Errorf("missing fresh counts: %s", a.Tooltip())
			}
		} else if !strings.Contains(a.Tooltip(), a.Tf("tray.unknownCounts", f.status.Running)) || !a.summary.degraded {
			t.Errorf("stale workbench reported as current: %s", a.Tooltip())
		}
		return events
	}
	refresh(StateBusy, true)
	f.prs, f.failPulls = nil, true
	refresh(StateIdle, false)
	f.status.Ready = 1
	refresh(StateBusy, false)
	f.status.Ready, f.status.Running = 0, 1
	refresh(StateBusy, false)
	f.status.Running, f.failPulls, f.mismatch = 0, false, true
	f.prs = []engine.PRView{wait, failure}
	if events := refresh(StateIdle, false); len(events) != 0 {
		t.Errorf("announced mismatched generation: %v", events)
	}
	f.mismatch, f.failDrafts = false, true
	refresh(StateIdle, false)
	f.failDrafts, f.prs = false, []engine.PRView{wait}
	refresh(StateBusy, true)
}

func TestQueuePausedManualRetry(t *testing.T) {
	watch := engine.PRView{Key: mustKey("owner/repo#1"), Reason: policy.ReasonPaused, Action: policy.ActionWait, Current: &engine.RunStatus{State: "candidate"}}
	batch := watch
	batch.Key, batch.Request = mustKey("owner/repo#2"), &state.Request{Via: string(policy.TriggerBatchRetry)}
	s := &Snapshot{Online: true, Status: api.Status{Paused: true}, Items: classifyPRs([]engine.PRView{watch, batch}, nil)}
	if got := summarize(s); got.state != StateIdle || got.waiting != 2 {
		t.Fatalf("paused watch and batch: %+v", got)
	}
	manual := engine.PRView{Key: mustKey("owner/repo#3"), Reason: policy.ReasonRetryBackoff, Action: policy.ActionWait,
		Request: &state.Request{Via: "cli"}, Current: &engine.RunStatus{State: "retry", NextAt: time.Now().Add(time.Minute)}}
	s.Items = classifyPRs([]engine.PRView{watch, batch, manual}, nil)
	if got := summarize(s); got.state != StateBusy || got.waiting != 3 {
		t.Fatalf("manual retry hidden by paused watch: %+v", got)
	}
}

func TestQueueLegacyWorkbenchClassifications(t *testing.T) {
	for _, tc := range []struct {
		reason           policy.Reason
		state, attention string
		wantKind         prKind
		wantAttention    attnReason
	}{
		{policy.ReasonQuotaHour, "skipped", "blocked", kindQueued, attnBlocked},
		{policy.ReasonQuotaDay, "skipped", "blocked", kindQueued, attnBlocked},
		{policy.ReasonTokenBudgetRepo, "skipped", "blocked", kindQueued, attnBlocked},
		{policy.ReasonTokenBudgetGlobal, "skipped", "blocked", kindQueued, attnBlocked},
		{policy.ReasonRuleSkip, "skipped", "blocked", kindSkipped, attnNone},
		{"future_reason", "skipped", "blocked", kindSkipped, attnBlocked},
		{policy.ReasonAccessBlocked, "queued", "verify", kindQueued, attnBlocked},
		{policy.ReasonAccessBlocked, "skipped", "blocked", kindQueued, attnBlocked},
	} {
		v := engine.PRView{Key: mustKey("owner/repo#1"), Action: policy.ActionWait, Reason: tc.reason}
		if tc.attention == "verify" {
			v.Current = &engine.RunStatus{State: "verify"}
		}
		if tc.reason == policy.ReasonRuleSkip {
			v.Action = policy.ActionIdle
		}
		rows := []api.WorkbenchPull{{PRView: v, Review: api.ReviewState{State: tc.state, Attention: tc.attention, Reason: string(tc.reason)}}}
		got := inbox(rows, nil)[0]
		if got.Kind != tc.wantKind || got.Attention != tc.wantAttention {
			t.Errorf("legacy %s/%s: got %s/%s", tc.reason, tc.state, got.Kind, got.Attention)
		}
		drafts := []store.DraftSummary{{ID: "draft", Owner: "owner", Repo: "repo", Number: 1, HasPublishIntent: true}}
		if got := inbox(rows, drafts)[0]; got.Attention != attnReconcile {
			t.Errorf("%s hid pending publication", tc.reason)
		}
		rows[0].Publishing = true
		if got := inbox(rows, drafts)[0]; got.Kind != kindRunning {
			t.Errorf("%s hid publishing", tc.reason)
		}
	}
}

func TestScopeKeepsViewAcrossPolls(t *testing.T) {
	f := &queueRefreshClient{fakeClient: sampleClient(), failDrafts: true}
	a := newTestApp(sampleClient())
	a.client = f
	a.prs.filter, a.prs.filterChosen = prFilterActive, false
	a.toggleScope(queueRunning)
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	a.chooseDefaultFilter()
	if a.prs.scope != queueRunning || a.prs.filter != prFilterActive || !a.prs.filterChosen {
		t.Fatalf("scope=%q filter=%d chosen=%v", a.prs.scope, a.prs.filter, a.prs.filterChosen)
	}
	a.prs.filter = prFilterAll
	if a.prs.showHistory() {
		t.Fatal("a scoped list included history")
	}
}

func TestQueueLegacyScanAlertWithQuota(t *testing.T) {
	f := sampleClient()
	last := time.Now().Add(-time.Hour)
	f.status.Health = &api.DaemonHealth{PollSummary: &api.PollSummary{FailureKind: "identity"}, LastSuccessfulPollAt: &last}
	f.status.Alerts = []api.Alert{{Code: "dayQuota"}}
	a := newTestApp(f)
	a.drain()
	list := a.collectAlerts()
	if len(list) != 2 || !strings.Contains(list[0].text, a.T("alert.poll_identity")) || !strings.Contains(list[0].text, fmtClock(last)) || list[1].text != a.T("alert.dayQuota") {
		t.Fatalf("missing scan or quota: %+v", list)
	}
	list[0].run()
	if a.page != string(PageSettings) || a.settings.jump != "github" {
		t.Fatal("identity alert did not open account settings")
	}
	for _, code := range []string{"rate_limited", "scan_failed", "poll_failed", "poll_identity", "poll_timeout"} {
		a.snap.Status.Alerts = []api.Alert{{Code: code, Count: 1}, {Code: "dayQuota"}}
		if got := a.collectAlerts(); len(got) != 2 || got[1].text != a.T("alert.dayQuota") {
			t.Errorf("duplicate or reordered %s: %+v", code, got)
		}
	}
}

func TestQueueScanAlertOpensRepositoryList(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	for _, code := range []string{"poll_timeout", "poll_failed", "scan_failed"} {
		a.snap.Status.Alerts = []api.Alert{{Code: code, Count: 1}}
		a.setup.force = true
		a.repos.selected, a.repos.query = "old/repo", "old"
		a.collectAlerts()[0].run()
		want := repoFilterAll
		if code == "scan_failed" {
			want = repoFilterProblem
		}
		if a.setupNeeded() || a.page != string(PageRepos) || a.repos.filter != want || a.repos.selected != "" || a.repos.query != "" {
			t.Errorf("%s left scan details hidden", code)
		}
	}
}
