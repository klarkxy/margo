package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type readLimits struct {
	timeout time.Duration
	now     func() time.Time
}

type limitsKey struct{}
type repoPageTimeoutKey struct{}

// WithRepoPageTimeout applies only to repository enumeration, including verification.
func WithRepoPageTimeout(ctx context.Context, timeout time.Duration) context.Context {
	return context.WithValue(ctx, repoPageTimeoutKey{}, timeout)
}

// WithReadLimits applies only to the watcher's GitHub reads. Each page has
// its own deadline, including reading the response body.
func WithReadLimits(ctx context.Context, timeout time.Duration, now func() time.Time) context.Context {
	return context.WithValue(ctx, limitsKey{}, readLimits{timeout, now})
}

func readTime(ctx context.Context) time.Time {
	if limits, ok := ctx.Value(limitsKey{}).(readLimits); ok {
		return limits.now()
	}
	return time.Now()
}

// IsLocalRateReserve distinguishes a skipped read from a GitHub 429.
func IsLocalRateReserve(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.localReserve
}

func (c *Client) reserveRead(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rateOK && c.rateReset.After(now) && c.rateRemaining-c.activeReads <= 10 {
		return &APIError{Status: 429, RateLimited: true, localReserve: true, ResetAt: c.rateReset, Message: "poll rate reserve reached"}
	}
	c.activeReads++
	return nil
}

func (c *Client) finishRead() {
	c.mu.Lock()
	c.activeReads--
	c.mu.Unlock()
}

func ReadErrorCode(err error) string {
	var api *APIError
	var pageErr *PullPageError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrResponseTooLarge):
		return "response_too_large"
	case errors.Is(err, errReplyLink):
		return "invalid_reply_link"
	case errors.Is(err, errReplyPage):
		return "invalid_reply_page"
	case errors.As(err, &pageErr) && pageErr.Failure == PullFailureOverlap:
		return "overlapping_pages"
	case errors.As(err, &pageErr) && (pageErr.Failure == PullFailurePageTimeout || pageErr.Failure == PullFailureRoundBudget):
		return "timeout"
	case errors.As(err, &api):
		if api.RateLimited {
			return "rate_limited"
		}
		return "http_" + strconv.Itoa(api.Status)
	default:
		if f, ok := ReadFailureOf(err); ok && f.Kind == ReadTimeout {
			return "timeout"
		}
		return "read_failed"
	}
}

type RepoSource struct {
	Repos     []Repo
	Pages     int
	Complete  bool
	ErrorCode string
	At        time.Time
	Err       error
}

func (s *RepoSource) failed(ctx context.Context, err error) {
	s.Err = err
	s.ErrorCode = ReadErrorCode(err)
	s.At = readTime(ctx)
}

type OwnerRepos struct {
	Primary, Affiliated RepoSource
	Repos               []Repo
	Conflicts           []string
}

func (r OwnerRepos) Complete() bool { return r.Primary.Complete && r.Affiliated.Complete }
func (r OwnerRepos) Err() error     { return errors.Join(r.Primary.Err, r.Affiliated.Err) }

// MergeRepos never widens an exclusion on the strength of a duplicated or
// partial observation. A subsequent complete round starts with no old list.
func MergeRepos(lists ...[]Repo) ([]Repo, []string) {
	index := map[string]int{}
	var repos []Repo
	var conflicts []string
	for _, list := range lists {
		for _, repo := range list {
			key := strings.ToLower(repo.FullName)
			i, ok := index[key]
			if !ok {
				index[key] = len(repos)
				repos = append(repos, repo)
				continue
			}
			old := &repos[i]
			if old.Archived != repo.Archived || old.Disabled != repo.Disabled || old.Fork != repo.Fork || old.Private != repo.Private {
				conflicts = append(conflicts, key)
				old.Archived = old.Archived || repo.Archived
				old.Disabled = old.Disabled || repo.Disabled
				old.Fork = old.Fork || repo.Fork
				old.Private = old.Private || repo.Private
			}
		}
	}
	slices.Sort(conflicts)
	return repos, slices.Compact(conflicts)
}

func (c *Client) ListOwnerRepos(ctx context.Context, owner string) OwnerRepos {
	return c.NewAccessCheck(ctx).ListOwnerRepos(ctx, owner)
}

// One AccessCheck belongs to one round. Even a partial affiliated response
// is shared by all owners. Only a complete listing enters the client cache.
func (a *AccessCheck) ListOwnerRepos(ctx context.Context, owner string) OwnerRepos {
	invalid := func() OwnerRepos {
		var source RepoSource
		source.failed(ctx, errors.New("unverified GitHub identity"))
		return OwnerRepos{Primary: source, Affiliated: source}
	}
	if !a.Valid() {
		return invalid()
	}
	var result OwnerRepos
	path, err := a.client.ownerReposPath(ctx, owner, a.login)
	loadAffiliated := func() RepoSource {
		source := a.affiliated.get(ctx, func() (RepoSource, bool) {
			source := a.client.affiliatedRepos(ctx, a.login)
			a.listed.Store(true)
			return source, ctx.Err() == nil && a.Valid()
		})
		if ctx.Err() != nil {
			source.failed(ctx, ctx.Err())
		}
		return source
	}
	// A reverse pass may consume the entire slice. Read the shared source
	// first so a completed primary never needs to survive a failed round.
	progress, _ := ctx.Value(repoProgressKey{}).(RepoProgress)
	verifying := progress[path].checkLast
	if verifying {
		result.Affiliated = loadAffiliated()
	}
	if err != nil {
		result.Primary.failed(ctx, err)
	} else {
		result.Primary = a.client.listReposAt(ctx, path)
	}
	if !verifying {
		result.Affiliated = loadAffiliated()
	}
	if !a.Valid() {
		return invalid()
	}
	for _, s := range []*RepoSource{&result.Primary, &result.Affiliated} {
		var filtered []Repo
		for _, repo := range s.Repos {
			who, name, ok := strings.Cut(repo.FullName, "/")
			if ok && strings.EqualFold(who, owner) && name != "" && !strings.Contains(name, "/") {
				filtered = append(filtered, repo)
			}
		}
		s.Repos = filtered
	}
	result.Repos, result.Conflicts = MergeRepos(result.Primary.Repos, result.Affiliated.Repos)
	return result
}

// AffiliatedRead distinguishes a recovery detected after this round's
// shared listing from one that can still refresh it immediately.
func (a *AccessCheck) AffiliatedRead() bool { return a.listed.Load() }

func (c *Client) InvalidateAffiliatedRepos() {
	c.affiliatedMu.Lock()
	c.affiliated = RepoSource{}
	c.affiliatedGeneration++
	c.affiliatedMu.Unlock()
}

// A service poll may be superseded while listing repositories. Keep its
// cache write local until the engine accepts the entire round. The rate
// limiter and identity checks still run on the shared client.
type affiliatedBatchKey struct{}
type affiliatedBatch struct {
	mu    sync.Mutex
	apply func()
}

func StageAffiliatedRepos(ctx context.Context) (context.Context, func()) {
	batch := &affiliatedBatch{}
	return context.WithValue(ctx, affiliatedBatchKey{}, batch), func() {
		batch.mu.Lock()
		defer batch.mu.Unlock()
		if batch.apply != nil {
			batch.apply()
			batch.apply = nil
		}
	}
}

func (c *Client) affiliatedRepos(ctx context.Context, login string) RepoSource {
	token := c.currentToken()
	c.affiliatedMu.Lock()
	cached := c.affiliated
	generation := c.affiliatedGeneration
	hit := cached.Complete && c.affiliatedTk == token && strings.EqualFold(c.affiliatedLogin, login) && readTime(ctx).Sub(cached.At) < 5*time.Minute
	c.affiliatedMu.Unlock()
	if hit {
		return cached
	}
	result := c.listReposAt(ctx, "/user/repos?affiliation=owner,collaborator,organization_member&per_page=100")
	if result.Complete && token == c.currentToken() {
		apply := func() {
			if token != c.currentToken() {
				return
			}
			c.affiliatedMu.Lock()
			if generation == c.affiliatedGeneration {
				c.affiliated = result
				c.affiliatedTk = token
				c.affiliatedLogin = login
			}
			c.affiliatedMu.Unlock()
		}
		if batch, _ := ctx.Value(affiliatedBatchKey{}).(*affiliatedBatch); batch != nil {
			batch.mu.Lock()
			batch.apply = apply
			batch.mu.Unlock()
		} else {
			apply()
		}
	}
	return result
}

func nextPage(path string, page int) bool {
	if path == "" {
		return true
	}
	u, err := url.Parse(path)
	return err == nil && u.Query().Get("page") == strconv.Itoa(page)
}

// RepoProgress is owned by one poll. Keys include the initial query so that
// the reviewer's own repositories and the shared affiliation list stay separate.
type RepoProgress map[string]repoCursor
type repoCursor struct {
	source    RepoSource
	next      string
	pages     []repoPage
	extended  bool
	checkLast bool
	offload   verificationState
	job       *repoVerification
}
type verificationState uint8

const (
	inlineVerification verificationState = iota
	waitForRetry
	readyToVerify
)

type repoPage struct {
	path, next string
	start, end int
}
type repoProgressKey struct{}

// A verification job owns its own page walk. Only a completed walk may be
// consumed, and only by the discovery generation retaining this cursor.
type repoVerification struct {
	done   chan struct{}
	result RepoSource
	cancel context.CancelFunc
}

// CancelExcept retires work only when its owning generation is replaced.
func (p RepoProgress) CancelExcept(next RepoProgress) {
	for key, cur := range p {
		if cur.job != nil && cur.job != next[key].job {
			cur.job.cancel()
		}
	}
}

func (p RepoProgress) PendingVerification() bool {
	for _, cur := range p {
		if cur.offload == readyToVerify && cur.job == nil {
			return true
		}
	}
	return false
}

// StartVerification runs after PR scanning and acceptance of the staged poll.
// The parent carries the service lifetime and the normal read admission gate.
func (p RepoProgress) StartVerification(parent context.Context, check *AccessCheck) {
	for _, cur := range p {
		if cur.job != nil {
			select {
			case <-cur.job.done:
				continue
			default:
				return
			}
		}
	}
	for key, cur := range p {
		if cur.offload != readyToVerify {
			continue
		}
		ctx, cancel := context.WithTimeout(parent, time.Duration(len(cur.pages)+1)*30*time.Second)
		job := &repoVerification{done: make(chan struct{}), cancel: cancel}
		cur.job = job
		p[key] = cur
		go func() {
			defer close(job.done)
			defer cancel()
			if !check.Valid() {
				job.result.failed(ctx, context.Canceled)
				return
			}
			// Reuse the same full reverse verifier on a private immutable snapshot.
			cur.job = nil
			cur.offload = inlineVerification
			private := RepoProgress{key: cur}
			job.result = check.client.listReposAt(WithRepoProgress(ctx, private), key)
			if !check.Valid() || ctx.Err() != nil {
				job.result.Complete = false
				job.result.failed(ctx, context.Canceled)
			}
		}()
		return
	}
}

// VerificationBudget reserves a single pass over all saved pages. A retry
// that already exhausted its verification window may use a larger slice.
func (p RepoProgress) VerificationBudget(budget time.Duration) time.Duration {
	window := budget * 2 / 5
	for _, cursor := range p {
		if cursor.extended {
			return budget * 4 / 5
		}
		if cursor.checkLast {
			window = budget * 9 / 20
		}
	}
	return window
}

func WithRepoProgress(ctx context.Context, progress RepoProgress) context.Context {
	return context.WithValue(ctx, repoProgressKey{}, progress)
}

func (c *Client) listReposAt(ctx context.Context, path string) RepoSource {
	if timeout, ok := ctx.Value(repoPageTimeoutKey{}).(time.Duration); ok && timeout > 0 {
		limits, _ := ctx.Value(limitsKey{}).(readLimits)
		if limits.now == nil {
			limits.now = time.Now
		}
		ctx = WithReadLimits(ctx, timeout, limits.now)
	}
	first := path
	progress, _ := ctx.Value(repoProgressKey{}).(RepoProgress)
	var src RepoSource
	// Never carry a partially completed reverse pass to another round.
	verify := 0
	cursor, resumed := progress[first]
	if resumed {
		delete(progress, first)
		src, path = cursor.source, cursor.next
		// A superseded poll must never append into its parent's saved prefix.
		src.Repos = slices.Clone(src.Repos)
		cursor.pages = slices.Clone(cursor.pages)
		if cursor.offload != inlineVerification {
			cursor.offload = readyToVerify
			if cursor.job != nil {
				select {
				case <-cursor.job.done:
					return cursor.job.result
				default:
				}
			}
			progress[first] = cursor
			src.failed(ctx, ErrReadHeld)
			return src
		}
		if cursor.checkLast {
			verify = len(cursor.pages) - 1
		}
	}
	seen := make(map[string]bool, len(src.Repos))
	for _, repo := range src.Repos {
		seen[strings.ToLower(repo.FullName)] = true
	}
	// Offset pages can shift between rounds. Finish the tail first, then
	// re-read saved pages in reverse order, ending with the first page.
	for path != "" || verify > 0 || cursor.checkLast {
		request := path
		index := verify - 1
		if path == "" {
			if verify == 0 {
				index = len(cursor.pages) - 1
			}
			request = cursor.pages[index].path
		}
		status, header, data, err := c.doRaw(ctx, http.MethodGet, request, nil, nil)
		if err != nil {
			failure, _ := ReadFailureOf(err)
			retryable := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReadHeld) || IsLocalRateReserve(err) || resumed && (failure.Kind == ReadServer || failure.Kind == ReadRateLimit)
			if progress != nil && src.Pages > 0 && retryable {
				cursor.source, cursor.next = src, path
				if cursor.extended && path == "" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
					cursor.offload = waitForRetry
				}
				cursor.extended = cursor.extended || (cursor.checkLast && errors.Is(err, context.DeadlineExceeded))
				cursor.checkLast = path == ""
				progress[first] = cursor
			}
			src.failed(ctx, err)
			return src
		}
		if status != http.StatusOK {
			src.failed(ctx, parseAPIError(http.MethodGet, request, status, header, data, c.currentToken()))
			return src
		}
		var payload []struct {
			Name                              string
			FullName                          string `json:"full_name"`
			Fork, Archived, Disabled, Private bool
		}
		if err := json.Unmarshal(data, &payload); err != nil || payload == nil {
			src.failed(ctx, errors.New("invalid GitHub repository page"))
			return src
		}
		page := make([]Repo, 0, len(payload))
		for _, r := range payload {
			if r.FullName == "" {
				src.failed(ctx, errors.New("missing repository full name"))
				return src
			}
			page = append(page, Repo{Name: r.Name, FullName: r.FullName, Fork: r.Fork, Archived: r.Archived, Disabled: r.Disabled, Private: r.Private})
		}
		next := linkNext(header)
		if path == "" {
			saved := cursor.pages[index]
			if saved.next != next || !slices.Equal(src.Repos[saved.start:saved.end], page) {
				src.failed(ctx, errors.New("repository page changed during enumeration"))
				return src
			}
			if verify > 0 {
				verify--
			} else {
				cursor.checkLast = false
			}
			continue
		}
		if progress != nil {
			for _, repo := range page {
				key := strings.ToLower(repo.FullName)
				if seen[key] {
					src.failed(ctx, errors.New("duplicate repository in listing"))
					return src
				}
				seen[key] = true
			}
			// Every page before the terminal response determined an offset,
			// including pages fetched after resuming. Verify them all before
			// accepting the listing.
			if next == "" {
				verify = len(cursor.pages)
			}
			cursor.pages = append(cursor.pages, repoPage{path, next, len(src.Repos), len(src.Repos) + len(page)})
		}
		src.Repos = append(src.Repos, page...)
		src.Pages++
		path = next
		if !nextPage(path, src.Pages+1) {
			src.failed(ctx, fmt.Errorf("invalid next repository page after %d", src.Pages))
			return src
		}
	}
	src.At = readTime(ctx)
	src.Complete = true
	return src
}
