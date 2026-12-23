package tray

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// Picker state is local to Settings. Browsing examples never navigates the
// workbench, edits config, or changes the PR used by a manual review.
type prPreviewPicker struct {
	open, choosing, sample   bool
	showAll                  bool
	workbench, picked, query string
}

type prPreviewSnapshot struct {
	pulls              []engine.PRView
	workbench, version string
	discovery          discoveryRead
	config             api.ConfigSnapshot
	draft              uint64
	stale              bool
}

// Refresh replaces these immutable slices together. Never join a PR from one
// refresh to inventory or a GitHub identity from a different generation.
func (m *Model) prPreviewSnapshot() prPreviewSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := prPreviewSnapshot{config: m.configSnap, draft: m.cfgDraftRev, discovery: m.discovery, version: m.pullsVersion,
		stale: m.lastErr != nil || m.refresh.config.err != nil || m.configConnectionErr != nil}
	if m.lastErr == nil && m.refresh.prs.err == nil {
		s.pulls = m.prs
	}
	if m.SelectedNumber > 0 {
		s.workbench = prRef(m.SelectedRepo, m.SelectedNumber)
	}
	if m.status.InventoryVersion != "" && m.status.InventoryVersion != s.version {
		s.discovery.updating = true
	}
	return s
}

func prExampleTime(pr engine.PRView) time.Time {
	if pr.Running != nil {
		return pr.Running.StartedAt
	}
	if pr.Request != nil {
		return pr.Request.RequestedAt
	}
	if pr.Last != nil {
		return pr.Last.FinishedAt
	}
	return time.Time{}
}

func prExampleOrder(a, b engine.PRView) int {
	if byTime := prExampleTime(b).Compare(prExampleTime(a)); byTime != 0 {
		return byTime
	}
	return cmp.Compare(b.Key.Number, a.Key.Number)
}

func activeExample(pr engine.PRView) bool {
	return pr.State == "open" && !prIsClosed(pr) && !pr.VerificationPending && pr.Head != "" && pr.Key.Number > 0
}

// Retain only the repo + number across frames. Resolve the head and all
// author/decision fields again even when the picker itself has not changed.
func (p *prPreviewPicker) current(s prPreviewSnapshot) (engine.PRView, bool) {
	if p.workbench != s.workbench {
		p.workbench, p.picked, p.sample, p.choosing, p.query = s.workbench, "", false, false, ""
	}
	want := p.picked
	if want == "" {
		want = s.workbench
	}
	var recent engine.PRView
	for _, pr := range s.pulls {
		if !activeExample(pr) {
			continue
		}
		if want != "" && strings.EqualFold(want, pr.Key.String()) {
			return pr, true
		}
		if recent.Key.Number == 0 || prExampleOrder(pr, recent) < 0 {
			recent = pr
		}
	}
	if p.picked != "" {
		return engine.PRView{}, false
	}
	return recent, recent.Key.Number != 0
}

func recentExamples(prs []engine.PRView, query string) []engine.PRView {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []engine.PRView
	for _, pr := range prs {
		if activeExample(pr) && (q == "" || strings.Contains(strings.ToLower(pr.Key.String()+" @"+pr.Author+" "+pr.Title), q)) {
			out = append(out, pr)
		}
	}
	// An exact match must remain reachable even when many newer PR numbers
	// start with the same digits and the picker only shows a handful of rows.
	slices.SortStableFunc(out, func(a, b engine.PRView) int {
		if q != "" {
			exactA, exactB := strings.EqualFold(a.Key.String(), q), strings.EqualFold(b.Key.String(), q)
			if exactA != exactB {
				if exactA {
					return -1
				}
				return 1
			}
		}
		return prExampleOrder(a, b)
	})
	return out
}

func exampleScope(pr engine.PRView) store.RunScope {
	scope := store.RunScope{RepoName: pr.Key.FullName(), Author: pr.Author}
	if store.IsGitHubAuthorRole(pr.AuthorAssociation) {
		scope.AuthorAssociation = strings.ToUpper(strings.TrimSpace(pr.AuthorAssociation))
	}
	return scope
}

func (s prPreviewSnapshot) exampleScope(pr engine.PRView) store.RunScope {
	scope := exampleScope(pr)
	me := strings.TrimSpace(s.discovery.inventory.Login)
	if me == "" {
		me = strings.TrimSpace(s.config.ActiveGitHubUser)
	}
	if me == "" {
		me = strings.TrimSpace(s.config.Config.GitHub.User)
	}
	scope.Me = me
	return scope
}

// Only predict repository, role and author filters, never eligibility. PRView
// does not contain the requested reviewer list or all live scheduling inputs.
func (s prPreviewSnapshot) scopeLabel(cfg store.Config, pr engine.PRView) string {
	d := s.discovery
	inv := d.inventory
	if s.stale || d.err != nil || d.updating || inv.State == "loading" || s.version == "" || inv.InventoryVersion != s.version ||
		inv.ConfigRevision == "" || inv.ConfigRevision != s.config.Revision || inv.Login == "" ||
		s.config.RestartRequired || (s.config.ActiveGitHubUser != "" && !strings.EqualFold(s.config.ActiveGitHubUser, inv.Login)) {
		return "prUncertain"
	}
	scope := s.exampleScope(pr)
	i := slices.IndexFunc(inv.Repos, func(row api.WatchRepo) bool { return strings.EqualFold(row.Name, scope.RepoName) })
	if i < 0 {
		return "prUncertain"
	}
	row := inv.Repos[i]
	if row.Stale || row.ErrorCode != nil || row.AutoHoldReason != "" || row.ScopeReason == "config_conflict" || row.ScopeReason == "retained_blocked" {
		return "prUncertain"
	}
	// Only listing facts are public. Never infer membership from PR history,
	// or an inherited entry awaiting discovery.
	facts := listingFacts(row)
	if observed := watch.ResolveRepoScope(s.config.Config, row.Name, facts); observed.InScope != row.InScope {
		return "prUncertain"
	}
	decision := watch.ResolveRepoScope(cfg, row.Name, facts)
	if decision.ScopeReason == "pending_discovery" || decision.ScopeReason == "config_conflict" {
		return "prUncertain"
	}
	if !decision.InScope {
		return "prRepoExcluded"
	}
	routes := store.EffectiveRoutes(cfg)
	if scope.AuthorAssociation == "" {
		for _, r := range routes {
			if r.Action == "" {
				continue
			}
			for _, a := range r.Authors {
				if store.IsGitHubAuthorRole(strings.TrimPrefix(strings.TrimSpace(a), "!")) {
					return "prUncertain"
				}
			}
		}
	}
	if pr.Author == "" {
		for _, r := range routes {
			if r.Action == "" {
				continue
			}
			if len(r.Who) > 0 {
				return "prUncertain"
			}
			for _, a := range r.Authors {
				if strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(a), "!"), "@") {
					return "prUncertain"
				}
			}
		}
	}
	eval := store.EvaluateReviewRules(routes, store.RouteContext{
		RepoName:          scope.RepoName,
		Author:            pr.Author,
		AuthorAssociation: scope.AuthorAssociation,
		Me:                inv.Login,
		ReviewersKnown:    false,
	})
	switch eval.State {
	case store.RuleEvalIdentityUnknown, store.RuleEvalReviewersUnknown:
		return "prUncertain"
	case store.RuleEvalMatched:
		if eval.Action == store.RouteActionReview {
			return "prScopeMatch"
		}
		return "prRuleSkipped"
	default:
		if pr.Author != "" && !strings.EqualFold(pr.Author, inv.Login) {
			if meEval := store.EvaluateReviewRules(routes, store.RouteContext{
				RepoName:          scope.RepoName,
				Author:            inv.Login,
				AuthorAssociation: scope.AuthorAssociation,
				Me:                inv.Login,
				ReviewersKnown:    false,
			}); meEval.State == store.RuleEvalMatched && meEval.Action == store.RouteActionReview {
				return "prAuthorExcluded"
			}
		}
		for _, candidateRole := range knownRoles {
			if strings.EqualFold(candidateRole, scope.AuthorAssociation) {
				continue
			}
			if roleEval := store.EvaluateReviewRules(routes, store.RouteContext{
				RepoName:          scope.RepoName,
				Author:            pr.Author,
				AuthorAssociation: candidateRole,
				Me:                inv.Login,
				ReviewersKnown:    false,
			}); roleEval.State == store.RuleEvalMatched && roleEval.Action == store.RouteActionReview {
				return "prRoleExcluded"
			}
		}
		return "prNoRuleMatch"
	}
}

// No deferred result, network request or cache. Each frame projects both
// candidates from the same snapshot and gives the result a versioned UI key.
type prCompareResult struct {
	key                      string
	applied, draft           runPreview
	appliedScope, draftScope string
	appliedErr, draftErr     error
}

// Unknown rows stay visible as uncertain conditions even when both sides show
// the same placeholder text. Comparable rows only report a difference when
// both sides resolved and their visible content differs.
func splitPRRows(applied, draft []previewRow) (changed, uncertain, unchanged []int) {
	for i := range applied {
		a, b := applied[i], draft[i]
		switch {
		case a.unknown || b.unknown:
			uncertain = append(uncertain, i)
		case a != b:
			changed = append(changed, i)
		default:
			unchanged = append(unchanged, i)
		}
	}
	return changed, uncertain, unchanged
}

func (m *Model) comparePR(s prPreviewSnapshot, pr engine.PRView, sample bool) prCompareResult {
	scope := s.exampleScope(pr)
	if sample {
		scope = m.sampleScope()
	}
	snap := s.config
	r := prCompareResult{key: fmt.Sprintf("%s:%s:%s:%s:%d:%s:%s", pr.Key.String(), pr.Head, snap.Revision, m.cfgRevision, s.draft, s.version, s.discovery.inventory.InventoryVersion)}
	if s.stale || s.draft != m.cfgDraftRev || snap.Revision == "" || (snap.ActiveRevision != "" && snap.ActiveRevision != snap.Revision) || snap.Revision != m.cfgRevision {
		r.appliedErr = errors.New(m.Text("prConfigChanged"))
		r.draftErr = r.appliedErr
		return r
	}
	r.applied, r.appliedErr = resolveRunPreview(snap.Config, scope)
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err == nil {
		err = store.ValidateModelTransition(m.cfgBase, next)
	}
	if err == nil {
		r.draft, err = resolveRunPreview(next, scope)
	}
	r.draftErr = err
	if !sample {
		r.appliedScope = s.scopeLabel(snap.Config, pr)
		if err == nil {
			r.draftScope = s.scopeLabel(next, pr)
		}
	}
	return r
}
