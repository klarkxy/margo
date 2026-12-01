package review

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

type Options struct {
	Input         *source.ReviewInput
	Client        agent.Streamer
	Model         string
	Effort        string
	Language      string
	VerifyMode    string
	Concurrency   int
	ContextWindow int
	Artifacts     *Artifacts
}

type Failure struct {
	Agent string   `json:"agent"`
	Group int      `json:"group"`
	Files []string `json:"files"`
	Error string   `json:"error"`
}

type AgentReport struct {
	Name     string      `json:"name"`
	Kind     string      `json:"kind"`
	Group    int         `json:"group"`
	Files    []string    `json:"files"`
	Stats    agent.Stats `json:"stats"`
	Findings int         `json:"findings,omitempty"`
	Verdicts int         `json:"verdicts,omitempty"`
	Failed   bool        `json:"failed"`
	Error    string      `json:"error,omitempty"`
}

type Result struct {
	Findings     []finding.Finding
	Candidates   []finding.Candidate
	Verdicts     []finding.Verdict
	Unverified   []finding.Candidate
	Failures     []Failure
	Agents       []AgentReport
	Excluded     []sink.ExcludedFile
	Usage        llm.Usage
	UsageByAgent map[string]llm.Usage
	LogDir       string
	Duration     time.Duration
}

type reviewerOutcome struct {
	group      int
	candidates []finding.Candidate
	transcript []llm.Message
	usage      llm.Usage
	err        error
}

type verdictOutcome struct {
	group    int
	verdicts []finding.Verdict
	usage    llm.Usage
	err      error
}

func Run(ctx context.Context, opts Options) (Result, error) {
	started := time.Now()
	if opts.Language == "" {
		opts.Language = "zh"
	}
	if opts.VerifyMode == "" {
		opts.VerifyMode = "independent"
	}
	if opts.VerifyMode != "independent" && opts.VerifyMode != "fork" {
		return Result{}, fmt.Errorf("unknown verify mode %q", opts.VerifyMode)
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 3
	}
	artifacts := opts.Artifacts
	var err error
	if artifacts == nil {
		artifacts, err = NewArtifacts()
		if err != nil {
			return Result{}, err
		}
	}
	defer artifacts.Close()
	common := BuildCommon(opts.Input, opts.Language)
	groups := plan.Groups(opts.Input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	toolset := tools.All(tools.Env{RepoDir: opts.Input.RepoDir, MainDir: opts.Input.MainDir, Base: opts.Input.Base, Worktree: opts.Input.Mode == source.ModeWorktree})
	usageByAgent := map[string]llm.Usage{}
	var usageMu sync.Mutex
	addUsage := func(name string, usage llm.Usage) {
		usageMu.Lock()
		u := usageByAgent[name]
		u.Add(usage)
		usageByAgent[name] = u
		usageMu.Unlock()
	}
	result := Result{LogDir: artifacts.Dir, Excluded: sink.ExcludedFiles(opts.Input.Diff)}
	var finalizeOnce sync.Once
	finalize := func() {
		finalizeOnce.Do(func() {
			report := UsageReport{Agents: map[string]AgentUsage{}}
			usageMu.Lock()
			for name, usage := range usageByAgent {
				report.Agents[name] = AgentUsage{Usage: usage, CacheHitRate: usage.CacheHitRate()}
				report.Total.Add(usage)
			}
			usageMu.Unlock()
			report.CacheHitRate = report.Total.CacheHitRate()
			_ = artifacts.WriteJSON("usage.json", report)
			result.Usage = report.Total
			result.UsageByAgent = usageByAgent
			result.Duration = time.Since(started)
		})
	}
	defer finalize()
	if len(groups) == 0 {
		empty := []finding.Finding{}
		_ = artifacts.WriteJSON("candidates.json", []finding.Candidate{})
		_ = artifacts.WriteJSON("verdicts.json", []finding.Verdict{})
		_ = artifacts.WriteJSON("findings.json", empty)
		result.Findings = empty
		finalize()
		return result, nil
	}
	reviewers, reviewerFailures, reviewerAgents, err := runReviewers(ctx, opts, common, groups, toolset, artifacts, addUsage)
	result.Failures = append(result.Failures, reviewerFailures...)
	result.Agents = append(result.Agents, reviewerAgents...)
	for _, failure := range reviewerFailures {
		for _, path := range failure.Files {
			result.Excluded = append(result.Excluded, sink.ExcludedFile{Path: path, Reason: "agent failed"})
		}
	}
	if err != nil {
		_ = artifacts.WriteJSON("failures.json", result.Failures)
		_ = artifacts.WriteJSON("agents.json", result.Agents)
		return result, err
	}
	if ctx.Err() != nil {
		_ = artifacts.WriteJSON("failures.json", result.Failures)
		_ = artifacts.WriteJSON("agents.json", result.Agents)
		return result, ctx.Err()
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
	_ = artifacts.WriteJSON("candidates.json", candidates)
	verdicts, verifierFailures, verifierAgents := runVerification(ctx, opts, common, groups, reviewers, candidates, toolset, artifacts, addUsage)
	result.Failures = append(result.Failures, verifierFailures...)
	result.Agents = append(result.Agents, verifierAgents...)
	if ctx.Err() != nil {
		_ = artifacts.WriteJSON("verdicts.json", verdicts)
		_ = artifacts.WriteJSON("failures.json", result.Failures)
		_ = artifacts.WriteJSON("agents.json", result.Agents)
		return result, ctx.Err()
	}
	_ = artifacts.WriteJSON("verdicts.json", verdicts)
	byID := map[string]finding.Verdict{}
	for _, v := range verdicts {
		byID[v.ID] = v
	}
	var confirmed []finding.Finding
	for _, c := range candidates {
		v, ok := byID[c.ID]
		if !ok {
			v = finding.Verdict{ID: c.ID, Verdict: "unverified", Reason: "verifier did not submit an accepted verdict"}
			verdicts = append(verdicts, v)
			result.Unverified = append(result.Unverified, c)
			continue
		}
		if v.Verdict != "confirmed" {
			continue
		}
		if v.Severity != "" {
			c.Severity = v.Severity
		}
		f := finding.CandidateToFinding(c)
		finding.Anchor(&f, opts.Input.Diff)
		confirmed = append(confirmed, f)
	}
	result.Findings = finding.Dedupe(confirmed)
	for i := range result.Findings {
		finding.Anchor(&result.Findings[i], opts.Input.Diff)
	}
	result.Candidates = candidates
	result.Verdicts = verdicts
	_ = artifacts.WriteJSON("verdicts.json", verdicts)
	_ = artifacts.WriteJSON("findings.json", result.Findings)
	_ = artifacts.WriteJSON("failures.json", result.Failures)
	_ = artifacts.WriteJSON("agents.json", result.Agents)
	finalize()
	return result, nil
}

func initialParts(common CommonPrompts, task string) []llm.Part {
	return []llm.Part{
		{Kind: llm.PartText, Text: common.Repository, Cache: true},
		{Kind: llm.PartText, Text: common.Change, Cache: true},
		{Kind: llm.PartText, Text: task},
	}
}

func runReviewers(ctx context.Context, opts Options, common CommonPrompts, groups []plan.Group, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage)) ([]reviewerOutcome, []Failure, []AgentReport, error) {
	outcomes := make([]reviewerOutcome, len(groups))
	failures := make([]Failure, len(groups))
	reports := make([]AgentReport, len(groups))
	sem := make(chan struct{}, opts.Concurrency)
	var wg sync.WaitGroup
	runOne := func(i int, firstResponse func()) {
		defer wg.Done()
		sem <- struct{}{}
		defer func() { <-sem }()
		group := groups[i]
		name := fmt.Sprintf("reviewer-g%d", group.Index)
		files := group.Paths()
		outcomes[i].group = group.Index
		reports[i] = AgentReport{Name: name, Kind: "reviewer", Group: group.Index, Files: files}
		fail := func(err error) {
			reports[i].Failed = true
			reports[i].Stats.Failed = true
			reports[i].Error = err.Error()
			failures[i] = Failure{Agent: name, Group: group.Index, Files: files, Error: err.Error()}
		}
		logger, err := artifacts.Logger(name)
		if err != nil {
			fail(err)
			return
		}
		task := ReviewTask(group, len(groups), common.FullDiff, opts.Language)
		cfg := agent.RunConfig{
			Model:           opts.Model,
			Effort:          opts.Effort,
			System:          common.System,
			Tools:           toolset,
			Terminal:        "submit_findings",
			MaxTurns:        60,
			ContextWindow:   opts.ContextWindow,
			Timeout:         15 * time.Minute,
			IdleTimeout:     120 * time.Second,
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
		outcomes[i].transcript = res.Messages
	}
	var warmOnce sync.Once
	warmDone := make(chan struct{})
	wg.Add(1)
	go func() {
		runOne(0, func() { warmOnce.Do(func() { close(warmDone) }) })
		warmOnce.Do(func() { close(warmDone) })
	}()
	<-warmDone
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
		return outcomes, compactFailures, compactReports, fmt.Errorf("every reviewer failed")
	}
	return outcomes, compactFailures, compactReports, nil
}

func runVerification(ctx context.Context, opts Options, common CommonPrompts, groups []plan.Group, reviewers []reviewerOutcome, candidates []finding.Candidate, toolset []agent.Tool, artifacts *Artifacts, addUsage func(string, llm.Usage)) ([]finding.Verdict, []Failure, []AgentReport) {
	byGroup := map[int][]finding.Candidate{}
	for _, c := range candidates {
		byGroup[c.Group] = append(byGroup[c.Group], c)
	}
	type job struct {
		reviewer   reviewerOutcome
		candidates []finding.Candidate
	}
	var jobs []job
	for _, reviewer := range reviewers {
		groupCandidates := byGroup[reviewer.group]
		if len(groupCandidates) > 0 {
			jobs = append(jobs, job{reviewer: reviewer, candidates: append([]finding.Candidate(nil), groupCandidates...)})
		}
	}
	outcomes := make([]verdictOutcome, len(jobs))
	failures := make([]Failure, len(jobs))
	reports := make([]AgentReport, len(jobs))
	sem := make(chan struct{}, opts.Concurrency)
	var wg sync.WaitGroup
	for i, jb := range jobs {
		i, jb := i, jb
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			group := jb.reviewer.group
			files := groupFiles(groups, group)
			loggerName := fmt.Sprintf("verifier-g%d", group)
			kind := "verifier"
			if opts.VerifyMode == "fork" {
				loggerName = fmt.Sprintf("reviewer-g%d", group)
				kind = "fork-verifier"
			}
			reports[i] = AgentReport{Name: loggerName, Kind: kind, Group: group, Files: files}
			fail := func(err error) {
				reports[i].Failed = true
				reports[i].Stats.Failed = true
				reports[i].Error = err.Error()
				failures[i] = Failure{Agent: loggerName, Group: group, Files: files, Error: err.Error()}
			}
			var task string
			var err error
			var history []llm.Message
			if opts.VerifyMode == "fork" {
				task, err = ForkVerifyTask(jb.candidates, opts.Language)
				history = jb.reviewer.transcript
			} else {
				task, err = VerifyTask(jb.candidates, opts.Language)
			}
			if err != nil {
				fail(err)
				return
			}
			logger, err := artifacts.Logger(loggerName)
			if err != nil {
				fail(err)
				return
			}
			cfg := agent.RunConfig{
				Model:         opts.Model,
				Effort:        opts.Effort,
				System:        common.System,
				Tools:         toolset,
				Terminal:      "submit_verdicts",
				MaxTurns:      30,
				ContextWindow: opts.ContextWindow,
				Timeout:       15 * time.Minute,
				IdleTimeout:   120 * time.Second,
				Logger:        logger,
				History:       history,
			}
			initial := initialParts(common, task)
			if opts.VerifyMode == "fork" {
				initial = []llm.Part{{Kind: llm.PartText, Text: task}}
			}
			res, err := agent.Run(ctx, opts.Client, cfg, initial)
			reports[i].Stats = res.Stats
			outcomes[i].usage = res.Usage
			addUsage(loggerName, res.Usage)
			if err != nil {
				fail(fmt.Errorf("verifier group %d: %w", group, err))
				return
			}
			verdicts, err := finding.DecodeVerdicts(res.Raw)
			if err != nil {
				fail(fmt.Errorf("verifier group %d submitted invalid verdict JSON: %w", group, err))
				return
			}
			allowed := map[string]bool{}
			for _, c := range jb.candidates {
				allowed[c.ID] = true
			}
			var accepted []finding.Verdict
			for _, v := range verdicts {
				if !allowed[v.ID] {
					logger.Log("ignored_verdict", map[string]any{"id": v.ID, "reason": "candidate does not belong to this verifier group"})
					continue
				}
				accepted = append(accepted, v)
			}
			reports[i].Verdicts = len(accepted)
			outcomes[i].verdicts = accepted
			outcomes[i].group = group
		}()
	}
	wg.Wait()
	var all []finding.Verdict
	var compactFailures []Failure
	var compactReports []AgentReport
	for i := range outcomes {
		all = append(all, outcomes[i].verdicts...)
		if failures[i].Agent != "" {
			compactFailures = append(compactFailures, failures[i])
		}
		compactReports = append(compactReports, reports[i])
	}
	return all, compactFailures, compactReports
}

func groupFiles(groups []plan.Group, index int) []string {
	for _, group := range groups {
		if group.Index == index {
			return group.Paths()
		}
	}
	return nil
}
