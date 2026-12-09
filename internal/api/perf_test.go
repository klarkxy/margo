package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/state"
)

func perfRequest(t *testing.T, h *Handler, addr, token, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "http://"+addr+path, nil)
	req.Host = addr
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestPerfEndpoint(t *testing.T) {
	f := newAPIFixture(t)

	// Without a sampler the endpoint reports unavailable.
	h := f.handler()
	if w := perfRequest(t, h, f.addr, f.token, "/api/perf"); w.Code != 503 {
		t.Fatalf("no sampler status = %d, want 503", w.Code)
	}

	sampler := perf.NewSampler(5*time.Second, 8, func() (int, int, int) { return 1, 2, 3 })
	sampler.SetPriority("low")
	backend := f.backend
	backend.Sampler = sampler
	h2 := NewServer(backend)
	h2.token = f.token
	h2.addr = f.addr
	w := perfRequest(t, h2, f.addr, f.token, "/api/perf")
	if w.Code != 200 {
		t.Fatalf("perf status = %d body %s", w.Code, w.Body)
	}
	var snap perf.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Priority != "low" || snap.Cores < 1 {
		t.Fatalf("snapshot = %+v", snap)
	}
}

func TestMetricsRunPerfPresentAndAbsent(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	base := f.harness.Clock.Now().Add(-time.Hour)
	seed := func(id string, perfRow *state.Perf) {
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: base, PR: "o/r#1", Head: "h", Trigger: "watch",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: id, At: base.Add(30 * time.Second), Outcome: state.OutcomeFailed,
			Error: "x", Perf: perfRow,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("0000000000001aaa", &state.Perf{Subprocs: 5, SubprocCPUMs: 2500, PeakSubprocs: 2, ToolCalls: 9, ToolMs: 4000, Samples: 2, SysCPUSum: 100, SysCPUPeak: 70, MargoCPUPeak: 6})
	seed("0000000000002aaa", nil)
	f.harness.Start()
	f.harness.Barrier()

	w := f.request(t, "GET", "/api/metrics", "Bearer "+f.token, f.addr, "")
	if w.Code != 200 {
		t.Fatalf("metrics status = %d body %s", w.Code, w.Body)
	}
	var m Metrics
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.Perf.Jobs != 1 || m.Perf.Subprocs != 5 || m.Perf.SubprocCPUSec != 2.5 || m.Perf.ToolSec != 4 || m.Perf.SysCPUPeak != 70 {
		t.Fatalf("perf totals = %+v", m.Perf)
	}
	var withPerf, withoutPerf int
	for _, rm := range m.Recent {
		if rm.Perf != nil {
			withPerf++
			if rm.Perf.Subprocs != 5 || rm.Perf.ToolMs != 4000 {
				t.Fatalf("run perf = %+v", rm.Perf)
			}
		} else {
			withoutPerf++
		}
	}
	if withPerf != 1 || withoutPerf != 1 {
		t.Fatalf("recent perf presence = %d/%d, want 1/1: %+v", withPerf, withoutPerf, m.Recent)
	}
	if !strings.Contains(w.Body.String(), `"perf"`) {
		t.Fatal("metrics JSON missing perf key")
	}
	// Silence unused-import style guards for types referenced through seeds.
	_ = engine.AttemptView{}
}
