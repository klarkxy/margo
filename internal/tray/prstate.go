package tray

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// prKind is the one state a pull request shows in the window. Every page
// uses this vocabulary.
type prKind string

const (
	kindSkipped prKind = "skipped"
	kindQueued  prKind = "queued"
	kindCI      prKind = "ci"
	kindRunning prKind = "running"
	kindDraft   prKind = "draft"
	kindDone    prKind = "done"
	kindFailed  prKind = "failed"
	kindClosed  prKind = "closed"
)

type attnReason string

const (
	attnNone       attnReason = ""
	attnFailed     attnReason = "failed"
	attnPublishErr attnReason = "publish"
	attnDraft      attnReason = "draft"
	attnReconcile  attnReason = "reconcile"
	attnVerify     attnReason = "verify"
	attnBlocked    attnReason = "blocked"
)

// PRItem is a pull request with its derived display state.
type PRItem struct {
	Key        string // lower-case owner/repo#number
	Repo       string
	Number     int
	Title      string
	URL        string
	Author     string
	View       engine.PRView
	Draft      *store.DraftSummary // the active draft for the current head, if any
	Kind       prKind
	Attention  attnReason
	Activity   time.Time
	Reason     string
	Historical bool
}

func prKey(repo string, number int) string {
	return strings.ToLower(repo) + "#" + fmt.Sprint(number)
}

func prRef(repo string, number int) string { return fmt.Sprintf("%s#%d", repo, number) }

func isReplyDraft(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "reply-")
}

func classifyPRs(prs []engine.PRView, drafts []store.DraftSummary) []PRItem {
	rows := make([]api.WorkbenchPull, len(prs))
	for i, v := range prs {
		rows[i].PRView = v
	}
	return inbox(rows, drafts)
}

// Only reinterpret known older API v3 classifications. A newer service
// may use the same state and attention for a different reason.
func legacyReviewState(reason policy.Reason, r api.ReviewState) bool {
	switch reason {
	case policy.ReasonAccessBlocked:
		return r.Attention == "verify" || r.State == "skipped" && r.Attention == "blocked"
	case policy.ReasonQuotaHour, policy.ReasonQuotaDay, policy.ReasonTokenBudgetGlobal, policy.ReasonTokenBudgetRepo, policy.ReasonRuleSkip:
		return r.State == "skipped" && r.Attention == "blocked"
	}
	return false
}

func inbox(rows []api.WorkbenchPull, drafts []store.DraftSummary) []PRItem {
	byPR := make(map[state.PRKey][]store.DraftSummary)
	for _, d := range drafts {
		if d.ID != "" && d.Owner != "" && d.Repo != "" && d.Number > 0 && !isReplyDraft(d.ID) {
			k := state.NewPRKey(d.Owner, d.Repo, d.Number)
			byPR[k] = append(byPR[k], d)
		}
	}
	items := make([]PRItem, 0, len(rows))
	add := func(v engine.PRView, r api.ReviewState, d *store.DraftSummary) {
		if r.State == "" || d != nil || r.DraftID != "" || legacyReviewState(v.Reason, r) {
			r = api.DescribePull(v, d)
		}
		repo := v.Key.FullName()
		it := PRItem{Key: prKey(repo, v.Key.Number), Repo: repo, Number: v.Key.Number, Title: v.Title,
			Author: v.Author, View: v, Draft: d, Kind: prKind(r.State), Attention: attnReason(r.Attention), Reason: r.Reason,
			URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, v.Key.Number), Activity: activityTime(v, d)}
		items = append(items, it)
	}
	for _, row := range rows {
		v := row.PRView
		add(v, row.Review, api.ReviewDraft(v, byPR[v.Key]))
		delete(byPR, v.Key)
	}
	for key, ds := range byPR {
		v := engine.PRView{Key: key}
		if d := api.ReviewDraft(v, ds); d != nil && store.NeedsDraftAttention(d.Status, d.HasPublishIntent) {
			v.Title = d.Title
			add(v, api.ReviewState{}, d)
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].Activity.Equal(items[j].Activity) {
			return items[i].Activity.After(items[j].Activity)
		}
		return items[i].Key < items[j].Key
	})
	return items
}

func attemptTime(a *engine.AttemptView) time.Time {
	if a == nil {
		return time.Time{}
	}
	if !a.FinishedAt.IsZero() {
		return a.FinishedAt
	}
	if a.StageAt.After(a.StartedAt) {
		return a.StageAt
	}
	return a.StartedAt
}

func activityTime(v engine.PRView, d *store.DraftSummary) time.Time {
	var best time.Time
	consider := func(t time.Time) {
		if t.After(best) {
			best = t
		}
	}
	consider(attemptTime(v.Running))
	consider(attemptTime(v.Last))
	if v.Current != nil {
		consider(attemptTime(v.Current.Latest))
		consider(attemptTime(v.Current.LastFailure))
	}
	if v.Request != nil {
		consider(v.Request.RequestedAt)
	}
	if d != nil {
		consider(d.PostedAt)
		consider(d.CreatedAt)
	}
	if best.IsZero() {
		best = v.At
	}
	return best
}

// failureAttempt is the attempt that explains a failed state.
func (it PRItem) failureAttempt() *engine.AttemptView {
	if c := it.View.Current; c != nil {
		if c.LastFailure != nil {
			return c.LastFailure
		}
		if c.Latest != nil && (c.Latest.Outcome == state.OutcomeFailed || c.Latest.Outcome == state.OutcomeTimedOut) {
			return c.Latest
		}
	}
	if it.View.Last != nil && (it.View.Last.Outcome == state.OutcomeFailed || it.View.Last.Outcome == state.OutcomeTimedOut) {
		return it.View.Last
	}
	return nil
}

// findingTotal counts a draft's findings.
func findingTotal(d *store.DraftSummary) int {
	if d == nil {
		return 0
	}
	total := 0
	for _, n := range d.FindingCounts {
		total += n
	}
	if total == 0 {
		total = d.PostableCount
	}
	return total
}

// Events -------------------------------------------------------------------

// Event is something worth a desktop notification.
type Event interface{ pr() (string, int) }

// EventDraftReady: a review finished and its draft waits to be published.
type EventDraftReady struct {
	Repo     string
	Number   int
	DraftID  string
	Findings int
}

// EventDraftPosted: a review was published to GitHub.
type EventDraftPosted struct {
	Partial  bool
	Repo     string
	Number   int
	DraftID  string
	Findings int
}

// EventReviewError: a review or its publication failed.
type EventReviewError struct {
	Repo      string
	Number    int
	AttemptID string
	Publish   bool
}

func (e EventDraftReady) pr() (string, int)  { return e.Repo, e.Number }
func (e EventDraftPosted) pr() (string, int) { return e.Repo, e.Number }
func (e EventReviewError) pr() (string, int) { return e.Repo, e.Number }

// notifyTracker remembers what was already announced. The first observation
// only records the current state, so starting the window announces nothing.
type notifyTracker struct {
	seeded bool
	open   map[string]bool
	posted map[string]bool
	failed map[string]bool
}

func (n *notifyTracker) observe(items []PRItem, drafts []store.DraftSummary) []Event {
	if n.open == nil {
		n.open, n.posted, n.failed = map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	var events []Event
	for _, d := range drafts {
		if d.ID == "" || isReplyDraft(d.ID) {
			continue
		}
		repo := d.Owner + "/" + d.Repo
		ds := d
		switch {
		case d.Status == store.DraftOpen && !d.Posting && !d.HasPublishIntent:
			if !n.open[d.ID] {
				n.open[d.ID] = true
				if n.seeded {
					events = append(events, EventDraftReady{Repo: repo, Number: d.Number, DraftID: d.ID, Findings: findingTotal(&ds)})
				}
			}
		case d.Status == store.DraftPosted:
			if !n.posted[d.ID] {
				n.posted[d.ID] = true
				if n.seeded {
					events = append(events, EventDraftPosted{Repo: repo, Number: d.Number, DraftID: d.ID, Findings: findingTotal(&ds), Partial: d.PostedPartial})
				}
			}
		}
	}
	for _, it := range items {
		if it.Attention != attnFailed && it.Attention != attnPublishErr {
			continue
		}
		id := it.Key
		if a := it.failureAttempt(); a != nil && a.ID != "" {
			id = a.ID
		}
		if n.failed[id] {
			continue
		}
		n.failed[id] = true
		if n.seeded {
			events = append(events, EventReviewError{Repo: it.Repo, Number: it.Number, AttemptID: id, Publish: it.Attention == attnPublishErr})
		}
	}
	n.seeded = true
	return events
}

// NotificationText renders an event as a notification.
func NotificationText(language string, event Event) (title, body, id string) {
	lang := normalizeLanguage(language)
	switch e := event.(type) {
	case EventDraftReady:
		ref := prRef(e.Repo, e.Number)
		if e.Findings == 0 {
			return "Margo", trf(lang, "notify.ready0", ref), "draft:" + e.DraftID
		}
		return "Margo", trf(lang, "notify.ready", ref, e.Findings), "draft:" + e.DraftID
	case EventDraftPosted:
		ref := prRef(e.Repo, e.Number)
		if e.Partial {
			return "Margo", trf(lang, "notify.partial", ref), "posted:" + e.DraftID
		}
		if e.Findings == 0 {
			return "Margo", trf(lang, "notify.posted0", ref), "posted:" + e.DraftID
		}
		return "Margo", trf(lang, "notify.posted", ref, e.Findings), "posted:" + e.DraftID
	case EventReviewError:
		key := "notify.failed"
		if e.Publish {
			key = "notify.publishFailed"
		}
		return "Margo", trf(lang, key, prRef(e.Repo, e.Number)), "error:" + e.AttemptID
	}
	return "Margo", "", ""
}
