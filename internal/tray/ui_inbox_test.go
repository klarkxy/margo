package tray

import (
	"fmt"
	"slices"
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

func uiInboxMixedModel(t *testing.T) (*Model, *fakeClient, []Attention) {
	t.Helper()
	open := draft("mixed-open")
	open.Owner, open.Repo, open.Number, open.HeadSHA = "klarkxy", "margo", 7, "head"
	open.Title = "fix: mixed inbox state"
	pending := draft("mixed-publish")
	pending.Owner, pending.Repo, pending.Number, pending.HeadSHA = "klarkxy", "margo", 7, "previous-head"
	pending.Title = "fix: mixed inbox state"
	pending.PublishIntent = &store.PublishIntent{ID: "receipt-to-check"}
	closedDraft := draft("closed-attention")
	closedDraft.Owner, closedDraft.Repo, closedDraft.Number, closedDraft.HeadSHA = "closed", "repo", 9, "closed-head"

	mixed := errorPRView("klarkxy/margo", 7, "mixed-fail")
	mixed.Title, mixed.Author = "fix: mixed inbox state", "alice"
	mixed.Last.ErrorClass = policy.ErrClassRefused

	retry := errorPRView("other/repo", 12, "retry-fail")
	retry.Title, retry.Author = "fix: retryable failure", "bob"
	retry.Last.ErrorClass = policy.ErrClassProviderTransient
	retry.Last.Params = &state.ReviewParams{Model: "provider/model", Effort: "high", Intensity: "heavy", Fresh: true}

	closed := testPRView("closed/repo", 9)
	closed.State, closed.Reason, closed.Eligible = "closed", policy.ReasonClosed, false
	closed.Title = "closed: reconciliation only"

	verifying := errorPRView("verify/repo", 11, "verify-old-fail")
	verifying.Title = "verify: waiting for confirmation"
	verifying.VerificationPending = true
	verifying.Reason = policy.ReasonVerificationPending

	f := &fakeClient{
		status: api.Status{
			Language: "en",
			RepoAccess: []gh.RepoAccess{{
				Repo:        "blocked/repo",
				Reviewer:    "margo-bot",
				ReadPulls:   gh.AccessNoAccess,
				WriteReview: gh.AccessAvailable,
				Blocked:     true,
			}},
		},
		prs:      []engine.PRView{mixed, retry, closed, verifying},
		attempts: []engine.AttemptView{*mixed.Last, *retry.Last, *verifying.Last},
		drafts:   []store.Draft{open, pending, closedDraft},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, attempts, prs, drafts, _, _, _ := m.refreshSnapshot()
	attention := attentionItems(m.groupsFor(attempts, prs, drafts), status.RepoAccess)
	return m, f, attention
}

// TestUIInboxMixedStates covers precedence, deduplication, summary placement,
// jump targets, and Retry All eligibility for one PR carrying every state.
func TestUIInboxMixedStates(t *testing.T) {
	m, f, attention := uiInboxMixedModel(t)

	if len(attention) != 3 {
		t.Fatalf("attention items = %+v, want mixed publish, retryable failure and access", attention)
	}
	if attention[0].Kind != AttentionPublish || attention[0].Repo != "klarkxy/margo" || attention[0].Number != 7 ||
		!slices.Equal(attention[0].Secondary, []AttentionKind{AttentionDraft, AttentionFailed}) {
		t.Fatalf("mixed PR = %+v, want publish primary with draft and failure secondary", attention[0])
	}
	if attention[1].Kind != AttentionFailed || attention[1].Repo != "other/repo" || attention[1].Number != 12 {
		t.Fatalf("second attention item = %+v, want retryable failure", attention[1])
	}
	if attention[2].Kind != AttentionAccess || attention[2].Repo != "blocked/repo" {
		t.Fatalf("third attention item = %+v, want access issue last", attention[2])
	}
	for _, item := range attention {
		if item.Repo == "closed/repo" || item.Repo == "verify/repo" {
			t.Fatalf("existing closed/verifying judgment leaked into attention: %+v", item)
		}
	}

	_, _, prs, _, _, _, _ := m.refreshSnapshot()
	sidebar := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Padding(20, 24).Children(func() {
			m.sidebarInbox(c, attention, prs, nil)
		})
	}, 420, 1000)
	if got := exactTextCount(sidebar.Texts(), "klarkxy/margo#7"); got != 1 {
		t.Fatalf("mixed PR rendered %d times, want once: %q", got, sidebar.Texts())
	}
	summary := m.attentionSummary(attention[0])
	for _, want := range []string{m.Text("attnPublishLine"), m.Text("attnDraft"), m.Text("attnFailed")} {
		if !strings.Contains(summary, want) {
			t.Fatalf("secondary state %q missing from the summary %q", want, summary)
		}
	}
	refRect, ok := sidebar.Find("klarkxy/margo#7")
	if !ok {
		t.Fatalf("mixed PR identity line missing: %q", sidebar.Texts())
	}
	authorRect, ok := sidebar.Find("@alice")
	if !ok {
		t.Fatalf("mixed PR author missing: %q", sidebar.Texts())
	}
	titleRect, ok := sidebar.Find("fix: mixed inbox state")
	if !ok {
		t.Fatalf("mixed PR title missing: %q", sidebar.Texts())
	}
	summaryRect, ok := sidebar.Find(summary)
	if !ok {
		t.Fatalf("mixed PR summary missing: %q", sidebar.Texts())
	}
	if refRect.Y >= titleRect.Y || titleRect.Y >= summaryRect.Y {
		t.Fatalf("row is not identity, title, summary top to bottom: ref=%+v title=%+v summary=%+v", refRect, titleRect, summaryRect)
	}
	if diff := refRect.Y + refRect.H/2 - (authorRect.Y + authorRect.H/2); diff < -2 || diff > 2 {
		t.Fatalf("author is not on the identity line: ref=%+v author=%+v", refRect, authorRect)
	}
	if got := exactTextCount(sidebar.Texts(), m.Text("retryAll")); got != 1 {
		t.Fatalf("Retry All rendered %d times, want once on the failed group header: %q", got, sidebar.Texts())
	}
	publishHeader := fmt.Sprintf("%s %d", m.Text("attnPublish"), 1)
	failedHeader := fmt.Sprintf("%s %d", m.Text("attnFailed"), 1)
	accessHeader := fmt.Sprintf("%s %d", m.Text("attnAccess"), 1)
	publishAt := slices.Index(sidebar.Texts(), publishHeader)
	failedAt := slices.Index(sidebar.Texts(), failedHeader)
	accessAt := slices.Index(sidebar.Texts(), accessHeader)
	if publishAt < 0 || failedAt <= publishAt || accessAt <= failedAt {
		t.Fatalf("group order is not publish, failed, access: %q", sidebar.Texts())
	}
	retryRect, _ := sidebar.Find(m.Text("retryAll"))
	if retryRect.Y <= summaryRect.Y {
		t.Fatalf("Retry All appeared inside the mixed card instead of the failed group header: %+v / %+v", retryRect, summaryRect)
	}

	// Clicking a row jumps to that PR; access rows open their repository
	// without reselecting the neighbouring PR.
	view := ui.NewTester(m.View, 1180, 760)
	if err := view.Click("fix: mixed inbox state"); err != nil {
		t.Fatal(err)
	}
	if repo, number := m.Selection(); repo != "klarkxy/margo" || number != 7 {
		t.Fatalf("mixed row selected %s#%d", repo, number)
	}
	if err := view.Click(f.prs[1].Title); err != nil {
		t.Fatal(err)
	}
	if repo, number := m.Selection(); repo != "other/repo" || number != 12 {
		t.Fatalf("failure row selected %s#%d", repo, number)
	}
	if err := view.Click(repoAccessHeading(attention[2].Access)); err != nil {
		t.Fatal(err)
	}
	if m.ActivePage() != PageRepos || m.repoQuery != "blocked/repo" {
		t.Fatalf("access row did not open its repository filter: page=%d query=%q", m.ActivePage(), m.repoQuery)
	}
	if repo, number := m.Selection(); repo != "other/repo" || number != 12 {
		t.Fatalf("access row reselected %s#%d", repo, number)
	}

	if canRetryPR(f.prs[0]) {
		t.Fatal("refused mixed failure is not retryable")
	}
	if !canRetryPR(f.prs[1]) {
		t.Fatal("transient failure should stay retryable")
	}
	if err := m.RetryAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.reviewRequests) != 1 || f.reviewRequests[0].pr != "other/repo#12" {
		t.Fatalf("Retry All queued %+v, want only other/repo#12", f.reviewRequests)
	}
	if got := m.Tooltip(); !strings.Contains(got, "3 need attention") {
		t.Fatalf("tray tooltip count does not match the inbox set: %q", got)
	}
	status, _, _, _, _, _ := m.Snapshot()
	nav := ui.NewTester(func(c *ui.Context) { m.primaryNav(c, m.Groups(), status.RepoAccess, 0, 44) }, 800, 90)
	if got := exactTextCount(nav.Texts(), "3"); got != 1 {
		t.Fatalf("title-bar attention count 3 appears %d times: %q", got, nav.Texts())
	}
}

func uiInboxListModel(t *testing.T) (*Model, *fakeClient, string, string) {
	t.Helper()
	const longRepo = "organization-with-a-very-long-name/margo-review-tray"
	const longTitle = "fix(tray): keep the complete long title readable in the narrow list without clipping the action"
	open := testPRView("team/alpha", 1)
	open.Title, open.Author = "Alpha open PR", "alice"

	pendingView := testPRView("team/alpha", 2)
	pendingView.Title, pendingView.Author = "Alpha pending PR", "carol"
	pendingDraft := draft("alpha-pending")
	pendingDraft.Owner, pendingDraft.Repo, pendingDraft.Number, pendingDraft.HeadSHA = "team", "alpha", 2, "head"
	pendingDraft.Title = pendingView.Title

	failed := errorPRView("other/beta", 3, "beta-fail")
	failed.Title, failed.Author = "Beta failed PR", "bob"
	failed.Last.ErrorClass = policy.ErrClassProviderRejected

	long := testPRView(longRepo, 42)
	long.Title, long.Author = longTitle, "dave"
	longDraft := draft("long-pending")
	owner, repo, _ := strings.Cut(longRepo, "/")
	longDraft.Owner, longDraft.Repo, longDraft.Number, longDraft.HeadSHA = owner, repo, 42, "head"
	longDraft.Title = longTitle

	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{open, pendingView, failed, long},
		drafts: []store.Draft{pendingDraft, longDraft},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, f, longRepo, longTitle
}

// TestUIInboxListAndFilters covers the Inbox/All PRs switch, combined search
// and status filters with a shared hit count, fallback selection, and compact
// return state.
func TestUIInboxListAndFilters(t *testing.T) {
	m, _, longRepo, longTitle := uiInboxListModel(t)
	v := ui.NewTester(m.View, 1180, 760)
	if m.WBMode() != wbModeInbox {
		t.Fatalf("default mode = %d, want inbox", m.WBMode())
	}
	if !v.HasText(fmt.Sprintf(m.Text("wbModeInbox"), 3)) {
		t.Fatalf("inbox count does not match actionable PRs: %q", v.Texts())
	}
	if err := v.Click(m.Text("wbModePRs")); err != nil {
		t.Fatal(err)
	}
	if m.WBMode() != wbModePRs || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 4, 4)) {
		t.Fatalf("All PRs did not show the full list or count: %q", v.Texts())
	}

	query := func(q string) {
		t.Helper()
		clickTestFieldPlaceholder(t, v, m.Text("searchPR"))
		v.Type(q)
	}
	clear := func() {
		t.Helper()
		if err := v.Click(m.Text("clearFilters")); err != nil {
			t.Fatal(err)
		}
	}
	query("team/alpha")
	if !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 2, 4)) || !v.HasText("Alpha open PR") || !v.HasText("Alpha pending PR") || v.HasText(longTitle) {
		t.Fatalf("repo search did not filter the visible rows and count: %q", v.Texts())
	}
	clear()
	if m.searchQuery != "" || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 4, 4)) || !v.HasText(longTitle) {
		t.Fatalf("clearing search did not restore the full list: %q", v.Texts())
	}

	query("bob")
	if !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 1, 4)) || !v.HasText("Beta failed PR") {
		t.Fatalf("author search failed: %q", v.Texts())
	}
	clear()
	query("#42")
	if !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 1, 4)) || !v.HasText(longTitle) {
		t.Fatalf("number search failed: %q", v.Texts())
	}
	clear()

	query("team/")
	if err := v.Click(m.Text("filterPending")); err != nil {
		t.Fatal(err)
	}
	if m.filterTab != pendingPRFilter || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 1, 4)) ||
		!v.HasText("Alpha pending PR") || v.HasText("Alpha open PR") {
		t.Fatalf("combined repo and status filter did not match the rows: %q", v.Texts())
	}
	clear()
	if m.searchQuery != "" || m.filterTab != 0 || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 4, 4)) {
		t.Fatalf("clear did not reset both query and status: query=%q tab=%d texts=%q", m.searchQuery, m.filterTab, v.Texts())
	}

	if err := v.Click(m.Text("filterPending")); err != nil {
		t.Fatal(err)
	}
	if !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 2, 4)) {
		t.Fatalf("pending filter count does not match its rows: %q", v.Texts())
	}
	v.Advance(300 * time.Millisecond)
	if err := v.Click(m.Text("filterAll")); err != nil {
		t.Fatal(err)
	}
	if m.filterTab != 0 || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 4, 4)) {
		t.Fatalf("All tab did not restore the full list: %q", v.Texts())
	}

	// A filtered-out selection follows selectedItem's first-visible fallback.
	m.Select(longRepo, 42)
	v.Frame()
	if err := v.Click(m.Text("filterError")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if repo, number := m.Selection(); repo != "other/beta" || number != 3 {
		t.Fatalf("filter fallback selected %s#%d, want the first visible failure", repo, number)
	}

	// Notification detail is the exception: filtering it out keeps its target.
	if err := v.Click(m.Text("clearFilters")); err != nil {
		t.Fatal(err)
	}
	m.Select("team/alpha", 1)
	m.mu.Lock()
	m.notification = &notificationDetail{repo: longRepo, number: 42, loading: true}
	m.mu.Unlock()
	if err := v.Click(m.Text("filterError")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if repo, number := m.Selection(); repo != "team/alpha" || number != 1 {
		t.Fatalf("notification filter fallback reselected %s#%d", repo, number)
	}
	if target := m.notificationView(); target == nil || target.repo != longRepo || target.number != 42 {
		t.Fatalf("filter change dropped the notification target: %+v", target)
	}
	if !v.HasText(prRef(longRepo, 42)) {
		t.Fatalf("notification detail was replaced by the filtered PR: %q", v.Texts())
	}
}

func TestUIInboxCompactReturnsToFilteredList(t *testing.T) {
	m, _, _, _ := uiInboxListModel(t)
	m.SetWBMode(wbModePRs)
	v := ui.NewTester(m.View, 480, 750)
	clickTestFieldPlaceholder(t, v, m.Text("searchPR"))
	v.Type("team")
	if err := v.Click(m.Text("filterPending")); err != nil {
		t.Fatal(err)
	}
	if m.searchQuery != "team" || m.filterTab != pendingPRFilter || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 1, 4)) {
		t.Fatalf("compact filters did not apply: query=%q tab=%d texts=%q", m.searchQuery, m.filterTab, v.Texts())
	}
	if err := v.Click("Alpha pending PR"); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if !m.compactDetail || !v.HasText(m.Text("backToList")) {
		t.Fatalf("compact row did not open its detail: %q", v.Texts())
	}
	if err := v.Click(m.Text("backToList")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.compactDetail || m.WBMode() != wbModePRs || m.searchQuery != "team" || m.filterTab != pendingPRFilter ||
		!v.HasText("Alpha pending PR") || !v.HasText(fmt.Sprintf(m.Text("prFilterCount"), 1, 4)) {
		t.Fatalf("back did not restore the source list and query: mode=%d query=%q tab=%d texts=%q",
			m.WBMode(), m.searchQuery, m.filterTab, v.Texts())
	}
}

func TestUIInboxNarrowRowsKeepTextInsideWindow(t *testing.T) {
	m, _, longRepo, longTitle := uiInboxListModel(t)
	v := ui.NewTester(m.View, 360, 550)
	if err := v.Click(m.Text("wbModePRs")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	for _, text := range []string{longRepo, longTitle} {
		rect, ok := v.Find(text)
		if !ok {
			t.Fatalf("narrow row missing %q: %q", text, v.Texts())
		}
		if rect.X < -0.5 || rect.X+rect.W > 360.5 {
			t.Fatalf("narrow row %q overflows its window: %+v", text, rect)
		}
	}
	if _, ok := v.Find(longRepo); !ok {
		t.Fatalf("long repository name was dropped: %q", v.Texts())
	}
}
