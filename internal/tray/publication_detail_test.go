package tray

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

// Every temporary read hold and every new eligibility reason renders a real
// sentence in all three languages instead of the unknown placeholder.
func TestPublicationHoldReasonsAreLocalized(t *testing.T) {
	readCodes := []string{
		"github_read_server", "github_read_rate_limit", "github_read_timeout",
		"github_read_transport", "github_read_permit", "github_read_permission",
		"github_read_canceled",
	}
	eligibilityCodes := map[string]string{
		engine.ReasonCanceledHead:      "pubReason_canceled_head",
		engine.ReasonAccountChanged:    "pubReason_account_changed",
		engine.ReasonAccountUnverified: "pubReason_account_unverified",
		engine.ReasonDraftBusy:         "pubReason_draft_busy",
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		for _, code := range readCodes {
			text := m.publicationReasonText(code)
			if text == "" || text == m.Text("serviceUnknownVersion") {
				t.Fatalf("%s %s = %q, want a localized reason", lang, code, text)
			}
		}
		// A kind neither layer knows still renders the generic wait text.
		if got := m.publicationReasonText("github_read_future_kind"); got != m.Text("pubReason_read_wait") {
			t.Fatalf("%s unknown read kind = %q, want the wait text", lang, got)
		}
		for code, key := range eligibilityCodes {
			if got, want := m.publicationReasonText(code), m.Text(key); got != want {
				t.Fatalf("%s %s = %q, want %q", lang, code, got, want)
			}
		}
		for _, key := range []string{"autoPostRetryAt", "autoPostRetryPending", "autoPostNoRetry", "autoPostNextOptional", "autoPostNextManual"} {
			if strings.TrimSpace(m.Text(key)) == "" {
				t.Fatalf("%s is missing %s", lang, key)
			}
		}
	}
}

// The publisher names the account on its own deferral, and a detail view shows
// the retry plan next to the reason.
func TestDeferredPublicationRendersRetryPlan(t *testing.T) {
	retryAt := time.Date(2026, 12, 22, 20, 5, 0, 0, time.UTC)
	attempt := engine.AttemptView{
		Trigger: "watch",
		Publish: &state.Publication{
			Status: engine.PublicationDeferred, Reason: "github_read_server", RetryAt: retryAt,
		},
	}
	if got := attempt.Publish.Status; got != engine.PublicationDeferred {
		t.Fatalf("publication status = %q", got)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		reason := m.publicationReasonText(attempt.Publish.Reason)
		if strings.Contains(reason, "github_read") || reason == m.Text("serviceUnknownVersion") {
			t.Fatalf("%s reason = %q, want a localized sentence", lang, reason)
		}
		retry := retryAt.Local().Format("01-02 15:04")
		line := fmt.Sprintf(m.Text("autoPostRetryAt"), retry)
		if !strings.Contains(line, retry) || strings.Contains(line, "%!") {
			t.Fatalf("%s retry line = %q, want the formatted time", lang, line)
		}
	}
}

// A pull request outside the newest page still has its own history: the detail
// asks the local API for it once and replaces the page records.
func TestDetailAttemptsLoadsPerPRHistory(t *testing.T) {
	pr := testPRView("o/r", 7)
	newest := testAttempt("page-newest", "o/r", 7, state.OutcomeSucceeded)
	pr.Last = &newest
	older := testAttempt("older-record", "o/r", 7, state.OutcomeFailed)
	f := &detailHistoryClient{
		fakeClient: &fakeClient{
			status:   api.Status{Language: "zh"},
			prs:      []engine.PRView{pr},
			attempts: []engine.AttemptView{newest},
		},
		history: []engine.AttemptView{newest, older},
	}
	m := NewModel(f)
	item := PRItem{Repo: "o/r", Number: 7, HeadSHA: pr.Head, View: pr, Attempts: []engine.AttemptView{newest}}

	// The first frame keeps the page records while the scoped read starts.
	if got := m.detailAttemptsFor(item); len(got) != 1 || got[0].ID != newest.ID {
		t.Fatalf("first detail history = %+v, want the page record", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := m.detailAttemptsFor(item); len(got) == 2 {
			if got[0].ID != newest.ID || got[1].ID != older.ID {
				t.Fatalf("detail history order = %+v", got)
			}
			m.mu.Lock()
			loading := m.detailAttemptsLoad["o/r#7"]
			m.mu.Unlock()
			if loading {
				t.Fatal("detail history stayed marked as loading")
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the per-PR history never reached the detail")
}

type detailHistoryClient struct {
	*fakeClient
	history []engine.AttemptView
}

func (c *detailHistoryClient) PRAttempts(context.Context, state.PRKey, int) ([]engine.AttemptView, error) {
	return c.history, nil
}
