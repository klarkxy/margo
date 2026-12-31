package review

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
)

const (
	MetricsSchemaVersion = "margo.metrics/v1"

	cacheDropMinPrevTokens = 500
	cacheDropMinLostTokens = 256
	cacheDropRetainRatio   = 0.70
	narrowReadSpanLines    = 40
)

// RunMetricsInit supplies immutable run-level context when creating a
// MetricsCollector.
type RunMetricsInit struct {
	FS            *perf.FSStats
	Mode          string
	DiffBytes     int
	ReviewedLines int
	ContextWindow int
}

// AgentMeta identifies an agent registered with a MetricsCollector.
type AgentMeta struct {
	Name        string
	Kind        string // "survey", "planner", "reviewer", "recheck", "filter"
	Model       string
	Effort      string
	Spilled     bool
	DirectionID string // optional, e.g. "d:1" for direction reviewer 1
}

// CacheDrop records a significant drop in KV prompt-cache reuse on a turn and
// attributes its likely cause.
type CacheDrop struct {
	Turn               int      `json:"turn"`
	PrevPromptTokens   int      `json:"prev_prompt_tokens"`
	CacheRead          int      `json:"cache_read"`
	UncachedInput      int      `json:"uncached_input"`
	GapMs              int64    `json:"gap_ms"`
	IdleGapMs          int64    `json:"idle_gap_ms"`
	Cause              string   `json:"cause"`
	WirePrefixChanged  *bool    `json:"wire_prefix_changed,omitempty"`
	WireControlChanged *bool    `json:"wire_control_changed,omitempty"`
	WirePrefixDrift    string   `json:"wire_prefix_drift,omitempty"`
	WireControlDiff    []string `json:"wire_control_diff,omitempty"`
}

// AgentMetrics holds compact per-agent telemetry persisted in metrics.json.
type AgentMetrics struct {
	Name                 string      `json:"name"`
	Kind                 string      `json:"kind"`
	Model                string      `json:"model,omitempty"`
	Effort               string      `json:"effort,omitempty"`
	Spilled              bool        `json:"spilled,omitempty"`
	Turns                int         `json:"turns"`
	ZeroUsageTurns       int         `json:"zero_usage_turns"`
	MaxPromptTokens      int         `json:"max_prompt_tokens"`
	Turn1CacheHitRate    float64     `json:"turn1_cache_hit_rate"`
	Turn1UsageMissing    bool        `json:"turn1_usage_missing,omitempty"`
	PromptReuse          PromptReuse `json:"prompt_reuse,omitzero"`
	PlannerOutputs       []string    `json:"planner_outputs,omitempty"`
	CacheDrops           []CacheDrop `json:"cache_drops,omitempty"`
	WireSystemToolsHash  string      `json:"wire_system_tools_hash,omitempty"`
	WireSharedPrefixHash string      `json:"wire_shared_prefix_hash,omitempty"`
	WireControlHash      string      `json:"wire_control_hash,omitempty"`
	WirePrefixDrifts     int         `json:"wire_prefix_drifts,omitempty"`
	WireControlDrifts    int         `json:"wire_control_drifts,omitempty"`
	QueuedMs             int64       `json:"queued_ms"`
	TTFTMs               int64       `json:"ttft_ms"`
	ActiveMs             int64       `json:"active_ms"`
	ToolMs               int64       `json:"tool_ms"`
	MaxIdleGapMs         int64       `json:"max_idle_gap_ms,omitempty"`
	ToolCallsPerTurnAvg  float64     `json:"tool_calls_per_turn_avg"`
	ReadSpanLE40         int         `json:"read_span_le_40"`
	ReadTotal            int         `json:"read_total"`
	RangeSwapCount       int         `json:"range_swap_count"`
	GrepZeroMatch        int         `json:"grep_zero_match"`
	GrepTotal            int         `json:"grep_total"`
	SameAgentRereadFiles int         `json:"same_agent_reread_files"`
	DedupHits            int         `json:"dedup_hits"`

	Stream agent.StreamMetrics `json:"stream,omitzero"`
}

// SeverityCounts breaks down kept findings by canonical severity.
type SeverityCounts struct {
	Total    int `json:"total"`
	Critical int `json:"critical"`
	Error    int `json:"error"`
	Warning  int `json:"warning"`
	Info     int `json:"info"`
}

// DirectionMetrics summarizes one direction reviewer's cost and output quality.
type DirectionMetrics struct {
	DirectionID     string         `json:"direction_id"`
	Name            string         `json:"name"`
	Focus           string         `json:"focus,omitempty"`
	Turns           int            `json:"turns"`
	DurationMs      int64          `json:"duration_ms"`
	Usage           llm.Usage      `json:"usage"`
	CandidatesCount int            `json:"candidates_count"`
	KeptFindings    SeverityCounts `json:"kept_findings"`
}

// RunMetrics is the compact telemetry artifact written to metrics.json.
type RunMetrics struct {
	FS                    *perf.Filesystem   `json:"fs,omitempty"`
	SchemaVersion         string             `json:"schema_version"`
	Mode                  string             `json:"mode"`
	DiffBytes             int                `json:"diff_bytes"`
	ReviewedLines         int                `json:"reviewed_lines"`
	ContextWindow         int                `json:"context_window"`
	FailoverWaitMs        int64              `json:"failover_wait_ms"`
	SurveyWallShare       float64            `json:"survey_wall_share"`
	PlannerDurationMs     int64              `json:"planner_duration_ms"`
	PlannerTurn1HitRate   float64            `json:"planner_turn1_hit_rate"`
	StragglerRatio        float64            `json:"straggler_ratio"`
	CrossAgentRereadFiles int                `json:"cross_agent_reread_files"`
	SurveyWasteEstTokens  int                `json:"survey_waste_est_tokens"`
	Agents                []AgentMetrics     `json:"agents"`
	Directions            []DirectionMetrics `json:"directions,omitempty"`
}

type directionEntry struct {
	dirID      string
	name       string
	focus      string
	candidates int
	kept       SeverityCounts
	hasStats   bool
	turns      int
	duration   time.Duration
	usage      llm.Usage
}

// MetricsCollector aggregates run-, agent-, and direction-level telemetry
// safely across concurrent review goroutines.
type MetricsCollector struct {
	mu           sync.Mutex
	startedAt    time.Time
	init         RunMetricsInit
	failoverWait time.Duration
	surveyWaste  int

	agentOrder []*AgentMetricsCollector
	agentsByID map[string]*AgentMetricsCollector

	dirOrder []*directionEntry
	dirsByID map[string]*directionEntry

	finalized bool
	snapshot  RunMetrics
}

// NewMetricsCollector constructs a new thread-safe telemetry collector.
func NewMetricsCollector(init RunMetricsInit) *MetricsCollector {
	return &MetricsCollector{
		startedAt:  time.Now(),
		init:       init,
		agentsByID: make(map[string]*AgentMetricsCollector),
		dirsByID:   make(map[string]*directionEntry),
	}
}

// RecordFailoverWait accumulates wall time spent waiting on model failover.
func (c *MetricsCollector) RecordFailoverWait(d time.Duration) {
	if c == nil || d <= 0 {
		return
	}
	c.mu.Lock()
	c.failoverWait += d
	c.mu.Unlock()
}

// AgentObserver registers (or retrieves) a per-agent observer that implements
// agent.Observer and feeds directly into this MetricsCollector.
func (c *MetricsCollector) AgentObserver(meta AgentMeta) *AgentMetricsCollector {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.agentsByID[meta.Name]; ok && meta.Name != "" {
		existing.updateMeta(meta)
		return existing
	}
	obs := &AgentMetricsCollector{
		meta:           meta,
		readPathCounts: make(map[string]int),
	}
	c.agentOrder = append(c.agentOrder, obs)
	if meta.Name != "" {
		c.agentsByID[meta.Name] = obs
	}
	return obs
}

// RecordSurveyMessages estimates removable token waste in Survey's transcript:
// historical reasoning blocks, 0-match greps, errored tool turns, and
// superseded or duplicate reads.
func (c *MetricsCollector) RecordSurveyMessages(msgs []llm.Message) {
	if c == nil {
		return
	}
	waste := estimateSurveyWasteTokens(msgs)
	c.mu.Lock()
	c.surveyWaste = waste
	c.mu.Unlock()
}

// RecordDirectionResult records per-direction candidate and kept-finding counts.
func (c *MetricsCollector) RecordDirectionResult(dirID, name, focus string, candidates int, kept []finding.Finding) {
	if c == nil || strings.TrimSpace(dirID) == "" {
		return
	}
	counts := countBySeverity(kept)
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.ensureDirectionLocked(dirID)
	entry.name = name
	entry.focus = focus
	entry.candidates = candidates
	entry.kept = counts
}

// RecordDirectionStats records explicit turns, duration, and usage for a
// direction (useful when a direction was restored from a checkpoint without
// live OnTurn events).
func (c *MetricsCollector) RecordDirectionStats(dirID string, turns int, duration time.Duration, usage llm.Usage) {
	if c == nil || strings.TrimSpace(dirID) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.ensureDirectionLocked(dirID)
	entry.hasStats = true
	entry.turns = turns
	entry.duration = duration
	entry.usage = usage
}

func (c *MetricsCollector) ensureDirectionLocked(dirID string) *directionEntry {
	if existing, ok := c.dirsByID[dirID]; ok {
		return existing
	}
	entry := &directionEntry{dirID: dirID}
	c.dirOrder = append(c.dirOrder, entry)
	c.dirsByID[dirID] = entry
	return entry
}

// Finalize computes all run-level aggregations and returns an immutable
// RunMetrics snapshot.
func (c *MetricsCollector) Finalize(totalWall time.Duration) RunMetrics {
	if c == nil {
		return RunMetrics{SchemaVersion: MetricsSchemaVersion}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if totalWall < 0 {
		totalWall = 0
	}

	out := RunMetrics{
		FS:                   c.init.FS.Snapshot(),
		SchemaVersion:        MetricsSchemaVersion,
		Mode:                 c.init.Mode,
		DiffBytes:            c.init.DiffBytes,
		ReviewedLines:        c.init.ReviewedLines,
		ContextWindow:        c.init.ContextWindow,
		FailoverWaitMs:       durationToMs(c.failoverWait),
		SurveyWasteEstTokens: c.surveyWaste,
		Agents:               make([]AgentMetrics, 0, len(c.agentOrder)),
	}

	fileReaders := make(map[string]int) // readKey -> number of distinct agents that read it
	var surveyDur time.Duration
	var plannerDur time.Duration
	var plannerTurn1Hit float64
	var reviewerDurs []time.Duration

	agentByDirID := make(map[string]agentSnapshot)
	agentByName := make(map[string]agentSnapshot)

	for _, obs := range c.agentOrder {
		snap := obs.snapshot()
		out.Agents = append(out.Agents, snap.metrics)
		if snap.metrics.Name != "" {
			agentByName[snap.metrics.Name] = snap
		}
		if snap.dirID != "" {
			agentByDirID[snap.dirID] = snap
		}
		for key := range snap.readKeys {
			fileReaders[key]++
		}
		switch snap.metrics.Kind {
		case "survey":
			surveyDur += snap.activeDuration
		case "planner":
			plannerDur += snap.activeDuration
			plannerTurn1Hit = snap.metrics.Turn1CacheHitRate
		case "reviewer":
			if snap.activeDuration > 0 {
				reviewerDurs = append(reviewerDurs, snap.activeDuration)
			}
		}
	}

	if totalWall > 0 && surveyDur > 0 {
		share := float64(surveyDur) / float64(totalWall)
		if share > 1 {
			share = 1
		}
		out.SurveyWallShare = share
	}
	out.PlannerDurationMs = durationToMs(plannerDur)
	out.PlannerTurn1HitRate = plannerTurn1Hit
	out.StragglerRatio = computeStragglerRatio(reviewerDurs)

	crossRereads := 0
	for _, count := range fileReaders {
		if count >= 2 {
			crossRereads++
		}
	}
	out.CrossAgentRereadFiles = crossRereads

	if len(c.dirOrder) > 0 {
		out.Directions = make([]DirectionMetrics, 0, len(c.dirOrder))
		for _, d := range c.dirOrder {
			dm := DirectionMetrics{
				DirectionID:     d.dirID,
				Name:            d.name,
				Focus:           d.focus,
				CandidatesCount: d.candidates,
				KeptFindings:    d.kept,
			}
			if snap, ok := lookupDirectionAgent(d.dirID, agentByDirID, agentByName); ok {
				dm.Turns = snap.metrics.Turns
				dm.DurationMs = snap.metrics.ActiveMs
				dm.Usage = snap.usage
			}
			if d.hasStats {
				if dm.Turns == 0 {
					dm.Turns = d.turns
				}
				if dm.DurationMs == 0 {
					dm.DurationMs = durationToMs(d.duration)
				}
				// Completed turn observations exclude failed stream attempts.
				// The agent's billed total includes both.
				if d.usage != (llm.Usage{}) {
					dm.Usage = d.usage
				}
			}
			out.Directions = append(out.Directions, dm)
		}
	}

	c.snapshot = out
	c.finalized = true
	return out
}

// WriteTo writes metrics.json into art (always written, not gated by Debug).
// If Finalize has not been called yet, WriteTo finalizes using elapsed time
// since NewMetricsCollector.
func (c *MetricsCollector) WriteTo(art *Artifacts) error {
	if c == nil || art == nil {
		return nil
	}
	c.mu.Lock()
	alreadyFinalized := c.finalized
	m := c.snapshot
	started := c.startedAt
	c.mu.Unlock()

	if !alreadyFinalized {
		m = c.Finalize(time.Since(started))
	}
	return art.WriteJSON("metrics.json", m)
}

func lookupDirectionAgent(dirID string, byDirID, byName map[string]agentSnapshot) (agentSnapshot, bool) {
	if snap, ok := byDirID[dirID]; ok {
		return snap, true
	}
	if num, ok := strings.CutPrefix(dirID, "d:"); ok && num != "" {
		if snap, ok := byName["reviewer-d"+num]; ok {
			return snap, true
		}
	}
	return agentSnapshot{}, false
}

// AgentMetricsCollector records per-turn and lifecycle telemetry for one agent.
// It implements agent.Observer.
type AgentMetricsCollector struct {
	mu   sync.Mutex
	meta AgentMeta

	turns             int
	zeroUsageTurns    int
	maxPromptTokens   int
	turn1Recorded     bool
	turn1CacheHitRate float64
	turn1UsageMissing bool
	promptReuse       promptReuseTracker
	plannerOutputs    []string
	cacheDrops        []CacheDrop
	stream            agent.StreamMetrics

	prevReportedPrompt int
	prevTimestamp      time.Time
	prevDoneTimestamp  time.Time
	maxIdleGap         time.Duration
	pendingCause       string

	firstWireFP        *llm.WireFingerprint
	prevWireFP         *llm.WireFingerprint
	prevReportedWireFP *llm.WireFingerprint
	wirePrefixDrifts   int
	wireControlDrifts  int

	queuedWait     time.Duration
	ttft           time.Duration
	hasTTFT        bool
	activeSum      time.Duration
	wallDuration   time.Duration
	toolSum        time.Duration
	usage          llm.Usage
	totalToolCalls int
	readSpanLE40   int
	readTotal      int
	rangeSwapCount int
	grepZeroMatch  int
	grepTotal      int
	dedupHits      int
	readPathCounts map[string]int
}

var _ agent.Observer = (*AgentMetricsCollector)(nil)
var _ agent.StreamObserver = (*AgentMetricsCollector)(nil)

func (a *AgentMetricsCollector) OnStreamMetrics(m agent.StreamMetrics) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.stream.Add(m)
	a.mu.Unlock()
}

func (a *AgentMetricsCollector) updateMeta(meta AgentMeta) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if meta.Kind != "" {
		a.meta.Kind = meta.Kind
	}
	if meta.Model != "" {
		a.meta.Model = meta.Model
	}
	if meta.Effort != "" {
		a.meta.Effort = meta.Effort
	}
	if meta.Spilled {
		a.meta.Spilled = true
	}
	if meta.DirectionID != "" {
		a.meta.DirectionID = meta.DirectionID
	}
}

// SetModel updates the resolved model, effort, and spill status once a worker
// slot has been acquired.
func (a *AgentMetricsCollector) SetModel(model, effort string, spilled bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.meta.Model = model
	a.meta.Effort = effort
	a.meta.Spilled = spilled
	a.mu.Unlock()
}

// RecordQueueWait adds worker-pool or launch-gate queue latency for this agent.
func (a *AgentMetricsCollector) RecordQueueWait(d time.Duration) {
	if a == nil || d <= 0 {
		return
	}
	a.mu.Lock()
	a.queuedWait += d
	a.mu.Unlock()
}

// RecordTiming records the overall active wall-clock span of this agent.
func (a *AgentMetricsCollector) RecordTiming(start, end time.Time) {
	if a == nil || start.IsZero() || end.IsZero() || !end.After(start) {
		return
	}
	a.mu.Lock()
	a.wallDuration = end.Sub(start)
	a.mu.Unlock()
}

// AddTiming accumulates active wall-clock duration across in-pass worker retries.
func (a *AgentMetricsCollector) AddTiming(start, end time.Time) {
	if a == nil || start.IsZero() || end.IsZero() || !end.After(start) {
		return
	}
	a.mu.Lock()
	a.wallDuration += end.Sub(start)
	a.mu.Unlock()
}

// OnTurn records telemetry from a single completed agent turn.
func (a *AgentMetricsCollector) OnTurn(ev agent.TurnEvent) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	a.turns++
	if a.meta.Kind == "planner" && ev.FinalIssue != "" {
		a.plannerOutputs = append(a.plannerOutputs, ev.FinalIssue)
	}
	turnNum := ev.Turn
	if turnNum <= 0 {
		turnNum = a.turns
	}

	if ev.QueuedWait > 0 {
		a.queuedWait += ev.QueuedWait
	}
	if !a.hasTTFT && ev.TTFT > 0 {
		a.ttft = ev.TTFT
		a.hasTTFT = true
	}
	if ev.ActiveDuration > 0 {
		a.activeSum += ev.ActiveDuration
	}
	if ev.ToolDuration > 0 {
		a.toolSum += ev.ToolDuration
	} else {
		for _, tc := range ev.ToolCalls {
			if tc.Duration > 0 {
				a.toolSum += tc.Duration
			}
		}
	}

	a.usage.Add(ev.Usage)
	a.promptReuse.observe(turnNum, ev.Usage)

	reportedPrompt := ev.PromptTokens
	if reportedPrompt <= 0 {
		reportedPrompt = ev.Usage.UncachedInput + ev.Usage.CacheRead + ev.Usage.CacheWrite
	}
	effectivePrompt := reportedPrompt
	if reportedPrompt <= 0 {
		a.zeroUsageTurns++
		effectivePrompt = ev.EstimatedPromptTokens
	}
	if effectivePrompt > a.maxPromptTokens {
		a.maxPromptTokens = effectivePrompt
	}

	if !a.turn1Recorded && (ev.Turn == 1 || (ev.Turn == 0 && a.turns == 1)) {
		a.turn1Recorded = true
		if reportedPrompt > 0 {
			a.turn1CacheHitRate = float64(ev.Usage.CacheRead) / float64(reportedPrompt)
		} else {
			a.turn1UsageMissing = true
		}
	}

	var idleGap time.Duration
	hasIdleGap := false
	if !a.prevDoneTimestamp.IsZero() && !ev.RequestStart.IsZero() {
		hasIdleGap = true
		if ev.RequestStart.After(a.prevDoneTimestamp) {
			idleGap = ev.RequestStart.Sub(a.prevDoneTimestamp)
		}
		if idleGap > a.maxIdleGap {
			a.maxIdleGap = idleGap
		}
	}

	if ev.WireFingerprint != nil && ev.WireFingerprint.PrefixHash != "" {
		if a.firstWireFP == nil {
			fp := *ev.WireFingerprint
			a.firstWireFP = &fp
		}
		if a.prevWireFP != nil {
			if drift := ev.WireFingerprint.ComparePrev(*a.prevWireFP); drift.Comparable {
				if drift.PrefixChanged {
					a.wirePrefixDrifts++
				}
				if drift.ControlChanged {
					a.wireControlDrifts++
				}
			}
		}
	}

	if a.prevReportedPrompt >= cacheDropMinPrevTokens && reportedPrompt > 0 {
		lost := a.prevReportedPrompt - ev.Usage.CacheRead
		if lost >= cacheDropMinLostTokens && float64(ev.Usage.CacheRead) < cacheDropRetainRatio*float64(a.prevReportedPrompt) {
			cause := "upstream_miss"
			if a.pendingCause != "" {
				cause = normalizeCacheDropCause(a.pendingCause)
			}
			var gapMs int64
			if !a.prevTimestamp.IsZero() && !ev.Timestamp.IsZero() && ev.Timestamp.After(a.prevTimestamp) {
				gapMs = ev.Timestamp.Sub(a.prevTimestamp).Milliseconds()
			}
			var idleGapMs int64
			if hasIdleGap {
				idleGapMs = durationToMs(idleGap)
			}
			drop := CacheDrop{
				Turn:             turnNum,
				PrevPromptTokens: a.prevReportedPrompt,
				CacheRead:        ev.Usage.CacheRead,
				UncachedInput:    ev.Usage.UncachedInput,
				GapMs:            gapMs,
				IdleGapMs:        idleGapMs,
				Cause:            cause,
			}
			if ev.WireFingerprint != nil && a.prevReportedWireFP != nil {
				if drift := ev.WireFingerprint.ComparePrev(*a.prevReportedWireFP); drift.Comparable {
					prefixChanged := drift.PrefixChanged
					controlChanged := drift.ControlChanged
					drop.WirePrefixChanged = &prefixChanged
					drop.WireControlChanged = &controlChanged
					drop.WirePrefixDrift = drift.PrefixDriftScope
					if len(drift.ControlDiff) > 0 {
						drop.WireControlDiff = append([]string(nil), drift.ControlDiff...)
					}
				}
			}
			a.cacheDrops = append(a.cacheDrops, drop)
		}
	}
	if ev.InjectedCause != "" {
		a.pendingCause = ev.InjectedCause
	} else if reportedPrompt > 0 {
		a.pendingCause = ""
	}
	if reportedPrompt > 0 {
		a.prevReportedPrompt = reportedPrompt
	}
	if ev.WireFingerprint != nil && ev.WireFingerprint.PrefixHash != "" {
		fp := *ev.WireFingerprint
		a.prevWireFP = &fp
		if reportedPrompt > 0 {
			a.prevReportedWireFP = &fp
		}
	} else if reportedPrompt > 0 {
		a.prevReportedWireFP = nil
	}
	if !ev.Timestamp.IsZero() {
		a.prevTimestamp = ev.Timestamp
	}
	doneAt := ev.ResponseEnd
	if doneAt.IsZero() {
		doneAt = ev.Timestamp
	}
	if !doneAt.IsZero() {
		a.prevDoneTimestamp = doneAt
	}

	a.totalToolCalls += len(ev.ToolCalls)
	for _, tc := range ev.ToolCalls {
		a.recordToolCallLocked(tc)
	}
}

func (a *AgentMetricsCollector) recordToolCallLocked(tc agent.ToolCallRecord) {
	if tc.Name == "grep" {
		a.grepTotal++
		if tc.ZeroMatch && !tc.IsError {
			a.grepZeroMatch++
		}
		return
	}
	if len(tc.BatchReads) > 0 {
		for _, item := range tc.BatchReads {
			a.readTotal++
			if item.RangeSwapped {
				a.rangeSwapCount++
			}
			if item.DedupHit {
				a.dedupHits++
			}
			if !tc.IsError && !item.IsError {
				if !item.Outline && !item.FullFile && item.Start > 0 && item.End >= item.Start && (item.End-item.Start+1) <= narrowReadSpanLines {
					a.readSpanLE40++
				}
				if !item.Outline && item.Path != "" {
					a.readPathCounts[readFileKey(item.Base, item.Path)]++
				}
			}
		}
		return
	}
	if tc.RangeSwapped {
		a.rangeSwapCount++
	}
	if tc.DedupHit {
		a.dedupHits++
	}
	if isReadToolName(tc.Name) {
		a.readTotal++
		if !tc.IsError {
			if !tc.Outline && !tc.ReadFullFile && tc.ReadStart > 0 && tc.ReadEnd >= tc.ReadStart && (tc.ReadEnd-tc.ReadStart+1) <= narrowReadSpanLines {
				a.readSpanLE40++
			}
			if !tc.Outline && tc.ReadPath != "" {
				a.readPathCounts[readFileKey(tc.Name == "read_base_file", tc.ReadPath)]++
			}
		}
	}
}

type agentSnapshot struct {
	metrics        AgentMetrics
	dirID          string
	activeDuration time.Duration
	usage          llm.Usage
	readKeys       map[string]struct{}
}

func (a *AgentMetricsCollector) snapshot() agentSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()

	activeDur := a.wallDuration
	if activeDur <= 0 {
		activeDur = a.activeSum
	}

	var callsPerTurn float64
	if a.turns > 0 {
		callsPerTurn = float64(a.totalToolCalls) / float64(a.turns)
	}

	sameRereads := 0
	readKeys := make(map[string]struct{}, len(a.readPathCounts))
	for key, count := range a.readPathCounts {
		readKeys[key] = struct{}{}
		if count >= 2 {
			sameRereads++
		}
	}

	var drops []CacheDrop
	if len(a.cacheDrops) > 0 {
		drops = append([]CacheDrop(nil), a.cacheDrops...)
	}

	var wireSysToolsHash, wireSharedPrefixHash, wireControlHash string
	if a.firstWireFP != nil {
		wireSysToolsHash = a.firstWireFP.SystemToolsHash
		wireSharedPrefixHash = a.firstWireFP.SharedPrefixHash()
		wireControlHash = a.firstWireFP.ControlHash
	}

	return agentSnapshot{
		metrics: AgentMetrics{
			Name:                 a.meta.Name,
			Kind:                 a.meta.Kind,
			Model:                a.meta.Model,
			Effort:               a.meta.Effort,
			Spilled:              a.meta.Spilled,
			Turns:                a.turns,
			ZeroUsageTurns:       a.zeroUsageTurns,
			MaxPromptTokens:      a.maxPromptTokens,
			Turn1CacheHitRate:    a.turn1CacheHitRate,
			Turn1UsageMissing:    a.turn1UsageMissing,
			PromptReuse:          a.promptReuse.metrics,
			PlannerOutputs:       append([]string(nil), a.plannerOutputs...),
			CacheDrops:           drops,
			WireSystemToolsHash:  wireSysToolsHash,
			WireSharedPrefixHash: wireSharedPrefixHash,
			WireControlHash:      wireControlHash,
			WirePrefixDrifts:     a.wirePrefixDrifts,
			WireControlDrifts:    a.wireControlDrifts,
			Stream:               a.stream,
			QueuedMs:             durationToMs(a.queuedWait),
			TTFTMs:               durationToMs(a.ttft),
			ActiveMs:             durationToMs(activeDur),
			ToolMs:               durationToMs(a.toolSum),
			MaxIdleGapMs:         durationToMs(a.maxIdleGap),
			ToolCallsPerTurnAvg:  callsPerTurn,
			ReadSpanLE40:         a.readSpanLE40,
			ReadTotal:            a.readTotal,
			RangeSwapCount:       a.rangeSwapCount,
			GrepZeroMatch:        a.grepZeroMatch,
			GrepTotal:            a.grepTotal,
			SameAgentRereadFiles: sameRereads,
			DedupHits:            a.dedupHits,
		},
		dirID:          a.meta.DirectionID,
		activeDuration: activeDur,
		usage:          a.usage,
		readKeys:       readKeys,
	}
}

func isReadToolName(name string) bool {
	return name == "read_file" || name == "read_base_file" || name == "read_files"
}

func readFileKey(base bool, path string) string {
	if base {
		return "base:" + path
	}
	return path
}

func normalizeCacheDropCause(cause string) string {
	c := strings.ToLower(strings.TrimSpace(cause))
	if c == "" {
		return "upstream_miss"
	}
	return c
}

func durationToMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}

func computeStragglerRatio(durs []time.Duration) float64 {
	n := len(durs)
	if n == 0 {
		return 0
	}
	if n == 1 {
		return 1
	}
	sorted := make([]time.Duration, n)
	copy(sorted, durs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var median float64
	if n%2 == 1 {
		median = float64(sorted[n/2])
	} else {
		median = float64(sorted[n/2-1]+sorted[n/2]) / 2.0
	}
	if median <= 0 {
		return 0
	}
	return float64(sorted[n-1]) / median
}

func countBySeverity(findings []finding.Finding) SeverityCounts {
	var counts SeverityCounts
	for _, f := range findings {
		counts.Total++
		switch f.Severity.Canonical() {
		case finding.SeverityCritical:
			counts.Critical++
		case finding.SeverityError:
			counts.Error++
		case finding.SeverityWarning:
			counts.Warning++
		case finding.SeverityInfo:
			counts.Info++
		}
	}
	return counts
}

// estimateMetricsTokens approximates token count for mixed ASCII/code and
// non-ASCII (e.g. CJK) text without external tokenizer dependencies.
func estimateMetricsTokens(s string) int {
	if s == "" {
		return 0
	}
	asciiBytes := 0
	nonASCIIRunes := 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		nonASCIIRunes++
		i += size
	}
	return (asciiBytes+3)/4 + nonASCIIRunes
}

func estimateToolUseTokens(tu *llm.ToolUse) int {
	if tu == nil {
		return 0
	}
	return 8 + estimateMetricsTokens(tu.ID) + estimateMetricsTokens(tu.Name) + estimateMetricsTokens(string(tu.Args))
}

func estimateToolResultTokens(tr *llm.ToolResult) int {
	if tr == nil {
		return 0
	}
	return 8 + estimateMetricsTokens(tr.ToolUseID) + estimateMetricsTokens(tr.Content)
}

func estimateReasoningTokens(r *llm.ReasoningBlock) int {
	if r == nil {
		return 0
	}
	if r.Text != "" {
		return estimateMetricsTokens(r.Text)
	}
	if len(r.Raw) > 0 {
		return estimateMetricsTokens(string(r.Raw))
	}
	if r.EncryptedContent != "" {
		return estimateMetricsTokens(r.EncryptedContent)
	}
	return 0
}

type surveyReadWindow struct {
	key    string
	first  int
	last   int
	tokens int
}

// estimateSurveyWasteTokens estimates tokens removable by deterministic Survey
// slimming: historical reasoning blocks, 0-match greps, errored tool turns,
// dedup receipts, and reads superseded by wider or later reads of the same file.
func estimateSurveyWasteTokens(msgs []llm.Message) int {
	if len(msgs) == 0 {
		return 0
	}
	usesByID := make(map[string]*llm.ToolUse)
	waste := 0
	var readWindows []surveyReadWindow

	for _, msg := range msgs {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartReasoning:
				waste += estimateReasoningTokens(p.Reasoning)
			case llm.PartToolUse:
				if p.ToolUse != nil && p.ToolUse.ID != "" {
					usesByID[p.ToolUse.ID] = p.ToolUse
				}
			case llm.PartToolResult:
				if p.ToolResult == nil {
					continue
				}
				tr := p.ToolResult
				tu := usesByID[tr.ToolUseID]
				if tr.IsError {
					waste += estimateToolUseTokens(tu) + estimateToolResultTokens(tr)
					continue
				}
				if tu == nil {
					continue
				}
				recs := agent.ExtractToolCallRecords([]*llm.ToolUse{tu}, []llm.Part{p}, nil)
				if len(recs) == 0 {
					continue
				}
				rec := recs[0]
				switch tu.Name {
				case "grep":
					if rec.ZeroMatch {
						waste += estimateToolUseTokens(tu) + estimateToolResultTokens(tr)
					}
				case "read_file", "read_base_file":
					callTokens := estimateToolUseTokens(tu) + estimateToolResultTokens(tr)
					if rec.WholeReceipt {
						waste += callTokens
					} else if !rec.Outline && rec.ReadPath != "" && rec.ReadStart > 0 && rec.ReadEnd >= rec.ReadStart {
						readWindows = append(readWindows, surveyReadWindow{
							key:    readFileKey(tu.Name == "read_base_file", rec.ReadPath),
							first:  rec.ReadStart,
							last:   rec.ReadEnd,
							tokens: callTokens,
						})
					}
				case "read_files":
					for _, item := range rec.BatchReads {
						secTokens := (item.ResultBytes + 3) / 4
						if item.IsError || item.WholeReceipt {
							waste += secTokens
						} else if !item.Outline && item.Path != "" && item.Start > 0 && item.End >= item.Start {
							readWindows = append(readWindows, surveyReadWindow{
								key:    readFileKey(item.Base, item.Path),
								first:  item.Start,
								last:   item.End,
								tokens: secTokens,
							})
						}
					}
				}
			}
		}
	}

	superseded := make([]bool, len(readWindows))
	for i, w := range readWindows {
		coveredLater := false
		for j := i + 1; j < len(readWindows); j++ {
			later := readWindows[j]
			if later.key == w.key && later.first <= w.first && w.last <= later.last {
				coveredLater = true
				break
			}
		}
		if coveredLater {
			superseded[i] = true
			continue
		}
		for k := 0; k < i; k++ {
			if superseded[k] {
				continue
			}
			earlier := readWindows[k]
			if earlier.key == w.key && earlier.first <= w.first && w.last <= earlier.last {
				superseded[i] = true
				break
			}
		}
	}
	for i, isWaste := range superseded {
		if isWaste {
			waste += readWindows[i].tokens
		}
	}
	return waste
}

// DirectionIDForIndex formats the canonical direction identifier ("d:1", ...).
func DirectionIDForIndex(index int) string {
	return fmt.Sprintf("d:%d", index)
}
