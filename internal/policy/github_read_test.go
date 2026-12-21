package policy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

var readA = GitHubReadKey{Host: "github.test", Identity: "alice", Repo: "org/a", Operation: "get_pr"}
var readB = GitHubReadKey{Host: "github.test", Identity: "alice", Repo: "org/b", Operation: "get_pr"}

type readFixture struct {
	*GitHubReadGate
	seconds  atomic.Int64
	requests atomic.Int32
	client   *gh.Client
}

func newReadFixture(t *testing.T, code int, retry string) *readFixture {
	f := new(readFixture)
	f.GitHubReadGate = NewGitHubReadGate(f.now, func(time.Duration) time.Duration { return 0 })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		w.WriteHeader(code)
		fmt.Fprint(w, `{"message":"fixture"}`)
	}))
	t.Cleanup(server.Close)
	f.client = &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	return f
}

func (f *readFixture) now() time.Time { return time.Unix(1900000000+f.seconds.Load(), 0) }

func (f *readFixture) failure(t *testing.T, k GitHubReadKey) error {
	t.Helper()
	_, err := f.client.GetPR(gh.WithReadLimits(t.Context(), 5*time.Second, f.now), "org", k.Repo[4:], 7)
	if _, ok := gh.ReadFailureOf(err); !ok {
		t.Fatalf("missing GitHub failure: %v", err)
	}
	return err
}

func (f *readFixture) take(t *testing.T, k GitHubReadKey) *GitHubReadPermit {
	t.Helper()
	p, s := f.Acquire(t.Context(), k)
	if p == nil || !s.Allowed {
		t.Fatalf("%v denied: %+v", k, s)
	}
	return p
}

func (f *readFixture) raceForPermit(t *testing.T, n int) []*GitHubReadPermit {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	winners := make(chan *GitHubReadPermit, n)
	for i := range n {
		wg.Go(func() {
			<-start
			k := readA
			k.Repo = fmt.Sprintf("org/r%d", i)
			p, s := f.Acquire(t.Context(), k)
			if p != nil {
				if !s.Probe {
					t.Error("ordinary read escaped cooldown")
				}
				winners <- p
			} else if s.Allowed || s.Changed == nil {
				t.Errorf("invalid wait: %+v", s)
			}
		})
	}
	close(start)
	wg.Wait()
	close(winners)
	var got []*GitHubReadPermit
	for p := range winners {
		got = append(got, p)
	}
	return got
}

func TestGitHubReadCooldownScopes(t *testing.T) {
	f := newReadFixture(t, 503, "")
	a, late, old := f.take(t, readA), f.take(t, readA), f.take(t, readA)
	changed := f.Check(readA).Changed
	a.Record(f.failure(t, readA))
	select {
	case <-changed:
	default:
		t.Fatal("missed transition")
	}
	list := readA
	list.Operation = "list_pulls"
	if s := f.Check(readA); s.Allowed || s.Reason != "server" || s.Scope != "repo" || !s.Until.Equal(f.now().Add(time.Minute)) || !f.Check(readB).Allowed || !f.Check(list).Allowed {
		t.Fatalf("first failure: %+v", s)
	}
	b := f.take(t, readB)
	b.Record(f.failure(t, readB))
	if f.Check(readB).Scope != "repo" {
		t.Fatal("promoted after two errors")
	}
	late.Record(f.failure(t, readA))
	old.Record(nil)
	if s := f.Check(list); s.Allowed || s.Scope != "shared" {
		t.Fatalf("shared: %+v", s)
	}
	for _, k := range []GitHubReadKey{{Host: "other", Identity: "alice", Repo: readA.Repo, Operation: "get_pr"}, {Host: readA.Host, Identity: "bob", Repo: readA.Repo, Operation: "get_pr"}} {
		if !f.Check(k).Allowed {
			t.Fatal("unrelated principal blocked")
		}
	}
	if n := len(f.raceForPermit(t, 248)); n != 0 {
		t.Fatalf("early permits: %d", n)
	}
	f.seconds.Store(60)
	if f.Check(list).Allowed {
		t.Fatal("unrelated operation may probe")
	}
	winners := f.raceForPermit(t, 248)
	if len(winners) != 1 {
		t.Fatalf("winners: %d", len(winners))
	}
	if s := f.Check(readB); s.Allowed || s.Reason != "permit" {
		t.Fatalf("in flight: %+v", s)
	}
	winners[0].Record(f.failure(t, winners[0].key))
	if f.requests.Load() != 4 || f.Check(readB).Until.Sub(f.now()) != 2*time.Minute {
		t.Fatalf("requests=%d status=%+v", f.requests.Load(), f.Check(readB))
	}
	t.Logf("3 initial requests, 248 blocked, 1/248 admitted at +60s, %d HTTP requests total, next wait 120s", f.requests.Load())
}

func TestGitHubReadPersistent(t *testing.T) {
	for _, n := range []int{1, 248} {
		f := newReadFixture(t, 503, "")
		f.take(t, readA).Record(f.failure(t, readA))
		for sec := int64(1); sec <= 600; sec++ {
			f.seconds.Store(sec)
			for range n {
				if p, _ := f.Acquire(t.Context(), readA); p != nil {
					p.Record(f.failure(t, readA))
				}
			}
		}
		if f.requests.Load() != 4 || f.Check(readA).Until.Sub(f.now()) != 300*time.Second {
			t.Fatalf("queue=%d calls=%d status=%+v", n, f.requests.Load(), f.Check(readA))
		}
		t.Logf("queue=%d, 600 virtual seconds, HTTP calls=%d (initial + 3 probes)", n, f.requests.Load())
		for _, want := range []time.Duration{15 * time.Minute, 15 * time.Minute} {
			f.seconds.Store(f.Check(readA).Until.Unix() - 1900000000)
			f.take(t, readA).Record(f.failure(t, readA))
			if got := f.Check(readA).Until.Sub(f.now()); got != want {
				t.Fatalf("cap: %v", got)
			}
		}
	}
}

func TestQuotaProbeAfterOriginalCallerLeaves(t *testing.T) {
	f := newReadFixture(t, 429, "")
	f.take(t, readA).Record(f.failure(t, readA))
	f.seconds.Store(60)
	other := readB
	other.Operation = "list_pulls"
	probe := f.take(t, other)
	if f.Check(readA).Allowed {
		t.Fatal("second probe admitted")
	}
	probe.Record(nil)
	f.take(t, readB).Record(nil)
	if s := f.Check(readA); !s.Allowed || s.Probe {
		t.Fatalf("quota did not recover: %+v", s)
	}
}

func TestProbeNotFoundDoesNotSpin(t *testing.T) {
	f := newReadFixture(t, 503, "")
	missing := newReadFixture(t, 404, "")
	f.take(t, readA).Record(f.failure(t, readA))
	f.seconds.Store(60)
	f.take(t, readA).Record(missing.failure(t, readA))
	if s := f.Check(readA); s.Allowed || !s.Until.Equal(f.now().Add(time.Minute)) {
		t.Fatalf("404: %+v", s)
	}
	f.seconds.Store(120)
	if !f.Check(readA).Probe {
		t.Fatal("probe not rearmed")
	}
}

func TestGitHubReadDeadlines(t *testing.T) {
	for _, code := range []int{503, 429} {
		f := newReadFixture(t, code, "1800")
		f.take(t, readA).Record(f.failure(t, readA))
		f.seconds.Store(1799)
		if s := f.Check(readA); s.Allowed || s.Until.Sub(f.now()) != time.Second {
			t.Fatalf("HTTP %d: %+v", code, s)
		}
		if code == 429 && f.Check(readB).Reason != "rate_limit" {
			t.Fatal("missing shared quota")
		}
		f.seconds.Store(1800)
		if !f.Check(readA).Probe {
			t.Fatal("probe not ready")
		}
	}
	f := newReadFixture(t, 503, "")
	f.GitHubReadGate = NewGitHubReadGate(f.now, func(d time.Duration) time.Duration { return d / 10 })
	f.take(t, readA).Record(f.failure(t, readA))
	if f.Check(readA).Until.Sub(f.now()) != 66*time.Second {
		t.Fatal("missing jitter")
	}
}

func TestGitHubReadGeneration(t *testing.T) {
	f := newReadFixture(t, 503, "")
	err := f.failure(t, readA)
	old := f.take(t, readA)
	f.take(t, readA).Record(err)
	f.seconds.Store(60)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, _ := f.Acquire(ctx, readA)
	if p == nil {
		t.Fatal("missing probe")
	}
	changed := f.Check(readA).Changed
	cancel()
	select {
	case <-changed:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled probe held lease")
	}
	next := f.take(t, readA)
	p.Record(nil)
	old.Record(nil)
	if f.Check(readA).Allowed {
		t.Fatal("late success stole lease")
	}
	copyOfNext := *next
	copyOfNext.Record(nil)
	next.Record(nil)
	if !f.Check(readA).Probe {
		t.Fatal("first success opened gate")
	}
	confirm := f.take(t, readA)
	f.Reset(readA.Host, readA.Identity)
	f.take(t, readA).Record(err)
	confirm.Record(nil)
	if f.Check(readA).Allowed {
		t.Fatal("previous account unlocked new generation")
	}
	f.seconds.Store(120)
	f.take(t, readA).Record(nil)
	f.take(t, readA).Record(nil)
	if s := f.Check(readA); !s.Allowed || s.Probe {
		t.Fatalf("not recovered: %+v", s)
	}
}

func TestGitHubReadEvidence(t *testing.T) {
	f := newReadFixture(t, 403, "")
	breaker := NewBreakerSet()
	for range 10 {
		breaker.Record("model", ErrClassProviderTransient, f.now())
	}
	if breaker.IsHealthy("model", f.now()) {
		t.Fatal("model breaker setup")
	}
	for _, err := range []error{f.failure(t, readA), context.Canceled, context.DeadlineExceeded, errors.New("git exit 1"), errors.New("model 503"), nil} {
		f.take(t, readA).Record(err)
		if !f.Check(readA).Allowed {
			t.Fatalf("froze on %v", err)
		}
	}
	server := newReadFixture(t, 503, "")
	err := server.failure(t, readA)
	list := readA
	list.Operation = "list_pulls"
	f.take(t, list).Record(err)
	if !f.Check(list).Allowed {
		t.Fatal("wrong operation counted")
	}
	a, b := f.take(t, readA), f.take(t, readA)
	a.Record(err)
	b.Record(err)
	if breaker.IsHealthy("model", f.now()) {
		t.Fatal("GitHub cleared model breaker")
	}
	breaker.Record("model", "", f.now())
	if f.Check(readA).Allowed {
		t.Fatal("model cleared GitHub")
	}
	f.seconds.Store(61)
	f.take(t, readB).Record(err)
	if f.Check(readB).Scope != "repo" {
		t.Fatal("old evidence promoted")
	}
	f.seconds.Store(4000)
	if s := f.Check(readB); !s.Allowed || s.Probe {
		t.Fatalf("idle state retained: %+v", s)
	}
}

func TestGitHubReadConcurrentRecord(t *testing.T) {
	f := newReadFixture(t, 503, "")
	err := f.failure(t, readA)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 248 {
		k := readA
		if i%2 == 0 {
			k = readB
		}
		p := f.take(t, k)
		wg.Go(func() { <-start; p.Record(err); p.Record(nil) })
	}
	close(start)
	wg.Wait()
	if s := f.Check(readA); s.Scope != "shared" || s.Until.Sub(f.now()) != time.Minute {
		t.Fatalf("concurrent failures: %+v", s)
	}
}

func TestGitHubReadCapacity(t *testing.T) {
	f := newReadFixture(t, 503, "7200")
	err := f.failure(t, readA)
	k := readA
	for i := range maxReadAccounts {
		k.Identity = fmt.Sprint(i)
		f.take(t, k).Record(err)
	}
	if s := f.Check(readB); s.Allowed || s.Reason != "permit" || !s.Until.After(f.now()) {
		t.Fatalf("unbounded admission: %+v", s)
	}
	f.seconds.Store(7199)
	if f.Check(k).Allowed {
		t.Fatal("evicted server deadline")
	}
	f.seconds.Store(7200)
	f.take(t, k).Record(nil)
	f.take(t, k).Record(nil)
	f.seconds.Store(10801)
	if !f.Check(readB).Allowed {
		t.Fatal("expired accounts blocked admission")
	}
}

func TestGitHubReadOverlap(t *testing.T) {
	f := newReadFixture(t, 503, "")
	err := f.failure(t, readA)
	late := f.take(t, readA)
	f.take(t, readA).Record(err)
	f.seconds.Store(60)
	probe := f.take(t, readA)
	late.Record(err)
	if f.Check(readA).Allowed {
		t.Fatal("two simultaneous probes")
	}
	probe.Record(nil)
	f.take(t, readA).Record(nil)
	if !f.Check(readA).Probe {
		t.Fatal("superseded probe confirmed recovery")
	}
}

func TestGitHubReadPromotedProbeDeadline(t *testing.T) {
	f := newReadFixture(t, 503, "")
	delayed := newReadFixture(t, 503, "1800")
	f.take(t, readA).Record(f.failure(t, readA))
	f.seconds.Store(60)
	delayed.seconds.Store(60)
	probe := f.take(t, readA)
	b1, b2 := f.take(t, readB), f.take(t, readB)
	b1.Record(f.failure(t, readB))
	b2.Record(f.failure(t, readB))
	before := f.Check(readB)
	if before.Scope != "shared" {
		t.Fatalf("promotion: %+v", before)
	}
	probe.Record(delayed.failure(t, readA))
	if got := f.Check(readB).Until.Sub(f.now()); got != 1800*time.Second {
		t.Fatalf("late Retry-After: %s", got)
	}
	select {
	case <-before.Changed:
	default:
		t.Fatal("deadline extension did not wake readers")
	}
	f.seconds.Store(1860)
	f.take(t, readB).Record(f.failure(t, readB))
	if got := f.Check(readB).Until.Sub(f.now()); got != 2*time.Minute {
		t.Fatalf("stale probe multiplied backoff: %s", got)
	}
}

func TestGitHubReadPathCapacity(t *testing.T) {
	f := newReadFixture(t, 503, "")
	first := f.take(t, readA)
	for i := 1; i < maxReadPaths; i++ {
		k := readA
		k.Repo = fmt.Sprintf("org/r%d", i)
		f.take(t, k)
	}
	wait := f.Check(readB)
	if wait.Allowed || wait.Reason != "permit" {
		t.Fatalf("capacity: %+v", wait)
	}
	first.Record(nil)
	select {
	case <-wait.Changed:
	default:
		t.Fatal("capacity release did not wake readers")
	}
	f.take(t, readB).Record(nil)
}

func TestGitHubReadOperationDeadlines(t *testing.T) {
	f := newReadFixture(t, 503, "")
	delayed := newReadFixture(t, 503, "1800")
	list := readA
	list.Operation = "list_pulls"
	_, _, err := delayed.client.ListOpenPulls(gh.WithReadLimits(t.Context(), 5*time.Second, f.now), "org", "a", gh.PullsCache{})
	f.take(t, list).Record(err)
	f.take(t, readA).Record(f.failure(t, readA))
	f.take(t, readB).Record(f.failure(t, readB))
	if s := f.Check(readB); s.Scope != "shared" || s.Until.Sub(f.now()) != time.Minute {
		t.Fatalf("detail deadline: %+v", s)
	}
	f.seconds.Store(60)
	f.take(t, readB).Record(nil)
	f.take(t, readB).Record(nil)
	if s := f.Check(list); s.Scope != "repo" || s.Until.Sub(f.now()) != 1740*time.Second {
		t.Fatalf("list deadline: %+v", s)
	}
}
