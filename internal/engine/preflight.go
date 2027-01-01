package engine

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

// Keep a completed GET on its PR until admission, including an ordinary
// request that lost the opening to a priority refresh. The original response
// time and pull version bound reuse across actor events.
type preparedPull struct {
	version    pullVersion
	detail     *gh.PR
	receivedAt time.Time
	batch      bool
}

func (e *Engine) checkPreflight(pr *prState) {
	p := pr.preflight
	if p == nil {
		return
	}
	if !pr.ready || pr.running != nil || p.version != e.pullVersion(pr.key) {
		pr.preflight = nil
		return
	}
	if !runner.PreparePRFresh(p.receivedAt, time.Now()) {
		// Only priority reads need the timestamp to order expired refreshes.
		if e.isPriorityPR(pr) {
			p.detail = nil
		} else {
			pr.preflight = nil
		}
	}
}

// Check again at the handoff in case the fact expired during this dispatch.
func (e *Engine) detailReady(pr *prState) bool {
	client := e.preflightClient()
	if client == nil {
		return true
	}
	if client != e.readClient() {
		pr.ready = false
		return false
	}
	e.checkPreflight(pr)
	return pr.preparedDetail() != nil
}

func waitingForEndpoints(waiting [][]string, endpoints []string) bool {
	return slices.ContainsFunc(waiting, func(other []string) bool { return slices.Equal(other, endpoints) })
}

// A prepared request whose detail expired at the moment of release gets a
// short chance to refresh. Do not hold a worker during the HTTP read or let
// a stalled refresh block the background queue indefinitely.
func (e *Engine) protectPriorityRefresh(key state.PRKey, r *detailRead) {
	r.refreshing = true
	timer := time.AfterFunc(time.Second, func() {
		e.send(func() {
			if !e.shutdown && e.preparingPriority[key] == r {
				r.refreshing = false
				e.wakePool()
			}
		})
	})
	r.stops = append(r.stops, timer.Stop)
}

func (e *Engine) priorityRefreshes(keys []state.PRKey) [][]string {
	if len(e.preparingPriority) == 0 {
		return nil
	}
	var refreshes [][]string
	for _, key := range keys {
		if r := e.preparingPriority[key]; r != nil && r.refreshing && !r.canceled {
			refreshes = append(refreshes, e.admissionEndpointsForPR(e.prs[key]))
		}
	}
	return refreshes
}

func (e *Engine) preflightClient() *gh.Client {
	if x, ok := e.executor.(interface{ PreflightClient() *gh.Client }); ok {
		return x.PreflightClient()
	}
	return nil
}

func (pr *prState) preparedDetail() *gh.PR {
	if pr.preflight == nil {
		return nil
	}
	return pr.preflight.detail
}

func (e *Engine) preparingEndpoints(now time.Time) [][]string {
	if len(e.preparing) == 0 && len(e.preparingPriority) == 0 {
		return nil
	}
	seen := make(map[*detailRead]bool, len(e.preparing)+len(e.preparingPriority))
	out := make([][]string, 0, len(e.preparing)+len(e.preparingPriority))
	collect := func(r *detailRead) {
		if r == nil || r.canceled || seen[r] {
			return
		}
		seen[r] = true
		pr := e.prs[r.prKey]
		if pr == nil {
			return
		}
		if eps := e.admissionEndpointsForTarget(e.resolveTargetForPR(pr), now); len(eps) > 0 {
			out = append(out, eps)
		}
	}
	for _, r := range e.preparing {
		collect(r)
	}
	for _, r := range e.preparingPriority {
		collect(r)
	}
	return out
}

func (e *Engine) modelFairnessKey(pr *prState, now time.Time) string {
	eps := e.admissionEndpointsForTarget(e.resolveTargetForPR(pr), now)
	if len(eps) == 0 {
		return ""
	}
	if len(eps) == 1 {
		return eps[0]
	}
	return strings.Join(eps, "\x00")
}

// Consume completed reads before allocating their vacancies to new preflights
// so a transitioning preflight slot cannot be double-allocated beyond
// concurrency + expressConcurrency. Within each group keep direct local manual
// requests first in FIFO order, rotate background work fairly across canonical
// models, and within each model rotate across repositories.
func (e *Engine) beforeCandidate(a, b *prState) bool {
	if (a.preparedDetail() != nil) != (b.preparedDetail() != nil) {
		return a.preparedDetail() != nil
	}
	xa, xb := e.attemptClass(a, a.decision), e.attemptClass(b, b.decision)
	if xa != xb {
		return xa < xb
	}
	if xa == 0 {
		return e.comparePriority(a, b) < 0
	}
	now := e.clock.Now()
	ma, mb := e.modelFairnessKey(a, now), e.modelFairnessKey(b, now)
	if ma != mb {
		if (ma > e.lastModel) != (mb > e.lastModel) {
			return ma > e.lastModel
		}
		return ma < mb
	}
	x, y := a.key.FullName(), b.key.FullName()
	if x == y {
		return a.readyAt.Before(b.readyAt)
	}
	if (x > e.lastRepo) != (y > e.lastRepo) {
		return x > e.lastRepo
	}
	return x < y
}

// FIFO applies among prepared, currently admissible requests. A blocked
// model or an in-flight read must not hold the head of the entire queue.
func (e *Engine) comparePriority(a, b *prState) int {
	if c := e.priorityOrderTime(a).Compare(e.priorityOrderTime(b)); c != 0 {
		return c
	}
	if c := strings.Compare(a.key.FullName(), b.key.FullName()); c != 0 {
		return c
	}
	return cmp.Compare(a.key.Number, b.key.Number)
}

func (e *Engine) priorityOrderTime(pr *prState) time.Time {
	if req := e.book.Request(pr.key); req != nil && !req.RequestedAt.IsZero() {
		return req.RequestedAt
	}
	return pr.readyAt
}

func (e *Engine) failPreflight(pr *prState, d policy.Decision, err error) {
	if failure, ok := gh.ReadFailureOf(err); ok && failure.Kind == gh.ReadRateLimit {
		return
	}
	class := policy.ErrClassUnverified
	if err == nil {
		err = errors.New("cannot verify GitHub PR identity, state or head")
	} else if !errors.Is(err, gh.ErrResponseDecode) {
		class = policy.ClassifyError(err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		class = policy.ErrClassGitHubTransient
	}
	var api *gh.APIError
	if errors.As(err, &api) && (api.Status == 401 || api.Status == 403 || api.Status == 404 || api.Status == 410) {
		class = policy.ErrClassUnverified
	}
	now := e.clock.Now()
	ev := state.AttemptEvent{
		Ev: state.EvPreflightFailed, ID: newAttemptID(now), At: now, PR: pr.key.String(), Login: e.displayLogin(),
		Head: d.Head, Gen: pr.gen, Trigger: string(d.Trigger), Retry: d.Retry, RequestID: d.RequestID,
		Stage: "prepare", Outcome: state.OutcomeFailed, ErrorClass: string(class), Error: llm.SanitizeErrorText(err.Error()),
	}
	if d.Params != (state.ReviewParams{}) {
		ev.Params = &d.Params
	}
	if err := e.store.AppendAttempt(ev); err != nil {
		e.logf("record preflight %s: %v", pr.key, err)
		e.recoveryFailed = true
		return
	}
	e.indexPreflightFailure(pr, ev)
	if class == policy.ErrClassUnverified {
		pr.requireVerification("execution_unverified")
	}
}

// A single durable event preserves retry history across restarts without
// inventing a running review or charging the watch quota.
func (e *Engine) indexPreflightFailure(pr *prState, ev state.AttemptEvent) {
	client, token := e.liveClient()
	v := &AttemptView{
		login: ev.Login, client: client, token: token,
		ID: ev.ID, RequestID: ev.RequestID, PR: ev.PR, Head: ev.Head, Trigger: policy.Trigger(ev.Trigger), Retry: ev.Retry,
		Params: ev.Params, StartedAt: ev.At, FinishedAt: ev.At, Stage: ev.Stage,
		Outcome: ev.Outcome, ErrorClass: policy.ErrorClass(ev.ErrorClass), Error: ev.Error,
	}
	e.indexStartedAttempt(v)
	e.indexFinishedAttempt(pr, v)
	pr.summaries = append(pr.summaries, policy.AttemptSummary{
		ID: v.ID, Head: v.Head, Trigger: v.Trigger, Retry: v.Retry, RequestID: ev.RequestID,
		Outcome: v.Outcome, ErrorClass: v.ErrorClass, StartedAt: ev.At, FinishedAt: ev.At,
		PreflightOnly: true,
	})
	pr.dirty = true
}
