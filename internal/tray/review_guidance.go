package tray

import (
	"fmt"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Only count the consecutive failures actually available for this head.
// Backoff, older commits and failed publication are separate decisions.
func consecutiveFailures(it PRItem, tl api.Timeline) (count int, timedOut bool) {
	failure := it.failureAttempt()
	if it.Attention != attnFailed || failure == nil || it.View.Head == "" || it.Historical {
		return 0, false
	}
	timedOut = true
	for _, e := range tl.Events {
		at := e.Attempt
		if at == nil {
			continue
		}
		if !strings.EqualFold(at.Head, it.View.Head) || count == 0 && at.ID != failure.ID ||
			at.Outcome != state.OutcomeFailed && at.Outcome != state.OutcomeTimedOut {
			break
		}
		count++
		timedOut = timedOut && (at.ErrorClass == policy.ErrClassTimeout || at.Outcome == state.OutcomeTimedOut)
	}
	return count, count > 0 && timedOut
}

// The first line explains this revision. Secondary actions live in the
// PR menu, so the user never has to scan a second toolbar.
func (a *App) repeatedReview(it PRItem, d *prDetails) (int, bool) {
	if d.timelineErr != nil || !a.snap.workbenchCurrent() {
		return 0, false
	}
	return consecutiveFailures(it, d.timeline)
}

func (a *App) reviewStatusText(it PRItem, d *prDetails, label string) {
	repeat, timedOut := a.repeatedReview(it, d)
	if repeat >= 2 {
		key := "trial.repeat"
		if timedOut {
			key = "trial.timeouts"
		}
		ui.Text(a.Tf(key, repeat)).Style(grow1, s.FontWeight(s.Semibold)).Selectable()
		return
	}
	if reason := a.reason(it); reason != "" && reason != label {
		ui.Text(reason).Tooltip(reason).Style(grow1, s.MaxLines(3)).Selectable()
	}
}

func (a *App) reviewGuidance(it PRItem, d *prDetails) {
	repeat, timedOut := a.repeatedReview(it, d)
	if repeat < 2 {
		return
	}
	if !timedOut {
		if reason := a.reason(it); reason != "" {
			muted(reason).Style(fillW).Selectable()
		}
	}
	var elapsed time.Duration
	var tokens int64
	count, measured, durations := 0, 0, 0
	for _, e := range d.timeline.Events {
		if e.Attempt == nil {
			continue
		}
		at := e.Attempt
		count++
		if !at.StartedAt.IsZero() && at.FinishedAt.After(at.StartedAt) {
			elapsed += at.FinishedAt.Sub(at.StartedAt)
			durations++
		}
		if at.Usage != nil {
			tokens += at.Usage.Total()
			measured++
		}
		if count == repeat {
			break
		}
	}
	if durations == repeat && measured == repeat {
		muted(a.Tf("trial.cost", fmtDuration(elapsed), fmtTokens(tokens))).Style(fillW)
	}
}

func (a *App) askAboutReview(it PRItem) {
	label, prompt := "repo.askAssistant", ""
	switch {
	case it.Attention == attnFailed:
		label, prompt = "guide.diagnose", "guide.failurePrompt"
	case it.Kind == kindRunning:
		label, prompt = "guide.status", "guide.progressPrompt"
	case it.Kind == kindDraft:
		prompt = "guide.reviewPrompt"
	case it.Kind == kindCI || it.Kind == kindQueued || it.Kind == kindSkipped:
		prompt = "guide.explain"
	}
	a.askButton(a.T(label), func() {
		text := ""
		if prompt != "" {
			text = a.T(prompt)
		}
		a.askAt(reviewFocus(it), text)
	})
}

func isTimeout(it PRItem) bool {
	at := it.failureAttempt()
	return at != nil && (failureKey(at) == string(policy.ErrClassTimeout) || at.Outcome == state.OutcomeTimedOut)
}

var settingLabels = map[string]string{
	"watch": "repo.mode", "watch_mode": "repo.mode", "tokens_per_day": "field.tokens", "generated_globs": "field.globs",
	"review.rule": "trial.rule", "review.decision": "rule.action", "review.auto_post": "field.auto", "watch.auto_post": "field.auto",
	"model": "field.model", "effort": "field.effort", "plan": "field.plan", "intensity": "field.intensity", "language": "field.lang",
	"timeout": "field.timeout", "idle_timeout": "field.idle", "max_lines": "field.lines", "inline_min_severity": "field.threshold",
	"concurrency": "set.concurrent", "worker_concurrency": "set.workers", "process_priority": "set.priority", "watch.debounce": "set.debounce",
	"watch.interval": "set.interval", "watch.job_timeout": "set.jobTimeout", "watch.max_retries": "set.retries", "watch.wait_for_checks": "set.ci",
	"watch.owners": "repo.owners", "watch.include_forks": "repo.forks",
	"watch.followup": "set.follow", "watch.limits.per_hour": "service.hourStarts", "watch.limits.per_day": "service.dayStarts",
	"watch.limits.tokens_per_day": "field.tokens", "repo.tokens_per_day": "field.tokens", "repo.watch_mode": "repo.mode",
	"name": "rule.name", "action": "rule.action", "auto_post": "field.auto", "repos": "rule.repos", "authors": "rule.authors", "who": "rule.who",
}

func (a *App) settingName(k string) string {
	if key := settingLabels[k]; key != "" {
		return a.T(key)
	}
	if strings.HasPrefix(k, "routes[") {
		prefix, field, ok := strings.Cut(k, "].")
		if ok {
			return a.T("trial.rule") + " " + strings.TrimPrefix(prefix, "routes[") + " · " + a.settingName(field)
		}
	}
	if repo, ok := strings.CutPrefix(k, "repo:"); ok {
		if name, field, hasField := strings.Cut(repo, "|"); hasField {
			return name + " · " + a.settingName(field)
		}
		return repo
	}
	return k
}

func settingValueKey(key string) string {
	if repo, ok := strings.CutPrefix(key, "repo:"); ok {
		if _, field, hasField := strings.Cut(repo, "|"); hasField {
			return field
		}
	}
	if strings.HasPrefix(key, "routes[") {
		if _, field, ok := strings.Cut(key, "]."); ok {
			return field
		}
	}
	return key
}

func (a *App) settingValue(st store.EffectiveSetting) string {
	key := settingValueKey(st.Key)
	switch st.Value {
	case "":
		return "—"
	case "(none)":
		return a.T("common.none")
	case "(unconfigured)":
		return a.T("common.unknown")
	}
	if key == "model" || key == "name" || key == "repos" || key == "authors" || key == "who" || key == "generated_globs" || key == "watch.owners" ||
		key == "review.rule" && st.Value != "(unknown)" {
		return st.Value
	}
	if key == "watch" || key == "watch_mode" || key == "repo.watch_mode" {
		switch st.Value {
		case "include":
			return a.T("repo.always")
		case "exclude":
			return a.T("repo.excluded")
		case "unconfigured":
			return a.T("trial.notWatched")
		case "config_conflict":
			return a.T("common.unknown")
		case "follow", "owner":
			return a.T("repo.follow")
		}
	}
	switch st.Value {
	case "unknown", "(unknown)":
		return a.T("common.unknown")
	case "no limit", "unlimited":
		if st.Key == "timeout" {
			if st.Source == "default" {
				return a.T("field.autoTime")
			}
			return a.T("field.noReviewLimit")
		}
		return a.T("service.unlimited")
	case "false":
		return a.T("common.off")
	case "true":
		return a.T("common.on")
	}
	if key == "action" || key == "review.decision" {
		switch st.Value {
		case "review":
			return a.T("rule.review")
		case "skip":
			return a.T("rule.skip")
		}
	}
	switch key {
	case "timeout", "idle_timeout", "watch.job_timeout", "watch.debounce", "watch.interval":
		if d, err := time.ParseDuration(st.Value); err == nil {
			return compactDuration(d)
		}
	case "effort", "intensity", "plan", "language", "inline_min_severity", "process_priority", "watch.followup", "fs.backend":
		if _, ok := catalog["opt."+st.Value]; ok {
			return a.T("opt." + st.Value)
		}
	}
	return st.Value
}

func (a *App) settingOrigin(st store.EffectiveSetting) string {
	switch st.Source {
	case "flag":
		return a.T("trial.once")
	case "default":
		return a.T("common.default")
	case "config", "watch.auto_post":
		return a.T("trial.global")
	case "no_rule_matched":
		return a.T("trial.unmatched")
	case "identity_unknown", "reviewers_unknown", "role_unknown", "author_unknown", "who_unknown":
		return a.T("common.unknown")
	}
	if strings.HasPrefix(st.Source, "routes[") {
		var index int
		if _, err := fmt.Sscanf(st.Source, "routes[%d]", &index); err == nil {
			_, tail, _ := strings.Cut(st.Source, "]")
			return fmt.Sprintf("%s %d%s", a.T("trial.rule"), index+1, tail)
		}
	}
	if strings.HasPrefix(st.Source, "repos[") {
		return a.T("trial.repo")
	}
	return st.Source
}
