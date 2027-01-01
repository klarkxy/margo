package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type RunnerExecutor struct {
	GitHub            *gh.Client
	GitHubFunc        func() *gh.Client
	NewGitHub         func(context.Context, string) (*gh.Client, error)
	Book              *state.Book
	Pool              *review.WorkerPool
	Live              *review.LiveTracker
	Checkpoints       *review.CheckpointStore
	Sampler           *perf.Sampler
	Logf              func(format string, args ...any)
	CanWriteReview    func(owner, repo string) error
	IsEndpointHealthy func(model string) bool
	OnFailover        func(failedModel string, err error)

	// Only engine-owned hooks consume private breaker keys. Callers
	// supplying either hook continue to receive canonical model names.
	engineHealth, engineFailover bool
	healthyAttempt               func(key, attemptID string) bool
}

func (x *RunnerExecutor) bindEngine(e *Engine) {
	if x.Pool == nil {
		x.Pool = e.pool
	}
	if x.IsEndpointHealthy == nil {
		x.IsEndpointHealthy, x.healthyAttempt, x.engineHealth = e.healthyKey, e.healthyKeyForAttempt, true
	}
	if x.OnFailover == nil {
		x.OnFailover, x.engineFailover = e.recordFailureForKey, true
	}
}

func (x RunnerExecutor) bindEndpoints(deps *runner.Deps) {
	cfg := deps.Config
	key := func(name string, internal bool) string {
		if internal {
			return breakerKeyFor(cfg, name)
		}
		return store.CanonicalModelEndpoint(cfg, name)
	}
	if x.IsEndpointHealthy != nil {
		if x.engineHealth && x.healthyAttempt != nil && deps.AttemptID != "" {
			attemptID := deps.AttemptID
			deps.IsEndpointHealthy = func(name string) bool { return x.healthyAttempt(key(name, true), attemptID) }
		} else {
			deps.IsEndpointHealthy = func(name string) bool { return x.IsEndpointHealthy(key(name, x.engineHealth)) }
		}
	}
	if x.OnFailover != nil {
		deps.OnFailover = func(name string, err error) { x.OnFailover(key(name, x.engineFailover), err) }
	}
}

func (x RunnerExecutor) PreflightClient() *gh.Client { return x.githubClient() }

func (x RunnerExecutor) Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult {
	return x.prepare(ctx, cfg, a, progress, nil)
}

func (x RunnerExecutor) RunRecheck(ctx context.Context, cfg store.Config, a Attempt, q followup.Recheck) ExecResult {
	return x.prepare(ctx, cfg, a, func(Progress) {}, &q)
}

func (x RunnerExecutor) prepare(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress), target *followup.Recheck) ExecResult {
	pj := &perf.Job{}
	var untrack func()
	if x.Sampler != nil {
		untrack = x.Sampler.Track(pj)
	} else {
		untrack = func() {}
	}
	defer untrack()
	logf := x.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	maxRetries := policy.MaxRetries
	if watchSettings, err := store.ResolveWatch(cfg); err == nil {
		maxRetries = policy.EffectiveMaxRetries(watchSettings)
	}
	retriesRemaining := max(0, maxRetries-a.Retry)
	client := x.githubClient()
	if a.retryBinding != nil {
		var err error
		ctx, err = a.retryBinding.Bind(ctx, client, a.Me)
		if err != nil {
			return ExecResult{Err: err}
		}
	}
	deps := runner.Deps{
		Config:           cfg,
		Ledger:           x.Book,
		GitHub:           client,
		NewGitHub:        x.NewGitHub,
		Pool:             x.Pool,
		Live:             x.Live,
		AttemptID:        a.ID,
		Checkpoints:      x.Checkpoints,
		RetriesRemaining: retriesRemaining,
		Tracker:          progressTracker{progress: progress},
		Stderr:           &lineWriter{logf: logf, tag: fmt.Sprintf("attempt %s", a.ID)},
		CanWriteReview:   x.CanWriteReview,
	}
	x.bindEndpoints(&deps)
	var failoverMu sync.Mutex
	var failoverLimits map[string]error
	prevFailover := deps.OnFailover
	deps.OnFailover = func(name string, err error) {
		if err != nil {
			failoverMu.Lock()
			if failoverLimits == nil {
				failoverLimits = map[string]error{}
			}
			failoverLimits[name] = errors.Join(failoverLimits[name], err)
			failoverMu.Unlock()
		}
		if prevFailover != nil {
			prevFailover(name, err)
		}
	}
	checks := replyChecks{client: deps.GitHub, attempt: a, closed: map[int64]bool{}, rejected: map[state.RecheckKey]bool{}, excluded: map[int64]bool{}}
	req := runner.PRRequest{
		Owner: a.PR.Owner, Repo: a.PR.Repo, Number: a.PR.Number,
		Me: a.Me, ReviewersKnown: a.ReviewersKnown, RequestedReviewers: a.RequestedReviewers, HasPostedDraft: a.HasPostedDraft, HasPostedDraftKnown: true,
		Model: a.Params.Model, Effort: a.Params.Effort, Plan: a.Params.Plan,
		Timeout: a.Params.Timeout, Full: a.Params.Full,
		// Policy accounts for preflight retries before the first review.
		Fresh: a.Params.Fresh, Priority: a.Priority, Intensity: a.Params.Intensity, FSBackend: a.Params.FSBackend,
	}
	if err := checks.prepare(ctx, &req, target); err != nil {
		return ExecResult{Err: err, PRUnverified: true}
	}
	req.ExpectedHead = a.ExpectedHead
	req.MaxLines = requestMaxLines(cfg, a)
	req.SkipNoOp = a.Trigger == policy.TriggerWatch
	result, err := runner.PreparePRReview(perf.WithJob(ctx, pj), deps, req)
	out := ExecResult{
		endpointLimits: result.Review.EndpointLimits(),
		failoverLimits: failoverLimits,
		closedRequests: checks.closed,
		rejected:       checks.rejected,
		Language:       result.Language,
		Rechecks:       result.Review.Rechecks,
		Warnings:       slices.Clone(result.Review.Warnings),
		Model:          result.Model,
		ModelSource:    result.ModelSource,
		LogDir:         result.Review.LogDir,
		ClosedPR:       result.ClosedPR,
		PRUnverified:   result.PRUnverified,
		Pull:           result.Pull,
		SkippedNoOp:    result.SkippedNoOp,
		Err:            err,
	}
	if target != nil {
		out.RecheckInput = req.Pending
	}
	if err == nil && !result.SkippedNoOp && (result.Draft.ID != "" || result.Draft.HeadSHA != "") {
		draft := result.Draft
		out.Draft = &draft
		out.retryIfTime = result.Review.RetryIfTime
		out.RecheckInput = append([]followup.Recheck{}, result.RecheckInput...)
	}
	if hasUsage(result.Review.Usage) {
		out.Usage = &state.Usage{
			UncachedInput: result.Review.Usage.UncachedInput,
			CacheRead:     result.Review.Usage.CacheRead,
			CacheWrite:    result.Review.Usage.CacheWrite,
			Output:        result.Review.Usage.Output,
			Reasoning:     result.Review.Usage.Reasoning,
		}
	}
	summary := pj.Summary()
	out.Perf = &state.Perf{
		FS:           pj.FS.Snapshot(),
		Subprocs:     summary.Subprocs,
		SubprocCPUMs: summary.SubprocCPU.Milliseconds(),
		PeakSubprocs: summary.PeakSubprocs,
		ToolCalls:    summary.ToolCalls,
		ToolMs:       summary.ToolTime.Milliseconds(),
		Samples:      summary.Samples,
		SysCPUSum:    summary.SystemCPUSum,
		SysCPUPeak:   summary.SystemCPUPeak,
		MargoCPUPeak: summary.MargoCPUPeak,
	}
	return out
}

// Watch and retry attempts honor the current repository limit, even if the
// limit changed after a different failure. A new manual review is unpinned.
func requestMaxLines(cfg store.Config, a Attempt) int {
	if a.Trigger != policy.TriggerWatch && a.Trigger != policy.TriggerBatchRetry &&
		!(a.Trigger == policy.TriggerManual && (a.ExpectedHead != "" || a.cliRetry)) {
		return 0
	}
	return store.MaxLinesFor(cfg, store.EffectiveRepo(cfg, a.PR.FullName()))
}

func (x RunnerExecutor) githubClient() *gh.Client {
	if x.GitHubFunc != nil {
		return x.GitHubFunc()
	}
	return x.GitHub
}

func hasUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

type progressTracker struct {
	progress func(Progress)
}

func (t progressTracker) Stage(stage string) { t.progress(Progress{Stage: stage}) }
func (t progressTracker) Head(head string)   { t.progress(Progress{Head: head}) }
func (t progressTracker) Model(model, source string) {
	t.progress(Progress{Model: model, ModelSource: source})
}

type lineWriter struct {
	logf func(format string, args ...any)
	tag  string
	mu   sync.Mutex
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := -1
		for j, c := range w.buf {
			if c == '\n' {
				i = j
				break
			}
		}
		if i < 0 {
			break
		}
		line := string(w.buf[:i])
		w.buf = w.buf[i+1:]
		if line != "" {
			w.logf("%s: %s", w.tag, line)
		}
	}
	return len(p), nil
}

type RunnerPublisher struct {
	GitHub               *gh.Client
	GitHubFunc           func() *gh.Client
	NewGitHub            func(context.Context, string) (*gh.Client, error)
	Book                 *state.Book
	LoadForPost          func() (store.Config, error)
	LoadForAutoPost      func() (store.Config, string, error)
	CanWriteReview       func(owner, repo string) error
	WriteReviewAvailable func(owner, repo string) bool
	Logf                 func(format string, args ...any)
	Now                  func() time.Time
}

func incompletePublication(draftID string, pending bool) state.Publication {
	warning := fmt.Sprintf("Auto-post skipped because draft %s is incomplete. ", draftID)
	if pending {
		warning += "Wait for pending rechecks to finish before publishing manually."
	} else {
		warning += fmt.Sprintf("Use margo post %s to preview and confirm a manual publication.", draftID)
	}
	return state.Publication{Status: "skipped", Reason: ReasonDraftIncomplete, Warnings: []string{warning}}
}

func (p RunnerPublisher) AutoPost(ctx context.Context, draftID string, allow func(gh.PR, store.Config) bool) state.Publication {
	cfg, diskUser, err := p.loadForAutoPost()
	if err != nil {
		return state.Publication{Status: "failed", Error: llm.SanitizeErrorText(err.Error())}
	}
	if !cfg.AnyAutoPostEnabled() {
		return state.Publication{Status: "skipped", Reason: ReasonAutoPostDisabled}
	}
	isReply := false
	hasIntent := false
	if p.Book != nil {
		if draft, derr := p.Book.LoadDraft(draftID); derr == nil {
			isReply = draft.Reply != nil
			hasIntent = draft.PublishIntent != nil
			if !cfg.EffectiveAutoPost(draft.Owner+"/"+draft.Repo) && !cfg.HasAnyRouteAutoPostEnabled() {
				return state.Publication{Status: "skipped", Reason: ReasonAutoPostDisabled}
			}
			if draft.BlocksAutoPost() {
				return incompletePublication(draftID, len(draft.PendingRechecks) > 0)
			}
		}
	} else if !cfg.Watch.AutoPost {
		return state.Publication{Status: "skipped"}
	}
	ghClient := p.githubClient()
	if ghClient != nil && !strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), strings.TrimSpace(ghClient.User)) {
		return state.Publication{Status: "skipped", Reason: ReasonAccountChanged}
	}
	if !hasIntent && !strings.EqualFold(strings.TrimSpace(diskUser), strings.TrimSpace(cfg.GitHub.User)) {
		return state.Publication{Status: "skipped", Reason: ReasonAccountChanged}
	}
	// Config may change while the runner verifies the pull or reply thread.
	// Read strictly again outside the actor, immediately before BeginPublish.
	var refusal state.Publication
	check := func(live gh.PR) bool {
		if allow == nil {
			return false
		}
		current, currentDiskUser, err := p.loadForAutoPost()
		if err != nil {
			refusal = state.Publication{Status: "failed", Error: llm.SanitizeErrorText(err.Error())}
			return false
		}
		if !strings.EqualFold(strings.TrimSpace(current.GitHub.User), strings.TrimSpace(cfg.GitHub.User)) ||
			!strings.EqualFold(strings.TrimSpace(currentDiskUser), strings.TrimSpace(current.GitHub.User)) ||
			(ghClient != nil && !strings.EqualFold(strings.TrimSpace(current.GitHub.User), strings.TrimSpace(ghClient.User))) {
			refusal = state.Publication{Status: "skipped", Reason: ReasonAccountChanged}
			return false
		}
		return allow(live, current)
	}
	posted, err := runner.Post(ctx, runner.Deps{
		Config: cfg, Ledger: p.Book, GitHub: ghClient, NewGitHub: p.NewGitHub, SkipDraft: true, AllowAutoPost: check,
		CanWriteReview: p.CanWriteReview, WriteReviewAvailable: p.WriteReviewAvailable, Now: p.Now,
	}, draftID, nil, func(store.Draft, string) bool { return true })
	out := state.Publication{Status: "posted", ReviewID: posted.ReviewID, HTMLURL: posted.HTMLURL, Warnings: posted.Warnings}
	// Reviews defer only the initial GetPR; replies also verify identity,
	// permissions and the thread before writing.
	if failure, ok := gh.ReadFailureOf(err); !posted.ReviewAttempted && ok && (isReply || failure.Operation == "get_pr") && gh.IsTransient(err) {
		return state.Publication{Status: PublicationDeferred, Reason: "github_read_" + string(failure.Kind), RetryAt: failure.RetryAt, Account: publishAccountOf(cfg, ghClient)}
	}
	if isReply && !posted.ReviewAttempted && errors.Is(err, gh.ErrReadHeld) {
		return state.Publication{Status: PublicationDeferred, Reason: "github_read_reply", Account: publishAccountOf(cfg, ghClient)}
	}
	var held *heldRead
	var limited *gh.APIError
	if !posted.ReviewAttempted && errors.Is(err, gh.ErrReadHeld) && ((errors.As(err, &held) && held.key.Operation == "get_pr") || (errors.As(err, &limited) && limited.Path == "get_pr")) {
		return state.Publication{Status: PublicationDeferred, Reason: "github_read_permit", Account: publishAccountOf(cfg, ghClient)}
	}
	if errors.Is(err, followup.ErrThreadClosed) {
		return state.Publication{Status: "skipped", Reason: "thread_closed"}
	}
	if posted.DraftIncomplete || errors.Is(err, store.ErrRecheckPending) {
		return incompletePublication(draftID, errors.Is(err, store.ErrRecheckPending))
	}
	if errors.Is(err, runner.ErrPartialAbandon) {
		out.Status = "failed"
		out.Error = llm.SanitizeErrorText(err.Error())
		if p.Logf != nil {
			p.Logf("auto-post draft %s: %s", draftID, out.Error)
		}
		return out
	}
	var pending *store.PublishPendingError
	if errors.As(err, &pending) {
		out.Status = "failed"
		out.Error = llm.SanitizeErrorText(err.Error())
		// The write result is unknown and the intent is still on the draft:
		// the user reconciles before any new publish.
		out.Reconcile = true
		out.Warnings = append(out.Warnings, "To reconcile without reposting the review, run: "+pending.Command())
		if p.Logf != nil {
			p.Logf("auto-post draft %s: %s", draftID, out.Error)
		}
		return out
	}
	if errors.Is(err, runner.ErrAutoPostSkipped) {
		if refusal.Status != "" {
			return refusal
		}
		return state.Publication{Status: "skipped", Warnings: []string{"Auto-post skipped: review eligibility could not be confirmed. The draft remains local."}}
	}
	if errors.Is(err, runner.ErrDraftPR) {
		// runner.Post reads the live pull before it calls AllowAutoPost, so a
		// pull that turned draft never reaches the gate. Map it to the same
		// reason the gate reports.
		return state.Publication{Status: "skipped", Reason: string(policy.ReasonDraftPR)}
	}
	if !posted.ReviewAttempted && errors.Is(err, store.ErrDraftBusy) {
		// A manual publish owns the draft: nothing was written yet, so wait
		// for its receipt instead of recording a failure the user cannot act
		// on.
		return state.Publication{Status: PublicationDeferred, Reason: ReasonDraftBusy, Account: publishAccountOf(cfg, ghClient)}
	}
	if errors.Is(err, runner.ErrRefused) {
		text := err.Error()
		switch {
		case strings.Contains(text, "only open PRs can be reviewed"):
			return state.Publication{Status: "skipped", Reason: string(policy.ReasonClosed)}
		case strings.Contains(text, "draft is stale"):
			return state.Publication{Status: "skipped", Reason: ReasonHeadChanged}
		case strings.Contains(text, "moved or renamed"):
			return state.Publication{Status: "skipped", Reason: ReasonRepoMoved}
		}
	}
	if err != nil {
		out.Status = "failed"
		out.Error = llm.SanitizeErrorText(err.Error())
		var pending *store.PublishPendingError
		if errors.As(err, &pending) {
			// The write result is unknown and the intent is still on the draft:
			// the user reconciles before any new publish.
			out.Reconcile = true
			out.Warnings = append(out.Warnings, "To reconcile without reposting the review, run: "+pending.Command())
		} else if posted.ReviewAttempted && !errors.Is(err, runner.ErrRefused) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("The review may already be on GitHub. Check the PR first; if the review is absent and the draft is still open, retry with: margo post %s", draftID))
		} else if !errors.Is(err, runner.ErrRefused) && !errors.Is(err, runner.ErrUsage) {
			out.Warnings = append(out.Warnings, fmt.Sprintf("If the draft is still open, retry with: margo post %s", draftID))
		}
		if p.Logf != nil {
			p.Logf("auto-post draft %s: %s", draftID, out.Error)
		}
		return out
	}
	if posted.ReviewID == 0 && posted.HTMLURL == "" {
		out.Status = "failed"
	}
	return out
}

// A missing primary is not evidence of rejection. Ordinary recovery can
// expire an intent or finalize a partial batch when its resume gate refuses.
// Neither transition is valid for an automatic receipt check.
type receiptLedger struct{ runner.Ledger }

func (receiptLedger) MarkPublishRejectedWithoutReview(id, token, publishID string) error {
	return store.ErrPublishPending
}

func (receiptLedger) CancelPublish(id, token, publishID string) error {
	return store.ErrPublishPending
}

func (l receiptLedger) FinishPublish(id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error {
	if record.Partial {
		return store.ErrPublishPending
	}
	return l.Ledger.FinishPublish(id, token, record, entries, keepIntent)
}

func (p RunnerPublisher) reconcileReceipt(ctx context.Context, draftID, intentID string) error {
	return p.reconcile(ctx, draftID, intentID, true)
}

func (p RunnerPublisher) Reconcile(ctx context.Context, draftID, intentID string) error {
	return p.reconcile(ctx, draftID, intentID, false)
}

func (p RunnerPublisher) reconcile(ctx context.Context, draftID, intentID string, receiptOnly bool) error {
	cfg, err := p.loadForPost()
	if err != nil {
		return err
	}
	ghClient := p.githubClient()
	// Startup reconciliation recovers an already-started publish intent (which
	// may have been initiated manually or under earlier watch rules). Do not
	// block recovery of already-landed part reviews using new-publish auto-post
	// rules; only verify PR openness/non-draft status and publishing account.
	allow := func(pr gh.PR) bool {
		if pr.Draft || pr.State != "open" {
			return false
		}
		if ghClient != nil && !strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), strings.TrimSpace(ghClient.User)) {
			return false
		}
		return true
	}
	if ghClient != nil {
		ctx = ghClient.BindPublication(ctx)
	}
	var ledger runner.Ledger = p.Book
	if receiptOnly {
		ledger = receiptLedger{ledger}
		allow = nil // Never send a missing primary or resume a partial batch.
	}
	_, err = runner.Reconcile(ctx, runner.Deps{
		Config: cfg, Ledger: ledger, GitHub: ghClient, NewGitHub: p.NewGitHub,
		SkipDraft: true, AllowAutoPost: allow,
		CanWriteReview: p.CanWriteReview, WriteReviewAvailable: p.WriteReviewAvailable, Now: p.Now,
	}, draftID, intentID)
	// Label and reply failures can surface only as a pending receipt.
	// A new attempt must start with a fresh binding and author check.
	if ghClient != nil && errors.Is(err, store.ErrPublishPending) && !errors.Is(err, gh.ErrPublicationCredentialChanged) {
		if changed := ghClient.CheckPublicationCredential(ctx); changed != nil {
			return errors.Join(err, changed)
		}
	}
	return err
}

// publishAccountOf names the account that may publish a draft the publisher
// just deferred. The verified client login wins over the configured name.
func publishAccountOf(cfg store.Config, client *gh.Client) string {
	if client != nil {
		if login := strings.TrimSpace(client.User); login != "" {
			return login
		}
	}
	return strings.TrimSpace(cfg.GitHub.User)
}

func (p RunnerPublisher) loadForPost() (store.Config, error) {
	if p.LoadForPost != nil {
		return p.LoadForPost()
	}
	return store.LoadConfig()
}

func (p RunnerPublisher) loadForAutoPost() (store.Config, string, error) {
	if p.LoadForAutoPost != nil {
		return p.LoadForAutoPost()
	}
	cfg, err := p.loadForPost()
	return cfg, cfg.GitHub.User, err
}

func (p RunnerPublisher) githubClient() *gh.Client {
	if p.GitHubFunc != nil {
		return p.GitHubFunc()
	}
	return p.GitHub
}

type replyChecks struct {
	client   *gh.Client
	attempt  Attempt
	closed   map[int64]bool
	rejected map[state.RecheckKey]bool
	excluded map[int64]bool
}

// Keep the original inbox key. Only the live check follows the push head.
func (v replyChecks) verify(ctx context.Context, pending []followup.Recheck, targeted bool) ([]followup.Recheck, error) {
	clear(v.rejected)
	clear(v.excluded)
	var accepted []followup.Recheck
	for _, q := range pending {
		filtered, err := followup.FilterReply(ctx, v.client, v.attempt.replyLogin, v.attempt.replyViewer, q, v.attempt.Head, v.excluded)
		switch {
		case errors.Is(err, followup.ErrThreadClosed):
			v.closed[q.ID] = true
		case !targeted && errors.Is(err, followup.ErrInvalidTrigger):
			v.rejected[q.Key()] = true
			for _, t := range q.Triggers {
				v.excluded[t.CommentID] = true
			}
			continue
		case err != nil:
			return nil, err
		}
		accepted = append(accepted, filtered)
	}
	return accepted, nil
}

func (checks replyChecks) prepare(ctx context.Context, req *runner.PRRequest, target *followup.Recheck) error {
	a := checks.attempt
	initial := a.Pending
	if target != nil && len(initial) == 0 {
		initial = []followup.Recheck{*target}
	}
	accepted, err := checks.verify(ctx, initial, target != nil)
	if err != nil {
		return err
	}
	if target != nil {
		key := target.Key()
		for i := range accepted {
			if accepted[i].Key() == key {
				req.Target = &accepted[i]
				break
			}
		}
	}
	if target != nil && req.Target == nil {
		return followup.ErrInvalidTrigger
	}
	req.Pending, req.ExcludedReplies = accepted, checks.excluded
	if refresh := a.RefreshPending; refresh != nil {
		req.RefreshPending = func(ctx context.Context) ([]followup.Recheck, error) {
			pending, err := refresh(ctx)
			if err != nil {
				return nil, err
			}
			return checks.verify(ctx, pending, false)
		}
	}
	return nil
}
