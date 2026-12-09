package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// RunnerExecutor runs attempts through runner.PreparePRReview.
type RunnerExecutor struct {
	GitHub         *gh.Client
	Book           *state.Book
	Pool           *review.WorkerPool
	Sampler        *perf.Sampler
	Logf           func(format string, args ...any)
	CanWriteReview func(owner, repo string) error
}

func (x RunnerExecutor) Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult {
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
	deps := runner.Deps{
		Config:         cfg,
		Ledger:         x.Book,
		GitHub:         x.GitHub,
		Pool:           x.Pool,
		Tracker:        progressTracker{progress: progress},
		Stderr:         &lineWriter{logf: logf, tag: fmt.Sprintf("attempt %s", a.ID)},
		CanWriteReview: x.CanWriteReview,
	}
	req := runner.PRRequest{
		Owner: a.PR.Owner, Repo: a.PR.Repo, Number: a.PR.Number,
		Model: a.Params.Model, Effort: a.Params.Effort, Plan: a.Params.Plan,
		Timeout: a.Params.Timeout, Full: a.Params.Full, Intensity: a.Params.Intensity,
	}
	result, err := runner.PreparePRReview(perf.WithJob(ctx, pj), deps, req)
	out := ExecResult{
		Model:       result.Model,
		ModelSource: result.ModelSource,
		LogDir:      result.Review.LogDir,
		Err:         err,
	}
	if err == nil && (result.Draft.ID != "" || result.Draft.HeadSHA != "") {
		draft := result.Draft
		out.Draft = &draft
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

func hasUsage(u llm.Usage) bool {
	return u.Total() > 0 || u.Reasoning > 0
}

// progressTracker adapts runner stage/head tracking to attempt progress.
type progressTracker struct {
	progress func(Progress)
}

func (t progressTracker) Stage(stage string) { t.progress(Progress{Stage: stage}) }
func (t progressTracker) Head(head string)   { t.progress(Progress{Head: head}) }

// lineWriter forwards stderr lines to logf with a tag, ported from the
// legacy service logLineWriter.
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

// RunnerPublisher posts drafts through runner.Post and reconciles through
// runner.Reconcile.
type RunnerPublisher struct {
	GitHub               *gh.Client
	Book                 *state.Book
	LoadForPost          func() (store.Config, error)
	CanWriteReview       func(owner, repo string) error
	WriteReviewAvailable func(owner, repo string) bool
	Logf                 func(format string, args ...any)
}

func (p RunnerPublisher) AutoPost(ctx context.Context, draftID string) state.Publication {
	cfg, err := p.loadForPost()
	if err != nil {
		return state.Publication{Status: "failed", Error: llm.SanitizeErrorText(err.Error())}
	}
	if !cfg.Watch.AutoPost {
		return state.Publication{Status: "skipped"}
	}
	posted, err := runner.Post(ctx, runner.Deps{
		Config: cfg, Ledger: p.Book, GitHub: p.GitHub, SkipDraft: true,
		CanWriteReview: p.CanWriteReview, WriteReviewAvailable: p.WriteReviewAvailable,
	}, draftID, nil, func(store.Draft, string) bool { return true })
	out := state.Publication{Status: "posted", ReviewID: posted.ReviewID, HTMLURL: posted.HTMLURL, Warnings: posted.Warnings}
	if errors.Is(err, runner.ErrDraftPR) {
		return state.Publication{Status: "skipped"}
	}
	if err != nil {
		out.Status = "failed"
		out.Error = llm.SanitizeErrorText(err.Error())
		var pending *store.PublishPendingError
		if errors.As(err, &pending) {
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
	if posted.ReviewID == 0 {
		out.Status = "failed"
	}
	return out
}

func (p RunnerPublisher) Reconcile(ctx context.Context, draftID, intentID string) error {
	cfg, err := p.loadForPost()
	if err != nil {
		return err
	}
	_, err = runner.Reconcile(ctx, runner.Deps{
		Config: cfg, Ledger: p.Book, GitHub: p.GitHub,
		CanWriteReview: p.CanWriteReview, WriteReviewAvailable: p.WriteReviewAvailable,
	}, draftID, intentID)
	return err
}

func (p RunnerPublisher) loadForPost() (store.Config, error) {
	if p.LoadForPost != nil {
		return p.LoadForPost()
	}
	return store.LoadConfig()
}
