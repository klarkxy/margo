package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

type Tracker interface {
	Stage(stage string)
	Head(sha string)
}

type Ledger interface {
	LoadDraft(id string) (store.Draft, error)
	PRFindings(repo string, number int) ([]store.PRFinding, error)
	LatestPostedDraft(owner, repo string, number int) (store.Draft, bool, error)
	SaveDraft(d *store.Draft) error
	ClaimDraft(id string) (store.Draft, string, error)
	RenewClaim(id, token string) error
	ReleaseDraft(id, token string) error
	MarkDraftStale(id string) error
	BeginPublish(id, token string, intent store.PublishIntent) (store.PublishIntent, error)
	SaveUnconfirmedReviews(id, token, publishID string, parts, pending []int64) error
	SetUnconfirmedVerdict(id, token, publishID, verdict string) error
	MarkPublishRejected422(id, token, publishID string) error
	MarkPublishRejectedWithoutReview(id, token, publishID string) error
	MarkPublishRateLimited(id, token, publishID string) error
	CancelPublish(id, token, publishID string) error
	FinishPublish(id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error
	SavePublishEffects(id, token, publishID string, labelsSynced bool, pendingReplies map[string]int64, replies map[int64]int64, complete bool) error
}

func (d Deps) newGitHub(ctx context.Context) (*gh.Client, error) {
	factory := d.NewGitHub
	if factory == nil {
		factory = gh.NewClientFor
	}
	return factory(ctx, d.Config.GitHub.User)
}

type Deps struct {
	receiptOnly      bool
	NewGitHub        func(context.Context, string) (*gh.Client, error)
	Config           store.Config
	Ledger           Ledger
	GitHub           *gh.Client
	Pool             *review.WorkerPool
	Live             *review.LiveTracker
	AttemptID        string
	Checkpoints      *review.CheckpointStore
	RetriesRemaining int
	Tracker          Tracker
	Stderr           io.Writer
	SkipDraft        bool
	AllowAutoPost    func(gh.PR) bool

	// ReviewGuard binds a fresh manual confirmation to the exact payload
	// rendered under the draft claim. A new intent needs separate consent.
	ReviewGuard func(store.Draft, ReviewPlan) bool

	CanWriteReview              func(owner, repo string) error
	RetryForbiddenPublishWrites bool
	WriteReviewAvailable        func(owner, repo string) bool
	IsEndpointHealthy           func(model string) bool
	OnFailover                  func(failedModel string, err error)
	Now                         func() time.Time
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

type trackedDraftFacts interface {
	HasTrackedPostedDraft(owner, repo string, number int) bool
}

type PRRequest struct {
	ExcludedReplies map[int64]bool
	RefreshPending  func(context.Context) ([]followup.Recheck, error)
	// ExpectedHead pins this attempt to the selected commit.
	ExpectedHead string
	Target       *followup.Recheck
	Pending      []followup.Recheck

	Owner               string
	Repo                string
	Number              int
	Me                  string
	ReviewersKnown      bool
	RequestedReviewers  []string
	HasPostedDraft      bool
	HasPostedDraftKnown bool
	Model               string
	Effort              string
	Plan                string
	Timeout             string
	// MaxLines caps the review scope by changed lines. The caller decides
	// whether a limit applies; zero means no limit.
	MaxLines  int
	SkipNoOp  bool
	Full      bool
	Fresh     bool
	Priority  bool
	Intensity string
	FSBackend string
}

type PRResult struct {
	RecheckInput []followup.Recheck
	Language     string
	Draft        store.Draft
	Review       review.Result
	Model        string
	Effort       string
	ModelSource  string
	ClosedPR     *gh.PR
	PRUnverified bool
	Pull         *gh.Pull
	SkippedNoOp  bool
}

type PostResult struct {
	ReviewID        int64
	HTMLURL         string
	Warnings        []string `json:"warnings,omitempty"`
	Reconciled      bool     `json:"reconciled,omitempty"`
	ReviewAttempted bool     `json:"-"`
	DraftIncomplete bool     `json:"-"`
}

var ErrRefused = errors.New("refused")

// ErrPartialAbandon reports that earlier batch review(s) already landed on
// GitHub and were recorded as a partial receipt because the remaining batches
// could not safely be published (e.g., PR closed, HEAD moved, or rejected).
var ErrPartialAbandon = errors.New("partial review abandoned")
var ErrTooLarge = errors.New("too_large")
var ErrUsage = errors.New("usage")
var ErrAutoPostSkipped = errors.New("automatic review no longer eligible")
var ErrDraftPR = errors.New("pull request is draft")

func usageErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, args...))
}

func refusedErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

func tooLargeErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTooLarge, fmt.Sprintf(format, args...))
}

// reviewedLines counts added and deleted lines in the files this review will
// read. Excluded files (lockfiles, generated files, binaries, size limits) are
// not part of the review scope and do not count.
func reviewedLines(set *diff.Set) int {
	if set == nil {
		return 0
	}
	total := 0
	for _, f := range set.Reviewed() {
		total += f.ChangedLines()
	}
	return total
}

func validatePlanAndTimeout(cfg store.Config, planFlag, timeoutFlag string) error {
	plan := ResolvePlan(cfg.Plan, planFlag)
	if plan != "survey" && plan != "groups" {
		return usageErrorf("unknown plan %q", plan)
	}
	timeoutValue := timeoutFlag
	if timeoutValue == "" {
		timeoutValue = cfg.Timeout
	}
	if timeoutValue == "" {
		return nil
	}
	timeout, err := time.ParseDuration(timeoutValue)
	if err != nil {
		return usageErrorf("invalid timeout %q: %v", timeoutValue, err)
	}
	if timeout < 0 {
		return usageErrorf("invalid timeout %q: duration must not be negative", timeoutValue)
	}
	return nil
}

func ValidatePRRequest(cfg store.Config, req PRRequest) error {
	if err := validatePlanAndTimeout(cfg, req.Plan, req.Timeout); err != nil {
		return err
	}
	if req.FSBackend != "" && !store.ValidCLIFSBackend(req.FSBackend) {
		return usageErrorf("unknown fs backend %q", req.FSBackend)
	}
	if !store.ValidIntensity(req.Intensity) {
		return usageErrorf("unknown intensity %q (must be light, medium, or heavy)", req.Intensity)
	}
	if req.Model != "" {
		return validatePRModel(cfg, req.Model)
	}
	for _, r := range cfg.Routes {
		if r.Model != "" && (len(r.Authors) > 0 || len(r.Who) > 0) {
			return nil
		}
	}
	resolved, err := store.ResolveRunFor(cfg, store.RunScope{
		Repo:     FindRepoEntryByName(cfg, req.Owner, req.Repo),
		RepoName: req.Owner + "/" + req.Repo,
	})
	if err != nil {
		for _, person := range cfg.People {
			if person.Model != "" {
				return nil
			}
		}
		return nil
	}
	if resolved.ModelSource == "config" {
		for _, person := range cfg.People {
			if person.Model != "" {
				return nil
			}
		}
	}
	return validatePRModel(cfg, resolved.Model)
}

func validatePRModel(cfg store.Config, model string) error {
	if err := llm.ValidateModelSelection(cfg, model); err != nil {
		return usageErrorf("%v", err)
	}
	return nil
}

var executeReview = ExecuteReview

func PreparePRReview(ctx context.Context, d Deps, req PRRequest) (PRResult, error) {
	readClass := gh.ReadPrepare
	if req.Priority {
		readClass = gh.ReadInteractive
	}
	ctx = gh.WithReadClass(ctx, readClass)
	out := PRResult{}
	if err := ValidatePRRequest(d.Config, req); err != nil {
		return out, err
	}
	if d.Ledger == nil {
		return out, fmt.Errorf("runner ledger is nil")
	}
	if !validGitHubName(req.Owner) || !validGitHubName(req.Repo) {
		return out, fmt.Errorf("invalid GitHub owner or repo name %q", req.Owner+"/"+req.Repo)
	}
	if d.Tracker != nil {
		d.Tracker.Stage("prepare")
	}
	stderr := writerOrDiscard(d.Stderr)
	client := d.GitHub
	if client == nil {
		var err error
		client, err = d.newGitHub(ctx)
		if err != nil {
			return out, err
		}
	}
	if q := req.Target; q != nil {
		head := q.Head
		if book, ok := d.Ledger.(targetLedger); ok {
			key := q.Key()
			if row, eligible := book.RecheckTarget(q.PR, key); eligible {
				head = row.RecheckHead(key)
			}
		}
		if head == "" || (req.ExpectedHead != "" && !strings.EqualFold(req.ExpectedHead, head)) {
			return out, refusedErrorf("invalid recheck head")
		}
		req.ExpectedHead = head
	}
	pr, prFetchedAt, err := preparePRWithTime(ctx, client, req, time.Now())
	if err != nil {
		// Access failures can conceal a PR. Transport errors and throttling
		// (including secondary limits reported as 403) use normal retry policy.
		var apiErr *gh.APIError
		if errors.As(err, &apiErr) && !apiErr.RateLimited {
			switch apiErr.Status {
			case 401, 403:
				out.PRUnverified = true
			case 404, 410:
				out.PRUnverified = true
				return out, refusedErrorf("PR %s/%s#%d not found on GitHub (HTTP %d)", req.Owner, req.Repo, req.Number, apiErr.Status)
			}
		}
		return out, err
	}
	if !pr.Matches(req.Owner, req.Repo, req.Number) || (pr.State == "open" && pr.HeadSHA == "") {
		out.PRUnverified = true
		return out, refusedErrorf("cannot verify PR %s/%s#%d", req.Owner, req.Repo, req.Number)
	}
	if d.Tracker != nil && pr.HeadSHA != "" {
		d.Tracker.Head(pr.HeadSHA)
	}
	if pr.State != "open" {
		if pr.State == "closed" {
			out.ClosedPR = &pr
		} else {
			out.PRUnverified = true
		}
		return out, refusedErrorf("PR %s/%s#%d is %s; only open PRs can be reviewed", req.Owner, req.Repo, req.Number, pr.State)
	}
	pull := pr.Pull()
	out.Pull = &pull
	if req.ExpectedHead != "" && !strings.EqualFold(req.ExpectedHead, pr.HeadSHA) {
		return out, refusedErrorf("PR %s/%s#%d head changed from %s to %s", req.Owner, req.Repo, req.Number, req.ExpectedHead, pr.HeadSHA)
	}
	if pr.Locked {
		writable := false
		if d.CanWriteReview != nil {
			writable = d.CanWriteReview(req.Owner, req.Repo) == nil
		}
		if !writable {
			fmt.Fprintf(writerOrDiscard(d.Stderr), "warning: conversation locked; the review account is not a collaborator; posting this review will be refused\n")
		}
	}
	repoEntry := FindRepoEntryByName(d.Config, req.Owner, req.Repo)
	person := store.FindPerson(d.Config, pr.Author)
	me := strings.TrimSpace(req.Me)
	if me == "" {
		me = strings.TrimSpace(d.Config.GitHub.User)
	}
	if me == "" && client != nil {
		me = strings.TrimSpace(client.User)
		if me == "" && store.RoutesUseWho(store.EffectiveRoutes(d.Config)) {
			if login, idErr := client.VerifyIdentity(ctx); idErr == nil && strings.TrimSpace(login) != "" {
				me = strings.TrimSpace(login)
			}
		}
	}
	reviewersKnown := req.ReviewersKnown
	requestedReviewers := req.RequestedReviewers
	if pull.ReviewersKnown {
		reviewersKnown = true
		requestedReviewers = pull.RequestedReviewers
	}
	hasPostedDraft := req.HasPostedDraft
	if !hasPostedDraft && !req.HasPostedDraftKnown && d.Ledger != nil {
		if facts, ok := d.Ledger.(trackedDraftFacts); ok {
			hasPostedDraft = facts.HasTrackedPostedDraft(req.Owner, req.Repo, req.Number)
		}
	}
	settings, err := store.ResolveRunFor(d.Config, store.RunScope{
		Repo:               repoEntry,
		Person:             person,
		RepoName:           req.Owner + "/" + req.Repo,
		Author:             pr.Author,
		AuthorAssociation:  pr.AuthorAssociation,
		Me:                 me,
		ReviewersKnown:     reviewersKnown,
		RequestedReviewers: requestedReviewers,
		HasPostedDraft:     hasPostedDraft,
		Flags:              store.RunFlags{Model: req.Model, Effort: req.Effort, Timeout: req.Timeout, Plan: req.Plan, Intensity: req.Intensity},
	})
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrUsage, err)
	}
	out.Language = settings.Language
	out.Model = settings.Model
	out.Effort = settings.Effort
	out.ModelSource = settings.ModelSource
	if err := validatePRModel(d.Config, settings.Model); err != nil {
		return out, err
	}
	repoKey := strings.ToLower(req.Owner + "/" + req.Repo)
	rows, err := d.Ledger.PRFindings(repoKey, req.Number)
	if err != nil {
		return out, err
	}
	var known []finding.Finding
	var priorRows []store.PRFinding
	var baseline store.Draft
	var baselineOK bool
	var originalHead string
	if q := req.Target; q != nil {
		row, head, err := recheckTarget(d.Ledger, rows, req)
		if err != nil {
			return out, err
		}
		originalHead = head
		priorRows = []store.PRFinding{row}
		req.Pending = append(slices.Clone(req.Pending), *q)
		d.Checkpoints = nil
	} else {
		for _, row := range rows {
			switch row.Status {
			case store.PRFindingOpen, store.PRFindingUnclear, store.PRFindingDismissed, store.PRFindingRebutted:
				known = append(known, row.Finding)
			}
			if row.Status == store.PRFindingOpen || row.Status == store.PRFindingUnclear {
				priorRows = append(priorRows, row)
			}
		}
		baseline, baselineOK, err = d.Ledger.LatestPostedDraft(req.Owner, req.Repo, req.Number)
		if err != nil {
			return out, err
		}
	}
	plan := settings.Plan
	prRef := &source.PRRef{Owner: req.Owner, Repo: req.Repo, Number: req.Number, Title: pr.Title, Body: pr.Body, Author: pr.Author}
	metaCtx, cancelMeta := context.WithCancel(ctx)
	defer cancelMeta()
	var stderrMu sync.Mutex
	warnf := func(format string, args ...any) {
		stderrMu.Lock()
		fmt.Fprintf(stderr, format, args...)
		stderrMu.Unlock()
	}
	var metaWG sync.WaitGroup
	defer func() {
		cancelMeta()
		metaWG.Wait()
	}()
	var priors []source.PriorFinding
	var discussionErr error
	var discussion []gh.PullComment
	newHead := baselineOK && !strings.EqualFold(pr.HeadSHA, baseline.HeadSHA)
	regularRows := priorRows
	if req.Target == nil {
		priorRows, req.Pending, err = pushRecheckRows(d.Ledger, rows, regularRows, req)
		if err != nil {
			return out, err
		}
		if req.SkipNoOp && !req.Full && len(req.Pending) == 0 && len(priorRows) == 0 &&
			CanTryFastNoOpSync(baseline, baselineOK, rows) &&
			!fastNoOpAlreadyChecked(ctx, client, req, pr.HeadSHA, baseline.ID) &&
			IsFastNoOpSync(ctx, client, req.Owner, req.Repo, pr, baseline) {
			fmt.Fprintf(stderr, "incremental review: 0 changed PR files and no recheck work (verified without git fetch); skipping no-op review\n")
			out.SkippedNoOp = true
			return out, nil
		}
	}
	var discussionOnce sync.Once
	var discussionReadFailed bool
	loadDiscussion := func(ctx context.Context) {
		discussionOnce.Do(func() {
			comments, cerr := client.ListPullComments(ctx, req.Owner, req.Repo, req.Number)
			if cerr != nil && req.Target != nil {
				discussionErr = cerr
				return
			}
			if cerr != nil {
				discussionReadFailed = true
				if !errors.Is(cerr, context.Canceled) && !errors.Is(cerr, context.DeadlineExceeded) {
					warnf("warning: could not read pull comments: %v\n", cerr)
				}
			}
			discussion = comments
		})
	}
	// Start GitHub metadata fetches (pull comments + linked issues) concurrently
	// with repository setup/clone so network API calls overlap local git work.
	discussionStarted := false
	if len(priorRows) > 0 && (newHead || len(req.Pending) > 0) {
		discussionStarted = true
		metaWG.Go(func() {
			loadDiscussion(metaCtx)
		})
	}
	var fetchedIssues []source.LinkedIssue
	var discoveryNote string
	if req.Target == nil {
		prSnapshot := *prRef
		metaWG.Go(func() {
			fetchedIssues, discoveryNote = linkedIssues(metaCtx, client, prSnapshot)
		})
	}
	repoDir, remote, err := resolveRepoAndRemote(ctx, d.Config, req.Owner, req.Repo)
	if err != nil {
		return out, err
	}
	// If repository setup took long enough to expire the PR detail (for example,
	// a first-time clone), re-verify the live PR before git fetch so head
	// changes return ErrRefused with the updated Pull.
	if !PreparePRFresh(prFetchedAt, time.Now()) {
		refreshed, refreshErr := client.GetPR(ctx, req.Owner, req.Repo, req.Number)
		if refreshErr != nil {
			var apiErr *gh.APIError
			if errors.As(refreshErr, &apiErr) && !apiErr.RateLimited {
				switch apiErr.Status {
				case 401, 403:
					out.PRUnverified = true
				case 404, 410:
					out.PRUnverified = true
					return out, refusedErrorf("PR %s/%s#%d not found on GitHub (HTTP %d)", req.Owner, req.Repo, req.Number, apiErr.Status)
				}
			}
			return out, refreshErr
		}
		if !refreshed.Matches(req.Owner, req.Repo, req.Number) || (refreshed.State == "open" && refreshed.HeadSHA == "") {
			out.PRUnverified = true
			return out, refusedErrorf("cannot verify PR %s/%s#%d", req.Owner, req.Repo, req.Number)
		}
		if d.Tracker != nil && refreshed.HeadSHA != "" {
			d.Tracker.Head(refreshed.HeadSHA)
		}
		if refreshed.State != "open" {
			if refreshed.State == "closed" {
				out.ClosedPR = &refreshed
			} else {
				out.PRUnverified = true
			}
			return out, refusedErrorf("PR %s/%s#%d is %s; only open PRs can be reviewed", req.Owner, req.Repo, req.Number, refreshed.State)
		}
		refreshedPull := refreshed.Pull()
		out.Pull = &refreshedPull
		if req.ExpectedHead != "" && !strings.EqualFold(req.ExpectedHead, refreshed.HeadSHA) {
			return out, refusedErrorf("PR %s/%s#%d head changed from %s to %s", req.Owner, req.Repo, req.Number, req.ExpectedHead, refreshed.HeadSHA)
		}
		pr = refreshed
		prRef.Title, prRef.Body, prRef.Author = pr.Title, pr.Body, pr.Author
		newHead = baselineOK && !strings.EqualFold(pr.HeadSHA, baseline.HeadSHA)
		// Wait for any pre-clone metadata fetches, then refresh pull comments
		// and linked issues against the newly verified PR state (both new reply
		// comments and GitHub closingIssuesReferences can change without a body edit).
		metaWG.Wait()
		if len(priorRows) > 0 && (newHead || len(req.Pending) > 0) {
			discussionStarted = true
			discussionOnce = sync.Once{}
			discussion = nil
			discussionErr = nil
			discussionReadFailed = false
			metaWG.Go(func() {
				loadDiscussion(metaCtx)
			})
		}
		if req.Target == nil {
			prSnapshot := *prRef
			metaWG.Go(func() {
				fetchedIssues, discoveryNote = linkedIssues(metaCtx, client, prSnapshot)
			})
		}
	}
	skippedFiles := baselineOK && !req.Full && skippedUnreviewedFiles(baseline)
	incremental := baselineOK && !req.Full && !skippedFiles
	opts := source.PROptions{
		OriginalHead:   originalHead,
		TargetOnly:     req.Target != nil,
		FSBackend:      cmp.Or(req.FSBackend, d.Config.FS.Backend, store.DefaultFSBackend),
		LayerFS:        d.Config.FS.LayerFS,
		RepoDir:        repoDir,
		Remote:         remote,
		PR:             prRef,
		HeadSHA:        pr.HeadSHA,
		BaseSHA:        pr.BaseSHA,
		BaseRef:        pr.BaseRef,
		GeneratedGlobs: store.GeneratedGlobsFor(d.Config, repoEntry),
	}
	if baselineOK {
		opts.SinceSizeExcluded = postedSizeExclusions(baseline)
		if incremental && opts.SinceSizeExcluded != nil {
			opts.Since, opts.SinceMergeBase = baseline.HeadSHA, baseline.BaseSHA
		} else if len(opts.SinceSizeExcluded) > 0 {
			opts.OriginalHead = baseline.HeadSHA
		}
	}
	input, cleanup, err := source.PreparePR(ctx, opts)
	if err != nil {
		cancelMeta()
		metaWG.Wait()
		return out, err
	}
	defer cleanup()
	metaWG.Wait()
	if discussionErr != nil {
		return out, discussionErr
	}
	if discussionStarted && metaCtx.Err() == nil {
		for _, row := range priorRows {
			prior, requested := threadPrior(req, pr.HTMLURL, row, discussion)
			if newHead || requested {
				priors = append(priors, prior)
			}
		}
	}
	if input.MergeStatus != source.MergeStatusZeroDiff &&
		((pr.Mergeable != nil && !*pr.Mergeable) || strings.EqualFold(pr.MergeableState, "dirty")) {
		input.MergeStatus = source.MergeStatusConflict
	}
	if incremental && opts.SinceSizeExcluded == nil {
		input.FullReason = "last published review lacks reliable full PR size exclusions"
	}
	if skippedFiles {
		reasons := skippedUnreviewedReasons(baseline)
		if len(reasons) == 1 && reasons[0] == diff.ExclusionGroupLimit {
			input.FullReason = "last published review skipped files over the group limit"
		} else if len(reasons) > 0 {
			names := make([]string, 0, len(reasons))
			for _, reason := range reasons {
				names = append(names, string(reason))
			}
			input.FullReason = "last published review skipped files (" + strings.Join(names, ", ") + ")"
		} else if baseline.Coverage != nil && baseline.Coverage.IsIncomplete() {
			input.FullReason = "last published review had incomplete coverage (" + string(baseline.Coverage.Status) + ")"
		} else if len(baseline.IncompleteDirections) > 0 {
			input.FullReason = "last published review had incomplete directions"
		} else {
			input.FullReason = "last published review was incomplete"
		}
	}
	if req.Target == nil && input.MergeStatus == source.MergeStatusZeroDiff {
		fmt.Fprintf(stderr, "%s\n", zeroNetDiffWarning(input))
		result := zeroNetDiffReviewResult(input, settings.Language, out.Model, out.Effort, out.ModelSource)
		out.Review = result
		excluded := make([]store.DraftExcluded, 0, len(result.Excluded))
		for _, item := range result.Excluded {
			excluded = append(excluded, store.DraftExcluded{Path: item.Path, Reason: item.Reason})
		}
		out.Draft = store.Draft{
			Owner:              req.Owner,
			Repo:               req.Repo,
			Number:             req.Number,
			Title:              pr.Title,
			HTMLURL:            pr.HTMLURL,
			BaseSHA:            input.MergeBase,
			HeadSHA:            input.Head,
			Model:              out.Model,
			Effort:             out.Effort,
			Plan:               plan,
			Intensity:          settings.Intensity,
			Language:           settings.Language,
			Assessment:         finding.CloneAssessment(result.Assessment),
			Findings:           result.Findings,
			Excluded:           excluded,
			AnchorSizeExcluded: draftSizeExclusions(input, excluded),
			Warnings:           result.Warnings,
			Since:              input.Since,
			FullReason:         input.FullReason,
		}
		if d.Tracker != nil {
			d.Tracker.Stage("save")
		}
		return out, nil
	}
	if req.Target == nil && req.MaxLines > 0 {
		if lines := reviewedLines(input.Diff); lines > req.MaxLines {
			// Skip before any model call: an oversized PR would only burn the
			// job timeout and the token budget.
			return out, tooLargeErrorf("%d lines, over the %d line limit", lines, req.MaxLines)
		}
	}
	if input.PR != nil {
		input.PR.Issues = fetchedIssues
		input.PR.DiscoveryNote = discoveryNote
	}
	input.Known = known
	input.Prior = priors
	if baselineOK && input.FullReason != "" {
		fmt.Fprintf(stderr, "full review: %s\n", input.FullReason)
	}
	if baselineOK && input.IncrementalReason != "" && input.Anchor != nil {
		fmt.Fprintf(stderr, "incremental review (%s): %d of %d files changed since the last published review\n", input.IncrementalReason, len(input.Diff.Reviewed()), len(input.Anchor.Reviewed()))
	}
	if isNoOpIncremental(ctx, req, input, priors, discussionReadFailed) {
		fmt.Fprintf(stderr, "incremental review: 0 changed PR files and no recheck work; skipping no-op review\n")
		out.SkippedNoOp = true
		return out, nil
	}
	var progress func(string)
	if d.Tracker != nil {
		progress = d.Tracker.Stage
	}
	recheckInput := req.Pending
	var refresh func(context.Context) ([]source.PriorFinding, error)
	if req.Target == nil && req.RefreshPending != nil && len(rows) > 0 && newHead {
		refresh = func(ctx context.Context) ([]source.PriorFinding, error) {
			pending, err := req.RefreshPending(ctx)
			if err != nil {
				return nil, err
			}
			fresh := req
			fresh.Pending = pending
			candidates, accepted, err := pushRecheckRows(d.Ledger, rows, regularRows, fresh)
			if err != nil {
				return nil, err
			}
			if len(candidates) > 0 {
				loadDiscussion(ctx)
			}
			fresh.Pending = accepted
			updated := make([]source.PriorFinding, 0, len(candidates))
			for _, row := range candidates {
				prior, _ := threadPrior(fresh, pr.HTMLURL, row, discussion)
				updated = append(updated, prior)
			}
			recheckInput = accepted
			return updated, nil
		}
	}
	var onModel func(model, source string)
	if mt, ok := d.Tracker.(interface{ Model(string, string) }); ok {
		onModel = mt.Model
	}
	result, err := executeReview(ctx, d.Config, ReviewOptions{
		RefreshPrior:      refresh,
		Discussions:       reviewDiscussions(client, input.PR),
		TargetOnly:        req.Target != nil,
		OriginalHead:      originalHead,
		Model:             settings.Model,
		Effort:            settings.Effort,
		EffortSource:      settings.EffortSource,
		Language:          settings.Language,
		Plan:              plan,
		Intensity:         settings.Intensity,
		ModelSource:       settings.ModelSource,
		IdleTimeout:       settings.IdleTimeout,
		IdleSource:        settings.IdleSource,
		Timeout:           activeReviewTimeout(ctx, settings, d.AttemptID != ""),
		shareTimeout:      d.AttemptID != "" && settings.TimeoutSource == "default",
		Stderr:            stderr,
		Progress:          progress,
		OnModel:           onModel,
		Pool:              d.Pool,
		Priority:          req.Priority,
		Live:              d.Live,
		AttemptID:         d.AttemptID,
		PR:                fmt.Sprintf("%s/%s#%d", req.Owner, req.Repo, req.Number),
		Checkpoints:       d.Checkpoints,
		Fresh:             req.Fresh,
		RetriesRemaining:  d.RetriesRemaining,
		IsEndpointHealthy: d.IsEndpointHealthy,
		OnFailover:        d.OnFailover,
	}, input)
	out.RecheckInput = recheckInput
	result.ApplyCoverageAssessment()
	out.Review = result
	if result.Model != "" {
		out.Model = result.Model
		out.Effort = result.Effort
	}
	if result.ModelSource != "" {
		out.ModelSource = result.ModelSource
	}
	if err != nil || req.Target != nil {
		return out, err
	}
	linkResolvedHistory(result.Findings, rows, req, pr.HTMLURL)
	excluded := make([]store.DraftExcluded, 0, len(result.Excluded))
	for _, item := range result.Excluded {
		excluded = append(excluded, store.DraftExcluded{Path: item.Path, Reason: item.Reason})
	}
	draft := store.Draft{
		Owner:                req.Owner,
		Repo:                 req.Repo,
		Number:               req.Number,
		Title:                pr.Title,
		HTMLURL:              pr.HTMLURL,
		BaseSHA:              input.MergeBase,
		HeadSHA:              input.Head,
		Model:                out.Model,
		Effort:               out.Effort,
		Plan:                 plan,
		Intensity:            settings.Intensity,
		Language:             settings.Language,
		Assessment:           finding.CloneAssessment(result.Assessment),
		Findings:             result.Findings,
		Excluded:             excluded,
		AnchorSizeExcluded:   draftSizeExclusions(input, excluded),
		LogDir:               result.LogDir,
		IncompleteDirections: result.IncompleteDirections,
		Coverage:             store.CloneCoverageSummary(result.Coverage),
		Warnings:             result.Warnings,
		Since:                input.Since,
		FullReason:           input.FullReason,
		Rechecks:             result.Rechecks,

		RecheckApprovalWithheld: result.RecheckApprovalWithheld,
	}
	for _, report := range result.Agents {
		if report.Kind == "reviewer" && report.Direction != "" {
			draft.ReviewDirections = append(draft.ReviewDirections, report.Direction)
		}
	}
	out.Draft = draft
	if d.Tracker != nil {
		d.Tracker.Stage("save")
	}
	return out, nil
}

func ParseDropIDs(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(text, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func ValidateDropIDs(d store.Draft, drops []string) (map[string]bool, []string) {
	valid := map[string]bool{}
	for _, f := range d.Findings {
		valid[f.ID] = true
	}
	drop := map[string]bool{}
	var unknown []string
	for _, id := range drops {
		if !valid[id] {
			unknown = append(unknown, id)
			continue
		}
		drop[id] = true
	}
	return drop, unknown
}

func sameDropSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

func claimPostError(id string, err error) error {
	switch {
	case errors.Is(err, store.ErrDraftPosted):
		return fmt.Errorf("%w: draft %q has already been posted", ErrRefused, id)
	case errors.Is(err, store.ErrDraftNotOpen), errors.Is(err, store.ErrDraftBusy), errors.Is(err, store.ErrRecheckPending):
		return fmt.Errorf("%w: %w", ErrRefused, err)
	default:
		return err
	}
}

var finishPublish = func(l Ledger, id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error {
	return l.FinishPublish(id, token, record, entries, keepIntent)
}
var markPublishRateLimited = func(l Ledger, id, token, publishID string) error {
	return l.MarkPublishRateLimited(id, token, publishID)
}

var claimRenewInterval = time.Minute
var (
	markPostedRetryDelay = 200 * time.Millisecond
	resolutionReplyDelay = time.Second
)

func startClaimRenewal(ledger Ledger, id, token string) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(claimRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = ledger.RenewClaim(id, token)
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func publicationDraft(ledger Ledger, draft store.Draft) (store.Draft, map[string]int64, error) {
	if draft.Posted != nil {
		if len(draft.Posted.Rechecks) > 0 {
			draft.Rechecks = slices.Clone(draft.Posted.Rechecks)
			return draft, maps.Clone(draft.Posted.RecheckCommentIDs), nil
		}
		if len(draft.Rechecks) == 0 {
			return draft, nil, nil
		}
	} else if intent := draft.PublishIntent; intent != nil && intent.Rechecks != nil {
		draft.Rechecks = slices.Clone(intent.Rechecks)
		return draft, maps.Clone(intent.RecheckCommentIDs), nil
	}
	commentIDs := map[string]int64{}
	if ledger == nil {
		return draft, commentIDs, nil
	}
	rows, err := ledger.PRFindings(draft.Owner+"/"+draft.Repo, draft.Number)
	if err != nil {
		return draft, commentIDs, err
	}
	rechecked := make(map[string]int, len(draft.Rechecks))
	for i, recheck := range draft.Rechecks {
		rechecked[recheck.ID] = i
	}
	draft.Rechecks = slices.Clone(draft.Rechecks)
	for _, row := range rows {
		f := row.Finding
		if row.CommentID != 0 {
			commentIDs[f.ID] = row.CommentID
		}
		if draft.Posted != nil || (row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear) {
			continue
		}
		prior := finding.Recheck{
			ID: f.ID, Status: row.Status, Kind: f.Kind, Severity: f.Severity,
			Title: f.Title, Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine,
		}
		if i, ok := rechecked[f.ID]; ok {
			if draft.Rechecks[i].ExecutionFailed {
				// Keep the prior blocker in the summary and verdict without
				// treating this failed attempt as a new ledger decision.
				prior.ExecutionFailed = true
				draft.Rechecks[i] = prior
			}
			continue
		}
		draft.Rechecks = append(draft.Rechecks, prior)
	}
	return draft, commentIDs, nil
}

func labelsConfigured(labels store.LabelsConfig) bool {
	return labels.Approved != "" || labels.ChangesRequested != "" || labels.NeedsDecision != "" || labels.ReReview != "" || labels.Reviewer != ""
}

func configuredVerdictLabel(labels store.LabelsConfig, verdict string) string {
	switch verdict {
	case sink.VerdictApproved:
		return labels.Approved
	case sink.VerdictChangesRequested:
		return labels.ChangesRequested
	case sink.VerdictNeedsDecision:
		return labels.NeedsDecision
	default:
		return ""
	}
}

func syncReviewLabels(ctx context.Context, client *gh.Client, labels store.LabelsConfig, draft store.Draft, verdict string, permanentWriteError func(error) bool, warn func(string, ...any)) bool {
	if !labelsConfigured(labels) {
		return true
	}
	repoLabels, err := client.ListRepoLabels(ctx, draft.Owner, draft.Repo)
	if err != nil {
		warn("could not list repository labels: %v", err)
		return false
	}
	currentLabels, err := client.ListIssueLabels(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		warn("could not list pull request labels: %v", err)
		return false
	}
	repoSet := map[string]bool{}
	for _, name := range repoLabels {
		repoSet[name] = true
	}
	currentSet := map[string]bool{}
	for _, name := range currentLabels {
		currentSet[name] = true
	}
	target := configuredVerdictLabel(labels, verdict)
	managed := []string{labels.Approved, labels.ChangesRequested, labels.NeedsDecision, labels.ReReview}
	removed := map[string]bool{}
	ok := true
	rateLimited := false
	for _, name := range managed {
		if name == "" || name == target || removed[name] || !currentSet[name] {
			continue
		}
		removed[name] = true
		if err := client.RemoveIssueLabel(ctx, draft.Owner, draft.Repo, draft.Number, name); err != nil {
			warn("could not remove label %q: %v", name, err)
			ok = ok && permanentWriteError(err)
			var apiErr *gh.APIError
			if errors.As(err, &apiErr) && apiErr.RateLimited {
				rateLimited = true
				break
			}
			continue
		}
		delete(currentSet, name)
	}
	if rateLimited {
		return false
	}
	var add []string
	queued := map[string]bool{}
	missingWarned := map[string]bool{}
	addCandidate := func(name string) {
		if name == "" || currentSet[name] || queued[name] {
			return
		}
		if !repoSet[name] {
			if !missingWarned[name] {
				warn("label %q does not exist in %s/%s; skipped", name, draft.Owner, draft.Repo)
				missingWarned[name] = true
			}
			return
		}
		queued[name] = true
		add = append(add, name)
	}
	addCandidate(target)
	addCandidate(labels.Reviewer)
	if len(add) == 0 {
		return ok
	}
	if err := client.AddIssueLabels(ctx, draft.Owner, draft.Repo, draft.Number, add); err != nil {
		warn("could not add labels %q: %v", strings.Join(add, ", "), err)
		return ok && permanentWriteError(err)
	}
	return ok
}

func permanentPublishEffectError(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.RateLimited {
		return false
	}
	switch apiErr.Status {
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity:
		return true
	default:
		return false
	}
}

func previewDraftInputs(ledger Ledger, d store.Draft, drop map[string]bool) (store.Draft, map[string]bool, map[string]int64, error) {
	if d.PublishIntent != nil {
		drop, _ = ValidateDropIDs(d, d.PublishIntent.Dropped)
	} else if d.Posted != nil {
		drop, _ = ValidateDropIDs(d, d.Posted.Dropped)
	} else if drop == nil {
		drop, _ = ValidateDropIDs(d, d.RetryDrops)
	}
	publication, commentIDs, err := publicationDraft(ledger, d)
	if err != nil {
		return store.Draft{}, nil, nil, fmt.Errorf("could not read prior findings: %w", err)
	}
	if d.Posted == nil && d.PublishIntent != nil && d.PublishIntent.Verdict != "" {
		publication.Posted = &store.PostRecord{Dropped: d.PublishIntent.Dropped, Verdict: d.PublishIntent.Verdict, InlineMinSeverity: d.PublishIntent.InlineMinSeverity}
	}
	return publication, drop, commentIDs, nil
}

func publishMarker(id string) string {
	return sink.PublishMarker(id)
}

func publishPartMarker(id string) string {
	return sink.PublishPartMarker(id)
}

func reconciliationError(id string, err error) error {
	return &store.PublishPendingError{DraftID: id, Cause: err}
}

func rejectedPublishCleared(draftID string) string {
	return "rejected publish intent cleared; no review was sent; run margo post " + draftID + " to preview and confirm a fresh publish with the saved exclusions"
}

func definitivelyRejectedReview(err error) bool {
	var notSent *gh.ReviewNotSentError
	if errors.As(err, &notSent) {
		return true
	}
	return definitivelyRejectedByGitHub(err)
}

// definitivelyRejectedByGitHub reports an explicit non-rate-limited HTTP 3xx/4xx
// rejection response from GitHub's POST review endpoint, excluding local
// preflight ReviewNotSentError failures where no request reached GitHub.
func definitivelyRejectedByGitHub(err error) bool {
	var notSent *gh.ReviewNotSentError
	if errors.As(err, &notSent) {
		return false
	}
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Method != http.MethodPost || apiErr.RateLimited {
		return false
	}
	switch apiErr.Status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusConflict, http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity, http.StatusUnavailableForLegalReasons:
		return true
	default:
		return false
	}
}

const AmbiguousPublishGrace = 2 * time.Minute

func uniqueReviewIDs(reviews []gh.ReviewResult) []int64 {
	var ids []int64
	seen := make(map[int64]bool, len(reviews))
	for _, r := range reviews {
		if r.ID > 0 && !seen[r.ID] {
			seen[r.ID] = true
			ids = append(ids, r.ID)
		}
	}
	return ids
}

func quarantinedFindingIDs(findings []finding.Finding) []string {
	if len(findings) == 0 {
		return nil
	}
	ids := make([]string, 0, len(findings))
	seen := make(map[string]bool, len(findings))
	for _, f := range findings {
		if f.ID != "" && !seen[f.ID] {
			seen[f.ID] = true
			ids = append(ids, f.ID)
		}
	}
	return ids
}

func inferredBodyQuarantined(body string, expectedInline []gh.ReviewComment) []string {
	if body == "" || len(expectedInline) == 0 {
		return nil
	}
	inlineIDs := make(map[string]bool, len(expectedInline))
	for _, c := range expectedInline {
		if id, ok := sink.ParseFindingMetadata(c.Body); ok {
			inlineIDs[id] = true
		}
	}
	var quarantined []string
	for _, id := range sink.ParseBodyFindingIDs(body) {
		if inlineIDs[id] {
			quarantined = append(quarantined, id)
		}
	}
	return quarantined
}

// partialAbandonError signals that partial batch reviews already landed on
// GitHub and the draft was finalized with a partial receipt because recovery
// could not safely submit more reviews to the target PR/commit.
type partialAbandonError struct {
	result PostResult
	cause  error
}

func (e *partialAbandonError) Error() string { return e.cause.Error() }
func (e *partialAbandonError) Unwrap() error { return e.cause }

func finalizePartialReceipt(ctx context.Context, d Deps, client *gh.Client, draft, publication store.Draft, drop map[string]bool, commentIDs map[string]int64, intent store.PublishIntent, parts []gh.PullReview, token string, cause error) (PostResult, error) {
	partIDs := make([]int64, 0, len(parts))
	allowedParts := make(map[int64]bool, len(parts))
	for _, part := range parts {
		if part.ID > 0 && !allowedParts[part.ID] {
			allowedParts[part.ID] = true
			partIDs = append(partIDs, part.ID)
		}
	}
	if len(partIDs) == 0 {
		return PostResult{}, cause
	}
	landedCommentIDs := make(map[string]int64)
	var publisherID int64
	for _, partID := range partIDs {
		partComments, err := client.ListReviewComments(ctx, draft.Owner, draft.Repo, draft.Number, partID)
		if err != nil {
			return PostResult{}, fmt.Errorf("%w; could not inspect landed partial review %d: %w", cause, partID, err)
		}
		for _, comment := range partComments {
			if comment.ID <= 0 || comment.InReplyToID != 0 || (comment.ReviewID != 0 && !allowedParts[comment.ReviewID]) {
				continue
			}
			id, ok := sink.ParseFindingMetadata(comment.Body)
			if !ok {
				continue
			}
			if comment.AuthorID > 0 && publisherID == 0 {
				publisherID = comment.AuthorID
			}
			landedCommentIDs[id] = comment.ID
		}
	}
	_, _, postedFindings, skippedFindings := sink.GitHubReview(publication, drop, commentIDs)
	entries := make([]store.PRFinding, 0, len(landedCommentIDs)+len(skippedFindings))
	for _, f := range postedFindings {
		cid := landedCommentIDs[f.ID]
		if cid == 0 {
			continue
		}
		entries = append(entries, store.PRFinding{
			Repo:            strings.ToLower(draft.Owner + "/" + draft.Repo),
			Number:          draft.Number,
			Finding:         f,
			Status:          store.PRFindingOpen,
			CommentID:       cid,
			PostedDraftID:   draft.ID,
			LastCheckedHead: draft.HeadSHA,
		})
	}
	for _, f := range skippedFindings {
		if drop[f.ID] {
			entries = append(entries, store.PRFinding{
				Repo:            strings.ToLower(draft.Owner + "/" + draft.Repo),
				Number:          draft.Number,
				Finding:         f,
				Status:          store.PRFindingDismissed,
				PostedDraftID:   draft.ID,
				LastCheckedHead: draft.HeadSHA,
			})
		}
	}
	first := parts[0]
	postedAt := first.SubmittedAt
	if postedAt.IsZero() {
		postedAt = time.Now().UTC()
	}
	record := store.PostRecord{
		ReviewID:          first.ID,
		ReviewIDs:         partIDs,
		Partial:           true,
		PublisherID:       publisherID,
		RootCommentIDs:    landedCommentIDs,
		HTMLURL:           first.HTMLURL,
		PostedAt:          postedAt,
		Dropped:           intent.Dropped,
		PublishID:         intent.ID,
		Verdict:           intent.Verdict,
		InlineMinSeverity: intent.InlineMinSeverity,
	}
	if err := retryPublishWrite(func() error {
		return finishPublish(d.Ledger, draft.ID, token, record, entries, false)
	}); err != nil {
		return PostResult{}, fmt.Errorf("%w; could not record partial receipt: %w", cause, err)
	}
	msg := fmt.Sprintf("recorded %d already-landed batch review(s) as a partial receipt and cleared pending intent", len(partIDs))
	res := PostResult{
		ReviewAttempted: true,
		ReviewID:        record.ReviewID,
		HTMLURL:         record.HTMLURL,
		Warnings:        []string{msg},
	}
	return res, fmt.Errorf("%w: %w; %s", ErrPartialAbandon, cause, msg)
}

func validateRecoveryPR(ctx context.Context, d Deps, client *gh.Client, draft store.Draft) (abandonReason string, err error) {
	if d.CanWriteReview != nil {
		if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
			return "", err
		}
	}
	pr, err := client.GetPR(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		return "", fmt.Errorf("cannot verify PR %s/%s#%d: %w", draft.Owner, draft.Repo, draft.Number, err)
	}
	if !pr.Matches(draft.Owner, draft.Repo, draft.Number) || (pr.State != "closed" && (pr.State != "open" || pr.HeadSHA == "")) {
		return fmt.Sprintf("cannot verify PR %s/%s#%d", draft.Owner, draft.Repo, draft.Number), nil
	}
	if pr.State != "open" {
		return fmt.Sprintf("PR %s/%s#%d is %s", draft.Owner, draft.Repo, draft.Number, pr.State), nil
	}
	if !strings.EqualFold(pr.HeadSHA, draft.HeadSHA) {
		return fmt.Sprintf("PR %s/%s#%d head moved from %s to %s", draft.Owner, draft.Repo, draft.Number, draft.HeadSHA, pr.HeadSHA), nil
	}
	if pr.Locked && d.WriteReviewAvailable != nil && !d.WriteReviewAvailable(draft.Owner, draft.Repo) {
		return "conversation locked; the review account is not a collaborator", nil
	}
	if d.SkipDraft && pr.Draft {
		return "", ErrDraftPR
	}
	if d.SkipDraft && (d.AllowAutoPost == nil || !d.AllowAutoPost(pr)) {
		return "", ErrAutoPostSkipped
	}
	return "", nil
}

func reconcileReview(ctx context.Context, d Deps, client *gh.Client, draft, publication store.Draft, drop map[string]bool, commentIDs map[string]int64, expectedInline []gh.ReviewComment, token string) (reviewReceipt, error) {
	if draft.Posted != nil {
		return verifySavedReview(ctx, client, draft, expectedInline)
	}
	intent := draft.PublishIntent
	found, err := findIntentReviews(ctx, client, draft)
	if err != nil {
		return reviewReceipt{}, err
	}
	if d.receiptOnly && found.primary.ID == 0 {
		return reviewReceipt{}, store.ErrPublishPending
	}
	var missing []int64
	if found.primary.ID == 0 && len(found.parts) > 0 {
		// A lost primary response can become visible in the cleanup read.
		// Reconcile everything submitted in either read before resuming.
		latest, err := findReviewsForCleanup(ctx, client, draft, *intent)
		if err != nil {
			// Preserve the verified first snapshot even if the second read fails.
			parts := found.submittedIDs(store.PostRecord{ReviewIDs: intent.PartReviewIDs})
			pending := found.pendingObservations(intent.PendingReviewIDs)
			return reviewReceipt{}, errors.Join(err, saveUnconfirmedReviews(d.Ledger, draft, token, parts, pending))
		}
		missing = latest.mergeEarlier(found)
		found = latest
	}
	pending, cleanupErr := found.recheckPending(ctx, client, draft, missing)
	submitted := found.submittedIDs(store.PostRecord{ReviewID: found.primary.ID, ReviewIDs: intent.PartReviewIDs})
	if found.primary.ID > 0 {
		quarantined := inferredBodyQuarantined(found.primary.Body, expectedInline)
		// Both earlier reads may have missed an already submitted primary.
		// Its verified header takes precedence over a later provisional pin.
		verdict := intent.Verdict
		if sent, ok := sink.ParseReviewVerdict(found.primary.Body, draft.HeadSHA); ok && sent != verdict {
			verdict = sent
			intent.LabelsSynced = false
		}
		record := store.PostRecord{
			ReviewID:          found.primary.ID,
			PublisherID:       found.primary.User.ID,
			ReviewIDs:         submitted,
			PendingReviewIDs:  pending,
			Quarantined:       quarantined,
			HTMLURL:           found.primary.HTMLURL,
			PostedAt:          found.primary.SubmittedAt,
			Dropped:           intent.Dropped,
			PublishID:         intent.ID,
			Verdict:           verdict,
			InlineMinSeverity: intent.InlineMinSeverity,
		}
		return reviewReceipt{PostRecord: record, cleanupErr: cleanupErr}, nil
	}
	if len(submitted) > 0 {
		// There is no primary receipt to hold this evidence yet. Do not
		// resend comments from a previously verified but now missing part.
		if err := saveUnconfirmedReviews(d.Ledger, draft, token, submitted, pending); err != nil {
			return reviewReceipt{}, err
		}
		if cleanupErr != nil {
			return reviewReceipt{}, cleanupErr
		}
		if len(submitted) != len(found.parts) {
			return reviewReceipt{}, errors.New("a previously submitted review batch is missing from the review list")
		}
		if err := found.deletePending(ctx, client, draft, submitted); err != nil {
			return reviewReceipt{}, err
		}
		if err := saveUnconfirmedReviews(d.Ledger, draft, token, submitted, nil); err != nil {
			return reviewReceipt{}, err
		}
		if intent.Rejected422 || intent.RejectedWithoutReview {
			res, abandonErr := finalizePartialReceipt(ctx, d, client, draft, publication, drop, commentIDs, *intent, found.parts, token, errors.New("subsequent batch was rejected by GitHub"))
			return reviewReceipt{}, &partialAbandonError{result: res, cause: abandonErr}
		}
		abandonReason, valErr := validateRecoveryPR(ctx, d, client, draft)
		if valErr != nil {
			if errors.Is(valErr, ErrDraftPR) || errors.Is(valErr, ErrAutoPostSkipped) {
				res, abandonErr := finalizePartialReceipt(ctx, d, client, draft, publication, drop, commentIDs, *intent, found.parts, token, valErr)
				return reviewReceipt{}, &partialAbandonError{result: res, cause: abandonErr}
			}
			return reviewReceipt{}, valErr
		}
		if abandonReason != "" {
			res, abandonErr := finalizePartialReceipt(ctx, d, client, draft, publication, drop, commentIDs, *intent, found.parts, token, errors.New(abandonReason))
			return reviewReceipt{}, &partialAbandonError{result: res, cause: abandonErr}
		}
		// Partial multi-batch publish landed earlier part review(s) before
		// failing. Inspect which inline findings already landed and publish
		// only the remaining batches plus the final primary review.
		skipInline := make(map[string]bool)
		partIDs := make([]int64, 0, len(found.parts))
		for _, part := range found.parts {
			partIDs = append(partIDs, part.ID)
			partComments, listErr := client.ListReviewComments(ctx, draft.Owner, draft.Repo, draft.Number, part.ID)
			if listErr != nil {
				return reviewReceipt{}, fmt.Errorf("could not inspect partial review %d before resuming: %w", part.ID, listErr)
			}
			for _, comment := range partComments {
				if comment.ID <= 0 || comment.InReplyToID != 0 || (comment.ReviewID != 0 && comment.ReviewID != part.ID) {
					continue
				}
				if id, ok := sink.ParseFindingMetadata(comment.Body); ok {
					skipInline[id] = true
				}
			}
		}
		// Only parts have landed. Pin the verdict used to render the new
		// primary before sending it, including when its response is lost.
		// An existing primary above keeps the original intent's verdict.
		if verdict := sink.Verdict(publication, drop); verdict != intent.Verdict {
			if err := d.Ledger.SetUnconfirmedVerdict(draft.ID, token, intent.ID, verdict); err != nil {
				return reviewReceipt{}, fmt.Errorf("save resumed review verdict: %w", err)
			}
			intent.Verdict, intent.LabelsSynced = verdict, false
		}
		pub, pubErr := sink.PublishGitHubReview(ctx, client, sink.PublishOptions{
			Owner:          draft.Owner,
			Repo:           draft.Repo,
			Number:         draft.Number,
			Draft:          publication,
			Drop:           drop,
			CommentIDs:     commentIDs,
			BodySuffix:     publishMarker(intent.ID),
			PartBodySuffix: publishPartMarker(intent.ID),
			SkipInlineIDs:  skipInline,
			CleanupPending: func(cctx context.Context, submitted []gh.ReviewResult) error {
				return cleanupPendingIntentReviews(cctx, client, draft, *intent, append(slices.Clone(partIDs), uniqueReviewIDs(submitted)...))
			},
		})
		if pubErr != nil {
			if len(pub.Reviews) != 0 {
				landed := append(slices.Clone(partIDs), uniqueReviewIDs(pub.Reviews)...)
				if saveErr := saveUnconfirmedReviews(d.Ledger, draft, token, landed, nil); saveErr != nil {
					return reviewReceipt{}, errors.Join(pubErr, saveErr)
				}
			}
			var apiErr *gh.APIError
			if definitivelyRejectedByGitHub(pubErr) && !(errors.As(pubErr, &apiErr) && apiErr.RateLimited) {
				if errors.As(pubErr, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity {
					if markErr := d.Ledger.MarkPublishRejected422(draft.ID, token, intent.ID); markErr != nil {
						return reviewReceipt{}, fmt.Errorf("%w; could not record rejection: %w", pubErr, markErr)
					}
					if cleanErr := cleanupPendingIntentReviews(ctx, client, draft, *intent, append(slices.Clone(partIDs), uniqueReviewIDs(pub.Reviews)...)); cleanErr != nil {
						return reviewReceipt{}, fmt.Errorf("%w; rejected review cleanup is pending: %w", pubErr, cleanErr)
					}
				} else {
					if markErr := d.Ledger.MarkPublishRejectedWithoutReview(draft.ID, token, intent.ID); markErr != nil {
						return reviewReceipt{}, fmt.Errorf("%w; could not record rejection: %w", pubErr, markErr)
					}
				}
				allParts := append([]gh.PullReview(nil), found.parts...)
				for _, r := range pub.Reviews {
					if r.ID > 0 {
						allParts = append(allParts, gh.PullReview{ID: r.ID, HTMLURL: r.HTMLURL, SubmittedAt: r.SubmittedAt})
					}
				}
				res, abandonErr := finalizePartialReceipt(ctx, d, client, draft, publication, drop, commentIDs, *intent, allParts, token, pubErr)
				return reviewReceipt{}, &partialAbandonError{result: res, cause: abandonErr}
			}
			return reviewReceipt{}, pubErr
		}
		if pub.Primary.ID <= 0 {
			return reviewReceipt{}, errors.New("GitHub did not return a review ID")
		}
		if pub.Primary.SubmittedAt.IsZero() {
			return reviewReceipt{}, errors.New("GitHub did not return a review submission time")
		}
		allReviewIDs := append(partIDs, uniqueReviewIDs(pub.Reviews)...)
		return reviewReceipt{PostRecord: store.PostRecord{
			ReviewID:          pub.Primary.ID,
			PublisherID:       pub.Primary.User.ID,
			ReviewIDs:         allReviewIDs,
			Quarantined:       quarantinedFindingIDs(pub.Quarantined),
			HTMLURL:           pub.Primary.HTMLURL,
			PostedAt:          pub.Primary.SubmittedAt,
			Dropped:           intent.Dropped,
			PublishID:         intent.ID,
			Verdict:           intent.Verdict,
			InlineMinSeverity: intent.InlineMinSeverity,
		}}, nil
	}
	var review gh.PullReview
	if len(found.unsubmitted) > 0 {
		review = found.unsubmitted[0]
	}
	if intent.RateLimited {
		if review.ID != 0 {
			return reviewReceipt{}, fmt.Errorf("GitHub review %d matching the rate-limited publish intent is not submitted; check the PR before retrying", review.ID)
		}
		return reviewReceipt{}, d.Ledger.CancelPublish(draft.ID, token, intent.ID)
	}
	if !intent.Rejected422 && !intent.RejectedWithoutReview {
		startedAt := intent.StartedAt
		if startedAt.IsZero() {
			startedAt = draft.CreatedAt
		}
		if !startedAt.IsZero() && !d.now().Before(startedAt.Add(AmbiguousPublishGrace)) {
			if err := found.deletePending(ctx, client, draft, nil); err != nil {
				return reviewReceipt{}, err
			}
			if err := d.Ledger.MarkPublishRejectedWithoutReview(draft.ID, token, intent.ID); err != nil {
				return reviewReceipt{}, err
			}
			return reviewReceipt{}, d.Ledger.CancelPublish(draft.ID, token, intent.ID)
		}
		return reviewReceipt{}, errors.New("no matching submitted review found on GitHub; no new review was sent")
	}
	if err := found.deletePending(ctx, client, draft, nil); err != nil {
		return reviewReceipt{}, err
	}
	return reviewReceipt{}, d.Ledger.CancelPublish(draft.ID, token, intent.ID)
}

func markMovedRepoDraftStale(d Deps, draft store.Draft, err error) error {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || (apiErr.Status != http.StatusMovedPermanently && apiErr.Status != http.StatusPermanentRedirect) {
		return nil
	}
	if d.Ledger != nil {
		if staleErr := d.Ledger.MarkDraftStale(draft.ID); staleErr != nil {
			if d.Stderr != nil {
				fmt.Fprintf(d.Stderr, "warning: could not mark moved-repo draft %s stale: %v\n", draft.ID, staleErr)
			}
			return refusedErrorf("repository %s/%s moved or renamed (HTTP %d); could not mark draft stale: %v", draft.Owner, draft.Repo, apiErr.Status, staleErr)
		}
	}
	return refusedErrorf("repository %s/%s moved or renamed (HTTP %d); draft marked stale", draft.Owner, draft.Repo, apiErr.Status)
}

func checkPublishPR(ctx context.Context, d Deps, client *gh.Client, draft store.Draft) (gh.PR, error) {
	draftID := draft.ID
	pr, err := client.GetPR(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		if movedErr := markMovedRepoDraftStale(d, draft, err); movedErr != nil {
			return gh.PR{}, movedErr
		}
		return gh.PR{}, fmt.Errorf("cannot verify PR %s/%s#%d: %w", draft.Owner, draft.Repo, draft.Number, err)
	}
	if !pr.Matches(draft.Owner, draft.Repo, draft.Number) || (pr.State != "closed" && (pr.State != "open" || pr.HeadSHA == "")) {
		return gh.PR{}, refusedErrorf("cannot verify PR %s/%s#%d", draft.Owner, draft.Repo, draft.Number)
	}
	if pr.State != "open" {
		// Automatic publication must defer closure cleanup to the versioned engine.
		if !d.SkipDraft && pr.State == "closed" {
			_ = d.Ledger.MarkDraftStale(draftID)
		}
		return gh.PR{}, refusedErrorf("PR %s/%s#%d is %s; only open PRs can be reviewed", draft.Owner, draft.Repo, draft.Number, pr.State)
	}
	if !strings.EqualFold(pr.HeadSHA, draft.HeadSHA) {
		_ = d.Ledger.MarkDraftStale(draftID)
		return gh.PR{}, refusedErrorf("draft is stale; run margo pr again")
	}
	if pr.Locked && d.WriteReviewAvailable != nil && !d.WriteReviewAvailable(draft.Owner, draft.Repo) {
		return gh.PR{}, refusedErrorf("conversation locked; the review account is not a collaborator")
	}
	if d.SkipDraft && pr.Draft {
		return gh.PR{}, ErrDraftPR
	}
	return pr, nil
}

func Post(ctx context.Context, d Deps, draftID string, drops []string, confirm func(draft store.Draft, preview string) bool) (PostResult, error) {
	return post(ctx, d, draftID, drops, confirm, "")
}

// ReconcileReceipt records a confirmed primary locally. It must not resume a
// batch, discard an uncertain intent or perform remote follow-up writes.
func ReconcileReceipt(ctx context.Context, d Deps, draftID, intentID string) (PostResult, error) {
	d.receiptOnly = true
	return Reconcile(ctx, d, draftID, intentID)
}

func Reconcile(ctx context.Context, d Deps, draftID, intentID string) (PostResult, error) {
	if intentID == "" {
		return PostResult{}, usageErrorf("publish intent ID is required")
	}
	return post(ctx, d, draftID, nil, nil, intentID)
}

func post(ctx context.Context, d Deps, draftID string, drops []string, confirm func(draft store.Draft, preview string) bool, intentID string) (PostResult, error) {
	if d.Ledger == nil {
		return PostResult{}, fmt.Errorf("runner ledger is nil")
	}
	draft, token, err := d.Ledger.ClaimDraft(draftID)
	if err != nil {
		return PostResult{}, claimPostError(draftID, err)
	}
	stopRenewal := startClaimRenewal(d.Ledger, draftID, token)
	defer func() {
		stopRenewal()
		_ = d.Ledger.ReleaseDraft(draftID, token)
	}()
	// Recheck new automatic posts on the claimed copy. Startup reconciliation
	// must still be able to recover a receipt for an existing, pinned intent.
	if d.SkipDraft && intentID == "" && draft.BlocksAutoPost() {
		return PostResult{DraftIncomplete: true}, ErrAutoPostSkipped
	}
	if d.CanWriteReview != nil {
		if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
			return PostResult{}, err
		}
	}
	if d.ReviewGuard != nil && (draft.PublishIntent != nil || draft.Reply != nil) {
		return PostResult{}, refusedErrorf("draft changed; review its publication status again")
	}
	if intentID != "" && (draft.PublishIntent == nil || draft.PublishIntent.ID != intentID) {
		return PostResult{}, refusedErrorf("publish intent changed; refresh the draft before trying again")
	}
	if draft.PublishIntent != nil {
		if drops != nil && !sameDropSet(drops, draft.PublishIntent.Dropped) {
			return PostResult{}, reconciliationError(draftID, errors.New("cannot change exclusions on an existing publish intent"))
		}
		drops = draft.PublishIntent.Dropped
	} else if confirm == nil {
		return PostResult{}, fmt.Errorf("confirm callback is nil")
	} else if drops == nil {
		drops = draft.RetryDrops
	}
	drop, unknown := ValidateDropIDs(draft, drops)
	if len(unknown) > 0 {
		return PostResult{}, usageErrorf("unknown drop ids: %s", strings.Join(unknown, ", "))
	}
	client := d.GitHub
	if client == nil {
		var err error
		client, err = d.newGitHub(ctx)
		if err != nil {
			return PostResult{}, err
		}
	}
	if draft.Reply != nil {
		if d.receiptOnly {
			return PostResult{}, store.ErrPublishPending
		}
		return postReply(ctx, d, client, draft, token, confirm)
	}
	ctx = client.BindPublication(ctx)
	publication, commentIDs, err := publicationDraft(d.Ledger, draft)
	if err != nil {
		return PostResult{}, fmt.Errorf("could not read prior findings: %w", err)
	}
	inlineMinSeverity := store.DraftInlineMinSeverity(draft, d.Config)
	publication.InlineMinSeverity = inlineMinSeverity
	body, comments, postedFindings, skippedFindings := sink.GitHubReview(publication, drop, commentIDs)
	plan := reviewPlan(draft, body, comments, commentIDs)
	if d.ReviewGuard != nil && !d.ReviewGuard(draft, plan) {
		return PostResult{}, refusedErrorf("review preview changed; preview the draft again")
	}
	recheckCommentIDs := make(map[string]int64)
	for _, recheck := range publication.Rechecks {
		if id := commentIDs[recheck.ID]; id != 0 {
			recheckCommentIDs[recheck.ID] = id
		}
	}
	if inlineMinSeverity == store.InlineMinSeverityNone {
		for _, f := range postedFindings {
			if id := commentIDs[f.ID]; id > 0 {
				recheckCommentIDs[f.ID] = id
			}
		}
	}
	var result PostResult
	var record reviewReceipt
	resolutionCommentIDs := plan.ResolutionCommentIDs
	var postedReviewIDs []int64
	expectedComments := comments
	if draft.PublishIntent != nil {
		result.ReviewAttempted = true
		record, err = reconcileReview(ctx, d, client, draft, publication, drop, commentIDs, comments, token)
		if err != nil {
			// A supplemental lookup can fail before we reach comment repair.
			// Do not hide the durable receipt or signal a successful recovery.
			if posted := draft.Posted; posted != nil && posted.ReviewID > 0 && (posted.PublishID == "" || posted.PublishID == draft.PublishIntent.ID) {
				result.ReviewID, result.HTMLURL = posted.ReviewID, posted.HTMLURL
				result.Warnings = append(result.Warnings, "Review already submitted. Receipt reconciliation is still pending. Check the original publishing account and review before retrying.")
			}
			var abandoned *partialAbandonError
			if errors.As(err, &abandoned) {
				if errors.Is(abandoned.cause, ErrPartialAbandon) {
					return abandoned.result, abandoned.cause
				}
				return abandoned.result, reconciliationError(draftID, abandoned.cause)
			}
			if errors.Is(err, ErrDraftPR) || errors.Is(err, ErrAutoPostSkipped) {
				return result, err
			}
			if draft.PublishIntent.Rejected422 || draft.PublishIntent.RejectedWithoutReview {
				err = fmt.Errorf("rejected review cleanup is pending: %w", err)
			}
			return result, reconciliationError(draftID, err)
		}
		if record.ReviewID == 0 {
			switch {
			case draft.PublishIntent.RateLimited:
				result.Warnings = append(result.Warnings, "no matching review found after rate limiting; no review was sent by reconciliation; run margo post "+draftID+" to preview and confirm a fresh publish with the saved exclusions")
			case draft.PublishIntent.Rejected422 || draft.PublishIntent.RejectedWithoutReview:
				result.Warnings = append(result.Warnings, rejectedPublishCleared(draftID))
			default:
				result.Warnings = append(result.Warnings, "no matching submitted review found on GitHub after grace window; stale publish intent cleared; run margo post "+draftID+" to preview and confirm a fresh publish with the saved exclusions")
			}
			return result, nil
		}
		postedReviewIDs = append([]int64(nil), record.ReviewIDs...)
	} else {
		pr, err := checkPublishPR(ctx, d, client, draft)
		if err != nil {
			return PostResult{}, err
		}
		if !confirm(draft, sink.DraftPreview(publication, drop, commentIDs)) {
			return PostResult{}, refusedErrorf("post aborted")
		}
		if d.CanWriteReview != nil {
			if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
				return PostResult{}, err
			}
		}
		// Only a fresh automatic publication is subject to this gate. A
		// manual post or reconciliation of an existing intent is unchanged.
		if d.SkipDraft && (d.AllowAutoPost == nil || !d.AllowAutoPost(pr)) {
			return PostResult{}, ErrAutoPostSkipped
		}
		intent, err := d.Ledger.BeginPublish(draftID, token, store.PublishIntent{
			AutoReplies: d.SkipDraft && len(draft.ReplyDraftIDs) > 0,
			StartedAt:   d.now().UTC(),
			Dropped:     drops, Verdict: sink.Verdict(publication, drop), ResolutionCommentIDs: resolutionCommentIDs,
			Rechecks: append([]finding.Recheck{}, publication.Rechecks...), RecheckCommentIDs: recheckCommentIDs,
			InlineMinSeverity: inlineMinSeverity,
		})
		if err != nil {
			return PostResult{}, claimPostError(draftID, err)
		}
		pub, err := sink.PublishGitHubReview(ctx, client, sink.PublishOptions{
			Owner:          draft.Owner,
			Repo:           draft.Repo,
			Number:         draft.Number,
			Draft:          publication,
			Drop:           drop,
			CommentIDs:     commentIDs,
			BodySuffix:     publishMarker(intent.ID),
			PartBodySuffix: publishPartMarker(intent.ID),
			CleanupPending: func(cctx context.Context, submitted []gh.ReviewResult) error {
				return cleanupPendingIntentReviews(cctx, client, draft, intent, uniqueReviewIDs(submitted))
			},
		})
		posted := pub.Primary
		if err == nil {
			if len(pub.Quarantined) > 0 {
				result.Warnings = append(result.Warnings, fmt.Sprintf("degraded %d inline comment(s) to the review body after GitHub 422 validation failure", len(pub.Quarantined)))
			}
			postedFindings = pub.Posted
			skippedFindings = pub.Skipped
			expectedComments = pub.PostedComments
			postedReviewIDs = uniqueReviewIDs(pub.Reviews)
		}
		var notSent *gh.ReviewNotSentError
		result.ReviewAttempted = !errors.As(err, &notSent) || len(pub.Reviews) > 0
		var apiErr *gh.APIError
		if err != nil && len(pub.Reviews) > 0 {
			draft.PublishIntent = &intent
			if saveErr := saveUnconfirmedReviews(d.Ledger, draft, token, uniqueReviewIDs(pub.Reviews), nil); saveErr != nil {
				return result, reconciliationError(draftID, errors.Join(err, saveErr))
			}
			// Earlier batch review(s) already landed on GitHub. For an explicit
			// deterministic GitHub 3xx/4xx rejection (never a preflight
			// ReviewNotSentError), clean up any leftover PENDING review and
			// persist the already-landed part reviews as a partial receipt so
			// the draft never becomes permanently wedged.
			if definitivelyRejectedByGitHub(err) && !(errors.As(err, &apiErr) && apiErr.RateLimited) {
				is422 := errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity
				if is422 {
					if markErr := d.Ledger.MarkPublishRejected422(draftID, token, intent.ID); markErr != nil {
						return result, reconciliationError(draftID, fmt.Errorf("%w; could not record rejection: %w", err, markErr))
					}
					if cleanErr := cleanupPendingIntentReviews(ctx, client, draft, intent, uniqueReviewIDs(pub.Reviews)); cleanErr != nil {
						return result, reconciliationError(draftID, fmt.Errorf("%w; rejected review cleanup is pending: %w", err, cleanErr))
					}
				} else {
					if markErr := d.Ledger.MarkPublishRejectedWithoutReview(draftID, token, intent.ID); markErr != nil {
						return result, reconciliationError(draftID, fmt.Errorf("%w; could not record rejection: %w", err, markErr))
					}
				}
				landedParts := make([]gh.PullReview, 0, len(pub.Reviews))
				for _, r := range pub.Reviews {
					if r.ID > 0 {
						landedParts = append(landedParts, gh.PullReview{ID: r.ID, HTMLURL: r.HTMLURL, SubmittedAt: r.SubmittedAt})
					}
				}
				partialRes, partialErr := finalizePartialReceipt(ctx, d, client, draft, publication, drop, commentIDs, intent, landedParts, token, err)
				if errors.Is(partialErr, ErrPartialAbandon) {
					return partialRes, partialErr
				}
				return result, reconciliationError(draftID, partialErr)
			}
			// Transient error after earlier batch review(s) landed: keep intent
			// pending so reconcile validates PR state and resumes unsent batches.
			return result, reconciliationError(draftID, err)
		} else if result.ReviewAttempted && errors.As(err, &apiErr) && apiErr.Status == http.StatusUnprocessableEntity {
			if markErr := d.Ledger.MarkPublishRejected422(draftID, token, intent.ID); markErr != nil {
				return result, reconciliationError(draftID, fmt.Errorf("%w; could not record rejection: %w", err, markErr))
			}
			intent.Rejected422 = true
			draft.PublishIntent = &intent
			var recoveryErr error
			record, recoveryErr = reconcileReview(ctx, d, client, draft, publication, drop, commentIDs, comments, token)
			if recoveryErr != nil {
				var abandoned *partialAbandonError
				if errors.As(recoveryErr, &abandoned) {
					if errors.Is(abandoned.cause, ErrPartialAbandon) {
						return abandoned.result, abandoned.cause
					}
					return abandoned.result, reconciliationError(draftID, abandoned.cause)
				}
				return result, reconciliationError(draftID, fmt.Errorf("%w; rejected review cleanup is pending: %w", err, recoveryErr))
			}
			if record.ReviewID == 0 {
				message := rejectedPublishCleared(draftID)
				result.Warnings = append(result.Warnings, message)
				return result, fmt.Errorf("%w: %w; %s", ErrRefused, err, message)
			}
			postedReviewIDs = append([]int64(nil), record.ReviewIDs...)
		} else if err != nil {
			if result.ReviewAttempted && errors.As(err, &apiErr) && apiErr.RateLimited {
				if markErr := retryPublishWrite(func() error {
					return markPublishRateLimited(d.Ledger, draftID, token, intent.ID)
				}); markErr != nil {
					err = fmt.Errorf("%w; could not record rate limit: %w", err, markErr)
				}
				return result, reconciliationError(draftID, err)
			}
			if definitivelyRejectedReview(err) {
				if markErr := d.Ledger.MarkPublishRejectedWithoutReview(draftID, token, intent.ID); markErr != nil {
					return result, reconciliationError(draftID, fmt.Errorf("%w; could not record rejection: %w", err, markErr))
				}
				if cancelErr := d.Ledger.CancelPublish(draftID, token, intent.ID); cancelErr != nil {
					return result, reconciliationError(draftID, fmt.Errorf("%w; could not clear rejected intent: %w", err, cancelErr))
				}
				message := rejectedPublishCleared(draftID)
				result.Warnings = append(result.Warnings, message)
				return result, fmt.Errorf("%w: %w; %s", ErrRefused, err, message)
			}
			return result, reconciliationError(draftID, err)
		} else {
			if posted.ID <= 0 {
				return result, reconciliationError(draftID, errors.New("GitHub did not return a review ID"))
			}
			if posted.SubmittedAt.IsZero() {
				return result, reconciliationError(draftID, errors.New("GitHub did not return a review submission time"))
			}
			record.PostRecord = store.PostRecord{
				ReviewID:    posted.ID,
				PublisherID: posted.User.ID,
				ReviewIDs:   postedReviewIDs,
				ReviewIDsComplete: len(postedReviewIDs) == len(pub.Reviews) && slices.Contains(postedReviewIDs, posted.ID) &&
					!slices.ContainsFunc(pub.Reviews, func(r gh.ReviewResult) bool { return r.SubmittedAt.IsZero() }),
				Quarantined:       quarantinedFindingIDs(pub.Quarantined),
				HTMLURL:           posted.HTMLURL,
				PostedAt:          posted.SubmittedAt,
				Dropped:           intent.Dropped,
				PublishID:         intent.ID,
				Verdict:           intent.Verdict,
				InlineMinSeverity: intent.InlineMinSeverity,
			}
		}
	}
	if len(record.Quarantined) > 0 {
		qSet := make(map[string]bool, len(record.Quarantined))
		for _, id := range record.Quarantined {
			qSet[id] = true
		}
		for i := range postedFindings {
			if qSet[postedFindings[i].ID] {
				postedFindings[i].Inline = false
			}
		}
		filtered := make([]gh.ReviewComment, 0, len(expectedComments))
		for _, c := range expectedComments {
			if id, ok := sink.ParseFindingMetadata(c.Body); ok && qSet[id] {
				continue
			}
			filtered = append(filtered, c)
		}
		expectedComments = filtered
	}
	if record.Verdict == "" {
		record.Verdict = sink.Verdict(publication, drop)
	}
	if record.InlineMinSeverity == "" {
		record.InlineMinSeverity = inlineMinSeverity
	}
	if draft.Posted == nil {
		record.Rechecks = publication.Rechecks
		record.RecheckCommentIDs = recheckCommentIDs
	}
	result.ReviewID, result.HTMLURL = record.ReviewID, record.HTMLURL
	warn := func(format string, args ...any) {
		result.Warnings = append(result.Warnings, fmt.Sprintf(format, args...))
	}
	postedCommentIDs := map[string]int64{}
	var commentsErr error
	if len(expectedComments) != 0 {
		if len(postedReviewIDs) == 0 && record.ReviewID > 0 {
			postedReviewIDs = []int64{record.ReviewID}
		}
		allowedReviews := make(map[int64]bool, len(postedReviewIDs))
		var reviewComments []gh.PullComment
		for _, reviewID := range postedReviewIDs {
			allowedReviews[reviewID] = true
			batchComments, listErr := client.ListReviewComments(ctx, draft.Owner, draft.Repo, draft.Number, reviewID)
			reviewComments = append(reviewComments, batchComments...)
			if listErr != nil {
				commentsErr = listErr
				break
			}
		}
		expectedIDs := make(map[string]bool, len(expectedComments))
		for _, expected := range expectedComments {
			if id, ok := sink.ParseFindingMetadata(expected.Body); ok {
				expectedIDs[id] = true
			}
		}
		publisherID := record.PublisherID
		for _, comment := range reviewComments {
			if comment.ID <= 0 || comment.InReplyToID != 0 || (comment.ReviewID != 0 && !allowedReviews[comment.ReviewID]) {
				continue
			}
			id, ok := sink.ParseFindingMetadata(comment.Body)
			if !ok || !expectedIDs[id] {
				continue
			}
			if _, seen := postedCommentIDs[id]; seen || (record.RootCommentIDs[id] != 0 && record.RootCommentIDs[id] != comment.ID) {
				postedCommentIDs[id] = 0
				continue
			}
			if comment.AuthorID > 0 {
				if publisherID != 0 && publisherID != comment.AuthorID {
					clear(postedCommentIDs)
					break
				}
				publisherID = comment.AuthorID
			}
			postedCommentIDs[id] = comment.ID
		}
		if commentsErr == nil {
			for _, expected := range expectedComments {
				id, ok := sink.ParseFindingMetadata(expected.Body)
				if !ok || postedCommentIDs[id] == 0 {
					commentsErr = errors.New("not all posted inline comments are available")
					break
				}
			}
		}
		if commentsErr != nil {
			warn("could not read posted review comments: %v", commentsErr)
		} else {
			record.PublisherID = publisherID
			record.RootCommentIDs = postedCommentIDs
		}
	}
	entries := make([]store.PRFinding, 0, len(postedFindings)+len(skippedFindings))
	for _, f := range postedFindings {
		cid := postedCommentIDs[f.ID]
		if inlineMinSeverity == store.InlineMinSeverityNone {
			cid = commentIDs[f.ID]
		}
		entries = append(entries, store.PRFinding{Repo: strings.ToLower(draft.Owner + "/" + draft.Repo), Number: draft.Number, Finding: f, Status: store.PRFindingOpen, CommentID: cid, PostedDraftID: draft.ID, LastCheckedHead: draft.HeadSHA})
	}
	for _, f := range skippedFindings {
		if drop[f.ID] {
			entries = append(entries, store.PRFinding{Repo: strings.ToLower(draft.Owner + "/" + draft.Repo), Number: draft.Number, Finding: f, Status: store.PRFindingDismissed, PostedDraftID: draft.ID, LastCheckedHead: draft.HeadSHA})
		}
	}
	labelsSynced := !labelsConfigured(d.Config.Labels) || (draft.PublishIntent != nil && draft.PublishIntent.LabelsSynced)
	effectsPending := !labelsSynced || len(resolutionCommentIDs) != 0
	// Persist the confirmed primary before cleanup. A failed DELETE must not
	// lead to another submission if the primary disappears from a later list.
	saveReceipt := func(rows []store.PRFinding) error {
		keep := commentsErr != nil || effectsPending || len(record.PendingReviewIDs) > 0
		return retryPublishWrite(func() error {
			return finishPublish(d.Ledger, draftID, token, record.PostRecord, rows, keep)
		})
	}
	if err := saveReceipt(entries); err != nil {
		return result, reconciliationError(draftID, fmt.Errorf("review was posted at %s, but saving the draft record failed: %w", record.HTMLURL, err))
	}
	if record.cleanupErr != nil {
		return result, reconciliationError(draftID, errors.Join(commentsErr, record.cleanupErr))
	}
	if d.receiptOnly {
		if commentsErr != nil {
			return result, reconciliationError(draftID, commentsErr)
		}
		return result, nil
	}
	for len(record.PendingReviewIDs) > 0 {
		id := record.PendingReviewIDs[0]
		if err := client.DeletePendingReview(ctx, draft.Owner, draft.Repo, draft.Number, id); err != nil {
			return result, reconciliationError(draftID, fmt.Errorf("clean up pending review %d: %w", id, err))
		}
		record.PendingReviewIDs = record.PendingReviewIDs[1:]
		if err := saveReceipt(nil); err != nil {
			return result, reconciliationError(draftID, fmt.Errorf("save pending review cleanup: %w", err))
		}
	}
	if effectsPending {
		permanentWriteError := permanentPublishEffectError
		if d.RetryForbiddenPublishWrites {
			permanentWriteError = func(err error) bool {
				var apiErr *gh.APIError
				if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
					return false
				}
				return permanentPublishEffectError(err)
			}
		}
		effectsCtx := ctx
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			grace := resolutionEffectsGrace(len(resolutionCommentIDs))
			var cancel context.CancelFunc
			effectsCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), grace)
			defer cancel()
		}
		saveEffects := func(complete bool) error {
			return retryPublishWrite(func() error {
				return d.Ledger.SavePublishEffects(draftID, token, record.PublishID, labelsSynced, resolutionCommentIDs, record.ReplyIDs, complete)
			})
		}
		if !labelsSynced {
			labelsSynced = syncReviewLabels(effectsCtx, client, d.Config.Labels, draft, record.Verdict, permanentWriteError, warn)
		}
		if record.ReplyIDs == nil {
			record.ReplyIDs = make(map[int64]int64)
		}
		effectsErr := finishResolutionReplies(effectsCtx, client, draft, record.PublishID, record.PublisherID, resolutionCommentIDs, record.ReplyIDs, func() error { return saveEffects(false) }, permanentWriteError, warn)
		if effectsErr == nil {
			complete := commentsErr == nil && labelsSynced && len(resolutionCommentIDs) == 0
			effectsErr = saveEffects(complete)
		}
		if effectsErr != nil {
			warn("could not record publication effects: %v", effectsErr)
			return result, reconciliationError(draftID, errors.Join(commentsErr, effectsErr))
		}
		if !labelsSynced || len(resolutionCommentIDs) != 0 {
			return result, reconciliationError(draftID, errors.Join(commentsErr, errors.New("GitHub labels or resolution replies still need reconciliation")))
		}
	}
	if commentsErr != nil {
		return result, reconciliationError(draftID, commentsErr)
	}
	result.Reconciled = draft.PublishIntent != nil
	return result, nil
}

func resolutionEffectsGrace(pendingReplies int) time.Duration {
	grace := 15 * time.Second
	if pendingReplies > 1 && resolutionReplyDelay > 0 {
		grace += time.Duration(pendingReplies-1) * resolutionReplyDelay
	}
	return min(grace, 2*time.Minute)
}

func finishResolutionReplies(ctx context.Context, client *gh.Client, draft store.Draft, publishID string, publisher int64, pending map[string]int64, replies map[int64]int64, save func() error, permanentWriteError func(error) bool, warn func(string, ...any)) error {
	if len(pending) == 0 {
		return nil
	}
	var existing []gh.PullComment
	if draft.Posted != nil {
		var err error
		existing, err = client.ListPullComments(ctx, draft.Owner, draft.Repo, draft.Number)
		if err != nil {
			warn("could not check existing resolution replies: %v", err)
			return nil
		}
	}
	resolvedThreads, err := client.ThreadResolution(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		warn("could not read thread resolution state: %v", err)
		if !permanentPublishEffectError(err) && !errors.Is(err, gh.ErrThreadResolutionForbidden) {
			return nil
		}
	}
	postedAny := false
	for _, recheck := range draft.Rechecks {
		commentID := pending[recheck.ID]
		if recheck.ExecutionFailed || recheck.Status != finding.RecheckResolved || commentID == 0 {
			continue
		}
		body := sink.ResolvedReply(draft.Language, recheck.ID, draft.HeadSHA, recheck.Note)
		marked := body + "\n\n" + publishMarker(publishID)
		matched, found := sink.MatchResolution(existing, commentID, publisher, body, publishID)
		if found {
			if matched == 0 {
				warn("cannot uniquely identify existing reply to finding %s", recheck.ID)
				continue
			}
			replies[matched] = commentID
		}
		if !found && !resolvedThreads[commentID] {
			if postedAny && resolutionReplyDelay > 0 {
				timer := time.NewTimer(resolutionReplyDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					warn("stopped remaining resolution replies: %v", ctx.Err())
					return nil
				case <-timer.C:
				}
			}
			postedAny = true
			id, err := client.ReplyToComment(ctx, draft.Owner, draft.Repo, draft.Number, commentID, marked)
			if err == nil && id > 0 {
				replies[id] = commentID
			}
			if err == nil && id <= 0 {
				err = errors.New("GitHub did not return a reply ID")
			}
			if err != nil {
				warn("could not reply to finding %s: %v", recheck.ID, err)
				var apiErr *gh.APIError
				if errors.As(err, &apiErr) && apiErr.RateLimited {
					break
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					break
				}
				if !permanentWriteError(err) {
					continue
				}
			}
		}
		delete(pending, recheck.ID)
		if err := save(); err != nil {
			return err
		}
	}
	return nil
}

func retryPublishWrite(write func() error) error {
	err := write()
	for attempt := 0; err != nil && attempt < 3; attempt++ {
		time.Sleep(markPostedRetryDelay)
		err = write()
	}
	return err
}

func skippedUnreviewedFiles(d store.Draft) bool {
	if d.IsIncomplete() {
		return true
	}
	for _, item := range d.Excluded {
		switch item.Reason {
		case diff.ExclusionGroupLimit, diff.ExclusionTimedOut, diff.ExclusionAgentFailed:
			return true
		}
	}
	return false
}

func skippedUnreviewedReasons(d store.Draft) []diff.ExclusionReason {
	order := []diff.ExclusionReason{diff.ExclusionGroupLimit, diff.ExclusionTimedOut, diff.ExclusionAgentFailed}
	seen := map[diff.ExclusionReason]bool{}
	for _, item := range d.Excluded {
		seen[item.Reason] = true
	}
	var out []diff.ExclusionReason
	for _, reason := range order {
		if seen[reason] {
			out = append(out, reason)
		}
	}
	return out
}

func reviewDiscussions(client *gh.Client, pr *source.PRRef) *tools.Discussions {
	if client == nil || pr == nil || pr.Number <= 0 {
		return nil
	}
	bodies := make(map[int]gh.DiscussionComment, len(pr.Issues)+1)
	bodies[pr.Number] = gh.DiscussionComment{Author: pr.Author, Body: pr.Body}
	var relatedPRs []int
	for _, issue := range pr.Issues {
		if issue.ReadError != "" || issue.Number == pr.Number {
			continue
		}
		switch issue.Relation {
		case "", "closing", "requirement", "mention", "related PR":
			bodies[issue.Number] = gh.DiscussionComment{Author: issue.Author, Body: issue.Body, CreatedAt: issue.CreatedAt, UpdatedAt: issue.UpdatedAt}
			if issue.Relation == "related PR" {
				relatedPRs = append(relatedPRs, issue.Number)
			}
		}
	}
	d := tools.NewDiscussions(client, pr.Owner, pr.Repo, pr.Number, bodies)
	d.MarkPRs(relatedPRs...)
	return d
}

func populateLinkedIssue(item *source.LinkedIssue, issue gh.Issue) {
	item.Title, item.State, item.Author = issue.Title, issue.State, issue.Author
	item.CreatedAt, item.UpdatedAt = issue.CreatedAt, issue.UpdatedAt
	item.CommentCount, item.DiscussionError = issue.CommentCount, issue.DiscussionError
	item.Body = issue.Body
	if issue.IsPR {
		item.Relation = "related PR"
		return
	}
	for _, comment := range issue.Comments {
		item.Comments = append(item.Comments, source.IssueComment{Author: comment.Author, Body: comment.Body})
	}
}

func linkedIssues(ctx context.Context, client *gh.Client, pr source.PRRef) ([]source.LinkedIssue, string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	refs, note := client.DiscoverIssues(ctx, pr.Owner, pr.Repo, pr.Number, pr.Body)
	if len(refs) == 0 {
		return nil, note
	}
	var batched map[int]gh.Issue
	if note == "" || !strings.Contains(note, "GitHub closing issue discovery incomplete") {
		nums := make([]int, len(refs))
		for i, ref := range refs {
			nums[i] = ref.Number
		}
		// Bound the batch GraphQL call so a stall still leaves budget for
		// per-issue REST fallback within the 20s linkedIssues deadline.
		batchCtx, cancelBatch := context.WithTimeout(ctx, 8*time.Second)
		got, err := client.GetIssues(batchCtx, pr.Owner, pr.Repo, nums)
		cancelBatch()
		if err == nil {
			batched = got
		}
	}
	issues := make([]source.LinkedIssue, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		item := &issues[i]
		item.Number, item.Relation, item.Source = ref.Number, ref.Relation, ref.Source
		if issue, ok := batched[ref.Number]; ok {
			populateLinkedIssue(item, issue)
			continue
		}
		wg.Go(func() {
			issue, err := client.GetIssue(ctx, pr.Owner, pr.Repo, ref.Number)
			if err != nil {
				item.ReadError = gh.IssueReadError(err)
				return
			}
			populateLinkedIssue(item, issue)
		})
	}
	wg.Wait()
	return issues, note
}
