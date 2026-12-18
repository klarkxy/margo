package tray

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type notificationClient struct {
	*fakeClient
	draft          store.Draft
	attempt        engine.AttemptView
	err            error
	previewCalls   [][]string
	attemptLookups []string
}

func (c *notificationClient) DraftPreview(_ context.Context, id string, drop []string) (store.Draft, string, error) {
	if id == c.draft.ID {
		c.previewDrops = append([]string(nil), drop...)
		c.previewCalls = append(c.previewCalls, slices.Clone(drop))
		return c.draft, "exact draft preview", nil
	}
	return store.Draft{}, "", c.err
}

func (c *notificationClient) Attempt(_ context.Context, id string) (engine.AttemptView, error) {
	c.attemptLookups = append(c.attemptLookups, id)
	if id == c.attempt.ID && c.attempt.ID != "" {
		return c.attempt, nil
	}
	if c.err != nil {
		return engine.AttemptView{}, c.err
	}
	return engine.AttemptView{}, &api.Error{Status: http.StatusNotFound, Message: "attempt not found"}
}

func openTestNotification(t *testing.T, m *Model, event Event) *notificationDetail {
	t.Helper()
	m.SetActivePage(PageConfig)
	m.SetWBMode(wbModeJobs)
	done := make(chan struct{}, 1)
	// The inbox may redraw independently as provider status arrives. Coalesce
	// those requests just like the application; never block the UI goroutine.
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	m.OpenNotification(t.Context(), event)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("notification lookup did not complete")
	}
	if repo, number := m.Selection(); repo != "o/r" || number != 7 || m.ActivePage() != PageWorkbench || (m.WBMode() != wbModeInbox && m.WBMode() != wbModePRs) {
		t.Fatalf("notification did not navigate to target PR: %s#%d, page=%d, mode=%d", repo, number, m.ActivePage(), m.WBMode())
	}
	result := m.notificationView()
	if result == nil || result.loading {
		t.Fatalf("notification detail = %+v; want completed lookup", result)
	}
	return result
}

func TestNotificationDeepLinksToExactObject(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event Event
	}{
		{"ready draft", EventDraftReady{Repo: "O/R", Number: 7, DraftID: "older"}},
		{"posted draft", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "older"}},
		{"old attempt", EventReviewError{Repo: "o/r", Number: 7, AttemptID: "a1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			older := draft("older")
			if _, posted := tc.event.(EventDraftPosted); posted {
				older.Status = store.DraftPosted
				older.Posted = &store.PostRecord{HTMLURL: "https://github.com/o/r/pull/7#pullrequestreview-1"}
			}
			f := &notificationClient{
				fakeClient: &fakeClient{
					drafts:   []store.Draft{draft("newer")},
					attempts: []engine.AttemptView{testAttempt("a2", "o/r", 7, state.OutcomeSucceeded), testAttempt("a1", "o/r", 7, state.OutcomeFailed)},
					prs:      []engine.PRView{{Key: state.NewPRKey("o", "r", 8), Tracked: true, State: "open", Title: "other PR"}},
				},
				draft:   older,
				attempt: testAttempt("a1", "o/r", 7, state.OutcomeFailed),
			}
			m := NewModel(f)
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.searchQuery = "other PR"
			target := openTestNotification(t, m, tc.event)
			if target.notice != "" {
				t.Fatalf("unexpected fallback notice: %s", target.notice)
			}
			if _, attempt := tc.event.(EventReviewError); attempt {
				if target.attempt == nil || target.attempt.ID != "a1" {
					t.Fatalf("target job = %+v; want older job", target.attempt)
				}
			} else if target.draft == nil || target.draft.ID != older.ID || target.draft.Status != older.Status || target.preview != "exact draft preview" {
				t.Fatalf("target draft = %+v; want exact older draft and preview", target)
			}
			_ = ui.Render(m.View, 1180, 760, 1)
			m.showNotificationPR(target)
			_ = ui.Render(m.View, 1180, 760, 1)
			if repo, number := m.Selection(); repo != "o/r" || number != 7 {
				t.Fatalf("filtered results replaced the target PR with %s#%d", repo, number)
			}
			m.Select("o/r", 8)
			if target := m.notificationView(); target != nil {
				t.Fatalf("normal selection kept notification focus: %+v", target)
			}
		})
	}
}

func TestNotificationFallbackKeepsExactPR(t *testing.T) {
	for _, tc := range []struct {
		status int
		notice string
	}{
		{http.StatusNotFound, "notificationMissing"},
		{http.StatusServiceUnavailable, "notificationLoadFailed"},
	} {
		f := &notificationClient{
			fakeClient: &fakeClient{prs: []engine.PRView{{Key: state.NewPRKey("o", "r", 8), Tracked: true, State: "open"}}},
			err:        &api.Error{Status: tc.status},
		}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		target := openTestNotification(t, m, EventDraftReady{Repo: "o/r", Number: 7, DraftID: "missing"})
		if target.notice != tc.notice || target.draft != nil || target.attempt != nil {
			t.Fatalf("fallback = %+v; want notice %s", target, tc.notice)
		}
		_ = ui.Render(m.View, 1180, 760, 1)
		if repo, number := m.Selection(); repo != "o/r" || number != 7 {
			t.Fatalf("fallback selected unrelated PR %s#%d", repo, number)
		}
	}
}

func TestNotificationDraftShowsUnpublishedFindingDetails(t *testing.T) {
	m := NewModel(&fakeClient{})
	d := draft("older")
	d.Status = store.DraftPosted
	d.Posted = &store.PostRecord{Dropped: []string{"b"}}
	d.Findings = []finding.Finding{
		{ID: "b", Kind: finding.KindBug, Title: "Dropped bug", Scenario: "Dropped bug scenario"},
		{ID: "i", Kind: finding.KindInvestigate, Title: "Investigation", Evidence: []finding.Ref{{Note: "Investigation evidence"}}},
		{ID: "k", Kind: finding.KindBug, Title: "Kept bug"},
	}
	m.SetExpanded(findingExpandKey(d.ID, "b"), true)
	m.SetExpanded(findingExpandKey(d.ID, "i"), true)
	m.SetDropped(d.ID, "k", true)
	tt := ui.NewTester(func(c *ui.Context) {
		m.notificationObject(c, &notificationDetail{repo: "o/r", number: 7, draft: &d, preview: "Not posted:\n- b: dropped\n- i: investigate"})
	}, 1180, 760)
	for _, detail := range []string{"Dropped bug scenario", "Investigation evidence"} {
		if _, ok := tt.Find(detail); !ok {
			t.Errorf("focused draft is missing %q", detail)
		}
	}
	if _, ok := tt.AccessByRole(ui.RoleCheckBox, m.Text("publish")); ok {
		t.Error("focused draft exposes a publish-toggle action")
	}
	skipped := m.Text("skippedBtn")
	count := 0
	for _, label := range tt.Texts() {
		if label == skipped {
			count++
		}
	}
	if count != 1 || !tt.HasText(m.Text("localOnly")) {
		t.Errorf("want one dropped bug and a separate local investigation, got %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, skipped); ok {
		t.Error("focused draft exposes a clickable skipped marker")
	}
}

func TestNotificationOpenDraftShowsLocalSkip(t *testing.T) {
	m := NewModel(&fakeClient{})
	d := draft("open")
	d.Findings = []finding.Finding{{ID: "b", Kind: finding.KindBug, Title: "Locally skipped bug"}}
	m.SetDropped(d.ID, "b", true)
	tt := ui.NewTester(func(c *ui.Context) {
		m.notificationObject(c, &notificationDetail{repo: "o/r", number: 7, draft: &d})
	}, 1180, 760)
	skipped := m.Text("skippedBtn")
	if _, ok := tt.Find(skipped); !ok {
		t.Fatal("open draft notification did not show the local skip")
	}
	if _, ok := tt.AccessByRole(ui.RoleButton, skipped); ok {
		t.Error("open draft notification exposes a clickable skipped marker")
	}
}

func TestNotificationPreviewUsesLocalSkipsOnlyBeforePosting(t *testing.T) {
	for _, tc := range []struct {
		name   string
		posted *store.PostRecord
		drops  []string
	}{
		{name: "open", drops: []string{"b"}},
		{name: "posted since ready notification", posted: &store.PostRecord{Dropped: []string{"s"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := draft("notified")
			if tc.posted != nil {
				d.Posted, d.Status = tc.posted, store.DraftPosted
			}
			f := &notificationClient{fakeClient: &fakeClient{}, draft: d}
			m := NewModel(f)
			m.SetDropped(d.ID, "b", true)
			target := openTestNotification(t, m, EventDraftReady{Repo: "o/r", Number: 7, DraftID: d.ID})
			if target.draft == nil {
				t.Fatalf("open notification did not load draft: %+v", target)
			}
			if !slices.Equal(f.previewDrops, tc.drops) {
				t.Errorf("preview requested drops %v, want %v", f.previewDrops, tc.drops)
			}
		})
	}
}

func TestNotificationDraftUsesSavedExclusions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		intent     *store.PublishIntent
		posted     *store.PostRecord
		retryDrops []string
		localDrops []string
		wantCalls  int
		wantSkip   bool
	}{
		{name: "pending intent", intent: &store.PublishIntent{Dropped: []string{"b"}}, localDrops: []string{"s"}, wantCalls: 1, wantSkip: true},
		{name: "intent takes precedence over receipt", intent: &store.PublishIntent{Dropped: []string{"b"}}, posted: &store.PostRecord{}, wantCalls: 1, wantSkip: true},
		{name: "saved retry defaults", retryDrops: []string{"b"}, wantCalls: 1, wantSkip: true},
		{name: "local keep overrides retry defaults", retryDrops: []string{"b"}, localDrops: []string{}, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := draft("notified")
			d.Findings = []finding.Finding{{ID: "b", Kind: finding.KindBug, Title: "Review finding"}}
			d.PublishIntent, d.Posted, d.RetryDrops = tc.intent, tc.posted, tc.retryDrops
			f := &notificationClient{fakeClient: &fakeClient{}, draft: d}
			m := NewModel(f)
			if tc.localDrops != nil {
				m.SetDropped(d.ID, "b", false)
				for _, id := range tc.localDrops {
					m.SetDropped(d.ID, id, true)
				}
			}
			target := openTestNotification(t, m, EventDraftReady{Repo: "o/r", Number: 7, DraftID: d.ID})
			if target.draft == nil {
				t.Fatalf("open notification did not load draft: %+v", target)
			}
			if len(f.previewCalls) != tc.wantCalls || f.previewCalls[0] != nil {
				t.Errorf("preview calls = %#v; want %d starting with no override", f.previewCalls, tc.wantCalls)
			} else if tc.wantCalls == 2 && (f.previewCalls[1] == nil || len(f.previewCalls[1]) != 0) {
				t.Errorf("preview override = %#v; want a non-nil empty slice", f.previewCalls[1])
			}
			tt := ui.NewTester(func(c *ui.Context) {
				m.notificationObject(c, target)
			}, 1180, 760)
			if _, skipped := tt.Find(m.Text("skippedBtn")); skipped != tc.wantSkip {
				t.Errorf("skipped badge shown = %v; want %v", skipped, tc.wantSkip)
			}
		})
	}
}

func TestNotificationAttemptPRShowsGitHubLinkWithoutPullRecord(t *testing.T) {
	attempt := testAttempt("a1", "o/r", 7, state.OutcomeFailed)
	view := testPRView("o/r", 7)
	view.HTMLURL = ""
	view.Last = &attempt
	m := NewModel(&fakeClient{attempts: []engine.AttemptView{attempt}, prs: []engine.PRView{view}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	target := openTestNotification(t, m, EventReviewError{Repo: "o/r", Number: 7, AttemptID: "a1"})
	m.showNotificationPR(target)
	groups := m.Groups()
	item, found := findPRItem(groups, "o/r", 7)
	if !found || item.HTMLURL != "" {
		t.Fatalf("expected an attempt-only PR without a stored URL, got %+v", item)
	}
	tt := ui.NewTester(func(c *ui.Context) {
		m.detail(c, groups, groups)
	}, 1180, 760)
	if _, ok := tt.AccessByRole(ui.RoleLink, m.Text("openGitHub")); !ok {
		t.Error("attempt-only PR is missing its GitHub link")
	}
}

func TestLeavingNotificationFocusRetainsPR(t *testing.T) {
	for _, control := range []string{"filterPending", "wbModeJobs"} {
		t.Run(control, func(t *testing.T) {
			other := draft("different-pr")
			other.Number = 8
			m := NewModel(&fakeClient{status: api.Status{Language: "en"}, drafts: []store.Draft{other}})
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.Select("o/r", 7)
			m.notification = &notificationDetail{repo: "o/r", number: 7, loading: true}
			if control == "filterPending" {
				m.SetWBMode(wbModePRs)
			}
			tt := ui.NewTester(m.View, 1180, 760)
			tab, ok := tt.AccessByRole(ui.RoleTab, m.Text(control))
			if !ok {
				t.Fatalf("missing tab %q", control)
			}
			tt.ClickAt(tab.Bounds.X+tab.Bounds.W/2, tab.Bounds.Y+tab.Bounds.H/2)
			if target := m.notificationView(); target == nil || target.loading || target.number != 7 {
				t.Fatalf("control %q did not exit focus to the target PR: %+v", control, target)
			}
			if repo, number := m.Selection(); repo != "o/r" || number != 7 {
				t.Fatalf("control %q switched selection to %s#%d", control, repo, number)
			}
		})
	}
}

func TestViewNotificationPRRedrawsImmediately(t *testing.T) {
	m := NewModel(&fakeClient{})
	pending := &notificationDetail{repo: "o/r", number: 7, loading: true}
	m.notification = pending
	redraws := 0
	m.Redraw = func() {
		redraws++
		if target := m.notificationView(); target == nil || target.loading || target.number != 7 {
			t.Fatalf("redraw saw %+v; want PR view with no loading state", target)
		}
	}
	m.showNotificationPR(pending)
	if redraws != 1 {
		t.Fatalf("got %d redraws; want 1 without waiting for the lookup", redraws)
	}
}

func TestNotificationAttemptFetchesViaClientOutsideCache(t *testing.T) {
	archived := testAttempt("archived-999", "o/r", 7, state.OutcomeFailed)
	archived.Error = "old error"
	f := &notificationClient{
		fakeClient: &fakeClient{
			attempts: []engine.AttemptView{testAttempt("recent-1", "o/r", 8, state.OutcomeSucceeded)},
		},
		attempt: archived,
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	target := openTestNotification(t, m, EventReviewError{Repo: "o/r", Number: 7, AttemptID: archived.ID})
	if target.attempt == nil || target.attempt.ID != archived.ID || target.notice != "" {
		t.Fatalf("target = %+v, want archived attempt loaded via client.Attempt", target)
	}
	if !slices.Equal(f.attemptLookups, []string{archived.ID}) {
		t.Fatalf("attemptLookups = %v, want [%s]", f.attemptLookups, archived.ID)
	}

	for _, tc := range []struct {
		status int
		notice string
	}{
		{http.StatusNotFound, "notificationMissing"},
		{http.StatusServiceUnavailable, "notificationLoadFailed"},
	} {
		fErr := &notificationClient{
			fakeClient: &fakeClient{},
			err:        &api.Error{Status: tc.status},
		}
		mErr := NewModel(fErr)
		got := openTestNotification(t, mErr, EventReviewError{Repo: "o/r", Number: 7, AttemptID: "missing"})
		if got.notice != tc.notice || got.attempt != nil {
			t.Fatalf("status %d: got %+v, want notice %s", tc.status, got, tc.notice)
		}
	}
}

func TestOpenNotificationChoosesInboxOnlyForAttentionItems(t *testing.T) {
	t.Run("target in inbox", func(t *testing.T) {
		attempt := testAttempt("a1", "o/r", 7, state.OutcomeFailed)
		view := errorPRView("o/r", 7, "a1")
		f := &notificationClient{
			fakeClient: &fakeClient{
				status:   api.Status{Language: "en"},
				prs:      []engine.PRView{view},
				attempts: []engine.AttemptView{attempt},
			},
			attempt: attempt,
		}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		openTestNotification(t, m, EventReviewError{Repo: "o/r", Number: 7, AttemptID: "a1"})
		if m.WBMode() != wbModeInbox {
			t.Fatalf("notification for inbox item opened mode %d, want inbox", m.WBMode())
		}
	})

	t.Run("target outside inbox", func(t *testing.T) {
		f := &notificationClient{fakeClient: &fakeClient{status: api.Status{Language: "en"}}}
		m := NewModel(f)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		openTestNotification(t, m, EventReviewError{Repo: "o/r", Number: 7, AttemptID: "missing"})
		if m.WBMode() != wbModePRs {
			t.Fatalf("notification outside inbox opened mode %d, want all PRs", m.WBMode())
		}
	})
}
