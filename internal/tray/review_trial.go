package tray

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type trialFacts struct {
	attemptsRev    uint64
	hasPostedKnown bool
	hasPosted      bool
	ruleMatched    bool
	ruleIdx        int
	action         policy.Action
	ruleReason     policy.Reason
}

func prTrialFacts(it PRItem) trialFacts {
	f := trialFacts{
		attemptsRev: it.View.AttemptsRevision,
		action:      it.View.Action,
		ruleReason:  it.View.RuleReason,
	}
	if it.View.HasPostedDraft != nil {
		f.hasPostedKnown = true
		f.hasPosted = *it.View.HasPostedDraft
	}
	if it.View.MatchedRuleIndex != nil {
		f.ruleMatched = true
		f.ruleIdx = *it.View.MatchedRuleIndex
	}
	return f
}

const (
	trialInspect = "inspect"
	trialOnce    = "once"
	trialRepo    = "repo"
	trialRule    = "rule"
)

// A trial never mutates the settings editor. Scope changes always start
// from the original draft and late answers cannot replace a newer result.
type reviewTrial struct {
	open, loading, tune, baseReady         bool
	key, head, author, account, revision   string
	inventory                              string
	facts                                  trialFacts
	mode, duration, errorText              string
	target                                 engine.ReviewTarget
	saved, original, candidate             store.Config
	examples                               []api.RuleExample
	effects                                []api.RuleEffect
	rule                                   int
	serial                                 int
	expanded, changesOpen                  bool
	durations                              map[string]string
	onceBase, repoBase, ruleBase, jobLimit string
}

func settingOf(settings []store.EffectiveSetting, key string) store.EffectiveSetting {
	for _, st := range settings {
		if st.Key == key {
			return st
		}
	}
	return store.EffectiveSetting{}
}

// A review decision and the timeout may come from entirely different
// rules. Match the resolver's source, not the first review/skip action.
func timeoutRule(cfg store.Config, settings []store.EffectiveSetting) int {
	st := settingOf(settings, "timeout")
	if st.Source == "" || settingOf(settings, "review.decision").Value == "unknown" {
		return -1
	}
	for i, rule := range cfg.Routes {
		if rule.Timeout != "" && store.RouteExplainLabel(i, rule) == st.Source {
			return i
		}
	}
	return -1
}

func (a *App) trialExamples(first PRItem, repo string) []api.RuleExample {
	var samples []api.RuleExample
	seen := map[string]bool{}
	add := func(it PRItem) {
		if it.Key == "" || seen[it.Key] || len(samples) >= 3 {
			return
		}
		seen[it.Key] = true
		samples = append(samples, api.RuleExample{Ref: it.Key, Author: it.Author})
	}
	add(first)
	// Prefer other authors in the same repo, then other recent PRs. Samples
	// are examples of rule behavior, never a claim of complete coverage.
	for pass := 0; pass < 3; pass++ {
		for _, it := range a.snap.Items {
			if pass == 0 && (strings.EqualFold(first.Author, it.Author) || it.Author == "") {
				continue
			}
			if pass < 2 && !strings.EqualFold(it.Repo, repo) {
				continue
			}
			add(it)
			if len(samples) == 3 {
				return samples
			}
		}
	}
	return samples
}

func (a *App) openTrial(it PRItem, tune bool) {
	if !a.snap.Status.RulePreviews || !a.configReady() {
		return
	}
	repo := it.Repo
	if repo == "" && Page(a.page) == PageRepos {
		repo = a.repos.selected
	}
	if repo == "" && Page(a.page) == PageAssistant {
		repo = a.assistant.focus.Repo
	}
	t := &reviewTrial{open: true, mode: trialInspect, tune: tune, key: it.Key, head: it.View.Head, author: it.Author, account: a.identity(), revision: a.cfg.revision,
		facts: prTrialFacts(it), saved: cloneConfig(a.cfg.base), original: cloneConfig(a.cfg.work), examples: a.trialExamples(it, repo), rule: -1, durations: map[string]string{}}
	if target, ok := a.retryTarget(it); ok && Page(a.page) == PagePRs {
		t.target = target
	}
	a.trial = t
	t.inventory = a.snap.Status.InventoryVersion
	a.runTrial(t)
}

func (a *App) inspectDraft() {
	var first PRItem
	if Page(a.page) == PagePRs {
		first, _ = a.selectedPR()
	}
	if f := a.assistant.focus; Page(a.page) == PageAssistant && f.PR != "" {
		for _, it := range a.snap.Items {
			if it.Key == f.PR {
				first = it
				break
			}
		}
	}
	a.openTrial(first, false)
}

func (a *App) currentTrial(t *reviewTrial) bool {
	if t != nil && t.inventory != a.snap.Status.InventoryVersion {
		return false
	}
	if t == nil || a.trial != t || !t.open || !a.configReady() || !a.snap.Status.RulePreviews || a.identity() != t.account || a.cfg.revision != t.revision || !reflect.DeepEqual(t.original, cloneConfig(a.cfg.work)) {
		return false
	}
	if t.key != "" && Page(a.page) == PagePRs {
		it, ok := a.selectedPR()
		if !a.snap.workbenchCurrent() || !ok || it.Key != t.key || it.View.Head != t.head || it.Author != t.author || prTrialFacts(it) != t.facts {
			return false
		}
	}
	return true
}

func (a *App) trialRetry(t *reviewTrial) (PRItem, bool) {
	if t == nil || t.target.AttemptID == "" || Page(a.page) != PagePRs {
		return PRItem{}, false
	}
	it, ok := a.selectedPR()
	if !ok || it.Key != t.key {
		return PRItem{}, false
	}
	target, ok := a.retryTarget(it)
	return it, ok && target == t.target
}

func (a *App) runTrial(t *reviewTrial) {
	if !a.currentTrial(t) {
		return
	}
	t.serial++
	seq := t.serial
	t.errorText, t.loading, t.effects = "", false, nil
	if len(t.examples) == 0 {
		a.bump()
		return
	}
	before, after := t.saved, cloneConfig(t.original)
	once := ""
	if t.mode != trialInspect {
		dur := strings.TrimSpace(t.duration)
		if dur == "" {
			a.bump()
			return
		}
		if d, err := time.ParseDuration(dur); err != nil || d <= 0 {
			t.errorText = a.T("trial.invalid")
			a.bump()
			return
		}
		switch t.mode {
		case trialOnce:
			// A one-off review uses the saved configuration even when there
			// are unrelated local edits.
			after = cloneConfig(t.saved)
			once = dur
		case trialRepo:
			before = t.original
			key, err := state.ParsePRKey(t.key)
			if err != nil {
				t.errorText = a.T("pr.changed")
				a.bump()
				return
			}
			ids := store.RepoIndices(after, key.FullName())
			switch len(ids) {
			case 0:
				after.Repos = append(after.Repos, store.RepoConfig{Name: key.FullName(), Timeout: dur})
			case 1:
				after.Repos[ids[0]].Timeout = dur
			default:
				t.errorText = a.T("repo.duplicate")
				a.bump()
				return
			}
		case trialRule:
			before = t.original
			if t.rule < 0 || t.rule >= len(after.Routes) {
				t.errorText = a.T("pr.changed")
				a.bump()
				return
			}
			after.Routes[t.rule].Timeout = dur
		}
	}
	in := api.RuleComparison{Examples: slices.Clone(t.examples), Before: before, After: after, OnceTimeout: once}
	t.loading = true
	a.bump()
	var rows []api.RuleEffect
	a.query("", func(ctx context.Context) error {
		var err error
		rows, err = a.client.CompareRules(ctx, in)
		return err
	}, a.accountCallback(func(err error) {
		if a.trial != t || !t.open || seq != t.serial {
			return
		}
		t.loading = false
		if err != nil {
			t.errorText = a.configErrorText(err)
			return
		}
		if len(rows) != len(in.Examples) {
			t.errorText = a.T("trial.unavailable")
			return
		}
		for i, row := range rows {
			if row.Ref != in.Examples[i].Ref {
				t.errorText = a.T("trial.unavailable")
				return
			}
		}
		t.effects, t.candidate = rows, in.After
		if t.mode == trialInspect && !rows[0].Unavailable {
			t.baseReady = true
			t.rule = timeoutRule(t.original, rows[0].After)
			t.onceBase = settingOf(rows[0].Before, "timeout").Value
			if it, ok := a.trialRetry(t); ok {
				if at := it.failureAttempt(); at != nil && at.Params != nil && at.Params.Timeout != "" {
					t.onceBase = at.Params.Timeout
				}
			}
			t.repoBase = t.original.Timeout
			if key, err := state.ParsePRKey(t.key); err == nil {
				if ids := store.RepoIndices(t.original, key.FullName()); len(ids) == 1 && t.original.Repos[ids[0]].Timeout != "" {
					t.repoBase = t.original.Repos[ids[0]].Timeout
				}
			}
			t.ruleBase = settingOf(rows[0].After, "timeout").Value
			t.jobLimit = settingOf(rows[0].Before, "watch.job_timeout").Value
			if t.tune && (t.onceBase == "" || t.onceBase == "no limit") && t.rule < 0 && t.repoBase == "" {
				t.tune = false
				t.expanded = true
			}
			if t.tune {
				t.tune = false
				mode := trialRepo
				if t.rule >= 0 {
					mode = trialRule
				}
				if _, ok := a.trialRetry(t); ok {
					mode = trialOnce
				}
				a.chooseTrial(t, mode)
			}
		}
	}))
}

func (a *App) chooseTrial(t *reviewTrial, mode string) {
	if !a.currentTrial(t) || mode != trialInspect && !t.baseReady {
		return
	}
	t.durations[t.mode] = t.duration
	value, edited := t.durations[mode]
	t.duration = value
	if mode != trialInspect && !edited {
		base := t.onceBase
		if mode == trialRepo {
			base = t.repoBase
		}
		if mode == trialRule {
			base = t.ruleBase
		}
		d, _ := time.ParseDuration(base)
		// Offer five extra minutes only when a limit is known. A missing
		// limit is not evidence of a ten-minute timeout.
		if d > 0 && d+5*time.Minute > d {
			t.duration = compactDuration(d + 5*time.Minute)
		}
	}
	t.mode = mode
	a.runTrial(t)
}

func compactDuration(d time.Duration) string {
	value := d.String()
	if d%time.Minute == 0 && d != 0 {
		value = strings.TrimSuffix(value, "0s")
	}
	if d%time.Hour == 0 && d != 0 {
		value = strings.TrimSuffix(value, "0m")
	}
	return value
}

func (a *App) trialActionReady(t *reviewTrial) bool {
	if !a.currentTrial(t) || t.loading || t.errorText != "" || len(t.effects) == 0 || t.effects[0].Unavailable {
		return false
	}
	if t.mode == trialOnce {
		_, ok := a.trialRetry(t)
		return ok
	}
	return (t.mode == trialRepo || t.mode == trialRule) && !reflect.DeepEqual(t.original, t.candidate)
}

func (a *App) acceptTrial(t *reviewTrial) {
	if !a.trialActionReady(t) {
		return
	}
	if t.mode == trialOnce {
		it, ok := a.trialRetry(t)
		if !ok {
			return
		}
		a.reviewAgain(it)
		// Still require Start in the existing pinned retry form.
		a.prs.manual.params.Timeout = strings.TrimSpace(t.duration)
		a.prs.manual.params.FollowAutoPost = false
	} else {
		a.cfg.work = cloneConfig(t.candidate)
		a.cfg.manualDraft = true
		a.cfg.inlineEdit = nil
		a.cfg.queued = nil
		a.cfg.saveErr = ""
		a.repos.rule.showPreview = false
		a.toast(a.T("guide.added"))
	}
	t.open = false
	a.bump()
}
