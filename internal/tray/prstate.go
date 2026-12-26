package tray

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// prKind is the one state a pull request shows in the window. Every page
// uses this vocabulary.
type prKind int

const (
	kindSkipped prKind = iota // filtered by rules, scope, size or quota
	kindQueued                // waiting for a slot, a retry, GitHub or verification
	kindCI                    // waiting for CI
	kindRunning               // reviewing or publishing now
	kindDraft                 // a draft waits to be published
	kindDone                  // reviewed for the current head
	kindFailed                // automatic retries stopped
	kindClosed                // closed or merged
)

// attnReason says why a pull request needs the user. attnNone means it does not.
type attnReason int

const (
	attnNone       attnReason = iota
	attnFailed                // the review failed and retries stopped
	attnPublishErr            // publishing failed
	attnDraft                 // a draft waits to be published
	attnReconcile             // a publish attempt must be checked before anything else
)

// PRItem is a pull request with its derived display state.
type PRItem struct {
	Key       string // lower-case owner/repo#number
	Repo      string
	Number    int
	Title     string
	URL       string
	Author    string
	View      engine.PRView
	Draft     *store.DraftSummary // the active draft for the current head, if any
	Kind      prKind
	Attention attnReason
	Activity  time.Time
}

func prKey(repo string, number int) string {
	return strings.ToLower(repo) + "#" + fmt.Sprint(number)
}

func prRef(repo string, number int) string { return fmt.Sprintf("%s#%d", repo, number) }

func isReplyDraft(id string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(id)), "reply-")
}

func activeDraft(d store.DraftSummary) bool {
	return !isReplyDraft(d.ID) && d.Status != store.DraftDiscarded && d.Status != store.DraftStale
}

// classifyPRs derives display state for every pull request.
func classifyPRs(prs []engine.PRView, drafts []store.DraftSummary) []PRItem {
	byID := make(map[string]store.DraftSummary, len(drafts))
	byPR := make(map[string][]store.DraftSummary)
	for _, d := range drafts {
		if d.ID != "" {
			byID[d.ID] = d
		}
		if d.Owner != "" && d.Repo != "" && d.Number > 0 && activeDraft(d) {
			k := prKey(d.Owner+"/"+d.Repo, d.Number)
			byPR[k] = append(byPR[k], d)
		}
	}
	items := make([]PRItem, 0, len(prs))
	for _, v := range prs {
		items = append(items, classifyPR(v, byID, byPR))
	}
	sort.SliceStable(items, func(i, j int) bool {
		if !items[i].Activity.Equal(items[j].Activity) {
			return items[i].Activity.After(items[j].Activity)
		}
		if items[i].Repo != items[j].Repo {
			return strings.ToLower(items[i].Repo) < strings.ToLower(items[j].Repo)
		}
		return items[i].Number > items[j].Number
	})
	return items
}

func classifyPR(v engine.PRView, byID map[string]store.DraftSummary, byPR map[string][]store.DraftSummary) PRItem {
	repo := v.Key.FullName()
	it := PRItem{
		Key:    prKey(repo, v.Key.Number),
		Repo:   repo,
		Number: v.Key.Number,
		Title:  v.Title,
		URL:    v.HTMLURL,
		Author: v.Author,
		View:   v,
	}
	if it.URL == "" {
		it.URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, v.Key.Number)
	}
	if d, ok := currentDraft(v, byID, byPR); ok {
		it.Draft = &d
	}
	st := ""
	if v.Current != nil {
		st = v.Current.State
	}
	closed := v.State == "closed" || v.Reason == policy.ReasonClosed
	publishing := v.Publishing || it.Draft != nil && it.Draft.Posting
	switch {
	case st == "running" || publishing:
		it.Kind = kindRunning
	case it.Draft != nil && it.Draft.HasPublishIntent:
		it.Kind, it.Attention = kindDraft, attnReconcile
	case closed:
		it.Kind = kindClosed
	case st == "publish":
		it.Kind, it.Attention = kindFailed, attnPublishErr
	case st == "failed":
		it.Kind, it.Attention = kindFailed, attnFailed
	case it.Draft != nil && it.Draft.Status == store.DraftOpen:
		it.Kind, it.Attention = kindDraft, attnDraft
	case st == "ci":
		it.Kind = kindCI
	case st == "candidate" || st == "retry" || st == "verify" || st == "github":
		it.Kind = kindQueued
	case st == "done":
		it.Kind = kindDone
	case it.Draft != nil && it.Draft.Status == store.DraftPosted:
		it.Kind = kindDone
	default:
		it.Kind = kindSkipped
	}
	it.Activity = activityTime(v, it.Draft)
	return it
}

func headMatches(v engine.PRView, d store.DraftSummary) bool {
	return v.Head == "" || d.HeadSHA == "" || strings.EqualFold(d.HeadSHA, v.Head)
}

// currentDraft finds the active draft for the pull request's current head:
// the one the latest attempt produced, else the newest one for that head.
func currentDraft(v engine.PRView, byID map[string]store.DraftSummary, byPR map[string][]store.DraftSummary) (store.DraftSummary, bool) {
	try := func(id string) (store.DraftSummary, bool) {
		if id == "" || isReplyDraft(id) {
			return store.DraftSummary{}, false
		}
		d, ok := byID[id]
		if !ok || !activeDraft(d) || !headMatches(v, d) {
			return store.DraftSummary{}, false
		}
		return d, true
	}
	if v.Current != nil && v.Current.Latest != nil {
		if d, ok := try(v.Current.Latest.DraftID); ok {
			return d, true
		}
	}
	if v.Last != nil && (v.Head == "" || strings.EqualFold(v.Last.Head, v.Head)) {
		if d, ok := try(v.Last.DraftID); ok {
			return d, true
		}
	}
	var best store.DraftSummary
	found := false
	for _, d := range byPR[prKey(v.Key.FullName(), v.Key.Number)] {
		if !headMatches(v, d) {
			continue
		}
		if !found || d.CreatedAt.After(best.CreatedAt) {
			best, found = d, true
		}
	}
	return best, found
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
					events = append(events, EventDraftPosted{Repo: repo, Number: d.Number, DraftID: d.ID, Findings: findingTotal(&ds)})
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
