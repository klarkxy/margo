package review

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

const checkpointFormatVersion = 1

type IncompleteRetryableError struct {
	FailedAgents []string
	Cause        error
}

func (e *IncompleteRetryableError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("incomplete review (%s): %v", strings.Join(e.FailedAgents, ", "), e.Cause)
}

func (e *IncompleteRetryableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type CompletedReviewer struct {
	Candidates []finding.Candidate `json:"candidates"`
	Assessment *finding.Assessment `json:"assessment,omitempty"`
	Report     AgentReport         `json:"report"`
}

type Checkpoint struct {
	PR                   string            `json:"pr,omitempty"`
	Head                 string            `json:"head,omitempty"`
	DiscussionIncomplete bool              `json:"discussion_incomplete,omitempty"`
	Version              int               `json:"version"`
	Key                  string            `json:"key"`
	UpdatedAt            time.Time         `json:"updated_at"`
	Requirements         map[int]string    `json:"requirements,omitempty"`
	RequirementLinks     *requirementLinks `json:"requirement_links,omitempty"`
	DiffBudget           int               `json:"diff_budget,omitempty"`

	SurveyDone     bool          `json:"survey_done,omitempty"`
	SurveyEndpoint string        `json:"survey_endpoint,omitempty"`
	SurveyTask     string        `json:"survey_task,omitempty"`
	SurveyText     string        `json:"survey_text,omitempty"`
	SurveyMessages []llm.Message `json:"survey_messages,omitempty"`
	SurveyCache    [][2]int      `json:"survey_cache,omitempty"`
	SurveyReport   *AgentReport  `json:"survey_report,omitempty"`

	Directions         []Direction         `json:"directions,omitempty"`
	Assessment         *finding.Assessment `json:"assessment,omitempty"`
	DecisionChecked    bool                `json:"decision_checked,omitempty"`
	PlannerReport      *AgentReport        `json:"planner_report,omitempty"`
	PlannerCold        bool                `json:"planner_cold,omitempty"`
	PlannerPrefixInput int                 `json:"planner_prefix_input,omitempty"`
	PlannerFullHistory *bool               `json:"planner_full_history,omitempty"`

	CompletedReviewers map[string]CompletedReviewer `json:"completed_reviewers,omitempty"`

	RecheckValidationVersion int               `json:"recheck_validation_version,omitempty"`
	RecheckDone              bool              `json:"recheck_done,omitempty"`
	Rechecks                 []finding.Recheck `json:"rechecks,omitempty"`
	RecheckReport            *AgentReport      `json:"recheck_report,omitempty"`

	Outputs          map[string]agent.ResultSource   `json:"outputs,omitempty"`
	InProgressAgents map[string]agent.TurnCheckpoint `json:"in_progress_agents,omitempty"`
}

type CheckpointStore struct {
	dir   string
	fresh *freshCheckpoints
}

func NewCheckpointStore(dir string) *CheckpointStore {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	return &CheckpointStore{dir: filepath.Clean(dir)}
}

func NewDefaultCheckpointStore() (*CheckpointStore, error) {
	dir, err := store.CheckpointsDir()
	if err != nil {
		return nil, err
	}
	return NewCheckpointStore(dir), nil
}

func (s *CheckpointStore) Load(key string) (*Checkpoint, error) {
	if s == nil {
		return nil, nil
	}
	if err := store.ValidateCheckpointKey(key); err != nil {
		return nil, err
	}
	path := filepath.Join(s.dir, key+".json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.ModTime().Before(time.Now().Add(-store.CheckpointTTL)) {
		return nil, nil
	}
	data, err := store.ReadSnapshotFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record checkpointRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, nil
	}
	if record.Version != checkpointFormatVersion || record.Key != key || !record.restoreHistories() {
		return nil, nil
	}
	return &record.Checkpoint, nil
}

func (s *CheckpointStore) Save(cp *Checkpoint) error {
	if s == nil || cp == nil {
		return nil
	}
	release, err := store.AcquireCheckpoint(s.dir, cp.Key)
	if err != nil {
		return err
	}
	defer release()
	if cp.PR != "" && cp.Head != "" && cp.UpdatedAt.IsZero() {
		snap := *cp
		snap.UpdatedAt = time.Now().UTC()
		cp = &snap
	}
	return s.save(context.Background(), cp)
}

func (s *CheckpointStore) save(ctx context.Context, cp *Checkpoint) error {
	if s == nil || cp == nil {
		return nil
	}
	if err := store.ValidateCheckpointKey(cp.Key); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(s.dir, 0o700)
	data, err := marshalCheckpoint(cp)
	if err != nil {
		return err
	}
	return s.writeFile(ctx, cp.Key, cp.Key+".json", append(data, '\n'))
}

func (s *CheckpointStore) writeFile(ctx context.Context, key, name string, data []byte) error {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(s.dir, fmt.Sprintf(".%s.%s.tmp", key, hex.EncodeToString(rnd[:])))
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	target := filepath.Join(s.dir, name)
	if err := state.RenameFile(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func finishKey(pr, head string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(pr)+"\x00"+strings.ToLower(head))))
}

// RecordFinish publishes a revision cutoff before the engine starts its
// asynchronous sweep. A new invocation may acquire its lease before that
// sweep, or even in a different process using the same cache.
func (s *CheckpointStore) RecordFinish(pr, head string, when time.Time) error {
	if s == nil || pr == "" || head == "" {
		return nil
	}
	key := finishKey(pr, head)
	release, err := store.AcquireCheckpoint(s.dir, key)
	if err != nil {
		return err
	}
	defer release()
	return s.recordFinishLocked(key, when)
}

// The caller holds the lease for either a PR revision or a stable input key.
func (s *CheckpointStore) recordFinishLocked(key string, when time.Time) error {
	cutoff, err := s.finishCutoff(key)
	if err != nil || !when.After(cutoff) {
		return err
	}
	return s.writeFile(context.Background(), key, store.CheckpointFinishMarker(key), []byte(when.UTC().Format(time.RFC3339Nano)))
}

func (s *CheckpointStore) finishCutoff(key string) (time.Time, error) {
	data, err := store.ReadSnapshotFile(filepath.Join(s.dir, store.CheckpointFinishMarker(key)))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, string(data))
}

func (s *CheckpointStore) finishedBefore(pr, head string, written time.Time) bool {
	if pr == "" || head == "" {
		return false
	}
	cutoff, err := s.finishCutoff(finishKey(pr, head))
	return err == nil && written.Before(cutoff)
}

func (s *CheckpointStore) Delete(key string) error {
	if s == nil {
		return nil
	}
	release, err := store.AcquireCheckpoint(s.dir, key)
	if err != nil {
		return err
	}
	defer release()
	return store.DeleteCheckpointFiles(s.dir, key)
}

func (s *CheckpointStore) Prune(remove func(pr, head string, modified time.Time) bool) error {
	if s == nil {
		return nil
	}
	return store.PruneCheckpoints(s.dir, remove)
}

func ComputeInputFingerprint(common CommonPrompts, opts Options) string {
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(context.Background(), opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	return computeInputFingerprintWithSnapshot(common, opts, snap)
}

func computeInputFingerprintWithSnapshot(common CommonPrompts, opts Options, snap *checklistSnapshot) string {
	h := sha256.New()
	writePart := func(val string) {
		_, _ = fmt.Fprintf(h, "%d:", len(val))
		_, _ = h.Write([]byte(val))
		_, _ = h.Write([]byte{'\n'})
	}
	// Version the identity separately from the persisted checkpoint layout.
	writePart("v8")
	writeToolContract(writePart)
	if in := opts.Input; in != nil {
		writePart("input")
		if in.FS != nil {
			id := in.FS.Identity()
			if id.External {
				writePart(id.Backend)
				writePart(id.Root)
				writePart(id.Project)
			}
		}
		root := in.MainDir
		if root == "" {
			root = in.RepoDir
		}
		if root != "" {
			root = filepath.Clean(root)
		}
		// RepoDir may be a disposable worktree. MainDir is stable across retries.
		writePart(root)
		writePart(strconv.Itoa(int(in.Mode)))
		writePart(in.Base)
		writePart(in.Head)
		writePart(in.MergeBase)
		writePart(strconv.FormatBool(in.IsFrozen()))
		writePart(strconv.FormatBool(in.Since != "" && in.IncrementalReason != ""))
		writePart(in.Since)
		if in.PR == nil {
			writePart("no-pr")
		} else {
			writePart("pr")
			writePart(strings.ToLower(in.PR.Owner))
			writePart(strings.ToLower(in.PR.Repo))
			writePart(strconv.Itoa(in.PR.Number))
		}
		writeCheckpointDiff(writePart, in.Diff)
		writeCheckpointDiff(writePart, in.Anchor)
	} else {
		writePart("no-input")
	}
	writePart(common.System)
	// A PR description, merge probe, discussion outage or model-dependent
	// folding can change L1/L2 without changing the reviewed snapshot.
	// Bind the templates and rules independently of the rendering budget.
	if in := opts.Input; in != nil {
		writePart(template("context-repo.md"))
		// Keep the original v8 finish key whenever the README adds no context.
		if overview := renderReadme(in.Readme, 4096); overview != "" {
			writePart(overview)
		}
		writePart(template("context-change.md"))
		writePart(strconv.Itoa(len(in.Rules)))
		for _, rule := range in.Rules {
			writePart(rule.Path)
			writePart(rule.Content)
		}
	} else {
		writePart(common.Repository)
		writePart(common.Change)
	}
	hints := common.changeHintsFor(opts.Input)
	turns := opts.ReviewerTurns.Resolved()
	writePart(surveyTaskForOpts(common, opts, snap))
	writePart(planTaskWithHints(opts.Input, hints, opts.Language))
	if snap != nil {
		writePart(snap.canonicalHash)
	} else {
		writePart("")
	}
	writePart(opts.Language)
	writePart(normalizePlan(opts.Plan))
	writePart(strings.ToLower(strings.TrimSpace(opts.Intensity)))
	writePart(strconv.Itoa(turns.FirstReminder))
	writePart(strconv.Itoa(turns.Interval))
	if opts.Input != nil && len(opts.Input.Prior) > 0 {
		writePart(RecheckTask(opts.Input.Prior, opts.Language))
	} else {
		writePart("")
	}
	writePart(template("task-direction.md"))
	writePart(template("format-findings.md"))
	writePart(assessmentInstructions(opts.Language))
	var reviewed []*diff.File
	if opts.Input != nil && opts.Input.Diff != nil {
		reviewed = opts.Input.Diff.Reviewed()
	}
	if eligibleForSinglePassConfig(opts, reviewed) {
		writePart("single-pass")
		writePart(template("task-fastpath.md"))
	}
	if opts.Experiments.Any() {
		writePart("experiments")
		writePart(strconv.FormatBool(opts.Experiments.ConservativeFilter))
		writePart(strconv.FormatBool(opts.Experiments.ReasoningFirst))
		writePart(strconv.Itoa(opts.Experiments.SearchCheckpointRounds))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Hash the structured input before prompt truncation. Length framing preserves
// file and hunk boundaries and hashes line text without normalizing its bytes.
func writeCheckpointDiff(writePart func(string), set *diff.Set) {
	if set == nil {
		writePart("absent")
		return
	}
	writePart(strconv.Itoa(len(set.Files)))
	for _, f := range set.Files {
		if f == nil {
			writePart("absent")
			continue
		}
		writePart("file")
		writePart(f.Path)
		writePart(f.OldPath)
		writePart(string(f.Status))
		writePart(strconv.Itoa(f.Added))
		writePart(strconv.Itoa(f.Deleted))
		writePart(string(f.ExcludedReason))
		writePart(strconv.FormatBool(f.Binary))
		writePart(strconv.FormatBool(f.Generated))
		writePart(strconv.FormatBool(f.Lockfile))
		writePart(strconv.Itoa(len(f.Hunks)))
		for _, h := range f.Hunks {
			if h == nil {
				writePart("absent")
				continue
			}
			writePart("hunk")
			writePart(strconv.Itoa(h.BaseStart))
			writePart(strconv.Itoa(h.BaseCount))
			writePart(strconv.Itoa(h.HeadStart))
			writePart(strconv.Itoa(h.HeadCount))
			writePart(h.Section)
			writePart(strconv.Itoa(len(h.Lines)))
			for _, l := range h.Lines {
				writePart(string(byte(l.Kind)))
				writePart(strconv.Itoa(l.HeadLine))
				writePart(strconv.Itoa(l.BaseLine))
				writePart(strconv.FormatBool(l.NoEOL))
				writePart(l.Text)
			}
		}
	}
}

type freshCheckpointKey struct{}

func freshCheckpointSaved(ctx context.Context) *atomic.Bool {
	saved, _ := ctx.Value(freshCheckpointKey{}).(*atomic.Bool)
	return saved
}

// TrackFreshCheckpoint shares the first successful save across the model
// candidates of one attempt. Never share this state via a CheckpointStore.
func TrackFreshCheckpoint(ctx context.Context) context.Context {
	if freshCheckpointSaved(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, freshCheckpointKey{}, new(atomic.Bool))
}

// FreshCheckpointPending is false for ordinary attempts. A skipped store,
// failed save or interruption during preparation cannot consume --fresh.
func FreshCheckpointPending(ctx context.Context) bool {
	saved := freshCheckpointSaved(ctx)
	return saved != nil && !saved.Load()
}

type checkpointCoordinator struct {
	freshSaved           *atomic.Bool
	outputs              *agent.OutputStore
	retained             map[string]agent.ResultSource
	discussionIncomplete func() bool
	plannerCompacted     bool // This attempt measured a shorter prefix than SurveyMessages.
	logf                 func(format string, args ...any)
	store                *CheckpointStore
	endpoint             string
	saveMu               sync.Mutex
	mu                   sync.Mutex
	cp                   Checkpoint
	dirtySeq             uint64
	persistedSeq         uint64
	closed               bool

	asyncActive bool
	notify      chan struct{}
	stopWriter  chan struct{}
	writerDone  chan struct{}
	stopOnce    sync.Once
}

func writeToolContract(write func(string)) {
	catalog := tools.All(tools.Env{Outputs: &agent.OutputStore{}})
	write("native")
	for _, t := range catalog {
		write(t.Name())
		write(t.Description())
		write(string(t.Schema()))
	}
}

func newCheckpointCoordinator(s *CheckpointStore, key, endpoint string, fresh bool) *checkpointCoordinator {
	if s == nil {
		return nil
	}
	var cp Checkpoint
	if !fresh {
		if loaded, err := s.Load(key); err == nil && loaded != nil {
			cp = *loaded
		}
	}
	if cp.Version != checkpointFormatVersion || cp.Key != key {
		cp = Checkpoint{
			Version: checkpointFormatVersion,
			Key:     key,
		}
	}
	if cp.CompletedReviewers == nil {
		cp.CompletedReviewers = map[string]CompletedReviewer{}
	}
	if cp.InProgressAgents == nil {
		cp.InProgressAgents = map[string]agent.TurnCheckpoint{}
	}
	return &checkpointCoordinator{
		store:    s,
		retained: cp.Outputs,
		endpoint: strings.TrimSpace(endpoint),
		cp:       cp,
	}
}

func (c *checkpointCoordinator) markDirtyLocked() uint64 {
	c.dirtySeq++
	return c.dirtySeq
}

func (c *checkpointCoordinator) snapshotLocked() Checkpoint {
	if c.outputs != nil {
		c.cp.Outputs = c.outputs.Sources()
	}
	if c.discussionIncomplete != nil && c.discussionIncomplete() {
		c.cp.DiscussionIncomplete = true
	}
	c.cp.UpdatedAt = time.Now().UTC()
	snap := c.cp
	snap.CompletedReviewers = maps.Clone(c.cp.CompletedReviewers)
	snap.InProgressAgents = maps.Clone(c.cp.InProgressAgents)
	snap.Outputs = maps.Clone(c.cp.Outputs)
	return snap
}

func (c *checkpointCoordinator) startAsyncWriter() {
	if c == nil || c.store == nil || c.asyncActive {
		return
	}
	c.notify = make(chan struct{}, 1)
	c.stopWriter = make(chan struct{})
	c.writerDone = make(chan struct{})
	c.asyncActive = true
	go c.writerLoop()
}

func (c *checkpointCoordinator) writerLoop() {
	defer close(c.writerDone)
	for {
		select {
		case <-c.notify:
			c.persistLatest()
		case <-c.stopWriter:
			c.persistLatest()
			return
		}
	}
}

func (c *checkpointCoordinator) persistLatest() {
	c.mu.Lock()
	if c.closed || c.dirtySeq <= c.persistedSeq {
		c.mu.Unlock()
		return
	}
	seq := c.dirtySeq
	c.mu.Unlock()
	c.persist(seq)
}

func (c *checkpointCoordinator) persistAsync(targetSeq uint64) {
	if c == nil || c.store == nil {
		return
	}
	if !c.asyncActive {
		c.persist(targetSeq)
		return
	}
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *checkpointCoordinator) flush() {
	if c == nil || c.store == nil {
		return
	}
	c.persistLatest()
}

func (c *checkpointCoordinator) stopAsyncWriter() {
	if c == nil || !c.asyncActive {
		return
	}
	c.stopOnce.Do(func() {
		close(c.stopWriter)
	})
	<-c.writerDone
}

func (c *checkpointCoordinator) closeAsyncWriter() {
	if c == nil {
		return
	}
	if c.asyncActive {
		// writerLoop drains persistLatest once on stopWriter before closing writerDone.
		c.stopAsyncWriter()
		return
	}
	c.stopOnce.Do(func() {
		c.flush()
	})
}

func (c *checkpointCoordinator) persist(targetSeq uint64) {
	if c == nil || c.store == nil {
		return
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	if c.closed || c.persistedSeq >= targetSeq {
		c.mu.Unlock()
		return
	}
	snap := c.snapshotLocked()
	seq := c.dirtySeq
	logf := c.logf
	c.mu.Unlock()

	if err := c.store.save(context.Background(), &snap); err != nil {
		if logf != nil {
			logf("save checkpoint %s: %v", snap.Key, err)
		}
		return
	}

	if c.freshSaved != nil {
		c.freshSaved.Store(true)
	}
	c.mu.Lock()
	if seq > c.persistedSeq {
		c.persistedSeq = seq
	}
	c.retained = snap.Outputs
	c.mu.Unlock()
}

func (c *checkpointCoordinator) retainedOutputs() map[string]agent.ResultSource {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.retained)
}

func (c *checkpointCoordinator) clear() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.closed = true
	clear(c.cp.InProgressAgents)
	key := c.cp.Key
	c.mu.Unlock()
	// Stop any background writer before acquiring saveMu so it cannot deadlock
	// or write a stale snapshot after deletion.
	c.stopAsyncWriter()
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	err := store.DeleteCheckpointFiles(c.store.dir, key)
	if err != nil && c.logf != nil {
		c.logf("delete checkpoint %s: %v", key, err)
	}
	return err
}

func (c *checkpointCoordinator) surveyState(common CommonPrompts, opts Options, toolset []agent.Tool) (agent.Result, AgentReport, bool) {
	if c == nil {
		return agent.Result{}, AgentReport{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cp.SurveyDone {
		return agent.Result{}, AgentReport{}, false
	}
	var msgs []llm.Message
	if c.cp.SurveyEndpoint == c.endpoint && len(c.cp.SurveyMessages) > 0 {
		msgs = agent.CloneMessagesWithCacheMarks(c.cp.SurveyMessages, c.cp.SurveyCache)
	} else {
		summaryText := strings.TrimSpace(c.cp.SurveyText)
		if summaryText == "" {
			return agent.Result{}, AgentReport{}, false
		}
		taskText := c.cp.SurveyTask
		if taskText == "" {
			taskText = opts.surveyTaskText
		}
		msgs = syntheticSurveyHistory(common, taskText, summaryText)
	}
	if len(c.cp.Directions) == 0 {
		msgs, c.plannerCompacted = restoredPlannerHistory(opts, common, toolset, agent.Result{Text: c.cp.SurveyText, Messages: msgs})
		if msgs == nil {
			return agent.Result{}, AgentReport{}, false
		}
	}
	var report AgentReport
	if c.cp.SurveyReport != nil {
		report = *c.cp.SurveyReport
		report.Files = slices.Clone(report.Files)
	} else {
		report = AgentReport{Name: "survey", Kind: "survey"}
	}
	return agent.Result{Text: c.cp.SurveyText, Messages: msgs}, report, true
}

func (c *checkpointCoordinator) recordSurveyDone(res agent.Result, report AgentReport, surveyTaskText string) {
	if c == nil {
		return
	}
	clonedMsgs, marks := agent.CheckpointMessages(res.Messages)
	repCopy := report
	repCopy.Files = slices.Clone(report.Files)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.plannerCompacted = false
	c.cp.SurveyDone = true
	c.cp.SurveyEndpoint = c.endpoint
	c.cp.SurveyTask = surveyTaskText
	c.cp.SurveyText = res.Text
	c.cp.SurveyMessages = clonedMsgs
	c.cp.SurveyCache = marks
	c.cp.SurveyReport = &repCopy
	delete(c.cp.InProgressAgents, "survey")
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

type savedPlan struct {
	directions []Direction
	assessment *finding.Assessment
	report     AgentReport
	cache      plannerCache
}

func (c *checkpointCoordinator) directionsState() *savedPlan {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cp.Directions) == 0 {
		return nil
	}
	dirs := make([]Direction, len(c.cp.Directions))
	for i, d := range c.cp.Directions {
		d.Questions = slices.Clone(d.Questions)
		d.Files = slices.Clone(d.Files)
		dirs[i] = d
	}
	var report AgentReport
	if c.cp.PlannerReport != nil {
		report = *c.cp.PlannerReport
		report.Files = slices.Clone(report.Files)
	} else {
		report = AgentReport{Name: "planner", Kind: "planner"}
	}
	// Preserve the handoff that determined the worker's base history.
	// Older checkpoints default to warm, as before. A different endpoint
	// always receives a synthetic history without the original tool turns.
	cache := plannerCache{warm: !c.cp.PlannerCold && c.cp.SurveyEndpoint == c.endpoint}
	if cache.warm {
		cache.verifiedInput = c.cp.PlannerPrefixInput
		cache.restoredFull = c.cp.PlannerFullHistory
	}
	return &savedPlan{
		directions: dirs, assessment: finding.CloneAssessment(c.cp.Assessment), report: report,
		cache: cache,
	}
}

func (c *checkpointCoordinator) recordDirectionsDone(directions []Direction, assessment *finding.Assessment, report AgentReport, cache plannerCache, full bool) {
	if c == nil || len(directions) == 0 {
		return
	}
	dirs := make([]Direction, len(directions))
	for i, d := range directions {
		d.Questions = slices.Clone(d.Questions)
		d.Files = slices.Clone(d.Files)
		dirs[i] = d
	}
	repCopy := report
	repCopy.Files = slices.Clone(report.Files)
	clonedAssessment := finding.CloneAssessment(assessment)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cp.Directions = dirs
	c.cp.Assessment = clonedAssessment
	c.cp.DecisionChecked = clonedAssessment != nil && clonedAssessment.Verdict == finding.AssessmentNeedsDecision
	c.cp.PlannerReport = &repCopy
	// A different endpoint or a compacted planner prefix cannot establish
	// warmth of the original survey on a later switch back.
	c.cp.PlannerCold = !cache.warm || c.cp.SurveyEndpoint != c.endpoint || c.plannerCompacted
	c.cp.PlannerPrefixInput, c.cp.PlannerFullHistory = 0, nil
	if !c.cp.PlannerCold && cache.verifiedInput > 0 {
		c.cp.PlannerPrefixInput = cache.verifiedInput
		c.cp.PlannerFullHistory = &full
	}
	delete(c.cp.InProgressAgents, "planner")
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

func (c *checkpointCoordinator) reviewerState(key string) (CompletedReviewer, bool) {
	if c == nil {
		return CompletedReviewer{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	done, ok := c.cp.CompletedReviewers[key]
	if !ok {
		return CompletedReviewer{}, false
	}
	done.Candidates = slices.Clone(done.Candidates)
	done.Assessment = finding.CloneAssessment(done.Assessment)
	done.Report.Files = slices.Clone(done.Report.Files)
	return done, true
}

func (c *checkpointCoordinator) recordReviewerDone(key, agentName string, candidates []finding.Candidate, report AgentReport) {
	c.recordReviewerDoneWithAssessment(key, agentName, candidates, nil, report)
}

func (c *checkpointCoordinator) recordReviewerDoneWithAssessment(key, agentName string, candidates []finding.Candidate, assessment *finding.Assessment, report AgentReport) {
	if c == nil {
		return
	}
	repCopy := report
	repCopy.Files = slices.Clone(report.Files)
	completed := CompletedReviewer{
		Candidates: slices.Clone(candidates),
		Assessment: finding.CloneAssessment(assessment),
		Report:     repCopy,
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cp.CompletedReviewers[key] = completed
	delete(c.cp.InProgressAgents, agentName)
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

// Retire terminal attempts, but preserve a near-limit turn on provider
// interruption so a retry can reuse its evidence and billed usage.
func (c *checkpointCoordinator) clearExhaustedProgress(agentName string, err error) {
	var disabled *agent.DisabledToolsError
	if errors.Is(err, agent.ErrTurnLimit) || errors.As(err, &disabled) || errors.Is(err, errIncompleteSurvey) {
		c.clearInProgressAgent(agentName)
		return
	}
	if agentName == "planner" {
		switch classifyFailure(err) {
		case store.FailureFormat, store.FailureTurnLimit, store.FailureBudget:
			c.clearInProgressAgent(agentName)
		}
	}
}

func (c *checkpointCoordinator) clearInProgressAgent(agentName string) {
	if c == nil || agentName == "" {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if _, ok := c.cp.InProgressAgents[agentName]; !ok {
		c.mu.Unlock()
		return
	}
	delete(c.cp.InProgressAgents, agentName)
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

func (c *checkpointCoordinator) recheckState() ([]finding.Recheck, AgentReport, bool) {
	if c == nil {
		return nil, AgentReport{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cp.RecheckDone {
		return nil, AgentReport{}, false
	}
	var report AgentReport
	if c.cp.RecheckReport != nil {
		report = *c.cp.RecheckReport
		report.Files = slices.Clone(report.Files)
	} else {
		report = AgentReport{Name: "recheck", Kind: "recheck"}
	}
	return slices.Clone(c.cp.Rechecks), report, true
}

func (c *checkpointCoordinator) recordRecheckDone(rechecks []finding.Recheck, report AgentReport) {
	if c == nil {
		return
	}
	repCopy := report
	repCopy.Files = slices.Clone(report.Files)
	clonedRechecks := slices.Clone(rechecks)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.cp.RecheckValidationVersion = recheckValidationVersion
	c.cp.RecheckDone = true
	c.cp.Rechecks = clonedRechecks
	c.cp.RecheckReport = &repCopy
	delete(c.cp.InProgressAgents, "recheck")
	seq := c.markDirtyLocked()
	c.mu.Unlock()
	c.persist(seq)
}

func (c *checkpointCoordinator) inProgressEndpoint(agentName string) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.TrimSpace(c.cp.InProgressAgents[agentName].Model)
}

func (c *checkpointCoordinator) hasMultiStageState() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cp.SurveyDone || len(c.cp.Directions) > 0 {
		return true
	}
	for name := range c.cp.InProgressAgents {
		if name == "survey" || name == "planner" {
			return true
		}
		if strings.HasPrefix(name, "reviewer-d") && name != "reviewer-d1" {
			return true
		}
	}
	for key := range c.cp.CompletedReviewers {
		if key != "d:1" {
			return true
		}
	}
	return false
}
