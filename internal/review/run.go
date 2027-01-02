package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/structured"
	"github.com/klarkxy/margo/internal/tools"
)

// DefaultServiceTurnTimeout is the default wall-time ceiling for a single
// logical model turn in service-managed reviews.
const DefaultServiceTurnTimeout = 10 * time.Minute

var softWorkerSeq atomic.Uint64

// The model session is shared across roles. The engine scopes this role name
// to the current attempt, including any in-pass restarts of the same worker.
type softRoleKey struct{}

type Options struct {
	RefreshPrior             func(context.Context) ([]source.PriorFinding, error)
	Discussions              *tools.Discussions
	TargetOnly               bool   // Recheck exactly one prior finding in isolation.
	OriginalHead             string // Commit on which the target was reported.
	Input                    *source.ReviewInput
	Client                   agent.Streamer
	Model                    string
	EndpointModel            string
	Effort                   string
	Language                 string
	Plan                     string
	Intensity                string
	SurveyTurns              store.TurnLimits
	ReviewerTurns            store.ReviewerTurns
	MaxDirections            int
	Concurrency              int
	Pool                     *WorkerPool
	Priority                 bool
	Live                     *LiveTracker
	AttemptID                string
	PR                       string
	Overflow                 []Endpoint
	ContextWindow            int
	SoftOutputTokenBudget    int
	IdleTimeout              time.Duration
	TurnTimeout              time.Duration // 0 defaults to DefaultServiceTurnTimeout for service attempts; negative disables.
	Timeout                  time.Duration
	JobWindow                func() time.Duration // Optional service cap after preparation, failover or slot waits.
	FailoverWait             time.Duration
	Progress                 func(stage string)
	Logf                     func(format string, args ...any)
	Artifacts                *Artifacts
	Checkpoints              *CheckpointStore
	Fresh                    bool
	FailoverIncomplete       bool
	FailoverAvailable        func() bool
	RetryIncomplete          bool
	WorkerRetries            int
	DebugLogs                bool
	DisableBuiltInChecklists bool
	ChecklistByteCap         int
	SmallPRFastPath          bool
	Experiments              Experiments

	lane           *poolLane
	sessionID      string
	checklists     *checklistSnapshot
	surveyTaskText string
	restoredSurvey *agent.Result
	metrics        *MetricsCollector
	scaleBudget    reviewScaleBudget
	budgetTracker  *softBudgetTracker
	passTracker    *passEndpointTracker
	homePrefixWarm bool
	homeVerbatim   bool
}

type Failure struct {
	Agent     string   `json:"agent"`
	Group     int      `json:"group"`
	Direction string   `json:"direction,omitempty"`
	Files     []string `json:"files"`
	Error     string   `json:"error"`
}

type AgentReport struct {
	Name      string      `json:"name"`
	Kind      string      `json:"kind"`
	Group     int         `json:"group"`
	Direction string      `json:"direction,omitempty"`
	Files     []string    `json:"files"`
	Model     string      `json:"model,omitempty"`
	Stats     agent.Stats `json:"stats"`
	Findings  int         `json:"findings,omitempty"`
	Failed    bool        `json:"failed"`
	Error     string      `json:"error,omitempty"`
	limit     error       // In-memory signal only, never restored from a checkpoint.
}

type Result struct {
	Model                string
	Effort               string // Requested effort of the selected home model, not overflow workers.
	ModelSource          string
	Assessment           *finding.Assessment
	Findings             []finding.Finding
	Candidates           []finding.Candidate
	Failures             []Failure
	Agents               []AgentReport
	Excluded             []sink.ExcludedFile
	Usage                llm.Usage
	UsageByAgent         map[string]llm.Usage
	ZeroUsageTurns       int `json:"-"` // Completed turns without reported input usage.
	LogDir               string
	Duration             time.Duration
	ActiveTime           time.Duration             `json:"-"` // Time charged to Timeout while at least one slot was active.
	ActiveTimeRemaining  time.Duration             `json:"-"` // Remainder after job deadline adjustments, for failover.
	RetryIfTime          *IncompleteRetryableError `json:"-"` // A local fallback is ready if the service cannot retry at settlement.
	IncompleteDirections []string
	Warnings             []string
	Rechecks             []finding.Recheck
	TimedOut             bool
	EvidenceCheck        *EvidenceVerificationReport
	FilterReport         *ConservativeFilterReport
	Manifest             *CoverageManifest
	Coverage             *store.CoverageSummary

	RecheckApprovalWithheld bool `json:"-"`
}

// ApplyCoverageAssessment records why an approval changed before the draft
// is persisted. Reapplying it at the PR boundary preserves that provenance.
func (r *Result) ApplyCoverageAssessment() {
	assessed := r.Coverage.ReportAssessment(r.Assessment)
	if assessed != r.Assessment && r.Coverage.RunFailure != nil && r.Coverage.RunFailure.RecheckOnly {
		r.RecheckApprovalWithheld = true
	}
	r.Assessment = assessed
}

func (r *Result) finalizeMetrics(metrics *MetricsCollector, artifacts *Artifacts) {
	for _, a := range metrics.Finalize(r.Duration).Agents {
		r.ZeroUsageTurns += a.ZeroUsageTurns
	}
	_ = metrics.WriteTo(artifacts)
}

func normalizePlan(plan string) string {
	switch plan {
	case "", "survey", "groups":
		return "survey"
	default:
		return plan
	}
}

func truncationWarnings(agents []AgentReport) []string {
	var warnings []string
	for _, a := range agents {
		if a.Kind != "reviewer" && a.Kind != "recheck" {
			continue
		}
		if !a.Stats.LimitReminderFired && a.Stats.StopReason == agent.StopReasonNone {
			continue
		}
		reason := a.Stats.StopReason.Description()
		if reason == "" {
			reason = "budget limit"
		}
		label := a.Name
		if a.Direction != "" {
			label = fmt.Sprintf("%s (%s)", a.Name, a.Direction)
		}
		if a.Failed {
			warnings = append(warnings, fmt.Sprintf("%s stopped at %s before completing; review coverage may be incomplete.", label, reason))
		} else {
			warnings = append(warnings, fmt.Sprintf("%s reached %s and wrapped up early; review coverage may be incomplete.", label, reason))
		}
	}
	return warnings
}

type reviewerOutcome struct {
	agentName  string
	group      int
	direction  string
	files      []string
	candidates []finding.Candidate
	assessment *finding.Assessment
	usage      llm.Usage
	stats      agent.Stats
	duration   time.Duration
	err        error
	reused     bool
}

// Count a direction only if its findings can participate in the review.
// A worker can return valid JSON during a forced wrap-up and still leave
// the direction incomplete.
func (o *reviewerOutcome) complete() bool {
	return o.err == nil && !isTruncatedStop(o.stats)
}

func (o *reviewerOutcome) liveError() error {
	if o.err == nil && isTruncatedStop(o.stats) {
		return errors.New(truncationFailureReason(o.stats))
	}
	return o.err
}

func agentObserverInterface(obs *AgentMetricsCollector) agent.Observer {
	if obs == nil {
		return nil
	}
	return obs
}

func slotMetricsModel(slot agentSlot) string {
	if strings.TrimSpace(slot.Model) != "" {
		return slot.Model
	}
	return slot.Name
}

func optsMetricsModel(opts Options) string {
	if strings.TrimSpace(opts.Model) != "" {
		return opts.Model
	}
	return opts.checkpointEndpoint()
}

func runAgent(ctx context.Context, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part) (agent.Result, error) {
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && cfg.RemainingTime == nil {
		cfg.RemainingTime = budget.remaining
	}
	observeAuth, _ := ctx.Value(endpointAuthKey{}).(func(string, bool))
	observeLimit, _ := ctx.Value(endpointLimitKey{}).(func(string, error))
	observeSoft, _ := ctx.Value(endpointSoftKey{}).(func(string, string, string, error))
	probeGate := EndpointProbeFromContext(ctx)
	endpointName := strings.TrimSpace(cfg.CheckpointModel)
	if endpointName == "" {
		endpointName = strings.TrimSpace(cfg.Model)
	}
	var reportSoft func(error)
	if observeSoft != nil {
		if cfg.MaxRetryDelay <= 0 {
			cfg.MaxRetryDelay = managedRetryMaxDelay
		}
		roleID, _ := ctx.Value(softRoleKey{}).(string)
		if roleID == "" {
			roleID = fmt.Sprintf("worker-%d", softWorkerSeq.Add(1))
		}
		reportSoft = func(err error) {
			observeSoft(endpointName, roleID, fmt.Sprintf("%s#%d", roleID, softWorkerSeq.Add(1)), err)
		}
		prevRetry := cfg.OnStreamRetry
		cfg.OnStreamRetry = func(retryErr error) {
			if prevRetry != nil {
				prevRetry(retryErr)
			}
			if retryErr != nil {
				reportSoft(retryErr)
			}
		}
	}
	if probeGate != nil {
		endpoint := endpointName
		prevBeforeTurn := cfg.BeforeTurn
		cfg.BeforeTurn = func(turnCtx context.Context) (func(bool), error) {
			var prevRelease func(bool)
			if prevBeforeTurn != nil {
				var err error
				prevRelease, err = prevBeforeTurn(turnCtx)
				if err != nil {
					return nil, err
				}
			}
			gateRelease, err := probeGate.AcquireTurn(turnCtx, endpoint)
			if err != nil {
				if prevRelease != nil {
					prevRelease(false)
				}
				return nil, err
			}
			return func(validated bool) {
				gateRelease(validated)
				if prevRelease != nil {
					prevRelease(validated)
				}
			}, nil
		}
	}
	if observeAuth == nil && observeLimit == nil && observeSoft == nil {
		return agent.Run(ctx, client, cfg, initial)
	}
	runCtx := ctx
	var denied func()
	if observeAuth != nil {
		// The header, SSE decoder and stream consumer can all report one 401.
		denied = sync.OnceFunc(func() { observeAuth(cfg.CheckpointModel, false) })
		accepted := func() { observeAuth(cfg.CheckpointModel, true) }
		runCtx = llm.WithStreamAuth(runCtx, accepted, denied)
	}
	var reportedLimits sync.Map // map[*llm.HTTPError]struct{}
	reportLimit := func(e *llm.HTTPError) {
		if observeLimit == nil || e == nil {
			return
		}
		if _, loaded := reportedLimits.LoadOrStore(e, struct{}{}); loaded {
			return
		}
		observeLimit(cfg.CheckpointModel, e)
	}
	if observeLimit != nil {
		runCtx = llm.WithStreamLimit(runCtx, func(e *llm.HTTPError, _ time.Time) {
			reportLimit(e)
		})
	}
	res, err := agent.Run(runCtx, client, cfg, initial)
	if reportSoft != nil && err != nil {
		reportSoft(err)
	}
	if denied != nil && isUnauthorized(err) {
		denied()
		err = &ReportedAuthError{err}
	} else if observeLimit != nil && isEndpointLimit(err) && !errors.As(err, new(*ReportedLimitError)) {
		var httpErr *llm.HTTPError
		if errors.As(err, &httpErr) {
			reportLimit(httpErr)
		}
		err = &ReportedLimitError{Err: err}
	}
	return res, err
}

func (opts Options) checkpointEndpoint() string {
	if strings.TrimSpace(opts.EndpointModel) != "" {
		return strings.TrimSpace(opts.EndpointModel)
	}
	return strings.TrimSpace(opts.Model)
}

func (opts Options) effectiveScaleBudget() reviewScaleBudget {
	b := opts.scaleBudget
	if b.Tier == "" {
		b = reviewScaleBudgetFor(opts.Input, opts.Intensity)
	}
	if opts.SoftOutputTokenBudget > 0 {
		b.SoftOutputTokenLimit = opts.SoftOutputTokenBudget
	}
	if opts.MaxDirections > 0 {
		b.MaxDirections = opts.MaxDirections
		if b.Tier == "xlarge" && b.MaxDirections < 2 {
			b.MaxDirections = 2
		}
	} else if opts.MaxDirections < 0 {
		b.MaxDirections = 0
	}
	return b
}

func (opts Options) stageEffort(explicit string, stage reviewStage) string {
	if (stage == stageSurvey || stage == stagePlanner) && agent.EffortScopedCache(opts.Client, opts.Model) {
		stage = stageReviewer
	}
	return resolveStageEffort(explicit, stage, opts.Intensity)
}

func (opts Options) canFailover() bool {
	return opts.FailoverIncomplete && (opts.FailoverAvailable == nil || opts.FailoverAvailable())
}

func (opts Options) shouldRetryIncomplete(err error) bool {
	if err == nil {
		return false
	}
	if opts.FailoverIncomplete && (errors.Is(err, errWorkerWindow) || llm.IsFailoverEligibleError(err)) {
		return true
	}
	if opts.RetryIncomplete && llm.IsTransientError(err) {
		return true
	}
	return false
}

var errEveryReviewerFailed = errors.New("every reviewer failed")

type everyReviewerFailedError struct {
	cause error
}

func (e *everyReviewerFailedError) Error() string {
	return fmt.Sprintf("%s: %v", errEveryReviewerFailed.Error(), e.cause)
}

func (e *everyReviewerFailedError) Unwrap() error {
	return e.cause
}

func (e *everyReviewerFailedError) Is(target error) bool {
	return target == errEveryReviewerFailed
}

func strictController(input *source.ReviewInput) codefs.StrictController {
	if input == nil || input.FS == nil {
		return nil
	}
	sc, _ := input.FS.(codefs.StrictController)
	return sc
}

func Run(ctx context.Context, opts Options) (Result, error) {
	if opts.Input != nil {
		var closeReaders func()
		ctx, closeReaders = tools.WithBlobReaders(ctx)
		defer closeReaders()
		ctx = perf.WithFS(ctx, opts.Input.FSStats)
	}
	result, err := runReview(ctx, opts)
	if err == nil && opts.Discussions.Incomplete() {
		result.Warnings = append(result.Warnings, "Some requirement discussions could not be read; acceptance criteria may be incomplete.")
	}
	if err == nil {
		if sc := strictController(opts.Input); sc != nil {
			if failure := sc.Err(); failure != nil {
				return result, failure
			}
		}
	}
	return result, err
}

func appendSummaryNote(summary, note string) string {
	summary = strings.TrimSpace(summary)
	note = strings.TrimSpace(note)
	if note == "" {
		return summary
	}
	if summary == "" {
		return note
	}
	if strings.Contains(summary, note) {
		return summary
	}
	if strings.Contains(summary, "\n") || strings.HasPrefix(summary, "- ") || strings.HasPrefix(summary, "* ") {
		return summary + "\n- " + note
	}
	return summary + " " + note
}

func runReview(ctx context.Context, opts Options) (out Result, runErr error) {
	if err := opts.SurveyTurns.Validate(); err != nil {
		return Result{}, fmt.Errorf("survey_turns: %w", err)
	}
	if err := opts.ReviewerTurns.Validate(); err != nil {
		return Result{}, fmt.Errorf("reviewer_turns: %w", err)
	}
	started := time.Now()
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	if sc := strictController(opts.Input); sc != nil {
		defer sc.Bind(cancel)()
	}
	var budget *timeBudget
	if opts.Timeout > 0 {
		budget = newTimeBudget(parent, opts.Timeout, cancel)
		if opts.JobWindow != nil {
			budget.reserveJobTime(opts.JobWindow)
		}
		defer func() {
			remaining, total, _ := budget.remaining()
			out.ActiveTime = total - remaining
			out.ActiveTimeRemaining = remaining
			budget.close()
		}()
		ctx = context.WithValue(ctx, budgetKey{}, budget)
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 120 * time.Second
	}
	if opts.Language == "" {
		opts.Language = "zh"
	}
	opts.Plan = normalizePlan(opts.Plan)
	if probeGate := EndpointProbeFromContext(ctx); probeGate != nil {
		home := opts.checkpointEndpoint()
		if home != "" && !probeGate.IsAdmitted(home) {
			adm := probeGate.Admit(home)
			if !adm.Allowed && !opts.Priority {
				return Result{}, ErrEndpointProbeBlocked
			}
			if adm.Allowed && adm.Probing {
				defer probeGate.Release(home)
			}
		}
	}
	if opts.Artifacts != nil && opts.Artifacts.Dir != "" {
		// A reused directory may contain approval from a previous run.
		// An early failure or a run without a planner cannot replace it.
		for _, name := range []string{"manifest.json", "assessment.json"} {
			_ = os.Remove(filepath.Join(opts.Artifacts.Dir, name))
		}
	}
	snapshotErr := func() error {
		if sc := strictController(opts.Input); sc != nil {
			return sc.Err()
		}
		return nil
	}
	earlyFailResult := func(art *Artifacts, mode string, class store.FailureClass, cause error) Result {
		res := Result{Duration: time.Since(started)}
		if art != nil {
			res.LogDir = art.Dir
		}
		mb := NewManifestBuilder(mode)
		_ = mb.SealSelected()
		_ = mb.SetRunFailure(class, cause.Error())
		if manifest, merr := mb.Finalize(res.Duration); merr == nil {
			summary := manifest.Summary()
			res.Manifest = &manifest
			res.Coverage = &summary
			if art != nil {
				_ = art.WriteJSON("manifest.json", res.Manifest)
			}
		}
		return res
	}
	if opts.Plan != "survey" {
		err := fmt.Errorf("unknown plan %q", opts.Plan)
		return earlyFailResult(opts.Artifacts, opts.Plan, store.FailureConfiguration, err), err
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 2
	}
	if opts.Pool == nil {
		opts.Pool = NewWorkerPool(opts.Concurrency)
	}
	if lane := poolLaneFromContext(ctx); lane != nil && lane.BelongsTo(opts.Pool) {
		opts.lane = lane
		opts.Pool.SetLaneUrgent(lane, opts.Priority)
	} else {
		opts.lane = &PoolLane{urgent: opts.Priority}
	}
	opts.Overflow = sanitizeOverflow(opts)
	budgetFired := func() bool {
		return budget != nil && budget.fired()
	}
	progress := func(stage string) {
		if opts.Progress != nil {
			opts.Progress(stage)
		}
	}
	artifacts := opts.Artifacts
	var err error
	if artifacts == nil {
		artifacts, err = NewArtifactsWithOptions(ArtifactsOptions{Debug: opts.DebugLogs})
		if err != nil {
			return Result{}, err
		}
	}
	defer artifacts.Close()
	// Only the finalized manifest knows which directions actually finished.
	// Return and log the same assessment, including on partial error exits.
	defer func() {
		if runErr == nil && !opts.TargetOnly {
			applyMergeConflictOutcome(&out, opts.Input, opts.Language)
		}
		if out.Assessment != nil {
			out.ApplyCoverageAssessment()
			_ = artifacts.WriteDebugJSON("assessment.json", out.Assessment)
		}
	}()
	opts.ContextWindow = effectiveContextWindow(opts.Model, opts.ContextWindow)
	opts.scaleBudget = opts.effectiveScaleBudget()
	if opts.SoftOutputTokenBudget > 0 {
		opts.scaleBudget.SoftOutputTokenLimit = opts.SoftOutputTokenBudget
		opts.budgetTracker = newSoftBudgetTracker()
	}
	if opts.TurnTimeout == 0 && opts.AttemptID != "" {
		opts.TurnTimeout = DefaultServiceTurnTimeout
	} else if opts.TurnTimeout < 0 {
		opts.TurnTimeout = 0
	}
	opts.passTracker = newPassEndpointTracker(opts.checkpointEndpoint(), opts.canFailover)
	if opts.TargetOnly {
		return runTargetOnlyRecheck(ctx, opts, artifacts, started, budgetFired, snapshotErr, earlyFailResult, progress)
	}

	common := BuildCommonWithBudget(opts.Input, opts.Language, opts.ContextWindow)
	opts.checklists = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	reviewed := opts.Input.Diff.Reviewed()
	if len(reviewed) > 0 {
		opts.surveyTaskText = surveyTaskForOpts(common, opts, opts.checklists)
	}
	fingerprint := computeInputFingerprintWithSnapshot(common, opts, opts.checklists)
	// Route the whole review (including resumed turns) by its stable input identity.
	opts.sessionID = fingerprint[:32]
	cp, releaseCheckpoint := beginCheckpoint(opts, common, fingerprint)
	defer releaseCheckpoint()
	if cp != nil {
		if opts.Discussions != nil {
			cp.discussionIncomplete = opts.Discussions.Incomplete
			if cp.cp.DiscussionIncomplete {
				opts.Discussions.MarkIncomplete()
			}
		}
	}

	outputs := &agent.OutputStore{Dir: artifacts.Dir, Head: opts.Input.Head}
	if cp != nil && cp.store != nil {
		outputs = agent.ResumeOutputs(cp.store.dir, fingerprint, opts.Input.Head, cp.cp.Outputs)
		cp.outputs = outputs
		if opts.Fresh {
			cp.freshSaved = freshCheckpointSaved(ctx)
		}
	}
	defer func() {
		if cp != nil && cp.store != nil {
			// Stop and drain the async writer before CloseKeeping removes
			// unreferenced output files so no later retry can overwrite the
			// checkpoint with an emptied OutputStore index.
			cp.closeAsyncWriter()
			outputs.CloseKeeping(cp.retainedOutputs())
		} else {
			outputs.Close()
		}
	}()
	env := tools.Env{
		Discussions:    opts.Discussions,
		Outputs:        outputs,
		OutputCap:      agent.ProgramOutputCap,
		PageCap:        reviewToolOutputCap,
		BatchCap:       reviewTurnOutputCap,
		FS:             opts.Input.FS,
		RepoDir:        opts.Input.RepoDir,
		MainDir:        opts.Input.MainDir,
		Base:           opts.Input.Base,
		Worktree:       opts.Input.Mode == source.ModeWorktree && !opts.Input.IsFrozen(),
		SensitivePaths: opts.Input.SensitivePaths(),
		Diff:           opts.Input.Diff,
	}.WithReadCache()
	env.VisibleHead = visibleDiffLinesForCommon(reviewed, common)
	toolset := tools.All(env)

	usageByAgent := map[string]llm.Usage{}
	var usageMu sync.Mutex
	addUsage := func(name string, usage llm.Usage) {
		usageMu.Lock()
		u := usageByAgent[name]
		u.Add(usage)
		usageByAgent[name] = u
		usageMu.Unlock()
	}

	excludedSet := opts.Input.Diff
	if opts.Input.Anchor != nil {
		excludedSet = opts.Input.Anchor
	}
	initialMode := "survey"
	reviewedLines := 0
	for _, f := range reviewed {
		reviewedLines += f.Added + f.Deleted
	}
	metrics := NewMetricsCollector(RunMetricsInit{
		FS:            opts.Input.FSStats,
		Mode:          initialMode,
		DiffBytes:     common.DiffBytes,
		ReviewedLines: reviewedLines,
		ContextWindow: opts.ContextWindow,
	})
	if opts.FailoverWait > 0 {
		metrics.RecordFailoverWait(opts.FailoverWait)
	}
	opts.metrics = metrics
	manifestBuilder, seedErr := seedManifest(initialMode, opts.Input, excludedSet)
	if seedErr != nil {
		_ = manifestBuilder.SetRunFailure(store.FailureInternal, seedErr.Error())
	}
	var initialExcluded []sink.ExcludedFile
	for _, item := range initialExcludedFiles(opts.Input) {
		if !manifestBuilder.HasSelected(item.Path) {
			initialExcluded = append(initialExcluded, item)
		}
	}
	result := Result{LogDir: artifacts.Dir, Excluded: initialExcluded}

	gate := newLaunchGateForIdle(opts.IdleTimeout)
	recheckCh := make(chan recheckOutcome, 1)
	recheckStarted := false
	recheckCtx, cancelRecheck := context.WithCancel(ctx)
	defer cancelRecheck()
	var historyFor func(Endpoint) []llm.Message
	recheckCP := cp
	startRecheck := func() {
		if (opts.RefreshPrior == nil && len(opts.Input.Prior) == 0) || recheckStarted {
			return
		}
		recheckStarted = true
		refreshPrior := opts.RefreshPrior
		recheckOpts := opts
		recheckOpts.RefreshPrior = nil
		localCP := recheckCP
		localHistoryFor := historyFor
		go func() {
			if refreshPrior != nil {
				if budgetFired() || recheckCtx.Err() != nil {
					recheckCh <- recheckOutcome{skipped: true, budgetExpired: true}
					return
				}
				fresh, refreshErr := refreshPrior(recheckCtx)
				if refreshErr != nil {
					recheckCh <- recheckOutcome{err: refreshErr, refreshFailed: true, budgetExpired: budgetFired()}
					return
				}
				if len(fresh) == 0 {
					recheckCh <- recheckOutcome{skipped: true}
					return
				}
				if recheckTaskWithOptions(fresh, recheckOpts.Language, recheckOpts.Experiments.ReasoningFirst) != recheckTaskWithOptions(recheckOpts.Input.Prior, recheckOpts.Language, recheckOpts.Experiments.ReasoningFirst) {
					localCP = nil
				}
				inputCopy := *recheckOpts.Input
				inputCopy.Prior = fresh
				recheckOpts.Input = &inputCopy
			}
			if len(recheckOpts.Input.Prior) == 0 {
				recheckCh <- recheckOutcome{skipped: true}
				return
			}
			// Rebuttals require a direct numbered read of the current head.
			recheckEnv := env
			recheckEnv.VisibleHead = nil
			recheckCh <- runRecheckWithCheckpoint(recheckCtx, recheckOpts, common, tools.All(recheckEnv), artifacts, localCP, gate, addUsage, localHistoryFor)
		}()
	}

	var finalizeOnce sync.Once
	finalize := func() {
		finalizeOnce.Do(func() {
			report := UsageReport{Agents: map[string]AgentUsage{}}
			usageMu.Lock()
			for name, usage := range usageByAgent {
				report.Agents[name] = AgentUsage{
					Usage:           usage,
					CacheHitRate:    usage.CacheHitRate(),
					ReasoningTokens: usage.Reasoning,
					ReasoningShare:  usage.ReasoningShare(),
				}
				report.Total.Add(usage)
			}
			usageMu.Unlock()
			report.CacheHitRate = report.Total.CacheHitRate()
			report.ReasoningTokens = report.Total.Reasoning
			report.ReasoningShare = report.Total.ReasoningShare()
			_ = artifacts.WriteJSON("usage.json", report)
			result.Usage = report.Total
			result.UsageByAgent = usageByAgent
			result.Duration = time.Since(started)
			if manifest, merr := manifestBuilder.Finalize(result.Duration); merr == nil {
				summary := manifest.Summary()
				result.Manifest = &manifest
				result.Coverage = &summary
				_ = artifacts.WriteJSON("manifest.json", result.Manifest)
			}
			result.finalizeMetrics(metrics, artifacts)
		})
	}
	defer finalize()

	if seedErr != nil {
		finalize()
		return result, seedErr
	}
	if snapErr := snapshotErr(); snapErr != nil {
		class := classifyFailure(snapErr)
		if class == store.FailureUnknown {
			class = store.FailureInternal
		}
		_ = manifestBuilder.SetRunFailure(class, snapErr.Error())
		finalize()
		return result, snapErr
	}
	if len(reviewed) == 0 && len(opts.Input.Prior) == 0 && opts.RefreshPrior == nil {
		empty := []finding.Finding{}
		_ = artifacts.WriteDebugJSON("candidates.json", []finding.Candidate{})
		_ = artifacts.WriteDebugJSON("findings.json", empty)
		result.Findings = empty
		if sensitiveOnlyDiff(opts.Input.Diff) {
			result.Assessment = &finding.Assessment{
				Verdict: finding.AssessmentNeedsDecision,
				Summary: sensitiveOnlySummary(opts.Language),
			}
		}
		cp.finish(opts)
		finalize()
		return result, nil
	}

	var reviewers []reviewerOutcome
	var reviewerFailures []Failure
	var reviewerAgents []AgentReport
	var activeDirections []Direction
	var filterHistoryStage reviewStage

	switch {
	case len(reviewed) == 0:
		progress("recheck")
		startRecheck()
	case eligibleForSinglePassFastPath(opts, common, reviewed, cp):
		fastDir := singlePassDirection()
		_ = manifestBuilder.RegisterDirection("d:1", fmt.Sprintf("1. %s", fastDir.Name))
		_ = manifestBuilder.SealDirections()
		activeDirections = []Direction{fastDir}
		clearDirections := opts.Live.trackDirections(opts.AttemptID, activeDirections)
		defer clearDirections()
		var outcome reviewerOutcome
		outcome, reviewerFailures, reviewerAgents, historyFor, err = runSinglePassReview(
			ctx, opts, common, reviewed, toolset, artifacts, cp, addUsage, progress,
		)
		reviewers = []reviewerOutcome{outcome}
		if err == nil {
			result.Assessment = outcome.assessment
			filterHistoryStage = stageReviewer
		}
		metrics.RecordDirectionResult(DirectionIDForIndex(1), fastDir.Name, fastDir.Focus, len(outcome.candidates), nil)
		metrics.RecordDirectionStats(DirectionIDForIndex(1), outcome.stats.Turns, outcome.duration, outcome.usage)
		applyDirectionOutcomes(manifestBuilder, reviewers, budgetFired() && parent.Err() == nil, budget.limit(opts.Timeout))
		for _, failure := range reviewerFailures {
			if failure.Direction != "" {
				result.IncompleteDirections = append(result.IncompleteDirections, failure.Direction)
			}
		}
		if outcome.err == nil && isTruncatedStop(outcome.stats) && outcome.direction != "" && !slices.Contains(result.IncompleteDirections, outcome.direction) {
			result.IncompleteDirections = append(result.IncompleteDirections, outcome.direction)
		}
	default:
		cp.validatePlanningState(opts.scaleBudget, reviewed)
		var surveyRes agent.Result
		var surveyReport AgentReport
		var surveyRestored bool
		if surveyRes, surveyReport, surveyRestored = cp.surveyState(common, opts, toolset); surveyRestored {
			opts.restoredSurvey = &surveyRes
			result.Agents = append(result.Agents, surveyReport)
		} else {
			progress("survey")
			surveyRes, surveyReport, err = runSurvey(ctx, opts, common, toolset, artifacts, cp, addUsage)
			result.Agents = append(result.Agents, surveyReport)
			if err == nil {
				metrics.RecordSurveyMessages(surveyRes.Messages)
				filterHistoryStage = stageSurvey
				surveyRes.Messages = stripOpenAIChatSurveyReasoning(opts.Client, surveyRes.Messages)
				surveyRes.Messages = markLastPartCache(surveyRes.Messages)
				cp.recordSurveyDone(surveyRes, surveyReport, opts.surveyTaskText)
			}
		}
		if err != nil {
			result.Failures = append(result.Failures, Failure{Agent: "survey", Error: llm.SanitizeErrorText(err.Error())})
		} else {
			if surveyRestored {
				metrics.RecordSurveyMessages(surveyRes.Messages)
			}
			var directions []Direction
			var plannerAssessment *finding.Assessment
			var plannerReport AgentReport
			var plannerUsage llm.Usage
			var cache plannerCache
			plannerFallback := false
			saved := cp.directionsState()
			if saved != nil {
				directions = saved.directions
				plannerAssessment = saved.assessment
				plannerReport = saved.report
				cache = saved.cache
				result.Agents = append(result.Agents, plannerReport)
			} else {
				progress("plan")
				var plannerDur time.Duration
				directions, plannerAssessment, plannerReport, plannerUsage, plannerDur, err = runPlanner(ctx, opts, common, surveyRes, reviewed, toolset, artifacts, cp, addUsage)
				result.Agents = append(result.Agents, plannerReport)
				if err == nil {
					filterHistoryStage = stagePlanner
					cache = opts.surveyCache(isPlannerCacheWarm(plannerUsage, plannerDur, false), plannerReport.Stats, plannerUsage)
				} else {
					result.Failures = append(result.Failures, Failure{Agent: "planner", Error: llm.SanitizeErrorText(err.Error())})
					if !budgetFired() && !providerFailure(err) && !opts.shouldRetryIncomplete(err) {
						plannerFallback, err = plannerFailure(ctx, opts.scaleBudget.Tier, err)
					}
					if plannerFallback {
						result.Warnings = append(result.Warnings, "Review planner failed and fell back to a single general review direction; architectural direction assessment is unavailable.")
						plannerAssessment = nil
						directions = []Direction{{
							Name:      "Full Change Review",
							Focus:     "Review all modified files, edge cases, and interactions introduced by this change.",
							Questions: []string{"Are there any correctness, concurrency, resource-lifecycle, or security bugs in the changed code?"},
						}}
					}
				}
			}
			if err == nil {
				result.Assessment = plannerAssessment

				workerCount := len(directions)
				if len(opts.Input.Prior) > 0 || opts.RefreshPrior != nil {
					workerCount++
				}
				var verbatim bool
				historyFor, verbatim = directionHistory(opts, common, surveyRes, workerCount, cache)
				if saved == nil && !plannerFallback {
					cp.recordDirectionsDone(directions, plannerAssessment, plannerReport, cache, verbatim)
				}
				// A successful, single-turn Planner just warmed this exact prefix on
				// the home endpoint. Bypass launchGate on home even when overflow
				// endpoints are configured (spilled workers use separate pools and
				// already hand off launchGate immediately). Keep the barrier for new
				// prefixes, effort mismatches (including non-effort-scoped in-turn
				// stream drop step-downs), low reuse, and unknown usage.
				plannerEffort := opts.stageEffort(opts.Effort, stagePlanner)
				reviewerEffort := opts.stageEffort(opts.Effort, stageReviewer)
				effortScoped := agent.EffortScopedCache(opts.Client, opts.Model)
				effortAligned := plannerEffort == reviewerEffort && (effortScoped || plannerReport.Stats.StreamDrops == 0)
				if verbatim && cache.warm && plannerUsage.CacheRead > 0 && plannerUsage.CacheHitRate() >= handoffWarmPlannerHitRate &&
					plannerReport.Stats.Turns == 1 && effortAligned {
					gate = nil
				}
				for i, direction := range directions {
					k := i + 1
					_ = manifestBuilder.RegisterDirection(fmt.Sprintf("d:%d", k), fmt.Sprintf("%d. %s", k, direction.Name))
				}
				_ = manifestBuilder.SealDirections()
				activeDirections = directions
				clearDirections := opts.Live.trackDirections(opts.AttemptID, directions)
				defer clearDirections()
				opts.homePrefixWarm = cache.warm && plannerUsage.CacheRead > 0 &&
					plannerUsage.CacheHitRate() >= handoffMinPlannerHitRate && effortAligned
				opts.homeVerbatim = verbatim
				reviewers, reviewerFailures, reviewerAgents, err = runDirectionReviewersWithCheckpoint(
					ctx, opts, common, directions, historyFor, toolset, artifacts, cp, !plannerFallback, gate, addUsage, progress, startRecheck,
				)
				homeReviewerRan := false
				for i, outcome := range reviewers {
					if outcome.reused {
						continue
					}
					if i < len(reviewerAgents) && outcome.stats.Turns > 0 && reviewerAgents[i].Model == "" {
						homeReviewerRan = true
						break
					}
				}
				if homeReviewerRan || !verbatim || filterHistoryStage == "" {
					filterHistoryStage = stageReviewer
				}
				for i, dir := range directions {
					if i >= len(reviewers) {
						break
					}
					dirID := DirectionIDForIndex(i + 1)
					metrics.RecordDirectionResult(dirID, dir.Name, dir.Focus, len(reviewers[i].candidates), nil)
					metrics.RecordDirectionStats(dirID, reviewers[i].stats.Turns, reviewers[i].duration, reviewers[i].usage)
				}
				applyDirectionOutcomes(manifestBuilder, reviewers, budgetFired() && parent.Err() == nil, budget.limit(opts.Timeout))
				for _, failure := range reviewerFailures {
					if failure.Direction != "" {
						result.IncompleteDirections = append(result.IncompleteDirections, failure.Direction)
					}
				}
				// Early timeout and retry exits may skip finding collection.
				for _, outcome := range reviewers {
					if outcome.err == nil && isTruncatedStop(outcome.stats) && outcome.direction != "" && !slices.Contains(result.IncompleteDirections, outcome.direction) {
						result.IncompleteDirections = append(result.IncompleteDirections, outcome.direction)
					}
				}
			}
		}
	}

	result.Failures = append(result.Failures, reviewerFailures...)
	result.Agents = append(result.Agents, reviewerAgents...)
	if err != nil {
		cancelRecheck()
	}
	// An upstream failure invalidates the pass even at the last endpoint.
	// Preserve its type so the runner and policy can decide whether to retry.
	incompleteAgent := func(agentErr error, direction bool) bool {
		if agentErr == nil {
			return false
		}
		if providerFailure(agentErr) {
			return true
		}
		switch classifyFailure(agentErr) {
		case store.FailureProvider:
			return true
		case store.FailureTurnLimit, store.FailureBudget, store.FailureFormat, store.FailureTimeout:
			return direction && opts.RetryIncomplete
		default:
			return false
		}
	}
	hasIncompleteReviewers := func() bool {
		for _, outcome := range reviewers {
			if incompleteAgent(outcome.err, true) || (outcome.err == nil && opts.RetryIncomplete && isTruncatedStop(outcome.stats)) {
				return true
			}
		}
		return false
	}
	populateCompletedFindings := func() ([]finding.Candidate, []finding.Finding) {
		anchorSet := opts.Input.Diff
		if opts.Input.Anchor != nil {
			anchorSet = opts.Input.Anchor
		}
		var candidates []finding.Candidate
		nextID := 1
		for _, outcome := range reviewers {
			// Once retries are exhausted, drop directions that still failed or hit
			// budget/turn limits instead of mixing truncated output into the review.
			if !outcome.complete() {
				continue
			}
			for _, c := range outcome.candidates {
				c.ID = fmt.Sprintf("c%d", nextID)
				nextID++
				c.Group = outcome.group
				candidates = append(candidates, c)
			}
		}
		_ = artifacts.WriteDebugJSON("candidates.json", candidates)
		readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
		defer cancelRead()
		var readHead finding.HeadFileReader
		if env.RepoDir != "" || env.FS != nil {
			readHead = func(path string) (string, error) {
				return env.ReadHeadContent(readCtx, path)
			}
		}
		var anchored []finding.Finding
		for _, c := range candidates {
			f := finding.CandidateToFinding(c)
			finding.ResolveLocation(&f, anchorSet, readHead)
			finding.Anchor(&f, anchorSet)
			anchored = append(anchored, f)
		}
		// Filter known findings BEFORE Dedupe so an overlapping known finding's
		// ExistingCode cannot pollute a merged new finding.
		filtered := finding.FilterKnownWithDiff(anchored, opts.Input.Known, opts.Input.Anchor, opts.Input.Diff)
		result.Findings = finding.Dedupe(filtered)
		uniquifyFindingIDs(result.Findings)
		for i := range result.Findings {
			finding.Anchor(&result.Findings[i], anchorSet)
		}
		result.Candidates = candidates
		return candidates, anchored
	}

	var recheckErr error
	var recheckClass store.FailureClass
	var recheckBudgetExpired bool
	var refreshFailureErr error
	var preCandidates []finding.Candidate
	var preAnchored []finding.Finding
	var preFilterAgent *AgentReport
	var preFilterErr error
	preFiltered := false
	if recheckStarted {
		var recheck recheckOutcome
		recheckDone := false
		select {
		case recheck = <-recheckCh:
			recheckDone = true
		default:
		}
		// Run evidence verification and conservative-filter immediately while
		// recheck continues in the background so the filter hits the hot Survey
		// KV prefix instead of waiting behind recheck.
		if !recheckDone && err == nil && !budgetFired() && ctx.Err() == nil && snapshotErr() == nil &&
			len(reviewed) > 0 && opts.Experiments.ConservativeFilter && !hasIncompleteReviewers() {
			preCandidates, preAnchored = populateCompletedFindings()
			evCtx, cancelEv := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			evReport := VerifyFindingsEvidence(evCtx, result.Findings, opts.Input, toolset...)
			cancelEv()
			result.EvidenceCheck = &evReport
			_ = artifacts.WriteDebugJSON("evidence_check.json", evReport)
			filtered, filterRep, filterAgent, filterErr := runConservativeFilter(ctx, opts, common, toolset, result.Findings, result.EvidenceCheck, historyFor, filterHistoryStage, artifacts, addUsage)
			result.Findings = filtered
			result.FilterReport = &filterRep
			preFilterAgent = filterAgent
			preFilterErr = filterErr
			_ = artifacts.WriteDebugJSON("conservative_filter.json", filterRep)
			preFiltered = true
		}
		if !recheckDone {
			select {
			case recheck = <-recheckCh:
			default:
				if len(reviewed) > 0 && err == nil {
					progress("recheck")
				}
				recheck = <-recheckCh
			}
		}
		switch {
		case recheck.refreshFailed:
			if err == nil {
				err = recheck.err
			}
			if recheck.budgetExpired && parent.Err() == nil {
				recheckBudgetExpired = true
			} else if !errors.Is(recheck.err, context.Canceled) || parent.Err() == nil {
				refreshFailureErr = recheck.err
				result.Failures = append(result.Failures, Failure{Agent: "recheck", Error: llm.SanitizeErrorText(recheck.err.Error())})
			}
		case recheck.skipped:
			if recheck.budgetExpired {
				recheckBudgetExpired = true
			}
		default:
			result.Rechecks = recheck.rechecks
			result.Agents = append(result.Agents, recheck.report)
			recheckErr = recheck.err
			recheckClass = recheckFailureClass(recheckErr, recheck.report.Stats)
			if recheck.failure != nil {
				result.Failures = append(result.Failures, *recheck.failure)
			}
		}
	} else if endpointBlocksFallback(err) && len(opts.Input.Prior) > 0 {
		if saved, report, ok := cp.completedRecheck(opts.Input.Prior); ok {
			result.Rechecks = saved
			result.Agents = append(result.Agents, report)
		}
	}
	if preFilterAgent != nil {
		result.Agents = append(result.Agents, *preFilterAgent)
	}
	result.Warnings = append(append(append([]string(nil), opts.Input.ChecklistWarnings...), result.Warnings...), truncationWarnings(result.Agents)...)
	writeFailures := func() {
		if len(result.Failures) > 0 || artifacts.Debug {
			_ = artifacts.WriteJSON("failures.json", result.Failures)
		}
		_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
		finalize()
	}
	if snapErr := snapshotErr(); snapErr != nil {
		class := classifyFailure(snapErr)
		if class == store.FailureUnknown {
			class = store.FailureInternal
		}
		_ = manifestBuilder.SetRunFailure(class, snapErr.Error())
		writeFailures()
		return result, snapErr
	}
	if recheckErr != nil && err == nil && ctx.Err() == nil && !budgetFired() {
		// A failed follow-up cannot erase the work of completed reviewers.
		_ = manifestBuilder.setRunFailure(recheckClass, recheckErr.Error(), true)
		if !errors.Is(recheckErr, errTruncatedRecheck) {
			result.Warnings = append(result.Warnings, store.RecheckIncompleteWarning)
		}
	}
	collectIncomplete := func() *IncompleteRetryableError {
		var failedAgents []string
		var retryCauses []error
		for _, outcome := range reviewers {
			switch {
			case incompleteAgent(outcome.err, true):
				failedAgents = append(failedAgents, outcome.agentName)
				retryCauses = append(retryCauses, outcome.err)
			case outcome.err == nil && opts.RetryIncomplete && isTruncatedStop(outcome.stats):
				failedAgents = append(failedAgents, outcome.agentName)
				retryCauses = append(retryCauses, errors.New(truncationFailureReason(outcome.stats)))
			}
		}
		if incompleteAgent(recheckErr, false) || (opts.RetryIncomplete && (errors.Is(recheckErr, errTruncatedRecheck) || recheckClass == store.FailureFormat || recheckClass == store.FailureTurnLimit)) {
			failedAgents = append(failedAgents, "recheck")
			retryCauses = append(retryCauses, recheckErr)
		}
		if len(failedAgents) == 0 {
			return nil
		}
		retry := &IncompleteRetryableError{FailedAgents: failedAgents, Cause: errors.Join(retryCauses...)}
		// The service can exhaust its last seconds during evidence checks
		// or the handoff. Finish a usable local result before it decides.
		if opts.AttemptID != "" && opts.RetryIncomplete && err == nil && recheckErr == nil && canKeepCompletedDirections(reviewers) {
			result.RetryIfTime = retry
			return nil
		}
		return retry
	}

	completedDirectionCount := func() int {
		n := 0
		for _, outcome := range reviewers {
			if outcome.complete() {
				n++
			}
		}
		return n
	}
	appendPartialPreservationWarning := func(reason string, completed int) {
		if completed <= 0 {
			return
		}
		if incomplete := len(result.IncompleteDirections); incomplete > 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Review %s before all directions finished; preserved findings from %d completed %s (%d incomplete).", reason, completed, plural(completed, "direction"), incomplete))
			return
		}
		result.Warnings = append(result.Warnings, fmt.Sprintf("Review %s after all %d %s finished; preserved completed direction findings while follow-up stages were incomplete.", reason, completed, plural(completed, "direction")))
	}

	// All reviewers and rechecks have released their slots. Report the cap
	// they actually received after any waits for service capacity.
	opts.Timeout = budget.limit(opts.Timeout)

	if budgetFired() && parent.Err() == nil {
		result.TimedOut = true
		timeoutReason := (&reviewTimeoutError{timeout: opts.Timeout}).Error()
		if completedDirectionCount() == 0 {
			// Record the active budget independently of the error returned for
			// failover or retry. Endpoint limits stay attached to agent reports.
			_ = manifestBuilder.SetRunFailure(store.FailureTimeout, timeoutReason)
			if opts.RetryIncomplete || opts.FailoverIncomplete {
				if inc := collectIncomplete(); inc != nil {
					writeFailures()
					return result, inc
				}
			}
			writeFailures()
			return result, fmt.Errorf("%w: no reviewer finished (%s)", ErrReviewTimeout, timeoutReason)
		}
		if recheckErr != nil || recheckBudgetExpired || (!recheckStarted && (len(opts.Input.Prior) > 0 || opts.RefreshPrior != nil)) {
			_ = manifestBuilder.SetRunFailure(store.FailureTimeout, timeoutReason)
			result.Warnings = append(result.Warnings, "The active review budget expired before recheck completed.")
		}
		_ = manifestBuilder.OverridePendingFailureCause(store.FailureTimeout, timeoutReason)
		if inc := collectIncomplete(); inc != nil {
			if completed := completedDirectionCount(); completed > 0 {
				if !preFiltered {
					populateCompletedFindings()
				}
				_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
				appendPartialPreservationWarning("timed out", completed)
			}
			writeFailures()
			return result, inc
		}
		if refreshFailureErr != nil {
			if completed := completedDirectionCount(); completed > 0 {
				if !preFiltered {
					populateCompletedFindings()
				}
				_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
				appendPartialPreservationWarning("timed out", completed)
			}
			_ = manifestBuilder.SetRunFailure(classifyFailure(refreshFailureErr), refreshFailureErr.Error())
			writeFailures()
			return result, refreshFailureErr
		}
	} else if err != nil {
		// A terminal all-failed error already carries every cause. Only narrow
		// it to the retry set if another pass is available.
		if parent.Err() == nil && errors.Is(err, errEveryReviewerFailed) && (opts.RetryIncomplete || opts.FailoverIncomplete) {
			if inc := collectIncomplete(); inc != nil {
				writeFailures()
				return result, inc
			}
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(parent.Err(), context.DeadlineExceeded) {
			result.TimedOut = true
		}
		if completed := completedDirectionCount(); completed > 0 {
			if !preFiltered {
				populateCompletedFindings()
			}
			_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
			if len(result.IncompleteDirections) > 0 {
				appendPartialPreservationWarning("stopped early", completed)
			}
		}
		if parent.Err() != nil {
			_ = manifestBuilder.SetRunFailure(classifyFailure(parent.Err()), parent.Err().Error())
		} else if !errors.Is(err, errEveryReviewerFailed) {
			cause := err
			if errors.Is(err, context.Canceled) {
				if c := context.Cause(ctx); c != nil && !errors.Is(c, context.Canceled) {
					cause = c
				}
			}
			_ = manifestBuilder.SetRunFailure(classifyFailure(cause), cause.Error())
		}
		writeFailures()
		return result, err
	} else if ctx.Err() != nil {
		cause := context.Cause(ctx)
		if cause == nil {
			cause = ctx.Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(parent.Err(), context.DeadlineExceeded) {
			result.TimedOut = true
		}
		if completed := completedDirectionCount(); completed > 0 {
			if !preFiltered {
				populateCompletedFindings()
			}
			_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
			reason := "was canceled"
			if result.TimedOut {
				reason = "timed out"
			}
			appendPartialPreservationWarning(reason, completed)
		}
		_ = manifestBuilder.SetRunFailure(classifyFailure(cause), cause.Error())
		writeFailures()
		return result, ctx.Err()
	}

	if !result.TimedOut {
		var breakerStopped []string
		for _, outcome := range reviewers {
			var breakerErr *llm.StreamBreakerError
			if outcome.err != nil && !errors.As(outcome.err, new(*endpointTrippedError)) && errors.As(outcome.err, &breakerErr) {
				label := outcome.agentName
				if outcome.direction != "" {
					label = fmt.Sprintf("%s (%s)", outcome.agentName, outcome.direction)
				}
				breakerStopped = append(breakerStopped, label)
			}
		}
		if len(breakerStopped) > 0 {
			completed := completedDirectionCount()
			if completed > 0 {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s stopped after repeated empty/truncated model stream drops; preserved findings from %d completed %s.", strings.Join(breakerStopped, ", "), completed, plural(completed, "direction")))
			} else {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s stopped after repeated empty/truncated model stream drops; review coverage is incomplete.", strings.Join(breakerStopped, ", ")))
			}
		}
		if inc := collectIncomplete(); inc != nil {
			if completedDirectionCount() > 0 {
				if !preFiltered {
					populateCompletedFindings()
				}
				_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
			}
			writeFailures()
			return result, inc
		}
	}

	var candidates []finding.Candidate
	var anchored []finding.Finding
	if preFiltered {
		candidates, anchored = preCandidates, preAnchored
		if result.TimedOut {
			if completed := completedDirectionCount(); completed > 0 && len(result.IncompleteDirections) > 0 {
				appendPartialPreservationWarning("timed out", completed)
			}
		}
		if preFilterErr != nil {
			if budgetFired() && parent.Err() == nil {
				result.TimedOut = true
			} else if parent.Err() != nil {
				writeFailures()
				return result, parent.Err()
			} else {
				writeFailures()
				return result, preFilterErr
			}
		}
	} else {
		candidates, anchored = populateCompletedFindings()
		if result.TimedOut {
			if completed := completedDirectionCount(); completed > 0 && len(result.IncompleteDirections) > 0 {
				appendPartialPreservationWarning("timed out", completed)
			}
		}
		evCtx, cancelEv := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		evReport := VerifyFindingsEvidence(evCtx, result.Findings, opts.Input, toolset...)
		cancelEv()
		result.EvidenceCheck = &evReport
		_ = artifacts.WriteDebugJSON("evidence_check.json", evReport)
		if opts.Experiments.ConservativeFilter {
			if result.TimedOut || budgetFired() || ctx.Err() != nil {
				filterRep := ConservativeFilterReport{
					Enabled:   true,
					KeptCount: len(result.Findings),
					Error:     "skipped: review timed out or canceled",
				}
				result.FilterReport = &filterRep
				_ = artifacts.WriteDebugJSON("conservative_filter.json", filterRep)
			} else {
				filtered, filterRep, filterAgent, filterErr := runConservativeFilter(ctx, opts, common, toolset, result.Findings, result.EvidenceCheck, historyFor, filterHistoryStage, artifacts, addUsage)
				result.Findings = filtered
				result.FilterReport = &filterRep
				if filterAgent != nil {
					result.Agents = append(result.Agents, *filterAgent)
				}
				_ = artifacts.WriteDebugJSON("conservative_filter.json", filterRep)
				if filterErr != nil {
					if budgetFired() && parent.Err() == nil {
						result.TimedOut = true
					} else if parent.Err() != nil {
						writeFailures()
						return result, parent.Err()
					} else {
						writeFailures()
						return result, filterErr
					}
				}
			}
		}
	}
	result.Candidates = candidates
	if len(activeDirections) > 0 {
		keptByGroup := keptFindingsByGroup(candidates, anchored, result.Findings)
		for i, dir := range activeDirections {
			if i >= len(reviewers) {
				break
			}
			dirID := DirectionIDForIndex(i + 1)
			metrics.RecordDirectionResult(dirID, dir.Name, dir.Focus, len(reviewers[i].candidates), keptByGroup[reviewers[i].group])
		}
	}
	if result.Assessment == nil && len(reviewed) == 0 && sensitiveOnlyDiff(opts.Input.Diff) {
		result.Assessment = &finding.Assessment{
			Verdict: finding.AssessmentNeedsDecision,
			Summary: sensitiveOnlySummary(opts.Language),
		}
	}
	_ = artifacts.WriteDebugJSON("rechecks.json", result.Rechecks)
	_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
	if len(result.Failures) > 0 || artifacts.Debug {
		_ = artifacts.WriteJSON("failures.json", result.Failures)
	}
	_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
	// Preserve completed directions until both retry and recheck decisions are final.
	if result.RetryIfTime == nil && recheckErr == nil {
		cp.finish(opts)
	}
	finalize()
	return result, nil
}

func keptFindingsByGroup(candidates []finding.Candidate, anchored []finding.Finding, kept []finding.Finding) map[int][]finding.Finding {
	if len(kept) == 0 || len(candidates) == 0 || len(candidates) != len(anchored) {
		return nil
	}
	used := make([]bool, len(anchored))
	matchAnchored := func(f finding.Finding) int {
		baseID := f.ID
		if before, _, ok := strings.Cut(baseID, "-"); ok {
			baseID = before
		}
		for i, a := range anchored {
			if !used[i] && a.ID == baseID && a.Path == f.Path && a.Title == f.Title && a.Severity == f.Severity {
				used[i] = true
				return candidates[i].Group
			}
		}
		for i, a := range anchored {
			if !used[i] && a.ID == baseID && a.Path == f.Path && a.Title == f.Title {
				used[i] = true
				return candidates[i].Group
			}
		}
		for i, a := range anchored {
			if !used[i] && a.ID == baseID && a.Title == f.Title {
				used[i] = true
				return candidates[i].Group
			}
		}
		for i, a := range anchored {
			if a.ID == baseID {
				return candidates[i].Group
			}
		}
		return 0
	}
	byGroup := make(map[int][]finding.Finding)
	for _, f := range kept {
		if g := matchAnchored(f); g > 0 {
			byGroup[g] = append(byGroup[g], f)
		}
	}
	return byGroup
}

func uniquifyFindingIDs(findings []finding.Finding) {
	sink.SortFindings(findings)
	groups := map[string][]int{}
	for i := range findings {
		groups[findings[i].ID] = append(groups[findings[i].ID], i)
	}
	for base, idxs := range groups {
		if len(idxs) == 1 {
			continue
		}
		sort.SliceStable(idxs, func(a, b int) bool {
			if findings[idxs[a]].StartLine != findings[idxs[b]].StartLine {
				return findings[idxs[a]].StartLine < findings[idxs[b]].StartLine
			}
			return findings[idxs[a]].EndLine < findings[idxs[b]].EndLine
		})
		for n, fi := range idxs[1:] {
			findings[fi].ID = fmt.Sprintf("%s-%d", base, n+2)
		}
	}
}

func effectivePool(opts Options) *WorkerPool {
	if opts.Pool != nil {
		return opts.Pool
	}
	limit := opts.Concurrency
	if limit <= 0 {
		limit = 2
	}
	return NewWorkerPool(limit)
}

func acquireWorkerSlot(ctx context.Context, pool *WorkerPool, req slotRequest) (string, func(), error) {
	if pool == nil {
		return req.home, func() {}, nil
	}
	if req.lane == nil {
		req.lane = &poolLane{}
	}
	grant, err := pool.acquire(ctx, req)
	if err != nil {
		return "", nil, err
	}
	budget, _ := ctx.Value(budgetKey{}).(*timeBudget)
	if budget != nil && !budget.start() {
		pool.releaseBucket(req.lane, grant.bucket)
		return "", nil, timeoutError(ctx, context.Canceled, budget.limit(0))
	}
	return grant.endpoint, func() {
		if budget != nil {
			budget.stop()
		}
		pool.releaseBucket(req.lane, grant.bucket)
	}, nil
}

func jsonFinish(schema json.RawMessage, logger agent.Logger) func(string) (json.RawMessage, error) {
	return func(text string) (json.RawMessage, error) {
		raw, repaired, err := structured.Parse(text, schema)
		if repaired && logger != nil {
			logger.Log("repaired_output", map[string]any{"original": text, "repaired": raw})
		}
		if err != nil {
			return raw, err
		}
		return raw, nil
	}
}

const (
	minDirections       = 1
	sensitivePathReason = diff.ExclusionReason("sensitive path")
	reviewToolOutputCap = 24 << 10
	reviewTurnOutputCap = 48 << 10
)

func sensitiveOnlyDiff(set *diff.Set) bool {
	if set == nil || len(set.Reviewed()) > 0 {
		return false
	}
	for _, f := range set.Excluded() {
		if f.ExcludedReason == sensitivePathReason {
			return true
		}
	}
	return false
}

func sensitiveOnlySummary(language string) string {
	switch language {
	case "zh":
		return "本次变更仅包含敏感路径文件，已跳过自动代码审查，需由维护者人工确认。"
	case "ja":
		return "この変更は機密パスのみを対象としているため自動レビューをスキップしました。メンテナーによる手動確認が必要です。"
	default:
		return "All changed files are sensitive paths and were skipped by automated review; manual maintainer confirmation is required."
	}
}

func directionsFinish(logger agent.Logger) func(string) (json.RawMessage, error) {
	return directionsFinishFor(false, logger)
}

func directionsFinishFor(reasoningFirst bool, logger agent.Logger) func(string) (json.RawMessage, error) {
	return directionsFinishForBudget(reasoningFirst, reviewScaleBudget{}, nil, logger)
}

func directionsFinishForBudget(reasoningFirst bool, budget reviewScaleBudget, reviewed []*diff.File, logger agent.Logger) func(string) (json.RawMessage, error) {
	return plannerValidator(reasoningFirst, budget, reviewed, logger, nil)
}

func decodeDirections(raw json.RawMessage) ([]Direction, error) {
	dirs, _, err := decodeDirectionsPlan(raw)
	return dirs, err
}

func decodeDirectionsPlan(raw json.RawMessage) ([]Direction, *finding.Assessment, error) {
	var payload struct {
		Directions []Direction         `json:"directions"`
		Assessment *finding.Assessment `json:"assessment,omitempty"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, err
	}
	if len(payload.Directions) < minDirections {
		return nil, nil, fmt.Errorf("directions must have at least %d entry, got %d", minDirections, len(payload.Directions))
	}
	return payload.Directions, finding.NormalizeAssessment(payload.Assessment), nil
}

func runSurvey(ctx context.Context, opts Options, common CommonPrompts, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage)) (res agent.Result, report AgentReport, err error) {
	report = AgentReport{Name: "survey", Kind: "survey"}
	model := optsMetricsModel(opts)
	effort := opts.stageEffort(opts.Effort, stageSurvey)
	turns, _ := surveyGuidance(opts.Input, opts.SurveyTurns)
	obs := opts.metrics.AgentObserver(AgentMeta{
		Name:   "survey",
		Kind:   "survey",
		Model:  model,
		Effort: effort,
	})
	logger, err := artifacts.Logger("survey")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return agent.Result{}, report, err
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, "survey", "survey", "", opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(err) }()
	queueStart := time.Now()
	var release func()
	_, release, err = acquireWorkerSlot(ctx, opts.Pool, slotRequest{lane: opts.lane, priority: priorityCritical, home: opts.checkpointEndpoint()})
	obs.RecordQueueWait(time.Since(queueStart))
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.fail(err)
		return agent.Result{}, report, err
	}
	defer release()
	obs.SetModel(model, effort, false)
	liveWorker.SlotAcquired(opts.checkpointEndpoint(), false)
	// Survey caps only its input safety fuse at 45% of the real context window
	// so forked planner and direction reviewers inherit a compact prefix without
	// shrinking Survey's ContextWindow or Flash's default output token limit.
	surveyMaxInputTokens := 0
	if opts.ContextWindow > 0 {
		surveyMaxInputTokens = opts.ContextWindow * 45 / 100
	}
	surveyEndpoint := opts.checkpointEndpoint()
	wrapUpCfg := peerWrapUpConfig{
		Total:            1,
		SurveyTurns:      turns,
		SoftTimeFraction: surveyTimeFraction,
		TimeMessage:      surveyTimeMessage,
	}
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil {
		wrapUpCfg.RemainingTime = budget.remaining
	}
	wrapUp := newPeerWrapUpCoordinator(ctx, wrapUpCfg)
	defer wrapUp.Close()
	cfg := agent.RunConfig{
		Model:           opts.Model,
		CheckpointModel: surveyEndpoint,
		WrapUpSignal:    wrapUp.Signal(0),
		OnStart:         func(cp *agent.TurnCheckpoint) { wrapUp.start(0, cp) },
		Effort:          effort,
		SessionID:       opts.sessionID,
		System:          common.System,
		Tools:           toolset,
		MaxTurns:        turns.Max,
		ContextWindow:   opts.ContextWindow,
		MaxInputTokens:  surveyMaxInputTokens,
		ToolOutputCap:   reviewToolOutputCap,
		TurnOutputCap:   reviewTurnOutputCap,
		IdleTimeout:     opts.IdleTimeout,
		TurnTimeout:     opts.TurnTimeout,
		CanFailover:     opts.canFailover,
		Logger:          logger,
		Observer:        agentObserverInterface(obs),
		OnLiveEvent:     wrapUp.observe(0, wrapLiveEventWithBudget(liveWorker.OnAgentEvent, opts.budgetTracker)),
		// A slow tool may cross the time threshold after the model turn ended.
		OnToolResults: func([]llm.Message, []*llm.ToolUse, []llm.Part) { wrapUp.NotifyBudget() },
	}
	taskText := opts.surveyTaskText
	if taskText == "" {
		taskText = surveyTaskForOpts(common, opts, opts.checklists)
	}
	activeStart := time.Now()
	res, err = cp.runAgent(ctx, "survey", opts.Client, cfg, surveyInitialParts(common, taskText), nil)
	obs.RecordTiming(activeStart, time.Now())
	report.Stats = res.Stats
	addUsage("survey", res.Usage)
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.fail(err)
	}
	return res, report, err
}

func runPlanner(ctx context.Context, opts Options, common CommonPrompts, survey agent.Result, reviewed []*diff.File, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage)) (directions []Direction, assessment *finding.Assessment, report AgentReport, usage llm.Usage, activeDur time.Duration, err error) {
	report = AgentReport{Name: "planner", Kind: "planner"}
	model := optsMetricsModel(opts)
	effort := opts.stageEffort(opts.Effort, stagePlanner)
	scaleBudget := opts.effectiveScaleBudget()
	obs := opts.metrics.AgentObserver(AgentMeta{
		Name:   "planner",
		Kind:   "planner",
		Model:  model,
		Effort: effort,
	})
	logger, err := artifacts.Logger("planner")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, llm.Usage{}, 0, err
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, "planner", "planner", "", opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(err) }()
	queueStart := time.Now()
	var release func()
	_, release, err = acquireWorkerSlot(ctx, opts.Pool, slotRequest{lane: opts.lane, priority: priorityCritical, home: opts.checkpointEndpoint()})
	obs.RecordQueueWait(time.Since(queueStart))
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.fail(err)
		return nil, nil, report, llm.Usage{}, 0, err
	}
	defer release()
	obs.SetModel(model, effort, false)
	plannerEndpoint := opts.checkpointEndpoint()
	liveWorker.SlotAcquired(plannerEndpoint, false)
	validate := plannerValidator(opts.Experiments.ReasoningFirst, scaleBudget, reviewed, logger, obs)
	var invalidOutput, missingBasis bool
	onPlannerEvent := func(ev agent.LiveEvent) {
		// A later provider error must not inherit an earlier format failure.
		if ev.Kind == agent.LiveEventTurnStart {
			invalidOutput = false
		}
		// Only the completed request tells us whether the shared prefix was
		// warm. The review total still includes all failed, billable attempts.
		if ev.Kind == agent.LiveEventTurnDone && ev.Usage != nil {
			usage = *ev.Usage
		}
		liveWorker.OnAgentEvent(ev)
	}
	cfg := agent.RunConfig{
		Model:           opts.Model,
		CheckpointModel: plannerEndpoint,
		Effort:          effort,
		SessionID:       opts.sessionID,
		System:          common.System,
		Tools:           toolset,
		MaxTurns:        3,
		ContextWindow:   opts.ContextWindow,
		ToolOutputCap:   reviewToolOutputCap,
		TurnOutputCap:   reviewTurnOutputCap,
		IdleTimeout:     opts.IdleTimeout,
		TurnTimeout:     opts.TurnTimeout,
		CanFailover:     opts.canFailover,
		Logger:          logger,
		Observer:        agentObserverInterface(obs),
		OnLiveEvent:     wrapLiveEventWithBudget(onPlannerEvent, opts.budgetTracker),
		History:         survey.Messages,
		Finish: func(text string) (json.RawMessage, error) {
			raw, err := validate(text)
			invalidOutput = err != nil
			missingBasis = missingBasis || errors.Is(err, errDecisionBasis)
			return raw, err
		},
	}
	activeStart := time.Now()
	res, runErr := cp.runAgent(ctx, "planner", opts.Client, cfg, plannerInitial(opts, common, survey.Messages), nil)
	activeEnd := time.Now()
	activeDur = activeEnd.Sub(activeStart)
	obs.RecordTiming(activeStart, activeEnd)
	report.Stats = res.Stats
	addUsage("planner", res.Usage)
	if runErr != nil {
		err = timeoutError(ctx, runErr, opts.Timeout)
		if invalidOutput && missingBasis {
			// A general-review fallback would discard an unresolved decision.
			err = &IncompleteRetryableError{FailedAgents: []string{"planner"}, Cause: err}
		} else if invalidOutput {
			err = fmt.Errorf("%w: %w", errInvalidPlan, err)
		}
		report.fail(err)
		return nil, nil, report, res.Usage, activeDur, err
	}
	directions, assessment, err = decodeDirectionsPlan(res.Raw)
	if err == nil {
		directions, err = checkedDirections(scaleBudget, directions, reviewed)
	}
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, res.Usage, activeDur, err
	}
	return directions, assessment, report, usage, activeDur, nil
}

func runDirectionReviewersWithCheckpoint(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	directions []Direction,
	historyFor func(Endpoint) []llm.Message,
	toolset []agent.Tool,
	artifacts *Artifacts,
	cp *checkpointCoordinator,
	persistCheckpoints bool,
	gate *launchGate,
	addUsage func(string, llm.Usage),
	progress func(string),
	afterFirstGate func(),
) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(directions))
	failures := make([]Failure, len(directions))
	errs := make([]error, len(directions))
	reports := make([]AgentReport, len(directions))
	opts.Pool = effectivePool(opts)

	// Restore completed directions up front so peer wrap-up only tracks live workers.
	liveIdxByDir := make([]int, len(directions))
	liveCount := 0
	for i, direction := range directions {
		k := i + 1
		directionLabel := fmt.Sprintf("%d. %s", k, direction.Name)
		name := fmt.Sprintf("reviewer-d%d", k)
		cpKey := fmt.Sprintf("d:%d", k)
		outcomes[i].agentName = name
		outcomes[i].group = k
		outcomes[i].direction = directionLabel
		if persistCheckpoints {
			if saved, ok := cp.reviewerState(cpKey); ok && !isTruncatedStop(saved.Report.Stats) {
				outcomes[i].candidates = saved.Candidates
				outcomes[i].stats = saved.Report.Stats
				outcomes[i].reused = true
				opts.Live.finishDirection(opts.AttemptID, &outcomes[i])
				reports[i] = saved.Report
				liveIdxByDir[i] = -1
				continue
			}
		}
		liveIdxByDir[i] = liveCount
		liveCount++
	}

	scaleBudget := opts.effectiveScaleBudget()
	turns := opts.ReviewerTurns.Resolved()
	wrapUpCfg := peerWrapUpConfig{
		Total:                 liveCount,
		DirectionOutputBudget: scaleBudget.DirectionOutputBudget(),
	}
	if opts.budgetTracker != nil && scaleBudget.SoftOutputTokenLimit > 0 {
		wrapUpCfg.SoftOutputTokenBudget = scaleBudget.SoftOutputTokenLimit
		wrapUpCfg.OutputTokens = opts.budgetTracker.OutputTokens
	}
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && opts.Timeout > 0 {
		wrapUpCfg.RemainingTime = budget.remaining
	}
	wrapUp := newPeerWrapUpCoordinator(ctx, wrapUpCfg)
	if wrapUp != nil && opts.budgetTracker != nil {
		opts.budgetTracker.OnUpdate(wrapUp.NotifyBudget)
	}
	defer wrapUp.Close()

	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := len(directions) - liveCount
	finished := func(outcome *reviewerOutcome) {
		opts.Live.finishDirection(opts.AttemptID, outcome)
		if !outcome.complete() {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		done++
		progress(fmt.Sprintf("directions %d/%d", done, len(directions)))
	}
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	var reviewed []*diff.File
	if opts.Input != nil && opts.Input.Diff != nil {
		reviewed = opts.Input.Diff.Reviewed()
	}
	progress(fmt.Sprintf("directions %d/%d", done, len(directions)))
	// Bound concurrent large uncached initial reviewer prefills on the home
	// endpoint per review while keeping small reviews (<=2 live directions) and
	// small uncached deltas (such as warm verbatim L0+L1+L2+Survey prefixes)
	// zero-overhead. Prompt delta is estimated against the home endpoint history
	// because spilled overflow workers release the home prefill permit once
	// assigned to an overflow endpoint.
	var prefill *prefillGate
	var prefillBaseTokens int
	var prefillHomeHistory []llm.Message
	if liveCount > defaultMaxConcurrentLargePrefills {
		prefill = newPrefillGate(defaultMaxConcurrentLargePrefills)
		if historyFor != nil {
			prefillHomeHistory = historyFor(opts.homeEndpoint())
		}
		prefillBaseTokens = estimateUncachedPrefillBase(common.System, toolDefsForEstimate(toolset), prefillHomeHistory, opts.homePrefixWarm, opts.homeVerbatim)
	}
	firstLiveDir := -1
	var firstGateLease launchGateLease
	var firstGateErr error
	var firstGateWait time.Duration
	for i := range directions {
		if liveIdxByDir[i] >= 0 {
			firstLiveDir = i
			gateStart := time.Now()
			firstGateLease, firstGateErr = gate.AcquireDeferred(ctx)
			firstGateWait = time.Since(gateStart)
			break
		}
	}
	if firstLiveDir < 0 && afterFirstGate != nil {
		afterFirstGate()
	}
	for i := range directions {
		liveIdx := liveIdxByDir[i]
		if liveIdx < 0 {
			continue
		}
		i := i
		preLease := noopLease()
		hasPreGate := false
		var preErr error
		var preWait time.Duration
		if i == firstLiveDir {
			hasPreGate = true
			preLease = firstGateLease
			preErr = firstGateErr
			preWait = firstGateWait
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer finished(&outcomes[i])
			k := i + 1
			directionLabel := outcomes[i].direction
			name := outcomes[i].agentName
			cpKey := fmt.Sprintf("d:%d", k)
			obs := opts.metrics.AgentObserver(AgentMeta{
				Name:        name,
				Kind:        "reviewer",
				DirectionID: cpKey,
			})
			reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: k, Direction: directionLabel}
			fail := func(err error) {
				err = timeoutError(ctx, err, opts.Timeout)
				reports[i].fail(err)
				failures[i] = Failure{Agent: name, Group: k, Direction: directionLabel, Error: reports[i].Error}
				errs[i] = err
				outcomes[i].err = err
			}
			// Acquire launchGate BEFORE WorkerPool slot so waiting workers never hog pool slots.
			var gateLease launchGateLease
			var gateErr error
			if hasPreGate {
				gateLease, gateErr = preLease, preErr
				obs.RecordQueueWait(preWait)
			} else {
				gateStart := time.Now()
				gateLease, gateErr = gate.AcquireDeferred(ctx)
				obs.RecordQueueWait(time.Since(gateStart))
			}
			if gateErr != nil {
				fail(fmt.Errorf("direction %d: %w", k, gateErr))
				return
			}
			defer gateLease.release()

			logger, err := artifacts.Logger(name)
			if err != nil {
				fail(err)
				return
			}
			liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, name, "reviewer", directionLabel, opts.checkpointEndpoint())
			defer func() { liveWorker.Finish(outcomes[i].liveError()) }()

			var workerCP *checkpointCoordinator
			if persistCheckpoints {
				workerCP = cp
			}
			searchCheckpointAfter := 0
			if opts.Experiments.SearchCheckpointRounds > 0 && len(reviewed) > 1 {
				searchCheckpointAfter = opts.Experiments.SearchCheckpointRounds
			}
			onDirLiveEvent := wrapUp.observe(liveIdx, wrapLiveEventWithBudget(liveWorker.OnAgentEvent, opts.budgetTracker))
			wrapUpEntered := false
			defer func() {
				if wrapUpEntered {
					wrapUp.MarkFinished(liveIdx)
				}
			}()
			var retryErr error
			streamBreakerRetry := false
			var retryProgress workerRetryProgress
			usePrefillGate := false
			if prefill != nil {
				estTokens := prefillBaseTokens
				if estTokens < defaultLargePrefillMinTokens {
					homeChecklists := snap.directionChecklistForHistory(directions[k-1], reviewed, prefillHomeHistory)
					taskText := directionTaskWithBudget(directions, k, opts.Language, homeChecklists, opts.Experiments.ReasoningFirst, turns)
					estTokens += agent.EstimateTextTokens(taskText) + 4
				}
				usePrefillGate = estTokens >= defaultLargePrefillMinTokens
			}

			for attempt := 0; ; attempt++ {
				if trippedErr := opts.passTracker.trippedError(opts.checkpointEndpoint()); trippedErr != nil {
					if retryErr != nil {
						fail(fmt.Errorf("direction %d: %w", k, retryErr))
					} else {
						fail(fmt.Errorf("direction %d: %w", k, trippedErr))
					}
					return
				}
				var timing workerTurnTiming
				var tripped bool
				slot, found, res, attemptErr, retrySpill, handled := func() (selected agentSlot, candidates []finding.Candidate, result agent.Result, attemptFailure error, spillAgain, done bool) {
					// Acquire prefillGate AFTER launchGate and BEFORE WorkerPool slot so
					// waiting large prefillers never hold WorkerPool capacity.
					releasePrefill := noopPrefillRelease
					if usePrefillGate {
						prefillStart := time.Now()
						var prefillErr error
						releasePrefill, prefillErr = prefill.Acquire(ctx, opts.passTracker.trippedCh(opts.checkpointEndpoint()))
						obs.RecordQueueWait(time.Since(prefillStart))
						if prefillErr != nil {
							fail(fmt.Errorf("direction %d: %w", k, prefillErr))
							return agentSlot{}, nil, agent.Result{}, nil, false, true
						}
						defer releasePrefill()
						if trippedErr := opts.passTracker.trippedError(opts.checkpointEndpoint()); trippedErr != nil {
							if retryErr != nil {
								fail(fmt.Errorf("direction %d: %w", k, retryErr))
							} else {
								fail(fmt.Errorf("direction %d: %w", k, trippedErr))
							}
							return agentSlot{}, nil, agent.Result{}, nil, false, true
						}
					}
					slotPrio := priorityFanout
					if attempt == 0 && gateLease.isLeader {
						slotPrio = priorityCritical
					}
					slotStart := time.Now()
					slot, err := acquireAgentSlot(ctx, opts, cp, name, slotPrio, true)
					obs.RecordQueueWait(time.Since(slotStart))
					if err != nil {
						fail(fmt.Errorf("direction %d: %w", k, err))
						return agentSlot{}, nil, agent.Result{}, nil, false, true
					}
					defer slot.release()
					// Publish the result before releasing capacity to a queued sibling.
					defer func() {
						if done || spillAgain {
							return
						}
						if attemptFailure == nil {
							opts.passTracker.recordSuccess(selected.Name)
						} else {
							tripped = opts.passTracker.recordFailure(selected.Name, name, attemptFailure)
						}
					}()
					if trippedErr := opts.passTracker.trippedError(slot.Name); trippedErr != nil {
						if slot.spilled && !opts.passTracker.isTripped(opts.checkpointEndpoint()) {
							// Only the spilled overflow endpoint tripped while queued;
							// re-acquire so this worker can run on the healthy home
							// endpoint instead of failing or blaming home.
							return agentSlot{}, nil, agent.Result{}, nil, true, false
						}
						if retryErr != nil {
							reports[i].Model = ""
							var epErr *EndpointError
							if errors.As(retryErr, &epErr) {
								reports[i].Model = epErr.Endpoint
							}
							fail(fmt.Errorf("direction %d: %w", k, retryErr))
							return agentSlot{}, nil, agent.Result{}, nil, false, true
						}
						reports[i].Model = ""
						slot.report(&reports[i])
						fail(fmt.Errorf("direction %d: %w", k, slot.wrap(trippedErr)))
						return agentSlot{}, nil, agent.Result{}, nil, false, true
					}
					if retryErr != nil && !workerRetryFits(ctx, 0) {
						fail(fmt.Errorf("direction %d: %w", k, retryErr))
						return agentSlot{}, nil, agent.Result{}, nil, false, true
					}
					wrapUpEntered = true
					slotName := slot.Name
					liveWorker.SlotAcquired(slot.Name, slot.spilled)
					if attempt == 0 {
						if slot.spilled {
							gateLease.handoff()
						} else if gateLease.isLeader {
							gateLease.arm()
						}
					}
					if slot.spilled {
						// Spilled workers do not prefill the home endpoint (mirroring
						// launchGate.handoff above) and are bounded by the overflow
						// endpoint's own WorkerPool limit.
						releasePrefill()
					}
					reports[i].Model = ""
					slot.report(&reports[i])
					effort := opts.stageEffort(slot.Effort, stageReviewer)
					if streamBreakerRetry && !agent.EffortScopedCache(slot.Client, slot.Model) {
						effort = capWorkerRetryEffort(effort)
					}
					obs.SetModel(slotMetricsModel(slot), effort, slot.spilled)

					var history []llm.Message
					if historyFor != nil {
						history = historyFor(slot.Endpoint)
					}
					var onFirstResponse func()
					switch {
					case attempt == 0 && usePrefillGate:
						onFirstResponse = func() {
							gateLease.release()
							releasePrefill()
						}
					case attempt == 0:
						onFirstResponse = gateLease.release
					case usePrefillGate:
						onFirstResponse = releasePrefill
					}
					cfg := agent.RunConfig{
						Model:                 slot.Model,
						CheckpointModel:       slot.Name,
						Effort:                effort,
						SessionID:             opts.sessionID,
						System:                common.System,
						Tools:                 toolset,
						Finish:                jsonFinish(findingsSchemaFor(opts.Experiments.ReasoningFirst), logger),
						MaxTurns:              agent.UnlimitedTurns,
						TurnReminder:          reviewerReminder(turns),
						ContextWindow:         slot.ContextWindow,
						ToolOutputCap:         reviewToolOutputCap,
						TurnOutputCap:         reviewTurnOutputCap,
						SearchCheckpointAfter: searchCheckpointAfter,
						WrapUpSignal:          wrapUp.Signal(liveIdx),
						OnStart: func(cp *agent.TurnCheckpoint) {
							retryProgress.seed(cp)
							wrapUp.start(liveIdx, cp)
						},
						IdleTimeout: slot.IdleTimeout,
						TurnTimeout: opts.TurnTimeout,
						CanFailover: opts.canFailover,
						Logger:      logger,
						Observer:    agentObserverInterface(obs),
						OnLiveEvent: timing.observe(func(ev agent.LiveEvent) {
							if ev.Kind == agent.LiveEventTurnDone {
								opts.passTracker.recordSuccess(slotName)
							}
							onDirLiveEvent(ev)
						}),
						OnToolResults: func([]llm.Message, []*llm.ToolUse, []llm.Part) {
							timing.markToolRound(&retryProgress)
							wrapUp.afterTools(liveIdx, timing.slowest)
						},
						History:         history,
						OnFirstResponse: onFirstResponse,
					}
					checklistsSection := snap.directionChecklistForHistory(directions[k-1], reviewed, history)
					initial := []llm.Part{{Kind: llm.PartText, Text: directionTaskWithBudget(directions, k, opts.Language, checklistsSection, opts.Experiments.ReasoningFirst, turns)}}
					if err := opts.fitRestoredWorker(&cfg, initial); err != nil {
						return slot, nil, agent.Result{}, err, false, false
					}
					activeStart := time.Now()
					res, err := workerCP.runAgent(ctx, name, slot.Client, cfg, initial, nil)
					activeEnd := time.Now()
					obs.AddTiming(activeStart, activeEnd)
					outcomes[i].duration += activeEnd.Sub(activeStart)
					reports[i].Stats = res.Stats
					outcomes[i].stats = res.Stats
					outcomes[i].usage.Add(res.Usage)
					addUsage(name, res.Usage)
					if err != nil {
						return slot, nil, res, err, false, false
					}
					found, err := finding.DecodeFindings(res.Raw)
					if err != nil {
						return slot, nil, res, fmt.Errorf("returned invalid findings JSON: %w", err), false, false
					}
					return slot, found, res, nil, false, false
				}()
				if handled {
					return
				}
				if retrySpill {
					attempt--
					continue
				}
				if attemptErr == nil {
					for j := range found {
						found[j].Group = k
					}
					reports[i].Findings = len(found)
					outcomes[i].candidates = found
					if !isTruncatedStop(res.Stats) {
						workerCP.recordReviewerDone(cpKey, name, found, reports[i])
					}
					return
				}

				delay, retry := shouldRetryWorkerInPass(ctx, opts, slot, attemptErr, res.Stats, attempt+1)
				stoppedByProgress := retryProgress.recordAttempt(attemptErr, timing.advanced)
				retryErr = slot.wrap(attemptErr)
				if tripped || !retry || stoppedByProgress || timing.stalled(attemptErr, slot.IdleTimeout) {
					if !tripped && !slot.spilled && isTransientEndpointFailure(attemptErr) {
						gateLease.handoff()
					}
					fail(fmt.Errorf("direction %d: %w", k, retryErr))
					return
				}
				if !slot.spilled && isTransientEndpointFailure(attemptErr) {
					gateLease.handoff()
				} else {
					gateLease.release()
				}
				wrapUp.pauseForRetry(liveIdx)
				if isStreamBreakerRetry(attemptErr) {
					streamBreakerRetry = true
				}
				if logger != nil {
					logger.Log("worker_retry", map[string]any{
						"attempt":           attempt + 1,
						"max_retries":       opts.WorkerRetries,
						"delay_ms":          delay.Milliseconds(),
						"model":             slot.Name,
						"effort_stepped_dn": streamBreakerRetry && !agent.EffortScopedCache(slot.Client, slot.Model),
						"error":             llm.SanitizeErrorText(attemptErr.Error()),
					})
				}
				liveWorker.Retrying(attempt+1, opts.WorkerRetries, delay, attemptErr)
				if waitErr, aborted := waitWorkerRetryOrAbort(ctx, delay, opts.passTracker.trippedCh(slot.Name)); waitErr != nil || aborted {
					if waitErr != nil {
						fail(fmt.Errorf("direction %d: %w", k, waitErr))
					} else {
						fail(fmt.Errorf("direction %d: %w", k, retryErr))
					}
					return
				}
				liveWorker.Requeued(attempt+1, opts.WorkerRetries, opts.checkpointEndpoint())
			}
		}()
		if i == firstLiveDir && afterFirstGate != nil {
			afterFirstGate()
		}
	}
	wg.Wait()
	var compactFailures []Failure
	var compactReports []AgentReport
	failed := 0
	for i := range outcomes {
		if failures[i].Agent != "" {
			failed++
			compactFailures = append(compactFailures, failures[i])
		}
		compactReports = append(compactReports, reports[i])
	}
	if failed == len(directions) {
		return outcomes, compactFailures, compactReports, &everyReviewerFailedError{cause: errors.Join(errs...)}
	}
	return outcomes, compactFailures, compactReports, nil
}
