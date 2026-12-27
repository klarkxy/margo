package tray

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
)

func TestCurrentQueueShortcuts(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(f)
	if rows := a.visiblePRs(); len(rows) != 2 {
		t.Fatalf("a routine rule skip should not require action: %d", len(rows))
	}
	a.prs.query = "no matches"
	a.prs.history.rows = []PRItem{{Kind: kindFailed, Key: "past/review#2", Historical: true}}
	for _, tc := range []struct {
		scope queueScope
		count int
	}{{queueWaiting, 2}, {queueRunning, 1}, {queueFailed, 1}, {queueDraft, 1}, {queueDone, 1}, {queueSkipped, 1}} {
		click(t, tt, a.T(string(tc.scope)))
		rows := a.visiblePRs()
		if a.prs.scope != tc.scope || len(rows) != tc.count || a.prs.query != "" {
			t.Fatalf("shortcut %q: scope=%q count=%d query=%q", tc.scope, a.prs.scope, len(rows), a.prs.query)
		}
		for _, row := range rows {
			if row.Historical || queueFor(row) != tc.scope {
				t.Fatalf("unexpected %s in %q", row.Key, tc.scope)
			}
		}
		if row, ok := a.selectedPR(); !ok || queueFor(row) != tc.scope {
			t.Fatalf("detail and visible list differ: %s", row.Key)
		}
	}
	click(t, tt, a.T("queue.back"))
	if a.prs.scope != "" || a.prs.filter != prFilterAttention {
		t.Fatal("lost previous inbox filter")
	}
	a.selectQueue(queueFailed)
	a.openPR("klarkxy/dorothy", 7)
	tt.Frame()
	if a.prs.scope != "" || a.prs.selected != "klarkxy/dorothy#7" {
		t.Fatalf("notification stuck under queue scope: %s", a.prs.selected)
	}
	a.selectQueue(queueWaiting)
	a.OpenInbox()
	tt.Frame()
	if a.prs.scope != "" || len(a.visiblePRs()) != 2 {
		t.Fatal("tray inbox did not exit the waiting queue")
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

func TestQueueHealthShowsFailedScanAndRecovery(t *testing.T) {
	f := sampleClient()
	last := time.Now().Add(-time.Hour)
	f.status.Health = &api.DaemonHealth{LastSuccessfulPollAt: &last, PollSummary: &api.PollSummary{FailureKind: "identity"}}
	f.status.Alerts = api.ServiceAlerts(f.status, time.Now())
	a, tt := newWindow(f)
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
