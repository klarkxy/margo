package tray

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

func exactTextCount(texts []string, want string) int {
	count := 0
	for _, text := range texts {
		if text == want {
			count++
		}
	}
	return count
}

func TestExplanationTablesCoverPolicyStatesInAllLanguages(t *testing.T) {
	reasons := []struct {
		reason policy.Reason
		zh     string
	}{
		{policy.ReasonVerificationPending, "等待复核 PR 状态"},
		{policy.ReasonClosed, "PR 已关闭或合并，不再审查。"},
		{policy.ReasonAccessBlocked, "审查账号没有这个仓库的权限，已暂停审查。"},
		{policy.ReasonHeld, "已手动取消，推送新提交或手动触发前不会再审。"},
		{policy.ReasonPartialDiscovery, "仓库发现尚未完成，暂不自动审查。"},
		{policy.ReasonPersistenceFailed, "仓库可见性保存失败，暂不自动审查。"},
		{policy.ReasonScanUnverified, "尚未核实仓库的开放 PR，暂不自动审查。"},
		{policy.ReasonNotWatched, "这个仓库不在监控范围内，不会自动审查。"},
		{policy.ReasonIdentityUnknown, "还没查到当前 GitHub 账号，暂时无法判断是否该审。"},
		{policy.ReasonReviewersUnknown, "正在确认当前账号是否收到审查邀请。"},
		{policy.ReasonWhoMismatch, "不在监控范围内（例如只审我的 PR），不会自动审查。"},
		{policy.ReasonDraftPR, "这是草稿 PR，标记为可审阅后才会自动审查。"},
		{policy.ReasonAuthorNotAllowed, "作者的角色不在允许触发的名单里，不会自动审查。"},
		{policy.ReasonLockedNoAccess, "PR 已锁定，审查账号无法评论。"},
		{policy.ReasonAlreadyReviewed, "当前提交已经审查过。"},
		{policy.ReasonFailed, "上次审查失败，自动重试次数已用完。"},
		{policy.ReasonCanceled, "上次审查已取消。"},
		{policy.ReasonRetryBackoff, "上次审查失败，稍后会自动重试。"},
		{policy.ReasonDebounce, "刚有新推送，稍等片刻再审，避免重复审查。"},
		{policy.ReasonChecksUnknown, "尚未确认 CI 状态，已暂缓自动审查。"},
		{policy.ReasonChecksPending, "CI 仍在进行中。自发现当前提交起最多等待 30 分钟。"},
		{policy.ReasonChecksFailed, "CI 未通过，已暂缓自动审查。"},
		{policy.ReasonPaused, "自动审查已暂停。"},
		{policy.ReasonBreakerOpen, "模型服务连续出错，自动审查暂停一会儿再试。"},
		{policy.ReasonQuotaHour, "近 1 小时的自动启动次数已达上限，等待额度释放。"},
		{policy.ReasonQuotaDay, "近 24 小时的自动启动次数已达上限，等待额度释放。"},
		{policy.ReasonTokenBudgetGlobal, "今日全局 Token 预算已用完，等待次日重置。"},
		{policy.ReasonTokenBudgetRepo, "今日该仓库的 Token 预算已用完，等待次日重置。"},
		{policy.ReasonRuleReview, "已命中审查规则。"},
		{policy.ReasonRuleSkip, "命中跳过规则，不会自动审查。"},
		{policy.ReasonNoRuleMatched, "没有规则命中，不会自动审查。"},
	}
	if len(reasonExplanations) != len(reasons) {
		t.Fatalf("reason explanation count = %d, want %d", len(reasonExplanations), len(reasons))
	}
	for _, tc := range reasons {
		ex, ok := reasonExplanations[tc.reason]
		if !ok {
			t.Errorf("missing reason explanation for %q", tc.reason)
			continue
		}
		if want := "reason_" + string(tc.reason); ex.key != want {
			t.Errorf("reason %q key = %q, want %q", tc.reason, ex.key, want)
		}
		if got := stringTable["zh"][ex.key]; got != tc.zh {
			t.Errorf("zh text for %q = %q, want %q", ex.key, got, tc.zh)
		}
		for _, lang := range []string{"zh", "ja", "en"} {
			if stringTable[lang][ex.key] == "" {
				t.Errorf("missing %s text for %q", lang, ex.key)
			}
		}
	}

	classes := []struct {
		class policy.ErrorClass
		zh    string
	}{
		{policy.ErrClassProviderTransient, "模型服务暂时不可用（网络或限流），通常重试即可。"},
		{policy.ErrClassGitHubTransient, "GitHub 暂时不可用或限流，通常重试即可。"},
		{policy.ErrClassProviderRejected, "模型服务拒绝了请求，常见原因是 API Key、模型名或额度有误。"},
		{policy.ErrClassTimeout, "审查超过了时间上限，没有产出意见。可以重试，或调长时限、换更轻的强度。"},
		{policy.ErrClassUnverified, "审查时未能核实 PR 状态。"},
		{policy.ErrClassRefused, "当前无法执行该审查请求（例如 PR 已关闭、无仓库权限或参数无效）。"},
		{policy.ErrClassCanceled, "审查已取消。"},
		{policy.ErrClassInternal, "Margo 内部出错。可以重试，反复出现请查看日志。"},
		{policy.ErrClassTooLarge, "审查范围超过行数上限，本次自动审查已跳过。"},
	}
	if len(errorExplanations) != len(classes) {
		t.Fatalf("error explanation count = %d, want %d", len(errorExplanations), len(classes))
	}
	for _, tc := range classes {
		ex, ok := errorExplanations[tc.class]
		if !ok {
			t.Errorf("missing error explanation for %q", tc.class)
			continue
		}
		if want := "errClass_" + string(tc.class); ex.key != want {
			t.Errorf("error class %q key = %q, want %q", tc.class, ex.key, want)
		}
		if got := stringTable["zh"][ex.key]; got != tc.zh {
			t.Errorf("zh text for %q = %q, want %q", ex.key, got, tc.zh)
		}
		for _, lang := range []string{"zh", "ja", "en"} {
			if stringTable[lang][ex.key] == "" {
				t.Errorf("missing %s text for %q", lang, ex.key)
			}
		}
	}

	for _, key := range []string{"errOutcome_interrupted", "errPublish_failed", "suggestRepos", "suggestLimits", "suggestModel", "suggestTimeout"} {
		for _, lang := range []string{"zh", "ja", "en"} {
			if stringTable[lang][key] == "" {
				t.Errorf("missing %s text for %q", lang, key)
			}
		}
	}
}

func TestExplainPRSkipsActiveReadyAndManualStates(t *testing.T) {
	running := testRunningAttempt("run", "o/r", 7)
	for _, tc := range []struct {
		name string
		view engine.PRView
	}{
		{"running", func() engine.PRView {
			v := testPRView("o/r", 7)
			v.Running = &running
			v.Reason = policy.ReasonHeld
			return v
		}()},
		{"empty reason", testPRView("o/r", 7)},
		{"ready", func() engine.PRView { v := testPRView("o/r", 7); v.Reason = policy.ReasonReady; return v }()},
		{"manual request", func() engine.PRView { v := testPRView("o/r", 7); v.Reason = policy.ReasonManualRequest; return v }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ex, ok := explainPR(tc.view); ok {
				t.Fatalf("explainPR returned %#v, want no explanation", ex)
			}
		})
	}

	view := testPRView("o/r", 7)
	view.Reason = policy.ReasonHeld
	ex, ok := explainPR(view)
	if !ok || ex.key != "reason_held" {
		t.Fatalf("explainPR held = %#v, %v", ex, ok)
	}
}

func TestExplainAttemptErrorFallsBackFromOutcome(t *testing.T) {
	timedOut := engine.AttemptView{Outcome: state.OutcomeTimedOut}
	if ex := explainAttemptError(timedOut); ex.key != "errClass_timeout" {
		t.Fatalf("timed out without class key = %q", ex.key)
	}
	interrupted := engine.AttemptView{Outcome: state.OutcomeInterrupted}
	if ex := explainAttemptError(interrupted); ex.key != "errOutcome_interrupted" || ex.primary != suggestRetry {
		t.Fatalf("interrupted without class = %#v", ex)
	}
	classed := engine.AttemptView{Outcome: state.OutcomeTimedOut, ErrorClass: policy.ErrClassProviderRejected}
	if ex := explainAttemptError(classed); ex.key != "errClass_provider_rejected" {
		t.Fatalf("explicit class key = %q", ex.key)
	}
}

func TestHeroExplanationsUseValidActions(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}

	t.Run("relevant error offers retry", func(t *testing.T) {
		view := errorPRView("o/r", 7, "err-1")
		item := PRItem{Repo: "o/r", Number: 7, View: view, Badge: BadgeError}
		tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
		if !tt.HasText(m.Text("errClass_internal")) {
			t.Fatalf("hero does not explain the error: %q", tt.Texts())
		}
		if _, ok := tt.AccessByRole(ui.RoleButton, m.Text("retry")); !ok {
			t.Error("relevant error does not offer retry")
		}
	})

	t.Run("timeout secondary action adjusts the timeout", func(t *testing.T) {
		view := testPRView("o/r", 7)
		attempt := testAttempt("err-timeout", "o/r", 7, state.OutcomeTimedOut)
		attempt.ErrorClass = policy.ErrClassTimeout
		view.Last = &attempt
		item := PRItem{Repo: "o/r", Number: 7, View: view, Badge: BadgeError}
		tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
		if err := tt.Click(m.Text("suggestTimeout")); err != nil {
			t.Fatalf("timeout error does not offer the timeout adjustment action: %v", err)
		}
		if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubReview {
			t.Fatalf("timeout suggestion opened page=%d sub=%d, want config/review", m.ActivePage(), m.ConfigSubPage())
		}
	})

	t.Run("publish failure explains auto-post error without bogus retry", func(t *testing.T) {
		view := testPRView("o/r", 7)
		attempt := testAttempt("pub-fail", "o/r", 7, state.OutcomeSucceeded)
		attempt.Publish = &state.Publication{Status: "failed", Error: "403 Forbidden"}
		view.Last = &attempt
		item := PRItem{Repo: "o/r", Number: 7, View: view, Badge: BadgeError}
		tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
		if !tt.HasText(m.Text("errPublish_failed")) {
			t.Fatalf("hero did not explain auto-post failure: %q", tt.Texts())
		}
		if tt.HasText(m.Text("errClass_internal")) {
			t.Fatalf("publish failure mislabeled as internal error: %q", tt.Texts())
		}
		sidebar := ui.NewTester(func(c *ui.Context) { m.sidebarItemCard(c, item, false) }, 420, 200)
		if !sidebar.HasText(m.Text("errPublish_failed")) {
			t.Fatalf("sidebar did not explain auto-post failure: %q", sidebar.Texts())
		}
		if _, ok := sidebar.AccessByRole(ui.RoleButton, m.Text("manualTrigger")); ok {
			t.Fatal("sidebar publish failure offers bogus manual review trigger")
		}
		if got := m.attentionLine(Attention{Kind: AttentionFailed, Repo: "o/r", Number: 7, Item: item}); got != m.Text("errPublish_failed") {
			t.Fatalf("attentionLine = %q, want %q", got, m.Text("errPublish_failed"))
		}
	})

	t.Run("stale error falls back to manual review", func(t *testing.T) {
		view := errorPRView("o/r", 7, "err-1")
		view.Head = "new-head"
		item := PRItem{Repo: "o/r", Number: 7, View: view, Badge: BadgeError}
		tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
		if _, ok := tt.AccessByRole(ui.RoleButton, m.Text("retry")); ok {
			t.Error("stale error still offers retry")
		}
		if _, ok := tt.AccessByRole(ui.RoleButton, m.Text("rerun")); !ok {
			t.Error("stale error does not fall back to a new review")
		}
		if _, ok := tt.AccessByRole(ui.RoleButton, m.Text("manualTrigger")); ok {
			t.Error("hero duplicates the rerun action")
		}
	})

	t.Run("resume only while paused", func(t *testing.T) {
		view := testPRView("o/r", 7)
		view.Reason = policy.ReasonPaused
		item := PRItem{Repo: "o/r", Number: 7, Title: "PR", View: view}

		unpaused := &Model{status: api.Status{Language: "en"}}
		tt := ui.NewTester(func(c *ui.Context) { unpaused.heroPRCard(c, item) }, 900, 360)
		if !tt.HasText(unpaused.Text("reason_paused")) {
			t.Fatal("hero does not explain the paused reason")
		}
		if _, ok := tt.AccessByRole(ui.RoleButton, unpaused.Text("resume")); ok {
			t.Error("resume action is visible while the service is not paused")
		}

		paused := &Model{status: api.Status{Language: "en", Paused: true}}
		tt = ui.NewTester(func(c *ui.Context) { paused.heroPRCard(c, item) }, 900, 360)
		if _, ok := tt.AccessByRole(ui.RoleButton, paused.Text("resume")); !ok {
			t.Error("resume action is missing while the service is paused")
		}
	})
}

func TestHeroSuggestionButtonsRunTheirNavigationActions(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	view := testPRView("o/r", 7)
	view.Reason = policy.ReasonNoRuleMatched
	item := PRItem{Repo: "o/r", Number: 7, Title: "PR", View: view}
	tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 360)
	if err := tt.Click(m.Text("prCreateRuleFrom")); err != nil {
		t.Fatal(err)
	}
	if got := m.ActivePage(); got != PageRepos || m.repoTab != reposRoutes {
		t.Fatalf("create-rule suggestion opened page %d tab %d, want PageRepos/reposRoutes", got, m.repoTab)
	}

	m.runSuggestion(suggestLimits, "o/r", 7)
	if got := m.ActivePage(); got != PageConfig {
		t.Fatalf("limits suggestion opened page %d, want %d", got, PageConfig)
	}
	if got := m.ConfigSubPage(); got != ConfigSubPolling {
		t.Fatalf("limits suggestion opened config subpage %d, want %d", got, ConfigSubPolling)
	}

	m.runSuggestion(suggestModel, "o/r", 7)
	if got := m.ActivePage(); got != PageConfig {
		t.Fatalf("model suggestion opened page %d, want %d", got, PageConfig)
	}
	if got := m.ConfigSubPage(); got != ConfigSubModel {
		t.Fatalf("model suggestion opened config subpage %d, want %d", got, ConfigSubModel)
	}
}

func TestHeroAndSidebarDoNotDuplicateEmptyTitles(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	view := testPRView("o/r", 7)
	item := PRItem{Repo: "o/r", Number: 7, View: view}
	hero := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 320)
	if got := exactTextCount(hero.Texts(), "o/r#7"); got != 1 {
		t.Fatalf("hero renders repo ref %d times, want 1: %q", got, hero.Texts())
	}

	errView := errorPRView("o/r", 7, "err-1")
	errItem := PRItem{Repo: "o/r", Number: 7, View: errView, Badge: BadgeError}
	sidebar := ui.NewTester(func(c *ui.Context) { m.sidebarItemCard(c, errItem, false) }, 420, 200)
	if got := exactTextCount(sidebar.Texts(), "#7"); got != 1 {
		t.Fatalf("sidebar renders PR number %d times, want 1: %q", got, sidebar.Texts())
	}
}

func TestSidebarExplainsErrorsAndInactiveReasons(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}

	errView := errorPRView("o/r", 7, "err-1")
	errItem := PRItem{Repo: "o/r", Number: 7, View: errView, Badge: BadgeError}
	errCard := ui.NewTester(func(c *ui.Context) { m.sidebarItemCard(c, errItem, false) }, 420, 200)
	if errCard.HasText("ERROR") {
		t.Error("sidebar still renders the literal ERROR row")
	}
	if !errCard.HasText(m.Text("errClass_internal")) {
		t.Fatalf("sidebar does not explain the error: %q", errCard.Texts())
	}
	if _, ok := errCard.AccessByRole(ui.RoleButton, m.Text("retry")); !ok {
		t.Error("sidebar error card does not keep its action button")
	}

	reasonView := testPRView("o/r", 8)
	reasonView.Reason = policy.ReasonDraftPR
	reasonItem := PRItem{Repo: "o/r", Number: 8, Title: "Draft", View: reasonView, Badge: BadgeManual}
	reasonCard := ui.NewTester(func(c *ui.Context) { m.sidebarItemCard(c, reasonItem, false) }, 420, 180)
	if !reasonCard.HasText(m.Text("reason_draft_pr")) {
		t.Fatalf("sidebar does not explain inactive reason: %q", reasonCard.Texts())
	}
}

func TestAttemptRowsExplainErrorsAndMoveIDsToTooltips(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	failed := testAttempt("err-visible-id", "o/r", 7, state.OutcomeFailed)
	failed.ErrorClass = policy.ErrClassGitHubTransient
	failed.Error = "raw github failure\nsecond diagnostic line"

	row := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, failed, false, false) }, 640, 170)
	if row.HasText(failed.ID) {
		t.Fatal("attempt ID is still visible in the row")
	}
	if !row.HasText(m.Text("errClass_github_transient")) {
		t.Fatalf("attempt row does not explain the error: %q", row.Texts())
	}
	if !row.HasText("raw github failure") || row.HasText("second diagnostic line") {
		t.Fatalf("attempt row does not show only the raw first line: %q", row.Texts())
	}
	statusRect, ok := row.Find(m.Text("error"))
	if !ok {
		t.Fatal("missing error status badge")
	}
	row.Move(statusRect.X+statusRect.W/2, statusRect.Y+statusRect.H/2)
	row.Advance(700 * time.Millisecond)
	if !row.HasText(failed.ID) {
		t.Fatalf("attempt ID tooltip did not appear: %q", row.Texts())
	}

	queue := ui.NewTester(func(c *ui.Context) { m.queueAttempt(c, failed, "", false) }, 640, 170)
	if queue.HasText(failed.ID) {
		t.Fatal("attempt ID is still visible in the queue card")
	}
	if queue.HasText(m.Text("errClass_github_transient")) || !queue.HasText("raw github failure") || queue.HasText("second diagnostic line") {
		t.Fatalf("history must show only the raw first line: %q", queue.Texts())
	}
}

func TestAttemptRowShowsStageOnlyWhileRunning(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	running := testRunningAttempt("run", "o/r", 7)
	running.Stage = "review"
	runningView := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, running, false, false) }, 640, 140)
	if !runningView.HasText("review") {
		t.Fatalf("running attempt does not show its stage: %q", runningView.Texts())
	}

	finished := testAttempt("done", "o/r", 7, state.OutcomeSucceeded)
	finished.Stage = "review"
	finishedView := ui.NewTester(func(c *ui.Context) { m.attemptRow(c, finished, false, false) }, 640, 140)
	if finishedView.HasText("review") {
		t.Fatalf("finished attempt still shows its stage: %q", finishedView.Texts())
	}
}

func TestNavWorkbenchBadgeCountsOnlyActionableWork(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	groups := []RepoGroup{{Repo: "o/r", Items: []PRItem{
		{Repo: "o/r", Number: 7, Badge: BadgeError},
		{Repo: "o/r", Number: 8, Badge: BadgePending, HasDraft: true},
		{Repo: "o/r", Number: 9, Badge: BadgeRunning},
		{Repo: "o/r", Number: 10, Badge: BadgeQueued},
	}}}

	tt := ui.NewTester(func(c *ui.Context) { m.primaryNav(c, groups, nil, 0, 44) }, 800, 90)
	if got := exactTextCount(tt.Texts(), "2"); got != 1 {
		t.Fatalf("workbench badge count 2 appears %d times: %q", got, tt.Texts())
	}

	runningOnly := []RepoGroup{{Repo: "o/r", Items: []PRItem{{Repo: "o/r", Number: 9, Badge: BadgeRunning}}}}
	tt = ui.NewTester(func(c *ui.Context) { m.primaryNav(c, runningOnly, nil, 0, 44) }, 800, 90)
	for _, text := range tt.Texts() {
		if text == "1" || text == "2" {
			t.Fatalf("running or queued work still contributes to the badge: %q", tt.Texts())
		}
	}
}

func TestVerificationPendingHidesRetriesAndKeepsAccessReason(t *testing.T) {
	v := errorPRView("o/r", 7, "failed")
	v.Last.ErrorClass = policy.ErrClassUnverified
	v.VerificationPending = true
	v.Eligible = false
	f := &fakeClient{prs: []engine.PRView{v}, attempts: []engine.AttemptView{*v.Last}}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetWBMode(wbModePRs)
	page := ui.NewTester(m.View, 1180, 760)
	if m.TrayState() == StateError || badgeFor(PRItem{View: v}, nil) != BadgeNone || !page.HasText(m.Text("reason_verification_pending")) || !page.HasText(m.Text("errClass_pr_unverified")) || len(attentionItems(m.Groups(), nil)) != 0 {
		t.Fatal(page.Texts())
	}
	for _, key := range []string{"retry", "retryAll", "manualTrigger", "rerun"} {
		if _, ok := page.AccessByRole(ui.RoleButton, m.Text(key)); ok {
			t.Fatal("unsafe action", key)
		}
	}
	if m.Retry(t.Context(), "o/r", 7, "failed") == nil || m.RetryAll(t.Context()) != nil || len(f.reviewRequests) != 0 {
		t.Fatal("retry bypassed verification")
	}
	v.VerificationPending = false
	if canRetryPR(v) {
		t.Fatal("unverified result offered retry")
	}
	v.Last.ErrorClass = policy.ErrClassTimeout
	v.Reason = policy.ReasonVerificationPending
	if canRetryPR(v) || m.validSuggestion(suggestRetry, v) != suggestNone {
		t.Fatal("old failure overrode verification hold")
	}
	v.VerificationPending = true
	v.Reason = policy.ReasonAccessBlocked
	if ex, ok := explainPR(v); !ok || ex.key != "reason_access_blocked" {
		t.Fatal("permission warning masked")
	}
}

func TestExplainTokenBudgetReasons(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}

	globalView := testPRView("o/r", 11)
	globalView.Reason = policy.ReasonTokenBudgetGlobal
	ex, ok := explainPR(globalView)
	if !ok || ex.key != "reason_token_budget_global" || ex.primary != suggestLimits {
		t.Fatalf("global token budget explainPR = %#v, %v", ex, ok)
	}
	m.runSuggestion(ex.primary, "o/r", 11)
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("global token budget suggestion opened page=%d sub=%d, want config/polling", m.ActivePage(), m.ConfigSubPage())
	}

	repoView := testPRView("o/r", 12)
	repoView.Reason = policy.ReasonTokenBudgetRepo
	ex, ok = explainPR(repoView)
	if !ok || ex.key != "reason_token_budget_repo" || ex.primary != suggestRepos {
		t.Fatalf("repo token budget explainPR = %#v, %v", ex, ok)
	}
	m.runSuggestion(ex.primary, "o/r", 12)
	if m.ActivePage() != PageRepos {
		t.Fatalf("repo token budget suggestion opened page=%d, want repos", m.ActivePage())
	}
}
