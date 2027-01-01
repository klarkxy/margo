package tray

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPRMoreActionsRecheckAvailability(t *testing.T) {
	a, tt := newWindow(t, sampleGuidedClient())
	click(t, tt, a.T("common.more"))
	check := func(key string, disabled bool) {
		t.Helper()
		for _, node := range tt.AccessAll() {
			if node.Name == a.T(key) && node.Disabled == disabled {
				return
			}
		}
		t.Fatalf("missing menu item %q with disabled=%v: %v", key, disabled, tt.Texts())
	}
	check("trial.effective", false)
	check("remove.action", false)
	a.cfg.remoteRev = "changed"
	syncFrame(a, tt)
	check("trial.effective", true)
	check("remove.action", false)
	a.busy["pr.action"] = true
	syncFrame(a, tt)
	check("remove.action", true)
	delete(a.busy, "pr.action")
	a.snap.Online = false
	syncFrame(a, tt)
	if !tt.HasText(a.T("remove.action")) {
		click(t, tt, a.T("common.more"))
	}
	check("remove.action", true)
}

func TestPRUsageTracksCurrentAttempt(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	syncFrame(a, tt)
	click(t, tt, a.T("pr.usage"))
	for _, n := range []int64{1234, 9876, 0} {
		for i := range a.snap.Items {
			if it := &a.snap.Items[i]; it.Key == sampleStreamPR {
				at := *it.View.Running
				at.Usage = &state.Usage{Output: int(n)}
				it.View.Running = &at
			}
		}
		syncFrame(a, tt)
		if n == 0 {
			for _, w := range a.snap.Live.Workers {
				n += int64(w.Usage.Total())
			}
		}
		if !tt.HasText(a.Tf("pr.liveTokens", fmtTokens(n))) {
			t.Fatalf("missing current usage %d: %v", n, tt.Texts())
		}
	}
}

func TestDraftOpensWithFindingsVisible(t *testing.T) {
	f := sampleClient()
	draft := f.full["draft-chat-7"]
	draft.Findings = append(draft.Findings,
		finding.Finding{ID: "i1", Kind: finding.KindBug, Path: "internal/stream/note.go", StartLine: 10, Severity: finding.SeverityInfo, Title: "info note stays folded"},
		finding.Finding{ID: "o1", Kind: finding.KindBug, Path: "internal/stream/other.go", StartLine: 15, Severity: finding.Severity("custom"), Title: "other note stays folded"},
	)
	f.full["draft-chat-7"] = draft

	a, tt := newWindow(t, f)
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
	group := a.T("severity.critical") + "   1"
	framesUntil(t, tt, func() bool { return tt.HasText(group) })
	settleFrames(tt)
	if !tt.HasText(a.T("pr.include")) {
		t.Fatalf("findings are still folded: %q", tt.Texts())
	}
	for _, sev := range []string{"critical", "error", "warning"} {
		if open := a.prs.detail.opened["severity-"+sev]; open == nil || !*open {
			t.Fatalf("severity %q should start open", sev)
		}
	}
	for _, sev := range []string{"info", "other"} {
		if open := a.prs.detail.opened["severity-"+sev]; open == nil || *open {
			t.Fatalf("severity %q should start folded", sev)
		}
	}
	if tt.HasText("info note stays folded") || tt.HasText("other note stays folded") {
		t.Fatalf("minor findings should start folded: %q", tt.Texts())
	}
	// The reader's own choice survives a refresh of the same draft.
	click(t, tt, group)
	settleFrames(tt)
	if open := *a.prs.detail.opened["severity-critical"]; open {
		t.Fatal("severity group did not fold")
	}
	syncFrame(a, tt)
	if *a.prs.detail.opened["severity-critical"] {
		t.Fatal("refresh reopened a folded group")
	}
	publish, ok := tt.Find(a.T("pr.publish"))
	link, okLink := tt.Find(a.T("common.openGH"))
	more, okMore := tt.Find(a.T("common.more"))
	if !ok || !okLink || !okMore || publish.X >= link.X || link.X >= more.X || tt.HasText(a.T("pr.discard")) {
		t.Fatalf("expected direct publish and GitHub actions before More: %q", tt.Texts())
	}
}

func TestModelFailurePutsRetryBeforeModels(t *testing.T) {
	f := sampleClient()
	for i := range f.prs {
		if f.prs[i].Key.String() == "acme/web-app#4616" && f.prs[i].Last != nil {
			f.prs[i].Last.ErrorClass = policy.ErrClassProviderTransient
			f.prs[i].Last.Error = "model API returned HTTP 429: rate_limited"
		}
	}
	a, tt := newWindow(t, f)
	a.openPR("acme/web-app", 4616)
	framesUntil(t, tt, func() bool { return tt.HasText(a.T("failure.models")) })
	settleFrames(tt)
	retry, okRetry := tt.Find(a.T("common.retry"))
	models, okModels := tt.Find(a.T("failure.models"))
	link, okLink := tt.Find(a.T("common.openGH"))
	if !okRetry || !okModels || !okLink || retry.X >= models.X || models.X >= link.X {
		t.Fatalf("unexpected model failure button order: retry=%+v models=%+v link=%+v", retry, models, link)
	}
}

func BenchmarkPRDetailBump(b *testing.B) {
	sevs := []finding.Severity{finding.SeverityCritical, finding.SeverityError, finding.SeverityWarning}
	for _, nFindings := range []int{0, 10, 30, 50} {
		b.Run(fmt.Sprintf("findings=%d", nFindings), func(b *testing.B) {
			f := sampleClient()
			draft := f.full["draft-chat-7"]
			draft.Findings = make([]finding.Finding, 0, nFindings)
			for i := range nFindings {
				draft.Findings = append(draft.Findings, finding.Finding{
					ID:        fmt.Sprintf("f-%d", i),
					Kind:      finding.KindBug,
					Path:      fmt.Sprintf("internal/pkg/file_%d.go", i),
					StartLine: 10 + i,
					Severity:  sevs[i%len(sevs)],
					Title:     fmt.Sprintf("Race condition in handler %d", i),
					Scenario:  fmt.Sprintf("When two goroutines invoke `Handle(%d)` concurrently, the shared map is mutated without synchronization.", i),
					Example:   fmt.Sprintf("```go\nstate[%d] = nextValue // concurrent map write\n```", i),
					Fix:       "Guard map reads and writes with `mu.Lock()` or use a copy-on-write snapshot.",
				})
			}
			f.full["draft-chat-7"] = draft
			now := time.Now()
			attempts := make([]engine.AttemptView, 0, 20)
			for i := range 20 {
				attempts = append(attempts, engine.AttemptView{
					ID:         fmt.Sprintf("att-%d", i),
					Head:       "abc1234",
					Model:      "gateway/model",
					Trigger:    policy.TriggerWatch,
					Outcome:    state.OutcomeSucceeded,
					StartedAt:  now.Add(-time.Duration(i+1) * time.Minute),
					FinishedAt: now.Add(-time.Duration(i+1)*time.Minute + 20*time.Second),
					Usage:      &state.Usage{UncachedInput: 1000, CacheRead: 4000, Output: 500},
				})
			}
			f.attempts["example/chat#7"] = attempts

			a := newTestApp(f)
			tt := openTester(b, a.View, 1180, 760, ui.TesterOptions{})
			a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
			for range 200 {
				a.SyncUI()
				tt.Frame()
				if a.prs.detail != nil && !a.prs.detail.fetching && !a.prs.detail.loading {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if a.prs.detail == nil || a.prs.detail.fetching || a.prs.detail.loading {
				b.Fatal("PR detail did not finish loading")
			}
			settleFrames(tt)

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				a.bump()
				tt.Frame()
			}
		})
	}
}

func TestPRDetailUnrelatedBumpsSkipConclusionAndTimeline(t *testing.T) {
	var mdCalls atomic.Int64

	f := sampleClient()
	draft := f.full["draft-chat-7"]
	draft.Findings = []finding.Finding{
		{
			ID:        "f-crit",
			Kind:      finding.KindBug,
			Path:      "internal/stream/chat.go",
			StartLine: 42,
			Severity:  finding.SeverityCritical,
			Title:     "Nil dereference on reconnect",
			Scenario:  "Calling `Send()` before reconnect finishes panics.",
			Example:   "```go\nconn.Send(msg)\n```",
			Fix:       "Check `conn != nil` before writing.",
		},
	}
	f.full["draft-chat-7"] = draft

	a, tt := newWindow(t, f)
	a.prs.onRenderMD = func(string) { mdCalls.Add(1) }
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})
	group := a.T("severity.critical") + "   1"
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && !a.prs.detail.fetching && !a.prs.detail.loading && tt.HasText(group)
	})
	settleFrames(tt)

	if mdCalls.Load() == 0 {
		t.Fatal("expected initial draft render to invoke renderMD")
	}
	d := a.prs.detail
	draftRev := d.draftRev
	timelineRev := d.timelineRev
	mdCalls.Store(0)

	// 1. Toggling a finding checkbox updates exclusions without rebuilding conclusion Markdown.
	click(t, tt, a.T("pr.include"))
	settleFrames(tt)
	if !d.dropped["f-crit"] || !a.prs.exclusions["draft-chat-7"]["f-crit"] {
		t.Fatalf("finding checkbox toggle did not persist exclusion: dropped=%v exclusions=%v", d.dropped, a.prs.exclusions)
	}
	if got := mdCalls.Load(); got != 0 {
		t.Fatalf("toggling finding checkbox re-invoked renderMD %d times", got)
	}
	if d.draftRev != draftRev || d.timelineRev != timelineRev {
		t.Fatalf("toggling finding checkbox advanced revisions: draftRev=%d->%d timelineRev=%d->%d",
			draftRev, d.draftRev, timelineRev, d.timelineRev)
	}

	// 2. Typing in the PR search bar does not re-render conclusion Markdown.
	if err := tt.Focus(a.T("pr.search")); err != nil {
		t.Fatalf("focus search input: %v", err)
	}
	tt.Type("chat")
	settleFrames(tt)
	if a.prs.query != "chat" {
		t.Fatalf("search query = %q, want %q", a.prs.query, "chat")
	}
	if got := mdCalls.Load(); got != 0 {
		t.Fatalf("typing in PR search bar re-invoked renderMD %d times", got)
	}

	// 3. Folding and reopening a severity group does not trigger a global bump or rebuild conclusion.
	click(t, tt, group)
	settleFrames(tt)
	if a.prs.detail != d {
		t.Fatal("folding severity group replaced prDetails instance")
	}
	if open, ok := a.prs.detail.opened["severity-critical"]; !ok || open == nil || *open {
		t.Fatalf("severity group did not fold: ok=%v open=%v", ok, open)
	}
	if got := mdCalls.Load(); got != 0 {
		t.Fatalf("folding severity group re-invoked renderMD %d times", got)
	}

	// 4. Unrelated SyncUI ticks (90 ms worker stream redraws, unchanged 3s polls) skip renderMD.
	for range 5 {
		syncFrame(a, tt)
	}
	if got := mdCalls.Load(); got != 0 {
		t.Fatalf("unrelated SyncUI ticks re-invoked renderMD %d times", got)
	}
	if a.prs.detail != d {
		t.Fatal("unrelated SyncUI ticks replaced prDetails instance")
	}
	if open, ok := a.prs.detail.opened["severity-critical"]; !ok || open == nil || *open {
		t.Fatalf("unrelated SyncUI ticks reopened folded severity group: ok=%v open=%v", ok, open)
	}
}

type detailTransitionClient struct {
	*fakeClient
	failDraft atomic.Bool
	older     []engine.AttemptView
}

func (c *detailTransitionClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	if c.failDraft.Load() {
		return store.Draft{}, "", errors.New("temporary draft read error")
	}
	return c.fakeClient.DraftPreview(ctx, id, drop)
}

func (c *detailTransitionClient) Timeline(ctx context.Context, key state.PRKey, before string) (api.Timeline, error) {
	if before == "cursor-older" {
		return api.BuildTimeline(nil, c.older, 40), nil
	}
	tl, err := c.fakeClient.Timeline(ctx, key, before)
	if err == nil && len(c.older) > 0 {
		tl.Before = "cursor-older"
	}
	return tl, err
}

func TestPRDetailStateTransitionsUpdateSections(t *testing.T) {
	var mdCalls atomic.Int64

	f := sampleClient()
	now := time.Now()
	tc := &detailTransitionClient{
		fakeClient: f,
		older: []engine.AttemptView{
			{
				ID:         "att-older-page",
				Head:       "old1234",
				Model:      "older-page-model",
				Trigger:    policy.TriggerWatch,
				Outcome:    state.OutcomeSucceeded,
				StartedAt:  now.Add(-2 * time.Hour),
				FinishedAt: now.Add(-2*time.Hour + 15*time.Second),
			},
		},
	}
	tc.failDraft.Store(true)

	a := newTestApp(f)
	a.drain()
	a.client = tc
	a.prs.onRenderMD = func(string) { mdCalls.Add(1) }
	tt := openTester(t, a.View, 1180, 1400, ui.TesterOptions{})
	a.OpenNotification(EventDraftReady{Repo: "example/chat", Number: 7})

	// 1. Failed draft load shows error banner; clicking retry loads draft and increments draftRev.
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && !a.prs.detail.fetching && a.prs.detail.draftErr != nil && tt.HasText(a.T("common.retry"))
	})
	settleFrames(tt)
	failedDraftRev := a.prs.detail.draftRev

	tc.failDraft.Store(false)
	click(t, tt, a.T("common.retry"))
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && !a.prs.detail.fetching && a.prs.detail.draftErr == nil && tt.HasText(a.T("pr.include"))
	})
	settleFrames(tt)
	if a.prs.detail.draftRev <= failedDraftRev {
		t.Fatalf("draftRev did not advance after retry: %d <= %d", a.prs.detail.draftRev, failedDraftRev)
	}

	// 2. Loading older timeline pages updates timeline without re-invoking conclusion renderMD.
	mdCalls.Store(0)
	prevTimelineRev := a.prs.detail.timelineRev
	click(t, tt, a.T("pr.timeline"))
	click(t, tt, a.T("pr.history"))
	framesUntil(t, tt, func() bool {
		return tt.HasText("older-page-model")
	})
	settleFrames(tt)
	if a.prs.detail.timelineRev <= prevTimelineRev {
		t.Fatalf("timelineRev did not advance after loading older page: %d <= %d", a.prs.detail.timelineRev, prevTimelineRev)
	}
	if got := mdCalls.Load(); got != 0 {
		t.Fatalf("loading older timeline page re-invoked conclusion renderMD %d times", got)
	}

	// 3. Updating draft publication/takeover state updates header and conclusion immediately.
	for i := range a.snap.Items {
		if a.snap.Items[i].Key == "example/chat#7" && a.snap.Items[i].Draft != nil {
			ds := *a.snap.Items[i].Draft
			ds.PublishStatus = engine.PublicationDeferred
			ds.CanTakeOver = true
			ds.TakeoverSupported = true
			a.snap.Items[i].Draft = &ds
		}
	}
	syncFrame(a, tt)
	if !tt.HasText(a.T("pr.takeover")) {
		t.Fatalf("expected takeover button after deferred publication update: %q", tt.Texts())
	}

	// 4. Switching PRs renders the newly selected PR immediately.
	a.openPR("acme/web-app", 4616)
	framesUntil(t, tt, func() bool {
		return a.prs.selected == "acme/web-app#4616" && tt.HasText("acme/web-app#4616")
	})
	settleFrames(tt)
}

func TestPRDetailKeySensitivity(t *testing.T) {
	a := newTestApp(sampleClient())
	cur := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return cur }
	d := &prDetails{key: "example/chat#7", opened: map[string]*bool{}}
	at := &engine.AttemptView{
		ID:        "att-live",
		Stage:     "thinking",
		Model:     "model-a",
		StartedAt: cur,
		StageAt:   cur,
	}
	st := prDetailState{
		ok: true,
		it: PRItem{
			Key:  "example/chat#7",
			Kind: kindRunning,
			View: engine.PRView{Running: at},
		},
		detail: d,
	}

	k0 := a.liveKey(st)
	at.Stage = "streaming"
	kStage := a.liveKey(st)
	if kStage == k0 {
		t.Fatal("liveKey did not change when at.Stage changed")
	}
	at.Model = "model-b"
	kModel := a.liveKey(st)
	if kModel == kStage {
		t.Fatal("liveKey did not change when at.Model changed")
	}

	a.snap.Online = true
	tOnline := a.timelineKey(st)
	a.snap.Online = false
	tOffline := a.timelineKey(st)
	if tOnline == tOffline {
		t.Fatal("timelineKey did not change when Online flipped")
	}

	// Recent worker rows with a fixed expanded liveRow refresh their digest only
	// when wall-clock advancement changes the formatted relative timestamp.
	a.snap.Online = true
	a.snap.LiveLoaded = true
	a.snap.LiveErr = nil
	a.snap.Live.Workers = []review.LiveWorker{{
		ID:        "w-recent",
		AttemptID: "att-recent",
		PR:        "example/chat#7",
		State:     review.WorkerDone,
		UpdatedAt: cur.Add(-30 * time.Second),
	}}
	recentSt := prDetailState{
		ok: true,
		it: PRItem{
			Key:  "example/chat#7",
			Kind: kindDone,
			View: engine.PRView{
				Last: &engine.AttemptView{
					ID:         "att-recent",
					FinishedAt: cur.Add(-10 * time.Second),
				},
			},
		},
		detail: d,
	}
	kCollapsed0 := a.liveKey(recentSt)
	d.liveRow = "worker-att-recent-w-recent"
	kExpanded0 := a.liveKey(recentSt)
	if !kExpanded0.recent {
		t.Fatalf("expected recent liveKey to be active: %+v", kExpanded0)
	}

	// Advancing within the same relative-time bucket (30s -> 40s, still "justNow")
	// must keep the digest stable.
	cur = cur.Add(10 * time.Second)
	kExpandedSameBucket := a.liveKey(recentSt)
	if kExpandedSameBucket != kExpanded0 {
		t.Fatalf("expected expanded recent liveKey to stay stable within same relTime bucket: before=%+v after=%+v",
			kExpanded0, kExpandedSameBucket)
	}

	// Advancing across the 1-minute boundary (40s -> 70s, "justNow" -> "1m") with
	// d.liveRow unchanged must invalidate the digest.
	cur = cur.Add(30 * time.Second)
	kExpandedNextBucket := a.liveKey(recentSt)
	if !kExpandedNextBucket.recent || kExpandedNextBucket.liveRow != kExpanded0.liveRow || kExpandedNextBucket.digest == kExpanded0.digest {
		t.Fatalf("expected expanded recent liveKey digest to change when relTime advances with fixed liveRow: before=%+v after=%+v",
			kExpanded0, kExpandedNextBucket)
	}

	// When collapsed (d.liveRow == ""), the same clock advancement must not churn the digest.
	d.liveRow = ""
	kCollapsedAfter := a.liveKey(recentSt)
	if kCollapsedAfter != kCollapsed0 {
		t.Fatalf("expected collapsed recent liveKey to stay stable when relTime advances: before=%+v after=%+v",
			kCollapsed0, kCollapsedAfter)
	}

	// Running worker rows with zero or future StartedAt must still refresh
	// relTime(UpdatedAt) when expanded and stay stable when collapsed.
	for _, tc := range []struct {
		name      string
		startedAt func(now time.Time) time.Time
	}{
		{name: "zero StartedAt", startedAt: func(time.Time) time.Time { return time.Time{} }},
		{name: "future StartedAt", startedAt: func(now time.Time) time.Time { return now.Add(5 * time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
			a.snap.Live.Workers = []review.LiveWorker{{
				ID:        "w-run",
				AttemptID: "att-run-clock",
				PR:        "example/chat#7",
				State:     review.WorkerThinking,
				UpdatedAt: cur.Add(-30 * time.Second),
			}}
			runSt := prDetailState{
				ok: true,
				it: PRItem{
					Key:  "example/chat#7",
					Kind: kindRunning,
					View: engine.PRView{
						Running: &engine.AttemptView{
							ID:        "att-run-clock",
							Stage:     "thinking",
							Model:     "model-a",
							StartedAt: tc.startedAt(cur),
						},
					},
				},
				detail: d,
			}
			d.liveRow = ""
			kRunCollapsed0 := a.liveKey(runSt)
			d.liveRow = "worker-att-run-clock-w-run"
			kRunExpanded0 := a.liveKey(runSt)
			if !kRunExpanded0.running {
				t.Fatalf("expected running liveKey to be active: %+v", kRunExpanded0)
			}

			// Same relTime bucket (30s -> 40s, still "justNow") stays stable.
			cur = cur.Add(10 * time.Second)
			if got := a.liveKey(runSt); got != kRunExpanded0 {
				t.Fatalf("expected expanded running liveKey to stay stable within same relTime bucket: before=%+v after=%+v",
					kRunExpanded0, got)
			}

			// Crossing the 1-minute boundary (40s -> 70s, "justNow" -> "1m") with
			// d.liveRow and worker data fixed must invalidate the digest.
			cur = cur.Add(30 * time.Second)
			kRunExpandedNext := a.liveKey(runSt)
			if !kRunExpandedNext.running || kRunExpandedNext.liveRow != kRunExpanded0.liveRow || kRunExpandedNext.digest == kRunExpanded0.digest {
				t.Fatalf("expected expanded running liveKey digest to change when relTime advances: before=%+v after=%+v",
					kRunExpanded0, kRunExpandedNext)
			}

			// Collapsed running worker row stays stable across the same clock shift.
			d.liveRow = ""
			if got := a.liveKey(runSt); got != kRunCollapsed0 {
				t.Fatalf("expected collapsed running liveKey to stay stable when relTime advances: before=%+v after=%+v",
					kRunCollapsed0, got)
			}
		})
	}

	// Timeline key must stay stable within the same local day and invalidate
	// when the clock crosses local midnight (since fmtClock switches format).
	cur = time.Date(2026, 12, 30, 23, 50, 0, 0, time.Local)
	d.timeline = api.Timeline{
		Events: []api.TimelineEvent{{
			At:   cur.Add(-5 * time.Minute),
			Kind: "request",
		}},
	}
	tBeforeMidnight := a.timelineKey(st)
	cur = time.Date(2026, 12, 30, 23, 59, 0, 0, time.Local)
	if got := a.timelineKey(st); got != tBeforeMidnight {
		t.Fatalf("expected timelineKey to stay stable within same local day: before=%+v after=%+v",
			tBeforeMidnight, got)
	}
	cur = time.Date(2026, 12, 31, 0, 1, 0, 0, time.Local)
	if got := a.timelineKey(st); got == tBeforeMidnight {
		t.Fatalf("expected timelineKey to change across local midnight: before=%+v after=%+v",
			tBeforeMidnight, got)
	}
}

func TestPRDetailClockUpdatesRunningWorkerAndTimelineMidnight(t *testing.T) {
	for _, tc := range []struct {
		name      string
		startedAt func(now time.Time) time.Time
	}{
		{name: "zero StartedAt", startedAt: func(time.Time) time.Time { return time.Time{} }},
		{name: "future StartedAt", startedAt: func(now time.Time) time.Time { return now.Add(5 * time.Minute) }},
	} {
		t.Run("running worker "+tc.name, func(t *testing.T) {
			cur := time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
			a, tt := newWindow(t, sampleClient())
			a.now = func() time.Time { return cur }
			showSampleDirections(a)

			s := a.snap
			for i := range s.Items {
				if s.Items[i].Key == sampleStreamPR && s.Items[i].View.Running != nil {
					s.Items[i].View.Running.StartedAt = tc.startedAt(cur)
					s.Items[i].View.Running.StageAt = time.Time{}
				}
			}
			s.Live.PRs[0].Directions = nil
			s.Live.Workers = []review.LiveWorker{{
				PR:        sampleStreamPR,
				AttemptID: "att-run",
				ID:        "w-clock",
				Name:      "w-clock",
				Kind:      "reviewer",
				Label:     "Clock Check Worker",
				State:     review.WorkerThinking,
				Model:     "example/review",
				Turn:      2,
				UpdatedAt: cur.Add(-30 * time.Second),
			}}
			a.snap = s
			syncFrame(a, tt)
			settleFrames(tt)

			click(t, tt, a.T("pr.directionDetails"))
			click(t, tt, "Clock Check Worker")
			settleFrames(tt)
			if a.prs.detail == nil || a.prs.detail.liveRow == "" {
				t.Fatalf("expected worker row to be expanded, detail=%+v", a.prs.detail)
			}
			fixedRow := a.prs.detail.liveRow
			if !tt.HasText(a.T("time.justNow")) {
				t.Fatalf("expected initial relTime %q in expanded worker row: %q", a.T("time.justNow"), tt.Texts())
			}

			// Advance only the injected clock with liveRow and worker data held fixed.
			cur = cur.Add(40 * time.Second)
			syncFrame(a, tt)
			settleFrames(tt)

			if a.prs.detail.liveRow != fixedRow {
				t.Fatalf("expected liveRow to remain %q, got %q", fixedRow, a.prs.detail.liveRow)
			}
			want := a.Tf("time.minutes", 1)
			if !tt.HasText(want) || tt.HasText(a.T("time.justNow")) {
				t.Fatalf("expected expanded running worker row to update to %q after clock advance: %q", want, tt.Texts())
			}
		})
	}

	t.Run("timeline across local midnight", func(t *testing.T) {
		eventAt := time.Date(2026, 12, 30, 23, 50, 0, 0, time.Local)
		cur := time.Date(2026, 12, 30, 23, 55, 0, 0, time.Local)
		f := sampleClient()
		f.attempts["example/chat#7"] = []engine.AttemptView{{
			ID:         "att-midnight",
			Head:       "abc12345",
			Model:      "example/review",
			Trigger:    policy.TriggerWatch,
			Outcome:    state.OutcomeSucceeded,
			StartedAt:  eventAt,
			FinishedAt: eventAt.Add(20 * time.Second),
		}}
		a, tt := newWindow(t, f)
		a.now = func() time.Time { return cur }
		a.openPR("example/chat", 7)

		sameDay := eventAt.Format("15:04") + " · " + a.stage(state.OutcomeSucceeded) + " · " + a.cacheHit(api.PRCacheDetail{})
		nextDay := eventAt.Format("01-02 15:04") + " · " + a.stage(state.OutcomeSucceeded) + " · " + a.cacheHit(api.PRCacheDetail{})
		syncFrame(a, tt)
		click(t, tt, a.T("pr.timeline"))
		framesUntil(t, tt, func() bool { return tt.HasText(sameDay) })
		settleFrames(tt)
		if tt.HasText(nextDay) {
			t.Fatalf("unexpected date prefix before local midnight: %q", tt.Texts())
		}

		// Still same local day: format stays HH:MM.
		cur = time.Date(2026, 12, 30, 23, 59, 0, 0, time.Local)
		syncFrame(a, tt)
		settleFrames(tt)
		if !slices.Contains(tt.Texts(), sameDay) || slices.Contains(tt.Texts(), nextDay) {
			t.Fatalf("expected timeline to keep same-day format %q before midnight: %q", sameDay, tt.Texts())
		}

		// Cross local midnight with timeline data held fixed: format switches to MM-DD HH:MM.
		cur = time.Date(2026, 12, 31, 0, 5, 0, 0, time.Local)
		syncFrame(a, tt)
		settleFrames(tt)
		if !slices.Contains(tt.Texts(), nextDay) || slices.Contains(tt.Texts(), sameDay) {
			t.Fatalf("expected timeline to update to cross-day format %q after local midnight: %q", nextDay, tt.Texts())
		}
	})
}

func detailSettled(a *App) bool {
	d := a.prs.detail
	if d == nil || d.loading || d.fetching {
		return false
	}
	for _, entry := range d.cache.entries {
		if entry != nil && entry.loading {
			return false
		}
	}
	a.mu.Lock()
	pending := len(a.pending) > 0 || a.redrawQueued
	a.mu.Unlock()
	return !pending
}

func TestLiveDirectionsExpandedGroupRebuildSkipsRedundantBump(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	framesUntil(t, tt, func() bool { return detailSettled(a) })
	showManyDirections(a)
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return detailSettled(a) })
	settleFrames(tt)

	click(t, tt, a.T("pr.directionDetails"))
	finished := a.Tf("stream.finished", 9)
	click(t, tt, finished)
	settleFrames(tt)

	// Force a live section rebuild while the finished group is already expanded.
	a.snap.Live.Workers[0].Turn++
	revBefore := a.ensureRev().Peek()
	a.bump()
	tt.Frame()
	if got := a.ensureRev().Peek(); got != revBefore+1 {
		t.Fatalf("rebuilding live section with expanded group triggered extra bump: rev %d -> %d (want %d)",
			revBefore, got, revBefore+1)
	}

	// Collapsing the group must still bump so hoisted selections stay reactive.
	revBeforeCollapse := a.ensureRev().Peek()
	click(t, tt, finished)
	settleFrames(tt)
	if got := a.ensureRev().Peek(); got <= revBeforeCollapse {
		t.Fatalf("collapsing live stream group did not trigger bump: rev %d -> %d", revBeforeCollapse, got)
	}
}
