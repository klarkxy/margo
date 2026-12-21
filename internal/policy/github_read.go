package policy

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

// GitHubReadKey uses a canonical host, stable non-secret account ID, owner/repo
// and the operation name from gh.ReadFailure.
type GitHubReadKey struct {
	Host, Identity, Repo, Operation string
}

// Wait for Changed or a future Until, then check again. An elapsed deadline
// alone cannot grant a permit while another reader is probing.
type GitHubReadStatus struct {
	Allowed, Probe bool
	Reason, Scope  string
	Until          time.Time
	Changed        <-chan struct{}
}

const (
	maxReadAccounts = 256
	maxReadPaths    = 1024
)

type readAccount struct{ host, identity string }

type readIncident struct {
	repo string
	at   time.Time
}

type readGroup struct {
	inFlight int
	recent   [2]readIncident
	shared   *readCooldown
	local    map[GitHubReadKey]*readCooldown
}

type readCooldown struct {
	operation string
	reason    string
	until     time.Time
	delay     time.Duration
	probe     *readReservation
	confirmed bool
}

type GitHubReadGate struct {
	mu      sync.Mutex
	now     func() time.Time
	jitter  func(time.Duration) time.Duration
	groups  map[readAccount]*readGroup
	changed chan struct{}
	sweep   time.Time
}

// GitHubReadPermit belongs to one read. Record its result or cancel its context.
// Copies refer to the same single-use reservation.
type GitHubReadPermit struct{ *readReservation }

type readReservation struct {
	gate       *GitHubReadGate
	key        GitHubReadKey
	group      *readGroup
	ctx        context.Context
	stop       func() bool
	done       bool
	probe      bool
	superseded bool
}

func NewGitHubReadGate(now func() time.Time, jitter func(time.Duration) time.Duration) *GitHubReadGate {
	if now == nil {
		now = time.Now
	}
	if jitter == nil {
		jitter = func(d time.Duration) time.Duration { return rand.N(d / 5) }
	}
	return &GitHubReadGate{
		now: now, jitter: jitter, groups: make(map[readAccount]*readGroup), changed: make(chan struct{}),
	}
}

func (g *GitHubReadGate) notify() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// Reset invalidates all outstanding permits for a retired account generation.
func (g *GitHubReadGate) Reset(host, identity string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.groups, readAccount{host, identity})
	g.notify()
}

func (g *GitHubReadGate) Check(key GitHubReadKey) GitHubReadStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.status(key, g.now())
}

func (g *GitHubReadGate) status(key GitHubReadKey, now time.Time) GitHubReadStatus {
	if !now.Before(g.sweep) {
		g.prune(now)
		g.sweep = now.Add(time.Minute)
	}
	s := GitHubReadStatus{Allowed: true, Changed: g.changed}
	group := g.groups[readAccount{key.Host, key.Identity}]
	if group == nil {
		if len(g.groups) >= maxReadAccounts {
			s.Allowed, s.Reason, s.Until = false, "permit", g.sweep
		}
		return s
	}
	local := group.local[key]
	c := group.shared
	scope := "shared"
	if c == nil {
		c, scope = local, "repo"
	}
	if c == nil {
		// Reserve room for each ordinary result to create a distinct cooldown.
		if len(group.local)+group.inFlight >= maxReadPaths {
			s.Allowed, s.Reason, s.Until = false, "permit", g.sweep
		}
		return s
	}
	s.Reason, s.Scope, s.Until = c.reason, scope, c.until
	if local != nil && local.until.After(s.Until) {
		s.Until = local.until
	}
	s.Allowed = false
	if c.probe != nil || local != nil && local.probe != nil {
		s.Reason = "permit"
	} else if !now.Before(s.Until) && (c.canConfirm(key) ||
		c.operation == "list_pulls" && key.Repo == "" && (key.Operation == "current_user" || key.Operation == "list_repos" || key.Operation == "get")) {
		// Discovery must verify identity and enumerate owners before listing pulls.
		// These reads share the probe slot but cannot confirm list recovery.
		s.Allowed, s.Probe = true, true
	}
	return s
}

func (c *readCooldown) canConfirm(key GitHubReadKey) bool {
	return c.operation == key.Operation || c.reason == string(gh.ReadRateLimit)
}

type discoveryReadKey struct{}

// WithDiscoveryReads allows a discovery round to find new probe candidates
// after the original work disappeared. It grants no recovery confirmation.
func WithDiscoveryReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, discoveryReadKey{}, true)
}

func (g *GitHubReadGate) Acquire(ctx context.Context, key GitHubReadKey) (*GitHubReadPermit, GitHubReadStatus) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	s := g.status(key, now)
	if !s.Allowed && s.Scope == "shared" && s.Reason == string(gh.ReadServer) && !now.Before(s.Until) && ctx.Value(discoveryReadKey{}) == true {
		switch key.Operation {
		case "current_user", "list_repos", "list_pulls", "graphql", "get":
			// Use the same exclusive lease. Record only confirms the failed operation.
			s.Allowed, s.Probe = true, true
		}
	}
	if ctx.Err() != nil {
		s.Allowed, s.Probe = false, false
	}
	if !s.Allowed {
		return nil, s
	}
	account := readAccount{key.Host, key.Identity}
	group := g.groups[account]
	if group == nil {
		group = &readGroup{local: make(map[GitHubReadKey]*readCooldown)}
		g.groups[account] = group
	}
	group.inFlight++
	p := &GitHubReadPermit{&readReservation{gate: g, key: key, group: group, ctx: ctx, probe: s.Probe}}
	if s.Probe {
		if group.shared != nil {
			group.shared.probe = p.readReservation
		}
		if local := group.local[key]; local != nil {
			local.probe = p.readReservation
		}
		g.notify()
		s.Changed = g.changed
	}
	p.stop = context.AfterFunc(ctx, func() { p.Record(ctx.Err()) })
	return p, s
}

// Record consumes the permit once. Only a probe that still owns its cooldown
// can confirm recovery. Ordinary requests already in flight can add evidence.
func (p *GitHubReadPermit) Record(err error) {
	failure, attributed := gh.ReadFailureOf(err)
	g, group, key := p.gate, p.group, p.key
	g.mu.Lock()
	defer g.mu.Unlock()
	if p.done {
		return
	}
	p.done = true
	p.stop()
	account := readAccount{key.Host, key.Identity}
	if g.groups[account] != group {
		return
	}
	if len(group.local)+group.inFlight >= maxReadPaths || len(g.groups) >= maxReadAccounts {
		defer g.notify()
	}
	group.inFlight--
	local, shared := group.local[key], group.shared
	ownsProbe := p.probe && (shared.owns(p) || local.owns(p))
	// Promotion revokes recovery authority, but a later server deadline
	// still applies to this account. Treat it as ordinary evidence.
	if p.probe && !ownsProbe && !failure.RetryAt.After(g.now()) {
		return
	}
	if ownsProbe {
		defer g.notify()
		success := !p.superseded && err == nil && p.ctx.Err() == nil
		if !success && !p.superseded && p.ctx.Err() == nil && !errors.Is(err, context.Canceled) && (!attributed || failure.Kind != gh.ReadRateLimit && failure.Kind != gh.ReadServer && failure.Kind != gh.ReadCanceled) {
			var api *gh.APIError
			if shared.owns(p) && shared.reason == string(gh.ReadRateLimit) && key.Repo != "" &&
				errors.As(err, &api) && (api.Status == 403 || api.Status == 404) {
				// A repository denial says nothing about the account quota. Leave
				// the shared probe available to another path immediately.
				if local == nil && len(group.local)+group.inFlight < maxReadPaths {
					local = &readCooldown{operation: key.Operation, reason: string(failure.Kind), probe: p.readReservation}
					group.local[key] = local
				}
				shared.probe = nil
			}
			for _, cooldown := range []*readCooldown{local, shared} {
				if cooldown.owns(p) {
					cooldown.until = g.now().Add(time.Minute)
					cooldown.confirmed = false
				}
			}
		}
		if shared != nil && shared.release(p, success && shared.canConfirm(key)) {
			group.shared = nil
			group.recent = [2]readIncident{}
		}
		if local.release(p, success) {
			delete(group.local, key)
		}
	}
	if p.ctx.Err() != nil || !attributed || failure.Operation != key.Operation ||
		(failure.Kind != gh.ReadServer && failure.Kind != gh.ReadRateLimit) {
		if group.inFlight == 0 && group.shared == nil && len(group.local) == 0 && group.recent[1].repo == "" {
			delete(g.groups, account)
		}
		return
	}
	if !ownsProbe {
		defer g.notify()
	}
	g.recordFailure(group, key, failure, ownsProbe)
}

func (g *GitHubReadGate) recordFailure(group *readGroup, key GitHubReadKey, failure gh.ReadFailure, probe bool) {
	local, shared := group.local[key], group.shared
	now := g.now()
	promote := failure.Kind == gh.ReadRateLimit || shared != nil
	if !promote && key.Repo != "" {
		// Before promotion, any three consecutive samples spanning two
		// repositories suffice. Only the previous two need to survive.
		a, b := group.recent[0], group.recent[1]
		promote = a.repo != "" && now.Sub(a.at) <= time.Minute && (a.repo != key.Repo || b.repo != key.Repo)
		group.recent = [2]readIncident{b, {key.Repo, now}}
	}
	c := local
	if promote {
		c = shared
		if c == nil {
			c = &readCooldown{operation: key.Operation}
			group.shared = c
			for _, prior := range group.local {
				prior.probe = nil
			}
			// A shared server incident subsumes the affected operation.
			// Other operations retain their own deadlines.
			if failure.Kind == gh.ReadServer {
				for k, prior := range group.local {
					if k.Operation != key.Operation {
						continue
					}
					if prior.until.After(c.until) {
						c.until = prior.until
					}
					delete(group.local, k)
				}
			}
		}
	} else if c == nil {
		c = &readCooldown{operation: key.Operation}
		group.local[key] = c
	}
	if c.delay == 0 || probe {
		const capDelay = 15 * time.Minute
		c.delay = min(capDelay, max(time.Minute, 2*c.delay))
		delay := c.delay + min(capDelay-c.delay, max(0, g.jitter(c.delay)))
		if until := now.Add(delay); until.After(c.until) {
			c.until = until
		}
	}
	if failure.RetryAt.After(c.until) {
		c.until = failure.RetryAt
	}
	if c.reason != string(gh.ReadRateLimit) {
		c.reason = string(failure.Kind)
	}

	if c.probe != nil {
		// A concurrent failure invalidates the result, but the request still
		// occupies the probe slot until it finishes or is canceled.
		c.probe.superseded = true
	}
	c.confirmed = false
}

func (c *readCooldown) owns(p *GitHubReadPermit) bool {
	return c != nil && c.probe == p.readReservation
}

func (c *readCooldown) release(p *GitHubReadPermit, success bool) bool {
	if !c.owns(p) {
		return false
	}
	c.probe = nil
	if !success {
		return false
	}
	if c.confirmed {
		return true
	}
	c.confirmed = true
	return false
}

// Retire abandoned incidents one hour after the last promised deadline.
func (g *GitHubReadGate) prune(now time.Time) {
	expired := func(c *readCooldown) bool {
		if c == nil || c.probe != nil || now.Before(c.until) {
			return false
		}
		return now.Sub(c.until) >= time.Hour
	}
	for account, group := range g.groups {
		if expired(group.shared) {
			group.shared = nil
			g.notify()
		}
		for key, c := range group.local {
			if expired(c) {
				delete(group.local, key)
				g.notify()
			}
		}
		if group.inFlight == 0 && group.shared == nil && len(group.local) == 0 && now.Sub(group.recent[1].at) > time.Minute {
			delete(g.groups, account)
		}
	}
}
