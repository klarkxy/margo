package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/structured"
	"github.com/klarkxy/margo/internal/tools"
)

type Options struct {
	Input         *source.ReviewInput
	Client        agent.Streamer
	Model         string
	Effort        string
	Language      string
	Plan          string
	Concurrency   int
	MaxGroups     int
	Pool          *WorkerPool
	ContextWindow int
	IdleTimeout   time.Duration
	Timeout       time.Duration
	Progress      func(stage string)
	Artifacts     *Artifacts
	DebugLogs     bool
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
	Stats     agent.Stats `json:"stats"`
	Findings  int         `json:"findings,omitempty"`
	Failed    bool        `json:"failed"`
	Error     string      `json:"error,omitempty"`
}

type Result struct {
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
	Rechecks             []finding.Recheck
	TimedOut             bool
}

type reviewerOutcome struct {
	group      int
	direction  string
	files      []string
	candidates []finding.Candidate
	usage      llm.Usage
	err        error
}

func Run(ctx context.Context, opts Options) (Result, error) {
	started := time.Now()
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var budget *timeBudget
	if opts.Timeout > 0 {
		budget = newTimeBudget(opts.Timeout, cancel)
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
	if opts.Plan != "survey" && opts.Plan != "groups" {
		return Result{}, fmt.Errorf("unknown plan %q", opts.Plan)
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 3
	}
	if opts.Pool == nil {
		opts.Pool = NewWorkerPool(opts.Concurrency)
	}
	ctx, closeLane := opts.Pool.EnsureLane(ctx)
	defer closeLane()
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
	common := BuildCommon(opts.Input, opts.Language)
	groups, droppedGroups := plan.Capped(opts.Input.Diff.Reviewed(), plan.DefaultGroupDiffBudget, fullDiffCap, opts.MaxGroups)
	toolset := tools.All(tools.Env{RepoDir: opts.Input.RepoDir, MainDir: opts.Input.MainDir, Base: opts.Input.Base, Worktree: opts.Input.Mode == source.ModeWorktree, SensitivePaths: opts.Input.SensitivePaths()})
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
	result := Result{LogDir: artifacts.Dir, Excluded: sink.ExcludedFiles(excludedSet)}
	recheckCh := make(chan recheckOutcome, 1)
	recheckStarted := false
	recheckCtx, cancelRecheck := context.WithCancel(ctx)
	defer cancelRecheck()
	startRecheck := func(history []llm.Message) {
		if len(opts.Input.Prior) == 0 || recheckStarted {
			return
		}
		recheckStarted = true
		go func() {
			recheckCh <- runRecheck(recheckCtx, opts, common, toolset, artifacts, addUsage, history)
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
		})
	}
	defer finalize()
	if len(groups) == 0 && len(opts.Input.Prior) == 0 {
		empty := []finding.Finding{}
		_ = artifacts.WriteDebugJSON("candidates.json", []finding.Candidate{})
		_ = artifacts.WriteDebugJSON("findings.json", empty)
		result.Findings = empty
		finalize()
		return result, nil
	}
	var reviewers []reviewerOutcome
	var reviewerFailures []Failure
	var reviewerAgents []AgentReport
	fastPath := shouldUseFastPath(opts, common)
	if fastPath && len(groups) > 1 {
		var items []plan.Item
		for _, g := range groups {
			items = append(items, g.Items...)
		}
		groups = []plan.Group{{Index: 1, Items: items}}
	}
	fallbackToGroups := opts.Plan != "survey" || !common.FullDiff || fastPath
	if len(groups) == 0 {
		progress("recheck")
		startRecheck(nil)
	} else if !fallbackToGroups {
		progress("survey")
		var surveyRes agent.Result
		var surveyReport AgentReport
		surveyRes, surveyReport, err = runSurvey(ctx, opts, common, toolset, artifacts, addUsage)
		result.Agents = append(result.Agents, surveyReport)
		if err != nil {
			result.Failures = append(result.Failures, Failure{Agent: "survey", Error: llm.SanitizeErrorText(err.Error())})
			if !budgetFired() {
				fallbackToGroups = true
			}
		} else {
			surveyRes.Messages = markLastPartCache(surveyRes.Messages)
			progress("plan")
			var directions []Direction
			var plannerReport AgentReport
			directions, plannerReport, err = runPlanner(ctx, opts, common, surveyRes, toolset, artifacts, addUsage, func() {
				startRecheck(surveyRes.Messages)
			})
			result.Agents = append(result.Agents, plannerReport)
			plannerFallback := false
			if err != nil {
				result.Failures = append(result.Failures, Failure{Agent: "planner", Error: llm.SanitizeErrorText(err.Error())})
				if !budgetFired() {
					plannerFallback = true
					// Survey succeeded: preserve Survey's tool transcript and cache
					// prefix by falling back to a single default direction instead of
					// discarding surveyRes.Messages and restarting from scratch.
					directions = []Direction{{
						Name:      "Full Change Review",
						Focus:     "Review all modified files, edge cases, and interactions introduced by this change.",
						Questions: []string{"Are there any correctness, concurrency, resource-lifecycle, or security bugs in the changed code?"},
					}}
				}
			}
			startRecheck(surveyRes.Messages)
			reviewers, reviewerFailures, reviewerAgents, err = runDirectionReviewers(ctx, opts, common, directions, surveyRes, toolset, artifacts, addUsage, progress)
			if err != nil && plannerFallback && !budgetFired() {
				// If the single default direction also failed, fall back to grouped
				// review so partial groups can still deliver findings and failed
				// files are recorded in Excluded.
				result.Failures = append(result.Failures, reviewerFailures...)
				result.Agents = append(result.Agents, reviewerAgents...)
				reviewers, reviewerFailures, reviewerAgents = nil, nil, nil
				err = nil
				fallbackToGroups = true
			}
		}
	}
	if fallbackToGroups && len(groups) > 0 && !budgetFired() {
		reviewers, reviewerFailures, reviewerAgents, err = runReviewers(ctx, opts, common, groups, toolset, artifacts, addUsage, progress, func() { startRecheck(nil) })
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
			if budgetFired() && errors.Is(outcome.err, context.Canceled) {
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
		if recheck.failure != nil {
			result.Failures = append(result.Failures, *recheck.failure)
		}
	}
	writeFailures := func() {
		if len(result.Failures) > 0 || artifacts.Debug {
			_ = artifacts.WriteJSON("failures.json", result.Failures)
		}
		_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
	}
	if budgetFired() && parent.Err() == nil {
		succeeded := 0
		for _, outcome := range reviewers {
			if outcome.err == nil {
				succeeded++
			}
		}
		if succeeded == 0 {
			writeFailures()
			return result, fmt.Errorf("%w: no reviewer finished within %s of active review time (timeout)", ErrReviewTimeout, opts.Timeout)
		}
		// Keep the partial result: findings of finished reviewers anchor below,
		// unfinished groups are already recorded in Excluded/IncompleteDirections.
		result.TimedOut = true
	} else if err != nil {
		writeFailures()
		return result, err
	} else if ctx.Err() != nil {
		writeFailures()
		return result, ctx.Err()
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
	var anchored []finding.Finding
	for _, c := range candidates {
		f := finding.CandidateToFinding(c)
		finding.Anchor(&f, anchorSet)
		anchored = append(anchored, f)
	}
	result.Findings = finding.FilterKnown(finding.Dedupe(anchored), opts.Input.Known)
	uniquifyFindingIDs(result.Findings)
	for i := range result.Findings {
		finding.Anchor(&result.Findings[i], anchorSet)
	}
	result.Candidates = candidates
	_ = artifacts.WriteDebugJSON("rechecks.json", result.Rechecks)
	_ = artifacts.WriteDebugJSON("findings.json", result.Findings)
	if len(result.Failures) > 0 || artifacts.Debug {
		_ = artifacts.WriteJSON("failures.json", result.Failures)
	}
	_ = artifacts.WriteDebugJSON("agents.json", result.Agents)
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
		limit = 3
	}
	return NewWorkerPool(limit)
}

func acquireWorkerSlot(ctx context.Context, pool *WorkerPool) (func(), error) {
	if pool == nil {
		return func() {}, nil
	}
	lane, err := pool.acquireLane(ctx)
	if err != nil {
		return nil, err
	}
	budget, _ := ctx.Value(budgetKey{}).(*timeBudget)
	if budget != nil {
		budget.start()
	}
	return func() {
		if budget != nil {
			budget.stop()
		}
		pool.releaseLane(lane)
	}, nil
}

func runRecheck(ctx context.Context, opts Options, common CommonPrompts, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage), history []llm.Message) recheckOutcome {
	report := AgentReport{Name: "recheck", Kind: "recheck"}
	out := recheckOutcome{report: report}
	prior := opts.Input.Prior
	finish := func(err error) {
		for _, item := range prior {
			f := item.Finding
			out.rechecks = append(out.rechecks, finding.Recheck{ID: f.ID, Status: finding.RecheckUnclear, Kind: f.Kind, Severity: f.Severity, Title: f.Title, Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine})
		}
		if err != nil {
			out.failure = &Failure{Agent: "recheck", Error: llm.SanitizeErrorText(err.Error())}
			report.Failed = true
			report.Stats.Failed = true
			report.Error = llm.SanitizeErrorText(err.Error())
		}
		out.report = report
	}
	logger, err := artifacts.Logger("recheck")
	if err != nil {
		finish(err)
		return out
	}
	release, err := acquireWorkerSlot(ctx, opts.Pool)
	if err != nil {
		finish(err)
		return out
	}
	defer release()
	toolset, fileReader := trackRecheckReads(toolset)
	cfg := agent.RunConfig{Model: opts.Model, Effort: opts.Effort, SessionID: reviewSessionID(common), System: common.System, Tools: toolset, Finish: jsonFinish(rechecksSchema(), logger), RetryFinish: validateRebuttals, MaxTurns: 60, ContextWindow: opts.ContextWindow, IdleTimeout: opts.IdleTimeout, Logger: logger, History: history}
	initial := initialParts(common, RecheckTask(prior, opts.Language))
	if history != nil {
		initial = []llm.Part{{Kind: llm.PartText, Text: RecheckTask(prior, opts.Language)}}
	}
	res, err := agent.Run(ctx, opts.Client, cfg, initial)
	report.Stats = res.Stats
	addUsage("recheck", res.Usage)
	if err != nil {
		finish(err)
		return out
	}
	byID := map[string]recheckResponse{}
	rechecks, err := decodeRechecks(res.Raw)
	if err != nil {
		finish(err)
		return out
	}
	for _, raw := range rechecks {
		byID[raw.ID] = raw
	}
	for _, item := range prior {
		f := item.Finding
		raw := byID[f.ID]
		recheck := finding.Recheck{ID: f.ID, Status: raw.Status, Note: raw.Note}
		switch recheck.Status {
		case finding.RecheckResolved, finding.RecheckOpen, finding.RecheckUnclear:
		case finding.RecheckRebutted:
			evidencePath := raw.Evidence.readPath(fileReader.reads)
			if !hasRebuttalReply(item.Replies) || strings.TrimSpace(raw.Note) == "" || evidencePath == "" {
				recheck.Status = finding.RecheckUnclear
				recheck.Note = ""
			} else {
				recheck.Note = strings.TrimSpace(raw.Note)
				cite := fmt.Sprintf("%s:%d", evidencePath, int(raw.Evidence.Line))
				if !containsRebuttalCitation(recheck.Note, cite) {
					recheck.Note += " (" + cite + ")"
				}
			}
		default:
			recheck.Status = finding.RecheckUnclear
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

// markLastPartCache returns a shallow copy of messages with Cache=true set on
// the final cacheable part so forked child sessions (Planner, Direction
// Reviewers, Recheck) share a dedicated Anthropic cache breakpoint at the end
// of the Survey transcript without exceeding the 4-breakpoint ceiling.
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

// The planner picks the number of directions. One direction is a valid plan;
// the upper bound is a safety valve against a runaway plan, not a target.
const (
	minDirections        = 1
	maxDirections        = 12
	fastPathMaxFiles     = 3
	fastPathMaxLines     = 120
	fastPathMaxDiffBytes = 12000
)

func shouldUseFastPath(opts Options, common CommonPrompts) bool {
	if opts.Plan != "survey" || !common.FullDiff || common.DiffBytes > fastPathMaxDiffBytes {
		return false
	}
	if opts.Input == nil || opts.Input.Diff == nil {
		return false
	}
	reviewed := opts.Input.Diff.Reviewed()
	if len(reviewed) == 0 || len(reviewed) > fastPathMaxFiles {
		return false
	}
	totalLines := 0
	for _, file := range reviewed {
		totalLines += file.Added + file.Deleted
		if totalLines > fastPathMaxLines {
			return false
		}
	}
	return true
}

func directionsFinish(logger agent.Logger) func(string) (json.RawMessage, error) {
	base := jsonFinish(directionsSchema(), logger)
	return func(text string) (json.RawMessage, error) {
		raw, err := base(text)
		if err != nil {
			return raw, err
		}
		if _, err := decodeDirections(raw); err != nil {
			return raw, err
		}
		return raw, nil
	}
}

func decodeDirections(raw json.RawMessage) ([]Direction, error) {
	var payload struct {
		Directions []Direction `json:"directions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if len(payload.Directions) < minDirections || len(payload.Directions) > maxDirections {
		return nil, fmt.Errorf("directions must have between %d and %d entries, got %d", minDirections, maxDirections, len(payload.Directions))
	}
	return payload.Directions, nil
}

func runSurvey(ctx context.Context, opts Options, common CommonPrompts, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage)) (agent.Result, AgentReport, error) {
	report := AgentReport{Name: "survey", Kind: "survey"}
	logger, err := artifacts.Logger("survey")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return agent.Result{}, report, err
	}
	release, err := acquireWorkerSlot(ctx, opts.Pool)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return agent.Result{}, report, err
	}
	defer release()
	contextWindow := opts.ContextWindow
	if contextWindow > 0 {
		contextWindow /= 2
	}
	cfg := agent.RunConfig{
		Model:         opts.Model,
		Effort:        opts.Effort,
		SessionID:     reviewSessionID(common),
		System:        common.System,
		Tools:         toolset,
		MaxTurns:      60,
		ContextWindow: contextWindow,
		IdleTimeout:   opts.IdleTimeout,
		Logger:        logger,
	}
	res, err := agent.Run(ctx, opts.Client, cfg, surveyInitialParts(common, SurveyTask(opts.Language)))
	report.Stats = res.Stats
	addUsage("survey", res.Usage)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
	}
	return res, report, err
}

func runPlanner(ctx context.Context, opts Options, common CommonPrompts, survey agent.Result, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage), onFirstResponse func()) ([]Direction, AgentReport, error) {
	report := AgentReport{Name: "planner", Kind: "planner"}
	logger, err := artifacts.Logger("planner")
	if err != nil {
		report.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, report, err
	}
	release, err := acquireWorkerSlot(ctx, opts.Pool)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, report, err
	}
	defer release()
	cfg := agent.RunConfig{
		Model:           opts.Model,
		Effort:          opts.Effort,
		SessionID:       reviewSessionID(common),
		System:          common.System,
		Tools:           toolset,
		ToolChoice:      "none",
		MaxTurns:        3,
		ContextWindow:   opts.ContextWindow,
		IdleTimeout:     opts.IdleTimeout,
		Logger:          logger,
		History:         survey.Messages,
		OnFirstResponse: onFirstResponse,
		Finish:          directionsFinish(logger),
	}
	res, err := agent.Run(ctx, opts.Client, cfg, []llm.Part{{Kind: llm.PartText, Text: PlanTask(opts.Input, opts.Language)}})
	report.Stats = res.Stats
	addUsage("planner", res.Usage)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, report, err
	}
	directions, err := decodeDirections(res.Raw)
	if err != nil {
		report.Failed = true
		report.Stats.Failed = true
		report.Error = llm.SanitizeErrorText(err.Error())
		return nil, report, err
	}
	return directions, report, nil
}

func runDirectionReviewers(ctx context.Context, opts Options, common CommonPrompts, directions []Direction, survey agent.Result, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage), progress func(string)) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(directions))
	failures := make([]Failure, len(directions))
	errs := make([]error, len(directions))
	reports := make([]AgentReport, len(directions))
	pool := effectivePool(opts)
	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := 0
	finished := func() {
		progressMu.Lock()
		defer progressMu.Unlock()
		done++
		progress(fmt.Sprintf("directions %d/%d", done, len(directions)))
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
			outcomes[i].group = k
			outcomes[i].direction = directionLabel
			reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: k, Direction: directionLabel}
			fail := func(err error) {
				reports[i].Failed = true
				reports[i].Stats.Failed = true
				reports[i].Error = llm.SanitizeErrorText(err.Error())
				failures[i] = Failure{Agent: name, Group: k, Direction: directionLabel, Error: llm.SanitizeErrorText(err.Error())}
				errs[i] = err
				outcomes[i].err = err
			}
			logger, err := artifacts.Logger(name)
			if err != nil {
				fail(err)
				return
			}
			release, err := acquireWorkerSlot(ctx, pool)
			if err != nil {
				fail(fmt.Errorf("direction %d: %w", k, err))
				return
			}
			defer release()
			cfg := agent.RunConfig{
				Model:         opts.Model,
				Effort:        opts.Effort,
				SessionID:     reviewSessionID(common),
				System:        common.System,
				Tools:         toolset,
				Finish:        jsonFinish(findingsSchema(), logger),
				MaxTurns:      60,
				ContextWindow: opts.ContextWindow,
				IdleTimeout:   opts.IdleTimeout,
				Logger:        logger,
				History:       survey.Messages,
			}
			initial := []llm.Part{{Kind: llm.PartText, Text: DirectionTask(directions, k, opts.Language)}}
			res, err := agent.Run(ctx, opts.Client, cfg, initial)
			reports[i].Stats = res.Stats
			outcomes[i].usage = res.Usage
			addUsage(name, res.Usage)
			if err != nil {
				fail(fmt.Errorf("direction %d: %w", k, err))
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
		return outcomes, compactFailures, compactReports, fmt.Errorf("every reviewer failed: %w", errors.Join(errs...))
	}
	return outcomes, compactFailures, compactReports, nil
}

func runReviewers(ctx context.Context, opts Options, common CommonPrompts, groups []plan.Group, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage), progress func(string), afterWarm func()) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(groups))
	failures := make([]Failure, len(groups))
	errs := make([]error, len(groups))
	reports := make([]AgentReport, len(groups))
	pool := effectivePool(opts)
	var wg sync.WaitGroup
	var progressMu sync.Mutex
	done := 0
	finished := func() {
		progressMu.Lock()
		defer progressMu.Unlock()
		done++
		progress(fmt.Sprintf("groups %d/%d", done, len(groups)))
	}
	progress(fmt.Sprintf("groups %d/%d", 0, len(groups)))
	runOne := func(i int, firstResponse func()) {
		defer wg.Done()
		defer finished()
		group := groups[i]
		name := fmt.Sprintf("reviewer-g%d", group.Index)
		files := group.Paths()
		outcomes[i].group = group.Index
		outcomes[i].files = files
		reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: group.Index, Files: files}
		fail := func(err error) {
			reports[i].Failed = true
			reports[i].Stats.Failed = true
			reports[i].Error = llm.SanitizeErrorText(err.Error())
			failures[i] = Failure{Agent: name, Group: group.Index, Files: files, Error: llm.SanitizeErrorText(err.Error())}
			errs[i] = err
			outcomes[i].err = err
		}
		logger, err := artifacts.Logger(name)
		if err != nil {
			fail(err)
			return
		}
		release, err := acquireWorkerSlot(ctx, pool)
		if err != nil {
			fail(fmt.Errorf("reviewer group %d: %w", group.Index, err))
			return
		}
		defer release()
		task := ReviewTask(group, len(groups), common.FullDiff, opts.Language)
		cfg := agent.RunConfig{
			Model:           opts.Model,
			Effort:          opts.Effort,
			SessionID:       reviewSessionID(common),
			System:          common.System,
			Tools:           toolset,
			Finish:          jsonFinish(findingsSchema(), logger),
			MaxTurns:        60,
			ContextWindow:   opts.ContextWindow,
			IdleTimeout:     opts.IdleTimeout,
			Logger:          logger,
			OnFirstResponse: firstResponse,
		}
		res, err := agent.Run(ctx, opts.Client, cfg, initialParts(common, task))
		reports[i].Stats = res.Stats
		outcomes[i].usage = res.Usage
		addUsage(name, res.Usage)
		if err != nil {
			fail(fmt.Errorf("reviewer group %d: %w", group.Index, err))
			return
		}
		found, err := finding.DecodeFindings(res.Raw)
		if err != nil {
			fail(fmt.Errorf("reviewer group %d submitted invalid findings JSON: %w", group.Index, err))
			return
		}
		for j := range found {
			found[j].Group = group.Index
		}
		reports[i].Findings = len(found)
		outcomes[i].candidates = found
	}
	var warmOnce sync.Once
	warmDone := make(chan struct{})
	wg.Add(1)
	go func() {
		runOne(0, func() { warmOnce.Do(func() { close(warmDone) }) })
		warmOnce.Do(func() { close(warmDone) })
	}()
	<-warmDone
	if afterWarm != nil {
		afterWarm()
	}
	for i := 1; i < len(groups); i++ {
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
		return outcomes, compactFailures, compactReports, fmt.Errorf("every reviewer failed: %w", errors.Join(errs...))
	}
	return outcomes, compactFailures, compactReports, nil
}

func reviewSessionID(common CommonPrompts) string {
	return llm.PromptCacheKey(common.System, common.Repository)
}
