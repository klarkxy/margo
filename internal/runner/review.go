package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

type ReviewOptions struct {
	RefreshPrior           func(context.Context) ([]source.PriorFinding, error)
	Discussions            *tools.Discussions
	TargetOnly             bool
	OriginalHead           string
	Model                  string
	Effort                 string
	EffortSource           string
	Language               string
	Plan                   string
	Intensity              string
	ModelSource            string
	IdleTimeout            time.Duration
	IdleSource             string
	TurnTimeout            time.Duration // 0 defaults to review.DefaultServiceTurnTimeout for service attempts; negative disables.
	Timeout                time.Duration
	shareTimeout           bool // Only service-derived defaults span all failover passes.
	Stderr                 io.Writer
	Progress               func(stage string)
	OnModel                func(model, source string)
	Pool                   *review.WorkerPool
	Priority               bool
	Live                   *review.LiveTracker
	AttemptID              string
	PR                     string
	Checkpoints            *review.CheckpointStore
	Fresh                  bool
	RetriesRemaining       int
	WorkerRetries          int // 0 uses review.DefaultWorkerRetries; negative disables in-pass retries.
	ConservativeFilter     *bool
	DisableSmallPRFastPath bool
	IsEndpointHealthy      func(model string) bool
	OnFailover             func(failedModel string, err error)
}

// Leave time to persist the result before the service's wall-clock deadline.
// Use the time remaining after preparation, and preserve explicit zero values.
func activeReviewTimeout(ctx context.Context, settings store.ResolvedRun, serviceAttempt bool) time.Duration {
	if !serviceAttempt || settings.TimeoutSource != "default" {
		return settings.Timeout
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return serviceReviewWindow(deadline)
}

func serviceReviewWindow(deadline time.Time) time.Duration {
	left := max(time.Until(deadline), 0)
	return left - left/5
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
	ms := store.ResolveModelSettings(cfg, candidate)
	if ms.Effort != "" && (opts.EffortSource == "" || opts.EffortSource == "default" || opts.EffortSource == "config") {
		if opts.Effort == "" || opts.EffortSource == "config" || opts.EffortSource == "default" {
			effort = ms.Effort
		}
	}
	if ms.IdleTimeout != "" && (opts.IdleSource == "" || opts.IdleSource == "default" || opts.IdleSource == "config") {
		if parsed, err := store.ResolveIdleTimeout(ms.IdleTimeout, "idle_timeout"); err == nil {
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
	return executeReviewPasses(ctx, cfg, opts, input, review.Run)
}

func executeReviewPasses(ctx context.Context, cfg store.Config, opts ReviewOptions, input *source.ReviewInput, run func(context.Context, review.Options) (review.Result, error)) (review.Result, error) {
	stderr := writerOrDiscard(opts.Stderr)
	if opts.Plan == "groups" {
		fmt.Fprintf(stderr, "warning: plan \"groups\" is deprecated and now aliases \"survey\"\n")
	}
	candidates, poolCfg, poolKey, err := llm.NextPoolCandidates(cfg, opts.Model, opts.IsEndpointHealthy)
	if err != nil {
		return review.Result{}, err
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		return review.Result{}, err
	}
	cpStore := opts.Checkpoints
	if opts.TargetOnly {
		cpStore = nil
	} else if cpStore == nil {
		if defaultStore, cerr := review.NewDefaultCheckpointStore(); cerr == nil {
			cpStore = defaultStore
		}
	}
	if opts.Fresh && cpStore != nil {
		var release func()
		cpStore, release = cpStore.ForFreshRun()
		defer release()
	}
	canonical := func(endpoint string) string { return store.CanonicalModelEndpoint(cfg, endpoint) }
	pool := opts.Pool
	if pool == nil {
		workerLimit := store.EffectiveWorkerConcurrency(cfg)
		pool = review.NewWorkerPool(workerLimit)
		pool.SetPolicy(
			workerLimit,
			canonical,
			func(endpoint string) int { return store.ModelConcurrency(cfg, endpoint) },
		)
		pool.SetPRLimitPolicy(func(endpoint string) int { return store.ModelPRConcurrency(cfg, endpoint) })
	}
	roundRobin := poolCfg != nil && poolCfg.EffectiveStrategy() == store.PoolStrategyRoundRobin
	overflowEnabled := poolCfg != nil && poolCfg.Overflow
	resolvedClients := map[string]*llm.ResolvedModel{}
	resolve := func(candidate string) (*llm.ResolvedModel, error) {
		if r, ok := resolvedClients[candidate]; ok {
			return r, nil
		}
		r, err := llm.ClientForModel(ctx, cfg, candidate)
		if err == nil {
			if r.ContextWindowSource != llm.MetadataSourceConfig &&
				r.ContextWindowSource != llm.MetadataSourceProvider &&
				r.ContextWindowSource != llm.MetadataSourceSnapshot {
				if cw := llm.LookupRemoteContextWindow(ctx, r.Provider, r.Model); cw > 0 {
					r.ContextWindow = cw
				}
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			resolvedClients[candidate] = r
		}
		return r, err
	}
	failedEndpoints := map[string]bool{}
	markFailed := func(endpoint string) {
		failedEndpoints[endpoint] = true
		if c := canonical(endpoint); c != "" {
			failedEndpoints[c] = true
		}
	}
	isFailed := func(endpoint string) bool {
		return failedEndpoints[endpoint] || failedEndpoints[canonical(endpoint)]
	}
	healthy := func(ep string) bool {
		return !isFailed(ep) && (opts.IsEndpointHealthy == nil || opts.IsEndpointHealthy(ep))
	}
	probeGate := review.EndpointProbeFromContext(ctx)
	if probeGate != nil {
		defer probeGate.ReleaseAll()
	}
	// admitFailover atomically checks and claims a probe lease (when needed) on
	// an eligible failover candidate in candidates[i:] before OnFailover runs
	// and before WorkerPool rebinds the lane.
	admitFailover := func(i int) (string, bool) {
		tail := candidates[i:]
		if len(tail) == 0 {
			return "", false
		}
		if probeGate == nil {
			return "", true
		}
		for _, ep := range tail {
			if !healthy(ep) {
				continue
			}
			if adm := probeGate.Admit(ep); adm.Allowed {
				return ep, true
			}
		}
		return "", false
	}
	// Re-evaluate the remaining healthy members just before announcing a
	// home. Only round-robin pools allow capacity to change that order.
	// When a probe gate is active, home binding atomically checks and claims
	// any half-open probe lease scoped strictly to the bound endpoint.
	bindHome := func(i int, preAdmitted string) error {
		tail := candidates[i:]
		if len(tail) == 0 {
			return review.ErrModelCapacity
		}
		promote := func(home string) {
			if j := slices.Index(tail, home); j > 0 {
				// Leave the other members in order for overflow and failover.
				copy(tail[1:j+1], tail[:j])
				tail[0] = home
			}
		}
		if probeGate == nil {
			choices := tail[:1]
			if roundRobin && len(tail) > 1 {
				available := slices.DeleteFunc(slices.Clone(tail), func(ep string) bool { return !healthy(ep) })
				if len(available) > 0 {
					choices = available
				} else if i == 0 {
					// Manual attempts may try a degraded pool when all breakers
					// are open. Admission also considers every member then.
					choices = tail
				}
			}
			home, berr := pool.TryBindLaneEndpoint(ctx, choices)
			if berr != nil {
				return berr
			}
			promote(home)
			return nil
		}

		available := slices.DeleteFunc(slices.Clone(tail), func(ep string) bool { return !healthy(ep) })
		capacityBlocked := false
		if roundRobin && len(available) > 1 {
			remaining := slices.Clone(available)
			for len(remaining) > 0 {
				home, berr := pool.TryBindLaneEndpoint(ctx, remaining)
				if berr != nil {
					if errors.Is(berr, review.ErrModelCapacity) {
						capacityBlocked = true
						break
					}
					return berr
				}
				if home == preAdmitted {
					probeGate.ReleaseOthers(home)
					promote(home)
					return nil
				}
				if adm := probeGate.Admit(home); adm.Allowed {
					probeGate.ReleaseOthers(home)
					promote(home)
					return nil
				}
				remaining = slices.DeleteFunc(remaining, func(ep string) bool { return ep == home })
			}
		} else if preAdmitted != "" {
			if _, berr := pool.TryBindLaneEndpoint(ctx, []string{preAdmitted}); berr == nil {
				probeGate.ReleaseOthers(preAdmitted)
				promote(preAdmitted)
				return nil
			} else if !errors.Is(berr, review.ErrModelCapacity) {
				probeGate.Release(preAdmitted)
				return berr
			} else {
				probeGate.Release(preAdmitted)
				capacityBlocked = true
			}
		} else {
			for _, ep := range available {
				if adm := probeGate.Admit(ep); adm.Allowed {
					if _, berr := pool.TryBindLaneEndpoint(ctx, []string{ep}); berr == nil {
						probeGate.ReleaseOthers(ep)
						promote(ep)
						return nil
					} else if !errors.Is(berr, review.ErrModelCapacity) {
						probeGate.Release(ep)
						return berr
					} else {
						probeGate.Release(ep)
						capacityBlocked = true
					}
				}
			}
		}
		if preAdmitted != "" && !capacityBlocked {
			if _, berr := pool.TryBindLaneEndpoint(ctx, []string{preAdmitted}); berr == nil {
				probeGate.ReleaseOthers(preAdmitted)
				promote(preAdmitted)
				return nil
			} else if !errors.Is(berr, review.ErrModelCapacity) {
				probeGate.Release(preAdmitted)
				return berr
			} else {
				probeGate.Release(preAdmitted)
				capacityBlocked = true
			}
		}
		if i == 0 && opts.Priority && !capacityBlocked {
			choices := tail[:1]
			if roundRobin && len(tail) > 1 {
				choices = tail
			}
			home, berr := pool.TryBindLaneEndpoint(ctx, choices)
			if berr != nil {
				return berr
			}
			probeGate.ReleaseOthers("")
			promote(home)
			return nil
		}
		if capacityBlocked {
			return review.ErrModelCapacity
		}
		return review.ErrEndpointProbeBlocked
	}
	nextHealthyCandidate := func(after int) int {
		for j := after + 1; j < len(candidates); j++ {
			// The ordered list retains degraded members for manual attempts.
			// Recheck their breaker before offering a failover or retry.
			if healthy(candidates[j]) {
				return j
			}
		}
		return -1
	}

	var cumulativeUsage llm.Usage
	if opts.Fresh {
		ctx = review.TrackFreshCheckpoint(ctx)
	}
	var failoverWait, activeTime time.Duration
	passTimeout := opts.Timeout
	var jobWindow func() time.Duration
	if deadline, ok := ctx.Deadline(); ok && opts.shareTimeout && opts.Timeout > 0 {
		jobWindow = func() time.Duration { return serviceReviewWindow(deadline) }
	}

	if len(candidates) > 0 {
		if berr := bindHome(0, ""); berr != nil {
			return review.Result{}, berr
		}
	}
	for i := 0; i < len(candidates); i++ {
		candidate := candidates[i]
		phaseStart := time.Now()
		activeSource := formatCandidateSource(opts.ModelSource, poolKey, candidate)
		if opts.OnModel != nil {
			opts.OnModel(candidate, activeSource)
		}
		fmt.Fprintf(stderr, "model: %s (%s)\n", candidate, activeSource)

		resolved, err := resolve(candidate)
		if err != nil {
			markFailed(candidate)
			if probeGate != nil {
				probeGate.Release(candidate)
			}
			if nextIdx := nextHealthyCandidate(i); nextIdx >= 0 && ctx.Err() == nil {
				if admitted, ok := admitFailover(nextIdx); ok {
					failoverWait += time.Since(phaseStart)
					if opts.OnFailover != nil {
						opts.OnFailover(candidate, err)
					}
					if berr := bindHome(nextIdx, admitted); berr != nil {
						res := review.Result{Model: candidate, ModelSource: activeSource, Usage: cumulativeUsage, ActiveTime: activeTime}
						if opts.shareTimeout {
							res.ActiveTimeRemaining = passTimeout
						}
						return res, berr
					}
					fmt.Fprintf(stderr, "warning: pool @%s member %s unavailable (%s); failing over to %s\n",
						poolKey, candidate, llm.SanitizeErrorText(err.Error()), candidates[nextIdx])
					i = nextIdx - 1
					continue
				}
			}
			res := review.Result{Model: candidate, ModelSource: activeSource, Usage: cumulativeUsage, ActiveTime: activeTime}
			if opts.shareTimeout {
				res.ActiveTimeRemaining = passTimeout
			}
			return res, err
		}
		for _, warning := range resolved.Warnings {
			fmt.Fprintf(stderr, "warning: %s\n", warning)
		}

		effort, idleTimeout := opts.Effort, opts.IdleTimeout
		if poolKey != "" {
			effort, idleTimeout = resolveMemberDefaults(cfg, candidate, opts)
		}

		for {
			var overflow []review.Endpoint
			if overflowEnabled {
				homeCanon := canonical(candidate)
				for _, member := range candidates[i+1:] {
					if isFailed(member) || canonical(member) == homeCanon {
						continue
					}
					if opts.IsEndpointHealthy != nil && !opts.IsEndpointHealthy(member) {
						continue
					}
					r, rerr := resolve(member)
					if rerr != nil {
						fmt.Fprintf(stderr, "warning: pool @%s member %s unavailable for overflow (%s)\n", poolKey, member, llm.SanitizeErrorText(rerr.Error()))
						continue
					}
					memberEffort, memberIdle := resolveMemberDefaults(cfg, member, opts)
					overflow = append(overflow, review.Endpoint{Name: member, Client: r.Client, Model: r.Model, Effort: memberEffort, IdleTimeout: memberIdle, ContextWindow: r.ContextWindow})
				}
			}

			runFresh := opts.Fresh && review.FreshCheckpointPending(ctx)
			lang := opts.Language
			if lang == "" {
				lang = cfg.Language
			}
			conservativeFilter := cfg.ConservativeFilterEnabled()
			if opts.ConservativeFilter != nil {
				conservativeFilter = *opts.ConservativeFilter
			}
			workerRetries := review.DefaultWorkerRetries
			if opts.WorkerRetries > 0 {
				workerRetries = opts.WorkerRetries
			} else if opts.WorkerRetries < 0 {
				workerRetries = 0
			}
			turnTimeout := opts.TurnTimeout
			if turnTimeout == 0 && opts.AttemptID != "" {
				turnTimeout = review.DefaultServiceTurnTimeout
			}
			res, err := run(ctx, review.Options{
				TargetOnly:            opts.TargetOnly,
				RefreshPrior:          opts.RefreshPrior,
				OriginalHead:          opts.OriginalHead,
				Input:                 input,
				Discussions:           opts.Discussions,
				Client:                resolved.Client,
				Model:                 resolved.Model,
				EndpointModel:         candidate,
				Effort:                effort,
				Language:              lang,
				Plan:                  opts.Plan,
				Intensity:             opts.Intensity,
				SurveyTurns:           cfg.SurveyTurns,
				ReviewerTurns:         cfg.ReviewerTurns,
				Pool:                  pool,
				Priority:              opts.Priority,
				Live:                  opts.Live,
				AttemptID:             opts.AttemptID,
				PR:                    opts.PR,
				Overflow:              overflow,
				ContextWindow:         resolved.ContextWindow,
				SoftOutputTokenBudget: review.SoftOutputTokenBudgetFor(input, opts.Intensity),
				IdleTimeout:           idleTimeout,
				TurnTimeout:           turnTimeout,
				Timeout:               passTimeout,
				JobWindow:             jobWindow,
				FailoverWait:          failoverWait,
				Progress:              opts.Progress,
				Logf:                  func(format string, args ...any) { fmt.Fprintf(stderr, "warning: "+format+"\n", args...) },
				Checkpoints:           cpStore,
				Fresh:                 runFresh,
				FailoverIncomplete:    len(overflow) > 0 || nextHealthyCandidate(i) >= 0,
				FailoverAvailable:     func() bool { return nextHealthyCandidate(i) >= 0 },
				RetryIncomplete:       opts.RetriesRemaining > 0,
				WorkerRetries:         workerRetries,
				DebugLogs:             logSettings.Debug,
				SmallPRFastPath:       !opts.DisableSmallPRFastPath,
				Experiments: review.Experiments{
					ConservativeFilter: conservativeFilter,
				},
			})
			cumulativeUsage.Add(res.Usage)
			res.Usage = cumulativeUsage
			activeTime += res.ActiveTime
			res.ActiveTime = activeTime
			res.Model = candidate
			res.Effort = effort
			res.ModelSource = activeSource
			if err == nil {
				return res, nil
			}
			if opts.shareTimeout && opts.Timeout > 0 {
				// Keep any reduction made after a slot wait. Reconstructing
				// from the original allowance would restore that time.
				passTimeout = min(opts.Timeout-activeTime, res.ActiveTimeRemaining)
				if passTimeout <= 0 {
					return res, err // Zero would disable the next pass's timeout.
				}
			}
			if ctx.Err() == nil && !errors.Is(err, review.ErrReviewTimeout) && llm.IsFailoverEligibleError(err) {
				failures := res.FailoverEndpoints(err)
				failedNames := make([]string, 0, len(failures))
				for endpoint := range failures {
					failedNames = append(failedNames, endpoint)
				}
				slices.Sort(failedNames)
				homeCanon := canonical(candidate)
				homeFailed := false
				var homeCause error
				var overflowFailed []string
				for _, endpoint := range failedNames {
					cause := failures[endpoint]
					markFailed(endpoint)
					if endpoint == candidate || canonical(endpoint) == homeCanon {
						homeFailed = true
						if homeCause == nil {
							homeCause = cause
						}
					} else {
						overflowFailed = append(overflowFailed, endpoint)
					}
				}
				if probeGate != nil {
					for _, endpoint := range overflowFailed {
						probeGate.Release(endpoint)
					}
					if homeFailed {
						probeGate.Release(candidate)
					}
				}
				// Only report failures here when continuing to a new pass.
				// The caller records all endpoints of the terminal pass.
				if !homeFailed && len(overflowFailed) > 0 {
					if opts.OnFailover != nil {
						for _, endpoint := range overflowFailed {
							opts.OnFailover(endpoint, failures[endpoint])
						}
					}
					failoverWait += time.Since(phaseStart)
					phaseStart = time.Now()
					fmt.Fprintf(stderr, "warning: pool @%s overflow member %s failed (%s); continuing on %s\n",
						poolKey, strings.Join(overflowFailed, ", "), llm.SanitizeErrorText(err.Error()), candidate)
					continue
				}
				if nextIdx := nextHealthyCandidate(i); nextIdx >= 0 {
					if admitted, ok := admitFailover(nextIdx); ok {
						failoverWait += time.Since(phaseStart)
						if opts.OnFailover != nil {
							for _, endpoint := range overflowFailed {
								opts.OnFailover(endpoint, failures[endpoint])
							}
							if homeFailed {
								opts.OnFailover(candidate, homeCause)
							}
						}
						if berr := bindHome(nextIdx, admitted); berr != nil {
							return res, berr
						}
						fmt.Fprintf(stderr, "warning: pool @%s member %s failed (%s); failing over to %s\n",
							poolKey, candidate, llm.SanitizeErrorText(err.Error()), candidates[nextIdx])
						i = nextIdx - 1
						break
					}
				}
			}
			return res, err
		}
	}
	return review.Result{}, fmt.Errorf("no model candidates available for %q", opts.Model)
}
