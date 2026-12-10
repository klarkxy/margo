package tray

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestModelRunPreservesRefreshNotifications(t *testing.T) {
	f := &fakeClient{}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	f.mu.Lock()
	f.attempts = []engine.AttemptView{{
		ID:      "att-1",
		PR:      "acme/app#12",
		Outcome: state.OutcomeSucceeded,
		DraftID: "d-1",
	}}
	f.drafts = []store.Draft{{
		ID: "d-1", Repo: "acme/app", Number: 12, Status: store.DraftOpen,
	}}
	f.mu.Unlock()

	done := make(chan struct{}, 1)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	m.Run(nil)
	<-done

	events, err := m.Refresh(context.Background())
	if err != nil {
		t.Fatalf("poller refresh: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 buffered event, got %+v", events)
	}
	if _, ok := events[0].(EventDraftReady); !ok {
		t.Fatalf("expected buffered EventDraftReady, got %+v", events)
	}
}

type asyncLifecycleClient struct {
	fakeClient
	providersCalls atomic.Int32
	providersGate  chan struct{}
	modelsCalls    atomic.Int32
	firstStarted   chan struct{}
	releaseFirst   chan struct{}
	secondDone     chan struct{}
	previewCalls   atomic.Int32
}

func (c *asyncLifecycleClient) Providers(ctx context.Context) ([]api.ProviderStatus, error) {
	c.providersCalls.Add(1)
	if c.providersGate != nil {
		<-c.providersGate
	}
	return []api.ProviderStatus{{Name: "openai", KeySource: "keyring"}}, nil
}

func (c *asyncLifecycleClient) ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	if c.modelsCalls.Add(1) == 1 {
		close(c.firstStarted)
		<-c.releaseFirst
		return nil, errors.New("401 unauthorized (stale)")
	}
	defer close(c.secondDone)
	return []llm.ProviderModel{{ID: "gpt-5"}}, nil
}

func (c *asyncLifecycleClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	if c.previewCalls.Add(1) == 1 {
		return store.Draft{}, "", api.ErrNotRunning
	}
	return store.Draft{ID: id}, "preview", nil
}

func TestEnsureProviderModelsIgnoresStaleResponse(t *testing.T) {
	c := &asyncLifecycleClient{
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
		secondDone:   make(chan struct{}),
	}
	m := NewModel(c)
	m.ensureProviderModels("openai", false)
	<-c.firstStarted
	m.clearProviderRuntimeCache("openai")
	m.ensureProviderModels("openai", true)
	<-c.secondDone

	close(c.releaseFirst)
	time.Sleep(80 * time.Millisecond)

	models, err, loading := m.providerModelsSnapshot("openai")
	if loading || err != nil || len(models) != 1 || models[0].ID != "gpt-5" {
		t.Fatalf("expected fresh model list preserved, got models=%v err=%v loading=%v", models, err, loading)
	}
}

func TestEnsureProviderStatusesSingleFlight(t *testing.T) {
	c := &asyncLifecycleClient{
		providersGate: make(chan struct{}),
	}
	m := NewModel(c)
	for i := 0; i < 10; i++ {
		m.ensureProviderStatuses()
	}
	time.Sleep(50 * time.Millisecond)
	close(c.providersGate)
	time.Sleep(50 * time.Millisecond)

	if got := c.providersCalls.Load(); got != 1 {
		t.Fatalf("expected 1 Providers() call, got %d", got)
	}
}

func TestFullDraftRecoversAfterTransientError(t *testing.T) {
	c := &asyncLifecycleClient{}
	m := NewModel(c)
	done := make(chan struct{}, 2)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	sum := store.DraftSummary{ID: "d-1", Repo: "acme/app", Number: 7, Status: store.DraftOpen}
	_, _, _ = m.fullDraftFor(sum)
	<-done

	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	_, _, _ = m.fullDraftFor(sum)
	<-done

	draft, loaded, err := m.fullDraftFor(sum)
	if !loaded || err != nil || draft.ID != "d-1" {
		t.Fatalf("expected draft recovery, got loaded=%v err=%v draft=%+v", loaded, err, draft)
	}
}
