package review

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// ErrEndpointProbeBlocked indicates that every remaining candidate endpoint is
// currently open or exclusively claimed by another attempt's half-open probe.
var ErrEndpointProbeBlocked = errors.New("all model endpoints are temporarily unavailable or probing")

// EndpointAdmission is the atomic result of checking availability and claiming
// a half-open probe lease (when needed) for one endpoint.
type EndpointAdmission struct {
	Allowed         bool
	Probing         bool
	Generation      uint64
	LeaseGeneration uint64
}

// EndpointProbeController coordinates atomic half-open endpoint admission,
// generation-guarded lease release, and early validated turn recovery between
// the engine breaker, runner pass/failover selection, and review workers.
type EndpointProbeController interface {
	Admit(endpoint string) EndpointAdmission
	Release(endpoint string, generation uint64)
	RecordValidatedTurn(endpoint string, generation uint64)
}

type initialLeaseReleaser interface {
	ReleaseInitial(keepEndpoint string)
}

type endpointProbeKey struct{}

// WithEndpointProbe attaches a per-attempt EndpointProbeGate backed by ctrl to
// ctx. Runner home/failover binding, overflow spill, and per-turn burst gating
// all share this gate.
func WithEndpointProbe(ctx context.Context, ctrl EndpointProbeController) context.Context {
	if ctrl == nil {
		return ctx
	}
	return context.WithValue(ctx, endpointProbeKey{}, NewEndpointProbeGate(ctrl))
}

// EndpointProbeFromContext returns the active EndpointProbeGate from ctx, if any.
func EndpointProbeFromContext(ctx context.Context) *EndpointProbeGate {
	if ctx == nil {
		return nil
	}
	gate, _ := ctx.Value(endpointProbeKey{}).(*EndpointProbeGate)
	return gate
}

type endpointProbeState struct {
	admitted     bool
	probing      bool
	blocked      bool
	generation   uint64
	leaseGen     uint64
	validated    bool
	validatedGen uint64
	inFlight     bool
	inFlightSeq  uint64
	waitCh       chan struct{}
}

// EndpointProbeGate coordinates atomic probe leases and prevents same-attempt
// multi-request probe bursts on any half-open endpoint until a live model turn
// is validated.
type EndpointProbeGate struct {
	ctrl EndpointProbeController

	mu     sync.Mutex
	states map[string]*endpointProbeState
}

// NewEndpointProbeGate creates a gate backed by ctrl.
func NewEndpointProbeGate(ctrl EndpointProbeController) *EndpointProbeGate {
	if ctrl == nil {
		return nil
	}
	return &EndpointProbeGate{
		ctrl:   ctrl,
		states: make(map[string]*endpointProbeState),
	}
}

func normalizeProbeEndpoint(endpoint string) string {
	return strings.TrimSpace(endpoint)
}

// IsAdmitted reports whether endpoint has already been admitted through this gate.
func (g *EndpointProbeGate) IsAdmitted(endpoint string) bool {
	if g == nil {
		return false
	}
	ep := normalizeProbeEndpoint(endpoint)
	if ep == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.states[ep]
	return st != nil && st.admitted
}

// Admit atomically checks and claims (if half-open) endpoint through the
// underlying controller and records the resulting probe state and generation.
func (g *EndpointProbeGate) Admit(endpoint string) EndpointAdmission {
	if g == nil || g.ctrl == nil {
		return EndpointAdmission{Allowed: true}
	}
	ep := normalizeProbeEndpoint(endpoint)
	adm := g.ctrl.Admit(ep)
	if !adm.Allowed {
		return adm
	}
	g.mu.Lock()
	st := g.states[ep]
	if st == nil {
		st = &endpointProbeState{}
		g.states[ep] = st
	}
	st.admitted = true
	st.blocked = false
	st.generation = adm.Generation
	leaseGen := adm.LeaseGeneration
	if leaseGen == 0 {
		leaseGen = adm.Generation
	}
	if adm.Probing && (!st.validated || st.validatedGen != adm.Generation) {
		st.probing = true
		st.leaseGen = leaseGen
	} else {
		st.probing = false
		st.leaseGen = 0
		if st.waitCh != nil {
			close(st.waitCh)
			st.waitCh = nil
		}
	}
	g.mu.Unlock()
	return adm
}

// Release releases any active probe lease for endpoint using its recorded
// breaker generation and wakes any local waiters.
func (g *EndpointProbeGate) Release(endpoint string) {
	if g == nil || g.ctrl == nil {
		return
	}
	ep := normalizeProbeEndpoint(endpoint)
	g.mu.Lock()
	st := g.states[ep]
	var probing bool
	var gen uint64
	if st != nil {
		probing, gen = st.probing, st.leaseGen
		st.probing = false
		st.leaseGen = 0
		st.inFlight = false
		if st.waitCh != nil {
			close(st.waitCh)
			st.waitCh = nil
		}
		delete(g.states, ep)
	}
	g.mu.Unlock()
	if probing {
		g.ctrl.Release(ep, gen)
	}
}

// ReleaseOthers releases every tracked probe lease (and any initial dispatch
// pre-claim on the controller) whose endpoint differs from keepEndpoint.
func (g *EndpointProbeGate) ReleaseOthers(keepEndpoint string) {
	if g == nil || g.ctrl == nil {
		return
	}
	keep := normalizeProbeEndpoint(keepEndpoint)
	type releaseItem struct {
		ep  string
		gen uint64
	}
	var toRelease []releaseItem
	g.mu.Lock()
	for ep, st := range g.states {
		if keep != "" && ep == keep {
			continue
		}
		if st.probing {
			toRelease = append(toRelease, releaseItem{ep: ep, gen: st.leaseGen})
		}
		st.probing = false
		st.leaseGen = 0
		st.inFlight = false
		if st.waitCh != nil {
			close(st.waitCh)
			st.waitCh = nil
		}
		delete(g.states, ep)
	}
	g.mu.Unlock()
	for _, item := range toRelease {
		g.ctrl.Release(item.ep, item.gen)
	}
	if initRel, ok := g.ctrl.(initialLeaseReleaser); ok {
		initRel.ReleaseInitial(keep)
	}
}

// ReleaseAll releases every probe lease held by this gate.
func (g *EndpointProbeGate) ReleaseAll() {
	g.ReleaseOthers("")
}

// AcquireTurn serializes model turns on endpoint while endpoint is in
// unvalidated half-open probe mode, ensuring at most one probe request is in
// flight at a time within this attempt. When the returned release callback is
// called with validated=true, early recovery is reported to the controller and
// all waiting siblings are immediately unblocked.
func (g *EndpointProbeGate) AcquireTurn(ctx context.Context, endpoint string) (func(validated bool), error) {
	if g == nil || g.ctrl == nil {
		return func(bool) {}, nil
	}
	ep := normalizeProbeEndpoint(endpoint)
	if ep == "" {
		return func(bool) {}, nil
	}
	waited := false
	for {
		g.mu.Lock()
		st := g.states[ep]
		if st != nil && st.blocked {
			g.mu.Unlock()
			return nil, &EndpointError{Endpoint: ep, Err: ErrEndpointProbeBlocked}
		}
		if st == nil || !st.probing {
			needReport := st != nil && st.admitted && (!st.validated || st.validatedGen != st.generation)
			var gen uint64
			if st != nil {
				gen = st.generation
			}
			g.mu.Unlock()
			if !needReport {
				return func(bool) {}, nil
			}
			var once sync.Once
			return func(validated bool) {
				if validated {
					once.Do(func() {
						g.ctrl.RecordValidatedTurn(ep, gen)
						g.mu.Lock()
						if cur := g.states[ep]; cur != nil && cur.generation == gen {
							cur.validated = true
							cur.validatedGen = gen
						}
						g.mu.Unlock()
					})
				}
			}, nil
		}
		if st.inFlight {
			waitCh := st.waitCh
			if waitCh == nil {
				waitCh = make(chan struct{})
				st.waitCh = waitCh
			}
			g.mu.Unlock()
			waited = true
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-waitCh:
				continue
			}
		}
		// If we woke up after a previous unvalidated probe turn, re-check with
		// the controller (outside g.mu) so a newly re-opened breaker (e.g. live
		// 429/quota/401) stops sibling waiters from issuing another request.
		if waited {
			g.mu.Unlock()
			adm := g.ctrl.Admit(ep)
			if !adm.Allowed {
				g.mu.Lock()
				if cur := g.states[ep]; cur != nil {
					cur.blocked = true
					cur.probing = false
					cur.leaseGen = 0
					if cur.waitCh != nil {
						close(cur.waitCh)
						cur.waitCh = nil
					}
				}
				g.mu.Unlock()
				return nil, &EndpointError{Endpoint: ep, Err: ErrEndpointProbeBlocked}
			}
			g.mu.Lock()
			cur := g.states[ep]
			if cur == nil {
				cur = &endpointProbeState{admitted: true}
				g.states[ep] = cur
			}
			cur.blocked = false
			cur.generation = adm.Generation
			leaseGen := adm.LeaseGeneration
			if leaseGen == 0 {
				leaseGen = adm.Generation
			}
			if !adm.Probing || (cur.validated && cur.validatedGen == adm.Generation) {
				cur.probing = false
				cur.leaseGen = 0
				if cur.waitCh != nil {
					close(cur.waitCh)
					cur.waitCh = nil
				}
				g.mu.Unlock()
				waited = false
				continue
			}
			cur.leaseGen = leaseGen
			if cur.inFlight {
				g.mu.Unlock()
				continue
			}
			cur.inFlight = true
			cur.inFlightSeq++
			gen, seq := cur.generation, cur.inFlightSeq
			g.mu.Unlock()
			var once sync.Once
			return func(validated bool) {
				once.Do(func() { g.finishProbeTurn(ep, gen, seq, validated) })
			}, nil
		}
		st.inFlight = true
		st.inFlightSeq++
		gen, seq := st.generation, st.inFlightSeq
		g.mu.Unlock()
		var once sync.Once
		return func(validated bool) {
			once.Do(func() { g.finishProbeTurn(ep, gen, seq, validated) })
		}, nil
	}
}

func (g *EndpointProbeGate) finishProbeTurn(endpoint string, gen, seq uint64, validated bool) {
	if validated && g.ctrl != nil {
		g.ctrl.RecordValidatedTurn(endpoint, gen)
	}
	g.mu.Lock()
	if st := g.states[endpoint]; st != nil {
		if validated && st.generation == gen {
			st.probing = false
			st.leaseGen = 0
			st.validated = true
			st.validatedGen = gen
		}
		if st.inFlight && st.inFlightSeq == seq {
			st.inFlight = false
			if st.waitCh != nil {
				close(st.waitCh)
				st.waitCh = nil
			}
		}
	}
	g.mu.Unlock()
}
