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
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type fakeBackend struct {
	mu         sync.Mutex
	cfg        store.Config
	rev        string
	preview    WatchPreview
	paused     bool
	savedCount int
	postedIDs  []string
	discarded  []string
	accepted   []string
	calls      []string
}

func newFakeBackend() *fakeBackend {
	cfg := store.DefaultConfig()
	cfg.Model = "deepseek/deepseek-chat"
	cfg.Providers = []store.ProviderConfig{{Name: "deepseek", BaseURL: "https://api.deepseek.com"}}
	cfg.Pools = map[string]store.PoolConfig{
		"fast": {Models: []string{"deepseek/deepseek-chat"}, Strategy: store.PoolStrategyFailover},
	}
	return &fakeBackend{
		cfg: cfg,
		rev: "rev-1",
		preview: WatchPreview{
			Login:                "reviewer",
			InventoryVersion:     "inv-1",
			Added:                []string{"acme/app"},
			UnknownCountsKnown:   true,
			RequiresConfirmation: true,
		},
	}
}

func (b *fakeBackend) LoadConfig() (store.Config, string, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return cloneConfig(b.cfg), b.rev, b.rev, nil
}

func (b *fakeBackend) SaveConfig(_ context.Context, next store.Config, revision string) (store.Config, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if revision != b.rev {
		return store.Config{}, "", store.ErrConfigConflict
	}
	b.cfg = cloneConfig(next)
	b.savedCount++
	b.rev = "rev-" + string(rune('1'+b.savedCount))
	b.calls = append(b.calls, "save_config")
	return cloneConfig(b.cfg), b.rev, nil
}

func (b *fakeBackend) PreviewWatch(_ store.Config, _ string) (WatchPreview, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.preview, nil
}

func (b *fakeBackend) TestRules(cfg store.Config, ref, author string) ([]store.EffectiveSetting, error) {
	return store.ExplainConfig(cfg, store.ExplainScope{RepoIndex: -1, PersonIndex: -1, RepoName: ref, Author: author})
}

func (b *fakeBackend) Status(context.Context) (any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return map[string]any{"paused": b.paused, "running": 1, "concurrency": b.cfg.Concurrency}, nil
}

func (b *fakeBackend) ListProviders(context.Context) (any, error) {
	return []map[string]any{{"name": "deepseek", "key_source": "keyring"}}, nil
}

func (b *fakeBackend) ListRepos(context.Context, string, string) (any, error) {
	return map[string]any{"owners": b.cfg.Watch.Owners, "repos": b.cfg.Repos}, nil
}

func (b *fakeBackend) ListPulls(context.Context, string, string, string, int) (any, error) {
	return []map[string]any{{"pr": "acme/app#12", "state": "draft", "draft_id": "draft-1"}}, nil
}

func (b *fakeBackend) GetPRDetail(_ context.Context, pr string, _ *Focus) (any, error) {
	return map[string]any{"pr": pr, "draft_id": "draft-1"}, nil
}

func (b *fakeBackend) GetUsage(_ context.Context, window string) (any, error) {
	return map[string]any{"window": window, "reviews": 5}, nil
}

func (b *fakeBackend) SetPaused(_ context.Context, paused bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused = paused
	b.calls = append(b.calls, "paused")
	return nil
}

func (b *fakeBackend) RequestReview(_ context.Context, pr string, _ state.ReviewParams) (string, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, "request:"+pr)
	return pr, "req-1", nil
}

func (b *fakeBackend) RetryReview(_ context.Context, pr string, _ state.ReviewParams) (string, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, "retry:"+pr)
	return pr, "retry-1", nil
}

func (b *fakeBackend) BatchRetryFailed(_ context.Context, repo string) (any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, "batch_retry:"+repo)
	return map[string]any{"started": 2}, nil
}

func (b *fakeBackend) CancelReview(_ context.Context, pr string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, "cancel:"+pr)
	return nil
}

func (b *fakeBackend) RefreshWatch(context.Context) (any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, "refresh_watch")
	return map[string]any{"state": "running"}, nil
}

func (b *fakeBackend) PreparePostDraft(_ context.Context, draftID string, drop []string) (*PreparedPost, error) {
	return &PreparedPost{
		DraftID:        draftID,
		PR:             "acme/app#12",
		Drop:           drop,
		ExpectedLogin:  "reviewer",
		ExpectedHead:   "abc123",
		ExpectedReview: "digest-1",
		FindingsCount:  2,
		InlineCount:    1,
	}, nil
}

func (b *fakeBackend) ExecutePostDraft(_ context.Context, p PreparedPost) (any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.postedIDs = append(b.postedIDs, p.DraftID)
	return map[string]any{"review_id": 99, "pr": p.PR}, nil
}

func (b *fakeBackend) PrepareDiscardDraft(_ context.Context, draftID string) (*PreparedDiscard, error) {
	return &PreparedDiscard{DraftID: draftID, PR: "acme/app#12", Status: "open"}, nil
}

func (b *fakeBackend) ExecuteDiscardDraft(_ context.Context, draftID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.discarded = append(b.discarded, draftID)
	return nil
}

func (b *fakeBackend) PrepareAcceptInvitation(_ context.Context, repo string) (*PreparedInvitation, error) {
	return &PreparedInvitation{Repo: repo, ExpectedLogin: "reviewer", InventoryVersion: "inv-1"}, nil
}

func (b *fakeBackend) ExecuteAcceptInvitation(_ context.Context, p PreparedInvitation) (any, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.accepted = append(b.accepted, p.Repo)
	return map[string]any{"repo": p.Repo}, nil
}

func waitIdle(t *testing.T, s *Service) Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := s.Snapshot()
		if !snap.Running {
			return snap
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("assistant stayed running past deadline")
	return Snapshot{}
}

func scriptedStream(rounds ...[]llm.Event) StreamFunc {
	var mu sync.Mutex
	idx := 0
	return func(ctx context.Context, _ store.Config, selection string, _ llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		if idx >= len(rounds) {
			mu.Unlock()
			return selection, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "done"}, nil)
			}, nil
		}
		evs := rounds[idx]
		idx++
		mu.Unlock()
		return selection, func(yield func(llm.Event, error) bool) {
			for _, ev := range evs {
				if ctx.Err() != nil {
					yield(llm.Event{}, ctx.Err())
					return
				}
				if !yield(ev, nil) {
					return
				}
			}
		}, nil
	}
}

func TestChatPersistenceAndClear(t *testing.T) {
	dir := t.TempDir()
	b := newFakeBackend()
	svc := NewService(Options{
		StateDir: dir,
		Backend:  b,
		Stream: scriptedStream([]llm.Event{
			{Kind: llm.EventTextDelta, Text: "Hello "},
			{Kind: llm.EventTextDelta, Text: "world!"},
		}),
	})

	_, ch, unsub := svc.Subscribe()
	defer unsub()

	if _, err := svc.SendMessage("Hi", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if len(snap.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(snap.Messages))
	}
	if got := snap.Messages[1].Blocks[0].Text; got != "Hello world!" {
		t.Fatalf("reply = %q", got)
	}

	// Ensure subscriber saw deltas.
	sawDelta := false
	for len(ch) > 0 {
		ev := <-ch
		if ev.Op == "delta" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatal("expected streaming delta event")
	}

	// Restart service on same stateDir: conversation persists.
	restarted := NewService(Options{StateDir: dir, Backend: b})
	rs := restarted.Snapshot()
	if len(rs.Messages) != 2 || rs.Messages[1].Blocks[0].Text != "Hello world!" {
		t.Fatalf("persisted state lost: %+v", rs.Messages)
	}
	oldSession := rs.SessionID

	cleared := restarted.Clear()
	if len(cleared.Messages) != 0 || cleared.SessionID == oldSession {
		t.Fatalf("clear did not reset session: %+v", cleared)
	}
}

func TestLowRiskSettingsAndReposApplyImmediatelyWithDiff(t *testing.T) {
	b := newFakeBackend()
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: scriptedStream(
			[]llm.Event{
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-1", Name: "update_settings",
					Args: `{"concurrency":1,"intensity":"medium","watch_debounce":"2m"}`,
				}},
			},
			[]llm.Event{
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-2", Name: "manage_repos",
					Args: `{"add_owners":["acme"],"upsert_repos":[{"name":"acme/app","watch_mode":"include","effort":"high"}]}`,
				}},
			},
			[]llm.Event{
				{Kind: llm.EventTextDelta, Text: "All updated."},
			},
		),
	})

	if _, err := svc.SendMessage("Lower concurrency to 1 and watch acme/app", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if b.cfg.Concurrency != 1 || b.cfg.Intensity != "medium" || b.cfg.Watch.Debounce != "2m" {
		t.Fatalf("settings not saved: %+v", b.cfg)
	}
	if !slices.Contains(b.cfg.Watch.Owners, "acme") || len(b.cfg.Repos) != 1 || b.cfg.Repos[0].Effort != "high" {
		t.Fatalf("repos not saved: owners=%v repos=%+v", b.cfg.Watch.Owners, b.cfg.Repos)
	}
	asst := snap.Messages[1]
	var changes []string
	for _, blk := range asst.Blocks {
		if blk.Tool != nil {
			for _, c := range blk.Tool.Changes {
				changes = append(changes, c.Field)
			}
		}
	}
	if !slices.Contains(changes, "concurrency") || !slices.Contains(changes, "watch.debounce") || !slices.Contains(changes, "repo:acme/app") {
		t.Fatalf("missing diff fields: %v", changes)
	}
}

func TestHighRiskAutoPostAndDraftPostRequireConfirmation(t *testing.T) {
	b := newFakeBackend()
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: scriptedStream(
			[]llm.Event{
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-ap", Name: "update_settings",
					Args: `{"watch_auto_post":true}`,
				}},
			},
			[]llm.Event{
				{Kind: llm.EventTextDelta, Text: "Auto-post is now enabled."},
			},
		),
	})

	if _, err := svc.SendMessage("Enable auto post", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if b.cfg.Watch.AutoPost {
		t.Fatal("auto_post was applied without user confirmation")
	}
	var cfmID string
	for _, blk := range snap.Messages[1].Blocks {
		if blk.Tool != nil && blk.Tool.Confirm != nil {
			cfmID = blk.Tool.Confirm.ID
			if blk.Tool.Status != ToolStatusPendingConfirm {
				t.Fatalf("status = %q", blk.Tool.Status)
			}
		}
	}
	if cfmID == "" {
		t.Fatalf("expected confirmation card, got %+v", snap.Messages[1].Blocks)
	}

	// Scope drift between preview and confirmation must reject cleanly.
	b.preview.InventoryVersion = "inv-changed"
	if _, err := svc.Confirm(context.Background(), cfmID, true); err != nil {
		t.Fatal(err)
	}
	snap = waitIdle(t, svc)
	if b.cfg.Watch.AutoPost {
		t.Fatal("stale preview still enabled auto_post")
	}
	if snap.Messages[1].Blocks[0].Tool.Status != ToolStatusError {
		t.Fatalf("expected error on stale preview, got %+v", snap.Messages[1].Blocks[0].Tool)
	}

	// Now test draft post confirmation happy path + rejection path.
	svc2 := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: scriptedStream(
			[]llm.Event{
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-post", Name: "manage_draft",
					Args: `{"action":"post","draft_id":"draft-1"}`,
				}},
			},
			[]llm.Event{
				{Kind: llm.EventTextDelta, Text: "Published!"},
			},
		),
	})
	if _, err := svc2.SendMessage("Post draft-1", ""); err != nil {
		t.Fatal(err)
	}
	snap2 := waitIdle(t, svc2)
	if len(b.postedIDs) != 0 {
		t.Fatal("posted without confirmation")
	}
	postCfm := snap2.Messages[1].Blocks[0].Tool.Confirm.ID
	if _, err := svc2.Confirm(context.Background(), postCfm, true); err != nil {
		t.Fatal(err)
	}
	snap2 = waitIdle(t, svc2)
	if !slices.Equal(b.postedIDs, []string{"draft-1"}) {
		t.Fatalf("posted = %v", b.postedIDs)
	}
	if got := snap2.Messages[1].Blocks[len(snap2.Messages[1].Blocks)-1].Text; got != "Published!" {
		t.Fatalf("followup = %q", got)
	}
}

func TestSupersedingPendingConfirmKeepsTranscriptValid(t *testing.T) {
	b := newFakeBackend()
	var seenMessages []llm.Message
	var mu sync.Mutex
	round := 0
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
			mu.Lock()
			r := round
			round++
			seenMessages = slices.Clone(req.Messages)
			mu.Unlock()
			if r == 0 {
				return sel, func(yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
						Index: 0, ID: "tc-del", Name: "manage_models",
						Args: `{"delete_pool":"fast"}`,
					}}, nil)
				}, nil
			}
			return sel, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "Okay, skipped deleting @fast."}, nil)
			}, nil
		},
	})

	if _, err := svc.SendMessage("Delete pool fast", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)
	if _, ok := b.cfg.Pools["fast"]; !ok {
		t.Fatal("deleted pool without confirmation")
	}

	// Instead of clicking confirm, user sends a new message.
	if _, err := svc.SendMessage("Never mind, keep it", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if snap.Messages[1].Blocks[0].Tool.Status != ToolStatusRejected {
		t.Fatalf("pending tool not superseded: %+v", snap.Messages[1].Blocks[0].Tool)
	}
	// Verify every tool_use in seenMessages has a matching tool_result.
	uses := map[string]bool{}
	results := map[string]bool{}
	for _, m := range seenMessages {
		for _, p := range m.Parts {
			if p.Kind == llm.PartToolUse && p.ToolUse != nil {
				uses[p.ToolUse.ID] = true
			}
			if p.Kind == llm.PartToolResult && p.ToolResult != nil {
				results[p.ToolResult.ToolUseID] = true
			}
		}
	}
	for id := range uses {
		if !results[id] {
			t.Fatalf("orphan tool_use %q in LLM messages", id)
		}
	}
	if _, err := svc.Confirm(context.Background(), "stale", true); !errors.Is(err, ErrConfirmNotFound) {
		t.Fatalf("expected ErrConfirmNotFound, got %v", err)
	}
}

func TestStopCancelsActiveStream(t *testing.T) {
	b := newFakeBackend()
	started := make(chan struct{})
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: func(ctx context.Context, _ store.Config, sel string, _ llm.Request) (string, iter.Seq2[llm.Event, error], error) {
			return sel, func(yield func(llm.Event, error) bool) {
				close(started)
				<-ctx.Done()
				yield(llm.Event{}, ctx.Err())
			}, nil
		},
	})
	if _, err := svc.SendMessage("Tell me a long story", ""); err != nil {
		t.Fatal(err)
	}
	<-started
	svc.Stop()
	snap := waitIdle(t, svc)
	if snap.Running {
		t.Fatal("expected stopped")
	}
	if strings.Contains(snap.Error, "canceled") {
		t.Fatalf("manual stop should not record an error: %q", snap.Error)
	}
}

type stoppedQueueBackend struct {
	*fakeBackend
	applied chan struct{}
	reply   error
}

func (b *stoppedQueueBackend) SetPaused(ctx context.Context, paused bool) error {
	if err := b.fakeBackend.SetPaused(ctx, paused); err != nil {
		return err
	}
	close(b.applied)
	<-ctx.Done()
	return b.reply
}

func (b *stoppedQueueBackend) BatchRetryFailed(ctx context.Context, _ string) (any, error) {
	close(b.applied)
	<-ctx.Done()
	return nil, b.reply
}

func TestStopDuringQueueWrite(t *testing.T) {
	for _, tt := range []struct {
		name   string
		args   string
		reply  error
		status string
		result string
		isErr  bool
		paused bool
	}{
		{"lost reply", `{"action":"pause_watch"}`, context.Canceled, ToolStatusError, "unknown", true, true},
		{"success", `{"action":"pause_watch"}`, nil, ToolStatusDone, "paused", false, true},
		{"preview canceled before commit", `{"action":"batch_retry_failed"}`, fmt.Errorf("%w: %w", ErrNotCommitted, context.Canceled), ToolStatusRejected, "canceled_by_user", false, false},
		{"validation error racing stop", `{"action":"batch_retry_failed"}`, errors.New("invalid repository"), ToolStatusError, "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &stoppedQueueBackend{newFakeBackend(), make(chan struct{}), tt.reply}
			dir := t.TempDir()
			s := NewService(Options{Backend: b, StateDir: dir, Stream: scriptedStream(
				desktopCall("manage_queue", tt.args),
			)})
			if _, err := s.SendMessage("queue", ""); err != nil {
				t.Fatal(err)
			}
			select {
			case <-b.applied:
			case <-time.After(5 * time.Second):
				s.Stop()
				t.Fatal("queue call never started")
			}
			s.Stop()
			waitIdle(t, s)
			for _, svc := range []*Service{s, NewService(Options{Backend: b, StateDir: dir})} {
				tb := svc.Snapshot().Messages[1].Blocks[0].Tool
				var out struct {
					Status string
					Error  string
				}
				if b.paused != tt.paused || svc.NeedsDecision() || tb.Status != tt.status || tb.IsError != tt.isErr ||
					json.Unmarshal([]byte(tb.Output), &out) != nil || out.Status != tt.result {
					t.Fatalf("incorrect queue result after stop: %+v", tb)
				}
				if tt.result == "" && !strings.Contains(out.Error, "invalid repository") {
					t.Fatalf("expected preserved error message, got %+v", tb)
				}
			}
		})
	}
}

func TestClearKeepsDrainingRunActiveUntilItExits(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	svc := NewService(Options{
		StateDir: t.TempDir(), Backend: newFakeBackend(),
		Stream: func(ctx context.Context, _ store.Config, selection string, _ llm.Request) (string, iter.Seq2[llm.Event, error], error) {
			return selection, func(yield func(llm.Event, error) bool) {
				close(started)
				<-ctx.Done()
				<-release
				yield(llm.Event{}, ctx.Err())
			}, nil
		},
	})
	if _, err := svc.SendMessage("Test shutdown", ""); err != nil {
		t.Fatal(err)
	}
	<-started
	if svc.Clear().Running || !svc.Active() {
		close(release)
		t.Fatal("clear lost track of a draining turn")
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for svc.Active() {
		if time.Now().After(deadline) {
			t.Fatal("finished turn still blocks shutdown")
		}
		time.Sleep(time.Millisecond)
	}
}

type blockingPostBackend struct {
	*fakeBackend
	started chan struct{}
}

func (backend *blockingPostBackend) ExecutePostDraft(ctx context.Context, _ PreparedPost) (any, error) {
	close(backend.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestConfirmRespectsStopAndClear(t *testing.T) {
	for _, action := range []string{"stop", "clear"} {
		t.Run(action, func(t *testing.T) {
			backend := &blockingPostBackend{fakeBackend: newFakeBackend(), started: make(chan struct{})}
			service := NewService(Options{
				Backend: backend,
				Stream: scriptedStream([]llm.Event{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					ID: "post", Name: "manage_draft", Args: `{"action":"post","draft_id":"draft-1"}`,
				}}}),
			})
			if _, err := service.SendMessage("Post draft-1", ""); err != nil {
				t.Fatal(err)
			}
			confirm := waitIdle(t, service).Messages[1].Blocks[0].Tool.Confirm
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := service.Confirm(ctx, confirm.ID, true)
				done <- err
			}()
			select {
			case <-backend.started:
			case <-ctx.Done():
				t.Fatal("confirmed action did not start")
			}
			if action == "stop" {
				service.Stop()
			} else {
				service.Clear()
			}
			select {
			case err := <-done:
				if err != nil || ctx.Err() != nil {
					t.Fatalf("cancellation did not reach backend: %v, %v", err, ctx.Err())
				}
			case <-ctx.Done():
				t.Fatal("canceled confirmation still executing")
			}
			snap := waitIdle(t, service)
			if service.Active() || action == "clear" && len(snap.Messages) != 0 {
				t.Fatal("canceled action leaked into the next conversation")
			}
			if action == "stop" && snap.Messages[1].Blocks[0].Tool.Status != ToolStatusError {
				t.Fatal("interrupted publication shown as successful")
			}
		})
	}
}

func TestSlowAssistantSubscriberKeepsTerminalEvents(t *testing.T) {
	for _, op := range []string{"done", "error", "cleared"} {
		service := NewService(Options{})
		_, events, unsubscribe := service.Subscribe()
		service.mu.Lock()
		for range cap(events) {
			service.broadcastLocked(StreamEvent{Op: "delta", Text: "chunk"})
		}
		snapshot := service.snapshotLocked()
		service.broadcastLocked(StreamEvent{Op: op, Snapshot: &snapshot, Error: "test"})
		service.mu.Unlock()
		unsubscribe()
		var last StreamEvent
		for event := range events {
			last = event
		}
		if last.Op != op || last.Snapshot == nil || last.Error != "test" {
			t.Fatalf("lost terminal %s: %+v", op, last)
		}
	}
}

func TestBuildLLMMessagesValidJSONArgs(t *testing.T) {
	msgs := []Message{
		{Role: "user", Blocks: []Block{{Kind: BlockText, Text: "hi"}}},
		{Role: "assistant", Blocks: []Block{
			{Kind: BlockText, Text: "checking"},
			{Kind: BlockTool, Tool: &ToolBlock{ID: "t1", Name: "get_status", Args: json.RawMessage(`{}`), Output: `{"ok":true}`}},
			{Kind: BlockText, Text: "all good"},
		}},
	}
	out := buildLLMMessages(msgs)
	if len(out) != 4 {
		t.Fatalf("len = %d, want 4: %+v", len(out), out)
	}
}

func TestManageModelsUpsertPreservesExplicitModelLimits(t *testing.T) {
	b := newFakeBackend()
	b.cfg.Models = map[string]store.ModelSettings{
		"openai/gpt-4.1": {
			ContextWindow: 64000,
			MaxOutput:     4096,
			Effort:        "low",
		},
	}
	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	outcome := svc.toolManageModels(context.Background(), "m1", "t1", json.RawMessage(`{"upsert_model_settings":{"model":"openai/gpt-4.1","effort":"high","max_concurrency":3}}`))
	if outcome.IsError {
		t.Fatalf("toolManageModels error: %s", outcome.Summary)
	}
	got := b.cfg.Models["openai/gpt-4.1"]
	if got.ContextWindow != 64000 || got.MaxOutput != 4096 || got.Effort != "high" || got.MaxConcurrency != 3 {
		t.Fatalf("upsert_model_settings cleared or altered limits: %+v", got)
	}
}
