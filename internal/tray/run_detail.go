package tray

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) runStateLabel(state string) string {
	if label := m.Text("runState_" + state); label != "" {
		return label
	}
	return m.Text("runState_unknown")
}

func (m *Model) runNext(pr engine.PRView) string {
	s := pr.Current
	if s == nil {
		return m.Text("runNext_unknown")
	}
	next := m.Text("runNext_" + s.State)
	switch {
	case s.State == "publish":
		next = m.Text("reconcileDraft")
	case next == "":
		return m.Text("runNext_unknown")
	case s.Reason == string(policy.ReasonAccessBlocked) || s.Reason == "github_read_permission":
		next = m.Text("runAccess")
	case s.Reason == "github_read_rate_limit":
		next = m.Text("runRateWait")
	case s.Reason == "github_read_permit":
		next = m.Text("runPermit")
	case s.Reason == string(policy.ReasonPaused):
		next = m.Text("resume")
	case s.Reason == string(policy.ReasonBreakerOpen) || s.State == "failed" && s.LastFailure != nil && s.LastFailure.ErrorClass == policy.ErrClassProviderRejected:
		next = m.Text("suggestModel")
	}
	if !s.NextAt.IsZero() {
		next = fmt.Sprintf(m.Text("runEarliest"), jobTime(s.NextAt)) + " · " + next
	}
	return next
}

func (m *Model) runReason(reason string) string {
	if ex, ok := reasonExplanations[policy.Reason(reason)]; ok {
		return m.Text(ex.key)
	}
	switch reason {
	case "github_read_rate_limit":
		return m.Text("pollRateLimited")
	case "github_read_timeout":
		return m.Text("discovery_timeout")
	case "github_read_permission":
		return m.Text("repoAccess_no_access")
	case "github_read_server":
		return m.Text("runServerError")
	case "github_read_transport":
		return m.Text("runNetworkError")
	case "github_read_permit":
		return m.Text("runPermit")
	case "publish_failed":
		return m.Text("autoPostFailed")
	}
	return ""
}

// Historical errors describe the attempt. Only the current decision gives advice.
func (m *Model) runFailureLabel(a engine.AttemptView) string {
	if a.ErrorClass == "github_read_held" {
		return m.Text("runGitHubError")
	}
	key := explainAttemptError(a).key
	switch key {
	case "errClass_github_transient":
		key = "runGitHubError"
	case "errClass_provider_transient", "errClass_provider_stream_breaker":
		key = "runModelError"
	case "errClass_timeout":
		key = "runTimeout"
	case "errClass_internal":
		key = "runInternal"
	case "errOutcome_interrupted":
		key = "runInterrupted"
	case "errPublish_failed":
		key = "autoPostFailed"
	}
	return m.Text(key)
}

func (m *Model) runPublishCheck(c *ui.Context, pr engine.PRView, attempt engine.AttemptView, draft store.DraftSummary, groups []RepoGroup) {
	s := pr.Current
	if (s == nil && !publishFailed(attempt)) || (s != nil && s.State != "publish") {
		return
	}
	repo, number := attemptPRParts(attempt)
	pending := draft.HasPublishIntent && draft.PublishIntentID != "" && (s == nil || s.Latest != nil && s.Latest.DraftID == draft.ID)
	if !pending && !jobPRInGroups(repo, number, groups) {
		return
	}
	if uiButtonSmall(c, m.Text("reconcileDraft"), btnPrimary).AlignSelf(ui.Start).Clicked() {
		if pending {
			m.Run(m.publishPreviewAction(draft.ID, draft.PublishIntentID))
		} else {
			m.openReview(repo, number)
		}
	}
}

func (m *Model) runDecision(c *ui.Context, pr engine.PRView, selected engine.AttemptView) {
	p := pal(c)
	s := pr.Current
	uiGroup(c, "", false, func() {
		state := queueState(pr)
		line := m.Text("runCurrentPR") + " · " + m.runStateLabel(state)
		if state != "unknown" && s != nil && s.Attempts > 0 {
			line += " · " + fmt.Sprintf(m.Text("runAttemptTotal"), s.Attempts)
		}
		ui.Text(c, line).FontSize(14).Bold().TextColor(p.Text)
		if pr.Head != "" && selected.Head != "" && !strings.EqualFold(pr.Head, selected.Head) {
			ui.Text(c, fmt.Sprintf(m.Text("runNewHead"), shortSHA(pr.Head), shortSHA(selected.Head))).FontSize(12).TextColor(p.Warning)
		}
		if s != nil {
			if reason := m.runReason(s.Reason); reason != "" {
				ui.Text(c, m.Text("runReason")+" · "+reason).FontSize(12.5).TextColor(p.Text)
			}
		}
		ui.Text(c, m.Text("runNextStep")+" · "+m.runNext(pr)).FontSize(12.5).TextColor(p.Text)
		if state == "filtered" && uiButtonSmall(c, m.Text("routesTab"), btnQuiet).AlignSelf(ui.Start).Clicked() {
			m.openRepoList(pr.Key.FullName())
			m.openRepoSettings(pr.Key.FullName(), reposRoutes)
		}
		if s != nil && (s.Reason == string(policy.ReasonAccessBlocked) || s.Reason == "github_read_permission") && uiButtonSmall(c, m.Text("navRepos"), btnSecondary).AlignSelf(ui.Start).Clicked() {
			m.openRepoList(pr.Key.FullName())
		}
		if s == nil || s.LastFailure == nil {
			return
		}
		failure := *s.LastFailure
		if pr.Head != "" && !strings.EqualFold(pr.Head, failure.Head) {
			return
		}
		last := m.Text("runLastFailure") + " · " + m.runFailureLabel(failure)
		if detail := firstLine(m.attemptErrorText(failure)); detail != "" {
			last += " · " + detail
		}
		ui.Text(c, last).FontSize(12).TextColor(p.TextMuted).MaxLines(2).Ellipsis("...").Tooltip(last)
	})
}
