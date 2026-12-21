package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type ReplyPage struct {
	Date        time.Time
	Comments    []ReplyComment
	Next, ETag  string
	NotModified bool
}

type ReplyComment struct {
	PullComment
	UpdatedAt time.Time
	Number    int
}

var replyRepo = regexp.MustCompile(`^[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+$`)

// ReplyPage fetches one page. The caller scopes etag to this exact repo, since and next.
func (c *Client) ReplyPage(ctx context.Context, repo string, since time.Time, next, etag string) (ReplyPage, error) {
	if !replyRepo.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
		return ReplyPage{}, fmt.Errorf("invalid GitHub repository")
	}
	path := "/repos/" + repo + "/pulls/comments"
	query := url.Values{"since": {since.UTC().Format(time.RFC3339)}, "sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"}}
	request := path + "?" + query.Encode()
	page := 1
	if next != "" {
		var err error
		page, err = c.replyPageNumber(next, path, query)
		if err != nil {
			return ReplyPage{}, err
		}
		request = next
	}
	headers := map[string]string{}
	if etag != "" {
		headers["If-None-Match"] = etag
	}
	status, h, data, err := c.doRaw(WithReadClass(ctx, ReadFollowup), http.MethodGet, request, nil, headers)
	if err != nil {
		return ReplyPage{}, err
	}
	result := ReplyPage{ETag: h.Get("ETag")}
	result.Date, _ = http.ParseTime(h.Get("Date"))
	if status == http.StatusNotModified && etag != "" {
		result.NotModified = true
		if result.ETag == "" {
			result.ETag = etag
		}
		return result, nil
	}
	if status != http.StatusOK {
		return ReplyPage{}, parseAPIError(http.MethodGet, request, status, h, data, c.currentToken())
	}
	for _, line := range h.Values("Link") {
		for _, part := range strings.Split(line, ",") {
			target, attrs, ok := strings.Cut(strings.TrimSpace(part), ">")
			if !ok || !strings.HasPrefix(strings.TrimSpace(attrs), ";") || !strings.HasPrefix(target, "<") || len(target) < 2 {
				return ReplyPage{}, fmt.Errorf("invalid GitHub reply link")
			}
			switch strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(attrs), ";")) {
			case `rel="prev"`, `rel="first"`, `rel="last"`:
			case `rel="next"`:
				n, err := c.replyPageNumber(target[1:], path, query)
				if err != nil || n != page+1 || result.Next != "" {
					return ReplyPage{}, fmt.Errorf("invalid GitHub reply continuation")
				}
				result.Next = target[1:]
			default:
				return ReplyPage{}, fmt.Errorf("invalid GitHub reply link relation")
			}
		}
	}
	var rows []struct {
		pullCommentPayload
		UpdatedAt time.Time `json:"updated_at"`
		PullURL   string    `json:"pull_request_url"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return ReplyPage{}, fmt.Errorf("decode GitHub reply page: %w", err)
	}
	if rows == nil || len(rows) > 100 || len(rows) == 0 && result.Next != "" {
		return ReplyPage{}, fmt.Errorf("invalid GitHub reply page")
	}
	prefix := strings.TrimSuffix(c.BaseURL, "/") + "/repos/" + repo + "/pulls/"
	for i, row := range rows {
		text := row.PullURL[strings.LastIndexByte(row.PullURL, '/')+1:]
		number, err := strconv.Atoi(text)
		if err != nil || number <= 0 || !strings.EqualFold(row.PullURL, prefix+strconv.Itoa(number)) || row.ID <= 0 || row.InReplyToID < 0 || row.CreatedAt.IsZero() || row.UpdatedAt.Before(row.CreatedAt) || i > 0 && row.UpdatedAt.Before(rows[i-1].UpdatedAt) {
			return ReplyPage{}, fmt.Errorf("invalid GitHub reply comment at index %d", i)
		}
		result.Comments = append(result.Comments, ReplyComment{PullComment: pullCommentFromPayload(row.pullCommentPayload), UpdatedAt: row.UpdatedAt, Number: number})
	}
	return result, nil
}

func (c *Client) replyPageNumber(next, path string, query url.Values) (int, error) {
	u, err := url.Parse(next)
	if err != nil || u.User != nil || strings.Contains(next, "#") {
		return 0, fmt.Errorf("invalid GitHub reply URL")
	}
	base := strings.TrimSuffix(c.BaseURL, "/")
	target, _, err := c.requestURL(next)
	if err != nil || !strings.HasPrefix(target, base+path+"?") {
		return 0, fmt.Errorf("unexpected GitHub reply endpoint")
	}
	q, err := url.ParseQuery(u.RawQuery)
	n, e := strconv.Atoi(q.Get("page"))
	if err != nil || e != nil || n < 2 || len(q["page"]) != 1 || q.Get("page") != strconv.Itoa(n) {
		return 0, fmt.Errorf("invalid GitHub reply page number")
	}
	q.Del("page")
	if q.Encode() != query.Encode() {
		return 0, fmt.Errorf("unexpected GitHub reply query")
	}
	return n, nil
}
