package engine

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

// A refusal is only a hint to verify, never closure evidence.
func needsVerification(text string) bool {
	return strings.Contains(text, " is closed; only open PRs can be reviewed") ||
		strings.Contains(strings.ToLower(text), "not found") || strings.Contains(text, "cannot verify PR")
}

type pullVersion struct {
	scope, seq     uint64
	host, identity string
	head           string
	requestID      string
	requested      bool
}

func (e *Engine) pullVersion(key state.PRKey) pullVersion {
	v := pullVersion{scope: e.scopeRevision}
	if c := e.readClient(); c != nil {
		v.host, v.identity = c.ReadIdentity()
	}
	if pr := e.prs[key]; pr != nil {
		v.seq = pr.observationSeq
		if pr.obs != nil {
			v.head = pr.obs.HeadSHA
		}
	}
	if req := e.book.Request(key); req != nil {
		v.requestID = req.ID
		v.requested = true
	}
	return v
}

// A list already in flight cannot resolve a newer execution refusal.
func (pr *prState) requireVerification(reason string) {
	pr.observationSeq++
	pr.explicitProbeSeq = pr.observationSeq
	pr.awaitVerification(reason)
}

func (pr *prState) awaitVerification(reason string) {
	if pr.obs != nil && pr.obs.State == "closed" {
		return
	}
	pr.verificationPending = true
	pr.verificationReason = reason
	pr.dirty = true
}

func (e *Engine) hasRecentFailure(pr *prState, now time.Time) bool {
	if pr == nil || len(pr.summaries) == 0 {
		return false
	}
	last := pr.summaries[len(pr.summaries)-1]
	if last.FinishedAt.IsZero() || now.Sub(last.FinishedAt) >= 7*24*time.Hour {
		return false
	}
	if last.Outcome == state.OutcomeFailed || last.Outcome == state.OutcomeTimedOut {
		return true
	}
	view := e.attempts[last.ID]
	return view != nil && view.Publish != nil && view.Publish.Status == "failed"
}

// A list entry cannot establish that the detail endpoint is readable again.
func (e *Engine) needsDetailConfirmation(pr *prState) bool {
	return pr.verificationPending && len(pr.summaries) > 0 && pr.summaries[len(pr.summaries)-1].ErrorClass == policy.ErrClassUnverified && e.preflightClient() != nil
}

type probeRetry struct {
	version  pullVersion
	failures int
	until    time.Time
}

func (e *Engine) probeDue(pr *prState) time.Time {
	if pr.probeRetry.failures != 0 && pr.probeRetry.version != e.pullVersion(pr.key) {
		return time.Time{}
	}
	return pr.probeRetry.until
}

func (e *Engine) probeFailed(pr *prState, reason string, now time.Time) {
	r := &pr.probeRetry
	if v := e.pullVersion(pr.key); r.version != v {
		*r = probeRetry{version: v}
	}
	r.failures++
	r.until = now.Add(policy.Backoff(r.failures))
	if s := e.readStatus(pr.key.FullName(), "get_pr"); s.Until.After(r.until) {
		r.until = s.Until
	}
	pr.awaitVerification(reason)
}

type probeCandidate struct {
	confirmDetail bool
	key           state.PRKey
	active        bool
	ready         bool
	localWork     bool
	explicit      bool
}

// Freeze work and versions on the actor. The background poll never reads e.prs.
func (e *Engine) probeSnapshot(now time.Time) ([]probeCandidate, map[state.PRKey]pullVersion) {
	for _, key := range e.book.Keys() {
		if e.hasOpenWork(key) {
			e.pr(key)
		}
	}
	versions := make(map[state.PRKey]pullVersion, len(e.prs))
	var keys []probeCandidate
	scopes := make(map[string]policy.RepoScope)
	for key, pr := range e.prs {
		versions[key] = e.pullVersion(key)
		if pr.obs != nil && pr.obs.State == "closed" {
			if pr.cleanup != nil {
				_ = e.retryCloseCleanup(pr)
			}
			continue
		}
		repo := key.FullName()
		scope, ok := scopes[repo]
		if !ok {
			scope = e.watcher.Scope(e.cfg, repo)
			scopes[repo] = scope
		}
		if scope.Blocked || pr.detail != nil {
			continue
		}
		active := pr.running != nil || pr.ready || (pr.obs != nil && e.book.Request(key) != nil)
		local := active || e.hasOpenWork(key) || e.hasRecentFailure(pr, now)
		if local || (scope.Watched && (pr.obs != nil || pr.verificationPending)) {
			// Failure reasons change on retry. Cancellation and fresh observations
			// advance the sequence and retire the original verification request.
			explicit := pr.verificationPending && pr.explicitProbeSeq != 0 && pr.explicitProbeSeq == pr.observationSeq
			keys = append(keys, probeCandidate{key: key, active: active, ready: pr.ready, localWork: local, explicit: explicit, confirmDetail: e.needsDetailConfirmation(pr)})
		}
	}
	slices.SortFunc(keys, func(a, b probeCandidate) int {
		if c := e.prs[a.key].lastProbe.Compare(e.prs[b.key].lastProbe); c != 0 {
			return c
		}
		// Favor current reviews within a round, retaining oldest-first
		// rotation when the detail budget cannot cover all candidates.
		if a.active != b.active {
			if a.active {
				return -1
			}
			return 1
		}
		aRun, bRun := e.prs[a.key].running != nil, e.prs[b.key].running != nil
		if aRun != bRun {
			if aRun {
				return -1
			}
			return 1
		}
		return cmp.Or(
			cmp.Compare(a.key.FullName(), b.key.FullName()),
			cmp.Compare(a.key.Number, b.key.Number),
		)
	})
	return keys, versions
}

func completeList(res watch.RepoPulls, login string) bool {
	return matchingList(res, login) && res.ValidRows()
}

func matchingList(res watch.RepoPulls, login string) bool {
	return !res.Skipped && res.Err == nil && strings.EqualFold(res.Repo, res.Owner+"/"+res.RepoName) &&
		(res.Reviewer == "" || login == "" || strings.EqualFold(res.Reviewer, login))
}

func missingPulls(result watch.Result, candidates []probeCandidate) []probeCandidate {
	listed := make(map[string]bool, len(result.Repos))
	seen := make(map[state.PRKey]bool)
	for _, res := range result.Repos {
		repo := store.RepoKey(res.Repo)
		listed[repo] = completeList(res, result.Me)
		if !listed[repo] && !matchingList(res, result.Me) {
			continue
		}
		for _, p := range res.Pulls {
			if !listed[repo] && !p.ValidOpen() {
				continue
			}
			seen[state.NewPRKey(res.Owner, res.RepoName, p.Number)] = true
		}
	}
	var missing []probeCandidate
	for _, candidate := range candidates {
		key := candidate.key
		if seen[key] && !candidate.confirmDetail {
			continue
		}
		// An incomplete scan cannot confirm the state of an active review.
		// Use the bounded detail pass for it, without fanning out to every
		// historical PR or treating list absence as proof of closure.
		repo := key.FullName()
		complete, attempted := listed[repo]
		if candidate.active || candidate.explicit || complete || (!attempted && !result.Watched[repo] && candidate.localWork) {
			missing = append(missing, candidate)
		}
	}
	return missing
}

// The list may have been in flight while the actor observed a new head or
// replaced a request. Only spend probe budget on the surviving candidates.
func (e *Engine) planProbes(missing []probeCandidate, versions map[state.PRKey]pullVersion, result watch.Result) []state.PRKey {
	var approved []state.PRKey
	emptyRepos := make(map[string]bool)
	for _, list := range result.Repos {
		if !completeList(list, result.Me) {
			continue
		}
		emptyRepos[store.RepoKey(list.Repo)] = len(list.Pulls) == 0
	}
	var closure *prState
	probeSelected := e.readProbe != nil
	for _, candidate := range missing {
		key := candidate.key
		version, ok := versions[key]
		pr := e.prs[key]
		if !ok || pr == nil || pr.detail != nil || version != e.pullVersion(key) || (pr.obs != nil && pr.obs.State == "closed") {
			continue
		}
		if e.probeDue(pr).After(e.clock.Now()) {
			continue
		}
		s := e.readStatus(key.FullName(), "get_pr")
		// Keep one closure candidate in reserve until active work has had first choice.
		if version.head != "" && strings.EqualFold(version.head, e.book.CanceledHead(key)) && s.Scope == "shared" {
			if s.Allowed && s.Probe && closure == nil && emptyRepos[key.FullName()] {
				closure = pr
			}
			e.watchRead(s)
			continue
		}
		// A verification hold or shared read backoff during the scan clears
		// ready. Keep retrying this queued revision across incomplete scans
		// until a fresh observation or cancellation advances the sequence.
		if pr.ready || candidate.ready {
			pr.explicitProbeSeq = pr.observationSeq
		}
		if !pr.verificationPending {
			pr.awaitVerification("awaiting_probe")
		}
		if !s.Allowed {
			e.watchRead(s)
			continue
		} else if s.Probe {
			if probeSelected {
				continue
			}
			probeSelected = true
		}
		approved = append(approved, key)
	}
	if closure != nil && !probeSelected && len(approved) == 0 && !e.hasListedCandidate(result, versions) {
		closure.awaitVerification("awaiting_probe")
		approved = append(approved, closure.key)
	}
	if len(approved) != 0 {
		e.discovery.probing = approved
		e.publishSnapshot("")
	}
	return approved
}

// Evaluate staged observations without changing the PRs until the poll commits.
func (e *Engine) hasListedCandidate(result watch.Result, versions map[state.PRKey]pullVersion) bool {
	now := e.clock.Now()
	for _, list := range result.Repos {
		if !completeList(list, result.Me) {
			continue
		}
		for _, pull := range list.Pulls {
			key := state.NewPRKey(list.Owner, list.RepoName, pull.Number)
			if strings.EqualFold(e.book.CanceledHead(key), pull.HeadSHA) {
				continue
			}
			pr := e.prs[key]
			if pr == nil {
				pr = &prState{key: key}
			} else if versions[key] != e.pullVersion(key) {
				continue
			}
			in := e.input(pr, now)
			in.VerificationPending = false
			// A successful staged list supersedes the previous round's coverage hold.
			if in.Repo.AutoHoldReason == string(policy.ReasonScanUnverified) {
				in.Repo.AutoHoldReason = ""
			}
			in.Pull = openObservation(pr.obs, pull, now)
			if pr.obs == nil || !strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA) {
				in.Checks = nil
			}
			if d := policy.Decide(in); d.Action == policy.ActionRun || d.Eligible && d.Action == policy.ActionWait && (d.NeedChecks || !d.At.IsZero()) {
				return true
			}
		}
	}
	return false
}

func (e *Engine) openRepos(now time.Time) map[string]bool {
	open := map[string]bool{}
	for key, pr := range e.prs {
		if pr.obs != nil && pr.obs.State == "open" {
			open[key.FullName()] = true
			continue
		}
		if pr.obs == nil && e.hasRecentFailure(pr, now) {
			open[key.FullName()] = true
		}
	}
	for _, key := range e.book.Keys() {
		if open[key.FullName()] {
			continue
		}
		if e.book.Request(key) != nil || e.book.HasOpenDraft(key) {
			open[key.FullName()] = true
		}
	}
	return open
}

// A paused refresh can replace the discovery identity without passing
// through handlePollResult. Neither checks nor invitations may follow it.
func (e *Engine) clearReviewerFacts() {
	e.initialLogin = ""
	for _, pr := range e.prs {
		pr.runs = runIndex{first: len(e.order), indexed: len(pr.summaries)}
		pr.dirty = true
		pr.invalidateChecks()
		pr.cancelDetail()
		if pr.obs != nil {
			pr.obs.ReviewersKnown = false
			pr.obs.RequestedReviewers = nil
		}
	}
}

func (e *Engine) handlePollResult(ctx context.Context, result watch.Result, probed map[state.PRKey]watch.ProbedPR, err error, revision uint64, versions map[state.PRKey]pullVersion) {
	e.polling = false
	if e.shutdown {
		return
	}
	now := e.clock.Now()
	// Advance fairness for actual attempts even if their observations are
	// discarded. A configuration edit must not starve the tail of the queue.
	for key := range probed {
		if pr := e.prs[key]; pr != nil {
			pr.lastProbe = now
		}
	}
	if revision != e.scopeRevision {
		e.kickPoll(ctx)
		return
	}
	if err != nil {
		e.logOnce("poll", "poll: %v", err)
		if result.Outcome != nil {
			e.watcher.RecordPoll(ctx, *result.Outcome)
		}
		e.schedulePoll(ctx)
		return
	}
	delete(e.loggedOnce, "poll")
	if result.Me != "" {
		if (e.me != "" && !strings.EqualFold(e.me, result.Me)) ||
			(e.me == "" && e.initialLogin != "" && !strings.EqualFold(e.initialLogin, result.Me)) {
			e.clearReviewerFacts()
			e.scopeRevision++
			e.me = result.Me
			e.kickPoll(ctx)
			return
		}
		if e.me == "" {
			e.bindUntaggedAttempts(result.Me)
		}
		e.initialLogin = ""
		e.me = result.Me
	}
	if result.Outcome == nil {
		result.Outcome = &watch.PollOutcome{}
	}
	outcome := result.Outcome
	watched := map[string]bool{}
	for repo, ok := range result.Watched {
		if ok {
			watched[repo] = true
		}
	}
	for _, res := range result.Repos {
		if res.Repo != "" {
			watched[res.Repo] = true
		}
		if res.Skipped {
			if res.Metrics.Failure == gh.PullFailureRoundBudget || res.Metrics.Pages > 0 {
				sig, msg := pullScanSkippedLog(res)
				e.logOnceSignature("pulls:"+res.Repo, sig, msg)
			}
			continue
		}
		if res.Err != nil {
			sig, msg := pullScanFailureLog(res)
			e.logOnceSignature("pulls:"+res.Repo, sig, msg)
			outcome.RepoFailure(res.Repo, res.Err, now)
			continue
		}
		if !matchingList(res, e.me) {
			continue
		}
		e.applyRepoPulls(res, now, versions)
		if !res.ValidRows() {
			continue
		}
		delete(e.loggedOnce, "pulls:"+res.Repo)
		if err := e.watcher.SavePullsCache(res); err != nil {
			e.logf("save pulls cache %s: %v", res.Repo, err)
		}
	}
	if outcome.Summary.FailureKind == "timeout" {
		sig := fmt.Sprintf("timeout|%d|%d|%d", outcome.Summary.FailedRepos, outcome.Summary.SkippedRepos, outcome.Summary.FailedOwners)
		msg := fmt.Sprintf("poll round budget exhausted [elapsed=%s budget=%s failed_repos=%d skipped_repos=%d failed_owners=%d]",
			formatDiagDuration(outcome.Elapsed), formatDiagDuration(outcome.RoundBudget),
			outcome.Summary.FailedRepos, outcome.Summary.SkippedRepos, outcome.Summary.FailedOwners)
		e.logOnceSignature("poll:timeout", sig, msg)
	} else {
		delete(e.loggedOnce, "poll:timeout")
	}
	vanishedSet := map[string]bool{}
	failed := map[string]error{}
	for _, repo := range result.Vanished {
		vanishedSet[repo] = true
	}
	for key, p := range probed {
		version, ok := versions[key]
		if !ok || version != e.pullVersion(key) {
			continue
		}
		pr := e.pr(key)
		if !pr.verificationPending {
			continue
		}
		switch {
		case p.State == watch.ProbeClosed && p.Pull.State == "closed" && p.Pull.Number == key.Number:
			if err := e.closePull(key); err != nil {
				failed[key.FullName()] = err
			}
		case p.State == watch.ProbeOpen && p.Pull.ValidOpen() && p.Pull.Number == key.Number:
			e.observeOpenPull(key, p.Pull, now)
			if p.Detail != nil {
				pr.preflight = &preparedPull{version: e.pullVersion(key), detail: p.Detail, receivedAt: p.Started}
			}
		default:
			reason := p.Reason
			if p.State == watch.ProbeOpen && (reason == "" || reason == "confirmed_open") {
				reason = "invalid_state"
			}
			e.probeFailed(pr, reason, now)
		}
	}
	unwatchedSet := map[string]bool{}
	for _, repo := range result.Unwatched {
		unwatchedSet[repo] = true
	}
	// The snapshot retries closed PRs without probing them again. Keep the
	// reconciliation hold through repeated I/O failures and asynchronous ref cleanup.
	for key, pr := range e.prs {
		if pr.cleanup != nil && failed[key.FullName()] == nil {
			failed[key.FullName()] = fmt.Errorf("close cleanup pending for %s", key)
		}
	}
	openNow := e.openRepos(now)
	e.watcher.ReconcileDone(watched, openNow, vanishedSet, unwatchedSet, failed)
	e.watcher.RecordPoll(ctx, *outcome)
	e.schedulePoll(ctx)
	e.startReplies()
	e.decideAndDispatch(nil)
}

func (e *Engine) logOnceSignature(key, sig, msg string) {
	if e.loggedOnce[key] == sig {
		return
	}
	e.loggedOnce[key] = sig
	e.logf("%s", msg)
}

func formatDiagDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Millisecond {
		return d.String()
	}
	return d.Round(time.Millisecond).String()
}

func pullScanMetrics(res watch.RepoPulls) gh.PullMetrics {
	m := res.Metrics
	if m.FailedPage == 0 && m.Failure == "" {
		if pe, ok := gh.PullPageErrorOf(res.Err); ok {
			m.FailedPage = pe.Page
			m.Pages = pe.Pages
			m.OverlapPage = pe.OverlapPage
			m.Requests = pe.Requests
			m.Failure = pe.Failure
			m.Queue = pe.Queue
			m.HTTP = pe.HTTP
			m.FailedQueue = pe.FailedQueue
			m.FailedHTTP = pe.FailedHTTP
		}
	}
	return m
}

func pullMetricsLogFields(m gh.PullMetrics) string {
	var parts []string
	if m.Failure != "" {
		parts = append(parts, "cause="+string(m.Failure))
	}
	if m.FailedPage > 0 {
		parts = append(parts, fmt.Sprintf("failed_page=%d", m.FailedPage))
	}
	if m.OverlapPage > 0 {
		parts = append(parts, fmt.Sprintf("overlap_page=%d", m.OverlapPage))
	}
	parts = append(parts,
		fmt.Sprintf("pages_ok=%d", m.Pages),
		fmt.Sprintf("requests=%d", m.Requests),
		"queue="+formatDiagDuration(m.Queue),
		"http="+formatDiagDuration(m.HTTP),
		"page_queue="+formatDiagDuration(m.FailedQueue),
		"page_http="+formatDiagDuration(m.FailedHTTP),
	)
	return strings.Join(parts, " ")
}

func pullScanFailureLog(res watch.RepoPulls) (sig, msg string) {
	m := pullScanMetrics(res)
	if m.FailedPage == 0 && m.Failure == "" && m.Pages == 0 && m.Requests == 0 && m.Queue == 0 && m.HTTP == 0 {
		msg = fmt.Sprintf("poll %s: %v", res.Repo, res.Err)
		return msg, msg
	}
	sig = fmt.Sprintf("%v|%s|%d|%d|%d", res.Err, m.Failure, m.FailedPage, m.OverlapPage, m.Pages)
	msg = fmt.Sprintf("poll %s: %v [%s]", res.Repo, res.Err, pullMetricsLogFields(m))
	return sig, msg
}

func pullScanSkippedLog(res watch.RepoPulls) (sig, msg string) {
	m := res.Metrics
	reason := res.WaitReason
	if reason == "" {
		reason = "skipped"
	}
	sig = fmt.Sprintf("skipped|%s|%s|%d|%d", reason, m.Failure, m.FailedPage, m.Pages)
	msg = fmt.Sprintf("poll %s: skipped (%s) [%s]", res.Repo, reason, pullMetricsLogFields(m))
	return sig, msg
}

func (e *Engine) hasOpenWork(key state.PRKey) bool {
	return e.book.HasPendingDraft(key) || e.book.Request(key) != nil
}

func (e *Engine) observeOpenPull(key state.PRKey, pull gh.Pull, now time.Time) {
	if e.updateOpenPull(key, pull, now) && pull.HeadSHA != "" {
		e.observeCheckpointHead(key, pull.HeadSHA)
	}
}

// Return whether the observed revision changed. Only a fresh observation
// can authorize sweeping all other revisions.
func (e *Engine) updateOpenPull(key state.PRKey, pull gh.Pull, now time.Time) bool {
	pr := e.pr(key)
	pr.observationSeq++
	pr.verificationPending = false
	pr.verificationReason = ""
	pr.probeRetry = probeRetry{}
	if pr.cleanup != nil && pr.cleanup.cancelRef != nil {
		pr.cleanup.cancelRef()
	}
	pr.cleanup = nil
	changed := pr.obs == nil || pr.obs.State != "open" || !strings.EqualFold(pr.obs.HeadSHA, pull.HeadSHA)
	if changed {
		pr.invalidateChecks()
		pr.cancelDetail()
		pr.gen++
	}
	pr.obs = openObservation(pr.obs, pull, now)
	e.replies.recordObservedHead(key, "open", pr.obs.HeadSHA)
	if pull.Title != "" {
		pr.title = pull.Title
	}
	if pull.HTMLURL != "" {
		pr.htmlURL = pull.HTMLURL
	}
	pr.dirty = true
	return changed
}

func openObservation(previous *policy.Observation, pull gh.Pull, now time.Time) *policy.Observation {
	headSeen := now
	reviewers, known := pull.RequestedReviewers, pull.ReviewersKnown
	if previous != nil && previous.State == "open" && strings.EqualFold(previous.HeadSHA, pull.HeadSHA) {
		if !previous.HeadSeenAt.IsZero() {
			headSeen = previous.HeadSeenAt
		}
		if !known && previous.ReviewersKnown {
			reviewers, known = previous.RequestedReviewers, true
		}
	}
	// GitHub may list the same reviewers in a different order on each poll.
	if !slices.IsSorted(reviewers) {
		reviewers = slices.Clone(reviewers)
		slices.Sort(reviewers)
	}
	return &policy.Observation{
		BaseRef: pull.BaseRef, BaseSHA: pull.BaseSHA,
		State:              "open",
		Draft:              pull.Draft,
		Locked:             pull.Locked,
		Author:             pull.Author,
		AuthorAssociation:  pull.AuthorAssociation,
		ReviewersKnown:     known,
		RequestedReviewers: reviewers,
		HeadSHA:            pull.HeadSHA,
		HeadSeenAt:         headSeen,
	}
}

func (e *Engine) applyRepoPulls(res watch.RepoPulls, now time.Time, versions map[state.PRKey]pullVersion) {
	for _, pull := range res.Pulls {
		if !pull.ValidOpen() {
			continue
		}
		key := state.NewPRKey(res.Owner, res.RepoName, pull.Number)
		pr := e.prs[key]
		if pr != nil && (versions[key] != e.pullVersion(key) || e.needsDetailConfirmation(pr)) {
			continue
		}
		// An unchanged list response must not supersede a slower detail read.
		if pr != nil && pr.detail != nil && !pr.detail.canceled &&
			!pr.verificationPending && pr.cleanup == nil &&
			(pull.HTMLURL == "" || pull.HTMLURL == pr.htmlURL) &&
			reflect.DeepEqual(pr.obs, openObservation(pr.obs, pull, now)) {
			if pull.Title != "" && pull.Title != pr.title {
				pr.title = pull.Title
				pr.detail.updatedTitle = pull.Title
				pr.dirty = true
			}
			continue
		}
		e.observeOpenPull(key, pull, now)
	}
}

type closeCleanup struct {
	drafts, request, ref bool
	cancelRef            context.CancelFunc
}

// Called only with confirmed, version-matched closure. Retry failed operations
// individually; drafts carrying a publication intent belong to reconciliation.
func (e *Engine) closePull(key state.PRKey) error {
	pr := e.pr(key)
	if pr.obs != nil && pr.obs.State == "closed" {
		return nil
	}
	pr.observationSeq++
	pr.verificationPending = false
	pr.verificationReason = ""
	pr.probeRetry = probeRetry{}
	pr.obs = &policy.Observation{State: "closed"}
	e.replies.recordObservedHead(key, "closed", "")
	e.observeCheckpointHead(key, "")
	pr.decision = policy.Decision{Action: policy.ActionIdle, Reason: policy.ReasonClosed, MatchedRuleIndex: -1}
	pr.invalidateChecks()
	pr.cancelDetail()
	pr.dirty = true
	if pr.running != nil && (pr.running.cause == "" || pr.running.cause == causeSuperseded) {
		pr.running.cause = causeStopped
		pr.running.cancel()
	}
	pr.cleanup = &closeCleanup{drafts: true, request: e.book.Request(key) != nil, ref: true}
	return e.retryCloseCleanup(pr)
}

func (e *Engine) retryCloseCleanup(pr *prState) error {
	key, c := pr.key, pr.cleanup
	var firstErr error
	if c.drafts {
		if err := e.book.MarkPRDraftsStale(key.Owner, key.Repo, key.Number); err != nil {
			e.logf("stale drafts %s: %v", key, err)
			firstErr = err
		} else {
			c.drafts = false
		}
	}
	if c.request {
		if err := e.book.ClearRequest(key); err != nil {
			e.logf("clear request %s: %v", key, err)
			if firstErr == nil {
				firstErr = err
			}
		} else {
			c.request = false
			pr.dirty = true
		}
	}
	if c.ref && c.cancelRef == nil {
		ctx, cancel := context.WithTimeout(e.bgCtx, 5*time.Second)
		c.cancelRef = cancel
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			defer cancel()
			err := removePullRef(ctx, key)
			e.send(func() {
				if pr.cleanup != c {
					return
				}
				c.cancelRef = nil
				c.ref = err != nil
				if err != nil {
					e.logf("remove pull ref %s: %v", key, err)
				}
				if !c.drafts && !c.request && !c.ref {
					pr.cleanup = nil
				}
			})
		}()
	} else if !c.drafts && !c.request && !c.ref {
		pr.cleanup = nil
	}
	return firstErr
}

func removePullRef(ctx context.Context, key state.PRKey) error {
	path, err := runner.CachedRepoDir(key.Owner, key.Repo)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	cmd, err := gitx.Command(ctx, path, "update-ref", "-d", fmt.Sprintf("refs/margo/pull/%d/head", key.Number))
	if err != nil {
		return err
	}
	return perf.Run(ctx, cmd)
}
