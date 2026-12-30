package gh

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ReadClass selects a FIFO queue in the shared read schedule.
// ReadInteractive runs ahead of regular round-robin queues (ReadPoll,
// ReadPrepare, ReadCI), yielding once to a regular queue after a burst of
// consecutive interactive grants to prevent starvation; ReadFollowup runs
// only when all higher queues are empty.
type ReadClass uint8

const (
	ReadPoll ReadClass = iota
	ReadInteractive
	ReadPrepare
	ReadCI
	ReadFollowup // Runs only when all higher queues are empty.
	readClassCount
)

const maxInteractiveBurst = 4

var regularReadClasses = [...]ReadClass{ReadPoll, ReadPrepare, ReadCI}

func regularReadIndex(class ReadClass) int {
	for i, c := range regularReadClasses {
		if c == class {
			return i
		}
	}
	return -1
}

type readClassKey struct{}

func WithReadClass(ctx context.Context, class ReadClass) context.Context {
	if class >= readClassCount {
		class = ReadPoll
	}
	return context.WithValue(ctx, readClassKey{}, class)
}

func ReadClassOf(ctx context.Context) ReadClass {
	if ctx == nil {
		return ReadPoll
	}
	class, _ := ctx.Value(readClassKey{}).(ReadClass)
	if class >= readClassCount {
		return ReadPoll
	}
	return class
}

type readKey struct{ host, identity string }

// ReadScheduler serializes reads per host and identity. Waiting callers drive
// the schedule, so an idle scheduler needs no background goroutine.
type ReadScheduler struct {
	mu     sync.Mutex
	groups map[readKey]*readGroup
	done   chan struct{}
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time
}

type readGroup struct {
	identity         string
	queues           [readClassCount]list.List
	next             int
	interactiveBurst int
	busy             bool
	startAt          time.Time
	tick             <-chan time.Time
	changed          chan struct{}

	reserve   map[string]time.Time
	secondary time.Time
	backoff   time.Duration
}

func NewReadScheduler() *ReadScheduler {
	return NewReadSchedulerWithClock(time.Now, time.After)
}

func NewReadSchedulerWithClock(now func() time.Time, after func(time.Duration) <-chan time.Time) *ReadScheduler {
	return &ReadScheduler{
		groups: make(map[readKey]*readGroup),
		done:   make(chan struct{}),
		now:    now, after: after,
	}
}

// Close cancels queued and future reads. In-flight reads retain their context.
func (s *ReadScheduler) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groups != nil {
		s.groups = nil
		close(s.done)
	}
}

func (g *readGroup) notify() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *readGroup) firstRegular() *list.Element {
	for i := range len(regularReadClasses) {
		class := regularReadClasses[(g.next+i)%len(regularReadClasses)]
		if e := g.queues[class].Front(); e != nil {
			return e
		}
	}
	return nil
}

func (g *readGroup) first() *list.Element {
	if e := g.queues[ReadInteractive].Front(); e != nil {
		if g.interactiveBurst < maxInteractiveBurst {
			return e
		}
		if reg := g.firstRegular(); reg != nil {
			return reg
		}
		return e
	}
	if reg := g.firstRegular(); reg != nil {
		return reg
	}
	return g.queues[ReadFollowup].Front()
}

// Caller holds s.mu and has checked for shutdown.
func (s *ReadScheduler) group(key readKey) *readGroup {
	g := s.groups[key]
	if g == nil {
		g = &readGroup{identity: key.identity, changed: make(chan struct{}), reserve: make(map[string]time.Time)}
		s.groups[key] = g
	}
	return g
}

// Writes bypass read admission. Only primary quota exhaustion from write
// headers propagates to the read reserve; write/content-creation secondary
// rate limits must not freeze unrelated GET reads across all repositories.
func (s *ReadScheduler) observeWrite(host, identity, resource string, status int, h http.Header, _ []byte) {
	if status == 0 || h.Get("X-RateLimit-Remaining") == "" {
		return
	}
	remaining, err := strconv.ParseUint(strings.TrimSpace(h.Get("X-RateLimit-Remaining")), 10, 64)
	if err != nil || remaining > 10 {
		return
	}
	reset := quotaReset(h.Get("X-RateLimit-Reset"))
	if reset.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groups == nil {
		return
	}
	g := s.group(readKey{strings.ToLower(host), identity})
	if reset.After(g.reserve[resource]) {
		g.reserve[resource] = reset
		g.notify()
	}
}

func (s *ReadScheduler) acquire(ctx, life context.Context, host, identity, resource string) (func(status int, header http.Header, data []byte) *APIError, error) {
	class, _ := ctx.Value(readClassKey{}).(ReadClass)
	key := readKey{strings.ToLower(host), identity}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groups == nil {
		return nil, context.Canceled
	}
	g := s.group(key)
	queue := &g.queues[class]
	entry := queue.PushBack(nil)
	defer func() {
		queue.Remove(entry)
		if !g.busy {
			g.notify()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.groups == nil || life.Err() != nil {
			return nil, context.Canceled
		}
		now := s.now()
		if until := g.blockedUntil(resource); until.After(now) {
			api := readLimitError(http.StatusTooManyRequests, now, until)
			api.localReserve = !g.secondary.After(now)
			return nil, api
		}
		var tick <-chan time.Time
		if !g.busy && g.first() == entry {
			if !now.Before(g.startAt) {
				g.busy = true
				if class == ReadInteractive {
					g.interactiveBurst++
				} else {
					g.interactiveBurst = 0
					if idx := regularReadIndex(class); idx >= 0 {
						g.next = (idx + 1) % len(regularReadClasses)
					}
				}
				g.startAt = now.Add(time.Second)
				g.tick = nil
				return func(status int, header http.Header, data []byte) *APIError {
					limited := resource == "graphql" && status == http.StatusOK && graphqlRateLimited(data)
					if status == http.StatusForbidden || status == http.StatusTooManyRequests {
						limited = parseAPIErrorAt("", "", status, header, data, "", s.now()).RateLimited
					}
					s.mu.Lock()
					defer s.mu.Unlock()
					g.busy = false
					g.notify()
					now := s.now()
					if !limited && status >= 200 && status < 300 && !now.Before(g.secondary) {
						g.backoff = 0
					}
					return g.observe(resource, status, header, limited, now)
				}, nil
			}
			if g.tick == nil {
				g.tick = s.after(g.startAt.Sub(now))
			}
			tick = g.tick
		}
		changed := g.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-life.Done():
		case <-s.done:
		case <-changed:
		case <-tick:
			// A newly queued class may now be first. Wake it too.
			s.mu.Lock()
			g.notify()
			s.mu.Unlock()
		}
		s.mu.Lock()
	}
}

func (g *readGroup) blockedUntil(resource string) time.Time {
	if reset := g.reserve[resource]; reset.After(g.secondary) {
		return reset
	}
	return g.secondary
}

func readLimitError(status int, now, until time.Time) *APIError {
	msg := "GitHub read rate limit reached"
	wait := until.Sub(now)
	if !until.IsZero() {
		if wait >= time.Second {
			msg = fmt.Sprintf("GitHub read rate limit reached (retry_at %s, in %s)", until.UTC().Format(time.RFC3339), wait.Round(time.Second))
		} else {
			msg = fmt.Sprintf("GitHub read rate limit reached (retry_at %s)", until.UTC().Format(time.RFC3339))
		}
	}
	return &APIError{
		Status: status, Message: msg, RateLimited: true,
		retryAt: until, RetryAfter: wait,
	}
}

func graphqlRateLimited(data []byte) bool {
	var response struct {
		Errors []struct{ Type string }
	}
	if json.Unmarshal(data, &response) == nil {
		for _, e := range response.Errors {
			if e.Type == "RATE_LIMITED" {
				return true
			}
		}
	}
	return false
}

func (g *readGroup) observe(resource string, status int, header http.Header, limited bool, now time.Time) *APIError {
	if status == 0 {
		return nil
	}
	remaining, err := strconv.ParseUint(strings.TrimSpace(header.Get("X-RateLimit-Remaining")), 10, 64)
	reset := quotaReset(header.Get("X-RateLimit-Reset"))
	if err == nil && remaining <= 10 && reset.After(g.reserve[resource]) {
		g.reserve[resource] = reset
	}
	if !limited {
		return nil
	}

	// An exhausted primary quota has its own reset. Secondary limits apply
	// across resources even when plenty of primary quota remains.
	delay := retryDelay(header.Get("Retry-After"), now)
	if delay > 0 || err != nil || remaining != 0 || !reset.After(now) {
		if delay > 0 {
			if until := now.Add(delay); until.After(g.secondary) {
				g.secondary = until
			}
		} else if !now.Before(g.secondary) {
			// Escalate backoff at most once per cooldown window so concurrent
			// or burst failures inside one active window do not compound to 15m.
			g.backoff = min(15*time.Minute, max(time.Minute, 2*g.backoff))
			g.secondary = now.Add(g.backoff)
		}
	}
	return readLimitError(status, now, g.blockedUntil(resource))
}

// A service may switch between the default credential and a named account.
// Bind both keys before admission so verification uses the existing queue.
func (s *ReadScheduler) identity(host, user, token string) string {
	login := strings.ToLower(strings.TrimSpace(user))
	fingerprint := sha256.Sum256([]byte(token))
	credential := "credential:" + string(fingerprint[:])
	named := "login:" + login
	if login == "" {
		named = credential
	}
	if s == nil || token == "" && login == "" {
		return named
	}
	host = strings.ToLower(host)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.groups == nil {
		return named
	}
	byLogin, byToken := readKey{host, named}, readKey{host, credential}
	if token == "" || login == "" {
		return s.group(byLogin).identity
	}
	if g := s.groups[byToken]; g != nil {
		if s.groups[byLogin] == nil {
			s.groups[byLogin] = g
		}
		return g.identity
	}
	s.groups[byToken] = s.group(byLogin)
	return s.groups[byToken].identity
}

// RetireReads revokes queued and future reads when the service replaces a client.
func (c *Client) RetireReads() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readLife == nil {
		c.readLife, c.cancelReads = context.WithCancel(context.Background())
	}
	c.cancelReads()
}

func (c *Client) readLifetime(token string) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Token != token {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	if c.readLife == nil {
		c.readLife, c.cancelReads = context.WithCancel(context.Background())
	}
	return c.readLife
}
