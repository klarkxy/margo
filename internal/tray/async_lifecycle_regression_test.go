package tray

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"syscall"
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
	if len(events) != 0 {
		t.Fatalf("expected quiet refresh without interrupting events, got %+v", events)
	}
}

func TestModelRunInvokesOnEventsCallback(t *testing.T) {
	f := &fakeClient{}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	f.mu.Lock()
	f.attempts = []engine.AttemptView{{
		ID:      "att-2",
		PR:      "acme/app#13",
		Outcome: state.OutcomeSucceeded,
		DraftID: "d-2",
	}}
	f.drafts = []store.Draft{{
		ID: "d-2", Repo: "acme/app", Number: 13, Status: store.DraftOpen,
	}}
	f.mu.Unlock()

	gotEvents := make(chan []Event, 1)
	m.OnEvents = func(ev []Event) {
		gotEvents <- ev
	}
	m.Run(nil)
	select {
	case ev := <-gotEvents:
		t.Fatalf("expected quiet refresh with no OnEvents interrupt, got %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

type asyncLifecycleClient struct {
	fakeClient
	providersCalls   atomic.Int32
	providersGate    chan struct{}
	providersStarted chan struct{}
	providersErrOnce atomic.Bool
	modelsCalls      atomic.Int32
	firstModelsErr   error
	firstStarted     chan struct{}
	releaseFirst     chan struct{}
	firstReturned    chan struct{}
	secondDone       chan struct{}
	previewCalls     atomic.Int32
	previewFailMode  atomic.Int32 // 0=succeed, 1=always fail, 2=fail first only
}

func (c *asyncLifecycleClient) Providers(ctx context.Context) ([]api.ProviderStatus, error) {
	n := c.providersCalls.Add(1)
	if n == 1 && c.providersStarted != nil {
		close(c.providersStarted)
	}
	if c.providersGate != nil {
		<-c.providersGate
	}
	if c.providersErrOnce.CompareAndSwap(true, false) {
		return nil, api.ErrNotRunning
	}
	return []api.ProviderStatus{{Name: "openai", KeySource: "keyring"}}, nil
}

func (c *asyncLifecycleClient) ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	if c.modelsCalls.Add(1) == 1 {
		close(c.firstStarted)
		<-c.releaseFirst
		defer close(c.firstReturned)
		if c.firstModelsErr != nil {
			return nil, c.firstModelsErr
		}
		return nil, errors.New("401 unauthorized (stale)")
	}
	defer close(c.secondDone)
	return []llm.ProviderModel{{ID: "gpt-5"}}, nil
}

func (c *asyncLifecycleClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	n := c.previewCalls.Add(1)
	switch c.previewFailMode.Load() {
	case 1:
		return store.Draft{}, "", errors.New("corrupt draft 404")
	case 2:
		if n == 1 {
			return store.Draft{}, "", api.ErrNotRunning
		}
	}
	return store.Draft{ID: id}, "preview", nil
}

func TestPassiveModelListPreservesErrorsAndRecoversAfterOffline(t *testing.T) {
	f := &fakeClient{
		providerModelsErr: map[string]error{"gateway": api.ErrNotRunning},
		providerModels:    map[string][]llm.ProviderModel{"gateway": {{ID: "available"}}},
	}
	c := &countingClient{fakeClient: f}
	m := NewModel(c)
	pending := errors.New("previous action failed")
	m.actionErr = pending
	done := make(chan struct{}, 4)
	m.Redraw = func() { done <- struct{}{} }
	load := func() {
		t.Helper()
		m.ensureProviderModels("gateway", false)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("model list did not complete")
		}
	}
	load()
	if _, err, loading := m.providerModelsSnapshot("gateway"); loading || !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("offline lookup: loading=%v err=%v", loading, err)
	}
	m.mu.Lock()
	got := m.actionErr
	m.mu.Unlock()
	if got != pending || c.metricsCalls.Load() != 0 || c.configCalls.Load() != 0 {
		t.Fatalf("passive list changed action error or polled the service: error=%v metrics=%d config=%d", got, c.metricsCalls.Load(), c.configCalls.Load())
	}
	f.mu.Lock()
	delete(f.providerModelsErr, "gateway")
	f.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	load()
	if models, err, loading := m.providerModelsSnapshot("gateway"); err != nil || loading || len(models) != 1 || models[0].ID != "available" {
		t.Fatalf("model list did not recover: %v, %v, loading=%v", models, err, loading)
	}
}

func TestPassiveModelsRecoverAcrossServiceRestart(t *testing.T) {
	transport := &url.Error{Op: "Get", URL: "http://127.0.0.1/models", Err: syscall.ECONNREFUSED}
	for _, tc := range []struct {
		name                   string
		failure                error
		late, reconnect, retry bool
	}{
		{"refused", transport, false, true, true},
		{"late refusal", transport, true, true, true},
		{"late offline", api.ErrNotRunning, true, true, true},
		{"API failure", &api.Error{Status: 502, Message: "upstream unavailable"}, false, true, false},
		{"late API failure", &api.Error{Status: 401, Message: "unauthorized"}, true, true, false},
		{"no reconnect", transport, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &asyncLifecycleClient{firstModelsErr: tc.failure, firstStarted: make(chan struct{}), releaseFirst: make(chan struct{}), firstReturned: make(chan struct{}), secondDone: make(chan struct{})}
			m := NewModel(c)
			refresh := func() {
				t.Helper()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			refresh()
			done := make(chan struct{}, 4)
			m.Redraw = func() { done <- struct{}{} }
			wait := func() {
				t.Helper()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("model list did not complete")
				}
			}
			m.ensureProviderModels("gateway", false)
			<-c.firstStarted
			if tc.reconnect {
				m.setOffline(transport)
			}
			if tc.late {
				refresh()
			}
			close(c.releaseFirst)
			wait()
			if !tc.late && tc.reconnect {
				refresh()
			}
			m.mu.Lock()
			marked := m.providerModelRequested["gateway"]
			m.mu.Unlock()
			if marked == tc.retry {
				t.Fatalf("requested=%v want retry=%v", marked, tc.retry)
			}
			if !tc.retry {
				return
			}
			m.ensureProviderModels("gateway", false)
			wait()
			if models, err, loading := m.providerModelsSnapshot("gateway"); err != nil || loading || len(models) != 1 || c.modelsCalls.Load() != 2 {
				t.Fatalf("retry: %v %v loading=%v", models, err, loading)
			}
		})
	}
}

func TestEnsureProviderModelsIgnoresStaleResponse(t *testing.T) {
	c := &asyncLifecycleClient{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		firstReturned: make(chan struct{}),
		secondDone:    make(chan struct{}),
	}
	m := NewModel(c)
	redraws := make(chan struct{}, 8)
	m.Redraw = func() {
		select {
		case redraws <- struct{}{}:
		default:
		}
	}
	m.ensureProviderModels("openai", false)
	<-c.firstStarted
	m.mu.Lock()
	m.clearProviderRuntimeCacheLocked("openai")
	m.mu.Unlock()
	m.ensureProviderModels("openai", true)
	<-c.secondDone

	close(c.releaseFirst)
	<-c.firstReturned
	// Only the current generation should request a redraw.
	<-redraws

	models, err, loading := m.providerModelsSnapshot("openai")
	if loading || err != nil || len(models) != 1 || models[0].ID != "gpt-5" {
		t.Fatalf("expected fresh model list preserved, got models=%v err=%v loading=%v", models, err, loading)
	}
}

func TestEnsureProviderStatusesSingleFlight(t *testing.T) {
	c := &asyncLifecycleClient{
		providersGate:    make(chan struct{}),
		providersStarted: make(chan struct{}),
	}
	m := NewModel(c)
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	for i := 0; i < 10; i++ {
		m.ensureProviderStatuses()
	}
	<-c.providersStarted
	close(c.providersGate)
	<-done

	if got := c.providersCalls.Load(); got != 1 {
		t.Fatalf("expected 1 Providers() call, got %d", got)
	}
}

func TestProviderStatusRecoversAfterOfflineTransition(t *testing.T) {
	c := &asyncLifecycleClient{}
	c.providersErrOnce.Store(true)
	m := NewModel(c)
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	// Startup: daemon is still offline when settings page calls ensureProviderStatuses.
	m.ensureProviderStatuses()
	<-done
	if _, err := m.providerStateSnapshot(); err == nil {
		t.Fatal("expected initial startup error")
	}

	// Daemon comes online: Refresh transitions from offline to online and clears providerStatusLoaded.
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	m.ensureProviderStatuses()
	<-done
	statuses, err := m.providerStateSnapshot()
	if err != nil || len(statuses) != 1 || statuses[0].Name != "openai" {
		t.Fatalf("expected provider status recovery after online transition, got statuses=%+v err=%v", statuses, err)
	}
}

func TestFullDraftErrorPersistsWhileOnlineAndRecoversOnReconnectOrVersionBump(t *testing.T) {
	c := &asyncLifecycleClient{}
	c.previewFailMode.Store(1)
	m := NewModel(c)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	done := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	sum := store.DraftSummary{ID: "d-1", Repo: "acme/app", Number: 7, Status: store.DraftOpen}
	_, _, _ = m.fullDraftFor(sum)
	<-done

	// While still online, fullDraftFor must return the cached error and NOT trigger a retry storm.
	_, loaded, err := m.fullDraftFor(sum)
	if loaded || err == nil {
		t.Fatalf("expected error to persist while online, got loaded=%v err=%v", loaded, err)
	}
	if calls := c.previewCalls.Load(); calls != 1 {
		t.Fatalf("expected exactly 1 DraftPreview call (no retry storm), got %d", calls)
	}

	// Online Refresh must NOT wipe the error for the same version.
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatalf("online refresh: %v", err)
	}
	_, loaded, err = m.fullDraftFor(sum)
	if loaded || err == nil {
		t.Fatalf("expected error to remain visible after online refresh, got loaded=%v err=%v", loaded, err)
	}

	// Updating the draft summary version invalidates the old error and retries cleanly.
	c.previewFailMode.Store(0)
	sumV2 := sum
	sumV2.HeadSHA = "newsha2"
	_, _, _ = m.fullDraftFor(sumV2)
	<-done
	draft, loaded, err := m.fullDraftFor(sumV2)
	if !loaded || err != nil || draft.ID != "d-1" {
		t.Fatalf("expected recovery on version bump, got loaded=%v err=%v draft=%+v", loaded, err, draft)
	}
}

func TestRemoveProviderClearsActiveURLField(t *testing.T) {
	f := &fakeClient{}
	m := NewModel(f)
	m.cfgForm.Providers = []store.ProviderConfig{
		{Name: "openai", BaseURL: "https://api.openai.com/v1"},
		{Name: "deepseek", BaseURL: "https://api.deepseek.com/v1"},
	}
	m.cfgActiveFields = map[string]*cfgFieldEdit{
		"provider.url.openai": {
			key:   "provider.url.openai",
			start: "https://api.openai.com/v1",
			value: &m.cfgForm.Providers[0].BaseURL,
		},
	}
	m.removeProvider(0)
	if _, exists := m.cfgActiveFields["provider.url.openai"]; exists {
		t.Fatal("expected removeProvider to delete active URL field entry")
	}
}
