package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type lifecycleMetrics struct {
	mu              sync.Mutex
	readsByOp       map[string]int
	statuses        map[int]int
	writes          int
	inFlight        int
	peakInFlight    int
	lastReadStart   time.Time
	minReadSpacing  time.Duration
	readCount       int
	reviewStarts    int
	reviewRetries   int
	reviewCompleted int
	draftsCreated   int
	publishCalls    int
	activeReviewers int
	peakReviewers   int
	reviewedRepos   map[string]int
	ciHeads         map[string]int
}

func newLifecycleMetrics() *lifecycleMetrics {
	return &lifecycleMetrics{
		readsByOp:     map[string]int{},
		statuses:      map[int]int{},
		reviewedRepos: map[string]int{},
		ciHeads:       map[string]int{},
	}
}

func classifyHTTPReadOp(method, path string) (op string, isWrite bool) {
	if method != http.MethodGet && method != http.MethodHead && !(method == http.MethodPost && path == "/graphql") {
		return "write:" + method + ":" + path, true
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "repos" && parts[3] == "pulls" {
		if len(parts) == 4 {
			return "list_pulls", false
		}
		if len(parts) == 5 && parts[4] != "comments" {
			return "get_pr", false
		}
		return "list_review_comments", false
	}
	if len(parts) >= 6 && parts[0] == "repos" && parts[3] == "commits" && (parts[5] == "check-runs" || parts[5] == "status") {
		return "ci_" + parts[5], false
	}
	switch path {
	case "/user":
		return "current_user", false
	case "/user/repos":
		return "list_repos", false
	case "/user/repository_invitations":
		return "list_invitations", false
	case "/graphql":
		return "graphql", false
	default:
		return "get", false
	}
}

func (m *lifecycleMetrics) wrap(base roundTripFunc) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		op, isWrite := classifyHTTPReadOp(r.Method, r.URL.Path)
		now := time.Now()
		m.mu.Lock()
		if isWrite {
			m.writes++
		} else {
			m.readsByOp[op]++
			m.inFlight++
			if m.inFlight > m.peakInFlight {
				m.peakInFlight = m.inFlight
			}
			if !m.lastReadStart.IsZero() {
				gap := now.Sub(m.lastReadStart)
				if m.readCount == 1 || gap < m.minReadSpacing {
					m.minReadSpacing = gap
				}
			}
			m.lastReadStart = now
			m.readCount++
			if op == "ci_check-runs" || op == "ci_status" {
				parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
				if len(parts) >= 5 {
					m.ciHeads[strings.ToLower(parts[1]+"/"+parts[2]+"@"+parts[4])]++
				}
			}
		}
		m.mu.Unlock()

		resp, err := base(r)

		m.mu.Lock()
		if !isWrite {
			m.inFlight--
		}
		if resp != nil {
			m.statuses[resp.StatusCode]++
		}
		m.mu.Unlock()
		return resp, err
	}
}

func (m *lifecycleMetrics) readCountFor(op string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readsByOp[op]
}

func (m *lifecycleMetrics) totalReads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readCount
}

func (m *lifecycleMetrics) snapshotSummary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ops := make([]string, 0, len(m.readsByOp))
	for op := range m.readsByOp {
		ops = append(ops, op)
	}
	slices.Sort(ops)
	var parts []string
	for _, op := range ops {
		parts = append(parts, fmt.Sprintf("%s=%d", op, m.readsByOp[op]))
	}
	return fmt.Sprintf("reads=%d (%s) peak_in_flight=%d min_spacing=%s writes=%d starts=%d retries=%d completed=%d drafts=%d publishes=%d peak_slots=%d repos_reviewed=%d ci_heads=%d",
		m.readCount, strings.Join(parts, ","), m.peakInFlight, m.minReadSpacing, m.writes,
		m.reviewStarts, m.reviewRetries, m.reviewCompleted, m.draftsCreated, m.publishCalls,
		m.peakReviewers, len(m.reviewedRepos), len(m.ciHeads))
}

func jsonResponse(req *http.Request, status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func ampleQuotaHeader(now time.Time) http.Header {
	h := http.Header{}
	h.Set("X-RateLimit-Resource", "core")
	h.Set("X-RateLimit-Remaining", "4990")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(time.Hour).Unix(), 10))
	return h
}

// timedFakeReviewer simulates a realistic reviewer occupying each model slot
// for reviewDuration (10 minutes in virtual time).
type timedFakeReviewer struct {
	mu        sync.Mutex
	client    *gh.Client
	metrics   *lifecycleMetrics
	duration  time.Duration
	started   []Attempt
	holdPR    map[state.PRKey]chan struct{}
	onStart   func(Attempt)
	draftFunc func(Attempt) ExecResult
}

func newTimedFakeReviewer(client *gh.Client, metrics *lifecycleMetrics, duration time.Duration) *timedFakeReviewer {
	return &timedFakeReviewer{
		client:   client,
		metrics:  metrics,
		duration: duration,
		holdPR:   map[state.PRKey]chan struct{}{},
	}
}

func (r *timedFakeReviewer) PreflightClient() *gh.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.client
}

func (r *timedFakeReviewer) SetClient(c *gh.Client) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.client = c
}

func (r *timedFakeReviewer) Run(ctx context.Context, cfg store.Config, a Attempt, progress func(Progress)) ExecResult {
	r.metrics.mu.Lock()
	r.metrics.reviewStarts++
	if a.Retry > 0 {
		r.metrics.reviewRetries++
	}
	r.metrics.activeReviewers++
	if r.metrics.activeReviewers > r.metrics.peakReviewers {
		r.metrics.peakReviewers = r.metrics.activeReviewers
	}
	r.metrics.mu.Unlock()

	r.mu.Lock()
	r.started = append(r.started, a)
	hold := r.holdPR[a.PR]
	onStart := r.onStart
	dur := r.duration
	fn := r.draftFunc
	r.mu.Unlock()

	if onStart != nil {
		onStart(a)
	}
	progress(Progress{Stage: "review", Head: a.Head})

	defer func() {
		r.metrics.mu.Lock()
		r.metrics.activeReviewers--
		r.metrics.mu.Unlock()
	}()

	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ExecResult{Err: ctx.Err()}
		}
	}
	if dur > 0 {
		timer := time.NewTimer(dur)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ExecResult{Err: ctx.Err()}
		}
	}

	var res ExecResult
	if fn != nil {
		res = fn(a)
	} else {
		res = ExecResult{
			Model: "fake/reviewer",
			Draft: &store.Draft{
				Owner:   a.PR.Owner,
				Repo:    a.PR.Repo,
				Number:  a.PR.Number,
				HeadSHA: a.Head,
				Status:  store.DraftOpen,
			},
		}
	}
	if res.Err == nil {
		r.metrics.mu.Lock()
		r.metrics.reviewCompleted++
		r.metrics.reviewedRepos[a.PR.FullName()]++
		if res.Draft != nil {
			r.metrics.draftsCreated++
		}
		r.metrics.mu.Unlock()
	}
	return res
}

func (r *timedFakeReviewer) startedAttempts() []Attempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.started)
}

type countingPublisher struct {
	metrics *lifecycleMetrics
	mu      sync.Mutex
	posted  []string
}

func (p *countingPublisher) AutoPost(ctx context.Context, draftID string, allow func(gh.PR) bool) state.Publication {
	p.metrics.mu.Lock()
	p.metrics.publishCalls++
	p.metrics.mu.Unlock()
	p.mu.Lock()
	p.posted = append(p.posted, draftID)
	p.mu.Unlock()
	return state.Publication{Status: "posted", ReviewID: 1001}
}

func (p *countingPublisher) Reconcile(ctx context.Context, draftID, intentID string) error {
	return nil
}

type lifecycleEnv struct {
	t         *testing.T
	dir       string
	store     *state.Store
	book      *state.Book
	sched     *gh.ReadScheduler
	client    *gh.Client
	watcher   *watch.Watcher
	reviewer  *timedFakeReviewer
	publisher *countingPublisher
	metrics   *lifecycleMetrics
	engine    *Engine
	cfgMu     sync.Mutex
	cfg       store.Config
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan error
	stopped   bool
}

func newLifecycleEnv(t *testing.T, dir string, cfg store.Config, handler roundTripFunc, seed func(*state.Store, *state.Book)) *lifecycleEnv {
	t.Helper()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(st, book)
	}
	metrics := newLifecycleMetrics()
	sched := gh.NewReadScheduler()
	client := &gh.Client{
		BaseURL:   "https://fixture.invalid",
		User:      "me",
		Token:     "tok-me",
		Scheduler: sched,
		HTTP:      &http.Client{Transport: metrics.wrap(handler)},
	}
	w := watch.New(watch.Options{
		GitHub: client,
		Pulls:  watch.NewMemoryPullsCache(),
		Now:    time.Now,
	})
	reviewer := newTimedFakeReviewer(client, metrics, 10*time.Minute)
	pub := &countingPublisher{metrics: metrics}
	env := &lifecycleEnv{
		t:         t,
		dir:       dir,
		store:     st,
		book:      book,
		sched:     sched,
		client:    client,
		watcher:   w,
		reviewer:  reviewer,
		publisher: pub,
		metrics:   metrics,
		cfg:       cfg,
	}
	e, err := New(Options{
		Store:         st,
		Book:          book,
		Watcher:       w,
		Executor:      reviewer,
		Publisher:     pub,
		ShutdownGrace: time.Second,
		LoadConfig: func() (store.Config, error) {
			env.cfgMu.Lock()
			defer env.cfgMu.Unlock()
			return env.cfg, nil
		},
		Clock: realClock{},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic zero-jitter backoff for exact verification of cooldown windows.
	e.reads = policy.NewGitHubReadGate(time.Now, func(time.Duration) time.Duration { return 0 })
	env.engine = e
	env.ctx, env.cancel = context.WithCancel(context.Background())
	env.done = make(chan error, 1)
	return env
}

func (e *lifecycleEnv) start() {
	e.t.Helper()
	go func() { e.done <- e.engine.Run(e.ctx) }()
	synctest.Wait()
}

func (e *lifecycleEnv) advance(d time.Duration) {
	e.t.Helper()
	time.Sleep(d)
	synctest.Wait()
	e.barrier()
}

func (e *lifecycleEnv) barrier() {
	e.t.Helper()
	done := make(chan struct{})
	select {
	case e.engine.events <- func() { close(done) }:
	case <-e.engine.loopDone:
		return
	}
	select {
	case <-done:
	case <-e.engine.loopDone:
	}
	synctest.Wait()
}

func (e *lifecycleEnv) stop() {
	e.t.Helper()
	if e.stopped {
		return
	}
	e.stopped = true
	e.cancel()
	e.sched.Close()
	<-e.done
	synctest.Wait()
}

func graphqlAccessOK(req *http.Request, viewer string, body []byte) *http.Response {
	var payload struct {
		Variables struct {
			Owner string `json:"owner"`
			Name  string `json:"name"`
		} `json:"variables"`
	}
	_ = json.Unmarshal(body, &payload)
	full := payload.Variables.Owner + "/" + payload.Variables.Name
	resp := fmt.Sprintf(`{"data":{"viewer":{"login":%q},"repository":{"nameWithOwner":%q,"isPrivate":false,"isFork":false,"isArchived":false,"isDisabled":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":1}}}}`, viewer, full)
	return jsonResponse(req, http.StatusOK, ampleQuotaHeader(time.Now()), resp)
}

func marshalPullPage(pulls []gh.Pull, owner, repo string) string {
	type userObj struct {
		Login string `json:"login"`
	}
	type headObj struct {
		SHA string `json:"sha"`
	}
	type repoObj struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	type baseObj struct {
		Ref  string  `json:"ref"`
		SHA  string  `json:"sha"`
		Repo repoObj `json:"repo"`
	}
	type pullJSON struct {
		Number             int       `json:"number"`
		State              string    `json:"state"`
		Title              string    `json:"title"`
		HTMLURL            string    `json:"html_url"`
		Draft              bool      `json:"draft"`
		Locked             bool      `json:"locked"`
		User               userObj   `json:"user"`
		AuthorAssociation  string    `json:"author_association"`
		RequestedReviewers []userObj `json:"requested_reviewers"`
		Head               headObj   `json:"head"`
		Base               baseObj   `json:"base"`
	}
	rows := make([]pullJSON, 0, len(pulls))
	for _, p := range pulls {
		reviewers := make([]userObj, 0, len(p.RequestedReviewers))
		for _, r := range p.RequestedReviewers {
			reviewers = append(reviewers, userObj{Login: r})
		}
		rows = append(rows, pullJSON{
			Number:             p.Number,
			State:              p.State,
			Title:              p.Title,
			HTMLURL:            p.HTMLURL,
			Draft:              p.Draft,
			Locked:             p.Locked,
			User:               userObj{Login: p.Author},
			AuthorAssociation:  p.AuthorAssociation,
			RequestedReviewers: reviewers,
			Head:               headObj{SHA: p.HeadSHA},
			Base:               baseObj{Ref: "main", SHA: "base000", Repo: repoObj{ID: 1000, FullName: owner + "/" + repo}},
		})
	}
	data, _ := json.Marshal(rows)
	return string(data)
}

func marshalPRDetail(p gh.Pull, owner, repo string) string {
	reviewers := make([]map[string]string, 0, len(p.RequestedReviewers))
	for _, r := range p.RequestedReviewers {
		reviewers = append(reviewers, map[string]string{"login": r})
	}
	obj := map[string]any{
		"number":              p.Number,
		"state":               p.State,
		"title":               p.Title,
		"html_url":            p.HTMLURL,
		"draft":               p.Draft,
		"locked":              p.Locked,
		"user":                map[string]string{"login": p.Author},
		"author_association":  p.AuthorAssociation,
		"requested_reviewers": reviewers,
		"head":                map[string]string{"sha": p.HeadSHA},
		"base": map[string]any{
			"ref":  "main",
			"sha":  "base000",
			"repo": map[string]any{"id": 1000, "full_name": owner + "/" + repo},
		},
	}
	data, _ := json.Marshal(obj)
	return string(data)
}

func makeReposConfig(count int, waitForChecks bool, concurrency int) store.Config {
	cfg := store.Config{
		Concurrency: concurrency,
		Watch: store.WatchConfig{
			Who:           "all",
			Debounce:      "1ms",
			Interval:      "10m",
			JobTimeout:    "30m",
			WaitForChecks: &waitForChecks,
		},
	}
	cfg.Watch.Limits.PerHour = 60
	cfg.Watch.Limits.PerDay = 300
	for i := range count {
		cfg.Repos = append(cfg.Repos, store.RepoConfig{
			Name:  fmt.Sprintf("o/r%02d", i),
			Watch: true,
		})
	}
	return cfg
}

func TestPRDiscoveryProbeAndRetryLifecycle(t *testing.T) {
	t.Run("HighLoad", testLifecycleHighLoad)
	t.Run("Outage", testLifecycleOutage)
	t.Run("SlowPageAndRecovery", testLifecycleSlowPageAndRecovery)
	t.Run("BatchRecovery", testLifecycleBatchRecovery)
}

// Acceptance suite 1: High load.
// 20 repos, 321 open PRs (302 in o/r00 across 4 pages + 19 across o/r01..o/r19),
// 248 eligible candidates (73 filtered out as draft/non-member),
// peak in-flight background read = 1, 1s scheduler spacing, 3 parallel model
// slots (10m virtual slot each), no repo starvation, bounded CI prefetch.
func testLifecycleHighLoad(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		repoPulls := map[string][]gh.Pull{}
		prLookup := map[state.PRKey]gh.Pull{}
		const largeCount = 302
		const largeCandidates = 229 // + 19 small repos = 248 candidates total; 73 filtered out.
		for n := 1; n <= largeCount; n++ {
			p := openPull(n, "dev", fmt.Sprintf("r00-sha-%03d", n))
			if n > largeCandidates {
				p.Draft = true
			}
			repoPulls["o/r00"] = append(repoPulls["o/r00"], p)
			prLookup[state.NewPRKey("o", "r00", n)] = p
		}
		for i := 1; i < 20; i++ {
			repo := fmt.Sprintf("o/r%02d", i)
			name := fmt.Sprintf("r%02d", i)
			p := openPull(1, "dev", fmt.Sprintf("%s-sha-001", name))
			repoPulls[repo] = []gh.Pull{p}
			prLookup[state.NewPRKey("o", name, 1)] = p
		}

		handler := func(r *http.Request) (*http.Response, error) {
			hdr := ampleQuotaHeader(time.Now())
			switch {
			case r.URL.Path == "/user":
				return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
			case r.URL.Path == "/user/repository_invitations":
				return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
			case r.URL.Path == "/graphql":
				body, _ := io.ReadAll(r.Body)
				return graphqlAccessOK(r, "me", body), nil
			case strings.HasSuffix(r.URL.Path, "/pulls"):
				parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
				owner, repo := parts[1], parts[2]
				all := repoPulls[strings.ToLower(owner+"/"+repo)]
				page := 1
				if raw := r.URL.Query().Get("page"); raw != "" {
					page, _ = strconv.Atoi(raw)
				}
				const pageSize = 100
				start := (page - 1) * pageSize
				if start >= len(all) {
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				}
				end := min(len(all), start+pageSize)
				if end < len(all) {
					hdr.Set("Link", fmt.Sprintf(`</repos/%s/%s/pulls?state=open&per_page=100&page=%d>; rel="next"`, owner, repo, page+1))
				}
				return jsonResponse(r, http.StatusOK, hdr, marshalPullPage(all[start:end], owner, repo)), nil
			case strings.Contains(r.URL.Path, "/pulls/"):
				parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
				num, _ := strconv.Atoi(parts[4])
				key := state.NewPRKey(parts[1], parts[2], num)
				p, ok := prLookup[key]
				if !ok {
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"Not Found"}`), nil
				}
				return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p, parts[1], parts[2])), nil
			case strings.HasSuffix(r.URL.Path, "/check-runs"):
				return jsonResponse(r, http.StatusOK, hdr, `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"success"}]}`), nil
			case strings.HasSuffix(r.URL.Path, "/status"):
				return jsonResponse(r, http.StatusOK, hdr, `{"state":"success","total_count":1,"statuses":[{"state":"success"}]}`), nil
			default:
				return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"unexpected"}`), nil
			}
		}

		cfg := makeReposConfig(20, true, 3)
		env := newLifecycleEnv(t, dir, cfg, handler, nil)
		env.start()
		defer env.stop()

		// Advance past initial discovery (20 repos + 20 access + 4 pages on r00 + CI prefetch + preflight ~ 60s)
		// and run 3 waves of 10-minute parallel reviews (~35m total virtual time).
		env.advance(90 * time.Second)

		snap := env.engine.Snapshot()
		eligible := 0
		openCount := 0
		for _, v := range snap.PRs {
			if v.State == "open" {
				openCount++
			}
			if v.Eligible {
				eligible++
			}
		}
		if openCount != 321 || eligible != 248 {
			t.Fatalf("discovered open=%d eligible=%d, want 321/248", openCount, eligible)
		}
		if snap.Running != 3 {
			t.Fatalf("wave 1 running slots = %d, want 3 (metrics: %s)", snap.Running, env.metrics.snapshotSummary())
		}
		// Bounded CI prefetch: with 248 eligible PRs and 3 slots, CI reads must stay bounded
		// near executable capacity (3 active + 1 reserve + 1 retry lane), nowhere near 248.
		env.metrics.mu.Lock()
		wave1CIHeads := len(env.metrics.ciHeads)
		env.metrics.mu.Unlock()
		if wave1CIHeads == 0 || wave1CIHeads > 12 {
			t.Fatalf("wave 1 CI heads fetched = %d (out of 248 candidates), want bounded (1..12)", wave1CIHeads)
		}

		// Run 3 full 10-minute review waves (32 minutes virtual time).
		for range 3 {
			env.advance(10*time.Minute + 30*time.Second)
		}

		env.metrics.mu.Lock()
		peakInFlight := env.metrics.peakInFlight
		minSpacing := env.metrics.minReadSpacing
		peakSlots := env.metrics.peakReviewers
		completed := env.metrics.reviewCompleted
		drafts := env.metrics.draftsCreated
		reposReviewed := len(env.metrics.reviewedRepos)
		r00Reviewed := env.metrics.reviewedRepos["o/r00"]
		totalCIHeads := len(env.metrics.ciHeads)
		writes := env.metrics.writes
		env.metrics.mu.Unlock()

		if peakInFlight != 1 {
			t.Fatalf("peak in-flight background reads = %d, want 1", peakInFlight)
		}
		if minSpacing < time.Second {
			t.Fatalf("min read spacing = %v, want >= 1s", minSpacing)
		}
		if peakSlots != 3 {
			t.Fatalf("peak parallel model slots = %d, want 3", peakSlots)
		}
		if completed < 9 || drafts < 9 {
			t.Fatalf("completed=%d drafts=%d across 3 waves, want >= 9", completed, drafts)
		}
		// Anti-starvation: small healthy repos must get reviewed alongside o/r00.
		if reposReviewed < 8 || r00Reviewed >= completed {
			t.Fatalf("repo starvation detected: completed=%d distinct_repos=%d o/r00=%d", completed, reposReviewed, r00Reviewed)
		}
		// Bounded CI prefetch across all waves: far fewer than 248 candidates.
		if totalCIHeads > 30 {
			t.Fatalf("CI prefetch not bounded: fetched %d heads for %d completed reviews out of 248 candidates", totalCIHeads, completed)
		}
		if writes != 0 {
			t.Fatalf("unexpected remote writes = %d", writes)
		}
		// Unstarted waiting candidates must never write failure history.
		for _, a := range env.engine.Attempts("", 500) {
			if a.Outcome == state.OutcomeFailed || a.Outcome == state.OutcomeTimedOut {
				t.Fatalf("unexpected failure attempt in healthy high-load run: %+v", a)
			}
		}
		t.Logf("HighLoad (20 repos, 321 open, 248 candidates): wave1_ci_heads=%d %s", wave1CIHeads, env.metrics.snapshotSummary())
	})
}

// Acceptance suite 2: Outage.
// (A) 18 repos returning 503 on list_pulls for 10 minutes with ample primary quota ->
//
//	shared cooldown + controlled single probe, zero failure history growth, no false primary rate limit, auto recovery.
//
// (B) Details-only 503 on get_pr with 248 backlog + healthy repo, plus cross-repo detail 503 promotion & recovery.
func testLifecycleOutage(t *testing.T) {
	t.Run("List503SharedCooldown10Min", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var listOutage atomic.Bool
			listOutage.Store(true)

			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					if listOutage.Load() {
						return jsonResponse(r, http.StatusServiceUnavailable, hdr, `{"message":"Service Unavailable"}`), nil
					}
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					p := openPull(1, "dev", parts[2]+"-head")
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{p}, parts[1], parts[2])), nil
				case strings.Contains(r.URL.Path, "/pulls/"):
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					num, _ := strconv.Atoi(parts[4])
					p := openPull(num, "dev", parts[2]+"-head")
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p, parts[1], parts[2])), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(18, false, 3)
			cfg.Watch.Interval = "2m"
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// Wait for initial poll (18 access probes + 3 failing list_pulls -> shared cooldown, 15 held).
			env.advance(30 * time.Second)
			initialLists := env.metrics.readCountFor("list_pulls")
			if initialLists != 3 {
				t.Fatalf("initial list_pulls during 18-repo 503 = %d, want 3 (before shared cooldown)", initialLists)
			}
			// Verify shared cooldown on list_pulls and NO false primary rate limit.
			st := env.engine.readStatus("o/r17", "list_pulls")
			if st.Allowed || st.Scope != "shared" || st.Reason != string(gh.ReadServer) {
				t.Fatalf("expected shared server cooldown on list_pulls, got %+v", st)
			}
			if rem, _, ok := env.client.RateLimit(); !ok || rem < 4900 {
				t.Fatalf("expected ample primary quota remaining, got rem=%d ok=%v", rem, ok)
			}

			// Stay in 503 outage for 10 full minutes; backoff progression is 1m -> 2m -> 4m -> 8m
			// so across 10 minutes we should see only 3 controlled probes (total list_pulls = 6).
			env.advance(10 * time.Minute)
			outageLists := env.metrics.readCountFor("list_pulls")
			if outageLists < 5 || outageLists > 8 {
				t.Fatalf("list_pulls over 10m outage across 18 repos = %d, want controlled single probes (~6)", outageLists)
			}
			if got := len(env.engine.Attempts("", 100)); got != 0 {
				t.Fatalf("attempt failure history grew during list outage: got %d, want 0", got)
			}
			disc := env.watcher.DiscoverySnapshot()
			for repo, scan := range disc.Scans {
				if scan.State == "rate_limited" {
					t.Fatalf("false primary rate limit reported on %s: %+v", repo, scan)
				}
			}

			t.Logf("Outage/List503 (18 repos, 10m): list_pulls=%d attempts=%d %s", outageLists, len(env.engine.Attempts("", 100)), env.metrics.snapshotSummary())

			// Recover GitHub and advance past the remaining 8m backoff window -> auto-resumes all 18 repos.
			listOutage.Store(false)
			env.advance(10 * time.Minute)
			after := env.watcher.DiscoverySnapshot()
			if len(after.AutoHolds) != 0 {
				t.Fatalf("expected all 18 repo auto-holds cleared after recovery, got %+v", after.AutoHolds)
			}
			for i := range 18 {
				repo := fmt.Sprintf("o/r%02d", i)
				if after.Scans[repo].State != "success" {
					t.Fatalf("repo %s not recovered: %+v", repo, after.Scans[repo])
				}
			}
			if env.metrics.readCountFor("get_pr") == 0 {
				t.Fatalf("expected reviews to start after list outage recovery")
			}
			t.Logf("Outage/List503 recovered: %s", env.metrics.snapshotSummary())
		})
	})

	t.Run("DetailsOnly503", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var badDetailDown atomic.Bool
			badDetailDown.Store(true)

			badPulls := make([]gh.Pull, 0, 248)
			for n := 1; n <= 248; n++ {
				badPulls = append(badPulls, openPull(n, "dev", fmt.Sprintf("bad-sha-%03d", n)))
			}
			healthyPull := openPull(1, "dev", "healthy-sha-1")

			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/bad/pulls":
					page := 1
					if raw := r.URL.Query().Get("page"); raw != "" {
						page, _ = strconv.Atoi(raw)
					}
					start := (page - 1) * 100
					end := min(len(badPulls), start+100)
					if end < len(badPulls) {
						hdr.Set("Link", fmt.Sprintf(`</repos/o/bad/pulls?state=open&per_page=100&page=%d>; rel="next"`, page+1))
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage(badPulls[start:end], "o", "bad")), nil
				case r.URL.Path == "/repos/o/healthy/pulls":
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{healthyPull}, "o", "healthy")), nil
				case strings.HasPrefix(r.URL.Path, "/repos/o/bad/pulls/"):
					if badDetailDown.Load() {
						return jsonResponse(r, http.StatusServiceUnavailable, hdr, `{"message":"detail 503"}`), nil
					}
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					num, _ := strconv.Atoi(parts[4])
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(badPulls[num-1], "o", "bad")), nil
				case r.URL.Path == "/repos/o/healthy/pulls/1":
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(healthyPull, "o", "healthy")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			noChecks := false
			cfg := store.Config{
				Concurrency: 3,
				Watch: store.WatchConfig{
					Who:           "all",
					Debounce:      "1ms",
					Interval:      "10m",
					JobTimeout:    "30m",
					WaitForChecks: &noChecks,
				},
				Repos: []store.RepoConfig{
					{Name: "o/bad", Watch: true},
					{Name: "o/healthy", Watch: true},
				},
			}
			cfg.Watch.Limits.PerHour = 20
			cfg.Watch.Limits.PerDay = 100

			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// Run for 10.5 minutes: o/healthy finishes its 10m review, while o/bad (248 PRs)
			// stays in repo-level get_pr cooldown (1m -> 2m -> 4m -> 8m).
			env.advance(10*time.Minute + 30*time.Second)

			// Verify healthy repo completed its draft while o/bad remained bounded.
			if !env.book.HasOpenDraft(state.NewPRKey("o", "healthy", 1)) {
				t.Fatalf("healthy repo should complete review despite o/bad details-only 503")
			}
			st := env.engine.readStatus("o/bad", "get_pr")
			if st.Allowed || st.Reason != string(gh.ReadServer) {
				t.Fatalf("expected get_pr server cooldown on o/bad, got %+v", st)
			}
			// Must NOT report primary rate limit.
			for _, v := range env.engine.Snapshot().PRs {
				if v.Reason == "github_read_rate_limit" {
					t.Fatalf("false primary rate limit on %s: %+v", v.Key, v)
				}
			}
			// Failure history must NOT scale with the 248-PR backlog.
			attempts := env.engine.Attempts("", 500)
			badFailures := 0
			for _, a := range attempts {
				if strings.HasPrefix(a.PR, "o/bad#") && a.Outcome == state.OutcomeFailed {
					badFailures++
				}
			}
			if badFailures > 4 {
				t.Fatalf("o/bad failure history grew with 248 backlog: got %d failures, want <= 4", badFailures)
			}
			getPRCount := env.metrics.readCountFor("get_pr")
			if getPRCount > 6 {
				t.Fatalf("details-only 503 get_pr requests = %d over 10m (248 backlog), want <= 6", getPRCount)
			}
			t.Logf("Outage/DetailsOnly503 (248 backlog + 1 healthy, 10m): bad_failures=%d get_pr=%d %s", badFailures, getPRCount, env.metrics.snapshotSummary())

			// Bring o/bad details back online and verify automatic recovery starts reviews.
			badDetailDown.Store(false)
			env.advance(20 * time.Minute)
			env.metrics.mu.Lock()
			badReviewed := env.metrics.reviewedRepos["o/bad"]
			env.metrics.mu.Unlock()
			if badReviewed < 1 {
				t.Fatalf("o/bad did not resume reviews after details recovery (metrics: %s)", env.metrics.snapshotSummary())
			}
			t.Logf("Outage/DetailsOnly503 recovered: bad_reviewed=%d %s", badReviewed, env.metrics.snapshotSummary())
		})
	})

	t.Run("DetailsOnly503CrossRepoShared", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var detailDown atomic.Bool
			detailDown.Store(true)
			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					p := openPull(1, "dev", parts[2]+"-sha")
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{p}, parts[1], parts[2])), nil
				case strings.Contains(r.URL.Path, "/pulls/"):
					if detailDown.Load() {
						return jsonResponse(r, http.StatusServiceUnavailable, hdr, `{"message":"detail 503"}`), nil
					}
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					num, _ := strconv.Atoi(parts[4])
					p := openPull(num, "dev", parts[2]+"-sha")
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p, parts[1], parts[2])), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}
			cfg := makeReposConfig(6, false, 3)
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// 3 cross-repo get_pr 503s promote to shared cooldown; other 3 repos are held without HTTP calls.
			env.advance(30 * time.Second)
			st := env.engine.readStatus("o/r05", "get_pr")
			if st.Allowed || st.Scope != "shared" || st.Reason != string(gh.ReadServer) {
				t.Fatalf("expected shared get_pr server cooldown, got %+v", st)
			}
			if got := env.metrics.readCountFor("get_pr"); got != 3 {
				t.Fatalf("initial cross-repo get_pr count = %d, want 3", got)
			}
			// Recover and verify all 6 repos resume and complete drafts.
			detailDown.Store(false)
			env.advance(25 * time.Minute)
			env.metrics.mu.Lock()
			completed := env.metrics.reviewCompleted
			env.metrics.mu.Unlock()
			if completed < 6 {
				t.Fatalf("expected all 6 repos to recover and finish reviews, completed=%d (%s)", completed, env.metrics.snapshotSummary())
			}
			t.Logf("Outage/DetailsOnly503CrossRepoShared: %s", env.metrics.snapshotSummary())
		})
	})
}

// Acceptance suite 3: Slow page & recovery.
// Covers 21.8s first page, mid-page failure, unknown PR probe & backoff,
// single-repo forbidden, secondary rate limit, auto-resume & fair dispatch,
// and restart / cancel / stale-head / account-switch safety.
func testLifecycleSlowPageAndRecovery(t *testing.T) {
	t.Run("SlowFirstPage21_8s", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			const slowDelay = 21800 * time.Millisecond
			var slowOnce atomic.Bool
			slowOnce.Store(true)
			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/r00/pulls":
					page := 1
					if raw := r.URL.Query().Get("page"); raw != "" {
						page, _ = strconv.Atoi(raw)
					}
					if page == 1 && slowOnce.Swap(false) {
						select {
						case <-time.After(slowDelay):
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
					if page < 4 {
						hdr.Set("Link", fmt.Sprintf(`</repos/o/r00/pulls?state=open&per_page=100&page=%d>; rel="next"`, page+1))
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{openPull(page, "dev", fmt.Sprintf("slow-h-%d", page))}, "o", "r00")), nil
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case strings.Contains(r.URL.Path, "/pulls/"):
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					num, _ := strconv.Atoi(parts[4])
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(openPull(num, "dev", fmt.Sprintf("slow-h-%d", num)), parts[1], parts[2])), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(20, false, 3)
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// 20 access + 21.8s first page + 22 remaining pages with 1s spacing -> ~70s.
			env.advance(80 * time.Second)
			disc := env.watcher.DiscoverySnapshot()
			scan := disc.Scans["o/r00"]
			if scan.State != "success" || scan.Metrics.Pages != 4 || scan.Metrics.HTTP != slowDelay || scan.LastOpenCount != 4 || disc.LastFullCoverageAt.IsZero() {
				t.Fatalf("21.8s slow page scan = %+v coverage=%v", scan, disc.LastFullCoverageAt)
			}
			if disc.Scans["o/r19"].State != "success" {
				t.Fatalf("tail repo o/r19 did not complete after 21.8s slow page: %+v", disc.Scans["o/r19"])
			}
			t.Logf("SlowFirstPage21_8s: metrics=%+v %s", scan.Metrics, env.metrics.snapshotSummary())
		})
	})

	t.Run("MidPageFailureAndFairResume", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var midFail atomic.Bool
			p0 := openPull(1, "dev", "r00-sha1")
			p1 := openPull(2, "dev", "r01-sha1")
			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/r00/pulls":
					if midFail.Load() {
						if r.URL.Query().Get("page") == "2" {
							return jsonResponse(r, http.StatusServiceUnavailable, hdr, `{"message":"page 2 503"}`), nil
						}
						hdr.Set("Link", `</repos/o/r00/pulls?state=open&per_page=100&page=2>; rel="next"`)
						return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{p0}, "o", "r00")), nil
				case r.URL.Path == "/repos/o/r01/pulls":
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{p1}, "o", "r01")), nil
				case r.URL.Path == "/repos/o/r00/pulls/1":
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p0, "o", "r00")), nil
				case r.URL.Path == "/repos/o/r01/pulls/2":
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p1, "o", "r01")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(2, false, 2)
			cfg.Watch.Interval = "2m"
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// Poll 1: both repos succeed, both PRs open & start reviewing.
			env.advance(15 * time.Second)
			if v, ok := findPRView(env.engine.Snapshot(), state.NewPRKey("o", "r00", 1)); !ok || v.State != "open" {
				t.Fatalf("expected o/r00#1 open after poll 1, got %+v", v)
			}

			// Poll 2: o/r00 fails on page 2 -> must NOT infer o/r00#1 closed, only hold o/r00 while o/r01 succeeds.
			midFail.Store(true)
			env.advance(2*time.Minute + 15*time.Second)
			disc := env.watcher.DiscoverySnapshot()
			if disc.Scans["o/r00"].ErrorCode != "partial_http_503" || disc.AutoHolds["o/r00"] == "" {
				t.Fatalf("expected partial_http_503 hold on o/r00, got scan=%+v holds=%+v", disc.Scans["o/r00"], disc.AutoHolds)
			}
			if disc.Scans["o/r01"].State != "success" {
				t.Fatalf("healthy o/r01 should still succeed: %+v", disc.Scans["o/r01"])
			}
			if v, ok := findPRView(env.engine.Snapshot(), state.NewPRKey("o", "r00", 1)); !ok || v.State != "open" {
				t.Fatalf("mid-page failure must never infer closure: %+v", v)
			}

			// Recover page 2 and advance past cooldown + next poll -> auto-resumes and clears hold.
			midFail.Store(false)
			env.advance(3 * time.Minute)
			after := env.watcher.DiscoverySnapshot()
			if after.Scans["o/r00"].State != "success" || len(after.AutoHolds) != 0 {
				t.Fatalf("o/r00 did not auto-resume after mid-page recovery: scan=%+v holds=%+v", after.Scans["o/r00"], after.AutoHolds)
			}
			t.Logf("MidPageFailureAndFairResume: %s", env.metrics.snapshotSummary())
		})
	})

	t.Run("UnknownPRProbeAndBackoff", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var vanished atomic.Bool
			var probeCalls atomic.Int32
			pr1 := openPull(1, "dev", "sha-v1")
			pr1.Draft = true // Not reviewed automatically; we track closure via existing draft.

			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/r00/pulls":
					if vanished.Load() {
						return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{pr1}, "o", "r00")), nil
				case r.URL.Path == "/repos/o/r00/pulls/1":
					n := probeCalls.Add(1)
					if n <= 2 {
						return jsonResponse(r, http.StatusBadGateway, hdr, `{"message":"bad gateway"}`), nil
					}
					closed := pr1
					closed.State = "closed"
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(closed, "o", "r00")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(1, false, 2)
			cfg.Watch.Interval = "2m"
			var draftID string
			env := newLifecycleEnv(t, dir, cfg, handler, func(_ *state.Store, book *state.Book) {
				d := store.Draft{Owner: "o", Repo: "r00", Number: 1, HeadSHA: "sha-v1", Status: store.DraftOpen}
				if err := book.SaveDraft(&d); err != nil {
					t.Fatal(err)
				}
				draftID = d.ID
			})
			env.start()
			defer env.stop()

			// Poll 1: PR #1 observed open.
			env.advance(15 * time.Second)
			vanished.Store(true)

			// Poll 2 (at +2m): PR #1 absent from list -> triggers 1 probe (502) -> verification_pending + backoff (1m).
			env.advance(2*time.Minute + 10*time.Second)
			key := state.NewPRKey("o", "r00", 1)
			v, ok := findPRView(env.engine.Snapshot(), key)
			if !ok || !v.VerificationPending || v.State != "open" {
				t.Fatalf("expected verification_pending after failed probe 1, got %+v", v)
			}
			if probeCalls.Load() != 1 {
				t.Fatalf("probeCalls after first missing poll = %d, want 1", probeCalls.Load())
			}
			if len(env.engine.Attempts("", 50)) != 0 {
				t.Fatalf("probing must never create review attempt records")
			}

			// Poll 3 (+2m): probe 2 fails (502) -> backoff increases to 2m.
			env.advance(2*time.Minute + 10*time.Second)
			if probeCalls.Load() != 2 {
				t.Fatalf("probeCalls after second probe = %d, want 2", probeCalls.Load())
			}
			v, _ = findPRView(env.engine.Snapshot(), key)
			if !v.VerificationPending || v.State != "open" {
				t.Fatalf("PR must remain open/verification_pending while probe fails: %+v", v)
			}

			// Advance past 2m backoff + next poll -> probe 3 returns closed -> closes PR & marks draft stale.
			env.advance(3 * time.Minute)
			v, ok = findPRView(env.engine.Snapshot(), key)
			if !ok || v.State != "closed" || v.VerificationPending {
				t.Fatalf("expected confirmed closed PR after probe 3, got %+v", v)
			}
			saved, err := env.book.LoadDraft(draftID)
			if err != nil || saved.Status != store.DraftStale {
				t.Fatalf("expected open draft marked stale on confirmed closure, got %+v err=%v", saved, err)
			}
			if len(env.engine.Attempts("", 50)) != 0 {
				t.Fatalf("closure verification must create zero review attempt records")
			}
			t.Logf("UnknownPRProbeAndBackoff: probes=%d %s", probeCalls.Load(), env.metrics.snapshotSummary())
		})
	})

	t.Run("SingleRepoForbidden", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			healthyPull := openPull(1, "dev", "ok-sha-1")
			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					var payload struct {
						Variables struct{ Owner, Name string }
					}
					_ = json.Unmarshal(body, &payload)
					if payload.Variables.Name == "forbidden" {
						return jsonResponse(r, http.StatusOK, hdr, `{"data":{"viewer":{"login":"me"},"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`), nil
					}
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/denied/pulls":
					return jsonResponse(r, http.StatusForbidden, hdr, `{"message":"Resource not accessible by integration"}`), nil
				case r.URL.Path == "/repos/o/healthy/pulls":
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{healthyPull}, "o", "healthy")), nil
				case r.URL.Path == "/repos/o/healthy/pulls/1":
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(healthyPull, "o", "healthy")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			noChecks := false
			cfg := store.Config{
				Concurrency: 2,
				Watch: store.WatchConfig{
					Who:           "all",
					Debounce:      "1ms",
					Interval:      "10m",
					JobTimeout:    "30m",
					WaitForChecks: &noChecks,
				},
				Repos: []store.RepoConfig{
					{Name: "o/forbidden", Watch: true},
					{Name: "o/denied", Watch: true},
					{Name: "o/healthy", Watch: true},
				},
			}
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			env.advance(11 * time.Minute)
			if !env.watcher.AccessBlocked("o/forbidden") {
				t.Fatalf("expected o/forbidden to be access blocked")
			}
			if scan := env.watcher.DiscoverySnapshot().Scans["o/denied"]; scan.State != "failed" || scan.ErrorCode != "http_403" {
				t.Fatalf("expected o/denied failed with http_403, got %+v", scan)
			}
			if st := env.engine.readStatus("o/healthy", "list_pulls"); !st.Allowed {
				t.Fatalf("single-repo 403 must not trigger shared cooldown: %+v", st)
			}
			if !env.book.HasOpenDraft(state.NewPRKey("o", "healthy", 1)) {
				t.Fatalf("o/healthy must complete review despite o/forbidden and o/denied 403")
			}
			t.Logf("SingleRepoForbidden: %s", env.metrics.snapshotSummary())
		})
	})

	t.Run("SecondaryRateLimit", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var secondaryOnce atomic.Bool
			secondaryOnce.Store(true)
			pr1 := openPull(1, "dev", "sec-sha-1")
			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, "me", body), nil
				case r.URL.Path == "/repos/o/r00/pulls":
					if secondaryOnce.Swap(false) {
						hdr.Set("Retry-After", "120")
						return jsonResponse(r, http.StatusForbidden, hdr, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`), nil
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage([]gh.Pull{pr1}, "o", "r00")), nil
				case r.URL.Path == "/repos/o/r00/pulls/1":
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(pr1, "o", "r00")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(1, false, 2)
			cfg.Watch.Interval = "5m"
			env := newLifecycleEnv(t, dir, cfg, handler, nil)
			env.start()
			defer env.stop()

			// Poll 1 hits 403 secondary rate limit with Retry-After: 120 despite 4990 primary remaining.
			env.advance(10 * time.Second)
			st := env.engine.readStatus("o/r00", "list_pulls")
			if st.Allowed || st.Reason != string(gh.ReadRateLimit) {
				t.Fatalf("expected secondary rate_limit block, got %+v", st)
			}
			listsDuringWait := env.metrics.readCountFor("list_pulls")
			// Advance 100s (still within 120s Retry-After): no retry should fire early.
			env.advance(100 * time.Second)
			if got := env.metrics.readCountFor("list_pulls"); got != listsDuringWait {
				t.Fatalf("secondary rate limit probed early: got %d, want %d", got, listsDuringWait)
			}
			// Advance past 120s Retry-After + 10m review slot -> auto-resumes and completes review.
			env.advance(12 * time.Minute)
			if !env.book.HasOpenDraft(state.NewPRKey("o", "r00", 1)) {
				t.Fatalf("expected auto-resume and draft after secondary rate limit expired (metrics: %s)", env.metrics.snapshotSummary())
			}
			t.Logf("SecondaryRateLimit: %s", env.metrics.snapshotSummary())
		})
	})

	t.Run("RestartCancelStaleHeadAndAccountSwitch", func(t *testing.T) {
		store.IsolateUserDirsForTest(t)
		dir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			var mu sync.Mutex
			head11 := "sha-old"
			var detailGate chan struct{}
			var detailEntered chan struct{}
			var gatedPR int
			activeUser := "alice"

			handler := func(r *http.Request) (*http.Response, error) {
				hdr := ampleQuotaHeader(time.Now())
				mu.Lock()
				user := activeUser
				h11 := head11
				gate := detailGate
				entered := detailEntered
				target := gatedPR
				mu.Unlock()
				switch {
				case r.URL.Path == "/user":
					return jsonResponse(r, http.StatusOK, hdr, fmt.Sprintf(`{"login":%q}`, user)), nil
				case r.URL.Path == "/user/repository_invitations":
					return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
				case r.URL.Path == "/graphql":
					body, _ := io.ReadAll(r.Body)
					return graphqlAccessOK(r, user, body), nil
				case r.URL.Path == "/repos/o/r00/pulls":
					pulls := []gh.Pull{
						openPull(10, "dev", "sha-cancel"),
						openPull(11, "dev", h11),
						openPull(12, "dev", "sha-restart"),
					}
					return jsonResponse(r, http.StatusOK, hdr, marshalPullPage(pulls, "o", "r00")), nil
				case strings.HasPrefix(r.URL.Path, "/repos/o/r00/pulls/"):
					parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
					num, _ := strconv.Atoi(parts[4])
					if num == 13 && r.Header.Get("Authorization") != "Bearer tok-alice" {
						return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"Not Found"}`), nil
					}
					sha := "sha-restart"
					title := "pull"
					if num == 10 {
						sha = "sha-cancel"
					} else if num == 11 {
						sha = h11
					} else if num == 13 {
						sha = "sha-alice-detail"
						title = "stale-from-alice"
					}
					if num == target && gate != nil {
						if entered != nil {
							select {
							case entered <- struct{}{}:
							default:
							}
						}
						select {
						case <-gate:
						case <-r.Context().Done():
							return nil, r.Context().Err()
						}
					}
					p := openPull(num, "dev", sha)
					p.Title = title
					return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p, "o", "r00")), nil
				default:
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
			}

			cfg := makeReposConfig(1, false, 3)
			cfg.Watch.Interval = "2m"
			cfg.GitHub.User = "alice"

			// Part 1: Start engine, let PR #12 begin running, then stop mid-run (simulate restart).
			env1 := newLifecycleEnv(t, dir, cfg, handler, nil)
			env1.client.User = "alice"
			env1.client.Token = "tok-alice"
			env1.start()
			env1.advance(20 * time.Second)
			if env1.engine.Snapshot().Running == 0 {
				t.Fatalf("expected running attempts before simulated restart")
			}
			// Cancel PR #10 before restart to verify cancellation persists across restart.
			key10 := state.NewPRKey("o", "r00", 10)
			if err := env1.engine.Cancel(env1.ctx, key10); err != nil {
				t.Fatal(err)
			}
			env1.stop()

			// Part 2: Reopen engine on same state directory -> interrupted runs recorded, canceled PR #10 stays canceled.
			env2 := newLifecycleEnv(t, dir, cfg, handler, nil)
			env2.client.User = "alice"
			env2.client.Token = "tok-alice"
			env2.start()
			defer env2.stop()

			// Verify prior in-flight runs were recovered as interrupted.
			interrupted := 0
			for _, a := range env2.engine.Attempts("", 50) {
				if a.Outcome == state.OutcomeInterrupted {
					interrupted++
				}
			}
			if interrupted == 0 {
				t.Fatalf("expected interrupted attempts recorded on restart recovery")
			}

			// Gate PR #11's detail read so we can inject a newer head while sha-old's detail read is in flight.
			key11 := state.NewPRKey("o", "r00", 11)
			mu.Lock()
			detailGate = make(chan struct{})
			detailEntered = make(chan struct{}, 1)
			gatedPR = 11
			entered11 := detailEntered
			mu.Unlock()

			// Wait until PR #11's preflight detail read for sha-old is actively in flight inside the transport.
			env2.advance(30 * time.Second)
			select {
			case <-entered11:
			default:
				t.Fatalf("expected PR #11 detail read for sha-old to be in flight before head update")
			}

			// Update remote head to sha-new and observe it on the actor before releasing sha-old's in-flight detail read.
			mu.Lock()
			head11 = "sha-new"
			gate1 := detailGate
			detailGate = nil
			gatedPR = 0
			mu.Unlock()
			if err := env2.engine.call(env2.ctx, func() error {
				env2.engine.observeOpenPull(key11, openPull(11, "dev", "sha-new"), time.Now())
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			close(gate1)

			env2.advance(12 * time.Minute)

			// Verify PR #10 was NEVER restarted after cancel (same head sha-cancel).
			if v, ok := findPRView(env2.engine.Snapshot(), key10); !ok || v.Reason != policy.ReasonCanceled {
				t.Fatalf("canceled PR #10 replayed after restart: %+v", v)
			}
			for _, a := range env2.reviewer.startedAttempts() {
				if a.PR == key10 {
					t.Fatalf("canceled PR #10 started after restart: %+v", a)
				}
				if a.PR == key11 && a.Head == "sha-old" {
					t.Fatalf("stale head sha-old started on PR #11 after head changed to sha-new: %+v", a)
				}
			}
			// Verify PR #11 completed and saved an open draft specifically for sha-new (never sha-old),
			// and PR #12 recovered and completed after restart.
			if !env2.book.HasOpenDraft(state.NewPRKey("o", "r00", 12)) {
				t.Fatalf("PR #12 did not recover and finish after restart")
			}
			pr11Attempts := env2.engine.PRAttempts(key11, "", 20)
			var pr11NewDraftID string
			for _, a := range pr11Attempts {
				if a.Head == "sha-old" && a.Outcome == state.OutcomeSucceeded {
					t.Fatalf("PR #11 completed an attempt for stale head sha-old: %+v", a)
				}
				if a.Head == "sha-new" && a.Outcome == state.OutcomeSucceeded {
					pr11NewDraftID = a.DraftID
				}
			}
			if pr11NewDraftID == "" {
				t.Fatalf("PR #11 did not complete a succeeded attempt for sha-new: %+v", pr11Attempts)
			}
			pr11Draft, err := env2.book.LoadDraft(pr11NewDraftID)
			if err != nil || pr11Draft.Status != store.DraftOpen || pr11Draft.HeadSHA != "sha-new" {
				t.Fatalf("PR #11 open draft = %+v (err=%v), want open draft for sha-new", pr11Draft, err)
			}

			// Part 3: Account switch safety. Keep Watch.Who="all" so eligibility alone cannot hide a bug.
			// Gate a detail read on a newly observed PR #13 under alice, retire alice's client and switch
			// watcher/client to bob while alice's detail read is in flight, then release alice's response ->
			// alice's stale response must not update observations, must not start a review, and must not create a draft.
			key13 := state.NewPRKey("o", "r00", 13)
			mu.Lock()
			detailGate = make(chan struct{})
			detailEntered = make(chan struct{}, 1)
			gatedPR = 13
			entered13 := detailEntered
			mu.Unlock()
			if err := env2.engine.call(env2.ctx, func() error {
				env2.engine.observeOpenPull(key13, openPull(13, "dev", "sha-alice"), time.Now())
				env2.engine.decideAndDispatch([]state.PRKey{key13})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// Wait until alice's get_pr is actively in flight inside the transport.
			env2.advance(2 * time.Second)
			select {
			case <-entered13:
			default:
				t.Fatalf("expected alice's get_pr for PR #13 to be in flight before account switch")
			}

			// Switch active account to bob while keeping Who="all", retiring alice's queued/future reads.
			mu.Lock()
			activeUser = "bob"
			gate2 := detailGate
			detailGate = nil
			gatedPR = 0
			mu.Unlock()
			env2.cfgMu.Lock()
			env2.cfg.GitHub.User = "bob"
			env2.cfgMu.Unlock()
			env2.client.RetireReads()
			bobClient := &gh.Client{
				BaseURL:   "https://fixture.invalid",
				User:      "bob",
				Token:     "tok-bob",
				Scheduler: env2.sched,
				HTTP:      env2.client.HTTP,
			}
			env2.watcher.SetGitHub(bobClient)
			env2.reviewer.SetClient(bobClient)
			if err := env2.engine.call(env2.ctx, func() error { env2.engine.reloadConfig(); return nil }); err != nil {
				t.Fatal(err)
			}
			close(gate2)
			env2.advance(10 * time.Second)

			if v13, ok := findPRView(env2.engine.Snapshot(), key13); ok && (v13.Head == "sha-alice-detail" || v13.Title == "stale-from-alice") {
				t.Fatalf("stale in-flight detail read from alice updated observations after switch to bob: %+v", v13)
			}
			for _, a := range env2.reviewer.startedAttempts() {
				if a.PR == key13 {
					t.Fatalf("in-flight detail read from previous account alice started review after switch to bob: %+v", a)
				}
			}
			if env2.book.HasOpenDraft(key13) {
				t.Fatalf("in-flight detail read from previous account alice created a draft after switch to bob")
			}
			t.Logf("RestartCancelStaleHeadAndAccountSwitch: interrupted=%d %s", interrupted, env2.metrics.snapshotSummary())
		})
	})
}

// Acceptance suite 4: Batch recovery.
// 327 mixed historical records across multiple pages -> cross-page preview,
// confirm twice (idempotency + conflict rejection), skips for already-succeeded,
// head-changed, closed, canceled, publish-failed, and running PRs,
// active running attempt never preempted, zero remote writes (local drafts only),
// Snapshot RunStatus & AttemptsPage consistent with BatchRetryProgress.
func testLifecycleBatchRecovery(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		// Live remote PRs:
		// #1..#12:  ready (12 PRs, 10 historical failures each = 120 records).
		//           We will mutate #12's head AFTER preview and BEFORE commit to test commit-time skip,
		//           and #11's remote head BEFORE preflight detail read to test preflight-time skip!
		// #13..#15: verify (3 PRs not in list -> obs==nil; 10 historical failures each = 30 records).
		//           #13 & #14 confirm open on same head during preflight -> reviewed; #15 confirms closed -> skipped.
		// #16..#20: already succeeded (5 PRs, 10 records each: 9 failed + 1 succeeded = 50 records).
		// #21..#25: head changed (5 PRs, 10 failed records each on old head = 50 records).
		// #26..#27: closed (2 PRs, 10 failed records each = 20 records).
		// #28..#29: user canceled (2 PRs, 10 failed records each = 20 records).
		// #30..#31: publish failed (2 PRs, 5 failed-publish records each = 10 records).
		// #32:      actively running PR (27 historical failed records -> total = 327 historical records!).
		remotePulls := map[int]gh.Pull{}
		listedNums := []int{}
		for n := 1; n <= 12; n++ {
			remotePulls[n] = openPull(n, "me", fmt.Sprintf("h-%02d", n))
			listedNums = append(listedNums, n)
		}
		// #13, #14 open on direct probe (not in list -> verify status in preview); #15 closed on direct probe.
		remotePulls[13] = openPull(13, "me", "h-13")
		remotePulls[14] = openPull(14, "me", "h-14")
		closed15 := openPull(15, "me", "h-15")
		closed15.State = "closed"
		remotePulls[15] = closed15
		for n := 16; n <= 20; n++ {
			remotePulls[n] = openPull(n, "me", fmt.Sprintf("h-%02d", n))
			listedNums = append(listedNums, n)
		}
		for n := 21; n <= 25; n++ {
			remotePulls[n] = openPull(n, "dev", fmt.Sprintf("h-%02d-new", n))
			listedNums = append(listedNums, n)
		}
		for n := 26; n <= 27; n++ {
			c := openPull(n, "me", fmt.Sprintf("h-%02d", n))
			c.State = "closed"
			remotePulls[n] = c
		}
		for n := 28; n <= 29; n++ {
			remotePulls[n] = openPull(n, "me", fmt.Sprintf("h-%02d", n))
			listedNums = append(listedNums, n)
		}
		for n := 30; n <= 31; n++ {
			remotePulls[n] = openPull(n, "me", fmt.Sprintf("h-%02d", n))
			listedNums = append(listedNums, n)
		}
		remotePulls[32] = openPull(32, "dev", "h-32-live")
		listedNums = append(listedNums, 32)

		handler := func(r *http.Request) (*http.Response, error) {
			hdr := ampleQuotaHeader(time.Now())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.URL.Path == "/user":
				return jsonResponse(r, http.StatusOK, hdr, `{"login":"me"}`), nil
			case r.URL.Path == "/user/repository_invitations":
				return jsonResponse(r, http.StatusOK, hdr, `[]`), nil
			case r.URL.Path == "/graphql":
				body, _ := io.ReadAll(r.Body)
				return graphqlAccessOK(r, "me", body), nil
			case r.URL.Path == "/repos/o/r00/pulls":
				var pulls []gh.Pull
				for _, n := range listedNums {
					if p, ok := remotePulls[n]; ok && p.State == "open" {
						pulls = append(pulls, p)
					}
				}
				return jsonResponse(r, http.StatusOK, hdr, marshalPullPage(pulls, "o", "r00")), nil
			case strings.HasPrefix(r.URL.Path, "/repos/o/r00/pulls/"):
				parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
				num, _ := strconv.Atoi(parts[4])
				p, ok := remotePulls[num]
				if !ok {
					return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
				}
				return jsonResponse(r, http.StatusOK, hdr, marshalPRDetail(p, "o", "r00")), nil
			default:
				return jsonResponse(r, http.StatusNotFound, hdr, `{"message":"not found"}`), nil
			}
		}

		// Enable AutoPost globally AND per-repo to prove batch retry still NEVER publishes remotely.
		noChecks := false
		cfg := store.Config{
			Concurrency: 3,
			Watch: store.WatchConfig{
				Who:           "mine", // Watch only reviews PRs authored by "me", so "dev" PRs only run via explicit/batch retry!
				AutoPost:      true,
				Debounce:      "1ms",
				Interval:      "1h",
				JobTimeout:    "30m",
				WaitForChecks: &noChecks,
			},
			Repos: []store.RepoConfig{{Name: "o/r00", Watch: true}},
		}
		cfg.Watch.Limits.PerHour = 100
		cfg.Watch.Limits.PerDay = 300

		olderTime := time.Now().Add(-8 * 24 * time.Hour)
		baseTime := time.Now().Add(-26 * time.Hour)
		seq := 0
		appendFailedAt := func(st *state.Store, origin time.Time, prNum int, head string, retry int, stage string, errClass policy.ErrorClass) string {
			seq++
			id := fmt.Sprintf("hist-%04d", seq)
			at := origin.Add(time.Duration(seq) * time.Second)
			for _, ev := range []state.AttemptEvent{
				{Ev: state.EvStarted, ID: id, At: at, Login: "me", PR: fmt.Sprintf("o/r00#%d", prNum), Head: head, Trigger: "watch", Retry: retry},
				{Ev: state.EvFinished, ID: id, At: at.Add(500 * time.Millisecond), Login: "me", PR: fmt.Sprintf("o/r00#%d", prNum), Head: head, Outcome: state.OutcomeFailed, Stage: stage, ErrorClass: string(errClass), Error: "503"},
			} {
				if err := st.AppendAttempt(ev); err != nil {
					t.Fatal(err)
				}
			}
			return id
		}
		appendFailed := func(st *state.Store, prNum int, head string, retry int, stage string, errClass policy.ErrorClass) string {
			return appendFailedAt(st, baseTime, prNum, head, retry, stage, errClass)
		}

		env := newLifecycleEnv(t, dir, cfg, handler, func(st *state.Store, book *state.Book) {
			// #1..#12: 120 failures (retry=3 so automatic watch retry is exhausted and eligible for batch retry).
			for n := 1; n <= 12; n++ {
				for k := range 10 {
					appendFailed(st, n, fmt.Sprintf("h-%02d", n), min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
				}
			}
			// #13..#15: 30 older failures (>7d probe window) not present in the open PR list,
			// so real polling naturally leaves them unconfirmed (obs==nil -> "verify" in preview).
			for n := 13; n <= 15; n++ {
				for k := range 10 {
					appendFailedAt(st, olderTime, n, fmt.Sprintf("h-%02d", n), min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
				}
			}
			// #16..#20: 50 records (9 failures + 1 succeeded on same head).
			for n := 16; n <= 20; n++ {
				head := fmt.Sprintf("h-%02d", n)
				for k := range 9 {
					appendFailed(st, n, head, min(k, policy.MaxRetries), "review", policy.ErrClassProviderTransient)
				}
				seq++
				id := fmt.Sprintf("hist-%04d", seq)
				at := baseTime.Add(time.Duration(seq) * time.Second)
				d := store.Draft{Owner: "o", Repo: "r00", Number: n, HeadSHA: head, Status: store.DraftOpen}
				if err := book.SaveDraft(&d); err != nil {
					t.Fatal(err)
				}
				for _, ev := range []state.AttemptEvent{
					{Ev: state.EvStarted, ID: id, At: at, Login: "me", PR: fmt.Sprintf("o/r00#%d", n), Head: head, Trigger: "watch"},
					{Ev: state.EvFinished, ID: id, At: at.Add(500 * time.Millisecond), Login: "me", PR: fmt.Sprintf("o/r00#%d", n), Head: head, Outcome: state.OutcomeSucceeded, DraftID: d.ID},
				} {
					if err := st.AppendAttempt(ev); err != nil {
						t.Fatal(err)
					}
				}
			}
			// #21..#25: 50 failures on stale old head (live head is h-NN-new).
			for n := 21; n <= 25; n++ {
				for k := range 10 {
					appendFailed(st, n, fmt.Sprintf("h-%02d-old", n), min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
				}
			}
			// #26..#27: 20 failures on closed PRs.
			for n := 26; n <= 27; n++ {
				for k := range 10 {
					appendFailed(st, n, fmt.Sprintf("h-%02d", n), min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
				}
			}
			// #28..#29: 20 failures on user-canceled PRs.
			for n := 28; n <= 29; n++ {
				head := fmt.Sprintf("h-%02d", n)
				for k := range 10 {
					appendFailed(st, n, head, min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
				}
				if err := book.CancelRequest(state.NewPRKey("o", "r00", n), head); err != nil {
					t.Fatal(err)
				}
			}
			// #30..#31: 10 publish-failed records.
			for n := 30; n <= 31; n++ {
				head := fmt.Sprintf("h-%02d", n)
				for range 5 {
					seq++
					id := fmt.Sprintf("hist-%04d", seq)
					at := baseTime.Add(time.Duration(seq) * time.Second)
					for _, ev := range []state.AttemptEvent{
						{Ev: state.EvStarted, ID: id, At: at, Login: "me", PR: fmt.Sprintf("o/r00#%d", n), Head: head, Trigger: "watch"},
						{Ev: state.EvFinished, ID: id, At: at.Add(500 * time.Millisecond), Login: "me", PR: fmt.Sprintf("o/r00#%d", n), Head: head, Outcome: state.OutcomeSucceeded},
						{Ev: state.EvPublished, ID: id, At: at.Add(time.Second), Publish: &state.Publication{Status: "failed", Error: "publish 500"}},
					} {
						if err := st.AppendAttempt(ev); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			// #32: 27 historical failures on an actively running PR.
			for k := range 27 {
				appendFailed(st, 32, "h-32-live", min(k, policy.MaxRetries), "prepare", policy.ErrClassGitHubTransient)
			}
		})
		if seq != 327 {
			t.Fatalf("seeded historical records = %d, want 327", seq)
		}

		// Hold PR #32's active manual run so we can verify batch retry never preempts it.
		key32 := state.NewPRKey("o", "r00", 32)
		hold32 := make(chan struct{})
		env.reviewer.mu.Lock()
		env.reviewer.holdPR[key32] = hold32
		env.reviewer.mu.Unlock()

		env.start()
		defer env.stop()

		// Wait for real initial poll & automatic probe of #26/#27 (closed, within 7d failure window)
		// while #13..#15 (>7d failure window, absent from list) naturally stay unconfirmed ("verify") with zero manual state mutation.
		env.advance(30 * time.Second)

		// Start an active review on PR #32 before batch preview/commit.
		if _, err := env.engine.Request(env.ctx, key32, state.ReviewParams{}, "manual"); err != nil {
			t.Fatal(err)
		}
		env.advance(5 * time.Second)
		v32, ok := findPRView(env.engine.Snapshot(), key32)
		if !ok || v32.Running == nil {
			t.Fatalf("expected active running attempt on PR #32 before batch retry, got %+v", v32)
		}
		activeRun32ID := v32.Running.ID

		// Verify cross-page history paging covers all 327+ attempts across multiple pages.
		pagedTotal := 0
		pages := 0
		cursor := ""
		for {
			page := env.engine.Attempts(cursor, 50)
			if len(page) == 0 {
				break
			}
			pagedTotal += len(page)
			pages++
			if len(page) < 50 {
				break
			}
			cursor = page[len(page)-1].ID
		}
		if pages < 7 || pagedTotal < 328 {
			t.Fatalf("expected >=7 pages and >=328 attempts (327 seeded + 1 running), got pages=%d total=%d", pages, pagedTotal)
		}

		// Verify pre-batch RunStatus states on Snapshot match server history.
		preSnap := env.engine.Snapshot()
		if v1, ok := findPRView(preSnap, state.NewPRKey("o", "r00", 1)); !ok || v1.Current == nil || v1.Current.State != "failed" {
			t.Fatalf("pre-batch PR #1 RunStatus = %+v, want failed", v1)
		}
		if v32.Current == nil || v32.Current.State != "running" {
			t.Fatalf("pre-batch PR #32 RunStatus = %+v, want running", v32.Current)
		}

		// Server-side cross-page preview across all 327 mixed historical records.
		preview, err := env.engine.PreviewBatchRetry(env.ctx, BatchFilter{Repo: "o/r00"})
		if err != nil {
			t.Fatal(err)
		}
		// 327 total historical records minus 5 succeeded attempts (#16..#20's 10th record) = 322 matching failure/publish-failed hits!
		if preview.Hits != 322 || preview.PRs != 32 || preview.Retryable != 12 || preview.Verify != 3 {
			t.Fatalf("unexpected batch preview summary: hits=%d prs=%d retryable=%d verify=%d skipped=%+v",
				preview.Hits, preview.PRs, preview.Retryable, preview.Verify, preview.Skipped)
		}
		wantSkipped := map[string]int{
			"succeeded":      5,
			"head_changed":   5,
			"closed":         2,
			"canceled":       2,
			"publish_failed": 2,
			"running":        1,
		}
		for reason, want := range wantSkipped {
			if got := preview.Skipped[reason]; got != want {
				t.Fatalf("preview.Skipped[%q] = %d, want %d (all=%+v)", reason, got, want, preview.Skipped)
			}
		}

		// Dynamically mutate #12's observed head before commit (commit-time skip -> head_changed),
		// and #11's remote head before preflight (preflight-time skip -> discarded before review start).
		if err := env.engine.call(env.ctx, func() error {
			env.engine.observeOpenPull(state.NewPRKey("o", "r00", 12), openPull(12, "dev", "h-12-newer"), time.Now())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		remotePulls[11] = openPull(11, "dev", "h-11-remote-newer")
		mu.Unlock()

		// Confirm TWICE with identical BatchID + PreviewID -> strict idempotency.
		commitReq := BatchCommit{
			PreviewID: preview.ID,
			Account:   preview.Account,
			BatchID:   "batch-g12-acceptance-001",
			All:       true,
		}
		prog1, err := env.engine.CommitBatchRetry(env.ctx, commitReq)
		if err != nil {
			t.Fatalf("first commit failed: %v", err)
		}
		prog2, err := env.engine.CommitBatchRetry(env.ctx, commitReq)
		if err != nil {
			t.Fatalf("second idempotent commit failed: %v", err)
		}
		if len(prog1.Items) != len(prog2.Items) {
			t.Fatalf("idempotent commit item count mismatch: %d vs %d", len(prog1.Items), len(prog2.Items))
		}
		for i := range prog1.Items {
			if prog1.Items[i].RequestID != prog2.Items[i].RequestID || prog1.Items[i].Key != prog2.Items[i].Key {
				t.Fatalf("idempotent commit diverged at %d: %+v vs %+v", i, prog1.Items[i], prog2.Items[i])
			}
		}
		// Conflicting batch ID or reused preview ID must fail with ErrBatchConflict.
		badConflict := commitReq
		badConflict.PreviewID = "different-preview"
		if _, err := env.engine.CommitBatchRetry(env.ctx, badConflict); !errors.Is(err, ErrBatchConflict) {
			t.Fatalf("conflicting commit err = %v, want ErrBatchConflict", err)
		}
		reusedPreview := commitReq
		reusedPreview.BatchID = "batch-g12-acceptance-002"
		if _, err := env.engine.CommitBatchRetry(env.ctx, reusedPreview); !errors.Is(err, ErrBatchConflict) {
			t.Fatalf("reused preview commit err = %v, want ErrBatchConflict", err)
		}

		// Verify #32's active run is still running and was NOT preempted while batch pumps.
		env.advance(20 * time.Second)
		v32After, _ := findPRView(env.engine.Snapshot(), key32)
		if v32After.Running == nil || v32After.Running.ID != activeRun32ID {
			t.Fatalf("active running attempt on PR #32 was preempted: before=%s after=%+v", activeRun32ID, v32After.Running)
		}
		// Release #32's hold so it finishes normally alongside the batch waves.
		close(hold32)

		// Advance virtual time so all surviving batch items (#1..#10 + #13..#14 = 12 PRs) complete across 10m waves.
		for range 8 {
			env.advance(10 * time.Minute)
		}

		finalProg, err := env.engine.BatchRetryProgress(env.ctx, commitReq.BatchID)
		if err != nil {
			t.Fatal(err)
		}

		// Verify exact set of batch-retried PRs started:
		// Expected: #1..#10 (10 ready) + #13, #14 (2 verify confirmed open) = 12 PRs.
		// Excluded: #11 (remote head changed before start), #12 (head changed before commit),
		//           #15 (verify confirmed closed), #16..#32 (all skipped).
		wantBatchPRs := map[int]bool{
			1: true, 2: true, 3: true, 4: true, 5: true,
			6: true, 7: true, 8: true, 9: true, 10: true,
			13: true, 14: true,
		}
		gotBatchPRs := map[int]int{}
		for _, a := range env.reviewer.startedAttempts() {
			if a.Trigger == policy.TriggerBatchRetry {
				gotBatchPRs[a.PR.Number]++
			}
		}
		if len(gotBatchPRs) != len(wantBatchPRs) {
			t.Fatalf("batch retried PRs = %+v, want %+v", gotBatchPRs, wantBatchPRs)
		}
		for n := range wantBatchPRs {
			if gotBatchPRs[n] != 1 {
				t.Fatalf("PR #%d batch start count = %d, want 1", n, gotBatchPRs[n])
			}
			if !env.book.HasOpenDraft(state.NewPRKey("o", "r00", n)) {
				t.Fatalf("PR #%d missing local draft after batch retry", n)
			}
		}

		// Verify active run #32 finished with succeeded outcome (not stopped/superseded).
		run32View, ok := env.engine.Attempt(activeRun32ID)
		if !ok || run32View.Outcome != state.OutcomeSucceeded {
			t.Fatalf("active run #32 outcome = %+v, want succeeded", run32View)
		}

		// Verify ZERO remote writes and ZERO AutoPost calls (even with AutoPost=true!).
		env.metrics.mu.Lock()
		writes := env.metrics.writes
		publishes := env.metrics.publishCalls
		env.metrics.mu.Unlock()
		if writes != 0 || publishes != 0 {
			t.Fatalf("batch retry caused remote writes=%d or publishCalls=%d, want 0/0", writes, publishes)
		}
		for _, a := range env.engine.Attempts("", 500) {
			if a.Trigger == policy.TriggerBatchRetry && a.Publish != nil {
				t.Fatalf("batch retry attempt unexpectedly published: %+v", a)
			}
		}

		// Verify Snapshot RunStatus consistency with service state.
		snap := env.engine.Snapshot()
		checkCurrent := func(num int, wantState string) {
			t.Helper()
			v, ok := findPRView(snap, state.NewPRKey("o", "r00", num))
			if !ok || v.Current == nil || v.Current.State != wantState {
				t.Fatalf("PR #%d RunStatus = %+v (view=%+v), want state=%q", num, v.Current, v, wantState)
			}
		}
		checkCurrent(1, "done")
		checkCurrent(13, "done")
		checkCurrent(15, "filtered") // confirmed closed during verify
		checkCurrent(26, "filtered") // closed
		checkCurrent(30, "publish")  // publish_failed
		// PR #32 (author "dev", Who: "mine") finished its manual run with Latest.Outcome == "succeeded".
		v32Done, ok := findPRView(snap, key32)
		if !ok || v32Done.Current == nil || v32Done.Current.Latest == nil || v32Done.Current.Latest.Outcome != state.OutcomeSucceeded {
			t.Fatalf("PR #32 post-run status = %+v, want latest succeeded", v32Done)
		}

		t.Logf("BatchRecovery (327 mixed records, %d pages): preview(hits=%d retryable=%d verify=%d) executed=%d batch_done=%v writes=%d publishes=%d %s",
			pages, preview.Hits, preview.Retryable, preview.Verify, len(gotBatchPRs), finalProg.Done, writes, publishes, env.metrics.snapshotSummary())
	})
}
