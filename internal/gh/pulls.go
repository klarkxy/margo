package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PullMetrics accumulates one sequential listing, including failed attempts.
type PullMetrics struct {
	Queue, HTTP     time.Duration
	Pages, Requests int
}

type pullMetricsKey struct{}
type pullPageKey struct{}

// WithPullMetrics attaches a caller-owned counter. Read it after ListOpenPulls returns.
func WithPullMetrics(ctx context.Context, m *PullMetrics) context.Context {
	return context.WithValue(ctx, pullMetricsKey{}, m)
}

func (c *Client) checkPullNext(first, next string, number int) error {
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
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || u.User != nil || strings.Contains(next, "#") ||
		strings.TrimSuffix(c.BaseURL, "/")+endpoint != u.Scheme+"://"+u.Host+u.EscapedPath() ||
		len(q["page"]) != 1 || q.Get("page") != strconv.Itoa(number) {
		return fmt.Errorf("invalid next pull page after %d", number-1)
	}
	for key, values := range q {
		if len(values) != 1 || !(key == "page" || key == "state" && values[0] == "open" || key == "per_page" && values[0] == "100") {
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
	return p.State == "open" && p.Number > 0 && strings.TrimSpace(p.HeadSHA) != "" && p.ReviewersKnown == (p.RequestedReviewers != nil)
}

func (c *Client) validPullCache(first string, cache PullsCache) bool {
	if cache.Version != PullsCacheVersion {
		return false
	}
	path := first
	for i, page := range cache.Pages {
		if page.Path != path || strings.TrimSpace(page.ETag) == "" || page.Pulls == nil ||
			(page.Next == "") != (i+1 == len(cache.Pages)) || c.checkPullNext(first, page.Next, i+2) != nil {
			return false
		}
		for _, p := range page.Pulls {
			if !validListedPull(p) {
				return false
			}
		}
		path = page.Next
	}
	return true
}

func (c *Client) ListOpenPulls(ctx context.Context, owner, repo string, cache PullsCache) ([]Pull, PullsCache, error) {
	metrics, _ := ctx.Value(pullMetricsKey{}).(*PullMetrics)
	ctx = context.WithValue(ctx, pullPageKey{}, metrics)
	first := fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(owner), url.PathEscape(repo))
	valid := c.validPullCache(first, cache)
	var pulls []Pull
	seen := map[int]bool{}
	updated := PullsCache{Version: PullsCacheVersion}
	for path := first; path != ""; {
		i := len(updated.Pages)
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
			return nil, cache, err
		}
		next, err := pullNext(header)
		if err != nil {
			return nil, cache, err
		}
		page := PullsPage{Path: path, Next: next, ETag: header.Get("ETag")}
		switch status {
		case http.StatusNotModified:
			if !valid {
				return nil, cache, fmt.Errorf("GitHub returned 304 for uncached pulls page %d", i+1)
			}
			cached := cache.Pages[i]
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
				return nil, cache, fmt.Errorf("decode GitHub response: %w", err)
			}
			if payload == nil {
				return nil, cache, errors.New("invalid null pull page")
			}
			page.Pulls = make([]Pull, len(payload))
			for j, item := range payload {
				page.Pulls[j] = pullFromPayload(item)
				if !validListedPull(page.Pulls[j]) {
					return nil, cache, fmt.Errorf("invalid pull on page %d", i+1)
				}
			}
		default:
			return nil, cache, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
		}
		if err := c.checkPullNext(first, page.Next, i+2); err != nil {
			return nil, cache, err
		}
		for _, pull := range page.Pulls {
			if !seen[pull.Number] {
				pulls = append(pulls, pull)
				seen[pull.Number] = true
			}
		}
		updated.Pages = append(updated.Pages, page)
		if metrics != nil {
			metrics.Pages++
		}
		path = page.Next
	}
	return pulls, updated, nil
}
