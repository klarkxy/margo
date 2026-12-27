package tray

import (
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// The book and journal are shared locally. A journal login identifies the
// reviewer even for a manual review outside discovery. For records predating
// attribution, use the verified inventory where the service provides one.
// An open_work row alone can come entirely from a previous account.
type reviewScope struct {
	login string
	repos map[string]bool
}

func (s *Snapshot) reviewScope() reviewScope {
	scope := reviewScope{login: s.login()}
	inv := s.Inventory
	if !s.Status.Workbench || !s.InventoryLoaded || inv.InventoryVersion == "" || inv.Login == "" || inv.Repos == nil || !sameLogin(inv.Login, scope.login) {
		return scope
	}
	scope.repos = make(map[string]bool, len(inv.Repos))
	for _, r := range inv.Repos {
		switch r.ReadPulls {
		case string(gh.AccessNoAccess), string(gh.AccessPending):
			continue
		case string(gh.AccessAvailable), "ok":
		default:
			if !slices.Contains(r.Sources, "owner") && (r.ReadPulls != "" || len(r.Sources) > 0) {
				continue
			}
		}
		scope.repos[store.RepoKey(r.Name)] = true
	}
	return scope
}

func (s reviewScope) includes(repo, login string) bool {
	if login != "" {
		return sameLogin(s.login, login)
	}
	return s.repos == nil || s.repos[store.RepoKey(repo)]
}

func attemptLogin(at *engine.AttemptView) string {
	if at == nil {
		return ""
	}
	if at.ReviewLogin == "" && at.Publish != nil {
		return at.Publish.Account
	}
	return at.ReviewLogin
}

// A mixed summary cannot establish a retry, its timing or its result.
// Keep each visible attempt. Only a matching live attempt can confirm
// that the visible work is still running.
func scopedRun(c *engine.RunStatus, running *engine.AttemptView, foreign func(*engine.AttemptView) bool, lostDecision bool) *engine.RunStatus {
	if c == nil {
		return nil
	}
	latest, failure := c.Latest, c.LastFailure
	if foreign(latest) {
		latest = nil
	}
	if foreign(failure) {
		failure = nil
	}
	if !lostDecision && latest == c.Latest && failure == c.LastFailure {
		return c
	}
	if latest == nil && failure == nil {
		return nil
	}
	visible := &engine.RunStatus{State: "unknown", Latest: latest, LastFailure: failure}
	if c.State == "running" && running != nil && latest != nil && latest.ID != "" &&
		running.ID == latest.ID && running.Outcome == "" && latest.Outcome == "" {
		visible.State = "running"
	}
	return visible
}

// Filter before joining drafts to pulls, synthesizing unpaired rows or
// seeding notifications. Work on copies, including on partial poll failures.
func (s *Snapshot) scopeReviews() {
	if s.accountPending {
		return
	}
	scope := s.reviewScope()
	drafts := make([]store.DraftSummary, 0, len(s.Drafts))
	kept := make(map[state.PRKey]bool)
	hidden := make(map[string]bool)
	for _, d := range s.Drafts {
		if !scope.includes(d.Owner+"/"+d.Repo, d.ReviewLogin) {
			if d.ID != "" {
				hidden[d.ID] = true
			}
			continue
		}
		drafts = append(drafts, d)
		kept[state.NewPRKey(d.Owner, d.Repo, d.Number)] = true
	}
	rows := make([]api.WorkbenchPull, 0, len(s.PRs))
	for _, row := range s.PRs {
		repo := row.Key.FullName()
		foreign := func(at *engine.AttemptView) bool {
			return at != nil && (hidden[at.DraftID] || !scope.includes(repo, attemptLogin(at)))
		}
		changed := false
		if foreign(row.Last) {
			row.Last = nil
			changed = true
		}
		lostDecision := false
		if foreign(row.Running) {
			row.Running = nil
			lostDecision = row.Current != nil && row.Current.State == "running"
			changed = true
		}
		if row.Request != nil && !scope.includes(repo, row.Request.BatchAccount) {
			row.Request = nil
			lostDecision = true
		}
		// A removed request can still look queued through its policy decision,
		// even before its first attempt. Keep independent attempt evidence.
		if current := scopedRun(row.Current, row.Running, foreign, lostDecision); lostDecision || current != row.Current {
			row.Current = current
			row.Action, row.Reason, row.At = "", "", time.Time{}
			row.VerificationPending, row.VerificationReason = false, ""
			changed = true
		}
		if !scope.includes(repo, "") && !kept[row.Key] && row.Last == nil && row.Running == nil && row.Request == nil &&
			(row.Current == nil || row.Current.Latest == nil && row.Current.LastFailure == nil) {
			continue
		}
		if hidden[row.Review.DraftID] {
			row.Publishing = false
			changed = true
		}
		if changed {
			row.Review = api.DescribePull(row.PRView, nil)
		}
		rows = append(rows, row)
	}
	s.PRs, s.Drafts = rows, drafts
}

// Keep the raw cursor even when a page contains only another login's events.
func (s reviewScope) timeline(repo string, page api.Timeline) api.Timeline {
	events := make([]api.TimelineEvent, 0, len(page.Events))
	for _, ev := range page.Events {
		login := ev.ReviewLogin
		if ev.Attempt != nil {
			login = attemptLogin(ev.Attempt)
		}
		if login == "" && ev.Publication != nil {
			login = ev.Publication.Account
		}
		if s.includes(repo, login) {
			events = append(events, ev)
		}
	}
	page.Events = events
	return page
}
