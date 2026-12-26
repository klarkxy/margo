package tray

import (
	"context"
	"errors"
	"net/url"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

type interruptedCatalog struct {
	*fakeClient
	calls                 atomic.Int32
	firstStarted, release chan struct{}
	failure               error
}

func (f *interruptedCatalog) ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	if f.calls.Add(1) == 1 {
		close(f.firstStarted)
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []llm.ProviderModel{{ID: "stale"}}, f.failure
	}
	return []llm.ProviderModel{{ID: "current"}}, nil
}

func TestCatalogAcrossServiceRestart(t *testing.T) {
	transport := &url.Error{Op: "Get", URL: "http://127.0.0.1/models", Err: syscall.ECONNREFUSED}
	for _, tc := range []struct {
		name         string
		early, retry bool
		err          error
	}{
		{"late connection error", false, true, transport},
		{"failed while offline", true, true, transport},
		{"late success", false, true, nil},
		{"authorization failure", false, false, errors.New("not authorized")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &interruptedCatalog{fakeClient: sampleClient(), firstStarted: make(chan struct{}), release: make(chan struct{}), failure: tc.err}
			a := NewApp(f)
			a.SetWindowVisible(true)
			var wakes atomic.Int32
			a.Wake = func() { wakes.Add(1) }
			refresh := func(online bool) {
				f.mu.Lock()
				f.offline = !online
				f.mu.Unlock()
				_, err := a.Refresh(t.Context())
				if (err == nil) != online {
					t.Fatalf("online=%v err=%v", online, err)
				}
				a.drain()
			}
			refresh(true)
			a.cfg.saveErr = "previous save failed"
			a.fetchModels("deepseek")
			select {
			case <-f.firstStarted:
			case <-time.After(3 * time.Second):
				t.Fatal("request never started")
			}
			refresh(false)
			if tc.early {
				close(f.release)
				settle(t, a, func() bool { return !a.isBusy("provider.discover") })
			}
			refresh(true)
			if !tc.early {
				close(f.release)
			}
			settle(t, a, func() bool { return !a.isBusy("provider.discover") })
			list := a.models.catalog["deepseek"]
			if tc.retry {
				if f.calls.Load() != 2 || len(list) != 1 || list[0].ID != "current" {
					t.Fatalf("missing fresh model list %v, calls %d", list, f.calls.Load())
				}
			} else if f.calls.Load() != 1 || len(list) != 0 {
				t.Fatal("retried a non-transport error")
			}
			if wakes.Load() != 0 || a.cfg.saveErr != "previous save failed" {
				t.Fatal("list read polled the service or cleared the previous action error")
			}
		})
	}
}
