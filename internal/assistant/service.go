package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

var (
	ErrBusy            = errors.New("assistant is already responding")
	ErrEmptyMessage    = errors.New("message text is required")
	ErrNoModel         = errors.New("no model configured; add a provider and select a default model in Settings")
	ErrConfirmNotFound = errors.New("confirmation request not found or already resolved")
)

const (
	maxToolRounds   = 12
	maxHistoryChars = 120_000
)

// Options configures a Service instance.
type Options struct {
	StateDir string
	Backend  Backend
	Stream   StreamFunc // optional override for tests
}

// Service owns the single persisted assistant conversation, active streaming
// turn, confirmation workflow, and SSE subscribers.
type Service struct {
	toolSession
	stateDir string
	streamFn StreamFunc

	mu         sync.Mutex
	conv       persistedConversation
	running    bool
	activeRuns int
	statusText string
	lastErr    string
	proposal   *draftPlan
	cancelRun  context.CancelFunc
	runSeq     uint64
	subs       map[uint64]chan StreamEvent
	nextSubID  uint64
}

// NewService creates or restores the persisted single-session assistant.
func NewService(opts Options) *Service {
	s := &Service{
		stateDir:    opts.StateDir,
		toolSession: toolSession{backend: opts.Backend},
		streamFn:    opts.Stream,
		conv:        loadConversation(opts.StateDir),
		subs:        map[uint64]chan StreamEvent{},
	}
	if s.streamFn == nil {
		s.streamFn = defaultStreamFunc
	}
	return s
}

func defaultStreamFunc(ctx context.Context, cfg store.Config, selection string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
	candidates, _, _, err := llm.NextPoolCandidates(cfg, selection, nil)
	if err != nil {
		return "", nil, err
	}
	if len(candidates) == 0 {
		return "", nil, ErrNoModel
	}
	primary := candidates[0]
	seq := func(yield func(llm.Event, error) bool) {
		var lastErr error
		for i, candidate := range candidates {
			resolved, err := llm.ClientForModel(ctx, cfg, candidate)
			if err != nil {
				lastErr = err
				if i+1 < len(candidates) && llm.IsFailoverEligibleError(err) {
					continue
				}
				yield(llm.Event{}, err)
				return
			}
			reqCopy := req
			reqCopy.Model = resolved.Model
			emitted := false
			failedOver := false
			for ev, streamErr := range resolved.Client.Stream(ctx, reqCopy) {
				if streamErr != nil {
					lastErr = streamErr
					if !emitted && i+1 < len(candidates) && llm.IsFailoverEligibleError(streamErr) {
						failedOver = true
						break
					}
					yield(llm.Event{}, streamErr)
					return
				}
				if ev.Kind == llm.EventTextDelta || ev.Kind == llm.EventToolCallStart || ev.Kind == llm.EventToolCallEnd {
					emitted = true
				}
				if !yield(ev, nil) {
					return
				}
			}
			if !failedOver {
				return
			}
		}
		if lastErr != nil {
			yield(llm.Event{}, lastErr)
		}
	}
	return primary, seq, nil
}

// Snapshot returns a deep copy of the public conversation view.
func (s *Service) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *Service) snapshotLocked() Snapshot {
	msgs := make([]Message, len(s.conv.Messages))
	for i, m := range s.conv.Messages {
		cp := m
		cp.Context = cloneFocus(m.Context)
		cp.Blocks = make([]Block, len(m.Blocks))
		for j, b := range m.Blocks {
			bc := b
			if b.Tool != nil {
				tc := *b.Tool
				if tc.Suggestion != nil {
					q := *tc.Suggestion
					tc.Suggestion = &q
				}
				tc.Args = slices.Clone(b.Tool.Args)
				tc.Changes = slices.Clone(b.Tool.Changes)
				if b.Tool.Confirm != nil {
					cc := *b.Tool.Confirm
					cc.Details = slices.Clone(b.Tool.Confirm.Details)
					tc.Confirm = &cc
				}
				bc.Tool = &tc
			}
			cp.Blocks[j] = bc
		}
		msgs[i] = cp
	}
	return Snapshot{
		Proposal:   s.proposal.summary(),
		SessionID:  s.conv.SessionID,
		Model:      s.conv.Model,
		Running:    s.running,
		StatusText: s.statusText,
		Messages:   msgs,
		UpdatedAt:  s.conv.UpdatedAt,
		Error:      s.lastErr,
	}
}

// Subscribe registers an SSE subscriber and returns the initial snapshot.
func (s *Service) Subscribe() (Snapshot, <-chan StreamEvent, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSubID++
	id := s.nextSubID
	ch := make(chan StreamEvent, 64)
	s.subs[id] = ch
	snap := s.snapshotLocked()
	unsub := func() {
		s.mu.Lock()
		if cur, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(cur)
		}
		s.mu.Unlock()
	}
	return snap, ch, unsub
}

func (s *Service) broadcastLocked(ev StreamEvent) {
	for _, ch := range s.subs {
		select {
		case ch <- ev:
		default:
			select {
			case <-ch:
			default:
			}
			if ev.Snapshot == nil {
				snap := s.snapshotLocked()
				ch <- StreamEvent{Op: "snapshot", Snapshot: &snap}
			} else {
				ch <- ev
			}
		}
	}
}

func (s *Service) persistLocked() {
	s.conv.UpdatedAt = time.Now().UTC()
	_ = saveConversation(s.stateDir, s.conv)
}

// SetModel updates the assistant's optional chat model override.
func (s *Service) SetModel(model string) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conv.Model = strings.TrimSpace(model)
	s.persistLocked()
	snap := s.snapshotLocked()
	s.broadcastLocked(StreamEvent{Op: "snapshot", Snapshot: &snap})
	return snap
}

// Stop cancels any active streaming assistant turn.
func (s *Service) Stop() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Serialize cancellation with the decision to publish a tool result.
	if s.cancelRun != nil {
		s.cancelRun()
	}
	return s.snapshotLocked()
}

func (s *Service) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running || s.activeRuns > 0
}

// Clear stops any active run and resets the persisted conversation.
func (s *Service) Clear() Snapshot {
	s.mu.Lock()
	cancel := s.cancelRun
	s.runSeq++
	s.running = false
	s.statusText = ""
	s.lastErr = ""
	s.cancelRun = nil
	model := s.conv.Model
	s.conv = freshConversation()
	s.proposal = nil
	s.conv.Model = model
	s.persistLocked()
	snap := s.snapshotLocked()
	s.broadcastLocked(StreamEvent{Op: "cleared", Snapshot: &snap})
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return snap
}

// SendMessage appends a user turn and starts streaming the assistant's reply.
func (s *Service) SendMessage(text, modelOverride string) (Snapshot, error) {
	return s.startMessage(text, modelOverride, nil)
}

func (s *Service) startMessage(text, modelOverride string, plan *draftPlan) (Snapshot, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Snapshot{}, ErrEmptyMessage
	}

	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return Snapshot{}, ErrBusy
	}
	if s.proposal != nil || plan != nil && s.conv.Pending != nil {
		s.mu.Unlock()
		return Snapshot{}, ErrDecisionPending
	}
	if modelOverride != "" {
		s.conv.Model = strings.TrimSpace(modelOverride)
	}
	// If an earlier confirmation card was left unanswered, mark it superseded so chat continues cleanly.
	if s.conv.Pending != nil {
		s.resolvePendingLocked("rejected", "Canceled (superseded by new message)", `{"status":"canceled_by_user","reason":"superseded_by_new_message"}`)
	}
	now := time.Now().UTC()
	userMsg := Message{
		ID:        newID("msg"),
		Role:      "user",
		CreatedAt: now,
		Blocks:    []Block{{Kind: BlockText, Text: text}},
	}
	asstMsg := Message{
		ID:        newID("msg"),
		Role:      "assistant",
		CreatedAt: now,
		Blocks:    []Block{},
	}
	if plan != nil {
		plan.id = asstMsg.ID
		userMsg.Context = cloneFocus(plan.focus)
	}
	s.conv.Messages = append(s.conv.Messages, userMsg, asstMsg)
	s.running = true
	s.statusText = "thinking"
	s.lastErr = ""
	s.runSeq++
	seq := s.runSeq
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancelRun = cancel
	s.persistLocked()
	snap := s.snapshotLocked()
	s.broadcastLocked(StreamEvent{Op: "snapshot", Snapshot: &snap})
	s.activeRuns++
	s.mu.Unlock()

	go s.runLoop(runCtx, seq, asstMsg.ID, plan)
	return snap, nil
}

// Confirm approves or rejects a pending high-risk action and resumes the assistant turn.
func (s *Service) Confirm(ctx context.Context, confirmID string, approved bool) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return Snapshot{}, ErrBusy
	}
	pending := s.conv.Pending
	if pending == nil || pending.ID != confirmID {
		s.mu.Unlock()
		return Snapshot{}, ErrConfirmNotFound
	}
	pendingCopy := *pending
	s.running = true
	s.activeRuns++
	s.statusText = "executing"
	s.lastErr = ""
	s.runSeq++
	seq := s.runSeq
	runCtx, cancel := context.WithCancel(context.Background())
	execCtx, cancelExec := context.WithCancel(ctx)
	s.cancelRun = func() {
		cancelExec()
		cancel()
	}
	s.mu.Unlock()

	var (
		outcomeStatus string
		summary       string
		output        string
		isError       bool
	)
	if !approved {
		outcomeStatus = ToolStatusRejected
		summary = "Canceled by user"
		output = `{"status":"canceled_by_user"}`
	} else {
		execSummary, execOut, execErr := s.executeConfirmed(execCtx, pendingCopy)
		if execErr != nil {
			outcomeStatus = ToolStatusError
			isError = true
			summary = llm.SanitizeErrorText(execErr.Error())
			output = marshalToolJSON(map[string]any{"status": "failed", "error": summary})
		} else {
			outcomeStatus = ToolStatusDone
			summary = execSummary
			output = execOut
		}
	}

	cancelExec()
	s.mu.Lock()
	if s.runSeq != seq {
		s.activeRuns--
		s.mu.Unlock()
		cancel()
		return s.Snapshot(), nil
	}
	s.cancelRun = cancel
	resolved := "approved"
	if !approved {
		resolved = "rejected"
	}
	s.finishPendingLocked(outcomeStatus, resolved, summary, output, isError)
	// A desktop approval only authorizes this operation. Resuming in
	// immediate-write mode after approval would bypass the desktop draft.
	if pendingCopy.Desktop {
		s.activeRuns--
		s.running, s.statusText, s.cancelRun = false, "", nil
		cancel()
		s.persistLocked()
		snap := s.snapshotLocked()
		s.broadcastLocked(StreamEvent{Op: "done", Snapshot: &snap})
		s.mu.Unlock()
		return snap, nil
	}
	s.statusText = "thinking"
	s.persistLocked()
	snap := s.snapshotLocked()
	s.broadcastLocked(StreamEvent{Op: "snapshot", Snapshot: &snap})
	s.mu.Unlock()

	go s.runLoop(runCtx, seq, pendingCopy.MessageID, nil)
	return snap, nil
}

func (s *Service) executeConfirmed(ctx context.Context, p pendingAction) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	switch p.Action {
	case ConfirmActionConfigAutoPost:
		if p.Config == nil || p.Preview == nil {
			return "", "", errors.New("incomplete confirmation payload")
		}
		latest, err := s.backend.PreviewWatch(*p.Config, p.ConfigRevision)
		if err != nil {
			return "", "", err
		}
		if latest.Login != p.Preview.Login ||
			latest.InventoryVersion != p.Preview.InventoryVersion ||
			!slices.Equal(latest.Added, p.Preview.Added) ||
			!slices.Equal(latest.Removed, p.Preview.Removed) ||
			!slices.Equal(latest.UnknownOwners, p.Preview.UnknownOwners) {
			return "", "", errors.New("configuration or repository scope changed since preview; please ask again to re-verify")
		}
		_, newRev, err := s.backend.SaveConfig(ctx, *p.Config, p.ConfigRevision)
		if err != nil {
			return "", "", err
		}
		return fmt.Sprintf("Applied %d change(s) with auto-post confirmed", len(p.Changes)),
			marshalToolJSON(map[string]any{"status": "saved", "revision": newRev, "changes": p.Changes}), nil

	case ConfirmActionDeletePool:
		if p.Config == nil {
			return "", "", errors.New("incomplete confirmation payload")
		}
		_, newRev, err := s.backend.SaveConfig(ctx, *p.Config, p.ConfigRevision)
		if err != nil {
			return "", "", err
		}
		return "Removed model pool @" + p.PoolName,
			marshalToolJSON(map[string]any{"status": "saved", "revision": newRev, "removed_pool": p.PoolName}), nil

	case ConfirmActionPostDraft:
		if p.Post == nil {
			return "", "", errors.New("incomplete draft post payload")
		}
		res, err := s.backend.ExecutePostDraft(ctx, *p.Post)
		if err != nil {
			return "", "", err
		}
		return "Published review for " + p.Post.PR, marshalToolJSON(res), nil

	case ConfirmActionDiscardDraft:
		if p.Discard == nil {
			return "", "", errors.New("incomplete draft discard payload")
		}
		if err := s.backend.ExecuteDiscardDraft(ctx, p.Discard.DraftID); err != nil {
			return "", "", err
		}
		return "Discarded draft " + p.Discard.DraftID, marshalToolJSON(map[string]any{"status": "discarded", "draft_id": p.Discard.DraftID}), nil

	case ConfirmActionAcceptInvite:
		if p.Invitation == nil {
			return "", "", errors.New("incomplete invitation payload")
		}
		res, err := s.backend.ExecuteAcceptInvitation(ctx, *p.Invitation)
		if err != nil {
			return "", "", err
		}
		return "Accepted invitation for " + p.Invitation.Repo, marshalToolJSON(res), nil

	default:
		return "", "", fmt.Errorf("unsupported confirmation action %q", p.Action)
	}
}

func (s *Service) resolvePendingLocked(resolved, summary, output string) {
	s.finishPendingLocked(ToolStatusRejected, resolved, summary, output, false)
}

func (s *Service) finishPendingLocked(status, resolved, summary, output string, isError bool) {
	p := s.conv.Pending
	s.conv.Pending = nil
	if p == nil {
		return
	}
	for i := len(s.conv.Messages) - 1; i >= 0; i-- {
		if s.conv.Messages[i].ID != p.MessageID {
			continue
		}
		for j := range s.conv.Messages[i].Blocks {
			tb := s.conv.Messages[i].Blocks[j].Tool
			if tb != nil && tb.ID == p.ToolID {
				tb.Status = status
				tb.Summary = summary
				tb.Output = output
				tb.IsError = isError
				if tb.Confirm != nil {
					tb.Confirm.Resolved = resolved
				}
				return
			}
		}
	}
}

func (s *Service) findMessageIndexLocked(msgID string) int {
	for i := len(s.conv.Messages) - 1; i >= 0; i-- {
		if s.conv.Messages[i].ID == msgID {
			return i
		}
	}
	return -1
}

func (s *Service) runLoop(ctx context.Context, seq uint64, msgID string, plan *draftPlan) {
	publishPlan := false
	defer func() {
		s.mu.Lock()
		s.activeRuns--
		if s.runSeq == seq {
			if publishPlan && ctx.Err() == nil && plan != nil && plan.changed() {
				s.proposal = plan
			}
			if s.cancelRun != nil {
				s.cancelRun()
				s.cancelRun = nil
			}
			s.running = false
			s.statusText = ""
			s.persistLocked()
			snap := s.snapshotLocked()
			s.broadcastLocked(StreamEvent{Op: "done", Snapshot: &snap})
		}
		s.mu.Unlock()
	}()

	executor := s.toolSession
	executor.plan = plan
	tools := executor.definitions()

	for round := 0; round < maxToolRounds; round++ {
		if ctx.Err() != nil {
			return
		}
		cfg, _, _, err := s.backend.LoadConfig()
		if err != nil {
			s.failRun(seq, msgID, fmt.Errorf("load config: %w", err))
			return
		}
		s.mu.Lock()
		if s.runSeq != seq {
			s.mu.Unlock()
			return
		}
		selection := strings.TrimSpace(s.conv.Model)
		if selection == "" {
			selection = strings.TrimSpace(cfg.Model)
		}
		sessionID := s.conv.SessionID
		llmMsgs := buildLLMMessages(s.conv.Messages)
		s.statusText = "thinking"
		s.mu.Unlock()

		if selection == "" {
			s.failRun(seq, msgID, ErrNoModel)
			return
		}

		req := llm.Request{
			System:    executor.prompt(cfg.Language),
			Messages:  llmMsgs,
			Tools:     tools,
			SessionID: sessionID,
		}

		resolvedModel, stream, err := s.streamFn(ctx, cfg, selection, req)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.failRun(seq, msgID, err)
			return
		}

		s.mu.Lock()
		if s.runSeq != seq {
			s.mu.Unlock()
			return
		}
		if idx := s.findMessageIndexLocked(msgID); idx >= 0 && resolvedModel != "" {
			s.conv.Messages[idx].Model = resolvedModel
		}
		s.mu.Unlock()

		toolCalls, streamErr := s.consumeStream(ctx, seq, msgID, stream)
		if streamErr != nil {
			if ctx.Err() != nil {
				return
			}
			s.failRun(seq, msgID, streamErr)
			return
		}
		if len(toolCalls) == 0 {
			publishPlan = true
			return
		}

		// Execute requested tool calls in order.
		pausedForConfirm := false
		for i, tc := range toolCalls {
			if ctx.Err() != nil {
				return
			}
			if pausedForConfirm {
				// Keep tool_use / tool_result pairs valid when pausing on an earlier gated tool.
				s.recordToolBlock(seq, msgID, ToolBlock{
					ID:      tc.ID,
					Name:    tc.Name,
					Args:    tc.Args,
					Status:  ToolStatusRejected,
					Summary: "Deferred until earlier confirmation is resolved",
					Output:  `{"status":"deferred","reason":"awaiting_earlier_confirmation"}`,
				})
				continue
			}

			s.mu.Lock()
			if s.runSeq != seq {
				s.mu.Unlock()
				return
			}
			s.statusText = "tool:" + tc.Name
			if idx := s.findMessageIndexLocked(msgID); idx >= 0 {
				s.conv.Messages[idx].Blocks = append(s.conv.Messages[idx].Blocks, Block{
					Kind: BlockTool,
					Tool: &ToolBlock{
						ID:     tc.ID,
						Name:   tc.Name,
						Args:   tc.Args,
						Status: ToolStatusRunning,
					},
				})
				snap := s.snapshotLocked()
				s.broadcastLocked(StreamEvent{Op: "snapshot", Snapshot: &snap})
			}
			s.mu.Unlock()

			outcome := executor.executeTool(ctx, msgID, tc.ID, tc.Name, tc.Args)

			s.mu.Lock()
			if s.runSeq != seq {
				s.mu.Unlock()
				return
			}
			status := ToolStatusDone
			// Stop can interrupt the wait for an engine reply after a queue
			// write has started. Keep non-cancellation errors intact and mark
			// only in-flight interrupted queue writes as uncertain.
			if outcome.OutcomeUncertain {
				status = ToolStatusError
				cause := outcome.Summary
				outcome.Summary = "Queue operation outcome unknown. Check service status before retrying."
				outcome.Output = marshalToolJSON(map[string]any{"status": "unknown", "error": outcome.Summary, "cause": cause})
			} else if outcome.IsError {
				if ctx.Err() != nil && errors.Is(outcome.Err, ctx.Err()) {
					status = ToolStatusRejected
					outcome = toolOutcome{Summary: "Canceled by user", Output: `{"status":"canceled_by_user"}`}
				} else {
					status = ToolStatusError
				}
			} else if ctx.Err() != nil && !outcome.Mutated {
				// Never install a confirmation or suggestion prepared after Stop.
				status = ToolStatusRejected
				outcome = toolOutcome{Summary: "Canceled by user", Output: `{"status":"canceled_by_user"}`}
			} else if outcome.Pending != nil {
				status = ToolStatusPendingConfirm
				outcome.Pending.Desktop = plan != nil
				publishPlan = true
				s.conv.Pending = outcome.Pending
				pausedForConfirm = true
			}
			if idx := s.findMessageIndexLocked(msgID); idx >= 0 {
				for j := len(s.conv.Messages[idx].Blocks) - 1; j >= 0; j-- {
					tb := s.conv.Messages[idx].Blocks[j].Tool
					if tb != nil && tb.ID == tc.ID {
						tb.Status = status
						tb.Summary = outcome.Summary
						tb.Changes = outcome.Changes
						tb.Proposed = plan != nil && len(outcome.Changes) > 0
						tb.Suggestion = outcome.Suggestion
						tb.Output = outcome.Output
						tb.IsError = outcome.IsError
						tb.Confirm = outcome.Confirm
						break
					}
				}
			}
			s.persistLocked()
			snap := s.snapshotLocked()
			s.broadcastLocked(StreamEvent{Op: "snapshot", Snapshot: &snap})
			s.mu.Unlock()

			if i == len(toolCalls)-1 && pausedForConfirm {
				return
			}
		}
		if pausedForConfirm {
			return
		}
	}
	if ctx.Err() == nil {
		// Each desktop edit has passed validation. Offer the net diff for
		// review without treating the model's unfinished turn as a success.
		publishPlan = true
		s.failRun(seq, msgID, fmt.Errorf("assistant reached the limit of %d tool rounds. The response is incomplete. Review any proposed changes before accepting them.", maxToolRounds))
	}
}

func (s *Service) recordToolBlock(seq uint64, msgID string, tb ToolBlock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runSeq != seq {
		return
	}
	if idx := s.findMessageIndexLocked(msgID); idx >= 0 {
		s.conv.Messages[idx].Blocks = append(s.conv.Messages[idx].Blocks, Block{
			Kind: BlockTool,
			Tool: &tb,
		})
	}
}

func (s *Service) failRun(seq uint64, msgID string, err error) {
	msg := llm.SanitizeErrorText(err.Error())
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runSeq != seq {
		return
	}
	s.lastErr = msg
	if idx := s.findMessageIndexLocked(msgID); idx >= 0 {
		s.conv.Messages[idx].Error = msg
	}
	s.persistLocked()
	snap := s.snapshotLocked()
	s.broadcastLocked(StreamEvent{Op: "error", Error: msg, Snapshot: &snap})
}

type assembledToolCall struct {
	ID   string
	Name string
	Args json.RawMessage
}

func (s *Service) consumeStream(ctx context.Context, seq uint64, msgID string, stream iter.Seq2[llm.Event, error]) ([]assembledToolCall, error) {
	type partialTool struct {
		id   string
		name string
		args strings.Builder
	}
	toolsByIdx := map[int]*partialTool{}
	var toolOrder []int
	textBlockIdx := -1

	for ev, err := range stream {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		switch ev.Kind {
		case llm.EventTextDelta:
			if ev.Text == "" {
				continue
			}
			s.mu.Lock()
			if s.runSeq != seq {
				s.mu.Unlock()
				return nil, context.Canceled
			}
			idx := s.findMessageIndexLocked(msgID)
			if idx >= 0 {
				blocks := s.conv.Messages[idx].Blocks
				if textBlockIdx < 0 || textBlockIdx >= len(blocks) || blocks[textBlockIdx].Kind != BlockText {
					s.conv.Messages[idx].Blocks = append(blocks, Block{Kind: BlockText, Text: ev.Text})
					textBlockIdx = len(s.conv.Messages[idx].Blocks) - 1
				} else {
					s.conv.Messages[idx].Blocks[textBlockIdx].Text += ev.Text
				}
				s.broadcastLocked(StreamEvent{
					Op:         "delta",
					MessageID:  msgID,
					BlockIndex: textBlockIdx,
					Text:       ev.Text,
				})
			}
			s.mu.Unlock()

		case llm.EventToolCallStart:
			if ev.ToolCall == nil {
				continue
			}
			pt, ok := toolsByIdx[ev.ToolCall.Index]
			if !ok {
				pt = &partialTool{}
				toolsByIdx[ev.ToolCall.Index] = pt
				toolOrder = append(toolOrder, ev.ToolCall.Index)
			}
			if ev.ToolCall.ID != "" {
				pt.id = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				pt.name = ev.ToolCall.Name
			}
			if ev.ToolCall.Args != "" {
				pt.args.WriteString(ev.ToolCall.Args)
			}

		case llm.EventToolCallArgsDelta:
			if ev.ToolCall == nil {
				continue
			}
			pt, ok := toolsByIdx[ev.ToolCall.Index]
			if !ok {
				pt = &partialTool{}
				toolsByIdx[ev.ToolCall.Index] = pt
				toolOrder = append(toolOrder, ev.ToolCall.Index)
			}
			if ev.ToolCall.ID != "" && pt.id == "" {
				pt.id = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" && pt.name == "" {
				pt.name = ev.ToolCall.Name
			}
			pt.args.WriteString(ev.ToolCall.Args)

		case llm.EventToolCallEnd:
			if ev.ToolCall == nil {
				continue
			}
			pt, ok := toolsByIdx[ev.ToolCall.Index]
			if !ok {
				pt = &partialTool{}
				toolsByIdx[ev.ToolCall.Index] = pt
				toolOrder = append(toolOrder, ev.ToolCall.Index)
			}
			if ev.ToolCall.ID != "" {
				pt.id = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				pt.name = ev.ToolCall.Name
			}
			if ev.ToolCall.Args != "" {
				pt.args.Reset()
				pt.args.WriteString(ev.ToolCall.Args)
			}
		}
	}

	out := make([]assembledToolCall, 0, len(toolOrder))
	for _, idx := range toolOrder {
		pt := toolsByIdx[idx]
		if pt == nil || pt.name == "" {
			continue
		}
		id := pt.id
		if id == "" {
			id = newID("call")
		}
		raw := strings.TrimSpace(pt.args.String())
		if raw == "" {
			raw = "{}"
		}
		if !json.Valid([]byte(raw)) {
			raw = "{}"
		}
		out = append(out, assembledToolCall{
			ID:   id,
			Name: pt.name,
			Args: json.RawMessage(raw),
		})
	}
	return out, nil
}
