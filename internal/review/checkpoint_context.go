package review

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// A fresh pool run may cross endpoints before saving its first turn. Hold
// the v8 lease across those sequential attempts. A busy key stays disabled
// throughout the run, so a later candidate cannot adopt an older owner's work.
type freshCheckpoints struct {
	mu      sync.Mutex
	key     string
	release func()
	err     error
}

// ForFreshRun scopes a store to one ExecuteReview call. Release after the
// final candidate, including when a candidate never reached its first save.
func (s *CheckpointStore) ForFreshRun() (*CheckpointStore, func()) {
	f := &freshCheckpoints{}
	return &CheckpointStore{dir: s.dir, fresh: f}, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.release != nil {
			f.release()
		}
		f.err = store.ErrCheckpointBusy
	}
}

func (s *CheckpointStore) acquire(key string) (func(), error) {
	f := s.fresh
	if f == nil {
		return store.AcquireCheckpoint(s.dir, key)
	}
	if !f.mu.TryLock() {
		return nil, store.ErrCheckpointBusy
	}
	if f.key == "" && f.err == nil {
		f.key = key
		f.release, f.err = store.AcquireCheckpoint(s.dir, key)
	}
	if f.key != key || f.err != nil {
		err := f.err
		if err == nil {
			err = store.ErrCheckpointBusy
		}
		f.mu.Unlock()
		return nil, err
	}
	return f.mu.Unlock, nil
}

// Acquire before a fresh purge or a load, release only after CloseKeeping.
// Another process using the same cache key owns its entire output namespace.
func beginCheckpoint(opts Options, common CommonPrompts, key string) (*checkpointCoordinator, func()) {
	s := opts.Checkpoints
	if s == nil {
		return nil, func() {}
	}
	release, err := s.acquire(key)
	if err != nil {
		if opts.Logf != nil {
			opts.Logf("skip checkpoint %s: %v", key, err)
		}
		return nil, func() {}
	}
	skip := func(err error) (*checkpointCoordinator, func()) {
		if opts.Logf != nil {
			opts.Logf("skip checkpoint %s: %v", key, err)
		}
		if s.fresh != nil {
			s.fresh.err = err
		}
		release()
		return nil, func() {}
	}
	// A busy v7 key or a different rendering can hide pre-run work until
	// a later retry. Publish the boundary before purging, even if the
	// process never saves a turn. The stable input lease is already held.
	var cutoff time.Time
	if opts.Fresh {
		err = s.recordFinishLocked(key, time.Now())
	} else {
		cutoff, err = s.finishCutoff(key)
	}
	if err != nil {
		return skip(err)
	}
	if err := s.upgradeLegacy(opts, common, key, cutoff); err != nil && !errors.Is(err, store.ErrCheckpointBusy) {
		// A collision belongs to someone else. Do not let the normal
		// success cleanup delete it after a failed import.
		return skip(err)
	}
	c := newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), false)
	// Finish a previously interrupted import before any path (including
	// --fresh and requirements invalidation) can remove its only receipt.
	if old := c.cp.ImportedFrom; old != "" {
		if err := s.repairImportMarker(old, key); err != nil {
			return skip(err)
		}
	}
	preRun := !c.cp.UpdatedAt.IsZero() && c.cp.UpdatedAt.Before(cutoff)
	if opts.Fresh || preRun || s.finishedBefore(c.cp.PR, c.cp.Head, c.cp.UpdatedAt) || !c.cp.refreshRequirements(opts.Input.PR) {
		if err := store.DeleteCheckpointFiles(s.dir, key); err != nil {
			return skip(err)
		}
		c = newCheckpointCoordinator(s, key, opts.checkpointEndpoint(), true)
		c.cp.refreshRequirements(opts.Input.PR)
	}
	c.logf = opts.Logf
	c.cp.setOwner(opts.Input)
	c.cp.verifyLegacySources(s.dir, opts.Input.Head)

	if c.cp.refreshMessages(common, opts) && len(c.cp.Outputs) != 0 {
		outputs := agent.ResumeOutputs(s.dir, key, opts.Input.Head, c.cp.Outputs)
		c.cp.Outputs = outputs.SourcesAfterFolding(common.FoldedFiles)
	}
	return c, release
}

// refreshMessages reports whether paged outputs also need validation.
func (cp *Checkpoint) refreshMessages(common CommonPrompts, opts Options) bool {
	// Refresh both sides of each shared prefix before starting any worker.
	// Only locally loaded snapshots are mutated, never the caller's input.
	refresh := func(msgs []llm.Message) {
		stripLegacyWrapUp(msgs)
		if len(msgs) > 0 && msgs[0].Role == "user" && len(msgs[0].Parts) >= 3 {
			msgs[0].Parts[0].Text = common.Repository
			msgs[0].Parts[1].Text = common.Change
		}
	}
	// Folding only removes files as the diff budget shrinks. Do not replay
	// shorthand referring to lines no longer supplied in the common diff.
	mayHide := len(common.FoldedFiles) > 0 && (cp.DiffBudget == 0 || common.DiffBudget < cp.DiffBudget)
	cp.DiffBudget = common.DiffBudget
	if mayHide && hasHiddenDiffReferences(cp.SurveyMessages, 0, common) {
		// Keep the summary, plan and completed directions. Workers with a
		// clean tail can rebase onto the resulting synthetic survey.
		cp.SurveyMessages, cp.SurveyCache = nil, nil
		cp.PlannerCold, cp.PlannerPrefixInput, cp.PlannerFullHistory = true, 0, nil
	}
	refresh(cp.SurveyMessages)
	for name, turn := range cp.InProgressAgents {
		if mayHide && hasHiddenDiffReferences(turn.Messages, turn.BaseHistoryLen, common) {
			delete(cp.InProgressAgents, name)
			continue
		}
		refresh(turn.Messages)
		if len(turn.WrapUpCauses) == 0 {
			if inferred := inferLegacyWrapUpCauses(turn.Messages, turn.BaseHistoryLen); len(inferred) > 0 {
				turn.WrapUpCauses = inferred
				cp.InProgressAgents[name] = turn
			}
		}
		// A v7 recheck task can itself contain raw/long thread replies.
		if name == "recheck" && len(opts.Input.Prior) > 0 && turn.BaseHistoryLen >= 0 && turn.BaseHistoryLen < len(turn.Messages) {
			task := turn.Messages[turn.BaseHistoryLen]
			if n := len(task.Parts); task.Role == "user" && (n == 1 || n == 3) && task.Parts[n-1].Kind == llm.PartText {
				task.Parts[n-1].Text = recheckTaskWithOptions(opts.Input.Prior, opts.Language, opts.Experiments.ReasoningFirst)
			}
		}
	}
	return mayHide
}

func hasHiddenDiffReferences(msgs []llm.Message, start int, common CommonPrompts) bool {
	if start < 0 || start >= len(msgs) || len(msgs[0].Parts) < 2 || msgs[0].Parts[1].Text == common.Change {
		return false
	}
	for _, msg := range msgs[start:] {
		for _, part := range msg.Parts {
			if result := part.ToolResult; result != nil && !result.IsError &&
				agent.ReferencesFoldedDiff(result.Content, common.FoldedFiles) {
				return true
			}
		}
	}
	return false
}

func plannerInitial(opts Options, common CommonPrompts, history []llm.Message) []llm.Part {
	hints := plannerHints(common.changeHintsFor(opts.Input), history)
	task := planTaskWithOptions(opts.Input, hints, opts.Language, opts.Experiments.ReasoningFirst)
	return []llm.Part{{Kind: llm.PartText, Text: task}}
}

// A completed survey can outlive the window it was collected in. Check
// the actual next request, even when the planner has no saved turn yet.
func restoredPlannerHistory(opts Options, common CommonPrompts, tools []agent.Tool, survey agent.Result) (history []llm.Message, compacted bool) {
	cfg := agent.RunConfig{System: common.System, Tools: tools, ContextWindow: opts.ContextWindow}
	fits := func(history []llm.Message) bool {
		task := llm.Message{Role: "user", Parts: plannerInitial(opts, common, history)}
		return cfg.PromptFits(append(slices.Clip(history), task))
	}
	if fits(survey.Messages) {
		return survey.Messages, false
	}
	if strings.TrimSpace(survey.Text) != "" {
		if slim := slimSurveyHistory(common, opts.surveyTaskText, survey, opts.ContextWindow, false); fits(slim) {
			return slim, true
		}
		if summary := syntheticSurveyHistory(common, opts.surveyTaskText, survey.Text); fits(summary) {
			return summary, true
		}
	}
	return nil, false
}

func legacyWrapUpCause(text string) string {
	switch text {
	case defaultPeerWrapUpMessage:
		return "peer_sibling"
	case defaultSoftBudgetWrapUpMessage, directionOutputMessage:
		return "soft_output"
	case defaultSoftTimeWrapUpMessage, surveyTimeMessage:
		return "soft_time"
	case legacyReviewerTurnMessage, legacySurveyTurnMessage, surveyTurnMessage:
		return "soft_turn"
	case surveySecondTurnMessage:
		return "soft_turn_final"
	default:
		return ""
	}
}

// Older snapshots predate explicit attempt-only part markers. Only recognize
// our exact inline soft messages on an uncommitted trailing user tool turn so
// already-completed historical turns keep their cached prefix intact.
func stripLegacyWrapUp(messages []llm.Message) {
	if len(messages) == 0 {
		return
	}
	i := len(messages) - 1
	msg := messages[i]
	if msg.Role != "user" || len(msg.Parts) < 2 || msg.Parts[0].ToolResult == nil {
		return
	}
	n := len(msg.Parts)
	for n >= 2 && msg.Parts[n-1].Kind == llm.PartText && legacyWrapUpCause(msg.Parts[n-1].Text) != "" {
		n--
	}
	if n < len(msg.Parts) {
		messages[i].Parts = msg.Parts[:n:n]
	}
}

// inferLegacyWrapUpCauses recovers WrapUpCauses from preserved historical
// tool-result turns on legacy checkpoints that predate explicit WrapUpCauses,
// preventing duplicate soft reminders on resume. Plain user messages,
// inherited prefix messages before baseHistoryLen, and the trailing message
// are excluded.
func inferLegacyWrapUpCauses(messages []llm.Message, baseHistoryLen int) []string {
	if len(messages) < 2 {
		return nil
	}
	start := max(0, baseHistoryLen)
	if start >= len(messages)-1 {
		return nil
	}
	var causes []string
	for _, msg := range messages[start : len(messages)-1] {
		if msg.Role != "user" || len(msg.Parts) < 2 || msg.Parts[0].ToolResult == nil {
			continue
		}
		for _, p := range msg.Parts[1:] {
			if p.Kind != llm.PartText {
				continue
			}
			if cause := legacyWrapUpCause(p.Text); cause != "" && !slices.Contains(causes, cause) {
				causes = append(causes, cause)
			}
		}
	}
	return causes
}

func (cp *Checkpoint) setOwner(in *source.ReviewInput) {
	if pr := in.PR; pr != nil {
		id := state.NewPRKey(pr.Owner, pr.Repo, pr.Number)
		if state.ValidatePRKey(id) == nil {
			cp.PR = id.String()
			cp.Head = in.Head
		}
	}
}

func (c *checkpointCoordinator) finish(opts Options) {
	if c == nil {
		return
	}
	pr, head := c.cp.PR, c.cp.Head
	if opts.AttemptID != "" && pr != "" && head != "" {
		// The engine owns the durable finish. Draft or journal persistence
		// can still fail after the model returns a complete or partial result.
		return
	}
	now := time.Now()
	// A standalone finish also retires v7 variants whose different
	// rendering makes them undiscoverable until a later window change.
	var err error
	if pr == "" || head == "" {
		err = c.store.recordLocalFinishLocked(c.cp.Key, now)
	} else {
		err = c.store.RecordFinish(pr, head, now)
	}
	if err != nil && c.logf != nil {
		c.logf("record checkpoint finish for %s: %v", c.cp.Key, err)
	}
	c.clear()
	if pr != "" && head != "" {
		err := c.store.Prune(func(owner, revision string, modified time.Time) bool {
			return strings.EqualFold(owner, pr) && strings.EqualFold(revision, head) && modified.Before(now)
		})
		if err != nil && c.logf != nil {
			c.logf("prune checkpoints for %s: %v", pr, err)
		}
	}
}

var errWorkerWindow = errors.New("survey prefix and worker task exceed the context window input budget")

// A saved plan skips the planner's window check. Validate the actual slot,
// tools and task before rebasing a worker tail. Even if the tail is rejected,
// the fresh request must fit. Never edit the shared prefix or saved summary.
func (opts Options) fitRestoredWorker(cfg *agent.RunConfig, initial []llm.Part) error {
	if opts.restoredSurvey == nil || len(cfg.History) < 2 {
		return nil
	}
	task := llm.Message{Role: "user", Parts: initial}
	if cfg.PromptFits(append(slices.Clip(cfg.History), task)) {
		return nil
	}
	summary := strings.TrimSpace(opts.restoredSurvey.Text)
	request := []llm.Message{cfg.History[0], llm.TextMessage("assistant", summary), task}
	const notice = "\n[Survey summary shortened to fit the context window. Verify details in the code.]"
	for !cfg.PromptFits(request) {
		if len(summary) == 0 {
			return errWorkerWindow
		}
		summary = clipUTF8(summary, len(summary)/2)
		request[1].Parts[0].Text = summary + notice
	}
	cfg.History = markLastPartCache(request[:2])
	return nil
}
