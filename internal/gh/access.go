package gh

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type AccessState string

const (
	AccessAvailable    AccessState = "available"
	AccessNoAccess     AccessState = "no_access"
	AccessPending      AccessState = "pending_invitation"
	AccessUndetermined AccessState = "undetermined"
)

type RepoAccess struct {
	Repo        string      `json:"repo"`
	Reviewer    string      `json:"reviewer,omitempty"`
	ReadPulls   AccessState `json:"read_pulls"`
	WriteReview AccessState `json:"write_review"`
	CheckedAt   time.Time   `json:"checked_at"`
	SettingsURL string      `json:"settings_url"`
	InviteURL   string      `json:"invite_url,omitempty"`
	Blocked     bool        `json:"blocked"`
}

const accessQuery = `query($owner:String!,$name:String!){
	viewer{login}
	repository(owner:$owner,name:$name){nameWithOwner isPrivate viewerPermission pullRequests(first:1){totalCount}}
}`

// AccessCheck is a single scan. Account-wide results are shared across its repo probes.
type AccessCheck struct {
	client      *Client
	token       string
	login       string
	inviteOnce  sync.Once
	invitations map[string]string
	reposOnce   sync.Once
	affiliated  map[string]bool
}

func (c *Client) NewAccessCheck(ctx context.Context) *AccessCheck {
	for range 2 {
		token := c.currentToken()
		login, err := c.VerifyIdentity(ctx)
		if err != nil {
			break
		}
		if c.currentToken() == token {
			return &AccessCheck{client: c, token: token, login: login}
		}
	}
	return &AccessCheck{client: c}
}

func (a *AccessCheck) Repo(ctx context.Context, owner, repo string, now time.Time) RepoAccess {
	fullName := owner + "/" + repo
	status := RepoAccess{
		Repo: fullName, Reviewer: a.login, CheckedAt: now,
		ReadPulls: AccessUndetermined, WriteReview: AccessUndetermined,
		SettingsURL: "https://github.com/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/settings/access",
	}
	if a.login == "" || a.client.currentToken() != a.token {
		return status
	}
	payload := map[string]any{"query": accessQuery, "variables": map[string]string{"owner": owner, "name": repo}}
	var response struct {
		Data struct {
			Viewer     struct{ Login string }
			Repository *struct {
				NameWithOwner    string
				IsPrivate        *bool
				ViewerPermission json.RawMessage
				PullRequests     *struct{ TotalCount *int }
			}
		}
		Errors []json.RawMessage
	}
	err := a.client.do(ctx, http.MethodPost, "/graphql", payload, &response)
	base := status
	r := response.Data.Repository
	if err == nil && len(response.Errors) == 0 && strings.EqualFold(response.Data.Viewer.Login, a.login) &&
		r != nil && strings.EqualFold(r.NameWithOwner, fullName) && r.IsPrivate != nil {
		if r.PullRequests != nil && r.PullRequests.TotalCount != nil {
			status.ReadPulls = AccessAvailable
		}
		var role string
		_ = json.Unmarshal(r.ViewerPermission, &role)
		switch role {
		case "ADMIN", "MAINTAIN", "WRITE", "TRIAGE":
			status.WriteReview = AccessAvailable
		case "READ":
			if *r.IsPrivate {
				status.WriteReview = AccessAvailable
			} else {
				// Public readability isn't evidence of standing as a collaborator.
				a.reposOnce.Do(func() {
					a.affiliated = readAccessPages(ctx, a.client,
						"/user/repos?affiliation=owner,collaborator,organization_member&per_page=100",
						func(item accessRepo) (string, bool) { return item.FullName, true })
				})
				if a.affiliated != nil {
					if a.affiliated[strings.ToLower(fullName)] {
						status.WriteReview = AccessAvailable
					} else {
						status.WriteReview = AccessNoAccess
					}
				}
			}
		case "":
			if string(r.ViewerPermission) == "null" {
				status.WriteReview = AccessNoAccess
			}
		}
	}
	if status.WriteReview != AccessAvailable && !IsTransient(err) {
		a.inviteOnce.Do(func() {
			a.invitations = readAccessPages(ctx, a.client, "/user/repository_invitations?per_page=100",
				func(item accessInvite) (string, string) {
					return item.Repository.FullName, githubInviteURL(item.HTMLURL)
				})
		})
		if invite, ok := a.invitations[strings.ToLower(fullName)]; ok {
			status.WriteReview, status.InviteURL = AccessPending, invite
		}
	}
	if a.client.currentToken() != a.token {
		return base
	}
	status.Blocked = status.WriteReview == AccessPending || status.WriteReview == AccessNoAccess
	return status
}

type accessRepo struct {
	FullName string `json:"full_name"`
}

type accessInvite struct {
	Repository accessRepo `json:"repository"`
	HTMLURL    string     `json:"html_url"`
}

func githubInviteURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil {
		return ""
	}
	return u.String()
}

func readAccessPages[T any, V any](ctx context.Context, c *Client, path string, entry func(T) (string, V)) map[string]V {
	result := map[string]V{}
	seen := map[string]bool{}
	for path != "" {
		if seen[path] {
			return nil
		}
		seen[path] = true
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil || status != http.StatusOK {
			return nil
		}
		var payload []T
		if err := json.Unmarshal(data, &payload); err != nil || payload == nil {
			return nil
		}
		for _, item := range payload {
			name, value := entry(item)
			if name == "" {
				return nil
			}
			result[strings.ToLower(name)] = value
		}
		path = linkNext(header)
	}
	return result
}
