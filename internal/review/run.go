package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/structured"
	"github.com/klarkxy/margo/internal/tools"
)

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
	Concurrency              int
	MaxGroups                int
	Pool                     *WorkerPool
	Priority                 bool
	Live                     *LiveTracker
	AttemptID                string
	PR                       string
	Overflow                 []Endpoint
	ContextWindow            int
	IdleTimeout              time.Duration
	Timeout                  time.Duration
	Progress                 func(stage string)
	Logf                     func(format string, args ...any)
	Artifacts                *Artifacts
	Checkpoints              *CheckpointStore
	Fresh                    bool
	FailoverIncomplete       bool
	RetryIncomplete          bool
	DebugLogs                bool
	DisableBuiltInChecklists bool
	ChecklistByteCap         int
	Experiments              Experiments

	lane           *poolLane
	sessionID      string
	checklists     *checklistSnapshot
	surveyTaskText string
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
	LogDir               string
	Duration             time.Duration
	IncompleteDirections []string
	Warnings             []string
	Rechecks             []finding.Recheck
	TimedOut             bool
	EvidenceCheck        *EvidenceVerificationReport
	FilterReport         *ConservativeFilterReport
	Manifest             *CoverageManifest
	Coverage             *store.CoverageSummary
}

func markTimeoutStop(report *AgentReport, err error) {
	if errors.Is(err, ErrReviewTimeout) && report.Stats.StopReason == agent.StopReasonNone {
		report.Stats.StopReason = agent.StopReasonDeadline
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
	err        error
	reused     bool
}

func runAgent(ctx context.Context, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part) (agent.Result, error) {
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && cfg.RemainingTime == nil {
		cfg.RemainingTime = budget.remaining
	}
	return agent.Run(ctx, client, cfg, initial)
}

func (opts Options) checkpointEndpoint() string {
	if strings.TrimSpace(opts.EndpointModel) != "" {
		return strings.TrimSpace(opts.EndpointModel)
	}
	return strings.TrimSpace(opts.Model)
}

func (opts Options) shouldRetryIncomplete(err error) bool {
	if err == nil {
		return false
	}
	if opts.FailoverIncomplete && llm.IsFailoverEligibleError(err) {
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
	result, err := runReview(ctx, opts)
	if err == nil && !opts.TargetOnly {
		applyMergeConflictOutcome(&result, opts.Input, opts.Language)
	}
	if err == nil && opts.Discussions.Incomplete() {
		note := "Some requirement discussions could not be read. Acceptance criteria may be incomplete."
		switch opts.Language {
		case "zh":
			note = "部分需求讨论读取失败，验收条件可能不完整。"
		case "ja":
			note = "要件の議論を一部取得できず、受け入れ条件が不完全な可能性があります。"
		}
		result.Assessment = finding.CloneAssessment(result.Assessment)
		if result.Assessment == nil {
			result.Assessment = &finding.Assessment{}
		}
		if result.Assessment.Verdict == "" || result.Assessment.Verdict == finding.AssessmentApproved {
			result.Assessment.Verdict = finding.AssessmentNeedsDecision
		}
		result.Assessment.Summary = appendSummaryNote(result.Assessment.Summary, note)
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
		defer budget.close()
		ctx = context.WithValue(ctx, budgetKey{}, budget)
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 120 * time.Second
	}
	if opts.Language == "" {
		opts.Language = "zh"
	}
	if opts.Plan == "" {
		opts.Plan = "survey"
	}
	if opts.Artifacts != nil && opts.Artifacts.Dir != "" {
		_ = os.Remove(filepath.Join(opts.Artifacts.Dir, "manifest.json"))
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
	if opts.Plan != "survey" && opts.Plan != "groups" {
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
		if opts.Progress == nil {
			return
		}
		opts.Progress(stage)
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
	if opts.TargetOnly && (opts.Input == nil || len(opts.Input.Prior) != 1 || strings.TrimSpace(opts.Input.Prior[0].Finding.ID) == "") {
		err := errors.New("target recheck requires exactly one identified prior finding")
		return earlyFailResult(artifacts, "recheck", store.FailureInput, err), err
	}
	if opts.TargetOnly {
		outputs := &agent.OutputStore{Dir: artifacts.Dir, Head: opts.Input.Head}
		defer outputs.Close()
		env := tools.Env{Outputs: outputs, OutputCap: agent.ProgramOutputCap, FS: opts.Input.FS, RepoDir: opts.Input.RepoDir, MainDir: opts.Input.MainDir, Base: opts.Input.Base, Worktree: opts.Input.Mode == source.ModeWorktree && !opts.Input.IsFrozen(), SensitivePaths: opts.Input.SensitivePaths()}.WithReadCache()
		progress("recheck")
		common := BuildCommon(&source.ReviewInput{Mode: opts.Input.Mode, Diff: &diff.Set{}}, opts.Language)
		common.Change = "Recheck only the supplied finding at the current head."
		result := Result{LogDir: artifacts.Dir, UsageByAgent: make(map[string]llm.Usage)}
		out := runRecheckWithCheckpoint(ctx, opts, common, tools.All(env), artifacts, nil, func(name string, usage llm.Usage) {
			result.Usage.Add(usage)
			result.UsageByAgent[name] = usage
		}, nil)
		result.Agents = []AgentReport{out.report}
		result.Warnings = append(append([]string(nil), opts.Input.ChecklistWarnings...), truncationWarnings(result.Agents)...)
		result.Rechecks = out.rechecks
		result.Duration = time.Since(started)
		result.TimedOut = budgetFired()
		if out.failure != nil {
			result.Failures = []Failure{*out.failure}
		}
		retErr := out.err
		snapErr := snapshotErr()
		if snapErr != nil {
			retErr = snapErr
		}
		mb := NewManifestBuilder("recheck")
		_ = mb.SealSelected()
		if retErr != nil {
			class := classifyFailure(retErr)
			if snapErr != nil && class == store.FailureUnknown {
				class = store.FailureInternal
			}
			_ = mb.SetRunFailure(class, retErr.Error())
		}
		if manifest, merr := mb.Finalize(result.Duration); merr == nil {
			summary := manifest.Summary()
			result.Manifest = &manifest
			result.Coverage = &summary
			_ = artifacts.WriteJSON("manifest.json", result.Manifest)
		}
		if len(result.Failures) > 0 || artifacts.Debug {
			_ = artifacts.WriteJSON("failures.json", result.Failures)
		}
		_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
		return result, retErr
	}
	common := BuildCommon(opts.Input, opts.Language)
	opts.checklists = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	groups, droppedGroups := reviewGroupsWithSnapshot(opts.Input.Diff.Reviewed(), common, opts.MaxGroups, opts.Language, opts.checklists)
	fastPath := shouldUseFastPath(opts, common)
	if fastPath && len(groups) > 1 {
		var items []plan.Item
		for _, g := range groups {
			items = append(items, g.Items...)
		}
		groups = []plan.Group{{Index: 1, Items: items}}
	}
	if opts.Plan == "survey" && common.FullDiff && !fastPath {
		opts.surveyTaskText = surveyTaskForOpts(common, opts, opts.checklists)
	}
	fingerprint := computeInputFingerprintWithSnapshot(common, opts, groups, fastPath, opts.checklists)
	// Parallel changes often have identical repository rules. Route the
	// whole review (including resumed turns) by its stable input identity.
	opts.sessionID = fingerprint[:32]
	cp := newCheckpointCoordinator(opts.Checkpoints, fingerprint, opts.checkpointEndpoint(), opts.Fresh)
	if cp != nil {
		cp.logf = opts.Logf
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
	}
	defer func() {
		if cp != nil && cp.store != nil {
			outputs.CloseKeeping(cp.retainedOutputs())
		} else {
			outputs.Close()
		}
	}()
	env := tools.Env{Discussions: opts.Discussions, Outputs: outputs, OutputCap: agent.ProgramOutputCap, FS: opts.Input.FS, RepoDir: opts.Input.RepoDir, MainDir: opts.Input.MainDir, Base: opts.Input.Base, Worktree: opts.Input.Mode == source.ModeWorktree && !opts.Input.IsFrozen(), SensitivePaths: opts.Input.SensitivePaths(), Diff: opts.Input.Diff}.WithReadCache()
	if common.FullDiff {
		env.VisibleHead = visibleDiffLines(opts.Input.Diff.Reviewed(), nil)
	}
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
	fallbackToGroups := opts.Plan != "survey" || !common.FullDiff || fastPath
	initialMode := "survey"
	if fallbackToGroups {
		initialMode = "groups"
	}
	manifestBuilder, seedErr := seedManifest(initialMode, opts.Input, excludedSet)
	if seedErr != nil {
		_ = manifestBuilder.SetRunFailure(store.FailureInternal, seedErr.Error())
	}
	var initialExcluded []sink.ExcludedFile
	for _, item := range initialExcludedFiles(opts.Input) {
		if manifestBuilder.HasSelected(item.Path) {
			continue
		}
		initialExcluded = append(initialExcluded, item)
	}
	result := Result{LogDir: artifacts.Dir, Excluded: initialExcluded}
	recheckCh := make(chan recheckOutcome, 1)
	recheckStarted := false
	recheckCtx, cancelRecheck := context.WithCancel(ctx)
	defer cancelRecheck()
	var deferredSurvey *agent.Result
	recheckCP := cp
	startRecheck := func(survey *agent.Result) {
		if opts.RefreshPrior != nil {
			deferredSurvey = survey
			return
		}
		if len(opts.Input.Prior) == 0 || recheckStarted {
			return
		}
		recheckStarted = true
		historyFor := func(Endpoint) []llm.Message { return nil }
		if survey != nil {
			s := *survey
			historyFor = func(ep Endpoint) []llm.Message { return surveyHistoryFor(opts, common, s, ep) }
		}
		go func() {
			// Rebuttals require a direct numbered read of the current head.
			recheckEnv := env
			recheckEnv.VisibleHead = nil
			recheckCh <- runRecheckWithCheckpoint(recheckCtx, opts, common, tools.All(recheckEnv), artifacts, recheckCP, addUsage, historyFor)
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
	if len(groups) == 0 && len(opts.Input.Prior) == 0 && opts.RefreshPrior == nil {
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
		cp.clear()
		finalize()
		return result, nil
	}
	var reviewers []reviewerOutcome
	var reviewerFailures []Failure
	var reviewerAgents []AgentReport
	if len(groups) == 0 {
		progress("recheck")
		startRecheck(nil)
	} else if !fallbackToGroups {
		var surveyRes agent.Result
		var surveyReport AgentReport
		var surveyRestored bool
		if surveyRes, surveyReport, surveyRestored = cp.surveyState(common, opts.surveyTaskText); surveyRestored {
			result.Agents = append(result.Agents, surveyReport)
		} else {
			progress("survey")
			surveyRes, surveyReport, err = runSurvey(ctx, opts, common, toolset, artifacts, cp, addUsage)
			result.Agents = append(result.Agents, surveyReport)
			if err == nil {
				surveyRes.Messages = markLastPartCache(surveyRes.Messages)
				cp.recordSurveyDone(surveyRes, surveyReport, opts.surveyTaskText)
			}
		}
		if err != nil {
			result.Failures = append(result.Failures, Failure{Agent: "survey", Error: llm.SanitizeErrorText(err.Error())})
			if missingModelEndpoint(err) || (!budgetFired() && opts.shouldRetryIncomplete(err)) {
				// Preserve survey turn checkpoint on disk so a backup model or backoff retry can resume cleanly.
			} else if !budgetFired() {
				err = nil
				fallbackToGroups = true
			}
		} else {
			var directions []Direction
			var plannerAssessment *finding.Assessment
			var plannerReport AgentReport
			plannerFallback := false
			if savedDirs, savedAssessment, savedReport, ok := cp.directionsState(); ok {
				directions = savedDirs
				plannerAssessment = savedAssessment
				plannerReport = savedReport
				result.Agents = append(result.Agents, plannerReport)
			} else {
				progress("plan")
				directions, plannerAssessment, plannerReport, err = runPlanner(ctx, opts, common, surveyRes, toolset, artifacts, cp, addUsage, func() {
					startRecheck(&surveyRes)
				})
				result.Agents = append(result.Agents, plannerReport)
				if err == nil {
					cp.recordDirectionsDone(directions, plannerAssessment, plannerReport)
				} else {
					result.Failures = append(result.Failures, Failure{Agent: "planner", Error: llm.SanitizeErrorText(err.Error())})
					if missingModelEndpoint(err) || (!budgetFired() && opts.shouldRetryIncomplete(err)) {
						// Return retryable planner error while preserving completed survey checkpoint.
					} else if !budgetFired() {
						err = nil
						plannerFallback = true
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
				startRecheck(&surveyRes)
				for i, direction := range directions {
					k := i + 1
					_ = manifestBuilder.RegisterDirection(fmt.Sprintf("d:%d", k), fmt.Sprintf("%d. %s", k, direction.Name))
				}
				_ = manifestBuilder.SealDirections()
				reviewers, reviewerFailures, reviewerAgents, err = runDirectionReviewersWithCheckpoint(ctx, opts, common, directions, surveyRes, toolset, artifacts, cp, !plannerFallback, addUsage, progress)
				if err != nil && plannerFallback && !missingModelEndpoint(err) && !budgetFired() && !opts.shouldRetryIncomplete(err) {
					result.Failures = append(result.Failures, reviewerFailures...)
					result.Agents = append(result.Agents, reviewerAgents...)
					reviewers, reviewerFailures, reviewerAgents = nil, nil, nil
					err = nil
					fallbackToGroups = true
					_ = manifestBuilder.ClearDirections()
					manifestBuilder.SetMode("groups")
				} else {
					applyDirectionOutcomes(manifestBuilder, reviewers, budgetFired() && parent.Err() == nil, opts.Timeout)
				}
			}
		}
	}
	if fallbackToGroups && len(groups) > 0 && !budgetFired() {
		manifestBuilder.SetMode("groups")
		includeAssessment := len(groups) == 1 && common.FullDiff && len(droppedGroups) == 0
		reviewers, reviewerFailures, reviewerAgents, err = runReviewers(ctx, opts, common, groups, includeAssessment, env, artifacts, cp, addUsage, progress, func() { startRecheck(nil) })
		applyGroupOutcomes(manifestBuilder, droppedGroups, reviewers, budgetFired() && parent.Err() == nil, opts.Timeout)
		if includeAssessment && len(reviewers) == 1 && reviewers[0].err == nil {
			result.Assessment = reviewers[0].assessment
		}
		dropped := map[string]bool{}
		for _, g := range droppedGroups {
			for _, path := range g.Paths() {
				if dropped[path] {
					continue
				}
				dropped[path] = true
				result.Excluded = append(result.Excluded, sink.ExcludedFile{Path: path, Reason: diff.ExclusionGroupLimit})
			}
		}
		for _, outcome := range reviewers {
			if outcome.err == nil {
				continue
			}
			reason := diff.ExclusionAgentFailed
			if budgetFired() && (errors.Is(outcome.err, context.Canceled) || errors.Is(outcome.err, ErrReviewTimeout)) {
				reason = diff.ExclusionTimedOut
			}
			for _, path := range outcome.files {
				result.Excluded = append(result.Excluded, sink.ExcludedFile{Path: path, Reason: reason})
			}
		}
	} else {
		for _, failure := range reviewerFailures {
			if failure.Direction != "" {
				result.IncompleteDirections = append(result.IncompleteDirections, failure.Direction)
			}
		}
	}
	result.Failures = append(result.Failures, reviewerFailures...)
	result.Agents = append(result.Agents, reviewerAgents...)
	if err != nil {
		cancelRecheck()
	}
	if opts.RefreshPrior != nil && err == nil && !budgetFired() {
		fresh, refreshErr := opts.RefreshPrior(ctx)
		if refreshErr != nil {
			err = refreshErr
		} else {
			// A saved recheck or resumed tool turn describes only the original evidence.
			if recheckTaskWithOptions(fresh, opts.Language, opts.Experiments.ReasoningFirst) != recheckTaskWithOptions(opts.Input.Prior, opts.Language, opts.Experiments.ReasoningFirst) {
				recheckCP = nil
			}
			input := *opts.Input
			input.Prior = fresh
			opts.Input = &input
			opts.RefreshPrior = nil
			startRecheck(deferredSurvey)
		}
	}
	var recheckErr error
	if recheckStarted {
		var recheck recheckOutcome
		select {
		case recheck = <-recheckCh:
		default:
			if len(groups) > 0 && err == nil {
				progress("recheck")
			}
			recheck = <-recheckCh
		}
		result.Rechecks = recheck.rechecks
		result.Agents = append(result.Agents, recheck.report)
		recheckErr = recheck.err
		if recheck.failure != nil {
			result.Failures = append(result.Failures, *recheck.failure)
		}
	} else if missingModelEndpoint(err) && len(opts.Input.Prior) > 0 {
		// Warmup can stop before afterWarm. Restore completed work without starting a new recheck.
		if saved, report, ok := cp.recheckState(); ok {
			result.Rechecks = saved
			result.Agents = append(result.Agents, report)
		}
	}
	result.Warnings = append(append([]string(nil), opts.Input.ChecklistWarnings...), truncationWarnings(result.Agents)...)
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
	if budgetFired() && parent.Err() == nil {
		timeoutReason := (&reviewTimeoutError{timeout: opts.Timeout}).Error()
		succeeded := 0
		for _, outcome := range reviewers {
			if outcome.err == nil {
				succeeded++
			}
		}
		if succeeded == 0 {
			_ = manifestBuilder.SetRunFailure(store.FailureTimeout, timeoutReason)
			writeFailures()
			return result, fmt.Errorf("%w: no reviewer finished within %s of active review time (timeout)", ErrReviewTimeout, opts.Timeout)
		}
		_ = manifestBuilder.OverridePendingFailureCause(store.FailureTimeout, timeoutReason)
		result.TimedOut = true
	} else if err != nil {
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
		_ = manifestBuilder.SetRunFailure(classifyFailure(cause), cause.Error())
		writeFailures()
		return result, ctx.Err()
	}

	if (opts.RetryIncomplete || opts.FailoverIncomplete) && !result.TimedOut {
		var failedAgents []string
		var retryCauses []error
		for _, outcome := range reviewers {
			if outcome.err != nil && opts.shouldRetryIncomplete(outcome.err) {
				failedAgents = append(failedAgents, outcome.agentName)
				retryCauses = append(retryCauses, outcome.err)
			}
		}
		if recheckErr != nil && opts.shouldRetryIncomplete(recheckErr) {
			failedAgents = append(failedAgents, "recheck")
			retryCauses = append(retryCauses, recheckErr)
		}
		if len(failedAgents) > 0 {
			writeFailures()
			return result, &IncompleteRetryableError{
				FailedAgents: failedAgents,
				Cause:        errors.Join(retryCauses...),
			}
		}
	}

	anchorSet := opts.Input.Diff
	if opts.Input.Anchor != nil {
		anchorSet = opts.Input.Anchor
	}
	var candidates []finding.Candidate
	nextID := 1
	for _, outcome := range reviewers {
		for _, c := range outcome.candidates {
			c.ID = fmt.Sprintf("c%d", nextID)
			nextID++
			c.Group = outcome.group
			candidates = append(candidates, c)
		}
	}
	_ = artifacts.WriteDebugJSON("candidates.json", candidates)
	readCtx, cancelRead := context.WithTimeout(parent, 10*time.Second)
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
	// ExistingCode cannot pollute a merged new finding, and surviving merged
	// findings are never dropped by widened line ranges after Dedupe.
	filtered := finding.FilterKnownWithDiff(anchored, opts.Input.Known, opts.Input.Anchor, opts.Input.Diff)
	result.Findings = finding.Dedupe(filtered)
	uniquifyFindingIDs(result.Findings)
	for i := range result.Findings {
		finding.Anchor(&result.Findings[i], anchorSet)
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
			filtered, filterRep, filterAgent, filterErr := runConservativeFilter(ctx, opts, common, toolset, result.Findings, result.EvidenceCheck, artifacts, addUsage)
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
	result.Candidates = candidates
	if result.Assessment == nil && len(groups) == 0 && sensitiveOnlyDiff(opts.Input.Diff) {
		result.Assessment = &finding.Assessment{
			Verdict: finding.AssessmentNeedsDecision,
			Summary: sensitiveOnlySummary(opts.Language),
		}
	}
	if result.Assessment != nil {
		_ = artifacts.WriteDebugJSON("assessment.json", result.Assessment)
	}
	_ = artifacts.WriteDebugJSON("rechecks.json", result.Rechecks)
	_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
	if len(result.Failures) > 0 || artifacts.Debug {
		_ = artifacts.WriteJSON("failures.json", result.Failures)
	}
	_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
	if len(result.Failures) == 0 && !result.TimedOut {
		cp.clear()
	}
	finalize()
	return result, nil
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

type recheckOutcome struct {
	rechecks []finding.Recheck
	failure  *Failure
	report   AgentReport
	err      error
}

type recheckResponse struct {
	ID       string           `json:"id"`
	Status   string           `json:"status"`
	Note     string           `json:"note"`
	Evidence rebuttalEvidence `json:"evidence"`
}

func decodeRechecks(raw json.RawMessage) ([]recheckResponse, error) {
	var payload struct {
		Rechecks []recheckResponse `json:"rechecks"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload.Rechecks, nil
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
	endpoint, err := pool.acquire(ctx, req)
	if err != nil {
		return "", nil, err
	}
	budget, _ := ctx.Value(budgetKey{}).(*timeBudget)
	if budget != nil {
		budget.start()
	}
	return endpoint, func() {
		if budget != nil {
			budget.stop()
		}
		pool.release(req.lane, endpoint)
	}, nil
}

func runRecheckWithCheckpoint(ctx context.Context, opts Options, common CommonPrompts, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage), historyFor func(Endpoint) []llm.Message) recheckOutcome {
	if savedRechecks, savedReport, ok := cp.recheckState(); ok {
		return recheckOutcome{rechecks: savedRechecks, report: savedReport}
	}
	report := AgentReport{Name: "recheck", Kind: "recheck"}
	out := recheckOutcome{report: report}
	prior := opts.Input.Prior
	finish := func(err error) {
		err = timeoutError(ctx, err, opts.Timeout)
		out.err = err
		for _, item := range prior {
			f := item.Finding
			out.rechecks = append(out.rechecks, finding.Recheck{ID: f.ID, Status: finding.RecheckUnclear, ExecutionFailed: err != nil, Kind: f.Kind, Severity: f.Severity, Title: f.Title, Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine})
		}
		if err != nil {
			text := llm.SanitizeErrorText(err.Error())
			out.failure = &Failure{Agent: "recheck", Error: text}
			report.Failed = true
			report.Stats.Failed = true
			markTimeoutStop(&report, err)
			report.Error = text
		}
		out.report = report
	}
	logger, err := artifacts.Logger("recheck")
	if err != nil {
		finish(err)
		return out
	}
	liveLabel := fmt.Sprintf("%d prior", len(prior))
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, "recheck", "recheck", liveLabel, opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(out.err) }()
	slot, err := acquireAgentSlot(ctx, opts, cp, "recheck", priorityFanout, true)
	if err != nil {
		finish(err)
		return out
	}
	defer slot.release()
	liveWorker.SlotAcquired(slot.Name, slot.spilled)
	slot.report(&report)
	var history []llm.Message
	if historyFor != nil {
		history = historyFor(slot.Endpoint)
	}
	toolset, fileReader := trackRecheckReads(toolset)
	resume, onCheckpoint := cp.agentHooks("recheck", len(history), slot.Name)
	fileReader.head = opts.Input.Head
	fileReader.seedFromResumedTurnCheckpoint(ctx, resume)
	cfg := agent.RunConfig{
		Model:                         slot.Model,
		CheckpointModel:               slot.Name,
		Effort:                        slot.Effort,
		SessionID:                     opts.sessionID,
		System:                        common.System,
		Tools:                         toolset,
		Finish:                        jsonFinish(rechecksSchemaFor(opts.Experiments.ReasoningFirst), logger),
		RetryFinish:                   validateRebuttals,
		OnReadPage:                    fileReader.recordPage,
		OnLiveEvent:                   liveWorker.OnAgentEvent,
		MaxTurns:                      60,
		ContextWindow:                 slot.ContextWindow,
		TryAcquireAsyncCompactionSlot: func() func() { return opts.Pool.TryAcquire(slot.Name) },
		IdleTimeout:                   slot.IdleTimeout,
		Logger:                        logger,
		History:                       history,
		Resume:                        resume,
		OnCheckpoint:                  onCheckpoint,
	}
	task := recheckTaskWithOptions(prior, opts.Language, opts.Experiments.ReasoningFirst)
	if opts.TargetOnly {
		task += "\nFor this single finding, resolved also requires evidence in the same format as rebutted. Read and cite the changed head line that fixes the problem (for a deletion, cite the surviving line immediately before or after it) and explain the fix in note. Return exactly one result."
	}
	initial := initialParts(common, task)
	if history != nil {
		initial = []llm.Part{{Kind: llm.PartText, Text: task}}
	}
	res, err := runAgent(ctx, slot.Client, cfg, initial)
	report.Stats = res.Stats
	addUsage("recheck", res.Usage)
	if err != nil {
		finish(slot.wrap(err))
		return out
	}
	byID := map[string]recheckResponse{}
	rechecks, err := decodeRechecks(res.Raw)
	if err != nil {
		finish(err)
		return out
	}
	if opts.TargetOnly && len(rechecks) != 1 {
		rechecks = nil
	}
	for _, raw := range rechecks {
		byID[raw.ID] = raw
	}
	for _, item := range prior {
		f := item.Finding
		raw := byID[f.ID]
		recheck := finding.Recheck{ID: f.ID, Status: raw.Status, Note: raw.Note}
		switch recheck.Status {
		case finding.RecheckOpen, finding.RecheckUnclear:
		case finding.RecheckResolved, finding.RecheckRebutted:
			resolved := raw.Status == finding.RecheckResolved
			if resolved && !opts.TargetOnly {
				break
			}
			evidencePath := raw.Evidence.readPath(fileReader.reads)
			cite := fmt.Sprintf("%s:%d", evidencePath, int(raw.Evidence.Line))
			explanation := strings.Trim(strings.ReplaceAll(raw.Note, cite, ""), " \t\r\n`()[]:.")
			var missing string
			switch {
			case !resolved && !hasRebuttalReply(item.Replies):
				missing = recheckReason(opts.Language, "I need a thread reply explaining the objection.", "需要一条说明异议的讨论串回复。", "異議の内容を説明するスレッド内の返信が必要です。")
			case evidencePath == "" && resolved:
				missing = recheckReason(opts.Language, "I need a verified file and line for the fix at the current head.", "需要核实当前版本中修复所在的文件和行号。", "現行版で修正箇所のファイルと行番号を確認する必要があります。")
			case evidencePath == "":
				missing = recheckReason(opts.Language, "I need a verified file and line supporting the rebuttal at the current head.", "需要核实当前版本中支持反证的文件和行号。", "現行版で反証を裏付けるファイルと行番号を確認する必要があります。")
			case explanation == "" && resolved:
				missing = recheckReason(opts.Language, "I need an explanation of how the change fixes the issue.", "需要说明这处改动如何修复问题。", "この変更で問題が解決する理由の説明が必要です。")
			case explanation == "":
				missing = recheckReason(opts.Language, "I need an explanation of why the code contradicts the original finding.", "需要说明这段代码为何能推翻原判断。", "このコードが元の指摘を覆す理由の説明が必要です。")
			case resolved:
				changed, err := targetLineChanged(ctx, opts, evidencePath, int(raw.Evidence.Line))
				if err != nil {
					finish(fmt.Errorf("target recheck incomplete: compare original published commit: %w", err))
					out.rechecks = nil
					return out
				}
				if !changed {
					missing = recheckReason(opts.Language, "I need a line changed since the original review or a surviving line next to a deletion.", "需要提供自原审查以来改动的代码行，或紧邻删除位置的保留行。", "元のレビュー以降に変更された行、または削除箇所の直前か直後に残った行が必要です。")
				}
			}
			if missing != "" {
				recheck.Status = finding.RecheckUnclear
				recheck.Note = missing
			} else {
				recheck.Note = strings.TrimSpace(raw.Note)
				if !containsRebuttalCitation(recheck.Note, cite) {
					recheck.Note += " (" + cite + ")"
				}
			}
		default:
			recheck.Status = finding.RecheckUnclear
			recheck.Note = ""
		}
		recheck.Kind = f.Kind
		recheck.Severity = f.Severity
		recheck.Title = f.Title
		recheck.Path = f.Path
		recheck.StartLine = f.StartLine
		recheck.EndLine = f.EndLine
		out.rechecks = append(out.rechecks, recheck)
	}
	out.report = report
	cp.recordRecheckDone(out.rechecks, report)
	return out
}

func containsRebuttalCitation(note, cite string) bool {
	for {
		before, after, ok := strings.Cut(note, cite)
		if !ok {
			return false
		}
		prev, _ := utf8.DecodeLastRuneInString(before)
		pathPrefix := unicode.IsLetter(prev) || unicode.IsNumber(prev) || unicode.IsMark(prev) || strings.ContainsRune("./\\_-", prev)
		if !pathPrefix && (len(after) == 0 || after[0] < '0' || after[0] > '9') {
			return true
		}
		note = after
	}
}

func initialParts(common CommonPrompts, task string) []llm.Part {
	return []llm.Part{
		{Kind: llm.PartText, Text: common.Repository, Cache: true},
		{Kind: llm.PartText, Text: common.Change, Cache: true},
		{Kind: llm.PartText, Text: task},
	}
}

// surveyInitialParts omits the L1 breakpoint so Survey and its forked child
// sessions stay within Anthropic's 4-breakpoint ceiling (L0 + L2 + Survey tail
// + rolling turn).
func surveyInitialParts(common CommonPrompts, task string) []llm.Part {
	return []llm.Part{
		{Kind: llm.PartText, Text: common.Repository},
		{Kind: llm.PartText, Text: common.Change, Cache: true},
		{Kind: llm.PartText, Text: task},
	}
}

func markLastPartCache(messages []llm.Message) []llm.Message {
	if len(messages) == 0 {
		return messages
	}
	out := make([]llm.Message, len(messages))
	copy(out, messages)
	for i := len(out) - 1; i >= 0; i-- {
		parts := out[i].Parts
		for j := len(parts) - 1; j >= 0; j-- {
			switch parts[j].Kind {
			case llm.PartText:
				if parts[j].Text == "" {
					continue
				}
			case llm.PartToolUse:
				if parts[j].ToolUse == nil {
					continue
				}
			case llm.PartToolResult:
				if parts[j].ToolResult == nil {
					continue
				}
			default:
				continue
			}
			cloned := make([]llm.Part, len(parts))
			copy(cloned, parts)
			cloned[j].Cache = true
			out[i].Parts = cloned
			return out
		}
	}
	return out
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

func validateRebuttals(raw json.RawMessage) error {
	rechecks, err := decodeRechecks(raw)
	if err != nil {
		return err
	}
	for _, item := range rechecks {
		if item.Status != finding.RecheckRebutted {
			continue
		}
		if strings.TrimSpace(item.Note) == "" || item.Evidence.normalizedPath() == "" || !item.Evidence.validLine() {
			return fmt.Errorf("rebutted recheck %q requires a non-empty note and evidence with a repository-relative path and a valid line number", item.ID)
		}
	}
	return nil
}

const (
	minDirections        = 1
	maxDirections        = 12
	fastPathMaxFiles     = 2
	fastPathMaxLines     = 30
	fastPathDocsMaxFiles = 3
	fastPathDocsMaxLines = 80
	fastPathMaxDiffBytes = 4000
	sensitivePathReason  = diff.ExclusionReason("sensitive path")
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

var fastPathHighRiskTokens = map[string]bool{
	"acl": true, "approval": true, "approvals": true, "auth": true, "authn": true, "authz": true,
	"cert": true, "certs": true, "checkpoint": true, "cipher": true, "consensus": true, "cookie": true,
	"cors": true, "cred": true, "credential": true, "credentials": true, "creds": true, "crypto": true,
	"csrf": true, "daemon": true, "engine": true, "escape": true, "firewall": true, "fsm": true,
	"guard": true, "isolate": true, "isolation": true, "jwt": true, "keychain": true, "keystore": true,
	"lease": true, "lifecycle": true, "lock": true, "machine": true, "migrate": true, "migration": true,
	"mutex": true, "oauth": true, "passwd": true, "password": true, "perm": true, "permission": true,
	"permissions": true, "perms": true, "policy": true, "pool": true, "privacy": true, "queue": true,
	"raft": true, "rbac": true, "recheck": true, "reconcile": true, "recovery": true, "redact": true,
	"repopath": true, "retry": true, "rollback": true, "sandbox": true, "sanitize": true, "scheduler": true,
	"secret": true, "secrets": true, "security": true, "session": true, "sign": true, "ssl": true,
	"state": true, "tls": true, "token": true, "tokens": true, "transaction": true, "trust": true,
	"tx": true, "verify": true, "worker": true, "workflow": true, "workflows": true,
}

var fastPathDocsConfigExts = map[string]bool{
	".adoc": true, ".cfg": true, ".conf": true, ".ini": true, ".json": true,
	".md": true, ".rst": true, ".toml": true, ".txt": true, ".yaml": true, ".yml": true,
}

var fastPathDocsConfigNames = map[string]bool{
	"changelog": true, "codeowners": true, ".editorconfig": true,
	".gitattributes": true, ".gitignore": true, "license": true, "readme": true,
}

func pathRiskTokens(p string) []string {
	normalized := strings.ReplaceAll(p, "\\", "/")
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			tokens = append(tokens, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for _, r := range normalized {
		if r == '/' || r == '_' || r == '-' || r == '.' || r == ' ' {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) && unicode.IsLower(cur[len(cur)-1]) {
			flush()
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

func isHighRiskFastPathFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	lower := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	if strings.HasPrefix(lower, ".github/") || strings.Contains(lower, "/.github/") {
		return true
	}
	for _, tok := range pathRiskTokens(p) {
		if fastPathHighRiskTokens[tok] {
			return true
		}
	}
	return false
}

func isDocsOrConfigFastPathFile(p string) bool {
	if isHighRiskFastPathFile(p) {
		return false
	}
	lower := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	base := pathpkg.Base(lower)
	if fastPathDocsConfigNames[base] {
		return true
	}
	return fastPathDocsConfigExts[pathpkg.Ext(base)]
}

func shouldUseFastPath(opts Options, common CommonPrompts) bool {
	if opts.Plan != "survey" || !common.FullDiff || common.DiffBytes > fastPathMaxDiffBytes {
		return false
	}
	if opts.Input == nil || opts.Input.Diff == nil {
		return false
	}
	if strings.TrimSpace(opts.Input.Since) != "" || len(opts.Input.Prior) > 0 || opts.RefreshPrior != nil {
		return false
	}
	reviewed := opts.Input.Diff.Reviewed()
	if len(reviewed) == 0 {
		return false
	}
	totalLines := 0
	allDocsOrConfig := true
	for _, file := range reviewed {
		if isHighRiskFastPathFile(file.Path) || isHighRiskFastPathFile(file.OldPath) {
			return false
		}
		if !isDocsOrConfigFastPathFile(file.Path) {
			allDocsOrConfig = false
		}
		totalLines += file.Added + file.Deleted
	}
	if allDocsOrConfig {
		return len(reviewed) <= fastPathDocsMaxFiles && totalLines <= fastPathDocsMaxLines
	}
	return len(reviewed) <= fastPathMaxFiles && totalLines <= fastPathMaxLines
}

func directionsFinish(logger agent.Logger) func(string) (json.RawMessage, error) {
	return directionsFinishFor(false, logger)
}

func directionsFinishFor(reasoningFirst bool, logger agent.Logger) func(string) (json.RawMessage, error) {
	base := jsonFinish(directionsSchemaFor(reasoningFirst), logger)
	return func(text string) (json.RawMessage, error) {
		raw, err := base(text)
		if err != nil {
			return raw, err
		}
		if _, _, err := decodeDirectionsPlan(raw); err != nil {
			return raw, err
		}
		return raw, nil
	}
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
	if len(payload.Directions) < minDirections || len(payload.Directions) > maxDirections {
		return nil, nil, fmt.Errorf("directions must have between %d and %d entries, got %d", minDirections, maxDirections, len(payload.Directions))
	}
	return payload.Directions, finding.NormalizeAssessment(payload.Assessment), nil
}

func runSurvey(ctx context.Context, opts Options, common CommonPrompts, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage)) (res agent.Result, report AgentReport, err error) {
	report = AgentReport{Name: "survey", Kind: "survey"}
	logger, err := artifacts.Logger("survey")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return agent.Result{}, report, err
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, "survey", "survey", "", opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(err) }()
	var release func()
	_, release, err = acquireWorkerSlot(ctx, opts.Pool, slotRequest{lane: opts.lane, priority: priorityCritical, home: opts.checkpointEndpoint()})
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = llm.SanitizeErrorText(err.Error())
		return agent.Result{}, report, err
	}
	defer release()
	liveWorker.SlotAcquired(opts.checkpointEndpoint(), false)
	// Survey caps its own ContextWindow at half the real window so forked
	// planner and direction reviewers inherit a compact prefix (<=45% of real
	// window). Pass the unhalved model window to the summarizer and calibrate
	// compaction to 75%/85% of the survey budget (37.5%/42.5% of real window)
	// so Survey avoids premature 30% triggers while still compacting before
	// the 90% (45% real) limit reminder.
	contextWindow := opts.ContextWindow
	if contextWindow > 0 {
		contextWindow /= 2
	}
	surveyEndpoint := opts.checkpointEndpoint()
	resume, onCheckpoint := cp.agentHooks("survey", 0, surveyEndpoint)
	cfg := agent.RunConfig{
		Model:                         opts.Model,
		CheckpointModel:               surveyEndpoint,
		Effort:                        opts.Effort,
		SessionID:                     opts.sessionID,
		System:                        common.System,
		Tools:                         toolset,
		MaxTurns:                      60,
		ContextWindow:                 contextWindow,
		CompactionModelWindow:         opts.ContextWindow,
		CompactionSoftRatio:           0.75,
		CompactionHardRatio:           0.85,
		TryAcquireAsyncCompactionSlot: func() func() { return opts.Pool.TryAcquire(surveyEndpoint) },
		IdleTimeout:                   opts.IdleTimeout,
		Logger:                        logger,
		OnLiveEvent:                   liveWorker.OnAgentEvent,
		Resume:                        resume,
		OnCheckpoint:                  onCheckpoint,
	}
	taskText := opts.surveyTaskText
	if taskText == "" {
		taskText = surveyTaskForOpts(common, opts, opts.checklists)
	}
	res, err = runAgent(ctx, opts.Client, cfg, surveyInitialParts(common, taskText))
	report.Stats = res.Stats
	addUsage("survey", res.Usage)
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = llm.SanitizeErrorText(err.Error())
	}
	return res, report, err
}

func runPlanner(ctx context.Context, opts Options, common CommonPrompts, survey agent.Result, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage), onFirstResponse func()) (directions []Direction, assessment *finding.Assessment, report AgentReport, err error) {
	report = AgentReport{Name: "planner", Kind: "planner"}
	logger, err := artifacts.Logger("planner")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, err
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, "planner", "planner", "", opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(err) }()
	var release func()
	_, release, err = acquireWorkerSlot(ctx, opts.Pool, slotRequest{lane: opts.lane, priority: priorityCritical, home: opts.checkpointEndpoint()})
	if err != nil {
		err = timeoutError(ctx, err, opts.Timeout)
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, err
	}
	defer release()
	plannerEndpoint := opts.checkpointEndpoint()
	liveWorker.SlotAcquired(plannerEndpoint, false)
	resume, onCheckpoint := cp.agentHooks("planner", len(survey.Messages), plannerEndpoint)
	cfg := agent.RunConfig{
		Model:                         opts.Model,
		CheckpointModel:               plannerEndpoint,
		Effort:                        opts.Effort,
		SessionID:                     opts.sessionID,
		System:                        common.System,
		Tools:                         toolset,
		MaxTurns:                      3,
		ContextWindow:                 opts.ContextWindow,
		TryAcquireAsyncCompactionSlot: func() func() { return opts.Pool.TryAcquire(plannerEndpoint) },
		IdleTimeout:                   opts.IdleTimeout,
		Logger:                        logger,
		OnLiveEvent:                   liveWorker.OnAgentEvent,
		History:                       survey.Messages,
		Resume:                        resume,
		OnCheckpoint:                  onCheckpoint,
		OnFirstResponse:               onFirstResponse,
		Finish:                        directionsFinishFor(opts.Experiments.ReasoningFirst, logger),
	}
	res, runErr := runAgent(ctx, opts.Client, cfg, []llm.Part{{Kind: llm.PartText, Text: planTaskWithOptions(opts.Input, common.changeHintsFor(opts.Input), opts.Language, opts.Experiments.ReasoningFirst)}})
	report.Stats = res.Stats
	addUsage("planner", res.Usage)
	if runErr != nil {
		err = timeoutError(ctx, runErr, opts.Timeout)
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, err
	}
	directions, assessment, err = decodeDirectionsPlan(res.Raw)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, nil, report, err
	}
	return directions, assessment, report, nil
}

func runDirectionReviewersWithCheckpoint(ctx context.Context, opts Options, common CommonPrompts, directions []Direction, survey agent.Result, toolset []agent.Tool, artifacts *Artifacts, cp *checkpointCoordinator, persistCheckpoints bool, addUsage func(string, llm.Usage), progress func(string)) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(directions))
	failures := make([]Failure, len(directions))
	errs := make([]error, len(directions))
	reports := make([]AgentReport, len(directions))
	opts.Pool = effectivePool(opts)
	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := 0
	finished := func() {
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
	progress(fmt.Sprintf("directions %d/%d", 0, len(directions)))
	for i, direction := range directions {
		i, direction := i, direction
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer finished()
			k := i + 1
			directionLabel := fmt.Sprintf("%d. %s", k, direction.Name)
			name := fmt.Sprintf("reviewer-d%d", k)
			cpKey := fmt.Sprintf("d:%d", k)
			outcomes[i].agentName = name
			outcomes[i].group = k
			outcomes[i].direction = directionLabel
			if persistCheckpoints {
				if saved, ok := cp.reviewerState(cpKey); ok {
					outcomes[i].candidates = saved.Candidates
					outcomes[i].stats = saved.Report.Stats
					outcomes[i].reused = true
					reports[i] = saved.Report
					return
				}
			}
			reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: k, Direction: directionLabel}
			fail := func(err error) {
				err = timeoutError(ctx, err, opts.Timeout)
				text := llm.SanitizeErrorText(err.Error())
				reports[i].Failed = true
				reports[i].Stats.Failed = true
				markTimeoutStop(&reports[i], err)
				reports[i].Error = text
				failures[i] = Failure{Agent: name, Group: k, Direction: directionLabel, Error: text}
				errs[i] = err
				outcomes[i].err = err
			}
			logger, err := artifacts.Logger(name)
			if err != nil {
				fail(err)
				return
			}
			liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, name, "reviewer", directionLabel, opts.checkpointEndpoint())
			defer func() { liveWorker.Finish(outcomes[i].err) }()
			slot, err := acquireAgentSlot(ctx, opts, cp, name, priorityFanout, true)
			if err != nil {
				fail(fmt.Errorf("direction %d: %w", k, err))
				return
			}
			defer slot.release()
			liveWorker.SlotAcquired(slot.Name, slot.spilled)
			slot.report(&reports[i])
			history := surveyHistoryFor(opts, common, survey, slot.Endpoint)
			var resume *agent.TurnCheckpoint
			var onCheckpoint func(agent.TurnCheckpoint)
			if persistCheckpoints {
				resume, onCheckpoint = cp.agentHooks(name, len(history), slot.Name)
			}
			searchCheckpointAfter := 0
			if opts.Experiments.SearchCheckpointRounds > 0 && opts.Input != nil && opts.Input.Diff != nil && len(opts.Input.Diff.Reviewed()) > 1 {
				searchCheckpointAfter = opts.Experiments.SearchCheckpointRounds
			}
			cfg := agent.RunConfig{
				Model:                         slot.Model,
				CheckpointModel:               slot.Name,
				Effort:                        slot.Effort,
				SessionID:                     opts.sessionID,
				System:                        common.System,
				Tools:                         toolset,
				Finish:                        jsonFinish(findingsSchemaFor(opts.Experiments.ReasoningFirst), logger),
				MaxTurns:                      60,
				ContextWindow:                 slot.ContextWindow,
				TryAcquireAsyncCompactionSlot: func() func() { return opts.Pool.TryAcquire(slot.Name) },
				SearchCheckpointAfter:         searchCheckpointAfter,
				IdleTimeout:                   slot.IdleTimeout,
				Logger:                        logger,
				OnLiveEvent:                   liveWorker.OnAgentEvent,
				History:                       history,
				Resume:                        resume,
				OnCheckpoint:                  onCheckpoint,
			}
			checklistsSection := snap.RenderDirectionSection(directions[k-1], reviewed)
			initial := []llm.Part{{Kind: llm.PartText, Text: directionTaskWithOptions(directions, k, opts.Language, checklistsSection, opts.Experiments.ReasoningFirst)}}
			res, err := runAgent(ctx, slot.Client, cfg, initial)
			reports[i].Stats = res.Stats
			outcomes[i].stats = res.Stats
			outcomes[i].usage = res.Usage
			addUsage(name, res.Usage)
			if err != nil {
				fail(fmt.Errorf("direction %d: %w", k, slot.wrap(err)))
				return
			}
			found, err := finding.DecodeFindings(res.Raw)
			if err != nil {
				fail(fmt.Errorf("direction %d returned invalid findings JSON: %w", k, err))
				return
			}
			for j := range found {
				found[j].Group = k
			}
			reports[i].Findings = len(found)
			outcomes[i].candidates = found
			if persistCheckpoints {
				cp.recordReviewerDone(cpKey, name, found, nil, reports[i])
			}
		}()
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

func runReviewers(ctx context.Context, opts Options, common CommonPrompts, groups []plan.Group, includeAssessment bool, env tools.Env, artifacts *Artifacts, cp *checkpointCoordinator, addUsage func(string, llm.Usage), progress func(string), afterWarm func()) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(groups))
	failures := make([]Failure, len(groups))
	errs := make([]error, len(groups))
	reports := make([]AgentReport, len(groups))
	opts.Pool = effectivePool(opts)
	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := 0
	finished := func() {
		progressMu.Lock()
		defer progressMu.Unlock()
		done++
		progress(fmt.Sprintf("groups %d/%d", done, len(groups)))
	}
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	progress(fmt.Sprintf("groups %d/%d", 0, len(groups)))
	restore := func(i int) bool {
		group := groups[i]
		outcomes[i].agentName = fmt.Sprintf("reviewer-g%d", group.Index)
		outcomes[i].group = group.Index
		outcomes[i].files = group.Paths()
		saved, ok := cp.reviewerState(fmt.Sprintf("g:%d", group.Index))
		if ok {
			outcomes[i].candidates = saved.Candidates
			outcomes[i].assessment = saved.Assessment
			outcomes[i].stats = saved.Report.Stats
			outcomes[i].reused = true
			reports[i] = saved.Report
		}
		return ok
	}
	runOne := func(i int, firstResponse func()) {
		defer wg.Done()
		defer finished()
		if restore(i) {
			return
		}
		group := groups[i]
		name := outcomes[i].agentName
		cpKey := fmt.Sprintf("g:%d", group.Index)
		files := outcomes[i].files
		reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: group.Index, Files: files}
		fail := func(err error) {
			err = timeoutError(ctx, err, opts.Timeout)
			text := llm.SanitizeErrorText(err.Error())
			reports[i].Failed = true
			reports[i].Stats.Failed = true
			markTimeoutStop(&reports[i], err)
			reports[i].Error = text
			failures[i] = Failure{Agent: name, Group: group.Index, Files: files, Error: text}
			errs[i] = err
			outcomes[i].err = err
		}
		logger, err := artifacts.Logger(name)
		if err != nil {
			fail(err)
			return
		}
		liveLabel := fmt.Sprintf("group %d (%d files)", group.Index, len(files))
		liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, name, "reviewer", liveLabel, opts.checkpointEndpoint())
		defer func() { liveWorker.Finish(outcomes[i].err) }()
		priority, spill := priorityFanout, true
		if pinned := cp.inProgressEndpoint(name); firstResponse != nil && (pinned == "" || pinned == opts.checkpointEndpoint()) {
			priority, spill = priorityCritical, false
		}
		slot, err := acquireAgentSlot(ctx, opts, cp, name, priority, spill)
		if err != nil {
			fail(fmt.Errorf("reviewer group %d: %w", group.Index, err))
			return
		}
		defer slot.release()
		liveWorker.SlotAcquired(slot.Name, slot.spilled)
		slot.report(&reports[i])
		groupEnv := env
		if !common.FullDiff {
			groupEnv.VisibleHead = visibleDiffLines(nil, group.Items)
		}
		toolset := tools.All(groupEnv)
		checklistsSection := snap.RenderReviewSection(group.Paths())
		task := reviewTaskWithOptions(group, len(groups), common.FullDiff, includeAssessment, opts.Language, checklistsSection, opts.Experiments.ReasoningFirst)
		schema := findingsSchemaFor(opts.Experiments.ReasoningFirst)
		if includeAssessment {
			schema = assessedFindingsSchemaFor(opts.Experiments.ReasoningFirst)
		}
		searchCheckpointAfter := 0
		if opts.Experiments.SearchCheckpointRounds > 0 && len(files) > 1 {
			searchCheckpointAfter = opts.Experiments.SearchCheckpointRounds
		}
		resume, onCheckpoint := cp.agentHooks(name, 0, slot.Name)
		cfg := agent.RunConfig{
			Model:                         slot.Model,
			CheckpointModel:               slot.Name,
			Effort:                        slot.Effort,
			SessionID:                     opts.sessionID,
			System:                        common.System,
			Tools:                         toolset,
			Finish:                        jsonFinish(schema, logger),
			MaxTurns:                      60,
			ContextWindow:                 slot.ContextWindow,
			TryAcquireAsyncCompactionSlot: func() func() { return opts.Pool.TryAcquire(slot.Name) },
			SearchCheckpointAfter:         searchCheckpointAfter,
			IdleTimeout:                   slot.IdleTimeout,
			Logger:                        logger,
			OnLiveEvent:                   liveWorker.OnAgentEvent,
			Resume:                        resume,
			OnCheckpoint:                  onCheckpoint,
			OnFirstResponse:               firstResponse,
		}
		res, err := runAgent(ctx, slot.Client, cfg, initialParts(common, task))
		reports[i].Stats = res.Stats
		outcomes[i].stats = res.Stats
		outcomes[i].usage = res.Usage
		addUsage(name, res.Usage)
		if err != nil {
			fail(fmt.Errorf("reviewer group %d: %w", group.Index, slot.wrap(err)))
			return
		}
		var (
			found      []finding.Candidate
			assessment *finding.Assessment
		)
		if includeAssessment {
			found, assessment, err = finding.DecodeFindingsReport(res.Raw)
		} else {
			found, err = finding.DecodeFindings(res.Raw)
		}
		if err != nil {
			fail(fmt.Errorf("reviewer group %d submitted invalid findings JSON: %w", group.Index, err))
			return
		}
		for j := range found {
			found[j].Group = group.Index
		}
		reports[i].Findings = len(found)
		outcomes[i].candidates = found
		outcomes[i].assessment = assessment
		cp.recordReviewerDone(cpKey, name, found, assessment, reports[i])
	}
	// A completed checkpoint doesn't warm the current endpoint. Wait for
	// the first live stream before launching the remaining groups.
	first := 0
	for first < len(groups) && restore(first) {
		finished()
		first++
	}
	if first < len(groups) {
		warm := make(chan error, 1)
		var once sync.Once
		wg.Add(1)
		go func() {
			runOne(first, func() { once.Do(func() { warm <- nil }) })
			once.Do(func() { warm <- errs[first] })
		}()
		if err := <-warm; missingModelEndpoint(err) {
			// A concurrent budget expiry can turn this error into a partial review.
			completed := reports[:first+1]
			for i := first + 1; i < len(groups); i++ {
				if restore(i) {
					completed = append(completed, reports[i])
					continue
				}
				outcomes[i].err = timeoutError(ctx, context.Canceled, opts.Timeout)
			}
			return outcomes, failures[first : first+1], completed, fmt.Errorf("review endpoint unavailable: %w", err)
		}
	}
	if afterWarm != nil {
		afterWarm()
	}
	for i := first + 1; i < len(groups); i++ {
		wg.Add(1)
		go runOne(i, nil)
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
	if failed == len(groups) {
		return outcomes, compactFailures, compactReports, &everyReviewerFailedError{cause: errors.Join(errs...)}
	}
	return outcomes, compactFailures, compactReports, nil
}
