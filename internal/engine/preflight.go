package engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/watch"
)

type priorityPreflight struct {
	version pullVersion
	fact    *watch.ProbedPR
}

func (e *Engine) keepPriorityPreflight(pr *prState) {
	if pr.probeFact == nil {
		return
	}
	if e.preparedPriority == nil {
		e.preparedPriority = make(map[state.PRKey]priorityPreflight)
	}
	e.preparedPriority[pr.key] = priorityPreflight{version: e.pullVersion(pr.key), fact: pr.probeFact}
}

func waitingForEndpoints(waiting [][]string, endpoints []string) bool {
	return slices.ContainsFunc(waiting, func(other []string) bool { return slices.Equal(other, endpoints) })
}

func (e *Engine) preflightClient() *gh.Client {
	if x, ok := e.executor.(interface{ PreflightClient() *gh.Client }); ok {
		return x.PreflightClient()
	}
	return nil
}

func (pr *prState) preparedDetail() *gh.PR {
	if pr.probeFact == nil {
		return nil
	}
	return pr.probeFact.Detail
}

// Consume completed reads before allocating their vacancies to new preflights
// so a transitioning preflight slot cannot be double-allocated beyond
// concurrency + expressConcurrency. Within each group keep direct local manual
// requests first in FIFO order, and rotate background work across repositories.
func (e *Engine) beforeCandidate(a, b *prState) bool {
	if (a.preparedDetail() != nil) != (b.preparedDetail() != nil) {
		return a.preparedDetail() != nil
	}
	xa, xb := e.attemptClass(a, a.decision), e.attemptClass(b, b.decision)
	if xa != xb {
		return xa < xb
	}
	if xa == 0 {
		ta, tb := e.priorityOrderTime(a), e.priorityOrderTime(b)
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		if a.key.FullName() != b.key.FullName() {
			return a.key.FullName() < b.key.FullName()
		}
		return a.key.Number < b.key.Number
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
		ID: ev.ID, PR: ev.PR, Head: ev.Head, Trigger: policy.Trigger(ev.Trigger), Retry: ev.Retry,
		Params: ev.Params, StartedAt: ev.At, FinishedAt: ev.At, Stage: ev.Stage,
		Outcome: ev.Outcome, ErrorClass: policy.ErrorClass(ev.ErrorClass), Error: ev.Error,
	}
	e.indexStartedAttempt(v)
	e.indexFinishedAttempt(pr, v)
	pr.summaries = append(pr.summaries, policy.AttemptSummary{
		ID: v.ID, Head: v.Head, Trigger: v.Trigger, Retry: v.Retry, RequestID: ev.RequestID,
		Outcome: v.Outcome, ErrorClass: v.ErrorClass, StartedAt: ev.At, FinishedAt: ev.At,
	})
	pr.dirty = true
}
