package gh

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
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

	PublicPullAccess       bool   `json:"-"`
	KnownPublic            bool   `json:"-"`
	KnownPrivate           bool   `json:"-"`
	MissingWithoutInvite   bool   `json:"-"`
	ExcludedFromOwnerWatch bool   `json:"-"`
	RenamedTo              string `json:"-"`
}

const accessQuery = `query($owner:String!,$name:String!){
	viewer{login}
	repository(owner:$owner,name:$name){nameWithOwner isPrivate isFork isArchived isDisabled viewerPermission pullRequests(first:1){totalCount}}
}`

type AccessCheck struct {
	client          *Client
	token           string
	login           string
	affiliatedOnce  sync.Once
	listed          atomic.Bool
	affiliated      RepoSource
	inviteMu        sync.Mutex
	invitations     map[string]accessInvite
	invitesComplete bool
	rateLimited     atomic.Bool
}

func (a *AccessCheck) Valid() bool { return a.login != "" && a.token == a.client.currentToken() }

// Invitations loads all pages once for the round, even when no repository
// was visible to the primary or affiliated endpoints.
func (a *AccessCheck) Invitations(ctx context.Context) ([]string, bool) {
	if !a.Valid() {
		return nil, false
	}
	a.invitation(ctx, "")
	a.inviteMu.Lock()
	defer a.inviteMu.Unlock()
	if a.invitations == nil {
		a.invitations = map[string]accessInvite{}
	}
	var names []string
	for name := range a.invitations {
		names = append(names, name)
	}
	return names, a.invitesComplete
}

func (a *AccessCheck) RateLimited() bool { return a.rateLimited.Load() }

func (a *AccessCheck) Reviewer() string { return a.login }

func (c *Client) NewAccessCheck(ctx context.Context) *AccessCheck {
	return c.NewRoundAccessCheck(ctx, nil)
}

// NewRoundAccessCheck carries only verified identity across a local read
// reserve. Neither failed affiliation pages nor invitation results may cross
// the round boundary. An actual identity request failure never falls back.
func (c *Client) NewRoundAccessCheck(ctx context.Context, previous *AccessCheck) *AccessCheck {
	for range 2 {
		token := c.currentToken()
		login, err := c.VerifyIdentity(ctx)
		if err != nil {
			if IsLocalRateReserve(err) && ctx.Err() == nil && previous != nil && previous.client == c && previous.Valid() {
				return &AccessCheck{client: c, token: previous.token, login: previous.login}
			}
			break
		}
		if c.currentToken() == token {
			return &AccessCheck{client: c, token: token, login: login}
		}
	}
	return &AccessCheck{client: c}
}

func (a *AccessCheck) Repo(ctx context.Context, owner, repo string, now time.Time, confirmMissing bool) RepoAccess {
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
				IsFork           bool
				IsArchived       bool
				IsDisabled       bool
				ViewerPermission json.RawMessage
				PullRequests     *struct{ TotalCount *int }
			}
		}
		Errors []struct {
			Type string `json:"type"`
			Path []any  `json:"path"`
		}
	}
	code, header, data, err := a.client.doRaw(ctx, http.MethodPost, "/graphql", payload, nil)
	if err == nil {
		if code >= 200 && code < 300 {
			err = json.Unmarshal(data, &response)
		} else {
			apiErr := parseAPIError(http.MethodPost, "/graphql", code, header, data, a.token)
			if apiErr.RateLimited {
				a.rateLimited.Store(true)
			}
			err = apiErr
		}
	}
	for _, failure := range response.Errors {
		if failure.Type == "RATE_LIMITED" {
			a.rateLimited.Store(true)
			return status
		}
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		a.rateLimited.Store(true)
	}
	base := status
	r := response.Data.Repository
	knownPublic := false
	verified := err == nil && len(response.Errors) == 0 && strings.EqualFold(response.Data.Viewer.Login, a.login) && r != nil && r.NameWithOwner != ""
	if verified && !strings.EqualFold(r.NameWithOwner, fullName) {
		if a.client.currentToken() == a.token {
			status.RenamedTo = r.NameWithOwner
		}
		return status
	}
	if verified && r.IsPrivate != nil {
		status.KnownPrivate = *r.IsPrivate
		knownPublic = !*r.IsPrivate
		if r.PullRequests != nil && r.PullRequests.TotalCount != nil {
			status.ReadPulls = AccessAvailable
			status.PublicPullAccess = knownPublic
		}
		var role string
		_ = json.Unmarshal(r.ViewerPermission, &role)
		switch role {
		case "ADMIN", "MAINTAIN", "WRITE", "TRIAGE":
			status.WriteReview = AccessAvailable
		case "READ":
			if *r.IsPrivate {
				status.WriteReview = AccessAvailable
			}
		}
	}
	if verified {
		status.ExcludedFromOwnerWatch = r.IsFork || r.IsArchived || r.IsDisabled
	}
	var invitesComplete bool
	if status.WriteReview != AccessAvailable && !IsTransient(err) {
		invite, ok, complete := a.invitation(ctx, fullName)
		invitesComplete = complete
		if ok {
			status.WriteReview, status.InviteURL = AccessPending, githubInviteURL(invite.HTMLURL)
			if invite.Repository.Private != nil {
				knownPublic = knownPublic || !*invite.Repository.Private
				status.KnownPrivate = status.KnownPrivate || *invite.Repository.Private
			}
		}
	}
	if a.client.currentToken() != a.token {
		return base
	}
	if status.WriteReview == AccessUndetermined && code == http.StatusOK && err == nil &&
		ctx.Err() == nil && strings.EqualFold(response.Data.Viewer.Login, a.login) && r == nil && len(response.Errors) > 0 {
		missing := true
		for _, failure := range response.Errors {
			if failure.Type != "NOT_FOUND" || len(failure.Path) != 1 || failure.Path[0] != "repository" {
				missing = false
				break
			}
		}
		status.MissingWithoutInvite = missing && invitesComplete
		if missing && confirmMissing {
			status.ReadPulls, status.WriteReview = AccessNoAccess, AccessNoAccess
		}
	}
	// COMMENT reviews don't require collaboration on a public repository.
	status.KnownPublic = knownPublic
	status.Blocked = !knownPublic && (status.WriteReview == AccessPending || status.WriteReview == AccessNoAccess)
	return status
}

func (a *AccessCheck) invitation(ctx context.Context, fullName string) (accessInvite, bool, bool) {
	if ctx.Err() != nil {
		return accessInvite{}, false, false
	}
	a.inviteMu.Lock()
	defer a.inviteMu.Unlock()
	if a.invitations == nil && ctx.Err() == nil && a.client.currentToken() == a.token {
		invitations, complete := readAccessPages(ctx, a.client, "/user/repository_invitations?per_page=100",
			func(item accessInvite) (string, accessInvite) {
				return item.Repository.FullName, item
			})
		if ctx.Err() == nil && a.client.currentToken() == a.token {
			a.invitations = invitations
			a.invitesComplete = complete
		}
	}
	invite, ok := a.invitations[strings.ToLower(fullName)]
	return invite, ok, a.invitesComplete
}

type accessRepo struct {
	FullName string `json:"full_name"`
	Private  *bool  `json:"private"`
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

func readAccessPages[T any, V any](ctx context.Context, c *Client, path string, entry func(T) (string, V)) (map[string]V, bool) {
	result := map[string]V{}
	seen := map[string]bool{}
	for path != "" {
		if seen[path] {
			return nil, false
		}
		seen[path] = true
		status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return nil, false
		}
		if status != http.StatusOK {
			if parseAPIError(http.MethodGet, path, status, header, data, c.currentToken()).Transient() {
				return nil, false
			}
			return map[string]V{}, false
		}
		var payload []T
		if err := json.Unmarshal(data, &payload); err != nil || payload == nil {
			return nil, false
		}
		for _, item := range payload {
			name, value := entry(item)
			if strings.TrimSpace(name) == "" {
				continue
			}
			result[strings.ToLower(name)] = value
		}
		path = linkNext(header)
	}
	return result, true
}
