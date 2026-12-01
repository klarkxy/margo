package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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
	repoDir, err := ResolveRepoDir(ctx, d.Config, req.Owner, req.Repo)
	if err != nil {
		return out, err
	}
	remote, err := MatchingRemote(ctx, repoDir, req.Owner, req.Repo)
	if err != nil {
		return out, err
	}
	client := d.GitHub
	if client == nil {
		client, err = gh.NewClient(ctx)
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
	for _, issueNumber := range gh.IssueRefs(pr.Body, req.Owner, req.Repo, req.Number) {
		issue, err := client.GetIssue(ctx, req.Owner, req.Repo, issueNumber)
		if err != nil {
			fmt.Fprintf(stderr, "warning: could not fetch linked issue #%d: %v\n", issueNumber, err)
			continue
		}
		linked := source.LinkedIssue{Number: issue.Number, Title: issue.Title, State: issue.State, Author: issue.Author, Body: issue.Body}
		for _, comment := range issue.Comments {
			linked.Comments = append(linked.Comments, source.IssueComment{Author: comment.Author, Body: comment.Body})
		}
		prRef.Issues = append(prRef.Issues, linked)
	}
	if d.Tracker != nil {
		d.Tracker.Stage("prepare")
	}
	input, cleanup, err := source.PreparePR(ctx, source.PROptions{RepoDir: repoDir, Remote: remote, PR: prRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA})
	if err != nil {
		return out, err
	}
	defer cleanup()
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
		BaseSHA:              input.Base,
		HeadSHA:              input.Head,
		Model:                settings.Model,
		Effort:               settings.Effort,
		Plan:                 plan,
		Language:             d.Config.Language,
		Findings:             result.Findings,
		Excluded:             excluded,
		LogDir:               result.LogDir,
		IncompleteDirections: result.IncompleteDirections,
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

func validateDropIDs(d store.Draft, drops []string) (map[string]bool, []string) {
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

func countPostableAfterDrops(d store.Draft, drop map[string]bool) int {
	count := 0
	for _, f := range d.Findings {
		if drop[f.ID] {
			continue
		}
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			count++
		}
	}
	return count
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
	if confirm == nil {
		return PostResult{}, fmt.Errorf("confirm callback is nil")
	}
	drop, unknown := validateDropIDs(draft, drops)
	if len(unknown) > 0 {
		return PostResult{}, usageErrorf("unknown drop ids: %s", strings.Join(unknown, ", "))
	}
	if countPostableAfterDrops(draft, drop) == 0 {
		return PostResult{}, refusedErrorf("nothing to post")
	}
	client := d.GitHub
	if client == nil {
		var err error
		client, err = gh.NewClient(ctx)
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
	preview := sink.DraftPreview(draft, drop)
	if !confirm(draft, preview) {
		return PostResult{}, refusedErrorf("post aborted")
	}
	body, comments, _, _ := sink.GitHubReview(draft, drop)
	posted, err := client.CreateReview(ctx, draft.Owner, draft.Repo, draft.Number, gh.ReviewRequest{CommitID: draft.HeadSHA, Body: body, Comments: comments})
	if err != nil {
		return PostResult{}, err
	}
	record := store.PostRecord{
		ReviewID: posted.ID,
		HTMLURL:  posted.HTMLURL,
		PostedAt: time.Now(),
		Dropped:  append([]string(nil), drops...),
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
		return PostResult{}, fmt.Errorf("review was posted at %s, but saving the draft record failed: %w", posted.HTMLURL, markErr)
	}
	releaseClaim = false
	return PostResult{ReviewID: posted.ID, HTMLURL: posted.HTMLURL}, nil
}
