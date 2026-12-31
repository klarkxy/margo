package tray

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func TestCanceledFailureNotRetriedOrCounted(t *testing.T) {
	at := &engine.AttemptView{ID: "a", Outcome: state.OutcomeFailed, ErrorClass: policy.ErrClassCanceled}
	items := classifyPRs([]engine.PRView{{Key: mustKey("acme/app#7"), Last: at, Current: &engine.RunStatus{State: "failed", LastFailure: at, Latest: at}}}, nil)
	if len(items) != 1 || queueFor(items[0]) != queueSkipped || items[0].Attention != attnNone || len(failedIDs(items)) != 0 || historyTone(at) != toneNeutral || attemptCategory(at) != historyStopped {
		t.Fatal("canceled attempt shown as failure")
	}
	a := newTestApp(sampleClient())
	a.drain()
	at.PR = "acme/web-app#4616"
	p := &historyPage{}
	p.setAttempts([]engine.AttemptView{*at}, true, a.snap.reviewScope())
	if len(p.rows) != 1 || p.rows[0].Kind == kindFailed {
		t.Fatalf("invalid canceled history row: %+v", p.rows)
	}
	if label, tone := a.itemStatusChip(p.rows[0]); label != a.T("stage.canceled") || tone != toneNeutral {
		t.Fatal(label, tone)
	}
}

func TestRecoveryDetailAndProgress(t *testing.T) {
	a := newTestApp(sampleClient())
	a.drain()
	cur := &engine.RunStatus{State: "retry", Retry: 2, RetryLimit: 3, LastFailure: &engine.AttemptView{Head: "abc", Error: "connection closed"}}
	it := PRItem{Kind: kindQueued, View: engine.PRView{Head: "abc", Current: cur}}
	if text := a.retrySummary(it); !strings.Contains(text, a.Tf("retry.ordinal", 2, 3)) || !strings.Contains(text, "connection closed") {
		t.Fatal(text)
	}
	it.View.MatchedRuleName = "review-default"
	it.View.Reason = policy.ReasonRetryBackoff
	if status, more := a.rowStatus(it); status != a.T("queue.retry") || more != it.View.MatchedRuleName {
		t.Fatal(status, more)
	}
	it.View.Head = "new"
	if strings.Contains(a.retrySummary(it), "connection closed") {
		t.Fatal("stale failure leaked")
	}
	cur.State = "candidate"
	if a.retrySummary(it) != "" {
		t.Fatal("unexpected retry")
	}
	for _, bad := range []string{"directions 1/0", "directions -1/2", "directions 4/3", "plan", "directions 0/1 foo", "directions x/2"} {
		if _, ok := directionFraction(bad); ok {
			t.Fatal(bad)
		}
	}
	if v, ok := directionFraction("directions 3/4"); !ok || v != 0.75 {
		t.Fatal(v)
	}
}

func TestUsageRecoverySettingsShortcut(t *testing.T) {
	f := sampleClient()
	f.metrics.RetryJobs = 18
	f.metrics.RetrySucceeded = 15
	a, tt := newWindow(t, f)
	a.navigate(PageUsage)
	syncFrame(a, tt)
	settleFrames(tt)
	if !tt.HasText(a.Tf("usage.retries", 18, 15)) {
		t.Fatal(tt.Texts())
	}
	click(t, tt, a.T("retry.settings"))
	settleFrames(tt)
	if a.page != string(PageSettings) || !tt.HasText(a.T("set.retries")) {
		t.Fatalf("missing retry setting: %v", tt.Texts())
	}
}
