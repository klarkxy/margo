package tray

import (
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestQueuePRSortingPriorityAndNewestFirst(t *testing.T) {
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
	makePR := func(repo string, num int, runState string, finishedAt time.Time) engine.PRView {
		pr := testPRView(repo, num)
		pr.Title = fmt.Sprintf("%s#%d %s", repo, num, runState)
		var latest *engine.AttemptView
		if !finishedAt.IsZero() {
			outcome := state.OutcomeSucceeded
			switch runState {
			case "running":
				outcome = ""
			case "failed", "retry":
				outcome = state.OutcomeFailed
			}
			a := testAttempt(fmt.Sprintf("a-%s-%d", repo, num), repo, num, outcome)
			a.StartedAt = finishedAt.Add(-time.Minute)
			if outcome != "" {
				a.FinishedAt = finishedAt
			} else {
				a.StartedAt = finishedAt
				a.FinishedAt = time.Time{}
			}
			latest = &a
			if outcome == "" {
				pr.Running = &a
			} else {
				pr.Last = &a
			}
		}
		pr.Current = &engine.RunStatus{State: runState, Latest: latest}
		return pr
	}

	// Raw input starts with ancient completed PRs (like #888, #1189) before active/failed ones.
	prs := []engine.PRView{
		makePR("alpha/repo", 888, "done", base.Add(-72*time.Hour)),
		makePR("alpha/repo", 1189, "done", base.Add(-24*time.Hour)),
		makePR("beta/repo", 1976, "done", base.Add(-10*time.Minute)),
		makePR("alpha/repo", 50, "unknown", time.Time{}),
		makePR("beta/repo", 200, "candidate", time.Time{}),
		makePR("alpha/repo", 201, "ci", base.Add(-5*time.Minute)),
		makePR("alpha/repo", 150, "verify", base.Add(-2*time.Minute)),
		makePR("alpha/repo", 120, "github", base.Add(-20*time.Minute)),
		makePR("alpha/repo", 121, "retry", base.Add(-5*time.Minute)),
		makePR("alpha/repo", 300, "failed", base.Add(-40*time.Minute)),
		makePR("alpha/repo", 301, "publish", base.Add(-15*time.Minute)),
		makePR("alpha/repo", 302, "failed", base.Add(-3*time.Minute)),
		makePR("alpha/repo", 400, "running", base.Add(-2*time.Minute)),
		makePR("alpha/repo", 401, "running", base.Add(-1*time.Minute)),
	}

	gotAll := append([]engine.PRView(nil), prs...)
	sortQueuePRs(gotAll, queueFilterAll, nil, nil)
	wantAll := []int{
		401, 400, // running: newest first
		302, 301, 300, // failed / publish: newest first
		121, 120, // retry / github: newest first
		150, 201, 200, // verify / ci / candidate: newest first
		1976, 1189, 888, // done: newest first, never ancient #888 first
		50, // unknown
	}
	for i, num := range wantAll {
		if gotAll[i].Key.Number != num {
			t.Fatalf("queueFilterAll[%d] = #%d (%s), want #%d", i, gotAll[i].Key.Number, queueState(gotAll[i]), num)
		}
	}

	var running []engine.PRView
	for _, pr := range prs {
		if matchesQueueFilter(pr, queueFilterRunning) {
			running = append(running, pr)
		}
	}
	sortQueuePRs(running, queueFilterRunning, nil, nil)
	wantRunning := []int{401, 400}
	if len(running) != len(wantRunning) {
		t.Fatalf("running len = %d, want %d", len(running), len(wantRunning))
	}
	for i, num := range wantRunning {
		if running[i].Key.Number != num {
			t.Fatalf("queueFilterRunning[%d] = #%d, want #%d", i, running[i].Key.Number, num)
		}
	}

	var waiting []engine.PRView
	for _, pr := range prs {
		if matchesQueueFilter(pr, queueFilterWaiting) {
			waiting = append(waiting, pr)
		}
	}
	sortQueuePRs(waiting, queueFilterWaiting, nil, nil)
	wantWaiting := []int{121, 120, 150, 201, 200}
	if len(waiting) != len(wantWaiting) {
		t.Fatalf("waiting len = %d, want %d", len(waiting), len(wantWaiting))
	}
	for i, num := range wantWaiting {
		if waiting[i].Key.Number != num {
			t.Fatalf("queueFilterWaiting[%d] = #%d, want #%d", i, waiting[i].Key.Number, num)
		}
	}

	var done []engine.PRView
	for _, pr := range prs {
		if matchesQueueFilter(pr, queueFilterDone) {
			done = append(done, pr)
		}
	}
	sortQueuePRs(done, queueFilterDone, nil, nil)
	wantDone := []int{1976, 1189, 888}
	for i, num := range wantDone {
		if done[i].Key.Number != num {
			t.Fatalf("queueFilterDone[%d] = #%d, want #%d", i, done[i].Key.Number, num)
		}
	}

	var failed []engine.PRView
	for _, pr := range prs {
		if matchesQueueFilter(pr, queueFilterFailed) {
			failed = append(failed, pr)
		}
	}
	sortQueuePRs(failed, queueFilterFailed, nil, nil)
	wantFailed := []int{302, 300}
	for i, num := range wantFailed {
		if failed[i].Key.Number != num {
			t.Fatalf("queueFilterFailed[%d] = #%d, want #%d", i, failed[i].Key.Number, num)
		}
	}

	// Tie-break when timestamps are equal: PR# DESC, then repo ASC.
	tiePRs := []engine.PRView{
		makePR("b/repo", 10, "done", time.Time{}),
		makePR("a/repo", 10, "done", time.Time{}),
		makePR("z/repo", 25, "done", time.Time{}),
	}
	sortQueuePRs(tiePRs, queueFilterDone, nil, nil)
	if tiePRs[0].Key.Number != 25 || tiePRs[1].Key.FullName() != "a/repo" || tiePRs[2].Key.FullName() != "b/repo" {
		t.Fatalf("tie-break order = [%s, %s, %s]", tiePRs[0].Key.String(), tiePRs[1].Key.String(), tiePRs[2].Key.String())
	}
}

func TestQueueDoneCardOutcomeAndRelativeTime(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 30, 0, 0, time.Local)

	passed := testPRView("klarkxy/margo", 101)
	aPass := testAttempt("a-pass", "klarkxy/margo", 101, state.OutcomeSucceeded)
	aPass.FinishedAt = now.Add(-12 * time.Minute)
	passed.Current = &engine.RunStatus{State: "done", Latest: &aPass, Attempts: 1}
	passed.Last = &aPass

	findingsPR := testPRView("klarkxy/margo", 102)
	aFind := testAttempt("a-find", "klarkxy/margo", 102, state.OutcomeSucceeded)
	aFind.DraftID = "margo-102-abc1234-1"
	aFind.FinishedAt = now.Add(-26 * time.Hour)
	findingsPR.Current = &engine.RunStatus{State: "done", Latest: &aFind, Attempts: 1}
	findingsPR.Last = &aFind

	postedPR := testPRView("klarkxy/margo", 103)
	aPost := testAttempt("a-post", "klarkxy/margo", 103, state.OutcomeSucceeded)
	aPost.DraftID = "margo-103-def5678-1"
	aPost.FinishedAt = now.Add(-2 * time.Hour)
	aPost.Publish = &state.Publication{Status: "posted"}
	postedPR.Current = &engine.RunStatus{State: "done", Latest: &aPost, Attempts: 1}
	postedPR.Last = &aPost

	drafts := []store.DraftSummary{
		{ID: aFind.DraftID, Owner: "klarkxy", Repo: "margo", Number: 102, Status: store.DraftOpen, PostableCount: 2, FindingCounts: map[string]int{"high": 2}, CreatedAt: aFind.FinishedAt},
		{ID: aPost.DraftID, Owner: "klarkxy", Repo: "margo", Number: 103, Status: store.DraftPosted, PostableCount: 0, CreatedAt: aPost.FinishedAt},
	}
	byID, byPR := indexDraftSummaries(drafts)

	for _, tc := range []struct {
		lang       string
		wantPass   string
		wantFind   string
		wantPosted string
		forbid     string
	}{
		{"zh", "通过 · 12 分钟前", "2 条意见 · 昨天", "已发布 · 2 小时前", "无需重试"},
		{"en", "Passed · 12m ago", "2 findings · Yesterday", "Posted · 2h ago", "No retry needed"},
		{"ja", "問題なし · 12 分前", "2 件の指摘 · 昨日", "投稿済み · 2 時間前", "再試行は不要です"},
	} {
		m := &Model{online: true, status: api.Status{Language: tc.lang}}
		if got := m.queuePRDoneMeta(passed, byID, byPR, now); got != tc.wantPass {
			t.Errorf("%s passed meta = %q, want %q", tc.lang, got, tc.wantPass)
		}
		if got := m.queuePRDoneMeta(findingsPR, byID, byPR, now); got != tc.wantFind {
			t.Errorf("%s findings meta = %q, want %q", tc.lang, got, tc.wantFind)
		}
		if got := m.queuePRDoneMeta(postedPR, byID, byPR, now); got != tc.wantPosted {
			t.Errorf("%s posted meta = %q, want %q", tc.lang, got, tc.wantPosted)
		}
		// Render completed card in jobsQueue and confirm repetitive "no retry needed" is gone.
		v := ui.NewTester(func(c *ui.Context) {
			ui.Column(c).Fill().Children(func() {
				m.jobsQueue(c, nil, []engine.PRView{passed, findingsPR, postedPR}, nil, drafts)
			})
		}, 480, 750)
		if v.HasText(tc.forbid) {
			t.Fatalf("%s done cards still show %q: %q", tc.lang, tc.forbid, v.Texts())
		}
	}
}

func TestRunDecisionOmitsZeroAttemptsBanner(t *testing.T) {
	for _, tc := range []struct {
		lang     string
		zeroText string
		oneText  string
	}{
		{"zh", "已执行 0 次", "已执行 1 次"},
		{"en", "Attempts made: 0", "Attempts made: 1"},
		{"ja", "実行回数 0 回", "実行回数 1 回"},
	} {
		m := &Model{online: true, status: api.Status{Language: tc.lang}}
		pr := testPRView("klarkxy/margo", 42)
		pr.Current = &engine.RunStatus{State: "verify", Attempts: 0}
		v := ui.NewTester(func(c *ui.Context) {
			m.runDecision(c, pr, engine.AttemptView{})
		}, 600, 300)
		if v.HasText(tc.zeroText) {
			t.Fatalf("%s: runDecision rendered contradictory %q: %q", tc.lang, tc.zeroText, v.Texts())
		}
		pr.Current.Attempts = 1
		v.Frame()
		if !v.HasText(tc.oneText) {
			t.Fatalf("%s: runDecision missing %q when attempts=1: %q", tc.lang, tc.oneText, v.Texts())
		}
	}
}

func TestAuthorAssociationNeverRendersRawEnums(t *testing.T) {
	rawEnums := []string{"NONE", "OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN"}
	for _, tc := range []struct {
		lang     string
		wantNone string
	}{
		{"zh", "外部用户"},
		{"en", "External"},
		{"ja", "外部ユーザー"},
	} {
		m := &Model{online: true, status: api.Status{Language: tc.lang}}
		seen := make(map[string]string, len(rawEnums))
		for _, raw := range rawEnums {
			pr := testPRView("klarkxy/margo", 7)
			pr.AuthorAssociation = raw
			pr.Action = policy.ActionWait
			got := m.decisionLabel(pr)
			if strings.Contains(got, raw) {
				t.Errorf("%s: decisionLabel(%q) leaked raw enum: %q", tc.lang, raw, got)
			}
			if raw == "NONE" && !strings.Contains(got, tc.wantNone) {
				t.Errorf("%s: decisionLabel(NONE) = %q, want %q", tc.lang, got, tc.wantNone)
			}
			if prev, dup := seen[got]; dup {
				t.Errorf("%s: role %q collides with %q -> %q", tc.lang, raw, prev, got)
			}
			seen[got] = raw
		}
	}
	// Global roleNone remains consistent for settings/routing pickers across locales.
	if got := (&Model{status: api.Status{Language: "en"}}).roleLabel("NONE"); got != "None" {
		t.Fatalf("en roleLabel(NONE) = %q, want None", got)
	}
}

func TestStatusBarOmitsZeroPollCounts(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		lang    string
		summary api.PollSummary
		want    string
		forbid  string
	}{
		{"zh", api.PollSummary{FailedOwners: 0, FailedRepos: 2, SkippedRepos: 1}, "2 个仓库失败，1 个仓库跳过", "0 个所有者"},
		{"zh", api.PollSummary{FailedOwners: 0, FailedRepos: 0, SkippedRepos: 3}, "3 个仓库跳过", "0 个"},
		{"en", api.PollSummary{FailedOwners: 0, FailedRepos: 1, SkippedRepos: 2}, "1 failed repo, 2 skipped repos", "0 failed"},
		{"ja", api.PollSummary{FailedOwners: 0, FailedRepos: 2, SkippedRepos: 0}, "リポジトリ 2 件失敗", "オーナー 0"},
	} {
		m := &Model{online: true, status: api.Status{Language: tc.lang}}
		health := &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &now, PollSummary: &tc.summary}
		joined := strings.Join(m.discoveryHealthLabels(health), " | ")
		if !strings.Contains(joined, tc.want) {
			t.Errorf("%s: labels %q missing %q", tc.lang, joined, tc.want)
		}
		if strings.Contains(joined, tc.forbid) {
			t.Errorf("%s: labels %q leaked zero count %q", tc.lang, joined, tc.forbid)
		}
	}
}

func TestStatusBarFormatsReconciliationErrorHumanFriendly(t *testing.T) {
	rawPrefixErr := errors.New("dsh-plugins-101-d2780d3-1: draft publication needs reconciliation; run margo post dsh-plugins-101-d2780d3-1 --reconcile")
	typedErr := &store.PublishPendingError{DraftID: "dsh-plugins-101-d2780d3-1"}

	for _, tc := range []struct {
		lang string
		want string
	}{
		{"zh", "klarkxy/dsh-plugins#101 的发布结果待核对"},
		{"en", "Publish result for klarkxy/dsh-plugins#101 needs reconciliation"},
		{"ja", "klarkxy/dsh-plugins#101 の投稿結果の確認が必要です"},
	} {
		m := NewModel(&fakeClient{})
		m.mu.Lock()
		m.status.Language = tc.lang
		m.drafts = []store.DraftSummary{{ID: "dsh-plugins-101-d2780d3-1", Owner: "klarkxy", Repo: "dsh-plugins", Number: 101}}
		m.actionErr = rawPrefixErr
		m.mu.Unlock()

		got := m.statusBarError("", nil)
		if got != tc.want {
			t.Errorf("%s prefix error: got %q, want %q", tc.lang, got, tc.want)
		}
		if strings.Contains(got, "dsh-plugins-101-d2780d3-1") {
			t.Errorf("%s leaked raw internal draft ID: %q", tc.lang, got)
		}

		m.mu.Lock()
		m.actionErr = typedErr
		m.mu.Unlock()
		if got2 := m.statusBarError("", nil); got2 != tc.want {
			t.Errorf("%s typed error: got %q, want %q", tc.lang, got2, tc.want)
		}

		// Fallback without cached draft summary still resolves repo#num from draft ID.
		m.mu.Lock()
		m.drafts = nil
		m.prs = nil
		m.actionErr = rawPrefixErr
		m.mu.Unlock()
		fallback := m.statusBarError("", nil)
		if !strings.Contains(fallback, "dsh-plugins#101") || strings.Contains(fallback, "d2780d3") {
			t.Errorf("%s fallback error = %q, want dsh-plugins#101 without SHA/draft ID", tc.lang, fallback)
		}
	}
}

func TestRunsDashboardCopyRemovesBackendJargon(t *testing.T) {
	inv := api.WatchInventory{
		State:   "partial",
		Summary: api.WatchSummary{InScope: 22, Success: 19, Failed: 2, Blocked: 1},
	}
	pr := testPRView("klarkxy/margo", 99)
	pr.Current = &engine.RunStatus{State: "verify"}

	for _, tc := range []struct {
		lang     string
		wantInv  string
		wantCnt  string
		wantHist string
		forbid   []string
	}{
		{"zh", "仓库扫描 19/22（3 个异常或跳过）", "执行中 0 · 等待中 1", "执行历史 200", []string{"本页历史", "待推进", "部分成功，结果不完整"}},
		{"en", "Repo scan 19/22 (3 issues or skipped)", "Running 0 · Waiting 1", "History 200", []string{"on page", "Pending", "Partial results"}},
		{"ja", "リポジトリスキャン 19/22（3 件異常・スキップ）", "実行中 0 · 待機中 1", "実行履歴 200", []string{"リポジトリ一覧 一部のみ取得"}},
	} {
		m := &Model{online: true, status: api.Status{Language: tc.lang}}
		labels := m.runHealthLabels([]engine.PRView{pr}, discoveryRead{inventory: inv}, api.Status{}, true)
		allText := strings.Join(append(labels, m.runText("queueHistory", 200)), " | ")
		for _, want := range []string{tc.wantInv, tc.wantCnt, tc.wantHist} {
			if !strings.Contains(allText, want) {
				t.Errorf("%s: got %q, want substring %q", tc.lang, allText, want)
			}
		}
		for _, bad := range tc.forbid {
			if strings.Contains(allText, bad) {
				t.Errorf("%s: got %q, must not contain jargon %q", tc.lang, allText, bad)
			}
		}
	}
}

func TestRunsUXReviewFindingsRegressions(t *testing.T) {
	t.Run("reply, discarded, stale, and old-head drafts never distort queue sorting", func(t *testing.T) {
		base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.Local)
		oldPR := testPRView("klarkxy/margo", 10)
		oldPR.Head = "head-old"
		aOld := testAttempt("a-old", "klarkxy/margo", 10, state.OutcomeSucceeded)
		aOld.Head = oldPR.Head
		aOld.StartedAt = base.Add(-5*time.Hour - time.Minute)
		aOld.FinishedAt = base.Add(-5 * time.Hour)
		oldPR.Last = &aOld
		oldPR.Current = &engine.RunStatus{State: "done", Latest: &aOld, Attempts: 1}

		newPR := testPRView("klarkxy/margo", 20)
		newPR.Head = "head-new"
		aNew := testAttempt("a-new", "klarkxy/margo", 20, state.OutcomeSucceeded)
		aNew.Head = newPR.Head
		aNew.StartedAt = base.Add(-1*time.Hour - time.Minute)
		aNew.FinishedAt = base.Add(-1 * time.Hour)
		newPR.Last = &aNew
		newPR.Current = &engine.RunStatus{State: "done", Latest: &aNew, Attempts: 1}

		// Newer reply draft, discarded draft, stale draft, and different-head draft on oldPR must be ignored.
		drafts := []store.DraftSummary{
			{ID: "reply-123456-7890123", Owner: "klarkxy", Repo: "margo", Number: 10, HeadSHA: "head-old", Status: store.DraftOpen, CreatedAt: base.Add(-1 * time.Minute)},
			{ID: "margo-10-1111111-2", Owner: "klarkxy", Repo: "margo", Number: 10, HeadSHA: "head-old", Status: store.DraftDiscarded, CreatedAt: base.Add(-2 * time.Minute)},
			{ID: "margo-10-1111111-3", Owner: "klarkxy", Repo: "margo", Number: 10, HeadSHA: "head-old", Status: store.DraftStale, CreatedAt: base.Add(-3 * time.Minute)},
			{ID: "margo-10-2222222-1", Owner: "klarkxy", Repo: "margo", Number: 10, HeadSHA: "different-head", Status: store.DraftOpen, CreatedAt: base.Add(-4 * time.Minute)},
		}
		byID, byPR := indexDraftSummaries(drafts)
		list := []engine.PRView{oldPR, newPR}
		sortQueuePRs(list, queueFilterDone, byID, byPR)
		if list[0].Key.Number != 20 {
			t.Fatalf("sorted order put #%d first; reply/discarded/stale/old-head draft distorted sorting", list[0].Key.Number)
		}
		// Order remains identical after eviction from /api/drafts window.
		evicted := []engine.PRView{oldPR, newPR}
		sortQueuePRs(evicted, queueFilterDone, nil, nil)
		if evicted[0].Key.Number != list[0].Key.Number {
			t.Fatalf("draft eviction changed order from #%d to #%d", list[0].Key.Number, evicted[0].Key.Number)
		}
	})

	t.Run("incomplete done draft never claims passed and published card uses PostedAt", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 15, 30, 0, 0, time.Local)
		incPR := testPRView("klarkxy/margo", 30)
		aInc := testAttempt("a-inc", "klarkxy/margo", 30, state.OutcomeSucceeded)
		aInc.DraftID = "margo-30-abc1234-1"
		aInc.StartedAt = now.Add(-11 * time.Minute)
		aInc.FinishedAt = now.Add(-10 * time.Minute)
		incPR.Last = &aInc
		incPR.Current = &engine.RunStatus{State: "done", Latest: &aInc, Attempts: 1}

		postPR := testPRView("klarkxy/margo", 31)
		aPost := testAttempt("a-post-at", "klarkxy/margo", 31, state.OutcomeSucceeded)
		aPost.DraftID = "margo-31-def5678-1"
		aPost.StartedAt = now.Add(-4*time.Hour - time.Minute)
		aPost.FinishedAt = now.Add(-4 * time.Hour)
		aPost.Publish = &state.Publication{Status: "posted"}
		postPR.Last = &aPost
		postPR.Current = &engine.RunStatus{State: "done", Latest: &aPost, Attempts: 1}

		rawPosted := draft(aPost.DraftID)
		rawPosted.Owner, rawPosted.Repo, rawPosted.Number = "klarkxy", "margo", 31
		rawPosted.HeadSHA = postPR.Head
		rawPosted.Status = store.DraftPosted
		rawPosted.CreatedAt = aPost.FinishedAt
		rawPosted.Posted = &store.PostRecord{ReviewID: 55, PostedAt: now.Add(-15 * time.Minute)}
		sumPosted := store.SummarizeDraft(rawPosted, false)
		if !sumPosted.PostedAt.Equal(now.Add(-15 * time.Minute)) {
			t.Fatalf("SummarizeDraft did not preserve PostedAt: %v", sumPosted.PostedAt)
		}

		drafts := []store.DraftSummary{
			{ID: aInc.DraftID, Owner: "klarkxy", Repo: "margo", Number: 30, HeadSHA: incPR.Head, Status: store.DraftOpen, Incomplete: true, CreatedAt: aInc.FinishedAt},
			sumPosted,
		}
		byID, byPR := indexDraftSummaries(drafts)

		for _, tc := range []struct {
			lang       string
			wantInc    string
			forbidPass string
			wantPost   string
		}{
			{"zh", "审查未完成 · 10 分钟前", "通过", "已发布 · 3 条意见 · 15 分钟前"},
			{"en", "Incomplete review · 10m ago", "Passed", "Posted · 3 findings · 15m ago"},
			{"ja", "レビュー未完了 · 10 分前", "問題なし", "投稿済み · 3 件の指摘 · 15 分前"},
		} {
			m := &Model{online: true, status: api.Status{Language: tc.lang}}
			gotInc := m.queuePRDoneMeta(incPR, byID, byPR, now)
			if gotInc != tc.wantInc || strings.Contains(gotInc, tc.forbidPass) {
				t.Errorf("%s incomplete meta = %q, want %q", tc.lang, gotInc, tc.wantInc)
			}
			gotPost := m.queuePRDoneMeta(postPR, byID, byPR, now)
			if gotPost != tc.wantPost {
				t.Errorf("%s posted meta = %q, want %q (must use PostedAt)", tc.lang, gotPost, tc.wantPost)
			}
		}
	})

	t.Run("inventory stale and 0/0 labels", func(t *testing.T) {
		for _, tc := range []struct {
			lang      string
			wantStale string
			wantZero  string
			wantOK0   string
		}{
			{"zh", "仓库扫描 0/20（等待更新）", "仓库扫描待更新", "仓库扫描 0/0"},
			{"en", "Repo scan 0/20 (updating)", "Repo scan awaiting refresh", "Repo scan 0/0"},
			{"ja", "リポジトリスキャン 0/20（更新待ち）", "リポジトリスキャン更新待ち", "リポジトリスキャン 0/0"},
		} {
			m := &Model{online: true, status: api.Status{Language: tc.lang}}
			if got := m.runInventoryLabel(api.WatchInventory{State: "stale", Summary: api.WatchSummary{InScope: 20, Success: 0}}); got != tc.wantStale {
				t.Errorf("%s stale 0/20 = %q, want %q", tc.lang, got, tc.wantStale)
			}
			if got := m.runInventoryLabel(api.WatchInventory{State: "stale", Summary: api.WatchSummary{InScope: 0, Success: 0}}); got != tc.wantZero {
				t.Errorf("%s stale 0/0 = %q, want %q", tc.lang, got, tc.wantZero)
			}
			if got := m.runInventoryLabel(api.WatchInventory{State: "complete", Summary: api.WatchSummary{InScope: 0, Success: 0}}); got != tc.wantOK0 {
				t.Errorf("%s complete 0/0 = %q, want %q", tc.lang, got, tc.wantOK0)
			}
		}
	})

	t.Run("calendar day difference is exact across 23h spring DST transition", func(t *testing.T) {
		// Simulate a 23-hour day (e.g. EST -05:00 on Mar 7 -> EDT -04:00 on Mar 8).
		est := time.FixedZone("EST", -5*3600)
		edt := time.FixedZone("EDT", -4*3600)
		ts := time.Date(2026, 3, 7, 22, 0, 0, 0, est)
		now := time.Date(2026, 3, 8, 9, 0, 0, 0, edt)
		if got := calendarDayDiff(ts, now); got != 1 {
			t.Fatalf("calendarDayDiff across spring DST = %d, want 1", got)
		}
		// Fall-back 25-hour day (EDT -04:00 on Oct 31 -> EST -05:00 on Nov 1).
		tsFall := time.Date(2026, 10, 31, 22, 0, 0, 0, edt)
		nowFall := time.Date(2026, 11, 1, 9, 0, 0, 0, est)
		if got := calendarDayDiff(tsFall, nowFall); got != 1 {
			t.Fatalf("calendarDayDiff across fall DST = %d, want 1", got)
		}
	})

	t.Run("reply and short draft IDs do not misparse and wrapped HTTP post-refusal errors localize", func(t *testing.T) {
		if repo, num, ok := parseDraftIDRef("reply-123456-7890123"); ok {
			t.Fatalf("reply draft ID misparsed as %s#%d", repo, num)
		}
		if repo, num, ok := parseDraftIDRef("margo-10-123456"); ok {
			t.Fatalf("short 6-char hex ID misparsed as %s#%d", repo, num)
		}

		replyReconcileErr := &api.Error{Status: 409, Message: "draft publication needs reconciliation: reply-123456-7890123"}
		postedWrappedErr := &api.Error{Status: 409, Message: `refused: draft "dsh-plugins-101-d2780d3-1" has already been posted`}
		recheckWrappedErr := &api.Error{Status: 409, Message: "refused: draft is waiting for rechecks: dsh-plugins-101-d2780d3-1"}
		staleWrappedErr := &api.Error{Status: 409, Message: "refused: draft is stale; run margo pr again"}
		notFoundErr := &api.Error{Status: 404, Message: "draft not found"}

		for _, tc := range []struct {
			lang         string
			wantReply    string
			wantPosted   string
			wantRecheck  string
			wantStale    string
			wantNotFound string
		}{
			{
				lang:         "zh",
				wantReply:    "草稿发布结果待核对",
				wantPosted:   "klarkxy/dsh-plugins#101 的草稿已发布",
				wantRecheck:  "klarkxy/dsh-plugins#101 正在等待复查结果",
				wantStale:    "草稿已过期，请重新审查",
				wantNotFound: "草稿不存在或已被清理",
			},
			{
				lang:         "en",
				wantReply:    "Draft publication needs reconciliation",
				wantPosted:   "Draft for klarkxy/dsh-plugins#101 has already been posted",
				wantRecheck:  "klarkxy/dsh-plugins#101 is waiting for rechecks",
				wantStale:    "Draft is stale; run a new review",
				wantNotFound: "Draft was not found",
			},
			{
				lang:         "ja",
				wantReply:    "下書きの投稿結果の確認が必要です",
				wantPosted:   "klarkxy/dsh-plugins#101 の下書きはすでに投稿済みです",
				wantRecheck:  "klarkxy/dsh-plugins#101 は再チェックの結果待ちです",
				wantStale:    "下書きが古くなっています。再レビューを実行してください",
				wantNotFound: "下書きが見つかりません",
			},
		} {
			m := NewModel(&fakeClient{})
			m.mu.Lock()
			m.status.Language = tc.lang
			m.drafts = []store.DraftSummary{{ID: "dsh-plugins-101-d2780d3-1", Owner: "klarkxy", Repo: "dsh-plugins", Number: 101}}
			m.mu.Unlock()

			check := func(name string, err error, want string) {
				t.Helper()
				m.mu.Lock()
				m.actionErr = err
				m.mu.Unlock()
				got := m.statusBarError("", nil)
				if got != want {
					t.Errorf("%s %s = %q, want %q", tc.lang, name, got, want)
				}
				if strings.Contains(got, "d2780d3") || strings.Contains(got, "reply#") || strings.Contains(got, "margo pr") {
					t.Errorf("%s %s leaked raw internal ID or CLI hint: %q", tc.lang, name, got)
				}
			}
			check("replyReconcile", replyReconcileErr, tc.wantReply)
			check("postedWrapped", postedWrappedErr, tc.wantPosted)
			check("recheckWrapped", recheckWrappedErr, tc.wantRecheck)
			check("staleWrapped", staleWrappedErr, tc.wantStale)
			check("notFound", notFoundErr, tc.wantNotFound)
		}
	})
}

func TestWorkbenchShotsRunsHumanUX(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()

	aOldDone := testAttempt("run-888", "klarkxy/margo", 888, state.OutcomeSucceeded)
	aOldDone.FinishedAt = now.Add(-26 * time.Hour)
	aOldDone.StartedAt = aOldDone.FinishedAt.Add(-time.Minute)
	aOldDone.DraftID = "margo-888-1111111-1"
	prOldDone := testPRView("klarkxy/margo", 888)
	prOldDone.Title = "Old completed PR should sort below active and failed"
	prOldDone.Author = "extdev"
	prOldDone.AuthorAssociation = "NONE"
	prOldDone.Last = &aOldDone
	prOldDone.Current = &engine.RunStatus{State: "done", Latest: &aOldDone, Attempts: 1}

	aRecentDone := testAttempt("run-374", "klarkxy/margo", 374, state.OutcomeSucceeded)
	aRecentDone.FinishedAt = now.Add(-12 * time.Minute)
	aRecentDone.StartedAt = aRecentDone.FinishedAt.Add(-time.Minute)
	prRecentDone := testPRView("klarkxy/margo", 374)
	prRecentDone.Title = "Restore human-friendly Runs sorting and readability"
	prRecentDone.Author = "klarkxy"
	prRecentDone.AuthorAssociation = "OWNER"
	prRecentDone.Last = &aRecentDone
	prRecentDone.Current = &engine.RunStatus{State: "done", Latest: &aRecentDone, Attempts: 1}

	aRunning := testRunningAttempt("run-376", "klarkxy/margo", 376)
	aRunning.StartedAt = now.Add(-45 * time.Second)
	aRunning.Stage = "review"
	prRunning := testPRView("klarkxy/margo", 376)
	prRunning.Title = "Three-zone context compaction"
	prRunning.Author = "alice"
	prRunning.AuthorAssociation = "MEMBER"
	prRunning.Running = &aRunning
	prRunning.Current = &engine.RunStatus{State: "running", Latest: &aRunning, Attempts: 1}

	aFailed := testAttempt("run-375", "klarkxy/margo", 375, state.OutcomeFailed)
	aFailed.ErrorClass = policy.ErrClassProviderTransient
	aFailed.Error = "503 upstream temporarily unavailable"
	aFailed.FinishedAt = now.Add(-3 * time.Minute)
	prFailed := testPRView("klarkxy/margo", 375)
	prFailed.Title = "Deterministic cross-dir affinity grouping"
	prFailed.Author = "bob"
	prFailed.AuthorAssociation = "CONTRIBUTOR"
	prFailed.Last = &aFailed
	prFailed.Current = &engine.RunStatus{State: "failed", Latest: &aFailed, LastFailure: &aFailed, Attempts: 2}

	prVerify := testPRView("klarkxy/dsh-plugins", 101)
	prVerify.Title = "External contributor plugin update"
	prVerify.Author = "outside"
	prVerify.AuthorAssociation = "NONE"
	prVerify.Action = policy.ActionWait
	prVerify.Current = &engine.RunStatus{State: "verify", Attempts: 0, Reason: string(policy.ReasonVerificationPending)}

	dVerify := draft("dsh-plugins-101-d2780d3-1")
	dVerify.Owner, dVerify.Repo, dVerify.Number = "klarkxy", "dsh-plugins", 101
	dVerify.Title = prVerify.Title
	dVerify.HeadSHA = prVerify.Head
	dVerify.Findings = []finding.Finding{
		{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "plugin.go", StartLine: 10, EndLine: 14, Title: "Handle empty payload without panicking"},
		{ID: "f2", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "plugin.go", StartLine: 40, EndLine: 45, Title: "Confirm timeout fallback"},
	}
	dOld := draft("margo-888-1111111-1")
	dOld.Owner, dOld.Repo, dOld.Number = "klarkxy", "margo", 888
	dOld.HeadSHA = prOldDone.Head
	dOld.Status = store.DraftOpen
	dOld.CreatedAt = aOldDone.FinishedAt
	dOld.Findings = []finding.Finding{
		{ID: "o1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.go", StartLine: 1, EndLine: 2, Title: "Old finding 1"},
		{ID: "o2", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "b.go", StartLine: 3, EndLine: 4, Title: "Old finding 2"},
	}

	hist1 := testAttempt("hist-101-1", "klarkxy/dsh-plugins", 101, state.OutcomeSucceeded)
	hist1.StartedAt = now.Add(-2 * time.Hour)
	hist1.FinishedAt = now.Add(-118 * time.Minute)
	hist2 := testAttempt("hist-101-2", "klarkxy/dsh-plugins", 101, state.OutcomeSucceeded)
	hist2.StartedAt = now.Add(-1 * time.Hour)
	hist2.FinishedAt = now.Add(-58 * time.Minute)

	// Intentionally put old completed PR #888 first in raw input to prove sorting puts running/failed at top.
	f := &fakeClient{
		hasCfg: true,
		cfg:    store.DefaultConfig(),
		status: api.Status{
			Language:   "zh",
			APIVersion: api.APIVersion,
			Version:    "dev",
			Health: &api.DaemonHealth{
				Readiness:            api.DaemonReady,
				LastSuccessfulPollAt: &now,
				PollSummary:          &api.PollSummary{FailedOwners: 0, FailedRepos: 1, SkippedRepos: 2},
			},
		},
		prs:       []engine.PRView{prOldDone, prRecentDone, prVerify, prFailed, prRunning},
		attempts:  []engine.AttemptView{aRunning, aFailed, aRecentDone, hist2, hist1, aOldDone},
		drafts:    []store.Draft{dVerify, dOld},
		inventory: &api.WatchInventory{State: "partial", Summary: api.WatchSummary{InScope: 22, Success: 19, Failed: 2, Blocked: 1}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.actionErr = errors.New("dsh-plugins-101-d2780d3-1: draft publication needs reconciliation; run margo post dsh-plugins-101-d2780d3-1 --reconcile")
	m.mu.Unlock()

	render := func(name string, w, h int) {
		t.Helper()
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		err = png.Encode(file, img)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Runs view with verify PR (0 current attempts, 2 findings, 2 history) selected on right.
	m.navigate(navRuns)
	m.Select("klarkxy/dsh-plugins", 101)
	m.selectedAttempt = engine.AttemptView{}
	render("ux-runs-zh-1164x751", 1164, 751)
	m.queueFilter = queueFilterRunning
	render("ux-runs-running-zh-1164x751", 1164, 751)
	m.queueFilter = queueFilterWaiting
	render("ux-runs-waiting-zh-1164x751", 1164, 751)
	m.queueFilter = queueFilterAll
	m.compactDetail = false
	render("ux-runs-zh-480x750", 480, 750)
	m.compactDetail = true
	render("ux-runs-detail-zh-480x750", 480, 750)

	// Review view with external NONE author localized.
	m.navigate(navReviews)
	m.SetWBMode(wbModePRs)
	m.Select("klarkxy/dsh-plugins", 101)
	m.compactDetail = false
	render("ux-review-zh-1164x751", 1164, 751)
	m.compactDetail = true
	render("ux-review-zh-480x750", 480, 750)
}
