package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

type PR struct {
	Number  int
	Title   string
	Body    string
	Author  string
	State   string
	Draft   bool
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
	ID      int64
	HTMLURL string
}

func NewClient(ctx context.Context) (*Client, error) {
	token := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if token == "" {
		cmd := exec.CommandContext(ctx, "gh", "auth", "token")
		if out, err := cmd.Output(); err == nil {
			token = strings.TrimSpace(string(out))
		}
	}
	if token == "" {
		return nil, fmt.Errorf("no GitHub token found; set GH_TOKEN or GITHUB_TOKEN, or authenticate gh")
	}
	return &Client{BaseURL: "https://api.github.com", Token: token, HTTP: http.DefaultClient}, nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path string, payload any, out any) error {
	base := strings.TrimSuffix(c.BaseURL, "/")
	if base == "" {
		return fmt.Errorf("GitHub base URL is empty")
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "margo")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiError struct {
			Message string          `json:"message"`
			Errors  json.RawMessage `json:"errors"`
		}
		message := ""
		if err := json.Unmarshal(data, &apiError); err == nil {
			if apiError.Message != "" {
				message = apiError.Message
			}
			if len(apiError.Errors) > 0 && string(apiError.Errors) != "null" {
				message += ": " + string(apiError.Errors)
			}
		}
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		if c.Token != "" {
			message = strings.ReplaceAll(message, c.Token, "[redacted]")
		}
		return fmt.Errorf("GitHub %s %s: HTTP %d: %s", method, path, resp.StatusCode, message)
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
	var result struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := c.do(ctx, http.MethodPost, path, payload, &result); err != nil {
		return ReviewResult{}, err
	}
	return ReviewResult{ID: result.ID, HTMLURL: result.HTMLURL}, nil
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

func MatchRemote(remoteURL, owner, repo string) bool {
	remoteURL = strings.TrimSpace(remoteURL)
	if matchedOwner, matchedRepo, ok := parseHTTPRemote(remoteURL); ok {
		return strings.EqualFold(matchedOwner, owner) && strings.EqualFold(matchedRepo, repo)
	}
	if matchedOwner, matchedRepo, ok := parseSCPRemote(remoteURL); ok {
		return strings.EqualFold(matchedOwner, owner) && strings.EqualFold(matchedRepo, repo)
	}
	if matchedOwner, matchedRepo, ok := parseSSHRemote(remoteURL); ok {
		return strings.EqualFold(matchedOwner, owner) && strings.EqualFold(matchedRepo, repo)
	}
	return false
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
