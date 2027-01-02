package review

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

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

func indexRechecks(rechecks []recheckResponse) map[string]recheckResponse {
	byID := make(map[string]recheckResponse, len(rechecks))
	for _, raw := range rechecks {
		if previous, duplicate := byID[raw.ID]; duplicate && previous != raw {
			// Conflicts stay invalid even if a later entry repeats the
			// original. Identical decisions carry no extra information.
			byID[raw.ID] = recheckResponse{}
			continue
		}
		byID[raw.ID] = raw
	}
	return byID
}

func isValidRecheckStatus(status string) bool {
	switch status {
	case finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted:
		return true
	default:
		return false
	}
}

func validateRecheckReply(raw json.RawMessage, required []source.PriorFinding) error {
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
	if len(required) > 0 {
		byID := indexRechecks(rechecks)
		var missing []string
		for _, item := range required {
			if !isValidRecheckStatus(byID[item.Finding.ID].Status) {
				missing = append(missing, item.Finding.ID)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("missing or conflicting recheck decisions for %q. Return the complete list with one decision per original finding ID. Use unclear when evidence is insufficient", missing)
		}
	}
	return nil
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

type rebuttalEvidence struct {
	Path string  `json:"path"`
	Line float64 `json:"line"`
}

const maxRebuttalEvidenceLine = 1_000_000_000

func recheckReason(language, en, zh, ja string) string {
	switch language {
	case "zh":
		return zh
	case "ja":
		return ja
	default:
		return en
	}
}

func hasRebuttalReply(replies []source.ThreadReply) bool {
	for _, reply := range replies {
		if strings.TrimSpace(reply.Body) != "" {
			return true
		}
	}
	return false
}

type recheckRead struct {
	path, output string
	first, last  int
	paged        bool
}

type recheckFileReader struct {
	agent.Tool
	outputs              *agent.OutputStore
	outputLimit          int
	deferToOnToolResults bool

	mu    sync.Mutex
	reads []recheckRead
	head  string
	pages map[string][]byteSpan
}

func (r *recheckFileReader) effectiveOutputLimit() int {
	if r == nil || r.outputLimit <= 0 {
		return agent.ModelOutputCap
	}
	return min(r.outputLimit, agent.ModelOutputCap)
}

type recheckBatchFileReader struct {
	agent.Tool
	tracker *recheckFileReader
}

func trackRecheckReads(toolset []agent.Tool) ([]agent.Tool, *recheckFileReader) {
	reader := &recheckFileReader{}
	cloned := false
	for i, tool := range toolset {
		switch tool.Name() {
		case "read_result":
			reader.outputs, _ = tool.(*agent.OutputStore)
		case "read_file":
			if !cloned {
				toolset = slices.Clone(toolset)
				cloned = true
			}
			reader.Tool = tool
			toolset[i] = reader
		case "read_files":
			if !cloned {
				toolset = slices.Clone(toolset)
				cloned = true
			}

			toolset[i] = &recheckBatchFileReader{Tool: tool, tracker: reader}
		}
	}
	return toolset, reader
}

func (r *recheckFileReader) seedFromResumedTurnCheckpoint(cp *agent.TurnCheckpoint) {
	if r == nil || cp == nil || cp.BaseHistoryLen < 0 || cp.BaseHistoryLen >= len(cp.Messages) {
		return
	}
	callsByID := map[string]*llm.ToolUse{}
	for i, msg := range cp.Messages[cp.BaseHistoryLen:] {
		for j, part := range msg.Parts {
			switch part.Kind {
			case llm.PartToolUse:
				if part.ToolUse != nil && (part.ToolUse.Name == "read_file" || part.ToolUse.Name == "read_files" || part.ToolUse.Name == "read_result") {
					callsByID[part.ToolUse.ID] = part.ToolUse
				}
			case llm.PartToolResult:
				if part.ToolResult == nil || part.ToolResult.IsError {
					continue
				}
				tu, ok := callsByID[part.ToolResult.ToolUseID]
				if !ok {
					continue
				}
				content := part.ToolResult.Content
				switch tu.Name {
				case "read_result":
					if r.outputs != nil {
						if page, ok := r.outputs.DeliveredPage(tu.Args, content); ok {
							r.recordPage(page)
						}
					}
				case "read_file", "read_files":
					prior := cp.Messages[:cp.BaseHistoryLen+i]
					if j > 0 && strings.Contains(content, "[Unchanged in context:") {
						prior = append(slices.Clone(prior), llm.Message{Role: "user", Parts: msg.Parts[:j]})
					}
					r.recordDeliveredReadResult(prior, tu, content)
				}
			}
		}
	}
}

func (r *recheckFileReader) recordDeliveredReadResult(prior []llm.Message, tu *llm.ToolUse, content string) {
	if r == nil || tu == nil {
		return
	}
	var windows []agent.ReadSection
	switch tu.Name {
	case "read_files":
		windows = agent.BatchHeadReadWindows(tu.Args, content)
	case "read_file":
		if p, first, last, ok := agent.HeadReadWindow(tu.Args, content); ok {
			windows = []agent.ReadSection{{Path: p, Output: content, First: first, Last: last}}
		}
	default:
		return
	}
	windows = append(windows, agent.ResolveHeadReadReceipts(prior, tu, content)...)
	r.recordWindows(windows)
}

// recordToolResults records head read evidence from the post-compaction,
// post-dedup, post-TurnOutputCap results actually delivered to the agent.
func (r *recheckFileReader) recordToolResults(prior []llm.Message, calls []*llm.ToolUse, results []llm.Part) {
	if r == nil || len(calls) == 0 {
		return
	}
	n := min(len(calls), len(results))
	for i := range n {
		tu := calls[i]
		part := results[i]
		if tu == nil || part.ToolResult == nil || part.ToolResult.IsError {
			continue
		}
		if tu.Name != "read_file" && tu.Name != "read_files" {
			continue
		}
		content := part.ToolResult.Content
		turnPrior := prior
		if i > 0 && strings.Contains(content, "[Unchanged in context:") {
			turnPrior = append(slices.Clone(prior), llm.Message{Role: "user", Parts: results[:i]})
		}
		r.recordDeliveredReadResult(turnPrior, tu, content)
	}
}

func (r *recheckFileReader) recordWindows(windows []agent.ReadSection) {
	if len(windows) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range windows {
		r.reads = append(r.reads, recheckRead{path: w.Path, output: w.Output, first: w.First, last: w.Last})
	}
}

func (r *recheckFileReader) ReadOnly() bool {
	t, ok := r.Tool.(interface{ ReadOnly() bool })
	return ok && t.ReadOnly()
}

func (r *recheckFileReader) PreloadReads(ctx context.Context, args []json.RawMessage) {
	if p, ok := r.Tool.(interface {
		PreloadReads(context.Context, []json.RawMessage)
	}); ok {
		p.PreloadReads(ctx, args)
	}
}

func (r *recheckFileReader) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	output, err := r.Tool.Call(ctx, raw)
	if r.deferToOnToolResults || err != nil || len(output) > r.effectiveOutputLimit() || strings.ContainsRune(output, 0) {
		return output, err
	}
	if path, first, last, ok := agent.HeadReadWindow(raw, output); ok {
		r.mu.Lock()
		r.reads = append(r.reads, recheckRead{path: path, output: output, first: first, last: last})
		r.mu.Unlock()
	}
	return output, nil
}

func (r *recheckBatchFileReader) ReadOnly() bool {
	t, ok := r.Tool.(interface{ ReadOnly() bool })
	return ok && t.ReadOnly()
}

func (r *recheckBatchFileReader) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	output, err := r.Tool.Call(ctx, raw)
	if r.tracker.deferToOnToolResults || err != nil || len(output) > r.tracker.effectiveOutputLimit() || strings.ContainsRune(output, 0) {
		return output, err
	}
	r.tracker.recordWindows(agent.BatchHeadReadWindows(raw, output))
	return output, nil
}

func (e rebuttalEvidence) normalizedPath() string {
	return normalizeEvidencePath(e.Path)
}

func (e rebuttalEvidence) validLine() bool {
	return validEvidenceLineFloat(e.Line)
}

func (e rebuttalEvidence) readPath(reads []recheckRead) string {
	normalized := e.normalizedPath()
	if normalized == "" || !e.validLine() {
		return ""
	}
	line := int(e.Line)
	for _, read := range reads {
		if read.path == normalized && read.first <= line && line <= read.last && read.containsLine(line) {
			return read.path
		}
	}
	return ""
}

func (r recheckRead) containsLine(number int) bool {
	if r.paged {
		return true
	}
	numbered := fmt.Sprintf("%5d  ", number)
	for line := range strings.Lines(r.output) {
		if agent.IsDependencySourceNote(line) {
			return false
		} else if strings.HasPrefix(line, numbered) {
			return true
		}
	}
	return false
}

type byteSpan struct{ start, end int }

func (r *recheckFileReader) recordPage(page agent.ReadPage) {
	if page.Head != r.head {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pages == nil {
		r.pages = make(map[string][]byteSpan)
	}
	spans := r.pages[page.ID]
	merged := byteSpan{page.Start, page.End}
	keep := spans[:0]
	for _, s := range spans {
		if s.start <= page.Start && s.end >= page.End {
			return
		}
		if s.end < page.Start || s.start > page.End {
			keep = append(keep, s)
			continue
		}
		merged.start = min(merged.start, s.start)
		merged.end = max(merged.end, s.end)
	}
	r.pages[page.ID] = append(keep, merged)
	for _, w := range page.Windows {
		lo, _ := slices.BinarySearch(w.Bounds, merged.start)
		hi, exact := slices.BinarySearch(w.Bounds, merged.end)
		if !exact {
			hi--
		}
		if lo < hi {
			r.reads = append(r.reads, recheckRead{path: w.Path, first: w.First + lo, last: w.First + hi - 1, paged: true})
		}
	}
}

func runTargetOnlyRecheck(
	ctx context.Context,
	opts Options,
	artifacts *Artifacts,
	started time.Time,
	budgetFired func() bool,
	snapshotErr func() error,
	earlyFailResult func(*Artifacts, string, store.FailureClass, error) Result,
	progress func(string),
) (Result, error) {
	if opts.Input == nil || len(opts.Input.Prior) != 1 || strings.TrimSpace(opts.Input.Prior[0].Finding.ID) == "" {
		err := errors.New("target recheck requires exactly one identified prior finding")
		return earlyFailResult(artifacts, "recheck", store.FailureInput, err), err
	}
	outputs := &agent.OutputStore{Dir: artifacts.Dir, Head: opts.Input.Head}
	defer outputs.Close()
	env := tools.Env{
		Outputs:        outputs,
		OutputCap:      agent.ProgramOutputCap,
		PageCap:        reviewToolOutputCap,
		FS:             opts.Input.FS,
		RepoDir:        opts.Input.RepoDir,
		MainDir:        opts.Input.MainDir,
		Base:           opts.Input.Base,
		Worktree:       opts.Input.Mode == source.ModeWorktree && !opts.Input.IsFrozen(),
		SensitivePaths: opts.Input.SensitivePaths(),
	}.WithReadCache()
	progress("recheck")
	var closeReaders func()
	ctx, closeReaders = tools.WithBlobReaders(ctx)
	defer closeReaders()
	ctx = perf.WithFS(ctx, opts.Input.FSStats)
	metrics := NewMetricsCollector(RunMetricsInit{
		FS:            opts.Input.FSStats,
		Mode:          "recheck",
		ContextWindow: opts.ContextWindow,
	})
	if opts.FailoverWait > 0 {
		metrics.RecordFailoverWait(opts.FailoverWait)
	}
	opts.metrics = metrics
	common := BuildCommonWithBudget(&source.ReviewInput{
		Mode:       opts.Input.Mode,
		Diff:       &diff.Set{},
		Rules:      opts.Input.Rules,
		Readme:     opts.Input.Readme,
		Checklists: opts.Input.Checklists,
	}, opts.Language, opts.ContextWindow)
	common.Change = "Recheck only the supplied finding at the current head."
	if opts.sessionID == "" {
		h := sha256.New()
		_, _ = fmt.Fprintf(h, "target-recheck\x00%s\x00%s\x00%s\x00%s", common.System, common.Repository, opts.Input.Head, opts.Input.Prior[0].Finding.ID)
		opts.sessionID = hex.EncodeToString(h.Sum(nil))[:32]
	}
	result := Result{LogDir: artifacts.Dir, UsageByAgent: make(map[string]llm.Usage)}
	out := runRecheckWithCheckpoint(ctx, opts, common, tools.All(env), artifacts, nil, nil, func(name string, usage llm.Usage) {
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
	if snapErr := snapshotErr(); snapErr != nil {
		retErr = snapErr
	}
	mb := NewManifestBuilder("recheck")
	_ = mb.SealSelected()
	if retErr != nil {
		_ = mb.SetRunFailure(recheckFailureClass(retErr, out.report.Stats), retErr.Error())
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
	result.finalizeMetrics(metrics, artifacts)
	return result, retErr
}

func runRecheckWithCheckpoint(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	toolset []agent.Tool,
	artifacts *Artifacts,
	cp *checkpointCoordinator,
	gate *launchGate,
	addUsage func(string, llm.Usage),
	historyFor func(Endpoint) []llm.Message,
) recheckOutcome {
	if savedRechecks, savedReport, ok := cp.completedRecheck(opts.Input.Prior); ok {
		return recheckOutcome{rechecks: savedRechecks, report: savedReport}
	}
	report := AgentReport{Name: "recheck", Kind: "recheck"}
	obs := opts.metrics.AgentObserver(AgentMeta{
		Name: "recheck",
		Kind: "recheck",
	})
	out := recheckOutcome{report: report}
	prior := opts.Input.Prior
	var slot agentSlot
	// A queue timeout or a fresh attempt on another endpoint cannot
	// invalidate a turn this agent never resumed or replaced.
	ownsTurn := false
	finish := func(err error) {
		err = timeoutError(ctx, err, opts.Timeout)
		out.err = slot.wrap(err)
		if opts.TargetOnly {
			// A failed target must not update the ledger or produce a reply.
			out.rechecks = nil
		} else if len(out.rechecks) == 0 {
			for _, item := range prior {
				f := item.Finding
				out.rechecks = append(out.rechecks, finding.Recheck{ID: f.ID, Status: finding.RecheckUnclear, ExecutionFailed: true, Kind: f.Kind, Severity: f.Severity, Title: f.Title, Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine})
			}
		}
		if err != nil {
			if ownsTurn {
				resetFailedRecheck(cp, err, report.Stats)
			}
			report.fail(err)
			out.failure = &Failure{Agent: "recheck", Error: report.Error}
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
	// Acquire launchGate BEFORE WorkerPool slot so waiting workers never hog pool slots.
	gateStart := time.Now()
	gateLease, err := gate.AcquireDeferred(ctx)
	obs.RecordQueueWait(time.Since(gateStart))
	if err != nil {
		finish(err)
		return out
	}
	defer gateLease.release()

	wrapCfg := peerWrapUpConfig{Total: 1, TimeMessage: recheckTimeMessage}
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil {
		wrapCfg.RemainingTime = budget.remaining
	}
	wrapUp := newPeerWrapUpCoordinator(ctx, wrapCfg)
	defer wrapUp.Close()
	var retryErr error
	baseToolset := toolset
	streamBreakerRetry := false
	var retryProgress workerRetryProgress
	// Spend the existing format retry allowance before repeating a review.
	// The final reply still goes through normal partial-result handling.
	var required []source.PriorFinding
	if opts.RetryIncomplete && !opts.TargetOnly {
		required = prior
	}

	onRecheckLiveEvent := wrapLiveEventWithBudget(liveWorker.OnAgentEvent, opts.budgetTracker)

	for attempt := 0; ; attempt++ {
		if trippedErr := opts.passTracker.trippedError(opts.checkpointEndpoint()); trippedErr != nil {
			if retryErr != nil {
				finish(retryErr)
			} else {
				finish(trippedErr)
			}
			return out
		}
		slotPrio := priorityFanout
		if attempt == 0 && gateLease.isLeader {
			slotPrio = priorityCritical
		}
		slotStart := time.Now()
		slot, err = acquireAgentSlot(ctx, opts, cp, "recheck", slotPrio, true)
		obs.RecordQueueWait(time.Since(slotStart))
		if err != nil {
			finish(err)
			return out
		}
		if trippedErr := opts.passTracker.trippedError(slot.Name); trippedErr != nil {
			slot.release()
			if slot.spilled && !opts.passTracker.isTripped(opts.checkpointEndpoint()) {
				slot = agentSlot{}
				attempt--
				continue
			}
			if retryErr != nil {
				report.Model = ""
				var epErr *EndpointError
				if errors.As(retryErr, &epErr) {
					report.Model = epErr.Endpoint
				}
				slot = agentSlot{}
				finish(retryErr)
				return out
			}
			report.Model = ""
			slot.report(&report)
			finish(trippedErr)
			return out
		}

		ownsTurn = false
		if retryErr != nil && !workerRetryFits(ctx, 0) {
			slot.release()
			slot = agentSlot{}
			finish(retryErr)
			return out
		}

		var timing workerTurnTiming
		slotName := slot.Name
		out.rechecks = nil
		attemptErr := func() error {
			defer slot.release()
			liveWorker.SlotAcquired(slot.Name, slot.spilled)
			if attempt == 0 {
				if slot.spilled {
					gateLease.handoff()
				} else if gateLease.isLeader {
					gateLease.arm()
				}
			}
			report.Model = ""
			slot.report(&report)
			effort := opts.stageEffort(slot.Effort, stageRecheck)
			if streamBreakerRetry && !agent.EffortScopedCache(slot.Client, slot.Model) {
				effort = capWorkerRetryEffort(effort)
			}
			obs.SetModel(slotMetricsModel(slot), effort, slot.spilled)
			var history []llm.Message
			if historyFor != nil {
				history = historyFor(slot.Endpoint)
			}
			attemptToolset, fileReader := trackRecheckReads(baseToolset)
			// runAgent validates this slot's selected history and receipts before
			// seeding the reader with the accepted worker turns.
			fileReader.head = opts.Input.Head
			fileReader.outputLimit = reviewToolOutputCap
			fileReader.deferToOnToolResults = true
			var onFirstResponse func()
			if attempt == 0 {
				onFirstResponse = gateLease.release
			}
			cfg := agent.RunConfig{
				Model:           slot.Model,
				CheckpointModel: slot.Name,
				Effort:          effort,
				SessionID:       opts.sessionID,
				System:          common.System,
				Tools:           attemptToolset,
				Finish:          jsonFinish(rechecksSchemaFor(opts.Experiments.ReasoningFirst), logger),
				RetryFinish:     func(raw json.RawMessage) error { return validateRecheckReply(raw, required) },
				OnReadPage:      fileReader.recordPage,
				WrapUpSignal:    wrapUp.Signal(0),
				OnStart: func(cp *agent.TurnCheckpoint) {
					retryProgress.seed(cp)
					wrapUp.start(0, cp)
				},
				OnToolResults: func(prior []llm.Message, calls []*llm.ToolUse, results []llm.Part) {
					timing.markToolRound(&retryProgress)
					fileReader.recordToolResults(prior, calls, results)
					wrapUp.afterTools(0, timing.slowest)
				},
				MaxTurns:      60,
				ContextWindow: slot.ContextWindow,
				ToolOutputCap: reviewToolOutputCap,
				TurnOutputCap: reviewTurnOutputCap,
				IdleTimeout:   slot.IdleTimeout,
				TurnTimeout:   opts.TurnTimeout,
				CanFailover:   opts.canFailover,
				Logger:        logger,
				Observer:      agentObserverInterface(obs),
				OnLiveEvent: timing.observe(func(ev agent.LiveEvent) {
					if ev.Kind == agent.LiveEventTurnDone {
						opts.passTracker.recordSuccess(slotName)
					}
					onRecheckLiveEvent(ev)
				}),
				History:         history,
				OnFirstResponse: onFirstResponse,
			}
			task := recheckTaskWithOptions(prior, opts.Language, opts.Experiments.ReasoningFirst)
			if opts.TargetOnly {
				task += "\nFor this single finding, resolved also requires evidence in the same format as rebutted. Read and cite the changed head line that fixes the problem (for a deletion, cite the surviving line immediately before or after it) and explain the fix in note. Return exactly one result."
			}
			initial := initialParts(common, task)
			if history != nil {
				initial = []llm.Part{{Kind: llm.PartText, Text: task}}
			}
			if err := opts.fitRestoredWorker(&cfg, initial); err != nil {
				return err
			}
			activeStart := time.Now()
			var res agent.Result
			var runErr error
			res, ownsTurn, runErr = cp.runAgentWithOwnership(ctx, "recheck", slot.Client, cfg, initial, fileReader.seedFromResumedTurnCheckpoint)
			obs.AddTiming(activeStart, time.Now())
			report.Stats = res.Stats
			addUsage("recheck", res.Usage)
			if runErr != nil {
				return runErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isTruncatedStop(res.Stats) {
				return errTruncatedRecheck
			}
			rechecks, err := decodeRechecks(res.Raw)
			if err != nil {
				return err
			}
			byID := indexRechecks(rechecks)
			if opts.TargetOnly && len(byID) != 1 {
				byID = nil
			}
			incomplete := false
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
							return fmt.Errorf("target recheck incomplete: compare original published commit: %w", err)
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
					recheck.ExecutionFailed = true
					recheck.Note = ""
					incomplete = true
				}
				recheck.Kind = f.Kind
				recheck.Severity = f.Severity
				recheck.Title = f.Title
				recheck.Path = f.Path
				recheck.StartLine = f.StartLine
				recheck.EndLine = f.EndLine
				out.rechecks = append(out.rechecks, recheck)
			}
			if incomplete {
				return errIncompleteRecheck
			}
			return nil
		}()
		if attemptErr == nil {
			opts.passTracker.recordSuccess(slot.Name)
			out.report = report
			cp.recordRecheckDone(out.rechecks, report)
			return out
		}

		tripped := opts.passTracker.recordFailure(slot.Name, "recheck", attemptErr)
		delay, retry := shouldRetryWorkerInPass(ctx, opts, slot, attemptErr, report.Stats, attempt+1)
		stoppedByProgress := retryProgress.recordAttempt(attemptErr, timing.advanced)
		if tripped || !retry || stoppedByProgress || timing.stalled(attemptErr, slot.IdleTimeout) {
			if !tripped && !slot.spilled && isTransientEndpointFailure(attemptErr) {
				gateLease.handoff()
			}
			finish(attemptErr)
			return out
		}
		retryErr = slot.wrap(attemptErr)
		if !slot.spilled && isTransientEndpointFailure(attemptErr) {
			gateLease.handoff()
		} else {
			gateLease.release()
		}
		wrapUp.pauseForRetry(0)
		if ownsTurn {
			resetFailedRecheck(cp, attemptErr, report.Stats)
		}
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
		trippedCh := opts.passTracker.trippedCh(slot.Name)
		slot = agentSlot{}
		if waitErr, aborted := waitWorkerRetryOrAbort(ctx, delay, trippedCh); waitErr != nil || aborted {
			if waitErr != nil {
				finish(waitErr)
			} else {
				finish(retryErr)
			}
			return out
		}
		liveWorker.Requeued(attempt+1, opts.WorkerRetries, opts.checkpointEndpoint())
	}
}
