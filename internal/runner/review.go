package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type ReviewOptions struct {
	Model             string
	Effort            string
	EffortSource      string
	Plan              string
	Intensity         string
	ModelSource       string
	IdleTimeout       time.Duration
	IdleSource        string
	Timeout           time.Duration
	Stderr            io.Writer
	Progress          func(stage string)
	Pool              *review.WorkerPool
	Checkpoints       *review.CheckpointStore
	Fresh             bool
	RetriesRemaining  int
	IsEndpointHealthy func(model string) bool
	OnFailover        func(failedModel string, err error)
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

func resolveMemberDefaults(cfg store.Config, candidate string, opts ReviewOptions) (string, time.Duration) {
	effort := opts.Effort
	idle := opts.IdleTimeout
	bareID := candidate
	if _, mID, err := llm.ParseModelSelection(candidate); err == nil && mID != "" {
		bareID = mID
	}
	ms, _ := store.LookupModelSettings(cfg.Models, candidate, bareID)
	if ms.Effort != "" && (opts.EffortSource == "" || opts.EffortSource == "default" || opts.EffortSource == "config") {
		if opts.Effort == "" || opts.EffortSource == "config" || opts.EffortSource == "default" {
			effort = ms.Effort
		}
	}
	if ms.IdleTimeout != "" && (opts.IdleSource == "" || opts.IdleSource == "default" || opts.IdleSource == "config") {
		if parsed, err := time.ParseDuration(ms.IdleTimeout); err == nil && parsed > 0 {
			idle = parsed
		}
	}
	return effort, idle
}

func formatCandidateSource(baseSource, poolKey, candidate string) string {
	if poolKey == "" {
		return baseSource
	}
	if baseSource == "" {
		return fmt.Sprintf("@%s -> %s", poolKey, candidate)
	}
	return fmt.Sprintf("%s (@%s -> %s)", baseSource, poolKey, candidate)
}

func ExecuteReview(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput) (review.Result, error) {
	stderr := writerOrDiscard(opts.Stderr)
	candidates, _, poolKey, err := llm.NextPoolCandidates(cfg, opts.Model, opts.IsEndpointHealthy)
	if err != nil {
		return review.Result{}, err
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		return review.Result{}, err
	}
	cpStore := opts.Checkpoints
	if cpStore == nil {
		if defaultStore, cerr := review.NewDefaultCheckpointStore(); cerr == nil {
			cpStore = defaultStore
		}
	}
	var cumulativeUsage llm.Usage
	freshPending := opts.Fresh

	for i, candidate := range candidates {
		activeSource := formatCandidateSource(opts.ModelSource, poolKey, candidate)
		fmt.Fprintf(stderr, "model: %s (%s)\n", candidate, activeSource)

		resolved, err := llm.ClientForModel(ctx, cfg, candidate)
		if err != nil {
			if i+1 < len(candidates) && ctx.Err() == nil {
				if opts.OnFailover != nil {
					opts.OnFailover(candidate, err)
				}
				fmt.Fprintf(stderr, "warning: pool @%s member %s unavailable (%s); failing over to %s\n",
					poolKey, candidate, llm.SanitizeErrorText(err.Error()), candidates[i+1])
				continue
			}
			return review.Result{Model: candidate, ModelSource: activeSource, Usage: cumulativeUsage}, err
		}
		for _, warning := range resolved.Warnings {
			fmt.Fprintf(stderr, "warning: %s\n", warning)
		}

		effort, idleTimeout := opts.Effort, opts.IdleTimeout
		if poolKey != "" {
			effort, idleTimeout = resolveMemberDefaults(cfg, candidate, opts)
		}

		runFresh := freshPending
		freshPending = false
		res, err := review.Run(ctx, review.Options{
			Input:           input,
			Client:          resolved.Client,
			Model:           resolved.Model,
			EndpointModel:   candidate,
			Effort:          effort,
			Language:        cfg.Language,
			Plan:            opts.Plan,
			Concurrency:     cfg.Concurrency,
			MaxGroups:       store.IntensityMaxGroups(store.ResolveIntensity(cfg.Intensity, opts.Intensity)),
			Pool:            opts.Pool,
			ContextWindow:   resolved.ContextWindow,
			IdleTimeout:     idleTimeout,
			Timeout:         opts.Timeout,
			Progress:        opts.Progress,
			Checkpoints:     cpStore,
			Fresh:           runFresh,
			RetryIncomplete: (i+1 < len(candidates)) || opts.RetriesRemaining > 0,
			DebugLogs:       logSettings.Debug,
		})
		cumulativeUsage.Add(res.Usage)
		res.Usage = cumulativeUsage
		res.Model = candidate
		res.ModelSource = activeSource
		if err == nil {
			return res, nil
		}
		if i+1 < len(candidates) && ctx.Err() == nil && !errors.Is(err, review.ErrReviewTimeout) && llm.IsFailoverEligibleError(err) {
			if opts.OnFailover != nil {
				opts.OnFailover(candidate, err)
			}
			fmt.Fprintf(stderr, "warning: pool @%s member %s failed (%s); failing over to %s\n",
				poolKey, candidate, llm.SanitizeErrorText(err.Error()), candidates[i+1])
			continue
		}
		return res, err
	}
	return review.Result{}, fmt.Errorf("no model candidates available for %q", opts.Model)
}
