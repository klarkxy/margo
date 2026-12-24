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
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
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
	DiscussionIncomplete bool      `json:"discussion_incomplete,omitempty"`
	Version              int       `json:"version"`
	Key                  string    `json:"key"`
	UpdatedAt            time.Time `json:"updated_at"`

	SurveyDone     bool          `json:"survey_done,omitempty"`
	SurveyEndpoint string        `json:"survey_endpoint,omitempty"`
	SurveyTask     string        `json:"survey_task,omitempty"`
	SurveyText     string        `json:"survey_text,omitempty"`
	SurveyMessages []llm.Message `json:"survey_messages,omitempty"`
	SurveyCache    [][2]int      `json:"survey_cache,omitempty"`
	SurveyReport   *AgentReport  `json:"survey_report,omitempty"`

	Directions    []Direction         `json:"directions,omitempty"`
	Assessment    *finding.Assessment `json:"assessment,omitempty"`
	PlannerReport *AgentReport        `json:"planner_report,omitempty"`

	CompletedReviewers map[string]CompletedReviewer `json:"completed_reviewers,omitempty"`

	RecheckDone   bool              `json:"recheck_done,omitempty"`
	Rechecks      []finding.Recheck `json:"rechecks,omitempty"`
	RecheckReport *AgentReport      `json:"recheck_report,omitempty"`

	Outputs          map[string]agent.ResultSource   `json:"outputs,omitempty"`
	InProgressAgents map[string]agent.TurnCheckpoint `json:"in_progress_agents,omitempty"`
}

type CheckpointStore struct {
	dir string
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

func validateCheckpointKey(key string) error {
	if len(key) != 64 {
		return fmt.Errorf("invalid checkpoint key %q", key)
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("invalid checkpoint key %q", key)
		}
	}
	return nil
}

func (s *CheckpointStore) Load(key string) (*Checkpoint, error) {
	if s == nil {
		return nil, nil
	}
	if err := validateCheckpointKey(key); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.dir, key+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cp Checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, nil
	}
	if cp.Version != checkpointFormatVersion || cp.Key != key {
		return nil, nil
	}
	return &cp, nil
}

func (s *CheckpointStore) Save(cp *Checkpoint) error {
	return s.save(context.Background(), cp)
}

func (s *CheckpointStore) save(ctx context.Context, cp *Checkpoint) error {
	if s == nil || cp == nil {
		return nil
	}
	if err := validateCheckpointKey(cp.Key); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(s.dir, 0o700)
	data, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(s.dir, fmt.Sprintf(".%s.%s.tmp", cp.Key, hex.EncodeToString(rnd[:])))
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	target := filepath.Join(s.dir, cp.Key+".json")
	if err := state.RenameFile(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (s *CheckpointStore) Delete(key string) error {
	if s == nil {
		return nil
	}
	if err := validateCheckpointKey(key); err != nil {
		return err
	}
	cp, _ := s.Load(key)
	err := os.Remove(filepath.Join(s.dir, key+".json"))
	if err == nil && cp != nil {
		agent.DeleteResults(s.dir, key, cp.Outputs)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func ComputeInputFingerprint(common CommonPrompts, opts Options, groups []plan.Group, fastPath bool) string {
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(context.Background(), opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	return computeInputFingerprintWithSnapshot(common, opts, groups, fastPath, snap)
}

func computeInputFingerprintWithSnapshot(common CommonPrompts, opts Options, groups []plan.Group, fastPath bool, snap *checklistSnapshot) string {
	h := sha256.New()
	writePart := func(val string) {
		_, _ = fmt.Fprintf(h, "%d:", len(val))
		_, _ = h.Write([]byte(val))
		_, _ = h.Write([]byte{'\n'})
	}
	// Version the identity separately from the persisted checkpoint layout.
	writePart("v5")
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
		writePart(in.BaseTip)
		writePart(in.BaseRef)
		writePart(string(in.MergeStatus))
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
	writePart(common.Repository)
	writePart(common.Change)
	hints := common.changeHintsFor(opts.Input)
	writePart(surveyTaskForOpts(common, opts, snap))
	writePart(planTaskWithHints(opts.Input, hints, opts.Language))
	if snap != nil {
		writePart(snap.canonicalHash)
	} else {
		writePart("")
	}
	writePart(opts.Language)
	writePart(opts.Plan)
	writePart(strconv.Itoa(opts.MaxGroups))
	writePart(strconv.FormatBool(fastPath))
	if opts.Input != nil && len(opts.Input.Prior) > 0 {
		writePart(RecheckTask(opts.Input.Prior, opts.Language))
	} else {
		writePart("")
	}
	writePart(template("task-review.md"))
	writePart(template("format-findings.md"))
	writePart(template("format-findings-assessed.md"))
	writePart(assessmentInstructions(opts.Language))
	writePart(strconv.FormatBool(common.FullDiff))
	writePart(strconv.Itoa(len(groups)))
	for _, g := range groups {
		writePart(strconv.Itoa(g.Index))
		paths := g.Paths()
		writePart(strconv.Itoa(len(paths)))
		for _, p := range paths {
			writePart(p)
		}
		writeCheckpointGroupItems(writePart, g.Items)
		checklistsSection := ""
		if snap != nil {
			checklistsSection = snap.RenderReviewSection(paths)
		}
		writePart(reviewTask(g, len(groups), common.FullDiff, false, opts.Language, checklistsSection))
		if len(groups) == 1 && common.FullDiff {
			writePart(reviewTask(g, len(groups), common.FullDiff, true, opts.Language, checklistsSection))
		}
	}
	if opts.Experiments.Any() {
		writePart("experiments")
		writePart(strconv.FormatBool(opts.Experiments.ConservativeFilter))
		writePart(strconv.FormatBool(opts.Experiments.ReasoningFirst))
		writePart(strconv.Itoa(opts.Experiments.SearchCheckpointRounds))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func writeCheckpointGroupItems(writePart func(string), items []plan.Item) {
	type normalizedItem struct {
		path  string
		hunks []int
	}
	norm := make([]normalizedItem, 0, len(items))
	for _, item := range items {
		p := ""
		if item.File != nil {
			p = item.File.Path
		}
		var hunks []int
		if len(item.Hunks) > 0 {
			hunks = slices.Clone(item.Hunks)
			slices.Sort(hunks)
			hunks = slices.Compact(hunks)
		}
		norm = append(norm, normalizedItem{path: p, hunks: hunks})
	}
	slices.SortFunc(norm, func(a, b normalizedItem) int {
		if a.path != b.path {
			return strings.Compare(a.path, b.path)
		}
		return slices.Compare(a.hunks, b.hunks)
	})
	writePart("group-items")
	writePart(strconv.Itoa(len(norm)))
	for _, item := range norm {
		writePart(item.path)
		if len(item.hunks) == 0 {
			writePart("all-hunks")
			continue
		}
		writePart("hunks")
		writePart(strconv.Itoa(len(item.hunks)))
		for _, idx := range item.hunks {
			writePart(strconv.Itoa(idx))
		}
	}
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

type checkpointCoordinator struct {
	outputs              *agent.OutputStore
	retained             map[string]agent.ResultSource
	discussionIncomplete func() bool
	logf                 func(format string, args ...any)
	store                *CheckpointStore
	endpoint             string
	saveMu               sync.Mutex
	mu                   sync.Mutex
	cp                   Checkpoint
	dirtySeq             uint64
	persistedSeq         uint64
	closed               bool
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

func newCheckpointCoordinator(store *CheckpointStore, key, endpoint string, fresh bool) *checkpointCoordinator {
	if store == nil {
		return nil
	}
	if fresh {
		_ = store.Delete(key)
	}
	var cp Checkpoint
	if !fresh {
		if loaded, err := store.Load(key); err == nil && loaded != nil {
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
		store:    store,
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

func (c *checkpointCoordinator) clear() {
	if c == nil {
		return
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	c.closed = true
	clear(c.cp.InProgressAgents)
	key := c.cp.Key
	c.mu.Unlock()
	_ = c.store.Delete(key)
}

func (c *checkpointCoordinator) agentHooks(agentName string, baseHistoryLen int, endpoint string) (*agent.TurnCheckpoint, func(agent.TurnCheckpoint)) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	var resume *agent.TurnCheckpoint
	if existing, ok := c.cp.InProgressAgents[agentName]; ok && existing.ValidFor(strings.TrimSpace(endpoint), baseHistoryLen) {
		copyCP := existing
		copyCP.Messages = agent.CloneMessagesWithCacheMarks(existing.Messages, existing.CacheMarks)
		resume = &copyCP
	}
	c.mu.Unlock()

	onCheckpoint := func(next agent.TurnCheckpoint) {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.cp.InProgressAgents[agentName] = next
		seq := c.markDirtyLocked()
		c.mu.Unlock()
		c.persist(seq)
	}
	return resume, onCheckpoint
}

func (c *checkpointCoordinator) surveyState(common CommonPrompts, surveyTaskText string) (agent.Result, AgentReport, bool) {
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
			taskText = surveyTaskText
		}
		msgs = syntheticSurveyHistory(common, taskText, summaryText)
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
	marks := agent.ExtractCacheMarks(res.Messages)
	repCopy := report
	repCopy.Files = slices.Clone(report.Files)
	clonedMsgs := agent.CloneMessagesWithCacheMarks(res.Messages, marks)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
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

func (c *checkpointCoordinator) directionsState() ([]Direction, *finding.Assessment, AgentReport, bool) {
	if c == nil {
		return nil, nil, AgentReport{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cp.Directions) == 0 {
		return nil, nil, AgentReport{}, false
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
	return dirs, finding.CloneAssessment(c.cp.Assessment), report, true
}

func (c *checkpointCoordinator) recordDirectionsDone(directions []Direction, assessment *finding.Assessment, report AgentReport) {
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
	c.cp.PlannerReport = &repCopy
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

func (c *checkpointCoordinator) recordReviewerDone(key, agentName string, candidates []finding.Candidate, assessment *finding.Assessment, report AgentReport) {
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
