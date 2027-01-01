package engine

import (
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	WaitReasonBreakerOpen          = string(policy.ReasonBreakerOpen)
	WaitReasonModelProbe           = "model_probe"
	WaitReasonModelDegraded        = "model_degraded"
	WaitReasonModelPRCapacity      = "model_pr_capacity"
	WaitReasonModelWorkerCapacity  = "model_worker_capacity"
	WaitReasonGlobalPRCapacity     = "global_pr_capacity"
	WaitReasonGlobalWorkerCapacity = "global_worker_capacity"
	WaitReasonRetryBackoff         = string(policy.ReasonRetryBackoff)
	WaitReasonModelResolveError    = string(policy.ReasonModelResolveError)
	WaitReasonPriorityQueue        = "priority_queue"
	WaitReasonPreflight            = "preflight"
	WaitReasonBatchPacing          = "batch_pacing"
	WaitReasonPublishing           = "publishing"
	WaitReasonReplyWriting         = "reply_writing"
	WaitReasonReady                = string(policy.ReasonReady)
)

const (
	maxDispatchEventsPerPR  = 32
	maxDispatchEventsGlobal = 4096
)

// DispatchCandidate is the public, sanitized per-candidate state for a PR's target model.
// Private breaker keys, provider URLs, credentials, and raw upstream bodies are never included.
type DispatchCandidate struct {
	breakerKey     string    // Resolved at dispatch, retained only in the local snapshot.
	Model          string    `json:"model"`
	Canonical      string    `json:"canonical,omitempty"`
	Health         string    `json:"health"`
	Until          time.Time `json:"until,omitempty,omitzero"`
	Cause          string    `json:"cause,omitempty"`
	Probing        bool      `json:"probing,omitempty"`
	PRInUse        int       `json:"pr_in_use,omitempty"`
	PRPending      int       `json:"pr_pending,omitempty"`
	PRLimit        int       `json:"pr_limit,omitempty"`
	WorkerInUse    int       `json:"worker_in_use,omitempty"`
	WorkerReserved int       `json:"worker_reserved,omitempty"`
	WorkerLimit    int       `json:"worker_limit,omitempty"`
	EligibleHome   bool      `json:"eligible_home"`
}

// DispatchView explains how a PR's target model was resolved and why it is
// currently running, waiting, or idle.
type DispatchView struct {
	Selection      string              `json:"selection,omitempty"`
	Source         string              `json:"source,omitempty"`
	SourceLabel    string              `json:"source_label,omitempty"`
	RuleIndex      *int                `json:"rule_index,omitempty"`
	RuleName       string              `json:"rule_name,omitempty"`
	PoolStrategy   string              `json:"pool_strategy,omitempty"`
	PreferredModel string              `json:"preferred_model,omitempty"`
	ActiveModel    string              `json:"active_model,omitempty"`
	WaitReason     string              `json:"wait_reason,omitempty"`
	ExtraReasons   []string            `json:"extra_reasons,omitempty"`
	Since          time.Time           `json:"since,omitempty,omitzero"`
	RecheckAt      time.Time           `json:"recheck_at,omitempty,omitzero"`
	PendingContext string              `json:"pending_context,omitempty"`
	Error          string              `json:"error,omitempty"`
	Candidates     []DispatchCandidate `json:"candidates,omitempty"`
	Version        uint64              `json:"version,omitempty"`
}

// DispatchEvent records one deduplicated transition in a PR's target or wait state,
// including PRs that have never started an attempt.
type DispatchEvent struct {
	At             time.Time `json:"at"`
	Action         string    `json:"action,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	WaitReason     string    `json:"wait_reason,omitempty"`
	ExtraReasons   []string  `json:"extra_reasons,omitempty"`
	Selection      string    `json:"selection,omitempty"`
	Source         string    `json:"source,omitempty"`
	RuleIndex      *int      `json:"rule_index,omitempty"`
	PreferredModel string    `json:"preferred_model,omitempty"`
	ActiveModel    string    `json:"active_model,omitempty"`
	RecheckAt      time.Time `json:"recheck_at,omitempty,omitzero"`
	Error          string    `json:"error,omitempty"`
}

func (d *DispatchView) Clone() *DispatchView {
	if d == nil {
		return nil
	}
	cp := *d
	if d.RuleIndex != nil {
		idx := *d.RuleIndex
		cp.RuleIndex = &idx
	}
	cp.ExtraReasons = slices.Clone(d.ExtraReasons)
	cp.Candidates = slices.Clone(d.Candidates)
	return &cp
}

// Compact returns a copy without the per-candidate breakdown for idle list rows.
func (d *DispatchView) Compact() *DispatchView {
	if d == nil {
		return nil
	}
	cp := d.Clone()
	cp.Candidates = nil
	return cp
}

func (d *DispatchView) Equal(other *DispatchView) bool {
	if d == nil || other == nil {
		return d == other
	}
	if d.Selection != other.Selection ||
		d.Source != other.Source ||
		d.SourceLabel != other.SourceLabel ||
		d.RuleName != other.RuleName ||
		d.PoolStrategy != other.PoolStrategy ||
		d.PreferredModel != other.PreferredModel ||
		d.ActiveModel != other.ActiveModel ||
		d.WaitReason != other.WaitReason ||
		!d.Since.Equal(other.Since) ||
		!d.RecheckAt.Equal(other.RecheckAt) ||
		d.PendingContext != other.PendingContext ||
		d.Error != other.Error ||
		d.Version != other.Version {
		return false
	}
	if (d.RuleIndex == nil) != (other.RuleIndex == nil) {
		return false
	}
	if d.RuleIndex != nil && *d.RuleIndex != *other.RuleIndex {
		return false
	}
	if !slices.Equal(d.ExtraReasons, other.ExtraReasons) {
		return false
	}
	if len(d.Candidates) != len(other.Candidates) {
		return false
	}
	for i := range d.Candidates {
		a, b := d.Candidates[i], other.Candidates[i]
		if a.Model != b.Model ||
			a.breakerKey != b.breakerKey ||
			a.Canonical != b.Canonical ||
			a.Health != b.Health ||
			!a.Until.Equal(b.Until) ||
			a.Cause != b.Cause ||
			a.Probing != b.Probing ||
			a.PRInUse != b.PRInUse ||
			a.PRPending != b.PRPending ||
			a.PRLimit != b.PRLimit ||
			a.WorkerInUse != b.WorkerInUse ||
			a.WorkerReserved != b.WorkerReserved ||
			a.WorkerLimit != b.WorkerLimit ||
			a.EligibleHome != b.EligibleHome {
			return false
		}
	}
	return true
}

func (ev DispatchEvent) clone() DispatchEvent {
	if ev.RuleIndex != nil {
		idx := *ev.RuleIndex
		ev.RuleIndex = &idx
	}
	ev.ExtraReasons = slices.Clone(ev.ExtraReasons)
	return ev
}

type resolvedCandidate struct {
	Model      string
	Canonical  string
	BreakerKey string
	Order      int
}

type resolvedTarget struct {
	priority       bool
	Selection      string
	Source         string
	SourceLabel    string
	RuleIndex      int
	RuleName       string
	PoolName       string
	PoolStrategy   string
	PoolOverflow   bool
	PendingContext string
	ResolveError   string
	Candidates     []resolvedCandidate
}

func (t resolvedTarget) breakerKeys() []string {
	if t.ResolveError != "" {
		return nil
	}
	if len(t.Candidates) == 0 {
		if strings.TrimSpace(t.Selection) == "" {
			return []string{""}
		}
		return nil
	}
	keys := make([]string, len(t.Candidates))
	for i, c := range t.Candidates {
		keys[i] = c.BreakerKey
	}
	return keys
}

func (t resolvedTarget) canonicalCandidates() []string {
	if t.ResolveError != "" || len(t.Candidates) == 0 {
		return nil
	}
	out := make([]string, 0, len(t.Candidates))
	for _, c := range t.Candidates {
		if c.Canonical != "" && !slices.Contains(out, c.Canonical) {
			out = append(out, c.Canonical)
		}
	}
	return out
}

type dispatchSignature struct {
	action         policy.Action
	reason         policy.Reason
	waitReason     string
	extraReasons   string
	selection      string
	source         string
	ruleIndex      int
	preferredModel string
	activeModel    string
	recheckUnix    int64
	pendingContext string
	resolveError   string
}

type globalDispatchRef struct {
	key state.PRKey
	seq uint64
}

type storedDispatchEvent struct {
	seq uint64
	ev  DispatchEvent
}

func (e *Engine) resolveTargetForPR(pr *prState) resolvedTarget {
	target := e.resolveTargetWithConfig(e.cfg, pr)
	target.priority = e.isPriorityPR(pr)
	return target
}

func (e *Engine) resolveTargetWithConfig(cfg store.Config, pr *prState) resolvedTarget {
	out := resolvedTarget{RuleIndex: -1}
	var flags store.RunFlags
	var repoFullName string
	var repoEntry *store.RepoConfig
	var person *store.PersonConfig
	var routeCtx store.RouteContext
	if pr != nil {
		if req := e.book.Request(pr.key); req != nil && strings.TrimSpace(req.Params.Model) != "" {
			flags.Model = strings.TrimSpace(req.Params.Model)
		}
		repoFullName = pr.key.FullName()
		repoEntry = store.FindRepo(cfg, repoFullName)
		routeCtx = e.routeContextForPR(pr)
		person = store.FindPerson(cfg, routeCtx.Author)
	}
	rm, _ := store.ResolveModelFor(cfg, store.RunScope{
		Repo:               repoEntry,
		RepoIndex:          -1,
		Person:             person,
		PersonIndex:        -1,
		RepoName:           repoFullName,
		Author:             routeCtx.Author,
		AuthorAssociation:  routeCtx.AuthorAssociation,
		Me:                 routeCtx.Me,
		ReviewersKnown:     routeCtx.ReviewersKnown,
		RequestedReviewers: routeCtx.RequestedReviewers,
		HasPostedDraft:     routeCtx.HasPostedDraft,
		Flags:              flags,
	})
	out.Selection = strings.TrimSpace(rm.Selection)
	out.Source = rm.SourceKind
	out.SourceLabel = rm.SourceLabel
	if out.Source == "flag" {
		out.Source = "manual"
		out.SourceLabel = "manual"
	}
	out.RuleIndex = rm.RuleIndex
	out.RuleName = rm.RuleName
	out.PendingContext = rm.PendingContext
	if out.Selection == "" {
		return out
	}
	members, poolCfg, poolKey, err := store.ExpandModelCandidates(cfg, out.Selection)
	if err != nil {
		out.ResolveError = llm.SanitizeErrorText(err.Error())
		return out
	}
	if len(cfg.Providers) > 0 {
		if err := store.ValidateModelSelection(cfg, out.Selection); err != nil {
			out.ResolveError = llm.SanitizeErrorText(err.Error())
			return out
		}
	}
	if poolCfg != nil {
		out.PoolName = poolKey
		out.PoolStrategy = poolCfg.EffectiveStrategy()
		out.PoolOverflow = poolCfg.Overflow
	}
	out.Candidates = make([]resolvedCandidate, len(members))
	for i, member := range members {
		out.Candidates[i] = resolvedCandidate{
			Model:      member,
			Canonical:  store.CanonicalModelEndpoint(cfg, member),
			BreakerKey: breakerKeyFor(cfg, member),
			Order:      i,
		}
	}
	return out
}

func (e *Engine) admissionEndpointsForTarget(t resolvedTarget, now time.Time) []string {
	if t.ResolveError != "" || len(t.Candidates) == 0 {
		return nil
	}
	if t.PoolName == "" && len(t.Candidates) == 1 {
		return []string{t.Candidates[0].Canonical}
	}
	healthy := make([]string, 0, len(t.Candidates))
	degraded := make([]string, 0, len(t.Candidates))
	for _, c := range t.Candidates {
		if !e.breakers.IsAvailableFor(c.BreakerKey, "", now) {
			continue
		}
		// Soft degradation limits background expansion. A priority handoff
		// rechecks these candidates after its own lane is already counted.
		if !t.priority && e.breakers.IsDegraded(c.BreakerKey, now) && e.pool.InUsePRFor(c.Canonical) > 0 {
			degraded = append(degraded, c.Canonical)
			continue
		}
		healthy = append(healthy, c.Canonical)
	}
	if len(healthy) == 0 {
		healthy = degraded
	}
	if len(healthy) == 0 {
		for _, c := range t.Candidates {
			healthy = append(healthy, c.Canonical)
		}
	}
	if t.PoolStrategy == store.PoolStrategyFailover && len(healthy) > 0 {
		return healthy[:1]
	}
	slices.Sort(healthy)
	return slices.Compact(healthy)
}

func (e *Engine) breakerSoftDegradedBlocksTarget(t resolvedTarget, now time.Time) (bool, time.Time) {
	if t.ResolveError != "" || len(t.Candidates) == 0 {
		return false, time.Time{}
	}
	var earliest time.Time
	hasDegraded := false
	for _, c := range t.Candidates {
		if !e.breakers.IsAvailableFor(c.BreakerKey, "", now) {
			continue
		}
		until := e.breakers.DegradedUntil(c.BreakerKey, now)
		if until.IsZero() {
			// At least one non-degraded healthy candidate is available.
			return false, time.Time{}
		}
		if e.pool.InUsePRFor(c.Canonical) == 0 {
			// No in-flight PR on this degraded endpoint: allow 1 controlled recovery PR.
			return false, time.Time{}
		}
		hasDegraded = true
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return hasDegraded, earliest
}

func (e *Engine) breakerOpenUntilForTarget(t resolvedTarget, now time.Time) time.Time {
	keys := t.breakerKeys()
	if len(keys) == 0 {
		return time.Time{}
	}
	return e.breakers.OpenUntilForCandidates(keys, now)
}

func (e *Engine) breakerProbeBlocksTarget(t resolvedTarget, now time.Time) bool {
	keys := t.breakerKeys()
	if len(keys) == 0 {
		return false
	}
	return e.breakers.ProbeBlockedForCandidates(keys, now)
}

type dispatchSnapshotCache struct {
	now               time.Time
	globalPRRunning   int
	globalPRPriority  int
	globalPRPreparing int
	pending           [][]string
	globalPRPrepPrio  int
	globalPRLimit     int
	globalWorkerInUse int
	globalWorkerRes   int
	globalWorkerLimit int
	globalWorkerFree  int
	hasGlobalPool     bool
	healthByKey       map[string]policy.EndpointHealth
	capByCanonical    map[string]review.EndpointCapacity
}

func (e *Engine) newDispatchSnapshotCache(now time.Time) *dispatchSnapshotCache {
	total, prioRunning := e.runningBreakdown()
	c := &dispatchSnapshotCache{
		now:               now,
		globalPRRunning:   total,
		globalPRPriority:  prioRunning,
		globalPRPreparing: len(e.preparing) + len(e.preparingPriority),
		pending:           e.preparingEndpoints(now),
		globalPRPrepPrio:  len(e.preparingPriority),
		globalPRLimit:     e.concurrency(),
		globalWorkerFree:  e.pool.AvailableSlots(),
		healthByKey:       make(map[string]policy.EndpointHealth),
		capByCanonical:    make(map[string]review.EndpointCapacity),
	}
	return c
}

func (c *dispatchSnapshotCache) loadCandidates(e *Engine, candidates []resolvedCandidate) {
	var missingKeys []string
	var missingCanon []string
	for _, cand := range candidates {
		if _, ok := c.healthByKey[cand.BreakerKey]; !ok {
			missingKeys = append(missingKeys, cand.BreakerKey)
		}
		if _, ok := c.capByCanonical[cand.Canonical]; !ok {
			missingCanon = append(missingCanon, cand.Canonical)
		}
	}
	if len(missingKeys) > 0 {
		statuses := e.breakers.EndpointStatuses(missingKeys, c.now)
		for i, key := range missingKeys {
			c.healthByKey[key] = statuses[i]
		}
	}
	if !c.hasGlobalPool || len(missingCanon) > 0 {
		inUse, reserved, limit, caps := e.pool.EndpointCapacitiesWithPending(missingCanon, c.pending)
		c.globalWorkerInUse = inUse
		c.globalWorkerRes = reserved
		c.globalWorkerLimit = limit
		c.hasGlobalPool = true
		for i, canon := range missingCanon {
			c.capByCanonical[canon] = caps[i]
		}
	}
}

func (e *Engine) evaluateDispatch(pr *prState, now time.Time, cache *dispatchSnapshotCache) *DispatchView {
	if cache == nil {
		cache = e.newDispatchSnapshotCache(now)
	}
	var target resolvedTarget
	if pr.running != nil {
		target = pr.running.resolved
	} else {
		target = e.resolveTargetForPR(pr)
	}
	cache.loadCandidates(e, target.Candidates)

	prio := e.isPriorityPR(pr)
	dv := &DispatchView{
		Selection:      target.Selection,
		Source:         target.Source,
		SourceLabel:    target.SourceLabel,
		RuleName:       target.RuleName,
		PoolStrategy:   target.PoolStrategy,
		PendingContext: target.PendingContext,
		Error:          target.ResolveError,
	}
	if target.RuleIndex >= 0 {
		idx := target.RuleIndex
		dv.RuleIndex = &idx
	}

	var anyOpen, allOpen, anyProbing, allBlockedByProbe bool
	var earliestOpen time.Time
	if len(target.Candidates) > 0 {
		allOpen = true
		allBlockedByProbe = true
		dv.Candidates = make([]DispatchCandidate, len(target.Candidates))
		for i, cand := range target.Candidates {
			h := cache.healthByKey[cand.BreakerKey]
			capSnap := cache.capByCanonical[cand.Canonical]
			eligibleHome := h.State == "healthy" || h.State == "half_open"
			if prio && h.State == "probing" {
				eligibleHome = true
			}
			if h.State == "open" {
				anyOpen = true
				if earliestOpen.IsZero() || (!h.Until.IsZero() && h.Until.Before(earliestOpen)) {
					earliestOpen = h.Until
				}
			} else {
				allOpen = false
			}
			if h.State == "probing" {
				anyProbing = true
			}
			if h.State != "open" && h.State != "probing" {
				allBlockedByProbe = false
			}
			if dv.PreferredModel == "" && eligibleHome {
				dv.PreferredModel = cand.Model
			}
			dv.Candidates[i] = DispatchCandidate{
				breakerKey:     cand.BreakerKey,
				Model:          cand.Model,
				Canonical:      cand.Canonical,
				Health:         h.State,
				Until:          h.Until,
				Cause:          h.Cause.Reason,
				Probing:        h.Probing,
				PRInUse:        capSnap.PRInUse,
				PRPending:      capSnap.PRPending,
				PRLimit:        min(capSnap.PRLimit, cache.globalPRLimit),
				WorkerInUse:    capSnap.WorkerInUse,
				WorkerReserved: capSnap.WorkerReserved,
				WorkerLimit:    min(capSnap.WorkerLimit, cache.globalWorkerLimit),
				EligibleHome:   eligibleHome,
			}
		}
		if dv.PreferredModel == "" {
			dv.PreferredModel = target.Candidates[0].Model
		}
	}

	if pr.running != nil {
		dv.ActiveModel = pr.running.activeModel
	}

	addExtra := func(reason string) {
		if reason == "" || reason == dv.WaitReason || slices.Contains(dv.ExtraReasons, reason) {
			return
		}
		dv.ExtraReasons = append(dv.ExtraReasons, reason)
	}

	switch {
	case pr.running != nil:
		// Running attempts have no wait reason.
	case target.ResolveError != "":
		dv.WaitReason = WaitReasonModelResolveError
	case pr.decision.Action == policy.ActionIdle:
		// Idle PRs report resolved target metadata without a wait reason.
	case pr.decision.Action == policy.ActionWait:
		dv.WaitReason = string(pr.decision.Reason)
		if pr.decision.At.After(now) {
			dv.RecheckAt = pr.decision.At
		}
		if allOpen {
			addExtra(WaitReasonBreakerOpen)
		} else if !prio && allBlockedByProbe && anyProbing {
			addExtra(WaitReasonModelProbe)
		}
		if anyOpen && !allOpen {
			addExtra(WaitReasonBreakerOpen)
		}
	case pr.decision.Action == policy.ActionRun:
		repo := pr.key.FullName()
		endpoints := e.admissionEndpointsForTarget(target, now)
		inFlight := cache.globalPRRunning + cache.globalPRPreparing
		priorityActive := cache.globalPRPriority + cache.globalPRPrepPrio
		openSlots := cache.globalPRLimit + expressConcurrency - inFlight
		priorityLimit := cache.globalPRLimit - cache.globalPRPriority
		canRunPriority := openSlots > 0 && priorityLimit > 0
		canRunNormal := cache.globalPRRunning < cache.globalPRLimit &&
			inFlight < cache.globalPRLimit+min(priorityActive, expressConcurrency)

		var reasons []string
		if pr.publishing {
			reasons = append(reasons, WaitReasonPublishing)
		}
		if e.replies.isWriting(repo) {
			reasons = append(reasons, WaitReasonReplyWriting)
		}
		if prio && e.preparingPriority[pr.key] != nil || !prio && e.preparing[repo] != nil {
			reasons = append(reasons, WaitReasonPreflight)
		}
		if !prio && pr.decision.Trigger == policy.TriggerBatchRetry {
			preparedBatch := pr.preflight != nil && pr.preflight.batch
			if !e.batchSlotAvailable() || (!preparedBatch && now.Before(e.lastBatchStart.Add(batchStartInterval))) {
				reasons = append(reasons, WaitReasonBatchPacing)
				if !preparedBatch && now.Before(e.lastBatchStart.Add(batchStartInterval)) && dv.RecheckAt.IsZero() {
					dv.RecheckAt = e.lastBatchStart.Add(batchStartInterval)
				}
			}
		}
		if !prio && len(target.Candidates) > 0 && allBlockedByProbe && anyProbing {
			reasons = append(reasons, WaitReasonModelProbe)
		}
		if !prio {
			if degradedBlocked, until := e.breakerSoftDegradedBlocksTarget(target, now); degradedBlocked {
				reasons = append(reasons, WaitReasonModelDegraded)
				if dv.RecheckAt.IsZero() || (until.After(now) && until.Before(dv.RecheckAt)) {
					dv.RecheckAt = until
				}
			}
		}
		if len(endpoints) > 0 {
			pending := cache.pending
			read := e.preparing[repo]
			if e.preflightClient() == nil || pr.preparedDetail() != nil || e.preparingPriority[pr.key] != nil || (read != nil && read.prKey == pr.key) {
				// A prepared PR competes for actual lanes. A read in progress
				// already owns its preflight budget and must not count twice.
				pending = nil
			}
			if !e.pool.CanReservePRWithPending(pending, endpoints...) {
				reasons = append(reasons, WaitReasonModelPRCapacity)
			} else if !e.pool.CanPrepare(prio, endpoints...) {
				reasons = append(reasons, WaitReasonModelWorkerCapacity)
			}
		}
		if prio && !canRunPriority || !prio && !canRunNormal {
			reasons = append(reasons, WaitReasonGlobalPRCapacity)
		}
		if cache.globalWorkerFree <= 0 {
			reasons = append(reasons, WaitReasonGlobalWorkerCapacity)
		}
		if len(reasons) == 0 && len(endpoints) > 0 && !e.pool.CanAdmit(prio, endpoints...) {
			reasons = append(reasons, WaitReasonPriorityQueue)
		}
		if len(reasons) > 0 {
			dv.WaitReason = reasons[0]
			for _, extra := range reasons[1:] {
				addExtra(extra)
			}
		} else {
			dv.WaitReason = WaitReasonReady
		}
		if anyOpen {
			addExtra(WaitReasonBreakerOpen)
			if dv.RecheckAt.IsZero() && earliestOpen.After(now) {
				dv.RecheckAt = earliestOpen
			}
		}
	}

	sig := dispatchSignature{
		action:         pr.decision.Action,
		reason:         pr.decision.Reason,
		waitReason:     dv.WaitReason,
		extraReasons:   strings.Join(dv.ExtraReasons, ","),
		selection:      dv.Selection,
		source:         dv.Source,
		ruleIndex:      target.RuleIndex,
		preferredModel: dv.PreferredModel,
		activeModel:    dv.ActiveModel,
		recheckUnix:    dv.RecheckAt.Unix(),
		pendingContext: dv.PendingContext,
		resolveError:   dv.Error,
	}
	if !pr.hasDispatchSig || pr.dispatchSig != sig {
		pr.hasDispatchSig = true
		pr.dispatchSig = sig
		pr.dispatchVersion++
		if dv.WaitReason != "" && dv.WaitReason != WaitReasonReady {
			pr.dispatchSince = now
		} else {
			pr.dispatchSince = time.Time{}
		}
		e.recordDispatchEvent(pr, now, dv)
	}
	dv.Since = pr.dispatchSince
	dv.Version = pr.dispatchVersion
	return dv
}

func (e *Engine) recordDispatchEvent(pr *prState, now time.Time, dv *DispatchView) {
	// Skip recording noisy idle events for unwatched historical PRs with no active state.
	if pr.decision.Action == policy.ActionIdle && len(pr.dispatchEvents) == 0 && dv.Error == "" && pr.running == nil {
		return
	}
	ev := DispatchEvent{
		At:             now,
		Action:         string(pr.decision.Action),
		Reason:         string(pr.decision.Reason),
		WaitReason:     dv.WaitReason,
		ExtraReasons:   slices.Clone(dv.ExtraReasons),
		Selection:      dv.Selection,
		Source:         dv.Source,
		PreferredModel: dv.PreferredModel,
		ActiveModel:    dv.ActiveModel,
		RecheckAt:      dv.RecheckAt,
		Error:          dv.Error,
	}
	if dv.RuleIndex != nil {
		idx := *dv.RuleIndex
		ev.RuleIndex = &idx
	}
	e.dispatchEventSeq++
	seq := e.dispatchEventSeq
	pr.dispatchEvents = append(pr.dispatchEvents, storedDispatchEvent{seq: seq, ev: ev})
	pr.dispatchEventsSnap = nil
	e.dispatchEventRing = append(e.dispatchEventRing, globalDispatchRef{key: pr.key, seq: seq})
	e.dispatchEventTotal++

	if len(pr.dispatchEvents) > maxDispatchEventsPerPR {
		pr.dispatchEvents = pr.dispatchEvents[1:]
		pr.dispatchEventsSnap = nil
		e.dispatchEventTotal--
	}
	for e.dispatchEventTotal > maxDispatchEventsGlobal && len(e.dispatchEventRing) > 0 {
		ref := e.dispatchEventRing[0]
		e.dispatchEventRing = e.dispatchEventRing[1:]
		if targetPR, ok := e.prs[ref.key]; ok && len(targetPR.dispatchEvents) > 0 && targetPR.dispatchEvents[0].seq == ref.seq {
			targetPR.dispatchEvents = targetPR.dispatchEvents[1:]
			targetPR.dispatchEventsSnap = nil
			e.dispatchEventTotal--
		}
	}
	// Compact stale tombstones from the global ring when it grows past 2x cap.
	if len(e.dispatchEventRing) > maxDispatchEventsGlobal*2 {
		kept := e.dispatchEventRing[:0]
		for _, ref := range e.dispatchEventRing {
			if targetPR, ok := e.prs[ref.key]; ok && len(targetPR.dispatchEvents) > 0 && targetPR.dispatchEvents[0].seq <= ref.seq {
				kept = append(kept, ref)
			}
		}
		e.dispatchEventRing = kept
	}
}

// PRDispatchEvents returns a bounded, immutable copy of a PR's dispatch transition
// history (oldest to newest), including PRs that have never started an attempt.
func (e *Engine) PRDispatchEvents(key state.PRKey) []DispatchEvent {
	snap := e.Snapshot()
	if snap == nil || snap.dispatchEvents == nil {
		return nil
	}
	src := snap.dispatchEvents[key]
	if len(src) == 0 {
		return nil
	}
	out := make([]DispatchEvent, len(src))
	for i, ev := range src {
		out[i] = ev.clone()
	}
	return out
}
