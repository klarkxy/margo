package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// CanRecheck authorizes a human PR author or a current repository maintainer or admin.
func (c *Client) CanRecheck(ctx context.Context, pr PR, reply PullComment) (bool, error) {
	login := reply.Author
	if reply.AuthorType != "User" || reply.AuthorID <= 0 || login == "" || strings.ContainsAny(login, " \t\r\n/\\.[]") {
		return false, nil
	}
	if reply.AuthorID == pr.AuthorID && strings.EqualFold(login, pr.Author) {
		return true, nil
	}
	owner, repo, ok := strings.Cut(pr.BaseRepo, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return false, nil
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/collaborators/" + url.PathEscape(login) + "/permission"
	var result struct {
		Role string `json:"role_name"`
		User struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	}
	if err := c.do(WithReadClass(ctx, ReadFollowup), http.MethodGet, path, nil, &result); err != nil {
		var api *APIError
		if errors.As(err, &api) && !IsTransient(err) {
			return false, nil
		}
		return false, err
	}
	return result.User.ID == reply.AuthorID && strings.EqualFold(result.User.Login, login) &&
		(result.User.Type == "" || result.User.Type == "User") &&
		(result.Role == "maintain" || result.Role == "admin"), nil
}

// PullCommentDeleted confirms a gap in an otherwise accessible PR's comment
// list. A successful lookup proves presence only, never thread ownership.
func (c *Client) PullCommentDeleted(ctx context.Context, repo string, id int64) (bool, error) {
	path := fmt.Sprintf("/repos/%s/pulls/comments/%d", repo, id)
	var comment pullCommentPayload
	err := c.do(WithReadClass(ctx, ReadFollowup), http.MethodGet, path, nil, &comment)
	var api *APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return true, nil
	}
	return false, err
}

// PullReviewDeleted checks an ID omitted from an accessible PR's review list.
// A successful lookup confirms presence only and never authorizes a deletion.
func (c *Client) PullReviewDeleted(ctx context.Context, owner, repo string, number int, id int64) (bool, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews/%d", url.PathEscape(owner), url.PathEscape(repo), number, id)
	err := c.do(ctx, http.MethodGet, path, nil, nil)
	var api *APIError
	if errors.As(err, &api) && api.Status == http.StatusNotFound && !api.RateLimited {
		return true, nil
	}
	return false, err
}
