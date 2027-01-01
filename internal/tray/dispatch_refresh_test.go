package tray

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
)

func TestDispatchWaitingWithoutCandidates(t *testing.T) {
	f := sampleClient()
	f.status.WaitingPRs, f.status.Models = 3, nil
	f.status.Concurrency = 2
	f.status.Workers = &review.PoolSnapshot{Limit: 8}
	a, tt := newWindow(t, f)
	click(t, tt, a.T("service.details"))
	settleFrames(tt)
	click(t, tt, a.T("dispatch.models"))
	settleFrames(tt)
	if !tt.HasText(a.Tf("dispatch.waiting", 3)) || !tt.HasText(a.Tf("dispatch.global", "2", "8")) {
		t.Fatalf("waiting total or global limits missing: %q", tt.Texts())
	}
	a.snap.Status.Models = []engine.ModelStatus{{Model: "gateway/alpha", Health: "healthy", PRLimit: 8, WorkerLimit: 32}}
	syncFrame(a, tt)
	if !tt.HasText(a.capacityText(0, 8, 0, 32, 0)+" · "+a.Tf("dispatch.related", 0)) || !tt.HasText(a.Tf("dispatch.global", "2", "8")) {
		t.Fatalf("model caps must be distinct from global limits: %q", tt.Texts())
	}
}

type dispatchClient struct {
	*fakeClient
	api *api.Client
}

func (c *dispatchClient) Workbench(ctx context.Context) ([]api.WorkbenchPull, string, error) {
	return c.api.Workbench(ctx)
}

func (c *dispatchClient) PR(ctx context.Context, key state.PRKey) (engine.PRView, error) {
	return c.api.PR(ctx, key)
}

func TestDispatchCompactRefresh(t *testing.T) {
	f := sampleClient()
	var idle engine.PRView
	for _, p := range f.prs {
		if p.Action == policy.ActionIdle {
			idle = p
			break
		}
	}
	idle.Dispatch = &engine.DispatchView{Selection: "@daily", Source: "config", Version: 7, PreferredModel: "gateway/alpha"}
	var reads atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "view=workbench" {
			t.Errorf("unexpected workbench query %q", r.URL.RawQuery)
		}
		row := api.WorkbenchPull{PRView: idle, Review: api.DescribePull(idle, nil)}
		json.NewEncoder(w).Encode(map[string]any{"pulls": []api.WorkbenchPull{row}, "inventory_version": f.status.InventoryVersion})
	})
	mux.HandleFunc("GET /api/pulls/example/archive/8", func(w http.ResponseWriter, r *http.Request) {
		p := idle
		p.Dispatch = idle.Dispatch.Clone()
		c := engine.DispatchCandidate{Model: "gateway/alpha", Health: "healthy", PRLimit: 8, WorkerLimit: 32}
		switch reads.Add(1) {
		case 1:
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		case 2:
		case 3:
			c.Health, c.PRInUse, c.WorkerReserved = "open", 5, 2
		case 4:
			p.Head = "different-head"
		default:
			c.PRInUse = 3
		}
		p.Dispatch.Candidates = []engine.DispatchCandidate{c}
		json.NewEncoder(w).Encode(map[string]any{"pull": p})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	a := NewApp(&dispatchClient{fakeClient: f, api: api.NewClient(srv.URL, "test")})
	a.SetWindowVisible(true)
	poll := func() {
		t.Helper()
		if _, err := a.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		a.SyncUI()
	}
	poll()
	a.openPR("example/archive", 8)
	tt := openTester(t, a.View, 1180, 840, ui.TesterOptions{})
	wait := func(n int32, label string) {
		t.Helper()
		framesUntil(t, tt, func() bool { return reads.Load() >= n && tt.HasText(label) && !a.prs.detail.loading })
		settleFrames(tt)
		if reads.Load() != n {
			t.Fatalf("expected %d detail reads, got %d", n, reads.Load())
		}
	}
	settleFrames(tt)
	click(t, tt, a.T("pr.dispatch"))
	click(t, tt, a.T("pr.timeline"))
	wait(1, a.T("dispatch.candidatesUnknown"))
	click(t, tt, a.T("common.refresh"))
	wait(2, a.capacityText(0, 8, 0, 32, 0))
	poll()
	wait(3, a.capacityText(5, 8, 0, 32, 2))
	if !tt.HasText(a.T("dispatch.health.open")) {
		t.Fatal("unchanged dispatch version hid new health")
	}
	click(t, tt, a.T("common.refresh"))
	wait(4, a.T("dispatch.candidatesUnknown"))
	poll()
	wait(5, a.capacityText(3, 8, 0, 32, 0))
	if row, ok := a.selectedPR(); !ok || len(row.View.Dispatch.Candidates) != 0 {
		t.Fatal("detail read mutated the compact workbench row")
	}
}
