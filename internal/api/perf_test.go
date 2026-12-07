package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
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
	cfg := func() (store.Config, error) { return store.Config{Model: "m"}, nil }

	// Without a sampler the endpoint reports unavailable.
	h := NewServer(f.db, &gh.Client{}, cfg, nil)
	h.token = f.token
	h.addr = f.addr
	if w := perfRequest(t, h, f.addr, f.token, "/api/perf"); w.Code != 503 {
		t.Fatalf("no sampler status = %d, want 503", w.Code)
	}

	sampler := perf.NewSampler(5*time.Second, 8, func() (int, int, int) { return 1, 2, 3 })
	sampler.SetPriority("low")
	h2 := NewServer(f.db, &gh.Client{}, cfg, nil)
	h2.token = f.token
	h2.addr = f.addr
	h2.SetSampler(sampler)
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
	f := newAPIFixture(t)
	now := time.Now()
	id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "aaa", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.db.ClaimNextJob(now, true); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}
	perfRow := store.JobPerf{Subprocs: 5, SubprocCPUMs: 2500, PeakSubprocs: 2, ToolCalls: 9, ToolMs: 4000, Samples: 2, SysCPUSum: 100, SysCPUPeak: 70, MargoCPUPeak: 6}
	outcome := store.JobOutcome{Status: store.JobStatusError, Error: "x", Perf: perfRow, PerfRecorded: true}
	if _, err := f.db.ResolveServiceJob(id, outcome, time.Minute); err != nil {
		t.Fatal(err)
	}
	// A second job without perf.
	id2, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 2, "bbb", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.db.ClaimNextJob(now, true); err != nil || !ok {
		t.Fatalf("claim 2: %v", err)
	}
	if _, err := f.db.ResolveServiceJob(id2, store.JobOutcome{Status: store.JobStatusDone}, time.Minute); err != nil {
		t.Fatal(err)
	}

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
}
