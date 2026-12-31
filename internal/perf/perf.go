package perf

import (
	"context"
	"io"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/proc"
)

type jobKey struct{}

type Job struct {
	FS           *FSStats
	subprocs     atomic.Int64
	subprocCPU   atomic.Int64
	active       atomic.Int64
	peak         atomic.Int64
	toolCalls    atomic.Int64
	toolTime     atomic.Int64
	mu           sync.Mutex
	samples      int
	sysCPUSum    float64
	sysCPUPeak   float64
	margoCPUPeak float64
}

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

func WithJob(ctx context.Context, j *Job) context.Context {
	return context.WithValue(ctx, jobKey{}, j)
}

func JobFrom(ctx context.Context) *Job {
	if ctx == nil {
		return nil
	}
	j, _ := ctx.Value(jobKey{}).(*Job)
	return j
}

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

func Run(ctx context.Context, cmd *exec.Cmd) error {
	j := subprocStart(ctx)
	err := proc.Run(ctx, cmd)
	subprocDone(j, cmd)
	return err
}

func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	j := subprocStart(ctx)
	out, err := proc.Output(ctx, cmd)
	subprocDone(j, cmd)
	return out, err
}

func CombinedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	j := subprocStart(ctx)
	out, err := proc.CombinedOutput(ctx, cmd)
	subprocDone(j, cmd)
	return out, err
}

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

func StartStdoutPipe(ctx context.Context, cmd *exec.Cmd) (mp *proc.ManagedProcess, stdout io.ReadCloser, done func(), err error) {
	j := subprocStart(ctx)
	mp, stdout, err = proc.StartStdoutPipe(ctx, cmd)
	if err != nil {
		subprocDone(j, nil)
		return nil, nil, nil, err
	}
	var once sync.Once
	return mp, stdout, func() {
		once.Do(func() {
			subprocDone(j, cmd)
		})
	}, nil
}

type sysCPU struct {
	busy, total float64
	ok          bool
}

type osReaders struct {
	systemCPU   func() sysCPU
	processCPU  func() time.Duration
	memoryBytes func() uint64
}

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

type Snapshot struct {
	DiskFree        uint64   `json:"disk_free,omitempty"`
	DiskTotal       uint64   `json:"disk_total,omitempty"`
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

func (s *Sampler) SetPriority(priority string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.priority = priority
	s.mu.Unlock()
}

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
