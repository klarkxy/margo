package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// IssueRef records the strongest evidence for a same-repository reference.
type IssueRef struct {
	Number   int
	Relation string
	Source   string
}

// IssueReadError returns a label safe to include in review context.
func IssueReadError(err error) string {
	if err == nil {
		return ""
	}
	var api *APIError
	if errors.As(err, &api) && !api.RateLimited && (api.Status == http.StatusForbidden || api.Status == http.StatusUnauthorized) {
		return "permission denied"
	}
	return "unavailable"
}

// IssueCatalogTruncated alone says nothing was lost from the closing-link
// query. The local catalog simply omitted lower-priority references.
const IssueCatalogTruncated = "issue references truncated to 12"

// DiscoverIssues keeps confirmed links ahead of unconfirmed body references.
func (c *Client) DiscoverIssues(ctx context.Context, owner, repo string, self int, body string) ([]IssueRef, string) {
	const query = `query($owner:String!, $name:String!, $number:Int!) {
		repository(owner:$owner, name:$name) {
			pullRequest(number:$number) {
				closingIssuesReferences(first:100, userLinkedOnly:false) {
					nodes { number repository { nameWithOwner } }
					pageInfo { hasNextPage }
				}
			}
		}
	}`
	payload := map[string]any{"query": query, "variables": map[string]any{"owner": owner, "name": repo, "number": self}}
	var response struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ClosingIssuesReferences *struct {
						Nodes []struct {
							Number     int
							Repository struct{ NameWithOwner string }
						}
						PageInfo struct{ HasNextPage bool }
					}
				}
			}
		}
		Errors []struct{ Type string }
	}
	err := c.do(ctx, http.MethodPost, "/graphql", payload, &response)
	links := response.Data.Repository.PullRequest.ClosingIssuesReferences
	var warnings []string
	var refs []IssueRef
	if err != nil || links == nil || len(response.Errors) > 0 {
		reason := "unavailable"
		if err != nil {
			reason = IssueReadError(err)
		}
		for _, failure := range response.Errors {
			if failure.Type == "FORBIDDEN" {
				reason = "permission denied"
			}
		}
		warnings = append(warnings, "GitHub closing issue discovery incomplete ("+reason+")")
	}
	if err == nil && links != nil {
		for _, node := range links.Nodes {
			if node.Number > 0 && node.Number != self && strings.EqualFold(node.Repository.NameWithOwner, owner+"/"+repo) {
				refs = append(refs, IssueRef{node.Number, "closing", "closingIssuesReferences"})
			}
		}
		if links.PageInfo.HasNextPage {
			warnings = append(warnings, "GitHub closing links truncated at 100")
		}
	}
	refs = append(refs, bodyIssueRefs(body, owner, repo, self)...)
	// A pull URL identifies the object even if a bare reference also uses a closing keyword.
	priority := map[string]int{"closing": 0, "requirement": 1, "mention": 2, "related PR": 3}
	prs := make(map[int]bool)
	for _, ref := range refs {
		if ref.Relation == "related PR" {
			prs[ref.Number] = true
		}
	}
	slices.SortStableFunc(refs, func(a, b IssueRef) int { return priority[a.Relation] - priority[b.Relation] })
	seen := make(map[int]bool)
	out := refs[:0]
	for _, ref := range refs {
		if seen[ref.Number] || prs[ref.Number] && ref.Relation != "closing" && ref.Relation != "related PR" {
			continue
		}
		seen[ref.Number] = true
		if len(out) == 12 {
			warnings = append(warnings, IssueCatalogTruncated)
			break
		}
		out = append(out, ref)
	}
	return out, strings.Join(warnings, ". ")
}

type graphqlIssueNode struct {
	Typename  string `json:"__typename"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
	Author    *struct {
		Login string `json:"login"`
	} `json:"author"`
	Comments *struct {
		TotalCount int `json:"totalCount"`
		Nodes      []*struct {
			Body   string `json:"body"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
		} `json:"nodes"`
	} `json:"comments"`
}

// GetIssues batch-fetches up to 12 issues/PRs and their last 5 comments in a
// single GraphQL query using aliased issueOrPullRequest fields. Callers can
// fall back to REST GetIssue for any issue number absent from the returned map.
func (c *Client) GetIssues(ctx context.Context, owner, repo string, numbers []int) (map[int]Issue, error) {
	if len(numbers) == 0 {
		return nil, nil
	}
	seen := make(map[int]bool, len(numbers))
	unique := make([]int, 0, len(numbers))
	for _, n := range numbers {
		if n <= 0 || seen[n] {
			continue
		}
		seen[n] = true
		unique = append(unique, n)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	var q strings.Builder
	q.WriteString(`query($owner:String!, $name:String!) { repository(owner:$owner, name:$name) {`)
	aliases := make([]string, len(unique))
	for i, num := range unique {
		alias := fmt.Sprintf("i%d", i)
		aliases[i] = alias
		fmt.Fprintf(&q, ` %s: issueOrPullRequest(number:%d) { __typename ... on Issue { number title body state createdAt updatedAt author { login } comments(last:5) { totalCount nodes { body author { login } } } } ... on PullRequest { number title body state createdAt updatedAt author { login } comments { totalCount } } }`, alias, num)
	}
	q.WriteString(` } }`)

	payload := map[string]any{
		"query": q.String(),
		"variables": map[string]any{
			"owner": owner,
			"name":  repo,
		},
	}
	var response struct {
		Data struct {
			Repository map[string]json.RawMessage `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Type string `json:"type"`
			Path []any  `json:"path"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, "/graphql", payload, &response); err != nil {
		return nil, err
	}
	if len(response.Data.Repository) == 0 {
		return nil, nil
	}
	erroredAliases := make(map[string]bool)
	for _, failure := range response.Errors {
		if len(failure.Path) >= 2 {
			if field, ok := failure.Path[1].(string); ok && strings.HasPrefix(field, "i") {
				erroredAliases[field] = true
			}
		}
	}

	out := make(map[int]Issue, len(unique))
	for i, num := range unique {
		alias := aliases[i]
		if erroredAliases[alias] {
			continue
		}
		raw, ok := response.Data.Repository[alias]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var node graphqlIssueNode
		if err := json.Unmarshal(raw, &node); err != nil || node.Number != num {
			continue
		}
		isPR := node.Typename == "PullRequest"
		state := strings.ToLower(node.State)
		if isPR && state == "merged" {
			state = "closed"
		}
		author := ""
		if node.Author != nil {
			author = node.Author.Login
		}
		issue := Issue{
			Number:       node.Number,
			Title:        node.Title,
			Body:         node.Body,
			State:        state,
			Author:       author,
			IsPR:         isPR,
			CommentCount: -1,
			CreatedAt:    node.CreatedAt,
			UpdatedAt:    node.UpdatedAt,
		}
		if node.Comments != nil {
			issue.CommentCount = node.Comments.TotalCount
			if !isPR {
				for _, cmt := range node.Comments.Nodes {
					if cmt == nil {
						continue
					}
					cmtAuthor := ""
					if cmt.Author != nil {
						cmtAuthor = cmt.Author.Login
					}
					issue.Comments = append(issue.Comments, IssueComment{
						Author: cmtAuthor,
						Body:   cmt.Body,
					})
				}
			}
		}
		out[num] = issue
	}
	return out, nil
}
