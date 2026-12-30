package api

import (
	"context"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestAssistantPostPreviewKeepsWholeCharacters(t *testing.T) {
	for _, prefix := range []string{"", "a", "ab"} {
		body := prefix + strings.Repeat("审査", 60)
		preview := assistantPostPreview(body)
		if !utf8.ValidString(preview) || len(preview) > 223 || !strings.HasSuffix(preview, "...") ||
			!strings.HasPrefix(body, strings.TrimSuffix(preview, "...")) {
			t.Fatalf("broken preview %q", preview)
		}
	}
	if assistantPostPreview("  审查  ") != "审查" {
		t.Fatal("short review was truncated")
	}
}

func TestAssistantBatchRespectsTrimmedRepo(t *testing.T) {
	fixture := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	harness := fixture.harness
	base := harness.Clock.Now().Add(-time.Hour)
	for _, name := range []string{"first", "second"} {
		for _, event := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: name, At: base, PR: "o/" + name + "#1", Head: "h", Trigger: "manual"},
			{Ev: state.EvFinished, ID: name, At: base.Add(time.Second), Outcome: state.OutcomeFailed, Stage: "review", ErrorClass: "transient"},
		} {
			if err := harness.Store.AppendAttempt(event); err != nil {
				t.Fatal(err)
			}
		}
		harness.Watcher.Results = append(harness.Watcher.Results, enginetest.PullResult("o/"+name, "o", name, enginetest.OpenPull(1, "me", "h")))
	}
	harness.Start()
	harness.ReleasePoll()
	backend := &apiAssistantBackend{h: &Handler{engine: harness.Engine}}
	result, err := backend.BatchRetryFailed(t.Context(), "  O/first ")
	progress, ok := result.(engine.BatchProgress)
	if err != nil || !ok || len(progress.Items) != 1 || progress.Items[0].AttemptID != "first" {
		t.Fatalf("batch scope: %+v, %v", result, err)
	}
}

func TestAssistantRequiresCurrentInvitation(t *testing.T) {
	inv := engine.WatchInventory{Login: "alice", InventoryVersion: "one", Repos: []engine.WatchRepo{{Name: "O/R", Sources: []string{"invitation"}}}}
	if !hasAssistantInvitation(inv, "o/r", "Alice") || hasAssistantInvitation(inv, "o/other", "alice") || hasAssistantInvitation(inv, "o/r", "bob") {
		t.Fatal("invitation did not match its account and repository")
	}
	inv.Repos[0].Sources = []string{"owner"}
	if hasAssistantInvitation(inv, "o/r", "alice") {
		t.Fatal("accepted an expired invitation")
	}
}

func TestAssistantEndpointsAndSSEStream(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}

	var cfgMu sync.Mutex
	curCfg := store.DefaultConfig()
	curCfg.Model = "deepseek/deepseek-chat"
	curCfg.Providers = []store.ProviderConfig{{Name: "deepseek", BaseURL: "https://api.deepseek.com"}}
	curRev := "rev-1"

	cfgFile := &ConfigFile{
		Load: func() (store.Config, string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return curCfg, curRev, nil
		},
		Save: func(next store.Config, rev string) (string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			if rev != curRev {
				return "", store.ErrConfigConflict
			}
			curCfg = next
			curRev = "rev-2"
			return curRev, nil
		},
	}

	eng, err := engine.New(engine.Options{
		Store: st,
		Book:  book,
		LoadConfig: func() (store.Config, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return curCfg, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var roundMu sync.Mutex
	round := 0
	streamFn := func(_ context.Context, _ store.Config, selection string, _ llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		roundMu.Lock()
		r := round
		round++
		roundMu.Unlock()
		if r == 0 {
			return selection, func(yield func(llm.Event, error) bool) {
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{
					Index: 0, ID: "tc-1", Name: "update_settings",
					Args: `{"concurrency":1,"intensity":"medium"}`,
				}}, nil)
			}, nil
		}
		return selection, func(yield func(llm.Event, error) bool) {
			yield(llm.Event{Kind: llm.EventTextDelta, Text: "Updated concurrency to 1 and intensity to medium."}, nil)
		}, nil
	}

	h := NewServer(Backend{
		Engine:          eng,
		ConfigFile:      cfgFile,
		Config:          func() (store.Config, error) { c, _, err := cfgFile.Load(); return c, err },
		StateDir:        dir,
		AssistantStream: streamFn,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := ListenIn(ctx, h, "127.0.0.1:0", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := NewClient("http://"+addr, h.token)

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Assistant || !status.AssistantDrafts {
		t.Fatal("expected Status.Assistant == true")
	}

	// Subscribe via SSE before sending a message.
	events := make(chan assistant.StreamEvent, 64)
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	go func() {
		_ = client.StreamAssistant(streamCtx, func(ev assistant.StreamEvent) {
			events <- ev
		})
	}()

	// Initial snapshot event.
	select {
	case ev := <-events:
		if ev.Op != "snapshot" || ev.Snapshot == nil {
			t.Fatalf("first event = %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SSE snapshot")
	}

	// Switch chat model override.
	updated, err := client.SetAssistantModel(ctx, "deepseek/deepseek-reasoner")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Model != "deepseek/deepseek-reasoner" {
		t.Fatalf("model = %q", updated.Model)
	}

	// Send chat prompt that invokes update_settings through real apiAssistantBackend.
	if _, err := client.SendAssistantMessage(ctx, "Set concurrency to 1 and intensity to medium", ""); err != nil {
		t.Fatal(err)
	}

	sawDelta := false
	sawDone := false
	deadline := time.After(5 * time.Second)
	for !sawDone {
		select {
		case ev := <-events:
			if ev.Op == "delta" {
				sawDelta = true
			}
			if ev.Op == "done" && ev.Snapshot != nil && !ev.Snapshot.Running {
				sawDone = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for assistant SSE done event")
		}
	}
	if !sawDelta {
		t.Fatal("expected at least one SSE delta event")
	}

	cfgMu.Lock()
	gotConc, gotInt := curCfg.Concurrency, curCfg.Intensity
	cfgMu.Unlock()
	if gotConc != 1 || gotInt != "medium" {
		t.Fatalf("config not persisted via API backend: concurrency=%d intensity=%q", gotConc, gotInt)
	}

	snap, err := client.Assistant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(snap.Messages))
	}

	cleared, err := client.ClearAssistant(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared.Messages) != 0 {
		t.Fatalf("expected cleared messages, got %d", len(cleared.Messages))
	}

	// The desktop uses a distinct path so older services cannot mistakenly
	// save a proposal. Exercise HTTP, the event stream and config read-back.
	roundMu.Lock()
	round = 0
	roundMu.Unlock()
	cfgMu.Lock()
	draft, rev := curCfg, curRev
	cfgMu.Unlock()
	draft.Concurrency = 8
	draft.Language = "ja"
	req := assistant.ComposeRequest{Text: "Prepare an adjustment", Draft: &draft, Revision: rev, Focus: &assistant.Focus{Area: "settings"}}
	if _, err := client.ComposeAssistant(ctx, req); err != nil {
		t.Fatal(err)
	}
	var proposal *assistant.Proposal
	timeout := time.After(5 * time.Second)
	for proposal == nil {
		select {
		case ev := <-events:
			if ev.Op == "done" && ev.Snapshot != nil {
				proposal = ev.Snapshot.Proposal
			}
		case <-timeout:
			t.Fatal("missing proposal event")
		}
	}
	res, err := client.ResolveAssistantProposal(ctx, assistant.ProposalDecision{ID: proposal.ID, Revision: rev, Draft: &draft, Accept: true})
	if err != nil || res.Config == nil || res.Config.Concurrency != 1 || res.Config.Language != "ja" {
		t.Fatalf("resolution: %v %v", res, err)
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if curRev != rev || curCfg.Language == "ja" {
		t.Fatal("proposal was saved")
	}
}
