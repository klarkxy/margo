package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"reflect"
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

func TestRunLoopPinsRoundRobinPoolAcrossToolRounds(t *testing.T) {
	llm.ResetPoolCursorsForTest()
	b := newFakeBackend()
	b.cfg.Model = "@rr"
	b.cfg.Pools = map[string]store.PoolConfig{
		"rr": {
			Models:   []string{"provider-a/model-1", "provider-b/model-2"},
			Strategy: store.PoolStrategyRoundRobin,
		},
	}

	var (
		mu         sync.Mutex
		calls      []string
		scriptIdx  int
		roundSteps = [][]llm.Event{
			// Turn 1: 3 rounds (2 tool calls + final text)
			{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "tc-1", Name: "get_status", Args: `{}`}}},
			{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "tc-2", Name: "list_repos", Args: `{}`}}},
			{{Kind: llm.EventTextDelta, Text: "Turn 1 complete."}},
			// Turn 2: 2 rounds (1 tool call + final text)
			{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "tc-3", Name: "get_status", Args: `{}`}}},
			{{Kind: llm.EventTextDelta, Text: "Turn 2 complete."}},
		}
	)

	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	svc.candidateStream = func(_ context.Context, _ store.Config, candidate string, _ llm.Request) (iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		calls = append(calls, candidate)
		evs := roundSteps[scriptIdx]
		scriptIdx++
		mu.Unlock()
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}, nil
	}

	if _, err := svc.SendMessage("Check status and repos", ""); err != nil {
		t.Fatal(err)
	}
	snap1 := waitIdle(t, svc)
	if snap1.Error != "" {
		t.Fatalf("turn 1 error: %s", snap1.Error)
	}
	if snap1.Messages[1].Model != "provider-a/model-1" {
		t.Fatalf("turn 1 model = %q, want provider-a/model-1", snap1.Messages[1].Model)
	}
	mu.Lock()
	turn1Calls := slices.Clone(calls)
	mu.Unlock()
	wantTurn1 := []string{"provider-a/model-1", "provider-a/model-1", "provider-a/model-1"}
	if !slices.Equal(turn1Calls, wantTurn1) {
		t.Fatalf("turn 1 candidates = %v, want %v", turn1Calls, wantTurn1)
	}

	// Next turn rotates round-robin once and pins all of its tool rounds to the second endpoint.
	if _, err := svc.SendMessage("Check again", ""); err != nil {
		t.Fatal(err)
	}
	snap2 := waitIdle(t, svc)
	if snap2.Error != "" {
		t.Fatalf("turn 2 error: %s", snap2.Error)
	}
	if snap2.Messages[3].Model != "provider-b/model-2" {
		t.Fatalf("turn 2 model = %q, want provider-b/model-2", snap2.Messages[3].Model)
	}
	mu.Lock()
	turn2Calls := slices.Clone(calls[len(turn1Calls):])
	mu.Unlock()
	wantTurn2 := []string{"provider-b/model-2", "provider-b/model-2"}
	if !slices.Equal(turn2Calls, wantTurn2) {
		t.Fatalf("turn 2 candidates = %v, want %v", turn2Calls, wantTurn2)
	}
}

func TestRunLoopFailoverPinsSucceededCandidateAcrossRemainingRounds(t *testing.T) {
	llm.ResetPoolCursorsForTest()
	b := newFakeBackend()
	b.cfg.Model = "@rr"
	b.cfg.Pools = map[string]store.PoolConfig{
		"rr": {
			Models:   []string{"provider-a/model-1", "provider-b/model-2", "provider-c/model-3"},
			Strategy: store.PoolStrategyRoundRobin,
		},
	}

	var (
		mu       sync.Mutex
		attempts []string
		step     int
	)
	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	svc.candidateStream = func(_ context.Context, _ store.Config, candidate string, _ llm.Request) (iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		attempts = append(attempts, candidate)
		curStep := step
		if candidate == "provider-a/model-1" && curStep == 0 {
			mu.Unlock()
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, Body: "service unavailable"})
			}, nil
		}
		step++
		mu.Unlock()

		var evs []llm.Event
		switch curStep {
		case 0:
			evs = []llm.Event{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "tc-1", Name: "get_status", Args: `{}`}}}
		case 1:
			evs = []llm.Event{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 0, ID: "tc-2", Name: "manage_draft", Args: `{"action":"post","draft_id":"draft-1"}`}}}
		default:
			evs = []llm.Event{{Kind: llm.EventTextDelta, Text: "Published."}}
		}
		return func(yield func(llm.Event, error) bool) {
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}, nil
	}

	if _, err := svc.SendMessage("Check status then post draft-1", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("unexpected error: %s", snap.Error)
	}
	if snap.Messages[1].Model != "provider-b/model-2" {
		t.Fatalf("model = %q, want provider-b/model-2", snap.Messages[1].Model)
	}

	// Confirm the pending draft post and ensure the resumed loop also stays pinned to provider-b/model-2.
	var confirmID string
	for _, blk := range snap.Messages[1].Blocks {
		if blk.Tool != nil && blk.Tool.Confirm != nil {
			confirmID = blk.Tool.Confirm.ID
		}
	}
	if confirmID == "" {
		t.Fatalf("expected confirmation block, got %+v", snap.Messages[1].Blocks)
	}
	if _, err := svc.Confirm(context.Background(), confirmID, true); err != nil {
		t.Fatal(err)
	}
	snap = waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("post-confirm error: %s", snap.Error)
	}

	mu.Lock()
	gotAttempts := slices.Clone(attempts)
	mu.Unlock()
	// Round 0 fails on provider-a/model-1 and fails over to provider-b/model-2;
	// Round 1 and the post-confirm resumed round must stay pinned to provider-b/model-2.
	wantAttempts := []string{
		"provider-a/model-1",
		"provider-b/model-2",
		"provider-b/model-2",
		"provider-b/model-2",
	}
	if !slices.Equal(gotAttempts, wantAttempts) {
		t.Fatalf("candidate attempts = %v, want %v", gotAttempts, wantAttempts)
	}
}

func TestReasoningPreservedAcrossToolRoundsAndReload(t *testing.T) {
	dir := t.TempDir()
	b := newFakeBackend()

	var (
		mu       sync.Mutex
		seenReqs [][]llm.Message
		round    int
	)
	redactedRaw := json.RawMessage(`{"type":"redacted_thinking","data":"opaque-payload"}`)
	streamFn := func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		r := round
		round++
		seenReqs = append(seenReqs, slices.Clone(req.Messages))
		mu.Unlock()

		var evs []llm.Event
		switch r {
		case 0:
			// Anthropic-style streaming reasoning + redacted block before text and tool call.
			evs = []llm.Event{
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, TextDelta: "first "}},
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, TextDelta: "thought", SignatureDelta: "sig-"}},
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, SignatureDelta: "part1"}},
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 1, Protocol: llm.ProtocolAnthropic, Raw: redactedRaw, Complete: true}},
				{Kind: llm.EventTextDelta, Text: "Checking status..."},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 2, ID: "tc-1", Name: "get_status", Args: `{}`}},
			}
		case 1:
			// OpenAI Responses-style text + tool call followed by completed encrypted reasoning block.
			evs = []llm.Event{
				{Kind: llm.EventTextDelta, Index: 1, HasIndex: true, Phase: "commentary", PhaseModel: "provider-a/model-1", PhaseProto: llm.ProtocolOpenAIResponses, Text: "Checking repos..."},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 2, ID: "tc-2", Name: "list_repos", Args: `{}`}},
				{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
					Index:            0,
					Protocol:         llm.ProtocolOpenAIResponses,
					Model:            "provider-a/model-1",
					EncryptedContent: "enc-xyz",
					Complete:         true,
				}},
			}
		case 2:
			evs = []llm.Event{
				{Kind: llm.EventReasoningDelta, Text: "final reasoning", Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolOpenAIChat, TextDelta: "final reasoning"}},
				{Kind: llm.EventTextDelta, Text: "All done."},
			}
		default:
			evs = []llm.Event{{Kind: llm.EventTextDelta, Text: "Follow-up reply."}}
		}
		return sel, func(yield func(llm.Event, error) bool) {
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}, nil
	}

	svc := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	_, subCh, unsub := svc.Subscribe()
	defer unsub()

	if _, err := svc.SendMessage("Inspect service", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("unexpected error: %s", snap.Error)
	}

	// Snapshot must hide internal BlockReasoning blocks so UI block indices remain stable.
	for _, blk := range snap.Messages[1].Blocks {
		if blk.Kind == BlockReasoning {
			t.Fatalf("public snapshot leaked BlockReasoning: %+v", snap.Messages[1].Blocks)
		}
	}
	// Visible blocks in snapshot: Text("Checking status..."), Tool(tc-1), Text("Checking repos..."), Tool(tc-2), Text("All done.").
	if len(snap.Messages[1].Blocks) != 5 {
		t.Fatalf("visible blocks = %d, want 5: %+v", len(snap.Messages[1].Blocks), snap.Messages[1].Blocks)
	}
	var deltaIndices []int
	for len(subCh) > 0 {
		ev := <-subCh
		if ev.Op == "delta" {
			deltaIndices = append(deltaIndices, ev.BlockIndex)
		}
	}
	if !slices.Equal(deltaIndices, []int{0, 2, 4}) {
		t.Fatalf("delta block indices = %v, want [0 2 4]", deltaIndices)
	}

	mu.Lock()
	reqs := slices.Clone(seenReqs)
	mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}

	// Round 1 must receive Round 0's assistant turn with both reasoning blocks before text and tool_use.
	r1Asst := reqs[1][1]
	if r1Asst.Role != "assistant" || len(r1Asst.Parts) != 4 {
		t.Fatalf("round 1 assistant parts = %+v", r1Asst)
	}
	if r1Asst.Parts[0].Kind != llm.PartReasoning || r1Asst.Parts[0].Reasoning == nil ||
		r1Asst.Parts[0].Reasoning.Protocol != llm.ProtocolAnthropic ||
		r1Asst.Parts[0].Reasoning.Text != "first thought" ||
		r1Asst.Parts[0].Reasoning.Signature != "sig-part1" {
		t.Fatalf("part[0] = %+v", r1Asst.Parts[0])
	}
	if r1Asst.Parts[1].Kind != llm.PartReasoning || r1Asst.Parts[1].Reasoning == nil ||
		string(r1Asst.Parts[1].Reasoning.Raw) != string(redactedRaw) {
		t.Fatalf("part[1] = %+v", r1Asst.Parts[1])
	}
	if r1Asst.Parts[2].Kind != llm.PartText || r1Asst.Parts[2].Text != "Checking status..." {
		t.Fatalf("part[2] = %+v", r1Asst.Parts[2])
	}
	if r1Asst.Parts[3].Kind != llm.PartToolUse || r1Asst.Parts[3].ToolUse == nil ||
		r1Asst.Parts[3].ToolUse.ID != "tc-1" || r1Asst.Parts[3].ToolUse.Index != 2 {
		t.Fatalf("part[3] = %+v", r1Asst.Parts[3])
	}

	// Round 2 must preserve Round 0's prefix and include Round 1's Responses reasoning + text phase/index + tool index.
	if !reflect.DeepEqual(reqs[2][:3], reqs[1][:3]) {
		t.Fatalf("round 2 broke round 1 prefix:\nwant: %+v\ngot:  %+v", reqs[1][:3], reqs[2][:3])
	}
	r2Asst := reqs[2][3]
	if r2Asst.Role != "assistant" || len(r2Asst.Parts) != 3 {
		t.Fatalf("round 2 assistant parts = %+v", r2Asst)
	}
	if r2Asst.Parts[0].Kind != llm.PartText || !r2Asst.Parts[0].HasIndex || r2Asst.Parts[0].Index != 1 || r2Asst.Parts[0].Phase != "commentary" {
		t.Fatalf("round 2 part[0] = %+v", r2Asst.Parts[0])
	}
	if r2Asst.Parts[1].Kind != llm.PartReasoning || r2Asst.Parts[1].Reasoning == nil ||
		r2Asst.Parts[1].Reasoning.Protocol != llm.ProtocolOpenAIResponses ||
		r2Asst.Parts[1].Reasoning.Model != "provider-a/model-1" ||
		r2Asst.Parts[1].Reasoning.EncryptedContent != "enc-xyz" {
		t.Fatalf("round 2 part[1] = %+v", r2Asst.Parts[1])
	}
	if r2Asst.Parts[2].Kind != llm.PartToolUse || r2Asst.Parts[2].ToolUse == nil || r2Asst.Parts[2].ToolUse.Index != 2 {
		t.Fatalf("round 2 part[2] = %+v", r2Asst.Parts[2])
	}

	// Reload service from StateDir and verify persisted reasoning replays on the next turn.
	restarted := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	if _, err := restarted.SendMessage("Follow up", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, restarted)

	mu.Lock()
	afterReload := slices.Clone(seenReqs[3])
	mu.Unlock()
	if !reflect.DeepEqual(afterReload[:5], reqs[2][:5]) {
		t.Fatalf("reloaded prefix mismatch:\nwant: %+v\ngot:  %+v", reqs[2][:5], afterReload[:5])
	}
	finalAsst := afterReload[5]
	if finalAsst.Role != "assistant" || len(finalAsst.Parts) != 2 ||
		finalAsst.Parts[0].Kind != llm.PartReasoning || finalAsst.Parts[0].Reasoning == nil ||
		finalAsst.Parts[0].Reasoning.Text != "final reasoning" ||
		finalAsst.Parts[1].Kind != llm.PartText || finalAsst.Parts[1].Text != "All done." {
		t.Fatalf("reloaded final assistant message = %+v", finalAsst)
	}
}

func TestChunkedHistoryTrimmingPreservesPrefixAcrossTurnsAndReload(t *testing.T) {
	// 1. Deterministic unit test of chunked epoch anchor behavior.
	const (
		maxChars    = 1000
		targetChars = 650
	)
	makeTurn := func(n int) []Message {
		uText := fmt.Sprintf("u%02d:%s", n, strings.Repeat("a", 46)) // 50 chars
		aText := fmt.Sprintf("a%02d:%s", n, strings.Repeat("b", 46)) // 50 chars
		return []Message{
			{ID: fmt.Sprintf("u-%d", n), Role: "user", Blocks: []Block{{Kind: BlockText, Text: uText}}},
			{ID: fmt.Sprintf("a-%d", n), Role: "assistant", Blocks: []Block{{Kind: BlockText, Text: aText}}},
		}
	}

	var history []Message
	anchor := ""
	for turn := 1; turn <= 10; turn++ {
		history = append(history, makeTurn(turn)...)
	}
	msgs, nextAnchor := buildLLMMessagesWithAnchor(history, anchor, maxChars, targetChars)
	if nextAnchor != "" || len(msgs) != 20 {
		t.Fatalf("under limit: anchor=%q len=%d, want \"\", 20", nextAnchor, len(msgs))
	}

	// Turn 11 pushes total to 1100 > 1000 -> trims once in a chunk down to <= 650 (turns 6..11 = 600 chars).
	history = append(history, makeTurn(11)...)
	msgs11, anchor := buildLLMMessagesWithAnchor(history, anchor, maxChars, targetChars)
	if anchor != "u-6" {
		t.Fatalf("turn 11 anchor = %q, want u-6", anchor)
	}
	if len(msgs11) != 12 || !strings.HasPrefix(msgs11[0].Parts[0].Text, "u06:") {
		t.Fatalf("turn 11 msgs = len %d first=%q", len(msgs11), msgs11[0].Parts[0].Text)
	}

	// Consecutive turns 12..15 grow kept suffix from 700 -> 1000 (<= maxChars):
	// anchor MUST remain "u-6" and prefix MUST stay identical on every turn!
	prev := msgs11
	for turn := 12; turn <= 15; turn++ {
		history = append(history, makeTurn(turn)...)
		cur, next := buildLLMMessagesWithAnchor(history, anchor, maxChars, targetChars)
		if next != "u-6" {
			t.Fatalf("turn %d shifted anchor to %q, want u-6", turn, next)
		}
		if !reflect.DeepEqual(cur[:len(prev)], prev) {
			t.Fatalf("turn %d busted prefix:\nprev: %+v\ncur:  %+v", turn, prev, cur[:len(prev)])
		}
		prev = cur
		anchor = next
	}

	// Turn 16 pushes kept suffix to 1100 > 1000 -> next trim epoch drops turns 6..10 in one chunk.
	history = append(history, makeTurn(16)...)
	msgs16, anchor := buildLLMMessagesWithAnchor(history, anchor, maxChars, targetChars)
	if anchor != "u-11" {
		t.Fatalf("turn 16 anchor = %q, want u-11", anchor)
	}
	if len(msgs16) != 12 || !strings.HasPrefix(msgs16[0].Parts[0].Text, "u11:") {
		t.Fatalf("turn 16 msgs = len %d first=%q", len(msgs16), msgs16[0].Parts[0].Text)
	}

	// Turn 17 stays pinned to "u-11" with identical prefix to Turn 16.
	history = append(history, makeTurn(17)...)
	msgs17, nextAnchor := buildLLMMessagesWithAnchor(history, anchor, maxChars, targetChars)
	if nextAnchor != "u-11" || !reflect.DeepEqual(msgs17[:len(msgs16)], msgs16) {
		t.Fatalf("turn 17 broke new epoch prefix: anchor=%q", nextAnchor)
	}

	// 2. End-to-end Service persistence test across SendMessage turns and restart.
	dir := t.TempDir()
	b := newFakeBackend()
	var (
		mu       sync.Mutex
		captured [][]llm.Message
	)
	replyBody := strings.Repeat("r", 15_000)
	streamFn := func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		captured = append(captured, slices.Clone(req.Messages))
		mu.Unlock()
		return sel, func(yield func(llm.Event, error) bool) {
			yield(llm.Event{Kind: llm.EventTextDelta, Text: replyBody}, nil)
		}, nil
	}

	svc := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	// 5 turns x ~30K chars (15K user + 15K assistant) exceeds maxHistoryChars (120K) on turn 5.
	for i := 1; i <= 5; i++ {
		prompt := fmt.Sprintf("turn-%02d:%s", i, strings.Repeat("u", 15_000))
		if _, err := svc.SendMessage(prompt, ""); err != nil {
			t.Fatal(err)
		}
		_ = waitIdle(t, svc)
	}
	// Turn 5 triggered a chunked trim; now send Turn 6 (small turn, stays within headroom)
	// and verify the prefix sent on Turn 6 starts with the exact same messages as Turn 5.
	if _, err := svc.SendMessage("turn-06:short follow-up", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)

	// Restart service from StateDir and send Turn 7; persisted anchor must keep the exact same prefix!
	restarted := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	if _, err := restarted.SendMessage("turn-07:after reload", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, restarted)

	mu.Lock()
	reqs := slices.Clone(captured)
	mu.Unlock()
	if len(reqs) != 7 {
		t.Fatalf("captured requests = %d, want 7", len(reqs))
	}
	req5, req6, req7 := reqs[4], reqs[5], reqs[6]
	if strings.HasPrefix(req5[0].Parts[0].Text, "turn-01:") {
		t.Fatalf("expected turn 5 to trim oldest turns, still starts at %q", req5[0].Parts[0].Text[:12])
	}
	if !reflect.DeepEqual(req6[:len(req5)], req5) {
		t.Fatalf("turn 6 did not preserve turn 5 trimmed prefix (len5=%d len6=%d)", len(req5), len(req6))
	}
	if !reflect.DeepEqual(req7[:len(req6)], req6) {
		t.Fatalf("turn 7 after reload did not preserve turn 6 trimmed prefix (len6=%d len7=%d)", len(req6), len(req7))
	}
}

func TestFailoverDiscardsHiddenReasoningBeforeError(t *testing.T) {
	llm.ResetPoolCursorsForTest()
	b := newFakeBackend()
	b.cfg.Model = "@rr"
	b.cfg.Pools = map[string]store.PoolConfig{
		"rr": {
			Models:   []string{"provider-a/model-1", "provider-b/model-2"},
			Strategy: store.PoolStrategyRoundRobin,
		},
	}

	var (
		mu       sync.Mutex
		attempts []string
		seenReqs [][]llm.Message
		round    int
	)
	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	svc.candidateStream = func(_ context.Context, _ store.Config, candidate string, req llm.Request) (iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		attempts = append(attempts, candidate)
		curRound := round
		if candidate == "provider-a/model-1" && curRound == 0 {
			mu.Unlock()
			return func(yield func(llm.Event, error) bool) {
				// Emit only hidden reasoning before a failover-eligible error.
				if !yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
					Index: 0, Protocol: llm.ProtocolOpenAIChat, TextDelta: "aborted reasoning from A",
				}}, nil) {
					return
				}
				yield(llm.Event{}, &llm.HTTPError{StatusCode: 503, Body: "overloaded"})
			}, nil
		}
		seenReqs = append(seenReqs, slices.Clone(req.Messages))
		round++
		mu.Unlock()

		if curRound == 0 {
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
					Index: 0, Protocol: llm.ProtocolOpenAIChat, TextDelta: "clean reasoning from B",
				}}, nil)
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-1", Name: "get_status", Args: `{}`,
				}}, nil)
			}, nil
		}
		return func(yield func(llm.Event, error) bool) {
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "Done."}, nil)
		}, nil
	}

	if _, err := svc.SendMessage("Check status", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("unexpected error: %s", snap.Error)
	}

	mu.Lock()
	gotAttempts := slices.Clone(attempts)
	reqs := slices.Clone(seenReqs)
	mu.Unlock()
	if !slices.Equal(gotAttempts, []string{"provider-a/model-1", "provider-b/model-2", "provider-b/model-2"}) {
		t.Fatalf("attempts = %v", gotAttempts)
	}
	if len(reqs) != 2 || len(reqs[1]) < 2 {
		t.Fatalf("unexpected seenReqs: %+v", reqs)
	}
	asstParts := reqs[1][1].Parts
	if len(asstParts) != 2 || asstParts[0].Kind != llm.PartReasoning || asstParts[0].Reasoning.Text != "clean reasoning from B" {
		t.Fatalf("failed primary reasoning leaked or missing backup reasoning: %+v", asstParts)
	}
}

func TestConfirmRespectsPoolSwitchWhileAwaitingConfirmation(t *testing.T) {
	llm.ResetPoolCursorsForTest()
	b := newFakeBackend()
	b.cfg.Model = "@poolA"
	b.cfg.Pools = map[string]store.PoolConfig{
		"poolA": {Models: []string{"provider-a/model-1", "provider-b/model-2"}, Strategy: store.PoolStrategyFailover},
		"poolB": {Models: []string{"provider-c/model-3", "provider-a/model-1"}, Strategy: store.PoolStrategyFailover},
	}

	var (
		mu       sync.Mutex
		attempts []string
		step     int
	)
	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	svc.candidateStream = func(_ context.Context, _ store.Config, candidate string, _ llm.Request) (iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		attempts = append(attempts, candidate)
		cur := step
		step++
		mu.Unlock()
		if cur == 0 {
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-post", Name: "manage_draft", Args: `{"action":"post","draft_id":"draft-1"}`,
				}}, nil)
			}, nil
		}
		return func(yield func(llm.Event, error) bool) {
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "Posted."}, nil)
		}, nil
	}

	if _, err := svc.SendMessage("Post draft-1", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	confirmID := snap.Messages[1].Blocks[0].Tool.Confirm.ID

	// Switch to @poolB before approving confirmation: must prefer provider-c/model-3 over old provider-a/model-1.
	svc.SetModel("@poolB")
	if _, err := svc.Confirm(context.Background(), confirmID, true); err != nil {
		t.Fatal(err)
	}
	snap = waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("post-confirm error: %s", snap.Error)
	}
	mu.Lock()
	got := slices.Clone(attempts)
	mu.Unlock()
	if !slices.Equal(got, []string{"provider-a/model-1", "provider-c/model-3"}) {
		t.Fatalf("attempts = %v, want [provider-a/model-1 provider-c/model-3]", got)
	}
}

func TestPoolConfigEditMidTurnRefreshesPinnedCandidates(t *testing.T) {
	llm.ResetPoolCursorsForTest()
	b := newFakeBackend()
	b.cfg.Model = "@rr"
	b.cfg.Providers = []store.ProviderConfig{
		{Name: "provider-a", BaseURL: "https://a.example"},
		{Name: "provider-b", BaseURL: "https://b.example"},
		{Name: "provider-c", BaseURL: "https://c.example"},
	}
	b.cfg.Pools = map[string]store.PoolConfig{
		"rr": {Models: []string{"provider-a/model-1", "provider-b/model-2"}, Strategy: store.PoolStrategyRoundRobin},
	}

	var (
		mu       sync.Mutex
		attempts []string
		step     int
	)
	svc := NewService(Options{StateDir: t.TempDir(), Backend: b})
	svc.candidateStream = func(_ context.Context, _ store.Config, candidate string, _ llm.Request) (iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		attempts = append(attempts, candidate)
		cur := step
		step++
		mu.Unlock()
		switch cur {
		case 0:
			// Update @rr to keep provider-a/model-1 and change backup to provider-c/model-3.
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-1", Name: "manage_models",
					Args: `{"upsert_pool":{"name":"rr","models":["provider-c/model-3","provider-a/model-1"],"strategy":"failover"}}`,
				}}, nil)
			}, nil
		case 1:
			// Now remove provider-a/model-1 from @rr altogether.
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-2", Name: "manage_models",
					Args: `{"upsert_pool":{"name":"rr","models":["provider-c/model-3"],"strategy":"failover"}}`,
				}}, nil)
			}, nil
		default:
			return func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "Pool updated."}, nil)
			}, nil
		}
	}

	if _, err := svc.SendMessage("Update pool rr", ""); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, svc)
	if snap.Error != "" {
		t.Fatalf("unexpected error: %s", snap.Error)
	}
	mu.Lock()
	got := slices.Clone(attempts)
	mu.Unlock()
	// Round 0: provider-a/model-1
	// Round 1: provider-a/model-1 kept first since still in edited pool
	// Round 2: provider-a/model-1 was removed -> switches immediately to provider-c/model-3
	want := []string{"provider-a/model-1", "provider-a/model-1", "provider-c/model-3"}
	if !slices.Equal(got, want) {
		t.Fatalf("attempts = %v, want %v", got, want)
	}
}

func TestTextMessageIDPhaseMetadataAndInterleavedReasoning(t *testing.T) {
	b := newFakeBackend()
	var (
		mu       sync.Mutex
		seenReqs [][]llm.Message
		round    int
	)
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
			mu.Lock()
			r := round
			round++
			seenReqs = append(seenReqs, slices.Clone(req.Messages))
			mu.Unlock()
			switch r {
			case 0:
				return sel, func(yield func(llm.Event, error) bool) {
					// Two distinct Responses MessageIDs with delayed metadata on the first item.
					yield(llm.Event{Kind: llm.EventTextDelta, MessageID: "m-1", Text: "first "}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, MessageID: "m-2", Text: "second"}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, MessageID: "m-1", Text: "item"}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, MessageID: "m-1", Index: 1, HasIndex: true, Phase: "commentary"}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, MessageID: "m-2", Index: 2, HasIndex: true, Phase: "final_answer"}, nil)
					yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 3, ID: "tc-1", Name: "get_status", Args: `{}`}}, nil)
				}, nil
			case 1:
				return sel, func(yield func(llm.Event, error) bool) {
					// Interleaved unindexed text -> reasoning -> unindexed text.
					yield(llm.Event{Kind: llm.EventTextDelta, Text: "before "}, nil)
					yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, TextDelta: "mid ", SignatureDelta: "s1"}}, nil)
					yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{Index: 0, Protocol: llm.ProtocolAnthropic, TextDelta: "thought"}}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, Text: "after"}, nil)
					yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: 1, ID: "tc-2", Name: "list_repos", Args: `{}`}}, nil)
				}, nil
			default:
				return sel, func(yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventTextDelta, Text: "Done."}, nil)
				}, nil
			}
		},
	})

	if _, err := svc.SendMessage("Run check", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)

	mu.Lock()
	reqs := slices.Clone(seenReqs)
	mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}

	// Round 1 sees two separate MessageID text parts with accurate delayed phases.
	r0 := reqs[1][1]
	if len(r0.Parts) != 3 ||
		r0.Parts[0].Kind != llm.PartText || r0.Parts[0].Text != "first item" || r0.Parts[0].Phase != "commentary" || r0.Parts[0].Index != 1 ||
		r0.Parts[1].Kind != llm.PartText || r0.Parts[1].Text != "second" || r0.Parts[1].Phase != "final_answer" || r0.Parts[1].Index != 2 {
		t.Fatalf("round 0 distinct MessageID parts = %+v", r0.Parts)
	}

	// Round 2 sees interleaved [Text("before "), Reasoning("mid thought"), Text("after"), ToolUse].
	r1 := reqs[2][3]
	if len(r1.Parts) != 4 ||
		r1.Parts[0].Kind != llm.PartText || r1.Parts[0].Text != "before " ||
		r1.Parts[1].Kind != llm.PartReasoning || r1.Parts[1].Reasoning.Text != "mid thought" ||
		r1.Parts[2].Kind != llm.PartText || r1.Parts[2].Text != "after" ||
		r1.Parts[3].Kind != llm.PartToolUse {
		t.Fatalf("round 1 interleaved parts = %+v", r1.Parts)
	}
}

func TestHiddenReasoningFilteredAcrossProviderSwitchSameProtocol(t *testing.T) {
	b := newFakeBackend()
	b.cfg.Model = "provider-a/model-1"

	var (
		mu       sync.Mutex
		seenReqs [][]llm.Message
		step     int
	)
	svc := NewService(Options{
		StateDir: t.TempDir(),
		Backend:  b,
		Stream: func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
			mu.Lock()
			cur := step
			step++
			seenReqs = append(seenReqs, slices.Clone(req.Messages))
			mu.Unlock()
			if cur == 0 {
				return sel, func(yield func(llm.Event, error) bool) {
					yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
						Index: 0, Protocol: llm.ProtocolOpenAIChat, TextDelta: "secret provider-a thought",
					}}, nil)
					yield(llm.Event{Kind: llm.EventTextDelta, Text: "Visible reply from A."}, nil)
				}, nil
			}
			return sel, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "Reply from B."}, nil)
			}, nil
		},
	})

	if _, err := svc.SendMessage("Hello A", "provider-a/model-1"); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)

	// Switch to provider-b/model-2 (same openai-chat protocol): hidden reasoning from provider-a must be filtered out.
	if _, err := svc.SendMessage("Hello B", "provider-b/model-2"); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)

	mu.Lock()
	turn2 := slices.Clone(seenReqs[1])
	mu.Unlock()
	if len(turn2) != 3 {
		t.Fatalf("turn 2 len = %d, want 3: %+v", len(turn2), turn2)
	}
	if len(turn2[1].Parts) != 1 || turn2[1].Parts[0].Kind != llm.PartText || turn2[1].Parts[0].Text != "Visible reply from A." {
		t.Fatalf("provider-a hidden reasoning leaked to provider-b: %+v", turn2[1].Parts)
	}
}

func TestLegacyRoundZeroConfirmationFollowedByPureToolRoundFlushes(t *testing.T) {
	msgs := []Message{
		{ID: "u-1", Role: "user", Blocks: []Block{{Kind: BlockText, Text: "do it"}}},
		{ID: "a-1", Role: "assistant", Blocks: []Block{
			// Two legacy Round==0 tool calls stay grouped.
			{Kind: BlockTool, Round: 0, Tool: &ToolBlock{ID: "t0a", Name: "get_status", Args: json.RawMessage(`{}`), Output: `{"ok":1}`}},
			{Kind: BlockTool, Round: 0, Tool: &ToolBlock{ID: "t0b", Name: "list_repos", Args: json.RawMessage(`{}`), Output: `{"ok":2}`}},
			// Resumed pure tool round (Round==1) must flush into a new assistant + tool_result turn.
			{Kind: BlockTool, Round: 1, Tool: &ToolBlock{ID: "t1", Name: "get_status", Args: json.RawMessage(`{}`), Output: `{"ok":3}`}},
		}},
	}
	out := buildLLMMessages(msgs)
	if len(out) != 5 {
		t.Fatalf("len = %d, want 5 (user, asst[t0a,t0b], tool_res[t0a,t0b], asst[t1], tool_res[t1]): %+v", len(out), out)
	}
	if len(out[1].Parts) != 2 || len(out[2].Parts) != 2 || len(out[3].Parts) != 1 || len(out[4].Parts) != 1 {
		t.Fatalf("unexpected round grouping: %+v", out)
	}
}

func TestLLMMessageSizeCountsReasoningSignatureAndRawWithoutDoubleCount(t *testing.T) {
	enc := "encrypted-blob-12345"
	rawWithEnc := json.RawMessage(`{"type":"reasoning","encrypted_content":"` + enc + `"}`)
	rawSeparate := json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`)

	m1 := llm.Message{Role: "assistant", Parts: []llm.Part{{
		Kind: llm.PartReasoning,
		Reasoning: &llm.ReasoningBlock{
			Text:             "thought",
			Signature:        "sig-abcdef",
			EncryptedContent: enc,
			Raw:              rawWithEnc,
		},
	}}}
	want1 := len("thought") + len("sig-abcdef") + len(rawWithEnc)
	if got := llmMessageSize(m1); got != want1 {
		t.Fatalf("size with embedded encrypted_content = %d, want %d", got, want1)
	}

	m2 := llm.Message{Role: "assistant", Parts: []llm.Part{{
		Kind: llm.PartReasoning,
		Reasoning: &llm.ReasoningBlock{
			Text:             "thought",
			Signature:        "sig-abcdef",
			EncryptedContent: enc,
			Raw:              rawSeparate,
		},
	}}}
	want2 := len("thought") + len("sig-abcdef") + len(enc) + len(rawSeparate)
	if got := llmMessageSize(m2); got != want2 {
		t.Fatalf("size with separate raw = %d, want %d", got, want2)
	}
}

func TestToolArgsAndReasoningRawPreserveExactBytesAcrossSaveReload(t *testing.T) {
	dir := t.TempDir()
	b := newFakeBackend()
	var (
		mu       sync.Mutex
		seenReqs [][]llm.Message
		round    int
	)
	spacedArgs := "{\n  \"repo\": \"acme/app\",\n  \"query\": \"a < b && c > d\"\n}"
	spacedRaw := json.RawMessage("{\n  \"type\": \"redacted_thinking\",\n  \"data\": \"x < y & z > w\"\n}")

	streamFn := func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		r := round
		round++
		seenReqs = append(seenReqs, slices.Clone(req.Messages))
		mu.Unlock()
		switch r {
		case 0:
			return sel, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventReasoningDelta, Reasoning: &llm.ReasoningBlock{
					Index: 0, Protocol: llm.ProtocolAnthropic, Raw: spacedRaw, Complete: true,
				}}, nil)
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 1, ID: "tc-html", Name: "list_repos", Args: spacedArgs,
				}}, nil)
			}, nil
		case 1:
			return sel, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "Listed."}, nil)
			}, nil
		default:
			return sel, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "After reload."}, nil)
			}, nil
		}
	}

	svc := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	if _, err := svc.SendMessage("Find repos", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, svc)

	restarted := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	if _, err := restarted.SendMessage("Follow up", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, restarted)

	mu.Lock()
	inMem := seenReqs[1][1]
	reloaded := seenReqs[2][1]
	mu.Unlock()

	if string(inMem.Parts[0].Reasoning.Raw) != string(reloaded.Parts[0].Reasoning.Raw) {
		t.Fatalf("reasoning raw drifted across reload:\ninMem:    %s\nreloaded: %s", inMem.Parts[0].Reasoning.Raw, reloaded.Parts[0].Reasoning.Raw)
	}
	if strings.Contains(string(reloaded.Parts[0].Reasoning.Raw), `\u003c`) {
		t.Fatalf("reasoning raw HTML-escaped on reload: %s", reloaded.Parts[0].Reasoning.Raw)
	}
	if string(inMem.Parts[1].ToolUse.Args) != string(reloaded.Parts[1].ToolUse.Args) {
		t.Fatalf("tool args drifted across reload:\ninMem:    %s\nreloaded: %s", inMem.Parts[1].ToolUse.Args, reloaded.Parts[1].ToolUse.Args)
	}
	if strings.Contains(string(reloaded.Parts[1].ToolUse.Args), `\u003c`) {
		t.Fatalf("tool args HTML-escaped on reload: %s", reloaded.Parts[1].ToolUse.Args)
	}
}

func TestInMemoryAndPersistedRetentionStayAlignedAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	b := newFakeBackend()
	var (
		mu       sync.Mutex
		captured [][]llm.Message
	)
	streamFn := func(_ context.Context, _ store.Config, sel string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		mu.Lock()
		captured = append(captured, slices.Clone(req.Messages))
		mu.Unlock()
		return sel, func(yield func(llm.Event, error) bool) {
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "ok"}, nil)
		}, nil
	}

	svc := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	// 41 turns = 82 messages > maxPersistedMessages (80), triggering chunked retention trim.
	for i := 1; i <= 44; i++ {
		if _, err := svc.SendMessage(fmt.Sprintf("msg-%02d", i), ""); err != nil {
			t.Fatal(err)
		}
		_ = waitIdle(t, svc)
	}
	snapBefore := svc.Snapshot()
	if len(snapBefore.Messages) > maxPersistedMessages {
		t.Fatalf("in-memory messages = %d > maxPersistedMessages (%d)", len(snapBefore.Messages), maxPersistedMessages)
	}

	// Turns 42, 43, 44 after the retention trim on turn 41 must keep the exact same prefix.
	mu.Lock()
	req41, req42, req43, req44 := captured[40], captured[41], captured[42], captured[43]
	mu.Unlock()
	if !reflect.DeepEqual(req42[:len(req41)], req41) ||
		!reflect.DeepEqual(req43[:len(req42)], req42) ||
		!reflect.DeepEqual(req44[:len(req43)], req43) {
		t.Fatalf("retention trim shifted prefix on consecutive turns (lens %d %d %d %d)", len(req41), len(req42), len(req43), len(req44))
	}

	// Restart service and verify Turn 45 keeps the exact same prefix as in-memory Turn 44.
	restarted := NewService(Options{StateDir: dir, Backend: b, Stream: streamFn})
	if _, err := restarted.SendMessage("msg-45", ""); err != nil {
		t.Fatal(err)
	}
	_ = waitIdle(t, restarted)

	mu.Lock()
	req45 := captured[44]
	mu.Unlock()
	if !reflect.DeepEqual(req45[:len(req44)], req44) {
		t.Fatalf("restarted service diverged from in-memory prefix (len44=%d len45=%d)", len(req44), len(req45))
	}
}

func TestSingleOverBudgetTurnTruncatesOldestToolOutputs(t *testing.T) {
	bigOut := func(tag string) string {
		return fmt.Sprintf(`{"tag":%q,"data":%q}`, tag, strings.Repeat("x", 300))
	}
	msgs := []Message{
		{ID: "u-1", Role: "user", Blocks: []Block{{Kind: BlockText, Text: "inspect everything"}}},
		{ID: "a-1", Role: "assistant", Blocks: []Block{
			{Kind: BlockTool, Round: 1, Tool: &ToolBlock{ID: "t1", Name: "get_status", Args: json.RawMessage(`{}`), Output: bigOut("old-1")}},
			{Kind: BlockTool, Round: 2, Tool: &ToolBlock{ID: "t2", Name: "list_repos", Args: json.RawMessage(`{}`), Output: bigOut("old-2")}},
			{Kind: BlockTool, Round: 3, Tool: &ToolBlock{ID: "t3", Name: "list_pulls", Args: json.RawMessage(`{}`), Output: bigOut("mid-3")}},
			{Kind: BlockTool, Round: 4, Tool: &ToolBlock{ID: "t4", Name: "get_usage", Args: json.RawMessage(`{}`), Output: bigOut("new-4")}},
		}},
	}

	out, _ := buildLLMMessagesWithAnchor(msgs, "", 800, 550)
	if len(out) != 9 {
		t.Fatalf("len = %d, want 9 (user + 4 tool_use/tool_result pairs)", len(out))
	}
	if out[0].Role != "user" || out[0].Parts[0].Text != "inspect everything" {
		t.Fatalf("user message altered: %+v", out[0])
	}
	total := 0
	for _, m := range out {
		total += llmMessageSize(m)
	}
	if total > 800 {
		t.Fatalf("total = %d, want <= 800", total)
	}
	// Oldest tool output was truncated, newest tool output stayed intact, and all tool IDs stay paired.
	if out[2].Parts[0].ToolResult.Content != truncatedToolOutputStub {
		t.Fatalf("oldest tool output not truncated: %q", out[2].Parts[0].ToolResult.Content)
	}
	if !strings.Contains(out[8].Parts[0].ToolResult.Content, `"new-4"`) {
		t.Fatalf("newest tool output should stay intact: %q", out[8].Parts[0].ToolResult.Content)
	}
	for i := 1; i < len(out); i += 2 {
		if out[i].Parts[0].ToolUse.ID != out[i+1].Parts[0].ToolResult.ToolUseID {
			t.Fatalf("mismatched tool pair at %d: %+v / %+v", i, out[i], out[i+1])
		}
	}
}
