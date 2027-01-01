package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PullFailureKind distinguishes why a sequential open-pull listing stopped.
type PullFailureKind string

const (
	PullFailurePageTimeout PullFailureKind = "page_timeout"
	PullFailureRoundBudget PullFailureKind = "round_budget"
	PullFailureOverlap     PullFailureKind = "overlap"
	PullFailureCanceled    PullFailureKind = "canceled"
	PullFailureRateLimit   PullFailureKind = "rate_limit"
	PullFailureServer      PullFailureKind = "server"
	PullFailurePermission  PullFailureKind = "permission"
	PullFailureTransport   PullFailureKind = "transport"
	PullFailureInvalidPage PullFailureKind = "invalid_page"
	PullFailureReadHeld    PullFailureKind = "read_held"
	PullFailureOther       PullFailureKind = "other"
)

// PullMetrics accumulates one sequential listing, including failed attempts.
// All fields are credential-free timing and pagination counts.
type PullMetrics struct {
	Queue, HTTP     time.Duration
	Pages, Requests int

	FailedPage  int
	OverlapPage int
	FailedQueue time.Duration
	FailedHTTP  time.Duration
	Failure     PullFailureKind
}

// PullPageError wraps a failed open-pull listing with safe page-level
// diagnostics. It never embeds tokens, headers, or raw response bodies.
type PullPageError struct {
	Page        int
	Pages       int
	OverlapPage int
	Requests    int
	Failure     PullFailureKind
	Queue       time.Duration
	HTTP        time.Duration
	FailedQueue time.Duration
	FailedHTTP  time.Duration
	Cause       error
}

func (e *PullPageError) Error() string {
	if e == nil {
		return ""
	}
	if e.Failure == PullFailureRoundBudget {
		return fmt.Sprintf("pull page %d failed (%s): round budget exhausted", e.Page, e.Failure)
	}
	if e.Failure == PullFailureOverlap && e.OverlapPage > 0 {
		if e.Cause != nil {
			return fmt.Sprintf("pull page %d failed (%s with page %d): %s", e.Page, e.Failure, e.OverlapPage, e.Cause.Error())
		}
		return fmt.Sprintf("pull page %d failed (%s with page %d)", e.Page, e.Failure, e.OverlapPage)
	}
	if e.Cause == nil {
		return fmt.Sprintf("pull page %d failed (%s)", e.Page, e.Failure)
	}
	return fmt.Sprintf("pull page %d failed (%s): %s", e.Page, e.Failure, e.Cause.Error())
}

func (e *PullPageError) Unwrap() error { return e.Cause }

func PullPageErrorOf(err error) (*PullPageError, bool) {
	var pageErr *PullPageError
	if errors.As(err, &pageErr) {
		return pageErr, true
	}
	return nil, false
}

var errPullPageTimeout = fmt.Errorf("pull page timeout: %w", context.DeadlineExceeded)

type pullAttemptState struct {
	observed    bool
	pageTimeout bool
	roundBudget bool
}

func (s *pullAttemptState) observe(parent, pageCtx context.Context, err error) {
	if s == nil || s.observed || err == nil {
		return
	}
	s.observed = true
	if pageCtx != nil && errors.Is(context.Cause(pageCtx), errPullPageTimeout) {
		s.pageTimeout = true
		return
	}
	if parent != nil && errors.Is(parent.Err(), context.DeadlineExceeded) {
		s.roundBudget = true
		return
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		s.pageTimeout = true
		return
	}
	if errors.Is(err, context.DeadlineExceeded) && (parent == nil || parent.Err() == nil) {
		s.pageTimeout = true
	}
}

func classifyPullFailure(err error, attempt *pullAttemptState) PullFailureKind {
	if attempt != nil {
		if attempt.pageTimeout {
			return PullFailurePageTimeout
		}
		if attempt.roundBudget {
			return PullFailureRoundBudget
		}
	}
	if errors.Is(err, context.Canceled) {
		return PullFailureCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if f, ok := ReadFailureOf(err); ok && f.Kind == ReadCanceled {
			return PullFailureRoundBudget
		}
		return PullFailurePageTimeout
	}
	if errors.Is(err, ErrResponseTooLarge) {
		return PullFailureInvalidPage
	}
	if f, ok := ReadFailureOf(err); ok {
		switch f.Kind {
		case ReadTimeout:
			return PullFailurePageTimeout
		case ReadRateLimit:
			return PullFailureRateLimit
		case ReadServer:
			return PullFailureServer
		case ReadPermission:
			return PullFailurePermission
		case ReadTransport:
			return PullFailureTransport
		case ReadCanceled:
			return PullFailureCanceled
		}
	}
	var api *APIError
	if errors.As(err, &api) {
		switch {
		case api.RateLimited:
			return PullFailureRateLimit
		case api.Status >= 500 && api.Status < 600:
			return PullFailureServer
		case api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden:
			return PullFailurePermission
		}
	}
	if errors.Is(err, ErrReadHeld) {
		return PullFailureReadHeld
	}
	return PullFailureOther
}

type pullMetricsKey struct{}
type pullPageKey struct{}
type pullListing struct {
	first   string
	metrics *PullMetrics
	attempt *pullAttemptState
}

// A named first request anchors the chain. Bind the numeric alias from
// base.repo or the first same-origin Link and reject subsequent changes.
type pullChain struct {
	id    int64
	pages map[int]int
}

func (chain *pullChain) bind(id int64) bool {
	if id <= 0 || chain.id != 0 && chain.id != id {
		return false
	}
	chain.id = id
	return true
}

func (chain *pullChain) add(p Pull, page int) (fresh bool, prev int, err error) {
	if prev, ok := chain.pages[p.Number]; ok {
		if prev != page {
			return false, prev, fmt.Errorf("overlapping pull pages %d and %d", prev, page)
		}
		return false, 0, nil
	}
	chain.pages[p.Number] = page
	return true, 0, nil
}

// WithPullMetrics attaches a caller-owned counter. Read it after ListOpenPulls returns.
func WithPullMetrics(ctx context.Context, m *PullMetrics) context.Context {
	return context.WithValue(ctx, pullMetricsKey{}, m)
}

func (c *Client) checkPullNext(first, next string, number int, chain *pullChain) error {
	if next == "" {
		return nil
	}
	full, _, err := c.requestURL(next)
	if err != nil {
		return err
	}
	u, err := url.Parse(full)
	if err != nil {
		return err
	}
	endpoint, _, _ := strings.Cut(first, "?")
	base := strings.TrimSuffix(c.BaseURL, "/")
	target := u.Scheme + "://" + u.Host + u.EscapedPath()
	if target != base+endpoint {
		alias, ok := strings.CutPrefix(target, base+"/repositories/")
		idText, suffix := strings.CutSuffix(alias, "/pulls")
		id, parseErr := strconv.ParseInt(idText, 10, 64)
		if !ok || !suffix || parseErr != nil || strconv.FormatInt(id, 10) != idText || !chain.bind(id) {
			return fmt.Errorf("invalid pull repository after page %d", number-1)
		}
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || u.User != nil || strings.Contains(next, "#") ||
		len(q["page"]) != 1 || q.Get("page") != strconv.Itoa(number) {
		return fmt.Errorf("invalid next pull page after %d", number-1)
	}
	for key, values := range q {
		if len(values) != 1 || (key != "page" && (key != "state" || values[0] != "open") && (key != "per_page" || values[0] != "100")) {
			return fmt.Errorf("invalid next pull page parameter after %d", number-1)
		}
	}
	return nil
}

func pullNext(header http.Header) (string, error) {
	var next string
	for _, line := range header.Values("Link") {
		for _, part := range strings.Split(line, ",") {
			target, attrs, ok := strings.Cut(strings.TrimSpace(part), ">")
			if !ok || !strings.HasPrefix(target, "<") || len(target) < 2 {
				return "", errors.New("malformed pull pagination link")
			}
			var rel string
			for _, attr := range strings.Split(attrs, ";") {
				key, value, _ := strings.Cut(strings.TrimSpace(attr), "=")
				if strings.EqualFold(strings.TrimSpace(key), "rel") {
					rel = strings.TrimSpace(value)
				}
			}
			switch rel {
			case `"next"`, "next":
				if next != "" {
					return "", errors.New("duplicate next pull page")
				}
				next = target[1:]
			case `"first"`, `"prev"`, `"last"`, "first", "prev", "last":
			default:
				return "", errors.New("invalid pull pagination relation")
			}
		}
	}
	return next, nil
}

func validListedPull(p Pull) bool {
	return p.ValidOpen() && p.ReviewersKnown == (p.RequestedReviewers != nil)
}

func (c *Client) validPullCache(first string, cache PullsCache) bool {
	if cache.Version != PullsCacheVersion {
		return false
	}
	chain := pullChain{pages: map[int]int{}}
	path := first
	for i, page := range cache.Pages {
		if page.RepoID != 0 && !chain.bind(page.RepoID) {
			return false
		}
		if page.Path != path || strings.TrimSpace(page.ETag) == "" || page.Pulls == nil ||
			(page.Next == "") != (i+1 == len(cache.Pages)) || c.checkPullNext(first, page.Next, i+2, &chain) != nil {
			return false
		}
		for _, p := range page.Pulls {
			if _, _, err := chain.add(p, i+1); err != nil || !validListedPull(p) {
				return false
			}
		}
		path = page.Next
	}
	return true
}

func (c *Client) ListOpenPulls(ctx context.Context, owner, repo string, cache PullsCache) ([]Pull, PullsCache, error) {
	metrics, _ := ctx.Value(pullMetricsKey{}).(*PullMetrics)
	if metrics == nil {
		metrics = &PullMetrics{}
	} else {
		metrics.FailedPage = 0
		metrics.OverlapPage = 0
		metrics.FailedQueue = 0
		metrics.FailedHTTP = 0
		metrics.Failure = ""
	}
	var attempt pullAttemptState
	first := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(owner), url.PathEscape(repo))
	ctx = context.WithValue(ctx, pullPageKey{}, pullListing{first: first, metrics: metrics, attempt: &attempt})
	valid := c.validPullCache(first, cache)
	var pulls []Pull
	var incomplete []int
	chain := pullChain{pages: map[int]int{}}
	updated := PullsCache{Version: PullsCacheVersion}
	for path := first; path != ""; {
		i := len(updated.Pages)
		pageNum := i + 1
		pageQueueStart := metrics.Queue
		pageHTTPStart := metrics.HTTP
		fail := func(err error, kind PullFailureKind, overlapPage int) ([]Pull, PullsCache, error) {
			if kind == "" {
				kind = classifyPullFailure(err, &attempt)
			}
			metrics.FailedPage = pageNum
			metrics.OverlapPage = overlapPage
			metrics.FailedQueue = metrics.Queue - pageQueueStart
			metrics.FailedHTTP = metrics.HTTP - pageHTTPStart
			metrics.Failure = kind
			return nil, cache, &PullPageError{
				Page:        pageNum,
				Pages:       metrics.Pages,
				OverlapPage: overlapPage,
				Requests:    metrics.Requests,
				Failure:     kind,
				Queue:       metrics.Queue,
				HTTP:        metrics.HTTP,
				FailedQueue: metrics.FailedQueue,
				FailedHTTP:  metrics.FailedHTTP,
				Cause:       err,
			}
		}
		valid = valid && i < len(cache.Pages) && cache.Pages[i].Path == path
		var headers map[string]string
		if valid {
			headers = map[string]string{"If-None-Match": cache.Pages[i].ETag}
		}
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, headers)
		if err == nil && status == http.StatusNotModified && !valid {
			status, header, data, err = c.doRaw(ctx, http.MethodGet, path, nil, nil)
		}
		if err != nil {
			return fail(err, "", 0)
		}
		next, err := pullNext(header)
		if err != nil {
			return fail(err, PullFailureInvalidPage, 0)
		}
		page := PullsPage{Path: path, Next: next, ETag: header.Get("ETag")}
		switch status {
		case http.StatusNotModified:
			if !valid {
				return fail(fmt.Errorf("GitHub returned 304 for uncached pulls page %d", pageNum), PullFailureInvalidPage, 0)
			}
			cached := cache.Pages[i]
			if cached.RepoID != 0 && !chain.bind(cached.RepoID) {
				return fail(errors.New("cached pull repository changed"), PullFailureInvalidPage, 0)
			}
			if len(header.Values("Link")) == 0 {
				page.Next = cached.Next
			}
			if page.ETag == "" {
				page.ETag = cached.ETag
			}
			page.Pulls = append([]Pull{}, cached.Pulls...)
		case http.StatusOK:
			var payload []pullPayload
			if err := json.Unmarshal(data, &payload); err != nil {
				return fail(fmt.Errorf("decode GitHub response: %w", err), PullFailureInvalidPage, 0)
			}
			if payload == nil {
				return fail(errors.New("invalid null pull page"), PullFailureInvalidPage, 0)
			}
			page.Pulls = make([]Pull, len(payload))
			for j, item := range payload {
				base := item.Base.Repo
				if (base.FullName != "" && !strings.EqualFold(base.FullName, owner+"/"+repo)) ||
					(base.ID != 0 && !chain.bind(base.ID)) {
					return fail(fmt.Errorf("unexpected pull repository on page %d", pageNum), PullFailureInvalidPage, 0)
				}
				page.Pulls[j] = pullFromPayload(item)
				if page.Pulls[j].Number <= 0 || page.Pulls[j].State != "open" {
					return fail(fmt.Errorf("invalid pull on page %d", pageNum), PullFailureInvalidPage, 0)
				}
			}
		default:
			return fail(parseAPIError(http.MethodGet, path, status, header, data, c.currentToken()), "", 0)
		}
		if err := c.checkPullNext(first, page.Next, i+2, &chain); err != nil {
			return fail(err, PullFailureInvalidPage, 0)
		}
		page.RepoID = chain.id
		for _, pull := range page.Pulls {
			// Preserve malformed duplicates in the raw pages for ValidRows.
			// Only usable observations participate in overlap detection.
			if !pull.ValidOpen() {
				incomplete = append(incomplete, pull.Number)
				continue
			}
			fresh, prevPage, err := chain.add(pull, pageNum)
			if err != nil {
				return fail(err, PullFailureOverlap, prevPage)
			}
			if fresh {
				pulls = append(pulls, pull)
			}
		}
		if page.Next == "" {
			for _, number := range incomplete {
				if _, ok := chain.pages[number]; !ok {
					return fail(fmt.Errorf("invalid open pull %d", number), PullFailureInvalidPage, 0)
				}
			}
		}
		updated.Pages = append(updated.Pages, page)
		metrics.Pages++
		path = page.Next
	}
	return pulls, updated, nil
}
