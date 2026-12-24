package review

import (
	"context"
	"fmt"
	pathpkg "path"
	"strings"
	"time"
	"unicode"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/tools"
)

const (
	fastPathMaxFiles         = 3
	fastPathMaxLines         = 150
	fastPathMaxDiffBytes     = 16000
	fastPathDocsMaxFiles     = 5
	fastPathDocsMaxLines     = 250
	fastPathDocsMaxDiffBytes = 24000
	fastPathAgentName        = "reviewer-fast"
	fastPathCheckpointKey    = "fast"
)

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

// shouldUseFastPath reports whether the review qualifies for a clean
// single-agent FastPath review without running Survey/Planner fan-out.
// Broadened to cover both small full changes and small incremental reworks
// (recheck still runs concurrently via the shared launchGate when Prior exists).
func shouldUseFastPath(opts Options, common CommonPrompts) bool {
	if opts.Plan != "" && opts.Plan != "survey" && opts.Plan != "groups" {
		return false
	}
	if !common.FullDiff || opts.Input == nil || opts.Input.Diff == nil {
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
		return len(reviewed) <= fastPathDocsMaxFiles &&
			totalLines <= fastPathDocsMaxLines &&
			common.DiffBytes <= fastPathDocsMaxDiffBytes
	}
	return len(reviewed) <= fastPathMaxFiles &&
		totalLines <= fastPathMaxLines &&
		common.DiffBytes <= fastPathMaxDiffBytes
}

func fastPathTask(paths []string, language, checklistsSection string, reasoningFirst bool) string {
	fileLines := make([]string, 0, len(paths))
	for _, p := range paths {
		fileLines = append(fileLines, "- "+p)
	}
	findingsFormat := strings.TrimSpace(template("format-findings-assessed.md"))
	if reasoningFirst {
		findingsFormat = reasoningFirstAssessedFindingsFormat
	}
	return collapseBlankLines(render(template("task-review.md"), map[string]string{
		"GROUP_INDEX":         "1",
		"GROUP_COUNT":         "1",
		"GROUP_FILES":         strings.Join(fileLines, "\n"),
		"GROUP_DIFF":          "",
		"ASSESSMENT_SECTION":  "\n" + assessmentInstructions(language) + "\n",
		"CHECKLISTS_SECTION":  checklistsSection,
		"FINDINGS_FORMAT":     findingsFormat,
		"EMPTY_FINDINGS_NOTE": "If you found no line-level problem, set `\"findings\"` to `[]` and still include `\"assessment\"`. This is a normal result.",
	}))
}

func runFastPathReviewer(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	files []*diff.File,
	env tools.Env,
	artifacts *Artifacts,
	cp *checkpointCoordinator,
	gate *launchGate,
	addUsage func(string, llm.Usage),
	progress func(string),
	afterGate func(),
) (reviewerOutcome, *Failure, AgentReport, error) {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f != nil {
			paths = append(paths, f.Path)
		}
	}
	outcome := reviewerOutcome{
		agentName: fastPathAgentName,
		group:     1,
		files:     paths,
	}
	if saved, ok := cp.reviewerState(fastPathCheckpointKey); ok {
		if afterGate != nil {
			afterGate()
		}
		outcome.candidates = saved.Candidates
		outcome.assessment = saved.Assessment
		outcome.stats = saved.Report.Stats
		outcome.reused = true
		progress("review 1/1")
		return outcome, nil, saved.Report, nil
	}

	progress("review 0/1")
	defer progress("review 1/1")

	report := AgentReport{Name: fastPathAgentName, Kind: "reviewer", Group: 1, Files: paths}
	obs := opts.metrics.AgentObserver(AgentMeta{
		Name: fastPathAgentName,
		Kind: "fast_path",
	})
	fail := func(err error) (reviewerOutcome, *Failure, AgentReport, error) {
		err = timeoutError(ctx, err, opts.Timeout)
		text := llm.SanitizeErrorText(err.Error())
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = text
		failure := &Failure{Agent: fastPathAgentName, Group: 1, Files: paths, Error: text}
		outcome.err = err
		return outcome, failure, report, &everyReviewerFailedError{cause: err}
	}

	logger, err := artifacts.Logger(fastPathAgentName)
	if err != nil {
		return fail(err)
	}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, fastPathAgentName, "reviewer", fmt.Sprintf("fast (%d files)", len(paths)), opts.checkpointEndpoint())
	defer func() { liveWorker.Finish(outcome.err) }()

	// Acquire launchGate BEFORE starting recheck or acquiring WorkerPool slot
	// so FastPath deterministically leads the barrier and queued workers never hog pool slots.
	gateStart := time.Now()
	gateRelease, err := gate.Acquire(ctx)
	obs.RecordQueueWait(time.Since(gateStart))
	if err != nil {
		return fail(err)
	}
	defer gateRelease()
	if afterGate != nil {
		afterGate()
	}

	slotStart := time.Now()
	slot, err := acquireAgentSlot(ctx, opts, cp, fastPathAgentName, priorityCritical, false)
	obs.RecordQueueWait(time.Since(slotStart))
	if err != nil {
		return fail(err)
	}
	defer slot.release()
	liveWorker.SlotAcquired(slot.Name, slot.spilled)
	if slot.spilled {
		gateRelease()
	}
	slot.report(&report)
	obs.SetModel(slotMetricsModel(slot), slot.Effort, slot.spilled)

	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(ctx, opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	task := fastPathTask(paths, opts.Language, snap.RenderReviewSection(paths), opts.Experiments.ReasoningFirst)
	searchCheckpointAfter := 0
	if opts.Experiments.SearchCheckpointRounds > 0 && len(paths) > 1 {
		searchCheckpointAfter = opts.Experiments.SearchCheckpointRounds
	}
	resume, onCheckpoint := cp.agentHooks(fastPathAgentName, 0, slot.Name)
	cfg := agent.RunConfig{
		Model:                 slot.Model,
		CheckpointModel:       slot.Name,
		Effort:                slot.Effort,
		SessionID:             opts.sessionID,
		System:                common.System,
		Tools:                 tools.All(env),
		Finish:                jsonFinish(assessedFindingsSchemaFor(opts.Experiments.ReasoningFirst), logger),
		MaxTurns:              60,
		ContextWindow:         slot.ContextWindow,
		SearchCheckpointAfter: searchCheckpointAfter,
		IdleTimeout:           slot.IdleTimeout,
		Logger:                logger,
		Observer:              agentObserverInterface(obs),
		OnLiveEvent:           liveWorker.OnAgentEvent,
		Resume:                resume,
		OnCheckpoint:          onCheckpoint,
		OnFirstResponse:       gateRelease,
	}
	activeStart := time.Now()
	res, err := runAgent(ctx, slot.Client, cfg, initialParts(common, task))
	activeEnd := time.Now()
	obs.RecordTiming(activeStart, activeEnd)
	outcome.duration = activeEnd.Sub(activeStart)
	report.Stats = res.Stats
	outcome.stats = res.Stats
	outcome.usage = res.Usage
	addUsage(fastPathAgentName, res.Usage)
	if err != nil {
		return fail(slot.wrap(err))
	}
	found, assessment, err := finding.DecodeFindingsReport(res.Raw)
	if err != nil {
		return fail(fmt.Errorf("fast-path reviewer submitted invalid findings JSON: %w", err))
	}
	for i := range found {
		found[i].Group = 1
	}
	report.Findings = len(found)
	outcome.candidates = found
	outcome.assessment = assessment
	cp.recordReviewerDone(fastPathCheckpointKey, fastPathAgentName, found, assessment, report)
	return outcome, nil, report, nil
}
