package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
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
	Config  store.Config
	DB      *store.DB
	GitHub  *gh.Client
	Pool    *review.WorkerPool
	Tracker Tracker
	Stderr  io.Writer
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
}

type PRResult struct {
	Draft       store.Draft
	Review      review.Result
	Model       string
	Effort      string
	ModelSource string
}

type PostResult struct {
	ReviewID int64
	HTMLURL  string
	Warnings []string `json:"warnings,omitempty"`
}

var ErrRefused = errors.New("refused")
var ErrUsage = errors.New("usage")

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
	return validatePlanAndTimeout(cfg, req.Plan, req.Timeout)
}

var executeReview = ExecuteReview

func ReviewPR(ctx context.Context, d Deps, req PRRequest) (PRResult, error) {
	out := PRResult{}
	if err := ValidatePRRequest(d.Config, req); err != nil {
		return out, err
	}
	if d.DB == nil {
		return out, fmt.Errorf("runner DB is nil")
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
	repoKey := strings.ToLower(req.Owner + "/" + req.Repo)
	rows, err := d.DB.PRFindings(repoKey, req.Number)
	if err != nil {
		return out, err
	}
	var known []finding.Finding
	var priorRows []store.PRFinding
	for _, row := range rows {
		switch row.Status {
		case store.PRFindingOpen, store.PRFindingUnclear, store.PRFindingDismissed:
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
	repoEntry := FindRepoEntryByName(d.Config, req.Owner, req.Repo)
	person := store.FindPerson(d.Config, pr.Author)
	settings, err := store.ResolveRun(d.Config, repoEntry, person, store.RunFlags{Model: req.Model, Effort: req.Effort, Timeout: req.Timeout})
	if err != nil {
		return out, fmt.Errorf("%w: %v", ErrUsage, err)
	}
	out.Model = settings.Model
	out.Effort = settings.Effort
	out.ModelSource = settings.ModelSource
	plan := ResolvePlan(d.Config.Plan, req.Plan)
	prRef := &source.PRRef{Owner: req.Owner, Repo: req.Repo, Number: req.Number, Title: pr.Title, Body: pr.Body, Author: pr.Author}
	if d.Tracker != nil {
		d.Tracker.Stage("prepare")
	}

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
	input, cleanup, err := source.PreparePR(ctx, source.PROptions{RepoDir: repoDir, Remote: remote, PR: prRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Since: func() string {
		if baselineOK && !req.Full {
			return baseline.HeadSHA
		}
		return ""
	}(), SinceMergeBase: func() string {
		if baselineOK && !req.Full {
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
	var progress func(string)
	if d.Tracker != nil {
		progress = d.Tracker.Stage
	}
	result, err := executeReview(ctx, d.Config, ReviewOptions{
		Model:       settings.Model,
		Effort:      settings.Effort,
		Plan:        plan,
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
	if err := d.DB.SaveDraft(&draft); err != nil {
		return out, err
	}
	out.Draft = draft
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

var finishPublish = (*store.DB).FinishPublish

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

func commentIDsFor(db *store.DB, d store.Draft) map[string]int64 {
	out := map[string]int64{}
	if db == nil {
		return out
	}
	rows, err := db.PRFindings(strings.ToLower(d.Owner+"/"+d.Repo), d.Number)
	if err != nil {
		return out
	}
	for _, row := range rows {
		if row.CommentID != 0 {
			out[row.Finding.ID] = row.CommentID
		}
	}
	return out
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

func PreviewDraft(db *store.DB, d store.Draft, drop map[string]bool) string {
	preview := sink.DraftPreview(d, drop, commentIDsFor(db, d))
	if d.FullReason != "" {
		return "Full review: " + d.FullReason + "\n" + preview
	}
	return preview
}

func publishMarker(id string) string {
	return "<!-- margo-publish:" + id + " -->"
}

func reconciliationError(id string, err error) error {
	return fmt.Errorf("%w: %s; run margo post %s --yes to reconcile without reposting: %w", store.ErrPublishPending, id, id, err)
}

func definitivelyRejectedReview(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Method != http.MethodPost {
		return false
	}
	switch apiErr.Status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusMethodNotAllowed, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func reconcileReview(ctx context.Context, client *gh.Client, draft store.Draft) (store.PostRecord, error) {
	if draft.Posted != nil {
		return *draft.Posted, nil
	}
	intent := draft.PublishIntent
	reviews, err := client.ListReviews(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		return store.PostRecord{}, err
	}
	login, err := client.VerifyIdentity(ctx)
	checkViewer := false
	if err != nil {
		var apiErr *gh.APIError
		if client.User != "" || !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || apiErr.RateLimited {
			return store.PostRecord{}, err
		}
		checkViewer = true
	}
	if login == "" && !checkViewer {
		return store.PostRecord{}, errors.New("could not determine the authenticated GitHub review author")
	}
	var record store.PostRecord
	for _, review := range reviews {
		body := strings.TrimSpace(review.Body)
		lastLine := body[strings.LastIndexByte(body, '\n')+1:]
		if review.ID <= 0 || review.SubmittedAt.IsZero() || review.State == "PENDING" ||
			!strings.EqualFold(review.CommitID, draft.HeadSHA) || lastLine != publishMarker(intent.ID) {
			continue
		}
		authored := strings.EqualFold(review.User.Login, login)
		if checkViewer {
			authored, err = client.ReviewAuthoredByViewer(ctx, review.NodeID)
			if err != nil {
				return store.PostRecord{}, err
			}
		}
		if !authored {
			continue
		}
		if record.ReviewID != 0 {
			return store.PostRecord{}, errors.New("multiple GitHub reviews match the publish intent")
		}
		record = store.PostRecord{ReviewID: review.ID, HTMLURL: review.HTMLURL, PostedAt: review.SubmittedAt, Dropped: intent.Dropped, PublishID: intent.ID}
	}
	if record.ReviewID == 0 {
		return store.PostRecord{}, errors.New("no matching submitted review found on GitHub; no new review was sent")
	}
	return record, nil
}

func Post(ctx context.Context, d Deps, draftID string, drops []string, confirm func(draft store.Draft, preview string) bool) (PostResult, error) {
	if d.DB == nil {
		return PostResult{}, fmt.Errorf("runner DB is nil")
	}
	draft, token, err := d.DB.ClaimDraft(draftID)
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
	if draft.PublishIntent != nil {
		drops = draft.PublishIntent.Dropped
	} else if confirm == nil {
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
	commentIDs := commentIDsFor(d.DB, draft)
	body, comments, postedFindings, skippedFindings := sink.GitHubReview(draft, drop, commentIDs)
	var record store.PostRecord
	if draft.PublishIntent != nil {
		record, err = reconcileReview(ctx, client, draft)
		if err != nil {
			return PostResult{}, reconciliationError(draftID, err)
		}
	} else {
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
		if !confirm(draft, sink.DraftPreview(draft, drop, commentIDs)) {
			return PostResult{}, refusedErrorf("post aborted")
		}
		intent, err := d.DB.BeginPublish(draftID, token, drops)
		if err != nil {
			return PostResult{}, claimPostError(draftID, err)
		}
		posted, err := client.CreateReview(ctx, draft.Owner, draft.Repo, draft.Number, gh.ReviewRequest{
			CommitID: draft.HeadSHA, Body: strings.TrimSpace(body) + "\n\n" + publishMarker(intent.ID), Comments: comments,
		})
		if err != nil {
			if definitivelyRejectedReview(err) {
				if cancelErr := d.DB.CancelPublish(draftID, token, intent.ID); cancelErr != nil {
					return PostResult{}, reconciliationError(draftID, fmt.Errorf("%w; could not clear rejected intent: %w", err, cancelErr))
				}
				return PostResult{}, err
			}
			return PostResult{}, reconciliationError(draftID, err)
		}
		if posted.ID <= 0 {
			return PostResult{}, reconciliationError(draftID, errors.New("GitHub did not return a review ID"))
		}
		if posted.SubmittedAt.IsZero() {
			return PostResult{}, reconciliationError(draftID, errors.New("GitHub did not return a review submission time"))
		}
		record = store.PostRecord{ReviewID: posted.ID, HTMLURL: posted.HTMLURL, PostedAt: posted.SubmittedAt, Dropped: intent.Dropped, PublishID: intent.ID}
	}
	result := PostResult{ReviewID: record.ReviewID, HTMLURL: record.HTMLURL}
	warn := func(format string, args ...any) {
		result.Warnings = append(result.Warnings, fmt.Sprintf(format, args...))
	}
	postedCommentIDs := map[string]int64{}
	var commentsErr error
	if len(comments) != 0 {
		var reviewComments []gh.PullComment
		reviewComments, commentsErr = client.ListReviewComments(ctx, draft.Owner, draft.Repo, draft.Number, record.ReviewID)
		if commentsErr != nil {
			if draft.Posted != nil {
				return PostResult{}, reconciliationError(draftID, commentsErr)
			}
			warn("could not read posted review comments: %v", reconciliationError(draftID, commentsErr))
		} else {
			for _, comment := range reviewComments {
				if id, ok := sink.ParseFindingMetadata(comment.Body); ok {
					postedCommentIDs[id] = comment.ID
				}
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
	var markErr error
	for attempt := 0; attempt <= 3; attempt++ {
		if attempt > 0 {
			time.Sleep(markPostedRetryDelay)
		}
		markErr = finishPublish(d.DB, draftID, token, record, entries, commentsErr != nil)
		if markErr == nil {
			break
		}
	}
	if markErr != nil {
		releaseClaim = false
		return PostResult{}, reconciliationError(draftID, fmt.Errorf("review was posted at %s, but saving the draft record failed: %w", record.HTMLURL, markErr))
	}
	if draft.Posted != nil {
		return result, nil
	}
	syncReviewLabels(ctx, client, d.Config.Labels, draft, sink.Verdict(draft, drop), warn)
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
