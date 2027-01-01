package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

type WorkerState string

const (
	WorkerQueued    WorkerState = "queued"
	WorkerRetrying  WorkerState = "retrying"
	WorkerRunning   WorkerState = "running"
	WorkerThinking  WorkerState = "thinking"
	WorkerStreaming WorkerState = "streaming"
	WorkerTool      WorkerState = "tool"
	WorkerDone      WorkerState = "done"
	WorkerFailed    WorkerState = "failed"
	WorkerCanceled  WorkerState = "canceled"
)

func (s WorkerState) Terminal() bool {
	return s == WorkerDone || s == WorkerFailed || s == WorkerCanceled
}

type LiveStreamEntry struct {
	Seq         uint64    `json:"seq"`
	At          time.Time `json:"at"`
	Kind        string    `json:"kind"` // status, turn_start, reasoning, text, tool_start, tool_done, turn_done, done, error
	Turn        int       `json:"turn,omitempty"`
	Text        string    `json:"text,omitempty"`
	Tool        string    `json:"tool,omitempty"`
	ArgsSummary string    `json:"args_summary,omitempty"`
	DurationMs  int64     `json:"duration_ms,omitempty"`
	IsError     bool      `json:"is_error,omitempty"`
	Usage       llm.Usage `json:"usage,omitzero"`
}

type LiveStreamPacket struct {
	Op     string           `json:"op"` // "worker", "add", "append", "truncate_turn", "eof"
	Worker *LiveWorker      `json:"worker,omitempty"`
	Entry  *LiveStreamEntry `json:"entry,omitempty"`
}

type LiveWorker struct {
	PassID       uint64      `json:"pass_id,omitempty"`
	ID           string      `json:"id"`
	AttemptID    string      `json:"attempt_id"`
	PR           string      `json:"pr"`
	Name         string      `json:"name"`
	Kind         string      `json:"kind"`
	Label        string      `json:"label,omitempty"`
	State        WorkerState `json:"state"`
	HomeModel    string      `json:"home_model,omitempty"`
	Model        string      `json:"model,omitempty"`
	Spilled      bool        `json:"spilled,omitempty"`
	Handoff      string      `json:"handoff,omitempty"`
	Turn         int         `json:"turn,omitempty"`
	Retry        int         `json:"retry,omitempty"`
	MaxRetries   int         `json:"max_retries,omitempty"`
	ActiveTools  []string    `json:"active_tools,omitempty"`
	LastActivity string      `json:"last_activity,omitempty"`
	Error        string      `json:"error,omitempty"`
	StartedAt    time.Time   `json:"started_at"`
	SlotAt       time.Time   `json:"slot_at,omitempty,omitzero"`
	UpdatedAt    time.Time   `json:"updated_at"`
	FinishedAt   time.Time   `json:"finished_at,omitempty,omitzero"`
	Usage        *llm.Usage  `json:"usage,omitempty"`
	EventCount   uint64      `json:"event_count"`
}

const (
	liveWorkerMaxEvents     = 250
	liveWorkerMaxBytes      = 64 << 10
	liveDeltaBlockMaxBytes  = 2048
	liveSingleEntryMaxBytes = 4096
	liveFinishedRetention   = 90 * time.Second
	liveMaxFinishedRetained = 32
	liveSubscriberBuffer    = 128
)

type liveWorkerRecord struct {
	meta        LiveWorker
	activeTools map[string]string // toolID -> toolName
	entries     []LiveStreamEntry
	tail        strings.Builder // append-only backing for the current text block
	totalBytes  int
	nextSeq     uint64
	subs        map[uint64]chan LiveStreamPacket
	activeSubs  int
	nextSubID   uint64
}

func (r *liveWorkerRecord) snapshotLocked() LiveWorker {
	cp := r.meta
	if len(r.activeTools) > 0 {
		tools := make([]string, 0, len(r.activeTools))
		for _, name := range r.activeTools {
			tools = append(tools, name)
		}
		slices.Sort(tools)
		cp.ActiveTools = tools
	}
	if r.meta.Usage != nil {
		u := *r.meta.Usage
		cp.Usage = &u
	}
	return cp
}

func (r *liveWorkerRecord) broadcastLocked(pkt LiveStreamPacket) {
	for _, ch := range r.subs {
		select {
		case ch <- pkt:
		default:
		}
	}
}

func (r *liveWorkerRecord) trimLocked() {
	for len(r.entries) > liveWorkerMaxEvents || (len(r.entries) > 1 && r.totalBytes > liveWorkerMaxBytes) {
		removed := r.entries[0]
		r.entries[0] = LiveStreamEntry{}
		r.entries = r.entries[1:]
		r.totalBytes -= len(removed.Text) + len(removed.ArgsSummary)
		if r.totalBytes < 0 {
			r.totalBytes = 0
		}
	}
}

func clampUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (r *liveWorkerRecord) addEntryLocked(entry LiveStreamEntry) {
	r.tail.Reset()
	if len(entry.Text) > liveSingleEntryMaxBytes {
		entry.Text = clampUTF8Bytes(entry.Text, liveSingleEntryMaxBytes-3) + "..."
	}
	r.nextSeq++
	entry.Seq = r.nextSeq
	r.meta.EventCount = r.nextSeq
	r.entries = append(r.entries, entry)
	r.totalBytes += len(entry.Text) + len(entry.ArgsSummary)
	r.trimLocked()
	if len(r.subs) != 0 {
		e := entry
		r.broadcastLocked(LiveStreamPacket{Op: "add", Entry: &e})
	}
}

func (r *liveWorkerRecord) appendDeltaLocked(kind string, turn int, delta string, at time.Time) {
	large := len(delta) > liveWorkerMaxBytes
	for len(delta) > 0 {
		chunk := clampUTF8Bytes(delta, liveDeltaBlockMaxBytes)
		if len(chunk) == 0 {
			_, n := utf8.DecodeRuneInString(delta)
			chunk = delta[:n]
		}
		delta = delta[len(chunk):]
		if large {
			// A retained tail must not keep an entire oversized event alive.
			chunk = strings.Clone(chunk)
		}
		if n := len(r.entries); n > 0 {
			last := &r.entries[n-1]
			if last.Kind == kind && last.Turn == turn && len(last.Text)+len(chunk) <= liveDeltaBlockMaxBytes {
				// Published replay strings remain immutable as this builder
				// grows. A new entry or a retry starts a fresh buffer.
				if r.tail.Len() == 0 {
					r.tail.Grow(liveDeltaBlockMaxBytes)
					r.tail.WriteString(last.Text)
				}
				r.tail.WriteString(chunk)
				last.Text = r.tail.String()
				last.At = at
				r.totalBytes += len(chunk)
				r.trimLocked()
				if len(r.subs) == 0 {
					continue
				}
				e := LiveStreamEntry{
					Seq:  last.Seq,
					At:   at,
					Kind: kind,
					Turn: turn,
					Text: chunk,
				}
				r.broadcastLocked(LiveStreamPacket{Op: "append", Entry: &e})
				continue
			}
		}
		r.addEntryLocked(LiveStreamEntry{
			At:   at,
			Kind: kind,
			Turn: turn,
			Text: chunk,
		})
	}
}

func (r *liveWorkerRecord) discardTurnStreamTailLocked(turn int) {
	r.tail.Reset()
	for len(r.entries) > 0 {
		last := r.entries[len(r.entries)-1]
		if last.Turn != turn || (last.Kind != "reasoning" && last.Kind != "text") {
			break
		}
		r.entries[len(r.entries)-1] = LiveStreamEntry{}
		r.entries = r.entries[:len(r.entries)-1]
		r.totalBytes -= len(last.Text) + len(last.ArgsSummary)
		if r.totalBytes < 0 {
			r.totalBytes = 0
		}
	}
}

type LiveTracker struct {
	mu      sync.Mutex
	workers map[string]*liveWorkerRecord
	plans   map[string][]LiveDirection
	now     func() time.Time
	seq     uint64
}

func NewLiveTracker() *LiveTracker {
	return &LiveTracker{
		workers: map[string]*liveWorkerRecord{},
		plans:   map[string][]LiveDirection{},
		now:     time.Now,
	}
}

func (t *LiveTracker) clock() time.Time {
	if t != nil && t.now != nil {
		return t.now()
	}
	return time.Now()
}

type LiveWorkerHandle struct {
	tracker *LiveTracker
	id      string
}

func (t *LiveTracker) StartWorker(attemptID, pr, name, kind, label, homeModel string) *LiveWorkerHandle {
	if t == nil {
		return nil
	}
	now := t.clock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	t.seq++
	id := fmt.Sprintf("%s:%s", attemptID, name)
	if attemptID == "" {
		id = fmt.Sprintf("w%d:%s", t.seq, name)
	}
	if _, exists := t.workers[id]; exists {
		id = fmt.Sprintf("%s#%d", id, t.seq)
	}
	rec := &liveWorkerRecord{
		meta: LiveWorker{
			ID:           id,
			AttemptID:    attemptID,
			PR:           pr,
			Name:         name,
			Kind:         kind,
			Label:        label,
			State:        WorkerQueued,
			HomeModel:    homeModel,
			Model:        homeModel,
			LastActivity: "waiting for worker slot",
			StartedAt:    now,
			UpdatedAt:    now,
		},
		activeTools: map[string]string{},
		subs:        map[uint64]chan LiveStreamPacket{},
	}
	if plan := t.plans[attemptID]; kind == "reviewer" && len(plan) > 0 {
		rec.meta.PassID = plan[0].PassID
	}
	rec.addEntryLocked(LiveStreamEntry{
		At:   now,
		Kind: "status",
		Text: fmt.Sprintf("queued for model slot (%s)", homeModel),
	})
	t.workers[id] = rec
	return &LiveWorkerHandle{tracker: t, id: id}
}

func (h *LiveWorkerHandle) SlotAcquired(model string, spilled bool) {
	if h == nil || h.tracker == nil {
		return
	}
	now := h.tracker.clock()
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	rec := h.tracker.workers[h.id]
	if rec == nil || rec.meta.State.Terminal() {
		return
	}
	rec.meta.State = WorkerRunning
	if model != "" {
		rec.meta.Model = model
	}
	rec.meta.Handoff = ""
	rec.meta.Spilled = spilled
	rec.meta.SlotAt = now
	rec.meta.UpdatedAt = now
	msg := fmt.Sprintf("slot acquired on %s", rec.meta.Model)
	if spilled {
		msg += " (overflow)"
	}
	if rec.meta.Retry > 0 && rec.meta.MaxRetries > 0 {
		msg += fmt.Sprintf(" (retry %d/%d)", rec.meta.Retry, rec.meta.MaxRetries)
	}
	rec.meta.LastActivity = msg
	rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "status", Text: msg})
	snap := rec.snapshotLocked()
	rec.broadcastLocked(LiveStreamPacket{Op: "worker", Worker: &snap})
}

func (h *LiveWorkerHandle) Retrying(attempt, maxRetries int, delay time.Duration, err error) {
	if h == nil || h.tracker == nil {
		return
	}
	now := h.tracker.clock()
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	rec := h.tracker.workers[h.id]
	if rec == nil || rec.meta.State.Terminal() {
		return
	}
	clear(rec.activeTools)
	rec.meta.State = WorkerRetrying
	rec.meta.Retry = attempt
	rec.meta.MaxRetries = maxRetries
	rec.meta.Error = ""
	rec.meta.UpdatedAt = now
	msg := fmt.Sprintf("retry %d/%d", attempt, maxRetries)
	if delay > 0 {
		rounded := delay.Round(time.Second)
		if rounded <= 0 {
			rounded = delay.Round(time.Millisecond)
		}
		msg += " in " + rounded.String()
	}
	if err != nil {
		if reason := firstLiveLine(llm.SanitizeErrorText(err.Error())); reason != "" {
			msg += ": " + reason
		}
	}
	rec.meta.LastActivity = msg
	rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "status", Turn: rec.meta.Turn, Text: msg})
	snap := rec.snapshotLocked()
	rec.broadcastLocked(LiveStreamPacket{Op: "worker", Worker: &snap})
}

func (h *LiveWorkerHandle) Requeued(attempt, maxRetries int, homeModel string) {
	if h == nil || h.tracker == nil {
		return
	}
	now := h.tracker.clock()
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	rec := h.tracker.workers[h.id]
	if rec == nil || rec.meta.State.Terminal() {
		return
	}
	clear(rec.activeTools)
	rec.meta.State = WorkerQueued
	rec.meta.Retry = attempt
	rec.meta.MaxRetries = maxRetries
	rec.meta.Error = ""
	rec.meta.UpdatedAt = now
	msg := fmt.Sprintf("queued for model slot (%s) (retry %d/%d)", homeModel, attempt, maxRetries)
	rec.meta.LastActivity = fmt.Sprintf("waiting for worker slot (retry %d/%d)", attempt, maxRetries)
	rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "status", Turn: rec.meta.Turn, Text: msg})
	snap := rec.snapshotLocked()
	rec.broadcastLocked(LiveStreamPacket{Op: "worker", Worker: &snap})
}

func (h *LiveWorkerHandle) OnAgentEvent(ev agent.LiveEvent) {
	if h == nil || h.tracker == nil {
		return
	}
	now := h.tracker.clock()
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	rec := h.tracker.workers[h.id]
	if rec == nil || rec.meta.State.Terminal() {
		return
	}
	rec.meta.UpdatedAt = now
	if ev.Turn > 0 {
		rec.meta.Turn = ev.Turn
	}
	metaChanged := false
	switch ev.Kind {
	case agent.LiveEventHandoff:
		rec.meta.Handoff = ev.Text
		metaChanged = true
	case agent.LiveEventTurnStart:
		if rec.meta.State != WorkerThinking {
			rec.meta.State = WorkerThinking
			metaChanged = true
		}
		rec.meta.LastActivity = fmt.Sprintf("turn %d", ev.Turn)
		metaChanged = true
		rec.addEntryLocked(LiveStreamEntry{
			At:   now,
			Kind: "turn_start",
			Turn: ev.Turn,
		})
	case agent.LiveEventTurnRetry:
		rec.discardTurnStreamTailLocked(ev.Turn)
		rec.broadcastLocked(LiveStreamPacket{
			Op:    "truncate_turn",
			Entry: &LiveStreamEntry{Turn: ev.Turn},
		})
		rec.meta.State = WorkerThinking
		msg := fmt.Sprintf("retrying turn %d", ev.Turn)
		if ev.Error != "" {
			msg += ": " + ev.Error
		}
		rec.meta.LastActivity = msg
		metaChanged = true
		rec.addEntryLocked(LiveStreamEntry{
			At:   now,
			Kind: "status",
			Turn: ev.Turn,
			Text: msg,
		})
	case agent.LiveEventReasoningDelta:
		if rec.meta.State != WorkerThinking {
			rec.meta.State = WorkerThinking
			metaChanged = true
		}
		rec.meta.LastActivity = "reasoning"
		rec.appendDeltaLocked("reasoning", ev.Turn, ev.Text, now)
	case agent.LiveEventTextDelta:
		if rec.meta.State != WorkerStreaming {
			rec.meta.State = WorkerStreaming
			metaChanged = true
		}
		rec.meta.LastActivity = "streaming output"
		rec.appendDeltaLocked("text", ev.Turn, ev.Text, now)
	case agent.LiveEventToolStart:
		key := ev.ToolID
		if key == "" {
			key = fmt.Sprintf("%s#%d", ev.Tool, rec.nextSeq)
		}
		rec.activeTools[key] = ev.Tool
		rec.meta.State = WorkerTool
		if ev.ArgsSummary != "" {
			rec.meta.LastActivity = ev.Tool + " " + ev.ArgsSummary
		} else {
			rec.meta.LastActivity = ev.Tool
		}
		metaChanged = true
		rec.addEntryLocked(LiveStreamEntry{
			At:          now,
			Kind:        "tool_start",
			Turn:        ev.Turn,
			Tool:        ev.Tool,
			ArgsSummary: ev.ArgsSummary,
		})
	case agent.LiveEventToolDone:
		if ev.ToolID != "" {
			delete(rec.activeTools, ev.ToolID)
		} else {
			for k, name := range rec.activeTools {
				if name == ev.Tool {
					delete(rec.activeTools, k)
					break
				}
			}
		}
		if len(rec.activeTools) == 0 {
			rec.meta.State = WorkerRunning
		}
		metaChanged = true
		rec.addEntryLocked(LiveStreamEntry{
			At:          now,
			Kind:        "tool_done",
			Turn:        ev.Turn,
			Tool:        ev.Tool,
			ArgsSummary: ev.ArgsSummary,
			DurationMs:  ev.DurationMs,
			IsError:     ev.IsError,
			Text:        ev.Error,
		})
	case agent.LiveEventTurnDone, agent.LiveEventFailedUsage:
		if ev.Usage != nil {
			if rec.meta.Usage == nil {
				u := *ev.Usage
				rec.meta.Usage = &u
			} else {
				rec.meta.Usage.Add(*ev.Usage)
			}
			metaChanged = true
		}
		if ev.Kind == agent.LiveEventFailedUsage {
			break
		}
		entry := LiveStreamEntry{
			At:   now,
			Kind: "turn_done",
			Turn: ev.Turn,
			Text: ev.StopReason,
		}
		if ev.Usage != nil {
			entry.Usage = *ev.Usage
		}
		rec.addEntryLocked(entry)
	}
	if metaChanged && len(rec.subs) > 0 {
		snap := rec.snapshotLocked()
		rec.broadcastLocked(LiveStreamPacket{Op: "worker", Worker: &snap})
	}
}

func (h *LiveWorkerHandle) Finish(err error) {
	if h == nil || h.tracker == nil {
		return
	}
	now := h.tracker.clock()
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	rec := h.tracker.workers[h.id]
	if rec == nil || rec.meta.State.Terminal() {
		return
	}
	clear(rec.activeTools)
	rec.meta.UpdatedAt = now
	rec.meta.FinishedAt = now
	switch {
	case err == nil:
		rec.meta.State = WorkerDone
		rec.meta.LastActivity = "completed"
		rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "done", Text: "completed"})
	case errors.Is(err, context.Canceled):
		rec.meta.State = WorkerCanceled
		rec.meta.Error = llm.SanitizeErrorText(err.Error())
		rec.meta.LastActivity = "canceled"
		rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "error", IsError: true, Text: "canceled"})
	default:
		rec.meta.State = WorkerFailed
		rec.meta.Error = llm.SanitizeErrorText(err.Error())
		rec.meta.LastActivity = firstLiveLine(rec.meta.Error)
		rec.addEntryLocked(LiveStreamEntry{At: now, Kind: "error", IsError: true, Text: rec.meta.Error})
	}
	snap := rec.snapshotLocked()
	rec.broadcastLocked(LiveStreamPacket{Op: "worker", Worker: &snap})
	rec.broadcastLocked(LiveStreamPacket{Op: "eof", Worker: &snap})
	for id, ch := range rec.subs {
		close(ch)
		delete(rec.subs, id)
	}
	h.tracker.pruneLocked(now)
}

func firstLiveLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func (t *LiveTracker) pruneLocked(now time.Time) {
	var finished []*liveWorkerRecord
	for id, rec := range t.workers {
		if !rec.meta.State.Terminal() {
			continue
		}
		if rec.activeSubs == 0 && !rec.meta.FinishedAt.IsZero() && now.Sub(rec.meta.FinishedAt) > liveFinishedRetention {
			delete(t.workers, id)
			continue
		}
		finished = append(finished, rec)
	}
	if len(finished) <= liveMaxFinishedRetained {
		return
	}
	slices.SortFunc(finished, func(a, b *liveWorkerRecord) int {
		if a.meta.FinishedAt.Before(b.meta.FinishedAt) {
			return -1
		}
		if a.meta.FinishedAt.After(b.meta.FinishedAt) {
			return 1
		}
		return strings.Compare(a.meta.ID, b.meta.ID)
	})
	excess := len(finished) - liveMaxFinishedRetained
	for i := 0; i < excess; i++ {
		if finished[i].activeSubs == 0 {
			delete(t.workers, finished[i].meta.ID)
		}
	}
}

func workerStateSortRank(s WorkerState) int {
	switch s {
	case WorkerTool, WorkerStreaming, WorkerThinking, WorkerRunning:
		return 0
	case WorkerQueued, WorkerRetrying:
		return 1
	case WorkerFailed:
		return 2
	case WorkerDone, WorkerCanceled:
		return 3
	default:
		return 4
	}
}

func (t *LiveTracker) Snapshot() []LiveWorker {
	if t == nil {
		return nil
	}
	now := t.clock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	out := make([]LiveWorker, 0, len(t.workers))
	for _, rec := range t.workers {
		out = append(out, rec.snapshotLocked())
	}
	slices.SortFunc(out, func(a, b LiveWorker) int {
		if ra, rb := workerStateSortRank(a.State), workerStateSortRank(b.State); ra != rb {
			return ra - rb
		}
		if !a.StartedAt.Equal(b.StartedAt) {
			if a.StartedAt.Before(b.StartedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (t *LiveTracker) Subscribe(workerID string) (LiveWorker, []LiveStreamEntry, <-chan LiveStreamPacket, func(), bool) {
	if t == nil {
		return LiveWorker{}, nil, nil, nil, false
	}
	now := t.clock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	rec, ok := t.workers[workerID]
	if !ok {
		return LiveWorker{}, nil, nil, nil, false
	}
	snap := rec.snapshotLocked()
	replay := make([]LiveStreamEntry, len(rec.entries))
	copy(replay, rec.entries)
	if rec.meta.State.Terminal() {
		closedCh := make(chan LiveStreamPacket)
		close(closedCh)
		return snap, replay, closedCh, func() {}, true
	}
	rec.nextSubID++
	subID := rec.nextSubID
	ch := make(chan LiveStreamPacket, liveSubscriberBuffer)
	rec.subs[subID] = ch
	rec.activeSubs++
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			t.mu.Lock()
			if cur, exists := t.workers[workerID]; exists && cur == rec {
				if sub, ok := cur.subs[subID]; ok {
					delete(cur.subs, subID)
					close(sub)
				}
				if cur.activeSubs > 0 {
					cur.activeSubs--
				}
				t.pruneLocked(t.clock())
			}
			t.mu.Unlock()
		})
	}
	return snap, replay, ch, unsub, true
}

// WorkerTerminal returns the current snapshot and final stream entry (if any)
// for a worker so an SSE handler can always emit a complete terminal eof even
// when a slow subscriber's channel overflowed.
func (t *LiveTracker) WorkerTerminal(workerID string) (LiveWorker, *LiveStreamEntry, bool) {
	if t == nil {
		return LiveWorker{}, nil, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.workers[workerID]
	if !ok {
		return LiveWorker{}, nil, false
	}
	snap := rec.snapshotLocked()
	var last *LiveStreamEntry
	if n := len(rec.entries); n > 0 {
		e := rec.entries[n-1]
		if e.Kind == "done" || e.Kind == "error" {
			last = &e
		}
	}
	return snap, last, true
}
