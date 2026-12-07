// Package perf records the local resource footprint of the margo service:
// subprocess counts and CPU, agent tool time, and a sampled timeline of
// system and service CPU use. The data powers the tray telemetry panel,
// `margo jobs <id>`, `margo serve status` and GET /api/perf.
package perf

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

type jobKey struct{}

// Job accumulates the local resource cost of one review job. All methods are
// nil-receiver safe so callers can use JobFrom(ctx) unconditionally.
type Job struct {
	subprocs     atomic.Int64
	subprocCPU   atomic.Int64 // nanoseconds
	active       atomic.Int64
	peak         atomic.Int64
	toolCalls    atomic.Int64
	toolTime     atomic.Int64 // nanoseconds
	mu           sync.Mutex
	samples      int
	sysCPUSum    float64
	sysCPUPeak   float64
	margoCPUPeak float64
}

// Summary is the per-job footprint mirror stored on the jobs row.
type Summary struct {
	Subprocs      int64
	SubprocCPU    time.Duration
	PeakSubprocs  int64
	ToolCalls     int64
	ToolTime      time.Duration
	Samples       int
	SystemCPUSum  float64
	SystemCPUPeak float64
	MargoCPUPeak  float64
}

// WithJob attaches a job accumulator to ctx.
func WithJob(ctx context.Context, j *Job) context.Context {
	return context.WithValue(ctx, jobKey{}, j)
}

// JobFrom returns the job accumulator attached to ctx, or nil.
func JobFrom(ctx context.Context) *Job {
	if ctx == nil {
		return nil
	}
	j, _ := ctx.Value(jobKey{}).(*Job)
	return j
}

// AddTool records one agent tool call's wall time.
func (j *Job) AddTool(d time.Duration) {
	if j == nil {
		return
	}
	j.toolCalls.Add(1)
	j.toolTime.Add(int64(d))
}

func (j *Job) addSample(systemCPU, margoCPU float64) {
	if j == nil {
		return
	}
	j.mu.Lock()
	j.samples++
	if systemCPU >= 0 {
		j.sysCPUSum += systemCPU
		if systemCPU > j.sysCPUPeak {
			j.sysCPUPeak = systemCPU
		}
	}
	if margoCPU > j.margoCPUPeak {
		j.margoCPUPeak = margoCPU
	}
	j.mu.Unlock()
}

// Summary returns the accumulated footprint.
func (j *Job) Summary() Summary {
	if j == nil {
		return Summary{}
	}
	j.mu.Lock()
	s := Summary{
		Samples:       j.samples,
		SystemCPUSum:  j.sysCPUSum,
		SystemCPUPeak: j.sysCPUPeak,
		MargoCPUPeak:  j.margoCPUPeak,
	}
	j.mu.Unlock()
	s.Subprocs = j.subprocs.Load()
	s.SubprocCPU = time.Duration(j.subprocCPU.Load())
	s.PeakSubprocs = j.peak.Load()
	s.ToolCalls = j.toolCalls.Load()
	s.ToolTime = time.Duration(j.toolTime.Load())
	return s
}

var global struct {
	started  atomic.Int64
	active   atomic.Int64
	peak     atomic.Int64
	cpuNanos atomic.Int64
}

func addPeak(counter *atomic.Int64, value int64) {
	for {
		cur := counter.Load()
		if value <= cur || counter.CompareAndSwap(cur, value) {
			return
		}
	}
}

func subprocStart(ctx context.Context) *Job {
	global.started.Add(1)
	active := global.active.Add(1)
	addPeak(&global.peak, active)
	j := JobFrom(ctx)
	if j != nil {
		j.subprocs.Add(1)
		jobActive := j.active.Add(1)
		addPeak(&j.peak, jobActive)
	}
	return j
}

func subprocDone(j *Job, cmd *exec.Cmd) {
	global.active.Add(-1)
	if j != nil {
		j.active.Add(-1)
	}
	if cmd != nil && cmd.ProcessState != nil {
		cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
		global.cpuNanos.Add(int64(cpu))
		if j != nil {
			j.subprocCPU.Add(int64(cpu))
		}
	}
}

// Run is exec.Cmd.Run with subprocess accounting.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	j := subprocStart(ctx)
	err := cmd.Run()
	subprocDone(j, cmd)
	return err
}

// Output is exec.Cmd.Output with subprocess accounting.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	j := subprocStart(ctx)
	out, err := cmd.Output()
	subprocDone(j, cmd)
	return out, err
}

// CombinedOutput is exec.Cmd.CombinedOutput with subprocess accounting.
func CombinedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	j := subprocStart(ctx)
	out, err := cmd.CombinedOutput()
	subprocDone(j, cmd)
	return out, err
}

// Start is exec.Cmd.Start with subprocess accounting for callers that use
// Start/Wait directly. The returned done must be called after Wait (on every
// exit path); it reads cmd.ProcessState when available.
func Start(ctx context.Context, cmd *exec.Cmd) (done func(), err error) {
	j := subprocStart(ctx)
	if err := cmd.Start(); err != nil {
		subprocDone(j, nil)
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			subprocDone(j, cmd)
		})
	}, nil
}

// sysCPU holds cumulative system CPU time in arbitrary consistent units.
type sysCPU struct {
	busy, total float64
	ok          bool
}

type osReaders struct {
	systemCPU   func() sysCPU
	processCPU  func() time.Duration
	memoryBytes func() uint64
}

// Sample is one point of the local resource timeline.
type Sample struct {
	At              time.Time `json:"at"`
	SystemCPU       float64   `json:"system_cpu"`
	MargoCPU        float64   `json:"margo_cpu"`
	ServiceCPU      float64   `json:"service_cpu"`
	SubprocsStarted int       `json:"subprocs_started"`
	SubprocsActive  int       `json:"subprocs_active"`
	Workers         int       `json:"workers"`
	WorkerLimit     int       `json:"worker_limit"`
	RunningJobs     int       `json:"running_jobs"`
	MemoryMB        float64   `json:"memory_mb"`
}

// Snapshot is the /api/perf response: live values plus the ring timeline.
type Snapshot struct {
	Cores           int      `json:"cores"`
	Priority        string   `json:"priority"`
	UptimeSec       float64  `json:"uptime_sec"`
	SystemSupported bool     `json:"system_supported"`
	Live            Sample   `json:"live"`
	Timeline        []Sample `json:"timeline"`
	Subprocs        int64    `json:"subprocs"`
	SubprocCPUSec   float64  `json:"subproc_cpu_sec"`
	ServiceCPUSec   float64  `json:"service_cpu_sec"`
}

// Sampler samples local resource use on a fixed interval into a ring buffer.
type Sampler struct {
	interval time.Duration
	size     int
	gauges   func() (workers, limit, running int)
	readers  osReaders
	now      func() time.Time
	cores    int

	mu            sync.Mutex
	ring          []Sample
	head          int
	count         int
	live          Sample
	startedAt     time.Time
	priority      string
	lastProcCPU   time.Duration
	procCPUInit   bool
	lastSubCPU    int64
	lastStarted   int64
	countsInit    bool
	lastSys       sysCPU
	tracked       map[*Job]struct{}
	serviceCPUAcc float64
}

// NewSampler constructs a sampler reading OS counters every interval and
// keeping the newest size samples. gauges reports worker slots in use, the
// worker limit and the number of running jobs.
func NewSampler(interval time.Duration, size int, gauges func() (workers, limit, running int)) *Sampler {
	if size < 1 {
		size = 1
	}
	return &Sampler{
		interval:  interval,
		size:      size,
		gauges:    gauges,
		readers:   platformReaders(),
		now:       time.Now,
		ring:      make([]Sample, size),
		startedAt: time.Now(),
		tracked:   map[*Job]struct{}{},
		live:      Sample{SystemCPU: -1},
	}
}

// SetPriority records the process priority label reported in snapshots.
func (s *Sampler) SetPriority(priority string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.priority = priority
	s.mu.Unlock()
}

// Track registers a job for per-tick system/margo CPU attribution until the
// returned untrack function is called.
func (s *Sampler) Track(j *Job) (untrack func()) {
	if s == nil || j == nil {
		return func() {}
	}
	s.mu.Lock()
	s.tracked[j] = struct{}{}
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.tracked, j)
			s.mu.Unlock()
		})
	}
}

// Run samples until ctx is canceled.
func (s *Sampler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick()
		}
	}
}

func (s *Sampler) numCPU() int {
	if s.cores > 0 {
		return s.cores
	}
	return runtime.NumCPU()
}

func (s *Sampler) tick() {
	now := s.now()
	cores := s.numCPU()
	sys := s.readers.systemCPU()
	procCPU := s.readers.processCPU()
	mem := s.readers.memoryBytes()
	workers, limit, running := 0, 0, 0
	if s.gauges != nil {
		workers, limit, running = s.gauges()
	}
	subStarted := global.started.Load()
	subActive := global.active.Load()
	subCPU := global.cpuNanos.Load()

	s.mu.Lock()
	defer s.mu.Unlock()
	intervalSec := s.interval.Seconds()
	sample := Sample{
		At:             now,
		SystemCPU:      -1,
		SubprocsActive: int(subActive),
		Workers:        workers,
		WorkerLimit:    limit,
		RunningJobs:    running,
		MemoryMB:       float64(mem) / (1024 * 1024),
	}
	if s.countsInit {
		sample.SubprocsStarted = int(subStarted - s.lastStarted)
		subDelta := float64(subCPU-s.lastSubCPU) / 1e9
		var procDelta float64
		if s.procCPUInit {
			procDelta = procCPU.Seconds() - s.lastProcCPU.Seconds()
		}
		if cores > 0 && intervalSec > 0 {
			sample.MargoCPU = (subDelta + procDelta) / (intervalSec * float64(cores)) * 100
			sample.ServiceCPU = procDelta / (intervalSec * float64(cores)) * 100
		}
	}
	if sys.ok && s.lastSys.ok {
		totalDelta := sys.total - s.lastSys.total
		if totalDelta > 0 {
			sample.SystemCPU = (sys.busy - s.lastSys.busy) / totalDelta * 100
		}
	}
	s.lastSys = sys
	s.lastProcCPU = procCPU
	s.procCPUInit = true
	s.lastSubCPU = subCPU
	s.lastStarted = subStarted
	s.countsInit = true
	s.serviceCPUAcc = procCPU.Seconds()

	s.ring[s.head] = sample
	s.head = (s.head + 1) % s.size
	if s.count < s.size {
		s.count++
	}
	s.live = sample
	for j := range s.tracked {
		j.addSample(sample.SystemCPU, sample.MargoCPU)
	}
}

// Snapshot returns the live sample, the ring timeline oldest first, and the
// cumulative totals.
func (s *Sampler) Snapshot() Snapshot {
	snap := Snapshot{
		Live:     Sample{SystemCPU: -1},
		Timeline: []Sample{},
	}
	if s == nil {
		snap.Cores = runtime.NumCPU()
		return snap
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	snap.Cores = s.numCPU()
	snap.Priority = s.priority
	snap.UptimeSec = s.now().Sub(s.startedAt).Seconds()
	snap.SystemSupported = s.readers.systemCPU().ok
	snap.Live = s.live
	snap.Timeline = make([]Sample, 0, s.count)
	for i := 0; i < s.count; i++ {
		idx := (s.head - s.count + i + s.size) % s.size
		snap.Timeline = append(snap.Timeline, s.ring[idx])
	}
	snap.Subprocs = global.started.Load()
	snap.SubprocCPUSec = float64(global.cpuNanos.Load()) / 1e9
	snap.ServiceCPUSec = s.serviceCPUAcc
	return snap
}
