package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
)

type Client struct {
	Scheduler   *ReadScheduler
	readLife    context.Context
	cancelReads context.CancelFunc
	BaseURL     string
	Token       string
	HTTP        *http.Client
	TokenFunc   func(ctx context.Context) (string, error)
	User        string

	identityMu       sync.Mutex
	verifiedLogin    string
	verifiedToken    string
	identityVerified bool
	viewer           Identity
	viewerToken      string
	viewerDate       time.Time
	viewerReceived   time.Time

	mu            sync.Mutex
	rateRemaining int
	activeReads   int
	rateReset     time.Time
	rateOK        bool

	affiliatedMu         sync.Mutex
	affiliated           RepoSource
	affiliatedLogin      string
	affiliatedGeneration uint64
	affiliatedTk         string
}

type APIErrorDetail struct {
	Resource string `json:"resource,omitempty"`
	Field    string `json:"field,omitempty"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type APIError struct {
	Method       string
	Path         string
	Status       int
	Message      string
	Errors       []APIErrorDetail
	RawErrors    []string
	RetryAfter   time.Duration
	retryAt      time.Time
	RateLimited  bool
	localReserve bool
	ResetAt      time.Time
}

func (e *APIError) Error() string {
	return fmt.Sprintf("GitHub %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

func isAPIError(err error) bool {
	var api *APIError
	return errors.As(err, &api)
}

func (e *APIError) Transient() bool {
	return e.Status >= 500 || e.RateLimited
}

type ReviewNotSentError struct{ Err error }

func (e *ReviewNotSentError) Error() string { return e.Err.Error() }
func (e *ReviewNotSentError) Unwrap() error { return e.Err }

type PR struct {
	ReviewersKnown     bool
	RequestedReviewers []string
	BaseRepo           string
	Number             int
	Title              string
	Body               string
	Author             string
	AuthorID           int64
	AuthorAssociation  string
	State              string
	Draft              bool
	Locked             bool
	HTMLURL            string
	HeadSHA            string
	BaseSHA            string
	BaseRef            string
	Mergeable          *bool
	MergeableState     string
}

// Matches requires the target repository, never the fork that supplied the head.
// Older fixtures and GitHub-compatible responses may only supply html_url.
func (pr PR) Matches(owner, repo string, number int) bool {
	if pr.Number != number || number <= 0 {
		return false
	}
	fullName := owner + "/" + repo
	if pr.BaseRepo != "" {
		return strings.EqualFold(pr.BaseRepo, fullName)
	}
	return strings.EqualFold(pr.HTMLURL, fmt.Sprintf("https://github.com/%s/pull/%d", fullName, number))
}

func (pr PR) Pull() Pull {
	return Pull{
		Number: pr.Number, Title: pr.Title, Author: pr.Author, AuthorAssociation: pr.AuthorAssociation,
		State: pr.State, HTMLURL: pr.HTMLURL, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, BaseSHA: pr.BaseSHA,
		Draft: pr.Draft, Locked: pr.Locked,
		ReviewersKnown: pr.ReviewersKnown, RequestedReviewers: pr.RequestedReviewers,
	}
}

type ReviewComment struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`
	Side      string `json:"side"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
}

type ReviewRequest struct {
	CommitID string
	Body     string
	Comments []ReviewComment
}

type ReviewResult struct {
	User        Identity  `json:"user"`
	ID          int64     `json:"id"`
	HTMLURL     string    `json:"html_url"`
	SubmittedAt time.Time `json:"submitted_at"`
}

type PullReview struct {
	ID          int64     `json:"id"`
	NodeID      string    `json:"node_id"`
	HTMLURL     string    `json:"html_url"`
	Body        string    `json:"body"`
	CommitID    string    `json:"commit_id"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`
	User        Identity  `json:"user"`
}

func resolveToken(ctx context.Context) (string, error) {
	token, _, err := ResolveDefaultToken(ctx)
	return token, err
}

var ghAuthToken = func(ctx context.Context, user string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
	proc.HideWindow(cmd)
	out, err := perf.Output(ctx, cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func resolveTokenForUser(ctx context.Context, user string) (string, error) {
	token, _, err := ResolveTokenForUser(ctx, user)
	return token, err
}

// GitHub answers requests for renamed users, organizations and repositories
// with a 301 to the new name, and silently following it would return data
// about a different resource than the one asked for.
var noRedirectClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func NewClientFor(ctx context.Context, user string) (*Client, error) {
	user = strings.TrimSpace(user)
	resolve := resolveToken
	if user != "" {
		resolve = func(ctx context.Context) (string, error) { return resolveTokenForUser(ctx, user) }
	}
	token, err := resolve(ctx)
	if err != nil {
		return nil, err
	}
	return &Client{BaseURL: "https://api.github.com", Token: token, HTTP: noRedirectClient, TokenFunc: resolve, User: user}, nil
}

func NewClient(ctx context.Context) (*Client, error) {
	return NewClientFor(ctx, "")
}

func (c *Client) VerifyIdentity(ctx context.Context) (string, error) {
	if c.User == "" {
		return c.CurrentUser(ctx)
	}
	c.identityMu.Lock()
	if c.identityVerified && c.verifiedToken == c.currentToken() {
		login := c.verifiedLogin
		c.identityMu.Unlock()
		return login, nil
	}
	c.identityMu.Unlock()
	var login string
	var err error
	verifiedWith := ""
	for attempt := 0; ; attempt++ {
		before := c.currentToken()
		login, err = c.CurrentUser(ctx)
		if err != nil {
			return "", err
		}
		if c.currentToken() == before {
			verifiedWith = before
			break
		}
		if attempt >= 2 {
			return "", fmt.Errorf("GitHub token keeps changing during identity verification; refusing to bind the login to an unknown token")
		}
	}
	if !strings.EqualFold(login, c.User) {
		return "", fmt.Errorf("GitHub identity is %q, but github.user is %q; refusing to write as the wrong account", login, c.User)
	}
	c.identityMu.Lock()
	c.verifiedLogin = login
	c.verifiedToken = verifiedWith
	c.identityVerified = true
	c.identityMu.Unlock()
	return login, nil
}

func (c *Client) verifyWriteIdentity(ctx context.Context, method, path string, body []byte) error {
	if c.User == "" || !writeRequest(method, path, body) {
		return nil
	}
	_, err := c.VerifyIdentity(ctx)
	return err
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return noRedirectClient
}

func (c *Client) RateLimit() (remaining int, reset time.Time, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rateRemaining, c.rateReset, c.rateOK
}

func (c *Client) recordRateLimit(header http.Header) {
	if resource := header.Get("X-RateLimit-Resource"); resource != "" && !strings.EqualFold(resource, "core") {
		return
	}
	remainingText := header.Get("X-RateLimit-Remaining")
	if remainingText == "" {
		return
	}
	remaining, err := strconv.Atoi(remainingText)
	if err != nil {
		return
	}
	reset := quotaReset(header.Get("X-RateLimit-Reset"))
	c.mu.Lock()
	if c.rateOK && reset.Equal(c.rateReset) && !reset.IsZero() && remaining > c.rateRemaining {
		c.mu.Unlock()
		return
	}
	c.rateRemaining = remaining
	c.rateReset = reset
	c.rateOK = true
	c.mu.Unlock()
}

func (c *Client) currentToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Token
}

func (c *Client) CurrentToken() string {
	return c.currentToken()
}

func (c *Client) setToken(token string) {
	c.mu.Lock()
	if c.Token != token {
		c.rateOK = false
		if c.cancelReads != nil && c.readLife.Err() == nil {
			c.cancelReads()
			c.readLife, c.cancelReads = context.WithCancel(context.Background())
		}
	}
	c.Token = token
	c.mu.Unlock()
}

func (c *Client) requestURL(path string) (string, string, error) {
	baseText := strings.TrimSuffix(c.BaseURL, "/")
	if baseText == "" {
		return "", "", fmt.Errorf("GitHub base URL is empty")
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		u, err := url.Parse(path)
		if err != nil {
			return "", "", err
		}
		base, err := url.Parse(baseText)
		if err != nil {
			return "", "", err
		}
		if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
			return "", "", fmt.Errorf("refusing GitHub pagination URL for a different host: %s", u.Redacted())
		}
		return path, u.EscapedPath(), nil
	}
	return baseText + path, path, nil
}

func loopbackHost(host string) bool {
	return strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
}

func writeRequest(method, path string, body []byte) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return false
	}
	if method == http.MethodPost && strings.EqualFold(path, "/graphql") {
		var payload struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(body, &payload); err == nil {
			return graphQLWrites(payload.Query)
		}
	}
	return true
}

func graphQLWrites(query string) bool {
	var b strings.Builder
	i := 0
	for i < len(query) {
		c := query[i]
		switch c {
		case '#':
			// GraphQL line terminators are LF, CR and CRLF; a comment ends
			// at any of them, so a lone CR must not swallow the rest.
			for i < len(query) && query[i] != '\n' && query[i] != '\r' {
				i++
			}
		case '"':
			if strings.HasPrefix(query[i:], `"""`) {
				end := strings.Index(query[i+3:], `"""`)
				if end < 0 {
					i = len(query)
				} else {
					i += 3 + end + 3
				}
			} else {
				i++
				for i < len(query) && query[i] != '"' {
					if query[i] == '\\' {
						i++
					}
					i++
				}
				if i < len(query) {
					i++
				}
			}
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
			i++
		}
	}
	stripped := b.String()
	for i := 0; i < len(stripped); {
		j := strings.Index(stripped[i:], "mutation")
		if j < 0 {
			return false
		}
		start := i + j
		end := start + len("mutation")
		before := start == 0 || !graphQLIdentChar(stripped[start-1])
		after := end >= len(stripped) || !graphQLIdentChar(stripped[end])
		if before && after {
			return true
		}
		i = end
	}
	return false
}

func graphQLIdentChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func checkWriteGuard(method, path string, body []byte, host string) error {
	if !writeRequest(method, path, body) || loopbackHost(host) {
		return nil
	}
	restricted := strings.TrimSpace(os.Getenv("MARGO_E2E_REPO"))
	if restricted == "" {
		return nil
	}
	prefix := "/repos/" + restricted + "/"
	if strings.HasPrefix(strings.ToLower(path), strings.ToLower(prefix)) {
		return nil
	}
	return fmt.Errorf("refusing GitHub write to %s: MARGO_E2E_REPO restricts writes to %s", path, restricted)
}

func parseAPIError(method, path string, status int, header http.Header, data []byte, token string) *APIError {
	return parseAPIErrorAt(method, path, status, header, data, token, time.Now())
}

func parseAPIErrorAt(method, path string, status int, header http.Header, data []byte, token string, now time.Time) *APIError {
	var payload struct {
		Message string          `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	message := ""
	if err := json.Unmarshal(data, &payload); err == nil {
		if payload.Message != "" {
			message = payload.Message
		}
		if len(payload.Errors) > 0 && string(payload.Errors) != "null" {
			message += ": " + string(payload.Errors)
		}
	}
	if message == "" {
		message = http.StatusText(status)
	}
	if u, err := url.Parse(path); err == nil {
		path = u.EscapedPath()
	} else {
		path = "[redacted]"
	}
	if strings.Contains(strings.ToLower(message), "authorization") {
		message = http.StatusText(status)
	}
	if token != "" {
		path = strings.ReplaceAll(path, token, "[redacted]")
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	redactDetail := func(s string) string {
		if strings.Contains(strings.ToLower(s), "authorization") {
			return http.StatusText(status)
		}
		if token != "" {
			s = strings.ReplaceAll(s, token, "[redacted]")
		}
		return s
	}
	var parsedErrors []APIErrorDetail
	var rawErrors []string
	if len(payload.Errors) > 0 && string(payload.Errors) != "null" {
		var items []json.RawMessage
		if err := json.Unmarshal(payload.Errors, &items); err == nil {
			for _, rawItem := range items {
				var text string
				if err := json.Unmarshal(rawItem, &text); err == nil {
					rawErrors = append(rawErrors, redactDetail(text))
					continue
				}
				var detail APIErrorDetail
				if err := json.Unmarshal(rawItem, &detail); err == nil &&
					(detail.Resource != "" || detail.Field != "" || detail.Code != "" || detail.Message != "" || detail.Detail != "") {
					detail.Resource = redactDetail(detail.Resource)
					detail.Field = redactDetail(detail.Field)
					detail.Code = redactDetail(detail.Code)
					detail.Message = redactDetail(detail.Message)
					detail.Detail = redactDetail(detail.Detail)
					parsedErrors = append(parsedErrors, detail)
				}
			}
		}
	}
	apiErr := &APIError{Method: method, Path: path, Status: status, Message: message, Errors: parsedErrors, RawErrors: rawErrors}
	apiErr.RetryAfter = retryDelay(header.Get("Retry-After"), now)
	if apiErr.RetryAfter > 0 {
		apiErr.retryAt = now.Add(apiErr.RetryAfter)
	}
	quotaExhausted := strings.TrimSpace(header.Get("X-RateLimit-Remaining")) == "0"
	if quotaExhausted {
		apiErr.ResetAt = quotaReset(header.Get("X-RateLimit-Reset"))
	}
	reason := strings.ToLower(payload.Message)
	apiErr.RateLimited = status == http.StatusTooManyRequests || (status == http.StatusForbidden &&
		(quotaExhausted || apiErr.RetryAfter > 0 ||
			strings.Contains(reason, "secondary rate limit") || strings.Contains(reason, "rate limit exceeded") ||
			strings.Contains(reason, "abuse detection mechanism")))
	return apiErr
}

func (c *Client) doRaw(ctx context.Context, method, path string, payload any, headers map[string]string) (int, http.Header, []byte, error) {
	return c.doRawTracked(ctx, method, path, payload, headers, nil)
}

func (c *Client) doRawTracked(ctx context.Context, method, path string, payload any, headers map[string]string, attempted *bool) (status int, header http.Header, data []byte, err error) {
	fullURL, displayPath, err := c.requestURL(path)
	if err != nil {
		return 0, nil, nil, err
	}
	var body []byte
	if payload != nil {
		body, err = json.Marshal(payload)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	requestHost := ""
	if parsed, err := url.Parse(fullURL); err == nil {
		requestHost = parsed.Hostname()
	}
	if err := checkWriteGuard(method, displayPath, body, requestHost); err != nil {
		return 0, nil, nil, err
	}
	listing, pullPage := ctx.Value(pullPageKey{}).(pullListing)
	if pullPage {
		// Numeric pagination URLs belong to the original repository admission key.
		displayPath = listing.first
		if listing.attempt != nil {
			*listing.attempt = pullAttemptState{}
		}
	}
	var record func(error)
	var admitted bool
	read := !writeRequest(method, displayPath, body)
	limits, limited := ctx.Value(limitsKey{}).(readLimits)
	parent := ctx
	if read {
		defer func() {
			if err != nil {
				if pullPage && listing.attempt != nil && !listing.attempt.observed {
					listing.attempt.observe(parent, nil, err)
				}
				if !admitted && parent.Value(checksBudgetKey{}) != nil && errors.Is(err, context.DeadlineExceeded) {
					err = errors.Join(ErrReadHeld, err)
				}
				err = classifyRead(parent, displayPath, err)
			}
			if record != nil {
				record(err)
			}
		}()
		if err := ctx.Err(); err != nil {
			return 0, nil, nil, err
		}
		if limited && c.Scheduler == nil {
			if method == http.MethodGet {
				if err := c.reserveRead(limits.now()); err != nil {
					return 0, nil, nil, err
				}
				defer c.finishRead()
			}
		}
	}
	if err := c.verifyWriteIdentity(ctx, method, displayPath, body); err != nil {
		return 0, nil, nil, err
	}
	token := ""
	if !read && c.User != "" {
		for verify := 0; verify < 3; verify++ {
			token = c.currentToken()
			c.identityMu.Lock()
			bound := c.identityVerified && c.verifiedToken == token
			c.identityMu.Unlock()
			if bound {
				break
			}
			c.identityMu.Lock()
			c.identityVerified = false
			c.identityMu.Unlock()
			if _, err := c.VerifyIdentity(ctx); err != nil {
				return 0, nil, nil, err
			}
		}
		c.identityMu.Lock()
		bound := c.identityVerified && c.verifiedToken == token
		c.identityMu.Unlock()
		if !bound {
			return 0, nil, nil, fmt.Errorf("GitHub identity for the current token keeps changing; refusing to write")
		}
	} else {
		token = c.currentToken()
	}
	if bound, ok := ctx.Value(readBindingKey{}).(*ReadBinding); ok && read && (bound.client != c || bound.life.Err() != nil) {
		return 0, nil, nil, ErrReadHeld
	}
	if bound, ok := ctx.Value(writeCredential{}).(string); ok && !read && token != bound {
		return 0, nil, nil, errors.New("GitHub identity changed before write")
	}
	if err := checkPublicationCredential(ctx, token); err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "margo")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	var gotConn atomic.Bool
	if attempted != nil {
		*attempted = true
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
		}))
	}
	var release func(int, http.Header, []byte) *APIError
	resource := "core"
	if method == http.MethodPost && strings.EqualFold(displayPath, "/graphql") {
		resource = "graphql"
	}
	admit, _ := ctx.Value(readAdmissionKey{}).(readAdmission)
	host := strings.ToLower(req.URL.Host)
	var identity string
	if read && (c.Scheduler != nil || admit != nil) {
		identity = c.Scheduler.identity(host, c.User, token)
	}
	metrics := listing.metrics
	var queued time.Time
	if metrics != nil && (c.Scheduler != nil || admit != nil) {
		queued = time.Now()
		defer func() {
			if !queued.IsZero() {
				metrics.Queue += time.Since(queued)
			}
		}()
	}
	if read && c.Scheduler != nil {
		release, err = c.Scheduler.acquire(ctx, c.readLifetime(token), host, identity, resource)
		if err != nil {
			var api *APIError
			if errors.As(err, &api) {
				api.Method, api.Path = method, readOperation(displayPath)
				if (admit != nil || ctx.Value(checksBudgetKey{}) != nil) && api.RateLimited {
					err = errors.Join(ErrReadHeld, err)
				}
			}
			return 0, nil, nil, err
		}
	}
	if read && admit != nil {
		finish, denied := admit(ctx, host, identity, readRepo(displayPath, body), readOperation(displayPath))
		if denied != nil {
			if release != nil {
				_ = release(0, nil, nil)
			}
			return 0, nil, nil, denied
		}
		record = finish
	}
	admitted = true
	if budget, ok := ctx.Value(checksBudgetKey{}).(*checksBudget); read && ok && budget.ctx == nil {
		budget.ctx, budget.cancel = context.WithTimeout(ctx, budget.timeout)
		if budget.started != nil {
			budget.started()
		}
		ctx = budget.ctx
		req = req.WithContext(ctx)
	}
	if !queued.IsZero() {
		metrics.Queue += time.Since(queued)
		queued = time.Time{}
	}
	if pullPage && (!limited || limits.timeout > 30*time.Second) {
		limits.timeout = 30 * time.Second
	}
	if read && (limited || pullPage) {
		var cancel context.CancelFunc
		if pullPage {
			ctx, cancel = context.WithTimeoutCause(ctx, limits.timeout, errPullPageTimeout)
			pageCtx := ctx
			defer func() {
				if err != nil && listing.attempt != nil {
					listing.attempt.observe(parent, pageCtx, err)
				}
				cancel()
			}()
		} else {
			ctx, cancel = context.WithTimeout(ctx, limits.timeout)
			defer cancel()
		}
		req = req.WithContext(ctx)
	}
	probe, _ := ctx.Value(prAttemptKey{}).(*bool)
	if (pullPage || probe != nil) && ctx.Err() != nil {
		if release != nil {
			_ = release(0, nil, nil)
		}
		return 0, nil, nil, ctx.Err()
	}
	if probe != nil {
		*probe = true
	}
	var sent time.Time
	if metrics != nil {
		sent = time.Now()
		metrics.Requests++
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if metrics != nil {
			metrics.HTTP += time.Since(sent)
		}
		if release != nil {
			_ = release(0, nil, nil)
		}
		var opErr *net.OpError
		var dnsErr *net.DNSError
		if attempted != nil && !gotConn.Load() && ((errors.As(err, &opErr) && opErr.Op == "dial") || errors.As(err, &dnsErr)) {
			*attempted = false
		}
		return 0, nil, nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	header = resp.Header.Clone()
	status = resp.StatusCode
	_ = resp.Body.Close()
	if metrics != nil {
		metrics.HTTP += time.Since(sent)
	}
	if !read && c.Scheduler != nil {
		c.Scheduler.observeWrite(req.URL.Host, c.Scheduler.identity(req.URL.Host, c.User, token), resource, status, header, data)
	}
	if release != nil {
		if rate := release(status, header, data); rate != nil {
			rate.Method, rate.Path = method, readOperation(displayPath)
			return status, header, data, rate
		}
	}
	if readErr != nil {
		return status, header, data, readErr
	}
	if len(data) > 4<<20 {
		return status, header, nil, fmt.Errorf("GitHub %s %s: %w", method, path, ErrResponseTooLarge)
	}
	if resource == "core" {
		c.recordRateLimit(header)
	}
	if (read && status >= 300 && (method != http.MethodGet || status != http.StatusNotModified)) || status == http.StatusUnauthorized {
		now := readTime(ctx)
		api := parseAPIErrorAt(method, path, status, header, data, token, now)
		err = api
		if c.Scheduler == nil && limited && method == http.MethodGet && api.RateLimited && api.RetryAfter > 0 {
			reset := api.RetryNotBefore(now)
			c.mu.Lock()
			if !c.rateOK || c.rateRemaining > 10 || reset.After(c.rateReset) {
				c.rateRemaining = 0
				c.rateOK = true
				c.rateReset = reset
			}
			c.mu.Unlock()
		}
	}
	// Refresh for the next explicit call. Never replay the rejected request.
	if status == http.StatusUnauthorized && c.TokenFunc != nil {
		newToken, tokenErr := c.TokenFunc(ctx)
		if tokenErr == nil {
			newToken = strings.TrimSpace(newToken)
		}
		if tokenErr == nil && newToken != "" && newToken != token {
			c.setToken(newToken)
			gitx.InvalidateCloneTokenCache()
			c.identityMu.Lock()
			c.identityVerified = false
			c.verifiedLogin = ""
			c.verifiedToken = ""
			c.identityMu.Unlock()
		}
	}
	return status, header, data, err
}

// ErrResponseDecode marks a successful HTTP response with an unusable body.
var ErrResponseDecode = errors.New("decode GitHub response")

// ErrResponseTooLarge marks a GitHub HTTP response body exceeding the 4 MiB limit.
var ErrResponseTooLarge = errors.New("response larger than 4 MiB")

func (c *Client) do(ctx context.Context, method, path string, payload any, out any) error {
	return c.doWithDate(ctx, method, path, payload, out, nil)
}

func (c *Client) doWithDate(ctx context.Context, method, path string, payload any, out any, date *time.Time) error {
	status, header, data, err := c.doRaw(ctx, method, path, payload, nil)
	if err != nil {
		if status == http.StatusOK && out != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrReadHeld) {
			return fmt.Errorf("%w: %w", ErrResponseDecode, err)
		}
		return err
	}
	if date != nil {
		*date, _ = http.ParseTime(header.Get("Date"))
	}
	if status < 200 || status >= 300 {
		return parseAPIError(method, path, status, header, data, c.currentToken())
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: %w", ErrResponseDecode, err)
	}
	return nil
}

type prAttemptKey struct{}

// ProbePR reports whether GetPR reached HTTP dispatch. In-flight timeouts
// count as attempts, but explicit cancellation does not.
func (c *Client) ProbePR(ctx context.Context, owner, repo string, number int) (PR, error, bool) {
	var attempted bool
	pr, err := c.GetPR(context.WithValue(ctx, prAttemptKey{}, &attempted), owner, repo, number)
	return pr, err, attempted && !errors.Is(err, context.Canceled)
}

func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (PR, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var payload struct {
		RequestedReviewers []reviewerPayload `json:"requested_reviewers"`
		Number             int               `json:"number"`
		Title              string            `json:"title"`
		Body               string            `json:"body"`
		State              string            `json:"state"`
		Draft              bool              `json:"draft"`
		Locked             bool              `json:"locked"`
		Mergeable          *bool             `json:"mergeable"`
		MergeableState     string            `json:"mergeable_state"`
		HTMLURL            string            `json:"html_url"`
		AuthorAssociation  string            `json:"author_association"`
		User               struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return PR{}, err
	}
	return PR{
		ReviewersKnown:     payload.RequestedReviewers != nil,
		RequestedReviewers: reviewerLogins(payload.RequestedReviewers), BaseRepo: payload.Base.Repo.FullName,
		Number:            payload.Number,
		Title:             payload.Title,
		Body:              payload.Body,
		Author:            payload.User.Login,
		AuthorID:          payload.User.ID,
		AuthorAssociation: payload.AuthorAssociation,
		State:             payload.State,
		Draft:             payload.Draft,
		Locked:            payload.Locked,
		HTMLURL:           payload.HTMLURL,
		HeadSHA:           payload.Head.SHA,
		BaseSHA:           payload.Base.SHA,
		BaseRef:           payload.Base.Ref,
		Mergeable:         payload.Mergeable,
		MergeableState:    payload.MergeableState,
	}, nil
}

func (c *Client) CreateReview(ctx context.Context, owner, repo string, number int, review ReviewRequest) (ReviewResult, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), number)
	comments := review.Comments
	if comments == nil {
		comments = []ReviewComment{}
	}
	payload := struct {
		CommitID string          `json:"commit_id"`
		Body     string          `json:"body"`
		Event    string          `json:"event"`
		Comments []ReviewComment `json:"comments"`
	}{
		CommitID: review.CommitID,
		Body:     review.Body,
		Event:    "COMMENT",
		Comments: comments,
	}
	attempted := false
	status, header, data, err := c.doRawTracked(ctx, http.MethodPost, path, payload, nil, &attempted)
	if err != nil {
		if !attempted {
			err = &ReviewNotSentError{Err: err}
		} else if status >= 300 && status < 500 && !isAPIError(err) {
			err = fmt.Errorf("%w: reading response body: %w", parseAPIError(http.MethodPost, path, status, header, data, c.currentToken()), err)
		}
		return ReviewResult{}, err
	}
	if status < 200 || status >= 300 {
		return ReviewResult{}, parseAPIError(http.MethodPost, path, status, header, data, c.currentToken())
	}
	var result ReviewResult
	if err := json.Unmarshal(data, &result); err != nil {
		return ReviewResult{}, fmt.Errorf("decode GitHub response: %w", err)
	}
	return result, nil
}

func (c *Client) listReviewsPage(ctx context.Context, path string) ([]PullReview, error) {
	var reviews []PullReview
	for path != "" {
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		var page []PullReview
		if err := json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("decode GitHub response: %w", err)
		}
		reviews = append(reviews, page...)
		path = linkNext(header)
	}
	return reviews, nil
}

func (c *Client) ListReviews(ctx context.Context, owner, repo string, number int) ([]PullReview, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), number)
	var lastErr error
	for i, perPage := range adaptiveCommentPageSizes {
		path := fmt.Sprintf("%s?per_page=%d", basePath, perPage)
		reviews, err := c.listReviewsPage(ctx, path)
		if err == nil {
			return reviews, nil
		}
		lastErr = err
		if !errors.Is(err, ErrResponseTooLarge) || ctx.Err() != nil || i == len(adaptiveCommentPageSizes)-1 {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *Client) DeletePendingReview(ctx context.Context, owner, repo string, number int, reviewID int64) error {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d", url.PathEscape(owner), url.PathEscape(repo), number, reviewID)
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

func (c *Client) ReviewAuthoredByViewer(ctx context.Context, nodeID string) (bool, error) {
	if nodeID == "" {
		return false, fmt.Errorf("GitHub review is missing its node ID")
	}
	payload := struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}{
		Query:     `query($id:ID!){node(id:$id){... on PullRequestReview{viewerDidAuthor}}}`,
		Variables: map[string]string{"id": nodeID},
	}
	var response struct {
		Data struct {
			Node struct {
				ViewerDidAuthor *bool `json:"viewerDidAuthor"`
			} `json:"node"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, "/graphql", payload, &response); err != nil {
		return false, err
	}
	if len(response.Errors) > 0 {
		return false, fmt.Errorf("GitHub GraphQL: %s", response.Errors[0].Message)
	}
	if response.Data.Node.ViewerDidAuthor == nil {
		return false, fmt.Errorf("GitHub did not return review authorship")
	}
	return *response.Data.Node.ViewerDidAuthor, nil
}

var issueRefPattern = regexp.MustCompile(`(?i)(?:https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/(?:issues|pull)/([0-9]+)\b|([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)#([0-9]+)\b|#([0-9]+)\b)`)

func stripCodeSpans(body string) string {
	var out strings.Builder
	inFence := false
	for _, line := range strings.SplitAfter(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			out.WriteString("\n")
			continue
		}
		if inFence || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			out.WriteString("\n")
			continue
		}
		out.WriteString(line)
	}
	return inlineCodePattern.ReplaceAllString(out.String(), " ")
}

var inlineCodePattern = regexp.MustCompile("`+[^`]*`+")

var githubRefLink = regexp.MustCompile(`(?i)\[[^\]\n]*\]\((https://github\.com/[^/\s]+/[^/\s]+/(?:issues|pull)/[0-9]+)[^\s)]*\)`)

// Match explicit requirement/closing intent keywords only, keeping weaker
// background references ("See", "Ref", "Related", "相关", "关联") as "mention"
// so they remain readable via read_discussion without crowding out explicit
// closing references in the 12-item discovery cap or diluting L2 body budgets.
// Chinese keywords require a left boundary (start of prefix, whitespace, or
// punctuation/Markdown delimiter) so negated compounds like "不相关", "未解决",
// "非需求", or "已关闭" are never promoted to "requirement".
var requirementKeyword = regexp.MustCompile(`(?i)(?:\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?|part\s+of|tracks?|implements?|addresses?)\b(?:[ \t]+issue)?[ \t]*[*_]*(?:[:：][ \t]*|[ \t]+)|(?:^|[\s,，。；;、：:(\[（【/*_\-|>])(?:(?:关联|相关)?需求|修复|解决|关闭|对应|跟踪)(?:[ \t]*issue)?[ \t]*[*_]*[:：]?[ \t]*)$`)

var requirementListSeparator = regexp.MustCompile(`(?i)^[ \t]*[*_]*(?:[,，、][ \t]*(?:(?:and|和|&)[ \t]*)?|(?:and|和|&)[ \t]*)[*_]*[ \t]*$`)

func bodyIssueRefs(body, owner, repo string, self int) []IssueRef {
	body = githubRefLink.ReplaceAllString(stripCodeSpans(body), "$1")
	matches := issueRefPattern.FindAllStringSubmatchIndex(body, -1)
	var out []IssueRef
	previous := 0
	lastWasReq := false
	for _, m := range matches {
		prefix := body[previous:m[0]]
		previous = m[1]
		numberText := ""
		sameRepo := false
		switch {
		case m[2] >= 0:
			sameRepo = strings.EqualFold(body[m[2]:m[3]], owner) && strings.EqualFold(body[m[4]:m[5]], repo)
			numberText = body[m[6]:m[7]]
		case m[8] >= 0:
			sameRepo = strings.EqualFold(body[m[8]:m[9]], owner) && strings.EqualFold(body[m[10]:m[11]], repo)
			numberText = body[m[12]:m[13]]
		case m[14] >= 0:
			if m[0] > 0 {
				prev := body[m[0]-1]
				if prev >= 'a' && prev <= 'z' || prev >= 'A' && prev <= 'Z' || prev >= '0' && prev <= '9' || prev == '&' || prev == '/' {
					lastWasReq = false
					continue
				}
			}
			sameRepo = true
			numberText = body[m[14]:m[15]]
			if len(numberText) > 1 && numberText[0] == '0' {
				lastWasReq = false
				continue
			}
		}
		if !sameRepo {
			lastWasReq = false
			continue
		}
		n, err := parsePositiveInt(numberText)
		if err != nil || n == self {
			lastWasReq = false
			continue
		}
		relation := "mention"
		if m[2] >= 0 && strings.EqualFold(body[m[5]+1:m[6]-1], "pull") {
			relation = "related PR"
		} else if requirementKeyword.MatchString(prefix) || (lastWasReq && requirementListSeparator.MatchString(prefix)) {
			relation = "requirement"
		}
		lastWasReq = relation == "requirement"
		out = append(out, IssueRef{Number: n, Relation: relation, Source: "body"})
	}
	return out
}

func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	escapedOwner := url.PathEscape(owner)
	escapedRepo := url.PathEscape(repo)
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", escapedOwner, escapedRepo, number)
	var payload struct {
		Number       int       `json:"number"`
		Title        string    `json:"title"`
		Body         string    `json:"body"`
		State        string    `json:"state"`
		CreatedAt    string    `json:"created_at"`
		UpdatedAt    string    `json:"updated_at"`
		CommentCount *int      `json:"comments"`
		PullRequest  *struct{} `json:"pull_request"`
		User         struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return Issue{}, err
	}
	if payload.Number != number {
		return Issue{}, fmt.Errorf("GitHub returned issue #%d for #%d", payload.Number, number)
	}
	issue := Issue{
		Number: payload.Number, Title: payload.Title, Body: payload.Body, State: payload.State,
		Author: payload.User.Login, IsPR: payload.PullRequest != nil, CommentCount: -1,
		CreatedAt: payload.CreatedAt, UpdatedAt: payload.UpdatedAt,
	}
	if payload.CommentCount != nil {
		issue.CommentCount = *payload.CommentCount
	}
	if issue.IsPR || issue.CommentCount == 0 {
		return issue, nil
	}
	const limit = 5
	page := 1
	if issue.CommentCount > 0 {
		page += (issue.CommentCount - 1) / limit
	}
	// The final page may contain fewer than five comments.
	for last := page; page > 0 && page >= last-1 && len(issue.Comments) < limit; page-- {
		var comments []struct {
			Body string
			User struct{ Login string }
		}
		commentsPath := fmt.Sprintf("%s/comments?per_page=%d&page=%d", path, limit, page)
		if err := c.do(ctx, http.MethodGet, commentsPath, nil, &comments); err != nil {
			issue.DiscussionError = IssueReadError(err)
			break
		}
		start := max(0, len(comments)+len(issue.Comments)-limit)
		var earlier []IssueComment
		for _, comment := range comments[start:] {
			earlier = append(earlier, IssueComment{Author: comment.User.Login, Body: comment.Body})
		}
		issue.Comments = append(earlier, issue.Comments...)
	}
	return issue, nil
}

type Issue struct {
	Number          int
	Title           string
	State           string
	Author          string
	Body            string
	CreatedAt       string
	UpdatedAt       string
	Comments        []IssueComment
	IsPR            bool
	CommentCount    int // -1 when GitHub omitted the count.
	DiscussionError string
}

type IssueComment struct {
	Author string
	Body   string
}

type DiscussionComment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt string
	UpdatedAt string
}

// DiscussionPage reads one page of up to 20 issue or pull request comments.
func (c *Client) DiscussionPage(ctx context.Context, owner, repo string, number, page int) ([]DiscussionComment, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=20&page=%d", url.PathEscape(owner), url.PathEscape(repo), number, page)
	var payload []struct {
		ID        int64
		User      struct{ Login string }
		Body      string
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return nil, err
	}
	if payload == nil || len(payload) > 20 {
		return nil, fmt.Errorf("invalid GitHub discussion page")
	}
	comments := make([]DiscussionComment, len(payload))
	for i, item := range payload {
		comments[i] = DiscussionComment{
			ID: item.ID, Author: item.User.Login, Body: item.Body,
			CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
		}
	}
	return comments, nil
}

type Pull struct {
	Number             int       `json:"number"`
	Title              string    `json:"title"`
	Author             string    `json:"author"`
	AuthorAssociation  string    `json:"author_association"`
	State              string    `json:"state"`
	HTMLURL            string    `json:"html_url"`
	HeadSHA            string    `json:"head_sha"`
	BaseRef            string    `json:"base_ref"`
	BaseSHA            string    `json:"base_sha"`
	Draft              bool      `json:"draft"`
	Locked             bool      `json:"locked"`
	ReviewersKnown     bool      `json:"reviewers_known"`
	RequestedReviewers []string  `json:"requested_reviewers"`
	UpdatedAt          time.Time `json:"updated_at"`
}

func (p Pull) ValidOpen() bool {
	return p.Number > 0 && p.State == "open" && p.HeadSHA != "" && strings.IndexFunc(p.HeadSHA, unicode.IsSpace) < 0
}

type PullsPage struct {
	RepoID int64  `json:"repo_id,omitempty"`
	Path   string `json:"path,omitempty"`
	ETag   string `json:"etag"`
	Next   string `json:"next,omitempty"`
	Pulls  []Pull `json:"pulls"`
}

// v1 lost the distinction between an absent reviewer field and explicit [].
// v2 omitted the target commit used to validate a preflight.
const PullsCacheVersion = 3

type PullsCache struct {
	Version int         `json:"version"`
	Pages   []PullsPage `json:"pages"`
}

type reviewerPayload struct {
	Login string `json:"login"`
}

func reviewerLogins(reviewers []reviewerPayload) []string {
	if reviewers == nil {
		return nil
	}
	out := make([]string, len(reviewers))
	for i, reviewer := range reviewers {
		out[i] = reviewer.Login
	}
	return out
}

type pullPayload struct {
	Number            int       `json:"number"`
	Title             string    `json:"title"`
	State             string    `json:"state"`
	HTMLURL           string    `json:"html_url"`
	AuthorAssociation string    `json:"author_association"`
	Draft             bool      `json:"draft"`
	Locked            bool      `json:"locked"`
	UpdatedAt         time.Time `json:"updated_at"`
	User              struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Repo struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repo"`
		SHA string `json:"sha"`
		Ref string `json:"ref"`
	} `json:"base"`
	RequestedReviewers []reviewerPayload `json:"requested_reviewers"`
}

func pullFromPayload(payload pullPayload) Pull {
	return Pull{
		ReviewersKnown:     payload.RequestedReviewers != nil,
		RequestedReviewers: reviewerLogins(payload.RequestedReviewers),
		Number:             payload.Number,
		Title:              payload.Title,
		Author:             payload.User.Login,
		AuthorAssociation:  payload.AuthorAssociation,
		State:              payload.State,
		HTMLURL:            payload.HTMLURL,
		HeadSHA:            payload.Head.SHA,
		BaseRef:            payload.Base.Ref,
		BaseSHA:            payload.Base.SHA,
		Draft:              payload.Draft,
		Locked:             payload.Locked,
		UpdatedAt:          payload.UpdatedAt,
	}
}

func linkNext(header http.Header) string {
	for _, part := range strings.Split(header.Get("Link"), ",") {
		sections := strings.Split(part, ";")
		if len(sections) < 2 {
			continue
		}
		target := strings.Trim(strings.TrimSpace(sections[0]), "<>")
		for _, attribute := range sections[1:] {
			if strings.TrimSpace(attribute) == `rel="next"` {
				return target
			}
		}
	}
	return ""
}

type labelPayload struct {
	Name string `json:"name"`
}

func (c *Client) listLabels(ctx context.Context, path string) ([]string, error) {
	var labels []string
	for path != "" {
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		var payload []labelPayload
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, fmt.Errorf("decode GitHub response: %w", err)
		}
		for _, item := range payload {
			if item.Name != "" {
				labels = append(labels, item.Name)
			}
		}
		path = linkNext(header)
	}
	return labels, nil
}

func (c *Client) ListRepoLabels(ctx context.Context, owner, repo string) ([]string, error) {
	path := fmt.Sprintf("/repos/%s/%s/labels?per_page=100", url.PathEscape(owner), url.PathEscape(repo))
	return c.listLabels(ctx, path)
}

func (c *Client) ListIssueLabels(ctx context.Context, owner, repo string, number int) ([]string, error) {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels?per_page=100", url.PathEscape(owner), url.PathEscape(repo), number)
	return c.listLabels(ctx, path)
}

func (c *Client) AddIssueLabels(ctx context.Context, owner, repo string, number int, labels []string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels", url.PathEscape(owner), url.PathEscape(repo), number)
	payload := struct {
		Labels []string `json:"labels"`
	}{Labels: labels}
	return c.do(ctx, http.MethodPost, path, payload, nil)
}

func (c *Client) RemoveIssueLabel(ctx context.Context, owner, repo string, number int, label string) error {
	path := fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s", url.PathEscape(owner), url.PathEscape(repo), number, url.PathEscape(label))
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

type Repo struct {
	Name     string
	FullName string
	Fork     bool
	Archived bool
	Disabled bool
	Private  bool
}

// /users/{owner}/repos only returns public repositories, so organizations go
// through /orgs/{owner}/repos and the token owner's own account through
// /user/repos, both of which include the private repositories the token can
// see.
func (c *Client) ownerReposPath(ctx context.Context, owner, login string) (string, error) {
	escaped := url.PathEscape(owner)
	if strings.EqualFold(login, owner) {
		return "/user/repos?type=owner&per_page=100", nil
	}
	var payload struct {
		Type string `json:"type"`
	}
	if err := c.do(ctx, http.MethodGet, "/users/"+escaped, nil, &payload); err != nil {
		return "", fmt.Errorf("probe owner type of %q: %w", owner, err)
	}
	if payload.Type == "Organization" {
		return fmt.Sprintf("/orgs/%s/repos?type=all&per_page=100", escaped), nil
	}
	return fmt.Sprintf("/users/%s/repos?type=owner&per_page=100", escaped), nil
}

type Identity struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// FreshIdentity reads the authenticated user without replacing discovery's cached identity.
func (c *Client) FreshIdentity(ctx context.Context) (Identity, error) {
	var user Identity
	err := c.do(ctx, http.MethodGet, "/user", nil, &user)
	return user, err
}

func (c *Client) CurrentIdentity(ctx context.Context) (Identity, error) {
	token := c.currentToken()
	var user Identity
	var date time.Time
	if err := c.doWithDate(ctx, http.MethodGet, "/user", nil, &user, &date); err != nil {
		return Identity{}, err
	}
	c.identityMu.Lock()
	c.viewer, c.viewerToken = user, token
	c.viewerDate, c.viewerReceived = date, time.Now()
	c.identityMu.Unlock()
	return user, nil
}

// ViewerTime estimates GitHub time from the identity response and monotonic elapsed time.
func (c *Client) ViewerTime(login string) time.Time {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	if c.viewerDate.IsZero() || !strings.EqualFold(c.viewer.Login, login) || c.viewerToken != c.currentToken() {
		return time.Time{}
	}
	return c.viewerDate.Add(time.Since(c.viewerReceived)).UTC().Truncate(time.Second)
}

// ViewerID reuses discovery's /user response only for its original credential.
func (c *Client) ViewerID(login string) int64 {
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	if login == "" || !strings.EqualFold(c.viewer.Login, login) || c.viewerToken != c.currentToken() {
		return 0
	}
	return c.viewer.ID
}

func (c *Client) CurrentUser(ctx context.Context) (string, error) {
	user, err := c.CurrentIdentity(ctx)
	return user.Login, err
}

type PullComment struct {
	ID            int64
	ReviewID      int64
	AuthorID      int64
	AuthorType    string
	InReplyToID   int64
	Author        string
	Body          string
	Path          string
	Line          int
	CreatedAt     time.Time
	LastUpdatedAt time.Time `json:"-"`
}

type pullCommentPayload struct {
	ID          int64     `json:"id"`
	ReviewID    int64     `json:"pull_request_review_id"`
	InReplyToID int64     `json:"in_reply_to_id"`
	Body        string    `json:"body"`
	Path        string    `json:"path"`
	Line        int       `json:"line"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	User        struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func pullCommentFromPayload(payload pullCommentPayload) PullComment {
	return PullComment{ID: payload.ID, ReviewID: payload.ReviewID, AuthorID: payload.User.ID, AuthorType: payload.User.Type, InReplyToID: payload.InReplyToID, Author: payload.User.Login, Body: payload.Body, Path: payload.Path, Line: payload.Line, CreatedAt: payload.CreatedAt}
}

var adaptiveCommentPageSizes = []int{100, 25, 10, 5}

func (c *Client) listPullCommentsPage(ctx context.Context, path string) ([]PullComment, error) {
	var comments []PullComment
	for path != "" {
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return comments, err
		}
		if status < 200 || status >= 300 {
			return comments, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		var payload []pullCommentPayload
		if err := json.Unmarshal(data, &payload); err != nil {
			return comments, fmt.Errorf("decode GitHub response: %w", err)
		}
		for _, item := range payload {
			comment := pullCommentFromPayload(item)
			comment.LastUpdatedAt = item.UpdatedAt
			comments = append(comments, comment)
		}
		path = linkNext(header)
	}
	return comments, nil
}

func (c *Client) listPullComments(ctx context.Context, basePath string) ([]PullComment, error) {
	var lastErr error
	for i, perPage := range adaptiveCommentPageSizes {
		path := fmt.Sprintf("%s?per_page=%d", basePath, perPage)
		comments, err := c.listPullCommentsPage(ctx, path)
		if err == nil {
			return comments, nil
		}
		lastErr = err
		if !errors.Is(err, ErrResponseTooLarge) || ctx.Err() != nil || i == len(adaptiveCommentPageSizes)-1 {
			return comments, err
		}
	}
	return nil, lastErr
}

func (c *Client) ListReviewComments(ctx context.Context, owner, repo string, number int, reviewID int64) ([]PullComment, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number, reviewID)
	return c.listPullComments(ctx, basePath)
}

func (c *Client) ListPullComments(ctx context.Context, owner, repo string, number int) ([]PullComment, error) {
	basePath := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments", url.PathEscape(owner), url.PathEscape(repo), number)
	comments, err := c.listPullComments(ctx, basePath)
	if err != nil {
		return nil, err
	}
	return comments, nil
}

type writeCredential struct{}

// BindWrite pins the credential used for the live checks to the final HTTP write.
func (c *Client) BindWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeCredential{}, c.currentToken())
}

type publicationCredential struct{}

var ErrPublicationCredentialChanged = errors.New("GitHub identity changed during publication")

func checkPublicationCredential(ctx context.Context, token string) error {
	if bound, ok := ctx.Value(publicationCredential{}).(string); ok && token != bound {
		return ErrPublicationCredentialChanged
	}
	return nil
}

// CheckPublicationCredential also detects a refresh during an operation
// whose individual HTTP failures were collected as warnings.
func (c *Client) CheckPublicationCredential(ctx context.Context) error {
	return checkPublicationCredential(ctx, c.currentToken())
}

// BindPublication keeps verification, recovery reads and all subsequent
// writes on one credential, including after a concurrent token refresh.
func (c *Client) BindPublication(ctx context.Context) context.Context {
	if ctx.Value(publicationCredential{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, publicationCredential{}, c.currentToken())
}

func (c *Client) BindReply(ctx context.Context) context.Context {
	return c.BindPublication(ctx)
}

func (c *Client) ReplyToComment(ctx context.Context, owner, repo string, number int, commentID int64, body string) (int64, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments/%d/replies", url.PathEscape(owner), url.PathEscape(repo), number, commentID)
	payload := struct {
		Body string `json:"body"`
	}{Body: body}
	var result struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, path, payload, &result); err != nil {
		return 0, err
	}
	return result.ID, nil
}

const reviewThreadsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){repository(owner:$owner,name:$name){pullRequest(number:$number){reviewThreads(first:100,after:$after){pageInfo{hasNextPage endCursor} nodes{isResolved comments(first:1){nodes{databaseId}}}}}}}`

var ErrReplyUnavailable = errors.New("GitHub review thread unavailable")

var ErrThreadResolutionForbidden = errors.New("GitHub GraphQL: cannot read thread resolution")

func (c *Client) ThreadResolution(ctx context.Context, owner, repo string, number int) (map[int64]bool, error) {
	return c.threadResolution(ctx, owner, repo, number, 0)
}

// ReplyOpen requires explicit permission and an unresolved thread for this root.
func (c *Client) ReplyOpen(ctx context.Context, owner, repo string, number int, root int64) (bool, error) {
	threads, err := c.threadResolution(ctx, owner, repo, number, root)
	if err != nil {
		return false, err
	}
	resolved, found := threads[root]
	if !found {
		return false, fmt.Errorf("%w: GitHub review thread missing", ErrReplyUnavailable)
	}
	return !resolved, nil
}

func (c *Client) threadResolution(ctx context.Context, owner, repo string, number int, replyRoot int64) (map[int64]bool, error) {
	query := reviewThreadsQuery
	if replyRoot != 0 {
		query = strings.Replace(query, "isResolved", "isResolved viewerCanReply", 1)
	}
	out := map[int64]bool{}
	seen := map[string]bool{}
	after := ""
	for {
		variables := map[string]any{"owner": owner, "name": repo, "number": number, "after": nil}
		if after != "" {
			variables["after"] = after
		}
		payload := struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}{Query: query, Variables: variables}
		var response struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage *bool  `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []struct {
								IsResolved     *bool `json:"isResolved"`
								ViewerCanReply *bool `json:"viewerCanReply"`
								Comments       struct {
									Nodes []struct {
										DatabaseID int64 `json:"databaseId"`
									} `json:"nodes"`
								} `json:"comments"`
							} `json:"nodes"`
						} `json:"reviewThreads"`
					} `json:"pullRequest"`
				} `json:"repository"`
			} `json:"data"`
			Errors []struct {
				Message    string `json:"message"`
				Type       string `json:"type"`
				Extensions struct {
					Type string `json:"type"`
					Code string `json:"code"`
				} `json:"extensions"`
			} `json:"errors"`
		}
		if err := c.do(ctx, http.MethodPost, "/graphql", payload, &response); err != nil {
			return nil, err
		}
		if len(response.Errors) > 0 {
			for _, failure := range response.Errors {
				message := strings.ToLower(strings.TrimSpace(failure.Message))
				if failure.Type == "FORBIDDEN" || failure.Extensions.Type == "FORBIDDEN" || failure.Extensions.Code == "FORBIDDEN" ||
					message == "resource not accessible by integration" || message == "resource not accessible by personal access token" {
					return nil, fmt.Errorf("%w: %s", ErrThreadResolutionForbidden, failure.Message)
				}
			}
			return nil, fmt.Errorf("GitHub GraphQL: %s", response.Errors[0].Message)
		}
		threads := response.Data.Repository.PullRequest.ReviewThreads
		for _, thread := range threads.Nodes {
			if len(thread.Comments.Nodes) == 0 || thread.Comments.Nodes[0].DatabaseID == 0 {
				continue
			}
			id := thread.Comments.Nodes[0].DatabaseID
			if id == replyRoot {
				if _, duplicate := out[id]; duplicate || thread.IsResolved == nil || thread.ViewerCanReply == nil {
					return nil, errors.New("GitHub review thread state ambiguous")
				}
				if !*thread.IsResolved && !*thread.ViewerCanReply {
					return nil, fmt.Errorf("%w: GitHub review thread reply forbidden", ErrReplyUnavailable)
				}
			}
			if thread.IsResolved != nil {
				out[id] = *thread.IsResolved
			} else if replyRoot == 0 {
				out[id] = false
			}
		}
		if replyRoot != 0 && threads.PageInfo.HasNextPage == nil {
			return nil, errors.New("GitHub review thread pagination missing")
		}
		if threads.PageInfo.HasNextPage == nil || !*threads.PageInfo.HasNextPage {
			return out, nil
		}
		nextCursor := threads.PageInfo.EndCursor
		if nextCursor == "" || seen[nextCursor] {
			return nil, fmt.Errorf("GitHub GraphQL pagination did not advance")
		}
		seen[nextCursor] = true
		after = nextCursor
	}
}

func IsTransient(err error) bool {
	if f, ok := ReadFailureOf(err); ok {
		return f.Kind == ReadTimeout || f.Kind == ReadTransport || f.Kind == ReadServer || f.Kind == ReadRateLimit
	}
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Transient()
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func ParseRef(s string) (owner, repo string, number int, err error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "https://") {
		return parseURLRef(s)
	}
	hash := strings.LastIndexByte(s, '#')
	if hash < 0 {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	name := s[:hash]
	n, nerr := parsePositiveInt(s[hash+1:])
	parts := strings.Split(name, "/")
	if nerr != nil || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	return parts[0], parts[1], n, nil
}

func parseURLRef(s string) (owner, repo string, number int, err error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	parts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(parts) < 4 || parts[0] == "" || parts[1] == "" || parts[2] != "pull" {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	n, nerr := parsePositiveInt(parts[3])
	if nerr != nil {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	owner, err = url.PathUnescape(parts[0])
	if err != nil {
		return "", "", 0, fmt.Errorf("parse PR reference %q: %w", s, err)
	}
	repo, err = url.PathUnescape(parts[1])
	if err != nil {
		return "", "", 0, fmt.Errorf("parse PR reference %q: %w", s, err)
	}
	if owner == "" || repo == "" {
		return "", "", 0, fmt.Errorf("parse PR reference %q: expected owner/repo#N or a GitHub PR URL", s)
	}
	return owner, repo, n, nil
}

func parsePositiveInt(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("invalid positive integer %q", s)
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid positive integer %q", s)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid positive integer %q", s)
	}
	return n, nil
}

func ParseRemote(remoteURL string) (string, string, bool) {
	remoteURL = strings.TrimSpace(remoteURL)
	if owner, repo, ok := parseHTTPRemote(remoteURL); ok {
		return owner, repo, true
	}
	if owner, repo, ok := parseSCPRemote(remoteURL); ok {
		return owner, repo, true
	}
	if owner, repo, ok := parseSSHRemote(remoteURL); ok {
		return owner, repo, true
	}
	return "", "", false
}

func MatchRemote(remoteURL, owner, repo string) bool {
	matchedOwner, matchedRepo, ok := ParseRemote(remoteURL)
	return ok && strings.EqualFold(matchedOwner, owner) && strings.EqualFold(matchedRepo, repo)
}

func parseHTTPRemote(raw string) (string, string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "github.com") {
		return "", "", false
	}
	return splitRepoPath(u.Path)
}

func parseSSHRemote(raw string) (string, string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "ssh" || !strings.EqualFold(u.Hostname(), "github.com") || u.User == nil || u.User.Username() != "git" {
		return "", "", false
	}
	return splitRepoPath(u.Path)
}

func parseSCPRemote(raw string) (string, string, bool) {
	const prefix = "git@github.com:"
	if !strings.HasPrefix(strings.ToLower(raw), prefix) {
		return "", "", false
	}
	return splitRepoPath(raw[len(prefix):])
}

func splitRepoPath(path string) (string, string, bool) {
	path = strings.Trim(path, "/")
	if strings.HasSuffix(strings.ToLower(path), ".git") {
		path = path[:len(path)-len(".git")]
	}
	path = strings.TrimSuffix(path, "/")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}
