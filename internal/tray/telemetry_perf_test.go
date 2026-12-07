package tray

import (
	"context"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/perf"
)

func TestBucketPerfTimelinePeaks(t *testing.T) {
	end := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return end.Add(-time.Hour).Add(time.Duration(min) * time.Minute) }
	samples := []perf.Sample{
		{At: at(5).Add(10 * time.Second), SystemCPU: 40, MargoCPU: 5, Workers: 1, WorkerLimit: 2, RunningJobs: 1},
		{At: at(5).Add(20 * time.Second), SystemCPU: 70, MargoCPU: 2, Workers: 2, WorkerLimit: 2, RunningJobs: 2},
		{At: at(5).Add(30 * time.Second), SystemCPU: 50, MargoCPU: 8, Workers: 2, WorkerLimit: 2, RunningJobs: 2},
		{At: at(7), SystemCPU: -1, MargoCPU: 3},
	}
	buckets := bucketPerfTimeline(samples, end, 60, time.Minute)
	if len(buckets) != 60 {
		t.Fatalf("buckets = %d, want 60", len(buckets))
	}
	b5 := buckets[5]
	if b5.sysPeak != 70 || b5.margoPeak != 8 {
		t.Fatalf("bucket 5 peaks = %v/%v, want 70/8", b5.sysPeak, b5.margoPeak)
	}
	if b5.samples != 3 {
		t.Fatalf("bucket 5 samples = %d, want 3", b5.samples)
	}
	if b5.workers != 2 || b5.workerLimit != 2 || b5.jobs != 2 {
		t.Fatalf("bucket 5 gauges = %+v (want newest sample in bucket)", b5)
	}
	// Unsupported system CPU keeps the bucket at -1.
	if buckets[7].sysPeak != -1 {
		t.Fatalf("bucket 7 sysPeak = %v, want -1", buckets[7].sysPeak)
	}
	// Empty buckets stay at the -1 sentinel with zero margo peak.
	if buckets[10].sysPeak != -1 || buckets[10].margoPeak != 0 || buckets[10].samples != 0 {
		t.Fatalf("empty bucket = %+v", buckets[10])
	}
	// Out-of-range samples are dropped.
	old := []perf.Sample{{At: end.Add(-2 * time.Hour), SystemCPU: 99, MargoCPU: 99}}
	buckets = bucketPerfTimeline(old, end, 60, time.Minute)
	for i, b := range buckets {
		if b.samples != 0 {
			t.Fatalf("bucket %d should be empty: %+v", i, b)
		}
	}
}

func TestPerfFetchedOnlyOnTelemetryPageWhenVisible(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}}
	m := NewModel(f)

	// Hidden window: no perf fetch even on the telemetry page.
	m.SetActivePage(PageTelemetry)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.perfCalls != 0 {
		t.Fatalf("perf fetched while window hidden: %d", f.perfCalls)
	}

	// Visible but not on the telemetry page.
	m.SetWindowVisible(true)
	m.SetActivePage(PageWorkbench)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.perfCalls != 0 {
		t.Fatalf("perf fetched off telemetry page: %d", f.perfCalls)
	}

	// Visible on the telemetry page: fetched and stored.
	m.SetActivePage(PageTelemetry)
	f.perfSnap = perf.Snapshot{Priority: "low", Cores: 16}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.perfCalls != 1 {
		t.Fatalf("perf calls = %d, want 1", f.perfCalls)
	}
	snap, freshness := m.perfSnapshot()
	if snap.Priority != "low" || snap.Cores != 16 || freshness.lastSuccess.IsZero() {
		t.Fatalf("perf snapshot = %+v freshness %+v", snap, freshness)
	}
}
