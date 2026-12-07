package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type Tracker interface {
	Stage(stage string)
	Head(sha string)
}

type Deps struct {
	Config    store.Config
	DB        *store.DB
	GitHub    *gh.Client
	Pool      *review.WorkerPool
	Tracker   Tracker
	Stderr    io.Writer
	SkipDraft bool

	CanWriteReview func(owner, repo string) error
	// WriteReviewAvailable reports confirmed write access; when set, a locked pull
	// request is only posted when access is confirmed. Nil leaves the decision to GitHub.
	WriteReviewAvailable func(owner, repo string) bool
}

type PRRequest struct {
	Owner   string
	Repo    string
	Number  int
	Model   string
	Effort  string
	Plan    string
	Timeout string
	Full    bool
	// Intensity overrides the configured review intensity for this request.
	Intensity string
}

type PRResult struct {
	Draft       store.Draft
	Review      review.Result
	Model       string
	Effort      string
	ModelSource string
}

type PostResult struct {
	ReviewID        int64
	HTMLURL         string
	Warnings        []string `json:"warnings,omitempty"`
	ReviewAttempted bool     `json:"-"`
}

var ErrRefused = errors.New("refused")
var ErrUsage = errors.New("usage")
var ErrDraftPR = errors.New("pull request is draft")

func usageErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, args...))
}

func refusedErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrRefused, fmt.Sprintf(format, args...))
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
	if !store.ValidIntensity(req.Intensity) {
		return usageErrorf("unknown intensity %q (must be light, medium, or heavy)", req.Intensity)
	}
	model := req.Model
	if model == "" {
		if repo := FindRepoEntryByName(cfg, req.Owner, req.Repo); repo != nil {
			model = repo.Model
		}
	}
	if model == "" {
		for _, person := range cfg.People {
			if person.Model != "" {
				return nil
			}
		}
		model = cfg.Model
	}
	if model != "" {
		return validatePRModel(cfg, model)
	}
	return nil
}

func validatePRModel(cfg store.Config, model string) error {
	if err := llm.ValidateModelSelection(cfg, model); err != nil {
		return usageErrorf("%v", err)
	}
	return nil
}

var executeReview = ExecuteReview

func ReviewPR(ctx context.Context, d Deps, req PRRequest) (PRResult, error) {
	out, err := PreparePRReview(ctx, d, req)
	if err != nil {
		return out, err
	}
	err = d.DB.SaveDraft(&out.Draft)
	return out, err
}

// PreparePRReview builds a draft without saving it so job owners can commit it
// in the same transaction as job completion.
func PreparePRReview(ctx context.Context, d Deps, req PRRequest) (PRResult, error) {
	out := PRResult{}
	if err := ValidatePRRequest(d.Config, req); err != nil {
		return out, err
	}
	if d.DB == nil {
		return out, fmt.Errorf("runner DB is nil")
	}
	if d.Tracker != nil {
		d.Tracker.Stage("prepare")
	}
	stderr := writerOrDiscard(d.Stderr)
	repoDir, remote, err := resolveRepoAndRemote(ctx, d.Config, req.Owner, req.Repo)
	if err != nil {
		return out, err
	}
	if remote == "" {
		remote, err = MatchingRemote(ctx, repoDir, req.Owner, req.Repo)
		if err != nil {
			return out, err
		}
	}
	client := d.GitHub
	if client == nil {
		client, err = gh.NewClientFor(ctx, d.Config.GitHub.User)
		if err != nil {
			return out, err
		}
	}
	pr, err := client.GetPR(ctx, req.Owner, req.Repo, req.Number)
	if err != nil {
		return out, err
	}
	if d.Tracker != nil {
		d.Tracker.Head(pr.HeadSHA)
	}
	if pr.State != "open" {
		return out, refusedErrorf("PR %s/%s#%d is %s; only open PRs can be reviewed", req.Owner, req.Repo, req.Number, pr.State)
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
	settings, err := store.ResolveRun(d.Config, repoEntry, person, store.RunFlags{Model: req.Model, Effort: req.Effort, Timeout: req.Timeout})
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrUsage, err)
	}
	out.Model = settings.Model
	out.Effort = settings.Effort
	out.ModelSource = settings.ModelSource
	if err := validatePRModel(d.Config, settings.Model); err != nil {
		return out, err
	}
	repoKey := strings.ToLower(req.Owner + "/" + req.Repo)
	rows, err := d.DB.PRFindings(repoKey, req.Number)
	if err != nil {
		return out, err
	}
	var known []finding.Finding
	var priorRows []store.PRFinding
	for _, row := range rows {
		switch row.Status {
		case store.PRFindingOpen, store.PRFindingUnclear, store.PRFindingDismissed, store.PRFindingRebutted:
			known = append(known, row.Finding)
		}
		if row.Status == store.PRFindingOpen || row.Status == store.PRFindingUnclear {
			priorRows = append(priorRows, row)
		}
	}
	var baseline store.Draft
	baselineOK := false
	baseline, baselineOK, err = d.DB.LatestPostedDraft(req.Owner, req.Repo, req.Number)
	if err != nil {
		return out, err
	}
	plan := ResolvePlan(d.Config.Plan, req.Plan)
	prRef := &source.PRRef{Owner: req.Owner, Repo: req.Repo, Number: req.Number, Title: pr.Title, Body: pr.Body, Author: pr.Author}
	// Overlap GitHub metadata fetches (pull comments and linked issues) with
	// local git fetch/worktree preparation.
	metaCtx, cancelMeta := context.WithCancel(ctx)
	defer cancelMeta()
	var stderrMu sync.Mutex
	warnf := func(format string, args ...any) {
		stderrMu.Lock()
		fmt.Fprintf(stderr, format, args...)
		stderrMu.Unlock()
	}
	var metaWG sync.WaitGroup
	var priors []source.PriorFinding
	if len(priorRows) > 0 && baselineOK && !strings.EqualFold(pr.HeadSHA, baseline.HeadSHA) {
		metaWG.Add(1)
		go func() {
			defer metaWG.Done()
			comments, cerr := client.ListPullComments(metaCtx, req.Owner, req.Repo, req.Number)
			if cerr != nil {
				if !errors.Is(cerr, context.Canceled) && !errors.Is(cerr, context.DeadlineExceeded) {
					warnf("warning: could not read pull comments: %v\n", cerr)
				}
				if metaCtx.Err() != nil {
					return
				}
			}
			built := make([]source.PriorFinding, 0, len(priorRows))
			for _, row := range priorRows {
				prior := source.PriorFinding{Finding: row.Finding}
				if row.CommentID != 0 {
					type timedReply struct {
						reply source.ThreadReply
						at    time.Time
					}
					var timed []timedReply
					for _, comment := range comments {
						if comment.InReplyToID != row.CommentID || sink.IsResolvedReply(comment.Body) {
							continue
						}
						timed = append(timed, timedReply{reply: source.ThreadReply{Author: comment.Author, Body: comment.Body}, at: comment.CreatedAt})
					}
					sort.SliceStable(timed, func(i, j int) bool { return timed[i].at.Before(timed[j].at) })
					if len(timed) > 5 {
						timed = timed[len(timed)-5:]
					}
					replies := make([]source.ThreadReply, 0, len(timed))
					for _, item := range timed {
						replies = append(replies, item.reply)
					}
					for i := range replies {
						if runes := []rune(replies[i].Body); len(runes) > 2000 {
							replies[i].Body = string(runes[:2000]) + "\n\n[reply truncated]"
						}
					}
					prior.Replies = replies
				}
				built = append(built, prior)
			}
			priors = built
		}()
	}
	issueNums := gh.IssueRefs(pr.Body, req.Owner, req.Repo, req.Number)
	fetchedIssues := make([]*source.LinkedIssue, len(issueNums))
	for i, issueNumber := range issueNums {
		i, issueNumber := i, issueNumber
		metaWG.Add(1)
		go func() {
			defer metaWG.Done()
			issue, ierr := client.GetIssue(metaCtx, req.Owner, req.Repo, issueNumber)
			if ierr != nil {
				if !errors.Is(ierr, context.Canceled) && !errors.Is(ierr, context.DeadlineExceeded) {
					warnf("warning: could not fetch linked issue #%d: %v\n", issueNumber, ierr)
				}
				return
			}
			linked := source.LinkedIssue{Number: issue.Number, Title: issue.Title, State: issue.State, Author: issue.Author, Body: issue.Body}
			for _, comment := range issue.Comments {
				linked.Comments = append(linked.Comments, source.IssueComment{Author: comment.Author, Body: comment.Body})
			}
			fetchedIssues[i] = &linked
		}()
	}
	skippedFiles := baselineOK && !req.Full && skippedUnreviewedFiles(baseline)
	incremental := baselineOK && !req.Full && !skippedFiles
	input, cleanup, err := source.PreparePR(ctx, source.PROptions{RepoDir: repoDir, Remote: remote, PR: prRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Since: func() string {
		if incremental {
			return baseline.HeadSHA
		}
		return ""
	}(), SinceMergeBase: func() string {
		if incremental {
			return baseline.BaseSHA
		}
		return ""
	}()})
	if err != nil {
		cancelMeta()
		metaWG.Wait()
		return out, err
	}
	defer cleanup()
	metaWG.Wait()
	if skippedFiles {
		reasons := skippedUnreviewedReasons(baseline)
		if len(reasons) == 1 && reasons[0] == diff.ExclusionGroupLimit {
			input.FullReason = "last published review skipped files over the group limit"
		} else {
			names := make([]string, 0, len(reasons))
			for _, reason := range reasons {
				names = append(names, string(reason))
			}
			input.FullReason = "last published review skipped files (" + strings.Join(names, ", ") + ")"
		}
	}
	if input.PR != nil {
		for _, linked := range fetchedIssues {
			if linked != nil {
				input.PR.Issues = append(input.PR.Issues, *linked)
			}
		}
	}
	input.Known = known
	if baselineOK && !strings.EqualFold(pr.HeadSHA, baseline.HeadSHA) {
		input.Prior = priors
	}
	if baselineOK && input.FullReason != "" {
		fmt.Fprintf(stderr, "full review: %s\n", input.FullReason)
	}
	if baselineOK && input.IncrementalReason != "" && input.Anchor != nil {
		fmt.Fprintf(stderr, "incremental review (%s): %d of %d files changed since the last published review\n", input.IncrementalReason, len(input.Diff.Reviewed()), len(input.Anchor.Reviewed()))
	}
	var progress func(string)
	if d.Tracker != nil {
		progress = d.Tracker.Stage
	}
	result, err := executeReview(ctx, d.Config, ReviewOptions{
		Model:       settings.Model,
		Effort:      settings.Effort,
		Plan:        plan,
		Intensity:   req.Intensity,
		ModelSource: settings.ModelSource,
		IdleTimeout: settings.IdleTimeout,
		Timeout:     settings.Timeout,
		Stderr:      stderr,
		Progress:    progress,
		Pool:        d.Pool,
	}, input)
	out.Review = result
	if err != nil {
		return out, err
	}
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
		Model:                settings.Model,
		Effort:               settings.Effort,
		Plan:                 plan,
		Intensity:            store.ResolveIntensity(d.Config.Intensity, req.Intensity),
		Language:             d.Config.Language,
		Findings:             result.Findings,
		Excluded:             excluded,
		LogDir:               result.LogDir,
		IncompleteDirections: result.IncompleteDirections,
		Since:                input.Since,
		FullReason:           input.FullReason,
		Rechecks:             result.Rechecks,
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

func claimPostError(id string, err error) error {
	switch {
	case errors.Is(err, store.ErrDraftPosted):
		return fmt.Errorf("%w: draft %q has already been posted", ErrRefused, id)
	case errors.Is(err, store.ErrDraftNotOpen):
		return fmt.Errorf("%w: %w", ErrRefused, err)
	case errors.Is(err, store.ErrDraftBusy):
		return fmt.Errorf("%w: %w", ErrRefused, err)
	default:
		return err
	}
}

var markDraftPosted = func(db *store.DB, id string, record store.PostRecord) error {
	return db.MarkDraftPosted(id, record)
}

var claimRenewInterval = time.Minute
var markPostedRetryDelay = 200 * time.Millisecond

func startClaimRenewal(db *store.DB, id, token string) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(claimRenewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = db.RenewClaim(id, token)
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

func publicationDraft(db *store.DB, draft store.Draft) (store.Draft, map[string]int64, error) {
	if draft.Posted != nil {
		if len(draft.Posted.Rechecks) > 0 {
			draft.Rechecks = slices.Clone(draft.Posted.Rechecks)
			return draft, maps.Clone(draft.Posted.RecheckCommentIDs), nil
		}
		if len(draft.Rechecks) == 0 {
			return draft, nil, nil
		}
	}
	commentIDs := map[string]int64{}
	if db == nil {
		return draft, commentIDs, nil
	}
	rows, err := db.PRFindings(draft.Owner+"/"+draft.Repo, draft.Number)
	if err != nil {
		return draft, commentIDs, err
	}
	rechecked := make(map[string]bool, len(draft.Rechecks))
	for _, recheck := range draft.Rechecks {
		rechecked[recheck.ID] = true
	}
	draft.Rechecks = slices.Clone(draft.Rechecks)
	for _, row := range rows {
		f := row.Finding
		if row.CommentID != 0 {
			commentIDs[f.ID] = row.CommentID
		}
		if draft.Posted != nil || rechecked[f.ID] || (row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear) {
			continue
		}
		draft.Rechecks = append(draft.Rechecks, finding.Recheck{
			ID: f.ID, Status: row.Status, Kind: f.Kind, Severity: f.Severity,
			Title: f.Title, Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine,
		})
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

func syncReviewLabels(ctx context.Context, client *gh.Client, labels store.LabelsConfig, draft store.Draft, verdict string, warn func(string, ...any)) {
	if !labelsConfigured(labels) {
		return
	}
	repoLabels, err := client.ListRepoLabels(ctx, draft.Owner, draft.Repo)
	if err != nil {
		warn("could not list repository labels: %v", err)
		return
	}
	currentLabels, err := client.ListIssueLabels(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		warn("could not list pull request labels: %v", err)
		return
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
	for _, name := range managed {
		if name == "" || name == target || removed[name] || !currentSet[name] {
			continue
		}
		removed[name] = true
		if err := client.RemoveIssueLabel(ctx, draft.Owner, draft.Repo, draft.Number, name); err != nil {
			warn("could not remove label %q: %v", name, err)
			continue
		}
		delete(currentSet, name)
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
		return
	}
	if err := client.AddIssueLabels(ctx, draft.Owner, draft.Repo, draft.Number, add); err != nil {
		warn("could not add labels %q: %v", strings.Join(add, ", "), err)
	}
}

func previewDraftInputs(db *store.DB, d store.Draft, drop map[string]bool) (store.Draft, map[string]bool, map[string]int64, error) {
	if d.Posted != nil {
		drop, _ = ValidateDropIDs(d, d.Posted.Dropped)
	}
	publication, commentIDs, err := publicationDraft(db, d)
	if err != nil {
		return store.Draft{}, nil, nil, fmt.Errorf("could not read prior findings: %w", err)
	}
	return publication, drop, commentIDs, nil
}

func PreviewDraftReview(db *store.DB, d store.Draft, drop map[string]bool) (gh.ReviewRequest, error) {
	publication, drop, commentIDs, err := previewDraftInputs(db, d, drop)
	if err != nil {
		return gh.ReviewRequest{}, err
	}
	body, comments, _, _ := sink.GitHubReview(publication, drop, commentIDs)
	return gh.ReviewRequest{CommitID: d.HeadSHA, Body: body, Comments: comments}, nil
}

func PreviewDraft(db *store.DB, d store.Draft, drop map[string]bool) (string, error) {
	publication, drop, commentIDs, err := previewDraftInputs(db, d, drop)
	if err != nil {
		return "", err
	}
	preview := sink.DraftPreview(publication, drop, commentIDs)
	if d.FullReason != "" {
		return "Full review: " + d.FullReason + "\n" + preview, nil
	}
	return preview, nil
}

func Post(ctx context.Context, d Deps, draftID string, drops []string, confirm func(draft store.Draft, preview string) bool) (PostResult, error) {
	return post(ctx, d, draftID, drops, confirm, d.DB.ClaimDraft)
}

func AutoPost(ctx context.Context, d Deps, jobID int64, draftID string) (PostResult, error) {
	return post(ctx, d, draftID, nil, func(store.Draft, string) bool { return true }, func(id string) (store.Draft, string, error) {
		return d.DB.ClaimServiceAutoPostDraft(jobID, id)
	})
}

func post(ctx context.Context, d Deps, draftID string, drops []string, confirm func(store.Draft, string) bool, claim func(string) (store.Draft, string, error)) (PostResult, error) {
	if d.DB == nil {
		return PostResult{}, fmt.Errorf("runner DB is nil")
	}
	draft, token, err := claim(draftID)
	if err != nil {
		return PostResult{}, claimPostError(draftID, err)
	}
	stopRenewal := startClaimRenewal(d.DB, draftID, token)
	releaseClaim := true
	defer func() {
		stopRenewal()
		if releaseClaim {
			_ = d.DB.ReleaseDraft(draftID, token)
		}
	}()
	if d.CanWriteReview != nil {
		if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
			return PostResult{}, err
		}
	}
	if confirm == nil {
		return PostResult{}, fmt.Errorf("confirm callback is nil")
	}
	drop, unknown := ValidateDropIDs(draft, drops)
	if len(unknown) > 0 {
		return PostResult{}, usageErrorf("unknown drop ids: %s", strings.Join(unknown, ", "))
	}
	client := d.GitHub
	if client == nil {
		var err error
		client, err = gh.NewClientFor(ctx, d.Config.GitHub.User)
		if err != nil {
			return PostResult{}, err
		}
	}
	pr, err := client.GetPR(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		return PostResult{}, err
	}
	if pr.State != "open" {
		_ = d.DB.MarkDraftStale(draftID)
		return PostResult{}, refusedErrorf("PR %s/%s#%d is %s; only open PRs can be reviewed", draft.Owner, draft.Repo, draft.Number, pr.State)
	}
	if !strings.EqualFold(pr.HeadSHA, draft.HeadSHA) {
		_ = d.DB.MarkDraftStale(draftID)
		return PostResult{}, refusedErrorf("draft is stale; run margo pr again")
	}
	if pr.Locked && d.WriteReviewAvailable != nil && !d.WriteReviewAvailable(draft.Owner, draft.Repo) {
		return PostResult{}, refusedErrorf("conversation locked; the review account is not a collaborator")
	}
	if d.SkipDraft && pr.Draft {
		return PostResult{}, ErrDraftPR
	}
	publication, commentIDs, err := publicationDraft(d.DB, draft)
	if err != nil {
		return PostResult{}, fmt.Errorf("could not read prior findings: %w", err)
	}
	preview := sink.DraftPreview(publication, drop, commentIDs)
	if !confirm(draft, preview) {
		return PostResult{}, refusedErrorf("post aborted")
	}
	body, comments, postedFindings, skippedFindings := sink.GitHubReview(publication, drop, commentIDs)
	if d.CanWriteReview != nil {
		if err := d.CanWriteReview(draft.Owner, draft.Repo); err != nil {
			return PostResult{}, err
		}
	}
	result := PostResult{ReviewAttempted: true}
	posted, err := client.CreateReview(ctx, draft.Owner, draft.Repo, draft.Number, gh.ReviewRequest{CommitID: draft.HeadSHA, Body: body, Comments: comments})
	if err != nil {
		return result, err
	}
	recheckCommentIDs := make(map[string]int64)
	for _, recheck := range publication.Rechecks {
		if id := commentIDs[recheck.ID]; id != 0 {
			recheckCommentIDs[recheck.ID] = id
		}
	}
	record := store.PostRecord{
		ReviewID:          posted.ID,
		HTMLURL:           posted.HTMLURL,
		PostedAt:          time.Now(),
		Dropped:           append([]string(nil), drops...),
		Verdict:           sink.Verdict(publication, drop),
		Rechecks:          slices.Clone(publication.Rechecks),
		RecheckCommentIDs: recheckCommentIDs,
	}
	var markErr error
	for attempt := 0; attempt <= 3; attempt++ {
		if attempt > 0 {
			time.Sleep(markPostedRetryDelay)
		}
		markErr = markDraftPosted(d.DB, draftID, record)
		if markErr == nil {
			break
		}
	}
	if markErr != nil {
		releaseClaim = false
		return result, fmt.Errorf("review was posted at %s, but saving the draft record failed: %w", posted.HTMLURL, markErr)
	}
	releaseClaim = false
	result.ReviewID, result.HTMLURL = posted.ID, posted.HTMLURL
	warn := func(format string, args ...any) {
		result.Warnings = append(result.Warnings, fmt.Sprintf(format, args...))
	}
	syncReviewLabels(ctx, client, d.Config.Labels, draft, record.Verdict, warn)
	postedCommentIDs := map[string]int64{}
	reviewComments, err := client.ListReviewComments(ctx, draft.Owner, draft.Repo, draft.Number, posted.ID)
	if err != nil {
		warn("could not read posted review comments: %v", err)
	} else {
		for _, comment := range reviewComments {
			if id, ok := sink.ParseFindingMetadata(comment.Body); ok {
				postedCommentIDs[id] = comment.ID
			}
		}
	}
	entries := make([]store.PRFinding, 0, len(postedFindings)+len(skippedFindings))
	for _, f := range postedFindings {
		entries = append(entries, store.PRFinding{Repo: strings.ToLower(draft.Owner + "/" + draft.Repo), Number: draft.Number, Finding: f, Status: store.PRFindingOpen, CommentID: postedCommentIDs[f.ID], PostedDraftID: draft.ID, LastCheckedHead: draft.HeadSHA})
	}
	for _, f := range skippedFindings {
		if drop[f.ID] {
			entries = append(entries, store.PRFinding{Repo: strings.ToLower(draft.Owner + "/" + draft.Repo), Number: draft.Number, Finding: f, Status: store.PRFindingDismissed, PostedDraftID: draft.ID, LastCheckedHead: draft.HeadSHA})
		}
	}
	if len(entries) > 0 {
		if err := d.DB.UpsertPRFindings(entries); err != nil {
			warn("could not record posted findings: %v", err)
		}
	}
	for _, recheck := range draft.Rechecks {
		if err := d.DB.SetPRFindingStatus(strings.ToLower(draft.Owner+"/"+draft.Repo), draft.Number, recheck.ID, recheck.Status, draft.HeadSHA); err != nil {
			warn("could not update finding %s: %v", recheck.ID, err)
		}
	}
	resolvedThreads := map[int64]bool{}
	needResolution := false
	for _, recheck := range draft.Rechecks {
		if recheck.Status == finding.RecheckResolved && commentIDs[recheck.ID] != 0 {
			needResolution = true
		}
	}
	if needResolution {
		resolvedThreads, err = client.ThreadResolution(ctx, draft.Owner, draft.Repo, draft.Number)
		if err != nil {
			warn("could not read thread resolution state: %v", err)
			resolvedThreads = map[int64]bool{}
		}
	}
	for _, recheck := range draft.Rechecks {
		commentID := commentIDs[recheck.ID]
		if recheck.Status != finding.RecheckResolved || commentID == 0 || resolvedThreads[commentID] {
			continue
		}
		body := sink.ResolvedReply(draft.Language, recheck.ID, draft.HeadSHA, recheck.Note)
		if _, err := client.ReplyToComment(ctx, draft.Owner, draft.Repo, draft.Number, commentID, body); err != nil {
			warn("could not reply to finding %s: %v", recheck.ID, err)
		}
	}
	return result, nil
}

// skippedUnreviewedFiles reports whether d left files unreviewed (over the
// reviewer group cap, timed out, or lost to an agent failure); an incremental
// review would never cover them, so the next review must be full.
func skippedUnreviewedFiles(d store.Draft) bool {
	for _, item := range d.Excluded {
		switch item.Reason {
		case diff.ExclusionGroupLimit, diff.ExclusionTimedOut, diff.ExclusionAgentFailed:
			return true
		}
	}
	return false
}

// skippedUnreviewedReasons lists the distinct exclusion reasons that force a
// full review, in stable order.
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
