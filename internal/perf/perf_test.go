package perf

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

func gitVersionCmd(ctx context.Context) *exec.Cmd {
	return exec.CommandContext(ctx, "git", "--version")
}

func TestRunWrapperAccounting(t *testing.T) {
	beforeStarted := global.started.Load()
	beforeCPU := global.cpuNanos.Load()
	j := &Job{}
	ctx := WithJob(context.Background(), j)
	if err := Run(ctx, gitVersionCmd(ctx)); err != nil {
		t.Fatalf("git --version: %v", err)
	}
	if got := global.started.Load() - beforeStarted; got != 1 {
		t.Fatalf("global started delta = %d, want 1", got)
	}
	if active := global.active.Load(); active != 0 {
		t.Fatalf("global active = %d, want 0", active)
	}
	s := j.Summary()
	if s.Subprocs != 1 {
		t.Fatalf("job subprocs = %d, want 1", s.Subprocs)
	}
	if s.PeakSubprocs != 1 {
		t.Fatalf("job peak subprocs = %d, want 1", s.PeakSubprocs)
	}
	if global.cpuNanos.Load() < beforeCPU {
		t.Fatal("global subprocess CPU decreased")
	}
}

func TestOutputAndCombinedOutputAccounting(t *testing.T) {
	j := &Job{}
	ctx := WithJob(context.Background(), j)
	if _, err := Output(ctx, gitVersionCmd(ctx)); err != nil {
		t.Fatalf("output: %v", err)
	}
	if _, err := CombinedOutput(ctx, gitVersionCmd(ctx)); err != nil {
		t.Fatalf("combined output: %v", err)
	}
	if s := j.Summary(); s.Subprocs != 2 {
		t.Fatalf("job subprocs = %d, want 2", s.Subprocs)
	}
}

func TestStartDoneAccounting(t *testing.T) {
	j := &Job{}
	ctx := WithJob(context.Background(), j)
	cmd := gitVersionCmd(ctx)
	done, err := Start(ctx, cmd)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if active := global.active.Load(); active < 1 {
		t.Fatalf("global active during run = %d", active)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	done()
	done() // idempotent
	if active := global.active.Load(); active != 0 {
		t.Fatalf("global active after done = %d", active)
	}
	if s := j.Summary(); s.Subprocs != 1 {
		t.Fatalf("job subprocs = %d, want 1", s.Subprocs)
	}
}

func TestWrappersWithoutJobAreSafe(t *testing.T) {
	if err := Run(context.Background(), gitVersionCmd(context.Background())); err != nil {
		t.Fatalf("run: %v", err)
	}
	var nilJob *Job
	nilJob.AddTool(time.Second)
	if s := nilJob.Summary(); s.Subprocs != 0 {
		t.Fatal("nil job summary not zero")
	}
}

func TestJobAddTool(t *testing.T) {
	j := &Job{}
	j.AddTool(1500 * time.Millisecond)
	j.AddTool(500 * time.Millisecond)
	s := j.Summary()
	if s.ToolCalls != 2 || s.ToolTime != 2*time.Second {
		t.Fatalf("tool summary = %+v", s)
	}
}

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

func newTestSampler(interval time.Duration, size int) (*Sampler, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	s := NewSampler(interval, size, func() (int, int, int) { return 1, 2, 1 })
	s.now = clock.Now
	s.cores = 4
	s.startedAt = clock.now
	return s, clock
}

func TestSamplerPercentages(t *testing.T) {
	s, clock := newTestSampler(5*time.Second, 4)
	s.readers.systemCPU = func() sysCPU { return sysCPU{busy: 100, total: 400, ok: true} }
	s.readers.processCPU = func() time.Duration { return time.Second }
	s.readers.memoryBytes = func() uint64 { return 128 * 1024 * 1024 }
	s.tick() // baseline tick: no deltas yet
	if s.live.SystemCPU != -1 || s.live.MargoCPU != 0 {
		t.Fatalf("baseline sample = %+v", s.live)
	}

	clock.now = clock.now.Add(5 * time.Second)
	busy, total, proc := 100.0, 400.0, time.Second
	s.readers.systemCPU = func() sysCPU { return sysCPU{busy: busy, total: total, ok: true} }
	s.readers.processCPU = func() time.Duration { return proc }
	// Second tick: system busy 200/400 = 50%, service CPU 2s over 5s on 4 cores = 10%.
	busy, total = 300, 800
	proc = 3 * time.Second
	s.tick()
	if got := s.live.SystemCPU; got != 50 {
		t.Fatalf("system cpu = %v, want 50", got)
	}
	if got := s.live.ServiceCPU; got != 10 {
		t.Fatalf("service cpu = %v, want 10", got)
	}
	if s.live.MemoryMB != 128 {
		t.Fatalf("memory = %v, want 128", s.live.MemoryMB)
	}
	if s.live.Workers != 1 || s.live.WorkerLimit != 2 || s.live.RunningJobs != 1 {
		t.Fatalf("gauges = %+v", s.live)
	}
}

func TestSamplerRingWrap(t *testing.T) {
	s, clock := newTestSampler(time.Second, 3)
	s.readers.systemCPU = func() sysCPU { return sysCPU{ok: false} }
	s.readers.processCPU = func() time.Duration { return 0 }
	s.readers.memoryBytes = func() uint64 { return 0 }
	for i := 0; i < 5; i++ {
		s.tick()
		clock.now = clock.now.Add(time.Second)
	}
	snap := s.Snapshot()
	if len(snap.Timeline) != 3 {
		t.Fatalf("timeline len = %d, want 3", len(snap.Timeline))
	}
	for i := 1; i < len(snap.Timeline); i++ {
		if !snap.Timeline[i].At.After(snap.Timeline[i-1].At) {
			t.Fatalf("timeline not oldest first: %+v", snap.Timeline)
		}
	}
	if snap.SystemSupported {
		t.Fatal("system should be unsupported with ok=false reader")
	}
	if snap.Cores < 1 {
		t.Fatal("cores not populated")
	}
}

func TestSamplerTrackAttribution(t *testing.T) {
	s, clock := newTestSampler(5*time.Second, 4)
	s.readers.systemCPU = func() sysCPU { return sysCPU{busy: 100, total: 400, ok: true} }
	s.readers.processCPU = func() time.Duration { return time.Second }
	s.readers.memoryBytes = func() uint64 { return 0 }
	j := &Job{}
	untrack := s.Track(j)
	s.tick()
	clock.now = clock.now.Add(5 * time.Second)
	s.readers.systemCPU = func() sysCPU { return sysCPU{busy: 300, total: 800, ok: true} }
	s.tick()
	summary := j.Summary()
	if summary.Samples != 2 {
		t.Fatalf("samples = %d, want 2", summary.Samples)
	}
	// Only the second tick had a computable system CPU (50%).
	if summary.SystemCPUSum != 50 || summary.SystemCPUPeak != 50 {
		t.Fatalf("system sum/peak = %v/%v, want 50/50", summary.SystemCPUSum, summary.SystemCPUPeak)
	}
	untrack()
	untrack() // idempotent
	clock.now = clock.now.Add(5 * time.Second)
	s.tick()
	if got := j.Summary().Samples; got != 2 {
		t.Fatalf("samples after untrack = %d, want 2", got)
	}
}

func TestNilSamplerSafe(t *testing.T) {
	var s *Sampler
	untrack := s.Track(&Job{})
	untrack()
	s.SetPriority("low")
	s.Run(context.Background())
	snap := s.Snapshot()
	if snap.Cores < 1 {
		t.Fatal("nil sampler snapshot still reports cores")
	}
}

func TestSnapshotTotals(t *testing.T) {
	s, _ := newTestSampler(5*time.Second, 4)
	s.readers.systemCPU = func() sysCPU { return sysCPU{ok: false} }
	s.readers.processCPU = func() time.Duration { return 2 * time.Second }
	s.readers.memoryBytes = func() uint64 { return 0 }
	s.tick()
	snap := s.Snapshot()
	if snap.ServiceCPUSec != 2 {
		t.Fatalf("service cpu sec = %v, want 2", snap.ServiceCPUSec)
	}
	if snap.UptimeSec < 0 {
		t.Fatal("negative uptime")
	}
	s.SetPriority("low")
	if got := s.Snapshot().Priority; got != "low" {
		t.Fatalf("priority = %q", got)
	}
}
