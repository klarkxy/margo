package ptcworker

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/ptc"
)

const (
	memoryLimit = 256 << 20
	grace       = 150 * time.Millisecond
)

type isolation interface {
	Kill() error
	Close() error
	Exhausted() bool
}

var (
	ErrHostPanic = errors.New("PTC host callback panicked")
	ErrIsolation = errors.New("PTC isolation unavailable; use native tools")
	ErrBusy      = errors.New("PTC capacity full; use native tools")
	ErrBudget    = errors.New("PTC budget exhausted")
	ErrScript    = errors.New("PTC script failed")
	workers      = make(chan struct{}, 2)
	callbacks    = make(chan struct{}, 4)
)

type limits struct {
	script, io, total time.Duration
	call, review      Usage
}

var defaults = limits{
	script: 3 * time.Second, io: 15 * time.Second, total: 20 * time.Second,
	call:   Usage{Calls: 16, Data: 4 << 20, IPC: 6 << 20, State: 128 << 10, Results: 256 << 10},
	review: Usage{Calls: 64, Data: 16 << 20, IPC: 24 << 20, State: 512 << 10, Results: 1 << 20},
}

type Usage struct{ Calls, Data, IPC, State, Results int64 }
type Stats struct {
	FileReads, CacheHits, HostReads, Coalesced uint64
	Usage
	Success, ScriptErrors, Canceled, Exhausted, HostErrors, Unavailable, Busy uint64
	LastError                                                                 string
}

// Review is shared by every agent of one review. Its zero value is ready.
type Review struct {
	mu    sync.Mutex
	stats Stats
}

func (r *Review) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stats
}

func (r *Review) record(err error, canceled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := &r.stats
	switch {
	case err == nil:
		s.Success++
		return
	case canceled:
		s.Canceled++
		s.LastError = "parent canceled"
	case errors.Is(err, ErrBudget):
		s.Exhausted++
		s.LastError = err.Error()
	case errors.Is(err, ErrBusy):
		s.Busy++
		s.LastError = ErrBusy.Error()
	case errors.Is(err, ErrIsolation):
		s.Unavailable++
		s.LastError = ErrIsolation.Error()
	case errors.Is(err, ErrHostPanic):
		s.HostErrors++
		s.LastError = ErrHostPanic.Error()
	case errors.Is(err, ErrScript):
		s.ScriptErrors++
		s.LastError = ErrScript.Error()
	default:
		s.HostErrors++
		s.LastError = "worker or host failure"
	}
}

type meter struct {
	review *Review
	limits limits
	used   Usage
}

func (u Usage) plus(d Usage) Usage {
	return Usage{u.Calls + d.Calls, u.Data + d.Data, u.IPC + d.IPC, u.State + d.State, u.Results + d.Results}
}

func (u Usage) excess(max Usage) string {
	switch {
	case u.Calls > max.Calls:
		return "calls"
	case u.IPC > max.IPC:
		return "IPC"
	case u.Data > max.Data:
		return "data"
	case u.State > max.State:
		return "state"
	case u.Results > max.Results:
		return "results"
	}
	return ""
}

func (m *meter) charge(d Usage) error {
	r := m.review
	r.mu.Lock()
	defer r.mu.Unlock()
	call, review := m.used.plus(d), r.stats.Usage.plus(d)
	if field := call.excess(m.limits.call); field != "" {
		return fmt.Errorf("%w: invocation %s", ErrBudget, field)
	}
	if field := review.excess(m.limits.review); field != "" {
		return fmt.Errorf("%w: review %s", ErrBudget, field)
	}
	m.used, r.stats.Usage = call, review
	return nil
}

func (m *meter) frame(f frame) error {
	n := int64(len(f.Data))
	d := Usage{IPC: n + int64(4+header+len(f.Tool))}
	switch f.Kind {
	case "call":
		d.Calls = 1
		if f.Tool == "batch" {
			items, err := ptc.ParseBatch(f.Data)
			if errors.Is(err, ptc.ErrBudget) {
				return ErrBudget
			}
			if err != nil {
				return errProtocol
			}
			d.Calls = int64(len(items))
		}
		d.Data = n
	case "result", "run":
		d.Data = n
	case "done":
		d.Results = n
	case "state":
		d.State = n
	}
	return m.charge(d)
}
