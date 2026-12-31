package tray

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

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

func pickStatus(t *testing.T, tt *ui.Tester, a *App, label string) {
	t.Helper()
	trigger, ok := tt.AccessByRole(ui.RoleMenuButton, a.T("queue.filter"))
	if !ok {
		t.Fatalf("missing status menu: %q", tt.Texts())
	}
	tt.ClickAt(trigger.Bounds.Center())
	tt.Frame()
	settleFrames(tt)
	item, ok := tt.AccessByRole(ui.RoleMenuItemCheckBox, label)
	if !ok || item.Offscreen {
		t.Fatalf("missing status %s: %q", label, tt.Texts())
	}
	tt.ClickAt(item.Bounds.Center())
	tt.Frame()
	settleFrames(tt)
}

func TestStatusReplacesShortcut(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	if rows := a.visiblePRs(); len(rows) != 2 {
		t.Fatalf("a routine rule skip should not require action: %d", len(rows))
	}
	a.prs.history.rows = []PRItem{{Kind: kindFailed, Key: "past/review#2", Historical: true}}
	for filter, label := range []string{"pr.attention", "pr.active", "pr.all"} {
		click(t, tt, a.T(label))
		if a.prs.filter != filter || a.prs.scope != "" {
			t.Fatalf("%s kept scope %q", label, a.prs.scope)
		}
		for _, scope := range queueScopes {
			count := 1
			if scope == queueWaiting {
				count = 2
			}
			name := scopeButton(a, scope)
			if _, duplicated := tt.AccessByRole(ui.RoleToggleButton, name); duplicated {
				t.Fatalf("duplicate status row: %s", name)
			}
			pickStatus(t, tt, a, name)
			rows := a.visiblePRs()
			if a.prs.scope != scope || len(rows) != count {
				t.Fatalf("%s/%s: scope=%q count=%d", label, scope, a.prs.scope, len(rows))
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
	pickStatus(t, tt, a, scopeButton(a, scope))
	if a.prs.scope != "" || a.prs.filter != prFilterAll {
		t.Fatal("choosing the active scope again did not clear it")
	}
	showScope(a, queueFailed)
	a.openPR("example/chat", 7)
	tt.Frame()
	if a.prs.scope != "" || a.prs.selected != "example/chat#7" {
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
	pickStatus(t, tt, a, a.T(string(queueRunning))+" 0")
	if a.prs.scope != "" {
		t.Fatal("an emptied scope trapped the list")
	}
}

func TestScopeCountsMatchActiveQuery(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	click(t, tt, a.T("pr.all"))
	a.prs.query = "acme/web-app"
	syncFrame(a, tt)
	want := []scopeCount{{queueRunning, 0}, {queueWaiting, 2}, {queueFailed, 1}, {queueDraft, 0}, {queueDone, 0}, {queueSkipped, 0}}
	got := a.scopeCounts()
	if !slices.Equal(got, want) {
		t.Fatalf("scope counts under query = %v, want %v", got, want)
	}
	pickStatus(t, tt, a, scopeButton(a, queueWaiting))
	if rows := a.visiblePRs(); a.prs.scope != queueWaiting || len(rows) != 2 {
		t.Fatalf("waiting scope under query: scope=%q rows=%d", a.prs.scope, len(rows))
	}
	pickStatus(t, tt, a, scopeButton(a, queueFailed))
	if rows := a.visiblePRs(); a.prs.scope != queueFailed || len(rows) != 1 || rows[0].Key != "acme/web-app#4616" {
		t.Fatalf("failed scope under query: scope=%q rows=%v", a.prs.scope, rows)
	}
	// An empty selection can still be cleared from the menu.
	a.prs.query = "example/core"
	syncFrame(a, tt)
	if rows := a.visiblePRs(); len(rows) != 0 {
		t.Fatalf("expected 0 visible rows under mismatched query+scope, got %d", len(rows))
	}
	pickStatus(t, tt, a, a.T(string(queueFailed))+" 0")
	if a.prs.scope != "" {
		t.Fatalf("active scope did not clear at count 0: %q", a.prs.scope)
	}
	if rows := a.visiblePRs(); len(rows) != 1 || rows[0].Key != "example/core#414" {
		t.Fatalf("clearing scope under query showed unexpected rows: %v", rows)
	}
	if scopes := a.scopeCounts(); len(scopes) != len(queueScopes) || scopes[0].count != 1 {
		t.Fatalf("menu lost states under search: %v", scopes)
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
	if summary.waiting != 1 || summary.attention != 0 || summary.state != StateBusy || inFilter(item, prFilterAttention) || !inFilter(item, prFilterActive) {
		t.Fatalf("tray misclassified blocked wait: %+v", summary)
	}
	item.View.Current.NextAt = time.Time{}
	if !inFilter(item, prFilterAttention) || summarize(s).attention != 1 {
		t.Fatal("indefinite budget hold hidden from inbox")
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
		{policy.ReasonTokenBudgetOwner, "skipped", "blocked", kindQueued, attnBlocked},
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

func waitBucketButton(a *App, b waitBucket) string {
	for _, c := range a.waitBucketCounts() {
		if c.bucket == b {
			return a.waitBucketLabel(c)
		}
	}
	return string(b)
}

func mixedWaitingPRs(now time.Time) []engine.PRView {
	makePR := func(num int, title, author, runState string, action policy.Action, reason policy.Reason, next time.Duration) engine.PRView {
		v := engine.PRView{
			Key:      mustKey("acme/web-app#" + string(rune('0'+num/10)) + string(rune('0'+num%10))),
			Title:    title,
			Author:   author,
			Head:     "abc12345",
			State:    "open",
			Tracked:  true,
			Eligible: true,
			Action:   action,
			Reason:   reason,
			Current:  &engine.RunStatus{State: runState, Reason: string(reason)},
		}
		if next > 0 {
			v.At = now.Add(next)
			v.Current.NextAt = v.At
		}
		return v
	}
	readyManual := makePR(12, "feat: support manual queue trigger", "alice", "candidate", policy.ActionRun, policy.ReasonManualRequest, 0)
	readyManual.Request = &state.Request{ID: "req-12", Via: "cli", RequestedAt: now.Add(-time.Minute)}
	verifyPending := makePR(16, "fix: refresh pull state before review", "frank", "verify", policy.ActionWait, policy.ReasonVerificationPending, 0)
	verifyPending.VerificationPending = true
	return []engine.PRView{
		makePR(11, "feat: schedule next ready pull request", "alice", "candidate", policy.ActionRun, policy.ReasonReady, 0),
		readyManual,
		makePR(13, "ci: run integration suite", "bob", "ci", policy.ActionWait, policy.ReasonChecksPending, 5*time.Minute),
		makePR(14, "ci: query check status", "carol", "ci", policy.ActionWait, policy.ReasonChecksUnknown, 2*time.Minute),
		makePR(15, "fix: broken unit tests in parser", "dave", "ci", policy.ActionWait, policy.ReasonChecksFailed, 15*time.Minute),
		verifyPending,
		makePR(17, "chore: resolve reviewer assignments", "grace", "verify", policy.ActionWait, policy.ReasonReviewersUnknown, 0),
		makePR(18, "docs: wait for push debounce", "heidi", "candidate", policy.ActionWait, policy.ReasonDebounce, 4*time.Minute),
		makePR(19, "fix: retry after transient timeout", "ivan", "retry", policy.ActionWait, policy.ReasonRetryBackoff, 8*time.Minute),
		makePR(20, "perf: wait for repo token budget", "judy", "candidate", policy.ActionWait, policy.ReasonTokenBudgetRepo, 30*time.Minute),
	}
}

func TestWaitBucketClassificationAndSumInvariant(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name     string
		view     engine.PRView
		want     waitBucket
		wantChip string
	}{
		{
			name: "ready",
			view: engine.PRView{Key: mustKey("o/r#1"), Action: policy.ActionRun, Reason: policy.ReasonReady,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonReady)}},
			want: waitReady, wantChip: "queue.wait.ready",
		},
		{
			name: "manual_request_ready",
			view: engine.PRView{Key: mustKey("o/r#2"), Action: policy.ActionRun, Reason: policy.ReasonManualRequest,
				Request: &state.Request{ID: "r1", Via: "cli"},
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonManualRequest)}},
			want: waitReady, wantChip: "queue.wait.ready",
		},
		{
			name: "retry_backoff_elapsed_ready",
			view: engine.PRView{Key: mustKey("o/r#3"), Action: policy.ActionRun, Reason: policy.ReasonReady,
				Current: &engine.RunStatus{State: "retry", Reason: string(policy.ReasonReady)}},
			want: waitReady, wantChip: "queue.wait.ready",
		},
		{
			name: "checks_pending",
			view: engine.PRView{Key: mustKey("o/r#4"), Action: policy.ActionWait, Reason: policy.ReasonChecksPending,
				Current: &engine.RunStatus{State: "ci", Reason: string(policy.ReasonChecksPending)}},
			want: waitCIPending, wantChip: "queue.wait.ci",
		},
		{
			name: "checks_unknown",
			view: engine.PRView{Key: mustKey("o/r#5"), Action: policy.ActionWait, Reason: policy.ReasonChecksUnknown,
				Current: &engine.RunStatus{State: "ci", Reason: string(policy.ReasonChecksUnknown)}},
			want: waitCIPending, wantChip: "queue.wait.ci",
		},
		{
			name: "checks_failed",
			view: engine.PRView{Key: mustKey("o/r#6"), Action: policy.ActionWait, Reason: policy.ReasonChecksFailed,
				Current: &engine.RunStatus{State: "ci", Reason: string(policy.ReasonChecksFailed)}},
			want: waitCIFailed, wantChip: "queue.wait.ciFailed",
		},
		{
			name: "verification_pending",
			view: engine.PRView{Key: mustKey("o/r#7"), Action: policy.ActionWait, Reason: policy.ReasonVerificationPending,
				VerificationPending: true, Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonVerificationPending)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "identity_unknown",
			view: engine.PRView{Key: mustKey("o/r#8"), Action: policy.ActionWait, Reason: policy.ReasonIdentityUnknown,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonIdentityUnknown)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "reviewers_unknown",
			view: engine.PRView{Key: mustKey("o/r#9"), Action: policy.ActionWait, Reason: policy.ReasonReviewersUnknown,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonReviewersUnknown)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "scan_unverified",
			view: engine.PRView{Key: mustKey("o/r#10"), Action: policy.ActionWait, Reason: policy.ReasonScanUnverified,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonScanUnverified)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "partial_discovery",
			view: engine.PRView{Key: mustKey("o/r#11"), Action: policy.ActionWait, Reason: policy.ReasonPartialDiscovery,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonPartialDiscovery)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "persistence_failed",
			view: engine.PRView{Key: mustKey("o/r#12"), Action: policy.ActionWait, Reason: policy.ReasonPersistenceFailed,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonPersistenceFailed)}},
			want: waitVerify, wantChip: "queue.wait.verify",
		},
		{
			name: "debounce",
			view: engine.PRView{Key: mustKey("o/r#13"), Action: policy.ActionWait, Reason: policy.ReasonDebounce,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonDebounce)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "retry_backoff",
			view: engine.PRView{Key: mustKey("o/r#14"), Action: policy.ActionWait, Reason: policy.ReasonRetryBackoff,
				Current: &engine.RunStatus{State: "retry", Reason: string(policy.ReasonRetryBackoff), NextAt: now.Add(time.Minute)}},
			want: waitRetry, wantChip: "queue.retry",
		},
		{
			name: "paused",
			view: engine.PRView{Key: mustKey("o/r#15"), Action: policy.ActionWait, Reason: policy.ReasonPaused,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonPaused)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "held",
			view: engine.PRView{Key: mustKey("o/r#16"), Action: policy.ActionWait, Reason: policy.ReasonHeld,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonHeld)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "breaker_open",
			view: engine.PRView{Key: mustKey("o/r#17"), Action: policy.ActionWait, Reason: policy.ReasonBreakerOpen,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonBreakerOpen)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "quota_hour",
			view: engine.PRView{Key: mustKey("o/r#18"), Action: policy.ActionWait, Reason: policy.ReasonQuotaHour,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonQuotaHour)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "quota_day",
			view: engine.PRView{Key: mustKey("o/r#19"), Action: policy.ActionWait, Reason: policy.ReasonQuotaDay,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonQuotaDay)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "token_budget_global",
			view: engine.PRView{Key: mustKey("o/r#20"), Action: policy.ActionWait, Reason: policy.ReasonTokenBudgetGlobal,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonTokenBudgetGlobal)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "token_budget_repo",
			view: engine.PRView{Key: mustKey("o/r#21"), Action: policy.ActionWait, Reason: policy.ReasonTokenBudgetRepo,
				Current: &engine.RunStatus{State: "candidate", Reason: string(policy.ReasonTokenBudgetRepo)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "access_blocked",
			view: engine.PRView{Key: mustKey("o/r#22"), Action: policy.ActionWait, Reason: policy.ReasonAccessBlocked,
				Current: &engine.RunStatus{State: "verify", Reason: string(policy.ReasonAccessBlocked)}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "github_read_rate_limit",
			view: engine.PRView{Key: mustKey("o/r#23"), Action: policy.ActionWait, Reason: "github_read_rate_limit",
				Current: &engine.RunStatus{State: "github", Reason: "github_read_rate_limit"}},
			want: waitOther, wantChip: "kind.queued",
		},
		{
			name: "future_unknown_wait_reason",
			view: engine.PRView{Key: mustKey("o/r#24"), Action: policy.ActionWait, Reason: "future_wait_reason",
				Current: &engine.RunStatus{State: "candidate", Reason: "future_wait_reason"}},
			want: waitOther, wantChip: "kind.queued",
		},
	}

	a := NewApp(sampleClient())
	a.lang = "zh"
	views := make([]engine.PRView, 0, len(cases)+2)
	for _, tc := range cases {
		views = append(views, tc.view)
		it := classifyPRs([]engine.PRView{tc.view}, nil)[0]
		if queueFor(it) != queueWaiting {
			t.Fatalf("%s: expected queueWaiting, got %q (kind=%q)", tc.name, queueFor(it), it.Kind)
		}
		if got := waitBucketFor(it); got != tc.want {
			t.Errorf("%s: waitBucketFor = %q, want %q", tc.name, got, tc.want)
		}
		if label, _ := a.itemStatusChip(it); label != a.T(tc.wantChip) {
			t.Errorf("%s: chip = %q, want %q", tc.name, label, a.T(tc.wantChip))
		}
	}

	// Non-waiting states must return empty bucket and must not affect the waiting sum.
	running := engine.PRView{Key: mustKey("o/r#90"), Current: &engine.RunStatus{State: "running"}}
	done := engine.PRView{Key: mustKey("o/r#91"), Reason: policy.ReasonAlreadyReviewed, Current: &engine.RunStatus{State: "done"}}
	views = append(views, running, done)
	items := classifyPRs(views, nil)
	for _, it := range items {
		if queueFor(it) != queueWaiting && waitBucketFor(it) != "" {
			t.Errorf("non-waiting %s returned bucket %q", it.Key, waitBucketFor(it))
		}
	}

	snap := &Snapshot{Online: true, Items: items}
	stats := snap.queueStats()
	sum := 0
	for _, b := range waitBuckets {
		sum += stats.waitingCounts[b]
	}
	if sum != stats.counts[queueWaiting] || sum != len(cases) {
		t.Fatalf("sum invariant violated: sum=%d waiting=%d cases=%d breakdown=%v",
			sum, stats.counts[queueWaiting], len(cases), stats.waitingCounts)
	}
	wantCounts := map[waitBucket]int{
		waitReady:     3,
		waitCIPending: 2,
		waitCIFailed:  1,
		waitVerify:    6,
		waitRetry:     1, waitOther: 11,
	}
	for b, want := range wantCounts {
		if got := stats.waitingCounts[b]; got != want {
			t.Errorf("bucket %s = %d, want %d", b, got, want)
		}
	}
}

func TestWaitBreakdownFilteringAndClearing(t *testing.T) {
	f := sampleClient()
	f.prs = append(f.prs[:1], mixedWaitingPRs(time.Now())...) // 1 running + 10 waiting
	f.drafts = nil
	a, tt := newWindow(t, f)

	// The active shortcut should not add another row of controls.
	click(t, tt, a.T("pr.active"))
	if a.prs.filter != prFilterActive || a.prs.scope != "" || a.prs.wait != "" {
		t.Fatalf("unexpected active state: filter=%d scope=%q wait=%q", a.prs.filter, a.prs.scope, a.prs.wait)
	}
	wantBuckets := []waitBucketCount{
		{waitReady, 2},
		{waitCIPending, 2},
		{waitCIFailed, 1},
		{waitVerify, 2},
		{waitRetry, 1}, {waitOther, 2},
	}
	gotBuckets := a.waitBucketCounts()
	if len(gotBuckets) != len(wantBuckets) {
		t.Fatalf("waitBucketCounts = %v, want %v", gotBuckets, wantBuckets)
	}
	for i := range wantBuckets {
		if gotBuckets[i] != wantBuckets[i] {
			t.Errorf("bucket[%d] = %v, want %v", i, gotBuckets[i], wantBuckets[i])
		}
	}
	if tt.HasText(a.T("queue.wait.heading")) {
		t.Fatalf("waiting breakdown leaked out of menu in %q", tt.Texts())
	}
	if !tt.HasText(a.Tf("queue.wait.sidebar", 10, 2)) {
		t.Fatalf("missing sidebar waiting summary in %q", tt.Texts())
	}

	// Choosing a waiting reason also synchronizes the selected PR.
	for _, want := range wantBuckets {
		pickStatus(t, tt, a, waitBucketButton(a, want.bucket))
		rows := a.visiblePRs()
		if a.prs.scope != queueWaiting || a.prs.wait != want.bucket || len(rows) != want.count {
			t.Fatalf("%s: scope=%q wait=%q rows=%d want=%d", want.bucket, a.prs.scope, a.prs.wait, len(rows), want.count)
		}
		for _, row := range rows {
			if waitBucketFor(row) != want.bucket {
				t.Fatalf("unexpected row %s in bucket %s", row.Key, want.bucket)
			}
		}
		if sel, ok := a.selectedPR(); !ok || waitBucketFor(sel) != want.bucket {
			t.Fatalf("selected PR mismatch for %s: %v %v", want.bucket, sel.Key, ok)
		}
	}

	// Clicking the active sub-bucket clears wait while keeping scope=queueWaiting.
	pickStatus(t, tt, a, waitBucketButton(a, waitOther))
	if a.prs.scope != queueWaiting || a.prs.wait != "" || len(a.visiblePRs()) != 10 {
		t.Fatalf("clearing active sub-bucket failed: scope=%q wait=%q rows=%d", a.prs.scope, a.prs.wait, len(a.visiblePRs()))
	}

	// Keep an empty waiting reason available for clearing after a search.
	pickStatus(t, tt, a, waitBucketButton(a, waitReady))
	a.prs.query = "parser"
	syncFrame(a, tt)
	if len(a.visiblePRs()) != 0 {
		t.Fatalf("expected 0 rows for mismatched query+waitBucket, got %d", len(a.visiblePRs()))
	}
	pickStatus(t, tt, a, a.T(string(waitReady))+" 0")
	if a.prs.wait != "" || len(a.visiblePRs()) != 1 || a.visiblePRs()[0].Key != "acme/web-app#15" {
		t.Fatalf("clearing emptied sub-bucket failed: wait=%q rows=%v", a.prs.wait, a.visiblePRs())
	}

	// Switching top-level filter clears both scope and wait.
	a.prs.query = ""
	syncFrame(a, tt)
	pickStatus(t, tt, a, waitBucketButton(a, waitCIFailed))
	click(t, tt, a.T("pr.all"))
	if a.prs.scope != "" || a.prs.wait != "" {
		t.Fatalf("filter change did not clear wait sub-bucket: scope=%q wait=%q", a.prs.scope, a.prs.wait)
	}
	// Waiting reasons are directly available from All as well.
	pickStatus(t, tt, a, waitBucketButton(a, waitReady))
	if a.prs.wait != waitReady || len(a.visiblePRs()) != 2 {
		t.Fatal("waiting reason hidden under All")
	}
	pickStatus(t, tt, a, scopeButton(a, queueWaiting))
	if a.prs.wait != "" || a.prs.scope != queueWaiting || len(a.visiblePRs()) != 10 {
		t.Fatal("waiting selection did not clear its reason")
	}

	// Tooltip includes waiting breakdown across all three languages.
	for _, lang := range []string{"zh", "en", "ja"} {
		a.mu.Lock()
		a.lang = lang
		a.mu.Unlock()
		tip := a.Tooltip()
		wantBreakdown := formatWaitingBreakdown(lang, a.summary.waitingCounts)
		if wantBreakdown == "" || !strings.Contains(tip, wantBreakdown) {
			t.Errorf("%s tooltip missing waiting breakdown %q: %q", lang, wantBreakdown, tip)
		}
	}
}

func TestTooltipUTF16BudgetPreservesAlerts(t *testing.T) {
	allBuckets := map[waitBucket]int{
		waitReady:     2,
		waitCIPending: 2,
		waitCIFailed:  1,
		waitVerify:    2,
		waitOther:     3,
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		t.Run(lang, func(t *testing.T) {
			base := traySummary{
				online:        true,
				running:       1,
				waiting:       10,
				attention:     2,
				waitingCounts: allBuckets,
			}
			cases := []struct {
				name       string
				sum        traySummary
				wantAlerts []string
				wantCounts string
				wantPaused bool
				wantFull   bool
			}{
				{
					name:       "normal with full breakdown",
					sum:        base,
					wantCounts: trf(lang, "tray.counts", 1, 10, 2),
					wantFull:   true,
				},
				{
					name: "degraded",
					sum: func() traySummary {
						s := base
						s.degraded = true
						return s
					}(),
					wantAlerts: []string{tr(lang, "service.degraded")},
					wantCounts: trf(lang, "tray.counts", 1, 10, 2),
				},
				{
					name: "recovery failed",
					sum: func() traySummary {
						s := base
						s.readiness = api.DaemonRecoveryFailed
						return s
					}(),
					wantAlerts: []string{tr(lang, "service.recoveryFailed")},
					wantCounts: trf(lang, "tray.counts", 1, 10, 2),
				},
				{
					name: "paused and degraded",
					sum: func() traySummary {
						s := base
						s.paused = true
						s.degraded = true
						return s
					}(),
					wantAlerts: []string{tr(lang, "service.degraded")},
					wantCounts: trf(lang, "tray.counts", 1, 10, 2),
					wantPaused: true,
				},
				{
					name: "paused recovery failed and degraded",
					sum: func() traySummary {
						s := base
						s.paused = true
						s.readiness = api.DaemonRecoveryFailed
						s.degraded = true
						return s
					}(),
					wantAlerts: []string{tr(lang, "service.recoveryFailed"), tr(lang, "service.degraded")},
					wantCounts: trf(lang, "tray.counts", 1, 10, 2),
				},
				{
					name: "paused unknown counts and both alerts",
					sum: traySummary{
						online:       true,
						paused:       true,
						queueUnknown: true,
						running:      12,
						readiness:    api.DaemonRecoveryFailed,
						degraded:     true,
					},
					wantAlerts: []string{tr(lang, "service.recoveryFailed"), tr(lang, "service.degraded")},
					wantCounts: trf(lang, "tray.unknownCounts", 12),
				},
				{
					name: "large counts paused and both alerts",
					sum: traySummary{
						online:        true,
						paused:        true,
						running:       12,
						waiting:       345,
						attention:     67,
						waitingCounts: map[waitBucket]int{waitReady: 12, waitCIPending: 34, waitCIFailed: 56, waitVerify: 78, waitOther: 165},
						readiness:     api.DaemonRecoveryFailed,
						degraded:      true,
					},
					wantAlerts: []string{tr(lang, "service.recoveryFailed"), tr(lang, "service.degraded")},
					wantCounts: trf(lang, "tray.counts", 12, 345, 67),
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					a := NewApp(sampleClient())
					a.mu.Lock()
					a.lang = lang
					a.summary = tc.sum
					a.mu.Unlock()
					tip := a.Tooltip()
					if n := len(utf16.Encode([]rune(tip))); n > maxTrayTooltipUTF16 {
						t.Fatalf("tooltip exceeds %d UTF-16 code units (%d): %q", maxTrayTooltipUTF16, n, tip)
					}
					if tc.wantCounts != "" && !strings.Contains(tip, tc.wantCounts) {
						t.Errorf("tooltip missing counts %q: %q", tc.wantCounts, tip)
					}
					if tc.wantPaused && !strings.Contains(tip, tr(lang, "service.paused")) {
						t.Errorf("tooltip missing paused status: %q", tip)
					}
					for _, alert := range tc.wantAlerts {
						if !strings.Contains(tip, alert) {
							t.Errorf("tooltip truncated or dropped alert %q: %q", alert, tip)
						}
					}
					if tc.wantFull {
						full := formatWaitingBreakdown(lang, tc.sum.waitingCounts)
						if !strings.Contains(tip, full) {
							t.Errorf("short tooltip missing full breakdown %q: %q", full, tip)
						}
					}
				})
			}
		})
	}

	// Specifically verify English degraded tooltip falls back to compact ready summary.
	a := NewApp(sampleClient())
	a.mu.Lock()
	a.lang = "en"
	a.summary = traySummary{
		online:        true,
		paused:        true,
		running:       1,
		waiting:       10,
		attention:     2,
		waitingCounts: allBuckets,
		degraded:      true,
	}
	a.mu.Unlock()
	tip := a.Tooltip()
	if n := len(utf16.Encode([]rune(tip))); n > maxTrayTooltipUTF16 {
		t.Fatalf("en paused+degraded tooltip exceeds limit (%d): %q", n, tip)
	}
	wantCompact := trf("en", "queue.wait.sidebar", 10, 2)
	if !strings.Contains(tip, wantCompact) {
		t.Errorf("en paused+degraded tooltip missing compact summary %q: %q", wantCompact, tip)
	}
	if !strings.Contains(tip, tr("en", "service.degraded")) {
		t.Errorf("en paused+degraded tooltip missing degraded alert: %q", tip)
	}
}

func TestPastedPRURLMatchesScopeAndWaitCounts(t *testing.T) {
	f := sampleClient()
	f.prs = append(f.prs[:1], mixedWaitingPRs(time.Now())...) // 1 running + 10 waiting
	f.drafts = nil
	a, tt := newWindow(t, f)

	rowKeys := func(items []PRItem) []string {
		keys := make([]string, len(items))
		for i, it := range items {
			keys[i] = it.Key
		}
		return keys
	}

	for _, view := range []struct {
		name   string
		filter int
		scope  queueScope
	}{
		{"active", prFilterActive, ""},
		{"active_waiting", prFilterActive, queueWaiting},
		{"all", prFilterAll, ""},
		{"all_waiting", prFilterAll, queueWaiting},
	} {
		t.Run(view.name, func(t *testing.T) {
			a.prs.filter, a.prs.scope, a.prs.wait = view.filter, view.scope, ""
			a.prs.query = "acme/web-app#11"
			syncFrame(a, tt)
			refRows := rowKeys(a.visiblePRs())
			refScopes := a.scopeCounts()
			refWaitMap := a.filteredWaitCounts()
			refWaitBuckets := a.waitBucketCounts()
			if len(refRows) != 1 || refRows[0] != "acme/web-app#11" {
				t.Fatalf("baseline query returned %v, want [acme/web-app#11]", refRows)
			}

			for _, pasted := range []string{
				"https://github.com/acme/web-app/pull/11",
				"  HTTPS://GITHUB.COM/ACME/WEB-APP/PULL/11  ",
			} {
				a.prs.query = pasted
				syncFrame(a, tt)
				if got := rowKeys(a.visiblePRs()); !slices.Equal(got, refRows) {
					t.Errorf("%q visiblePRs = %v, want %v", pasted, got, refRows)
				}
				if got := a.scopeCounts(); !slices.Equal(got, refScopes) {
					t.Errorf("%q scopeCounts = %v, want %v", pasted, got, refScopes)
				}
				if got := a.filteredWaitCounts(); !maps.Equal(got, refWaitMap) {
					t.Errorf("%q filteredWaitCounts = %v, want %v", pasted, got, refWaitMap)
				}
				if got := a.waitBucketCounts(); !slices.Equal(got, refWaitBuckets) {
					t.Errorf("%q waitBucketCounts = %v, want %v", pasted, got, refWaitBuckets)
				}
			}

			// Non-matching PR URL produces empty results across all helpers.
			a.prs.query = "https://github.com/acme/web-app/pull/999"
			syncFrame(a, tt)
			if got := a.visiblePRs(); len(got) != 0 {
				t.Errorf("non-matching URL visiblePRs = %v, want empty", rowKeys(got))
			}
			for b, n := range a.filteredWaitCounts() {
				if n != 0 {
					t.Errorf("non-matching URL filteredWaitCounts[%s] = %d, want 0", b, n)
				}
			}
		})
	}
}

func TestStatusMenuHidesStaleCountAndClosesOnUpdate(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.prs.scope = queueWaiting
	a.prs.filterChosen = true
	tt := openTester(t, a.View, 1168, 720, ui.TesterOptions{})
	// When snapshot is current, trigger includes count.
	wantWithCount := a.scopeLabel(scopeCount{queueWaiting, len(a.visiblePRs())})
	if !tt.HasText(wantWithCount) {
		t.Fatalf("expected trigger with count %q, got %v", wantWithCount, tt.Texts())
	}
	// Open status menu and simulate a poll that invalidates snapshot freshness.
	click(t, tt, a.T("queue.filter"))
	if !tt.HasText(a.T("queue.wait.heading")) {
		t.Fatalf("expected status menu popup to open: %v", tt.Texts())
	}
	a.snap.Online = false
	syncFrame(a, tt)
	if tt.HasText(a.T("queue.wait.heading")) {
		t.Fatalf("status menu stayed open after snapshot changed: %v", tt.Texts())
	}
	// Trigger must omit count when workbench snapshot is not current.
	if tt.HasText(wantWithCount) || !tt.HasText(a.T(string(queueWaiting))) {
		t.Fatalf("stale trigger still showed count %q: %v", wantWithCount, tt.Texts())
	}
}
