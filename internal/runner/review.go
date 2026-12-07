package runner

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type ReviewOptions struct {
	Model       string
	Effort      string
	Plan        string
	Intensity   string
	ModelSource string
	IdleTimeout time.Duration
	Timeout     time.Duration
	Stderr      io.Writer
	Progress    func(stage string)
	Pool        *review.WorkerPool
}

func ResolvePlan(configPlan, flagPlan string) string {
	plan := configPlan
	if flagPlan != "" {
		plan = flagPlan
	}
	if plan == "" {
		plan = "survey"
	}
	return plan
}

func writerOrDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

func ExecuteReview(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	fmt.Fprintf(writerOrDiscard(opts.Stderr), "model: %s (%s)\n", opts.Model, opts.ModelSource)
	resolved, err := llm.ClientForModel(ctx, cfg, opts.Model)
	if err != nil {
		return review.Result{}, err
	}
	for _, warning := range resolved.Warnings {
		fmt.Fprintf(writerOrDiscard(opts.Stderr), "warning: %s\n", warning)
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		return review.Result{}, err
	}
	return review.Run(ctx, review.Options{
		Input:         input,
		Client:        resolved.Client,
		Model:         resolved.Model,
		Effort:        opts.Effort,
		Language:      cfg.Language,
		Plan:          opts.Plan,
		Concurrency:   cfg.Concurrency,
		MaxGroups:     store.IntensityMaxGroups(store.ResolveIntensity(cfg.Intensity, opts.Intensity)),
		Pool:          opts.Pool,
		ContextWindow: resolved.ContextWindow,
		IdleTimeout:   opts.IdleTimeout,
		Timeout:       opts.Timeout,
		Progress:      opts.Progress,
		DebugLogs:     logSettings.Debug,
	})
}
