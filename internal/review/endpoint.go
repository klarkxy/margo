package review

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// A missing model or endpoint cannot be repaired by changing the review
// task. Let the runner select a backup or report the upstream failure.
func missingModelEndpoint(err error) bool {
	var e *llm.HTTPError
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound
}

// A provider may report a non-retryable rejection or wrap a transport
// deadline. Neither is a valid model answer or a failed format check.
func providerFailure(err error) bool {
	return err != nil && (llm.IsFailoverEligibleError(err) || errors.Is(err, llm.ErrMissingAPIKey) ||
		errors.As(err, new(*llm.StreamError)) || errors.As(err, new(*llm.StreamProtocolError)) ||
		errors.As(err, new(*llm.RequestError)) ||
		errors.As(err, new(*llm.TransportError)) ||
		errors.As(err, new(*llm.StreamClosedError)) || errors.As(err, new(*llm.StreamIdleError)) ||
		errors.As(err, new(*llm.StreamBreakerError)) || errors.As(err, new(*llm.TurnTimeoutError)) ||
		errors.As(err, new(*llm.HTTPError)))
}

// A generic review can recover from an unusable plan. It cannot fix an
// endpoint rejection or a rate limit that survived the stream retry policy.
func endpointBlocksFallback(err error) bool {
	var e *llm.HTTPError
	if !errors.As(err, &e) {
		return false
	}
	if e.IsQuotaExhausted() {
		return true
	}
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusNotFound, http.StatusTooManyRequests:
		return true
	}
	return false
}

// Only local review limits or invalid output permit a fallback. In
// particular, stream idle errors are provider failures even when their
// coverage classification is timeout.
func canKeepCompletedDirections(outcomes []reviewerOutcome) bool {
	complete := false
	for _, o := range outcomes {
		if o.err == nil {
			complete = complete || !isTruncatedStop(o.stats)
			continue
		}
		if llm.IsFailoverEligibleError(o.err) {
			return false
		}
		if errors.Is(o.err, ErrReviewTimeout) {
			continue
		}
		switch classifyFailure(o.err) {
		case store.FailureTurnLimit, store.FailureBudget, store.FailureFormat:
		default:
			return false
		}
	}
	return complete
}

type Endpoint struct {
	Name          string
	Client        agent.Streamer
	Model         string
	Effort        string
	IdleTimeout   time.Duration
	ContextWindow int
}

type endpointAuthKey struct{}

// WithEndpointAuth reports successful model turns and non-retryable 401s
// as each worker receives them, including overflow workers. Calls may overlap.
func WithEndpointAuth(ctx context.Context, observe func(endpoint string, success bool)) context.Context {
	return context.WithValue(ctx, endpointAuthKey{}, observe)
}

type endpointLimitKey struct{}

// WithEndpointLimit reports endpoint-wide rate-limit and quota rejections
// (HTTP 429, 402/403 exhaustion, and equivalent SSE stream errors) as each
// worker receives them, including overflow workers. Calls may overlap.
func WithEndpointLimit(ctx context.Context, observe func(endpoint string, err error)) context.Context {
	return context.WithValue(ctx, endpointLimitKey{}, observe)
}

type endpointSoftKey struct{}

// WithEndpointSoftSignal reports request-level transient/stream failures
// (502/503/504, transport, stream idle/drop) with a stable per-role sourceID
// and unique per-event ID so early soft degradation reacts before full review
// settlement without double-counting into hard breakers.
func WithEndpointSoftSignal(ctx context.Context, observe func(endpoint, sourceID, eventID string, err error)) context.Context {
	return context.WithValue(ctx, endpointSoftKey{}, observe)
}

// ReportedAuthError preserves the original rejection for classification and
// failover without counting it a second time when the review finishes.
type ReportedAuthError struct{ error }

func (e *ReportedAuthError) Unwrap() error { return e.error }

// ReportedLimitError preserves the original rate-limit or quota rejection
// for classification, retry-time scheduling, and failover without counting
// it a second time in the live breaker when the review finishes.
type ReportedLimitError struct{ Err error }

func (e *ReportedLimitError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ReportedLimitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func isUnauthorized(err error) bool {
	var e *llm.HTTPError
	return errors.As(err, &e) && e.StatusCode == http.StatusUnauthorized
}

func isEndpointLimit(err error) bool {
	var e *llm.HTTPError
	return errors.As(err, &e) && (e.StatusCode == http.StatusTooManyRequests || e.IsQuotaExhausted())
}

type EndpointError struct {
	Endpoint string
	Err      error
}

func (report *AgentReport) fail(err error) {
	report.Failed = true
	report.Stats.Failed = true
	report.Error = llm.SanitizeErrorText(err.Error())
	if errors.Is(err, ErrReviewTimeout) && report.Stats.StopReason == agent.StopReasonNone {
		report.Stats.StopReason = agent.StopReasonDeadline
	}
	var reported *ReportedAuthError
	var reportedLimit *ReportedLimitError
	var e *llm.HTTPError
	if errors.As(err, &reported) {
		report.limit = reported
	} else if errors.As(err, &reportedLimit) {
		report.limit = reportedLimit
	} else if errors.As(err, &e) && (e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusTooManyRequests || e.IsQuotaExhausted()) {
		report.limit = e
	}
}

// EndpointLimits preserves explicit provider limits even when a worker's
// error was omitted from the retryable causes or the review still succeeded.
// An error string alone is not a signal.
func (r Result) EndpointLimits() map[string]error {
	var limits map[string]error
	for _, report := range r.Agents {
		if report.limit == nil {
			continue
		}
		name := report.Model
		if name == "" {
			name = r.Model
		}
		if limits == nil {
			limits = make(map[string]error)
		}
		limits[name] = errors.Join(limits[name], report.limit)
	}
	return limits
}

func (e *EndpointError) Error() string { return e.Err.Error() }
func (e *EndpointError) Unwrap() error { return e.Err }

func hasNestedEndpointOrJoin(e error) bool {
	for cur := e; cur != nil; {
		if _, ok := cur.(*EndpointError); ok {
			return true
		}
		if _, ok := cur.(interface{ Unwrap() []error }); ok {
			return true
		}
		u, ok := cur.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		cur = u.Unwrap()
	}
	return false
}

func EndpointFailures(err error, home string) map[string]error {
	return EndpointFailuresWithLimits(err, home, nil)
}

// FailoverEndpoints excludes task-only failures from pool member selection.
// Keep those errors in the original review result for retry policy and attribution.
func (r Result) FailoverEndpoints(err error) map[string]error {
	failures := EndpointFailuresWithLimits(err, r.Model, r.EndpointLimits())
	for name, cause := range failures {
		if !providerFailure(cause) {
			delete(failures, name)
		}
	}
	return failures
}

// EndpointFailuresWithLimits groups all causes before touching a breaker.
// The same rejection may appear in both a worker report and the final error.
func EndpointFailuresWithLimits(err error, home string, limits map[string]error) map[string]error {
	out := map[string]error{}
	add := func(ep string, cause error) {
		if cause == nil {
			return
		}
		if prev, ok := out[ep]; !ok {
			out[ep] = cause
		} else {
			out[ep] = errors.Join(prev, cause)
		}
	}
	var walk func(error)
	walk = func(e error) {
		switch x := e.(type) {
		case nil:
		case *EndpointError:
			add(x.Endpoint, x.Err)
		case interface{ Unwrap() []error }:
			for _, inner := range x.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			if inner := x.Unwrap(); inner != nil && hasNestedEndpointOrJoin(inner) {
				walk(inner)
			} else {
				add(home, e)
			}
		default:
			add(home, e)
		}
	}
	walk(err)
	for name, limit := range limits {
		add(name, limit)
	}
	return out
}

func effectiveContextWindow(_ string, configured int) int {
	if configured > 0 {
		return configured
	}
	return agent.DefaultFallbackContextWindow
}

func (opts Options) homeEndpoint() Endpoint {
	return Endpoint{
		Name:          opts.checkpointEndpoint(),
		Client:        opts.Client,
		Model:         opts.Model,
		Effort:        opts.Effort,
		IdleTimeout:   opts.IdleTimeout,
		ContextWindow: effectiveContextWindow(opts.Model, opts.ContextWindow),
	}
}

func (opts Options) endpointNamed(name string) Endpoint {
	for _, ep := range opts.Overflow {
		if ep.Name == name {
			return ep
		}
	}
	return opts.homeEndpoint()
}

func sanitizeOverflow(opts Options) []Endpoint {
	home := opts.checkpointEndpoint()
	var out []Endpoint
	for _, ep := range opts.Overflow {
		ep.Name = strings.TrimSpace(ep.Name)
		if ep.Client == nil || ep.Name == "" || ep.Name == home || slices.ContainsFunc(out, func(o Endpoint) bool { return o.Name == ep.Name }) {
			continue
		}
		if ep.IdleTimeout == 0 {
			ep.IdleTimeout = opts.IdleTimeout
		}
		ep.ContextWindow = effectiveContextWindow(ep.Model, ep.ContextWindow)
		out = append(out, ep)
	}
	return out
}

type agentSlot struct {
	Endpoint
	spilled bool
	release func()
}

func (s agentSlot) wrap(err error) error {
	if err == nil || !s.spilled || errors.As(err, new(*EndpointError)) {
		return err
	}
	return &EndpointError{Endpoint: s.Name, Err: err}
}

func (s agentSlot) report(r *AgentReport) {
	if s.spilled {
		r.Model = s.Name
	}
}

func acquireAgentSlot(ctx context.Context, opts Options, cp *checkpointCoordinator, agentName string, priority slotPriority, spill bool) (agentSlot, error) {
	home := opts.homeEndpoint()
	probeGate := EndpointProbeFromContext(ctx)
	var denied map[string]bool
	for {
		req := slotRequest{lane: opts.lane, priority: priority, home: home.Name}
		if spill && len(opts.Overflow) > 0 {
			names := []string{home.Name}
			for _, ep := range opts.Overflow {
				if opts.passTracker.isTripped(ep.Name) || denied[ep.Name] {
					continue
				}
				names = append(names, ep.Name)
			}
			if pinned := cp.inProgressEndpoint(agentName); pinned != "" && slices.Contains(names, pinned) && !opts.passTracker.isTripped(pinned) && !denied[pinned] {
				req.home = pinned
			}
			for _, name := range names {
				if name != req.home {
					req.overflow = append(req.overflow, name)
				}
			}
		}
		name, release, err := acquireWorkerSlot(ctx, opts.Pool, req)
		if err != nil {
			return agentSlot{}, err
		}
		ep := opts.endpointNamed(name)
		spilled := ep.Name != home.Name
		if spilled && probeGate != nil {
			if adm := probeGate.Admit(ep.Name); !adm.Allowed {
				release()
				if denied == nil {
					denied = map[string]bool{}
				}
				denied[ep.Name] = true
				continue
			}
		}
		return agentSlot{Endpoint: ep, spilled: spilled, release: release}, nil
	}
}

func syntheticSurveyHistory(common CommonPrompts, surveyTaskText, text string) []llm.Message {
	return markLastPartCache([]llm.Message{
		{Role: "user", Parts: surveyInitialParts(common, surveyTaskText)},
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: strings.TrimSpace(text)}}},
	})
}
