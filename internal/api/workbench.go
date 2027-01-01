package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// ReviewState keeps the GitHub open/closed state and the review lifecycle
// separate. Reason and Attention are stable codes localized by clients.
type ReviewState struct {
	State     string `json:"state"`
	Attention string `json:"attention,omitempty"`
	Reason    string `json:"reason,omitempty"`
	DraftID   string `json:"draft_id,omitempty"`
}

type WorkbenchPull struct {
	engine.PRView
	Review ReviewState `json:"review"`
}

// NeedsDecision is shared by the inbox, the tray count and the assistant.
// Leave the reason code intact for detailed queue diagnostics.
func (r ReviewState) NeedsDecision(v engine.PRView) bool {
	if r.Attention == "" {
		return false
	}
	if r.State != "queued" || v.Current == nil || v.Current.NextAt.IsZero() {
		return true
	}
	reason := r.Reason
	if reason == "" {
		reason = v.Current.Reason
	}
	if reason == "" {
		reason = string(v.Reason)
	}
	if r.Attention == "verify" {
		switch policy.Reason(reason) {
		case policy.ReasonVerificationPending, policy.ReasonReviewersUnknown, policy.ReasonScanUnverified, policy.ReasonPartialDiscovery:
			return false
		}
	}
	if r.Attention == "blocked" {
		switch policy.Reason(reason) {
		case policy.ReasonQuotaHour, policy.ReasonQuotaDay, policy.ReasonTokenBudgetGlobal, policy.ReasonTokenBudgetOwner, policy.ReasonTokenBudgetRepo:
			return false
		}
	}
	return true
}

func canceledRun(c *engine.RunStatus) bool {
	return c != nil && c.LastFailure.Canceled() && (c.Latest == nil || c.Latest.ID == c.LastFailure.ID || c.Latest.Canceled())
}

// DescribePull is also used when a newer draft snapshot arrives independently
// of the pull list. A publication receipt must be reconciled even after a push.
func DescribePull(v engine.PRView, d *store.DraftSummary) ReviewState {
	st, reason := "", string(v.Reason)
	if v.Current != nil {
		st = v.Current.State
		if v.Current.Reason != "" {
			reason = v.Current.Reason
		}
	}
	r := ReviewState{State: "skipped", Reason: reason}
	if d != nil {
		r.DraftID = d.ID
	}
	switch {
	case st == "running" || v.Publishing || d != nil && d.Posting:
		r.State = "running"
	case d != nil && d.HasPublishIntent:
		r.State, r.Attention = "draft", "reconcile"
	case v.State == "closed" || v.Reason == policy.ReasonClosed:
		r.State = "closed"
	case st == "publish":
		r.State, r.Attention = "failed", "publish"
	case st == "failed" && canceledRun(v.Current):
		r.Reason = string(policy.ReasonCanceled)
		if d != nil && d.Status == store.DraftOpen {
			r.State, r.Attention = "draft", "draft"
		}
	case st == "failed":
		r.State, r.Attention = "failed", "failed"
	case d != nil && d.Status == store.DraftOpen:
		r.State, r.Attention = "draft", "draft"
	case st == "ci":
		r.State = "ci"
	case v.Reason == policy.ReasonAccessBlocked || v.Reason == policy.ReasonModelResolveError:
		// currentRun calls this "verify", but the missing access or broken model
		// config needs intervention. Keep a waiting request in the queue as well.
		r.Attention = "blocked"
		if v.Action == policy.ActionWait || st == "verify" || v.Request != nil {
			r.State = "queued"
		}
	case st == "verify" || v.VerificationPending:
		r.State, r.Attention = "queued", "verify"
	case v.Reason == policy.ReasonQuotaHour || v.Reason == policy.ReasonQuotaDay ||
		v.Reason == policy.ReasonTokenBudgetGlobal || v.Reason == policy.ReasonTokenBudgetOwner || v.Reason == policy.ReasonTokenBudgetRepo:
		// Budget waits remain eligible for automatic admission when the
		// window rolls over. NeedsDecision checks for a scheduled recheck.
		r.State, r.Attention = "queued", "blocked"
	case v.Reason == policy.ReasonRuleSkip:
		// The matched rule is the requested outcome. It needs no intervention.
		r.State = "skipped"
	case st == "candidate" || st == "retry" || st == "github" || v.Request != nil:
		r.State = "queued"
	case st == "done" || d != nil && d.Status == store.DraftPosted:
		r.State = "done"
	}
	return r
}

// ReviewDraft picks one review of this head, never a reply or another PR's
// draft. A pending publish intent takes precedence over a new draft.
func ReviewDraft(v engine.PRView, drafts []store.DraftSummary) *store.DraftSummary {
	var best *store.DraftSummary
	bestRank := 0
	for i := range drafts {
		d := &drafts[i]
		if !IsReviewDraft(d.ID, d.Kind) ||
			state.NewPRKey(d.Owner, d.Repo, d.Number) != v.Key {
			continue
		}
		rank := 1
		switch {
		case d.HasPublishIntent:
			rank = 5
		case d.Status != store.DraftOpen && d.Status != store.DraftPosted:
			continue
		case v.Head != "" && !strings.EqualFold(d.HeadSHA, v.Head):
			continue
		case d.Posting:
			rank = 4
		case d.Status == store.DraftOpen:
			rank = 3
		case v.Current != nil && v.Current.Latest != nil && v.Current.Latest.DraftID == d.ID:
			rank = 2
		}
		if rank > bestRank || rank == bestRank && d.CreatedAt.After(best.CreatedAt) {
			best, bestRank = d, rank
		}
	}
	return best
}

func workbenchPulls(pulls []engine.PRView, pending []store.DraftSummary) []WorkbenchPull {
	byPR := make(map[state.PRKey][]store.DraftSummary)
	for _, d := range pending {
		k := state.NewPRKey(d.Owner, d.Repo, d.Number)
		byPR[k] = append(byPR[k], d)
	}
	out := make([]WorkbenchPull, 0, len(pulls))
	for _, v := range pulls {
		out = append(out, WorkbenchPull{v, DescribePull(v, ReviewDraft(v, byPR[v.Key]))})
	}
	return out
}

func (c *Client) Workbench(ctx context.Context) ([]WorkbenchPull, string, error) {
	var out struct {
		Pulls   []WorkbenchPull `json:"pulls"`
		Version string          `json:"inventory_version"`
	}
	err := c.do(ctx, "GET", "/api/pulls?view=workbench", nil, &out)
	return out.Pulls, out.Version, err
}

// Timeline events are facts available in the journal and current decision,
// not guessed transitions. Pagination is by attempt, never by event.
type TimelineEvent struct {
	ReviewLogin string              `json:"review_login,omitempty"` // For publication events separate from the attempt.
	Kind        string              `json:"kind"`
	At          time.Time           `json:"at"`
	Reason      string              `json:"reason,omitempty"`
	Attempt     *engine.AttemptView `json:"attempt,omitempty"`
	Publication *state.Publication  `json:"publication,omitempty"`
}
type Timeline struct {
	Events   []TimelineEvent        `json:"events"`
	Dispatch []engine.DispatchEvent `json:"dispatch,omitempty"`
	Before   string                 `json:"before,omitempty"`
}

func BuildTimeline(v *engine.PRView, attempts []engine.AttemptView, limit int) Timeline {
	var t Timeline
	if len(attempts) > limit && limit > 0 {
		attempts = attempts[:limit]
		t.Before = attempts[limit-1].ID
	}
	if v != nil {
		if v.Current != nil && !v.Current.NextAt.IsZero() {
			t.Events = append(t.Events, TimelineEvent{Kind: "wait", At: v.Current.NextAt, Reason: v.Current.Reason})
		}
		if v.Request != nil {
			t.Events = append(t.Events, TimelineEvent{Kind: "request", At: v.Request.RequestedAt})
		}
	}
	for i := range attempts {
		a := &attempts[i]
		at := a.FinishedAt
		if at.IsZero() {
			at = a.StartedAt
		}
		if p := a.Publish; p != nil && p.Status != "" {
			t.Events = append(t.Events, TimelineEvent{Kind: "publication", At: at, Publication: p, ReviewLogin: a.ReviewLogin})
		}
		t.Events = append(t.Events, TimelineEvent{Kind: "attempt", At: at, Attempt: a})
	}
	sort.SliceStable(t.Events, func(i, j int) bool { return t.Events[i].At.After(t.Events[j].At) })
	return t
}
func (c *Client) Timeline(ctx context.Context, key state.PRKey, before string) (Timeline, error) {
	var t Timeline
	path := fmt.Sprintf("/api/pulls/%s/%s/%d/timeline", url.PathEscape(key.Owner), url.PathEscape(key.Repo), key.Number)
	if before != "" {
		path += "?before=" + url.QueryEscape(before)
	}
	err := c.do(ctx, "GET", path, nil, &t)
	return t, err
}

// RuleTest allows previewing unsaved rules without modifying the watch list
// or contacting GitHub. Missing reviewer information stays unknown.
type RuleTest struct {
	Config store.Config `json:"config"`
	Ref    string       `json:"ref"`
	Author string       `json:"author"`
}

func (c *Client) TestRules(ctx context.Context, in RuleTest) ([]store.EffectiveSetting, error) {
	var out []store.EffectiveSetting
	err := c.do(ctx, "POST", "/api/rules/test", in, &out)
	return out, err
}

func testRules(in RuleTest, snap *engine.Snapshot) ([]store.EffectiveSetting, error) {
	scope, err := ruleScope(in, snap)
	if err != nil {
		return nil, err
	}
	return store.ExplainConfig(in.Config, scope)
}

func ruleScope(in RuleTest, snap *engine.Snapshot) (store.ExplainScope, error) {
	repo := strings.TrimSpace(in.Ref)
	cfg := in.Config
	scope := store.ExplainScope{RepoIndex: -1, PersonIndex: -1, Author: strings.TrimSpace(strings.TrimPrefix(in.Author, "@")), Me: snap.Me}
	if !store.ValidRepoName(repo) {
		owner, name, n, err := gh.ParseRef(repo)
		if err != nil {
			return scope, fmt.Errorf("expected owner/repo or a pull request URL")
		}
		key := state.NewPRKey(owner, name, n)
		repo = key.FullName()
		if details, ok := snap.RuleContext(key); ok {
			scope.ReviewersKnown = details.ReviewersKnown
			scope.RequestedReviewers = details.RequestedReviewers
			scope.HasPostedDraft = details.HasPostedDraft
		}
		for _, v := range snap.PRs {
			if v.Key != key {
				continue
			}
			if scope.Author == "" {
				scope.Author = v.Author
			}
			if strings.EqualFold(scope.Author, v.Author) {
				scope.AuthorAssociation = v.AuthorAssociation
			}
			if v.HasPostedDraft != nil {
				scope.HasPostedDraft = *v.HasPostedDraft
			}
			break
		}
	}
	if scope.Author == "" {
		return scope, fmt.Errorf("author required for a pull request outside the inventory")
	}
	scope.RepoName = repo
	if ids := store.RepoIndices(cfg, repo); len(ids) > 0 {
		scope.RepoIndex = ids[0]
		scope.Repo = &cfg.Repos[ids[0]]
	}
	for i, p := range cfg.People {
		if strings.EqualFold(p.Login, scope.Author) {
			scope.PersonIndex = i
			scope.Person = &cfg.People[i]
			break
		}
	}
	return scope, nil
}
func (h *Handler) registerWorkbench() {
	h.mux.HandleFunc("GET /api/pulls/{owner}/{repo}/{number}/cache", h.prCache)
	h.mux.HandleFunc("POST /api/rules/compare", h.compareRules)
	h.mux.HandleFunc("POST /api/rules/test", func(w http.ResponseWriter, r *http.Request) {
		in := decodeWatch[RuleTest](w, r)
		if in == nil {
			return
		}
		if issues := store.ValidateConfigDraft(in.Config); len(issues) > 0 {
			writeConfigIssues(w, issues)
			return
		}
		settings, err := testRules(*in, h.engine.Snapshot())
		if err != nil {
			invalidWatchInput(w, "ref", "rule_preview", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, settings)
	})
	h.mux.HandleFunc("GET /api/pulls/{owner}/{repo}/{number}/timeline", func(w http.ResponseWriter, r *http.Request) {
		number, err := strconv.Atoi(r.PathValue("number"))
		key := state.NewPRKey(r.PathValue("owner"), r.PathValue("repo"), number)
		if err != nil || number < 1 || !store.ValidRepoName(key.FullName()) {
			writeJSON(w, 400, map[string]string{"error": "invalid pull request"})
			return
		}
		before := r.URL.Query().Get("before")
		var v *engine.PRView
		snap := h.engine.Snapshot()
		if snap.Readiness == DaemonStarting {
			writeJSON(w, 503, map[string]string{"error": "service is starting"})
			return
		}
		if checkETagMatch(w, r, fmt.Sprintf(`"pr-t-%d-%s-%s"`, snap.Version, before, key)) {
			return
		}
		if before == "" {
			for _, p := range snap.PRs {
				if p.Key == key {
					v = p
					break
				}
			}
		}
		const page = 40
		tl := BuildTimeline(v, h.engine.PRAttempts(key, before, page+1), page)
		if before == "" {
			tl.Dispatch = h.engine.PRDispatchEvents(key)
		}
		writeJSON(w, 200, tl)
	})
}
