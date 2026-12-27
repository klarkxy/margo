package gh

import (
	"context"
	"errors"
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
