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

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
)

type Client struct {
	BaseURL   string
	Token     string
	HTTP      *http.Client
	TokenFunc func(ctx context.Context) (string, error)
	User      string

	identityMu       sync.Mutex
	verifiedLogin    string
	verifiedToken    string
	identityVerified bool

	mu            sync.Mutex
	rateRemaining int
	rateReset     time.Time
	rateOK        bool

	affiliatedMu sync.Mutex
	affiliated   []Repo
	affiliatedAt time.Time
	affiliatedTk string
}

type APIError struct {
	Method      string
	Path        string
	Status      int
	Message     string
	RetryAfter  time.Duration
	RateLimited bool
	ResetAt     time.Time
}

func (e *APIError) Error() string {
	return fmt.Sprintf("GitHub %s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
}

func (e *APIError) Transient() bool {
	return e.Status >= 500 || e.RateLimited
}

type ReviewNotSentError struct{ Err error }

func (e *ReviewNotSentError) Error() string { return e.Err.Error() }
func (e *ReviewNotSentError) Unwrap() error { return e.Err }

type PR struct {
	Number  int
	Title   string
	Body    string
	Author  string
	State   string
	Draft   bool
	Locked  bool
	HTMLURL string
	HeadSHA string
	BaseSHA string
	BaseRef string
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
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

func resolveToken(ctx context.Context) (string, error) {
	token := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if token == "" {
		cmd := exec.CommandContext(ctx, "gh", "auth", "token")
		proc.HideWindow(cmd)
		if out, err := perf.Output(ctx, cmd); err == nil {
			token = strings.TrimSpace(string(out))
		}
	}
	if token == "" {
		return "", fmt.Errorf("no GitHub token found; set GH_TOKEN or GITHUB_TOKEN, or authenticate gh")
	}
	return token, nil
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
	token, err := ghAuthToken(ctx, user)
	if err != nil || token == "" {
		return "", fmt.Errorf("no GitHub token for gh user %q; run gh auth login for that account", user)
	}
	return token, nil
}

// noRedirectClient refuses to follow redirects: GitHub answers requests
// for renamed users, organizations and repositories with a 301 to the new
// name, and silently following it would return data about a different
// resource than the one asked for. Discovery would then filter the renamed
// owner's listing down to empty and treat still-existing repositories as
// vanished. Failing the request is safe: discovery keeps the previous
// snapshot until the configured owner name is updated.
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
	// The lock must not be held across the GET /user call: a 401 inside it
	// swaps the token and takes the same mutex to invalidate this cache,
	// and sync.Mutex is not reentrant. Concurrent verifications may both
	// hit the network, which is harmless.
	c.identityMu.Lock()
	if c.identityVerified && c.verifiedToken == c.currentToken() {
		login := c.verifiedLogin
		c.identityMu.Unlock()
		return login, nil
	}
	c.identityMu.Unlock()
	// Bind the login to the token the verification actually used. The
	// token can change in flight in two ways: a concurrent request swaps
	// it, or this very GET /user answers 401 and doRaw itself swaps the
	// token before retrying. Either way the response cannot be trusted
	// to describe the originally captured token, so verify again against
	// the now-current token. The loop converges because a token swap
	// after a 401 is stable; the bound only guards a pathological
	// TokenFunc that keeps changing the token on every call.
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
	var reset time.Time
	if resetText := header.Get("X-RateLimit-Reset"); resetText != "" {
		if unix, err := strconv.ParseInt(resetText, 10, 64); err == nil {
			reset = time.Unix(unix, 0)
		}
	}
	c.mu.Lock()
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

func (c *Client) setToken(token string) {
	c.mu.Lock()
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

// graphQLWrites reports whether a GraphQL document can mutate. Only the
// mutation operation type writes, but operations may appear in any order
// and a document may open with fragment definitions, so a prefix check is
// not enough. Comments and string literals are stripped before scanning so
// the word "mutation" inside them cannot trigger a false positive; a query
// merely containing a field called "mutation" is misclassified as a write,
// which is safe because the write path only adds an identity check.
func graphQLWrites(query string) bool {
	var b strings.Builder
	i := 0
	for i < len(query) {
		c := query[i]
		switch {
		case c == '#':
			// GraphQL line terminators are LF, CR and CRLF; a comment ends
			// at any of them, so a lone CR must not swallow the rest.
			for i < len(query) && query[i] != '\n' && query[i] != '\r' {
				i++
			}
		case c == '"':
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
	if token != "" {
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	apiErr := &APIError{Method: method, Path: path, Status: status, Message: message}
	if retryText := header.Get("Retry-After"); retryText != "" {
		if seconds, err := strconv.Atoi(retryText); err == nil {
			apiErr.RetryAfter = time.Duration(seconds) * time.Second
		}
	}
	quotaExhausted := strings.TrimSpace(header.Get("X-RateLimit-Remaining")) == "0"
	if quotaExhausted {
		if unix, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			apiErr.ResetAt = time.Unix(unix, 0)
		}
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

func (c *Client) doRawTracked(ctx context.Context, method, path string, payload any, headers map[string]string, attempted *bool) (int, http.Header, []byte, error) {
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
	for attempt := 0; attempt < 2; attempt++ {
		// Verify inside the retry loop: a 401 may swap the token, and the
		// retried write must be checked against the new account, not the
		// identity the old token was verified as.
		if err := c.verifyWriteIdentity(ctx, method, displayPath, body); err != nil {
			return 0, nil, nil, err
		}
		// The token sent must be the token the identity was verified
		// against: a concurrent 401 in another request may have swapped
		// the token after verification. Re-reading and comparing keeps
		// the invariant; a mismatch forces re-verification, bounded so a
		// pathological token-flapping setup cannot spin forever.
		token := ""
		if writeRequest(method, displayPath, body) && c.User != "" {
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
		resp, err := c.httpClient().Do(req)
		if err != nil {
			var opErr *net.OpError
			var dnsErr *net.DNSError
			if attempted != nil && !gotConn.Load() && ((errors.As(err, &opErr) && opErr.Op == "dial") || errors.As(err, &dnsErr)) {
				*attempted = false
			}
			return 0, nil, nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
		header := resp.Header.Clone()
		status := resp.StatusCode
		_ = resp.Body.Close()
		if readErr != nil {
			return status, header, data, readErr
		}
		if len(data) > 4<<20 {
			return status, header, nil, fmt.Errorf("GitHub %s %s: response larger than 4 MiB", method, path)
		}
		c.recordRateLimit(header)
		if status == http.StatusUnauthorized && attempt == 0 && c.TokenFunc != nil {
			newToken, tokenErr := c.TokenFunc(ctx)
			if tokenErr == nil {
				newToken = strings.TrimSpace(newToken)
			}
			if tokenErr == nil && newToken != "" && newToken != token {
				c.setToken(newToken)
				gitx.InvalidateCloneTokenCache()
				// The refreshed token may belong to a different account, so
				// the verified identity no longer binds to the token in use
				// and writes must re-verify against GET /user.
				c.identityMu.Lock()
				c.identityVerified = false
				c.verifiedLogin = ""
				c.verifiedToken = ""
				c.identityMu.Unlock()
				if attempted != nil {
					*attempted = false
				}
				continue
			}
		}
		return status, header, data, nil
	}
	panic("unreachable")
}

func (c *Client) do(ctx context.Context, method, path string, payload any, out any) error {
	status, header, data, err := c.doRaw(ctx, method, path, payload, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return parseAPIError(method, path, status, header, data, c.currentToken())
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode GitHub response: %w", err)
	}
	return nil
}

func (c *Client) GetPR(ctx context.Context, owner, repo string, number int) (PR, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	var payload struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		State   string `json:"state"`
		Draft   bool   `json:"draft"`
		Locked  bool   `json:"locked"`
		HTMLURL string `json:"html_url"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return PR{}, err
	}
	return PR{
		Number:  payload.Number,
		Title:   payload.Title,
		Body:    payload.Body,
		Author:  payload.User.Login,
		State:   payload.State,
		Draft:   payload.Draft,
		Locked:  payload.Locked,
		HTMLURL: payload.HTMLURL,
		HeadSHA: payload.Head.SHA,
		BaseSHA: payload.Base.SHA,
		BaseRef: payload.Base.Ref,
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
		} else if status >= 300 && status < 500 {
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

func (c *Client) ListReviews(ctx context.Context, owner, repo string, number int) ([]PullReview, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=5", url.PathEscape(owner), url.PathEscape(repo), number)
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

// stripCodeSpans blanks out fenced code blocks and inline code spans so
// issue references inside quoted code are not followed.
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
		if inFence {
			out.WriteString("\n")
			continue
		}
		out.WriteString(line)
	}
	return inlineCodePattern.ReplaceAllString(out.String(), " ")
}

var inlineCodePattern = regexp.MustCompile("`+[^`]*`+")

func IssueRefs(body, owner, repo string, self int) []int {
	body = stripCodeSpans(body)
	matches := issueRefPattern.FindAllStringSubmatchIndex(body, -1)
	seen := map[int]bool{}
	var out []int
	for _, m := range matches {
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
					continue
				}
			}
			sameRepo = true
			numberText = body[m[14]:m[15]]
			if len(numberText) > 1 && numberText[0] == '0' {
				continue
			}
		}
		if !sameRepo {
			continue
		}
		n, err := parsePositiveInt(numberText)
		if err != nil || n == self || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
		if len(out) == 3 {
			break
		}
	}
	return out
}

func (c *Client) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	escapedOwner := url.PathEscape(owner)
	escapedRepo := url.PathEscape(repo)
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", escapedOwner, escapedRepo, number)
	var payload struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		User   struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return Issue{}, err
	}
	issue := Issue{Number: payload.Number, Title: payload.Title, Body: payload.Body, State: payload.State, Author: payload.User.Login}
	var comments []struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	commentsPath := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=5", escapedOwner, escapedRepo, number)
	if err := c.do(ctx, http.MethodGet, commentsPath, nil, &comments); err != nil {
		return Issue{}, err
	}
	if len(comments) > 5 {
		comments = comments[:5]
	}
	for _, comment := range comments {
		issue.Comments = append(issue.Comments, IssueComment{Author: comment.User.Login, Body: comment.Body})
	}
	return issue, nil
}

type Issue struct {
	Number   int
	Title    string
	State    string
	Author   string
	Body     string
	Comments []IssueComment
}

type IssueComment struct {
	Author string
	Body   string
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
	Draft              bool      `json:"draft"`
	Locked             bool      `json:"locked"`
	RequestedReviewers []string  `json:"requested_reviewers,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type PullsPage struct {
	ETag  string `json:"etag"`
	Next  string `json:"next,omitempty"`
	Pulls []Pull `json:"pulls"`
}

type PullsCache struct {
	Version int         `json:"version"`
	Pages   []PullsPage `json:"pages"`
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
		Ref string `json:"ref"`
	} `json:"base"`
	RequestedReviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
}

func pullFromPayload(payload pullPayload) Pull {
	pull := Pull{
		Number:            payload.Number,
		Title:             payload.Title,
		Author:            payload.User.Login,
		AuthorAssociation: payload.AuthorAssociation,
		State:             payload.State,
		HTMLURL:           payload.HTMLURL,
		HeadSHA:           payload.Head.SHA,
		BaseRef:           payload.Base.Ref,
		Draft:             payload.Draft,
		Locked:            payload.Locked,
		UpdatedAt:         payload.UpdatedAt,
	}
	for _, reviewer := range payload.RequestedReviewers {
		pull.RequestedReviewers = append(pull.RequestedReviewers, reviewer.Login)
	}
	return pull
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

// ListOpenPulls returns pulls and a cache that are valid only when err is nil.
// On error the input cache is returned unchanged.
func (c *Client) ListOpenPulls(ctx context.Context, owner, repo string, cache PullsCache) ([]Pull, PullsCache, error) {
	inputCache := cache
	if cache.Version != 1 {
		cache = PullsCache{}
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(owner), url.PathEscape(repo))
	var pulls []Pull
	updated := PullsCache{Version: 1}
	for pageIndex := 0; path != ""; pageIndex++ {
		headers := map[string]string{}
		var cached PullsPage
		hasCache := false
		if pageIndex < len(cache.Pages) {
			candidate := cache.Pages[pageIndex]
			valid := true
			for _, pull := range candidate.Pulls {
				if pull.Number == 0 || pull.HeadSHA == "" {
					valid = false
					break
				}
			}
			if valid {
				cached = candidate
				hasCache = true
				if cached.ETag != "" {
					headers["If-None-Match"] = cached.ETag
				}
			}
		}
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, headers)
		if err != nil {
			return nil, inputCache, err
		}
		page := PullsPage{}
		next := linkNext(header)
		switch {
		case status == http.StatusNotModified && hasCache:
			page.ETag = cached.ETag
			if etag := header.Get("ETag"); etag != "" {
				page.ETag = etag
			}
			page.Next = cached.Next
			page.Pulls = append([]Pull(nil), cached.Pulls...)
			next = cached.Next
		case status >= 200 && status < 300:
			var payload []pullPayload
			if err := json.Unmarshal(data, &payload); err != nil {
				return nil, inputCache, fmt.Errorf("decode GitHub response: %w", err)
			}
			page.ETag = header.Get("ETag")
			page.Next = next
			for _, item := range payload {
				page.Pulls = append(page.Pulls, pullFromPayload(item))
			}
		case status == http.StatusNotModified:
			return nil, inputCache, fmt.Errorf("GitHub returned 304 for uncached pulls page %d", pageIndex+1)
		default:
			return nil, inputCache, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		pulls = append(pulls, page.Pulls...)
		updated.Pages = append(updated.Pages, page)
		path = next
	}
	return pulls, updated, nil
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

// ownerReposPath picks the repository listing endpoint for an owner.
// /users/{owner}/repos only returns public repositories, so organizations go
// through /orgs/{owner}/repos and the token owner's own account through
// /user/repos, both of which include the private repositories the token can
// see. Probe failures are fatal: falling back to the public endpoint would
// silently drop private repositories, and the incomplete list would then
// close their open pulls and stale their drafts downstream.
func (c *Client) ownerReposPath(ctx context.Context, owner string) (string, error) {
	escaped := url.PathEscape(owner)
	login, err := c.CurrentUser(ctx)
	if err != nil {
		return "", fmt.Errorf("probe token identity before listing %q repositories: %w", owner, err)
	}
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

// ListOwnerRepos returns the repositories of an owner visible to the
// token. The result unions two listings: the owner-type endpoint, which
// covers public repositories whether or not the token is affiliated with
// them, and /user/repos filtered to the owner, which by definition covers
// every private repository the token can access. Anything visible is either
// public or affiliated, so the union is always authoritative: a repository
// missing from it is inaccessible or gone, and callers may use that to
// decide it vanished.
func (c *Client) ListOwnerRepos(ctx context.Context, owner string) ([]Repo, bool, error) {
	path, err := c.ownerReposPath(ctx, owner)
	if err != nil {
		return nil, false, err
	}
	publicList, err := c.listReposAt(ctx, path)
	if err != nil {
		return nil, false, err
	}
	affiliated, err := c.affiliatedRepos(ctx)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	var repos []Repo
	prefix := strings.ToLower(owner) + "/"
	for _, list := range [][]Repo{publicList, affiliated} {
		for _, repo := range list {
			key := strings.ToLower(repo.FullName)
			if !strings.HasPrefix(key, prefix) || seen[key] {
				continue
			}
			seen[key] = true
			repos = append(repos, repo)
		}
	}
	return repos, true, nil
}

// InvalidateAffiliatedRepos forces the next owner discovery to refresh the token's repository list.
func (c *Client) InvalidateAffiliatedRepos() {
	c.affiliatedMu.Lock()
	c.affiliated = nil
	c.affiliatedMu.Unlock()
}

// affiliatedRepos lists every repository the token owns, collaborates on or
// accesses through organization membership. The answer is the same no
// matter which owner is being discovered, so it is cached briefly: one
// refresh cycle with several owners must not paginate the whole account
// once per owner.
func (c *Client) affiliatedRepos(ctx context.Context) ([]Repo, error) {
	token := c.currentToken()
	c.affiliatedMu.Lock()
	cached := c.affiliated
	cachedAt := c.affiliatedAt
	cachedToken := c.affiliatedTk
	c.affiliatedMu.Unlock()
	// The cached listing describes what ONE token can see. After a 401
	// swap the new token may see a different set of private repositories,
	// so a cache entry produced by another token must not decide that a
	// repository vanished.
	if cached != nil && cachedToken == token && time.Since(cachedAt) < 5*time.Minute {
		return cached, nil
	}
	repos, err := c.listReposAt(ctx, "/user/repos?affiliation=owner,collaborator,organization_member&per_page=100")
	if err != nil {
		return nil, err
	}
	if repos == nil {
		// an empty JSON array unmarshals to a nil slice, which would read
		// as a cache miss forever
		repos = []Repo{}
	}
	c.affiliatedMu.Lock()
	c.affiliated = repos
	c.affiliatedAt = time.Now()
	c.affiliatedTk = c.currentToken()
	c.affiliatedMu.Unlock()
	return repos, nil
}

func (c *Client) listReposAt(ctx context.Context, path string) ([]Repo, error) {
	var repos []Repo
	for path != "" {
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		var payload []struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			Fork     bool   `json:"fork"`
			Archived bool   `json:"archived"`
			Disabled bool   `json:"disabled"`
			Private  bool   `json:"private"`
		}
		if err := json.Unmarshal(data, &payload); err != nil {
			return nil, fmt.Errorf("decode GitHub response: %w", err)
		}
		for _, item := range payload {
			repos = append(repos, Repo{Name: item.Name, FullName: item.FullName, Fork: item.Fork, Archived: item.Archived, Disabled: item.Disabled, Private: item.Private})
		}
		path = linkNext(header)
	}
	return repos, nil
}

func (c *Client) CurrentUser(ctx context.Context) (string, error) {
	var payload struct {
		Login string `json:"login"`
	}
	if err := c.do(ctx, http.MethodGet, "/user", nil, &payload); err != nil {
		return "", err
	}
	return payload.Login, nil
}

type PullComment struct {
	ID          int64
	InReplyToID int64
	Author      string
	Body        string
	Path        string
	Line        int
	CreatedAt   time.Time
}

type pullCommentPayload struct {
	ID          int64     `json:"id"`
	InReplyToID int64     `json:"in_reply_to_id"`
	Body        string    `json:"body"`
	Path        string    `json:"path"`
	Line        int       `json:"line"`
	CreatedAt   time.Time `json:"created_at"`
	User        struct {
		Login string `json:"login"`
	} `json:"user"`
}

func pullCommentFromPayload(payload pullCommentPayload) PullComment {
	return PullComment{ID: payload.ID, InReplyToID: payload.InReplyToID, Author: payload.User.Login, Body: payload.Body, Path: payload.Path, Line: payload.Line, CreatedAt: payload.CreatedAt}
}

func (c *Client) listPullComments(ctx context.Context, path string) ([]PullComment, error) {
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
			comments = append(comments, pullCommentFromPayload(item))
		}
		path = linkNext(header)
	}
	return comments, nil
}

func (c *Client) ListReviewComments(ctx context.Context, owner, repo string, number int, reviewID int64) ([]PullComment, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d/comments?per_page=100", url.PathEscape(owner), url.PathEscape(repo), number, reviewID)
	return c.listPullComments(ctx, path)
}

func (c *Client) ListPullComments(ctx context.Context, owner, repo string, number int) ([]PullComment, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=100", url.PathEscape(owner), url.PathEscape(repo), number)
	comments, err := c.listPullComments(ctx, path)
	if err != nil {
		return nil, err
	}
	return comments, nil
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

var ErrThreadResolutionForbidden = errors.New("GitHub GraphQL: cannot read thread resolution")

func (c *Client) ThreadResolution(ctx context.Context, owner, repo string, number int) (map[int64]bool, error) {
	out := map[int64]bool{}
	after := ""
	for {
		variables := map[string]any{"owner": owner, "name": repo, "number": number, "after": nil}
		if after != "" {
			variables["after"] = after
		}
		payload := struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}{Query: reviewThreadsQuery, Variables: variables}
		var response struct {
			Data struct {
				Repository struct {
					PullRequest struct {
						ReviewThreads struct {
							PageInfo struct {
								HasNextPage bool   `json:"hasNextPage"`
								EndCursor   string `json:"endCursor"`
							} `json:"pageInfo"`
							Nodes []struct {
								IsResolved bool `json:"isResolved"`
								Comments   struct {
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
			out[thread.Comments.Nodes[0].DatabaseID] = thread.IsResolved
		}
		if !threads.PageInfo.HasNextPage {
			return out, nil
		}
		nextCursor := threads.PageInfo.EndCursor
		if nextCursor == "" || nextCursor == after {
			return nil, fmt.Errorf("GitHub GraphQL pagination did not advance")
		}
		after = nextCursor
	}
}

func IsTransient(err error) bool {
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
