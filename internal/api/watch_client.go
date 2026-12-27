package api

import (
	"context"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

type WatchInventory = engine.WatchInventory
type WatchSummary = engine.WatchSummary
type WatchOwner = engine.WatchOwner
type WatchRepo = engine.WatchRepo
type WatchPreview = engine.WatchPreview
type WatchRuleHit = engine.WatchRuleHit
type WatchRepoPreview = engine.WatchRepoPreview
type WatchRefresh = engine.WatchRefresh

func (c *Client) WatchRepos(ctx context.Context) (WatchInventory, error) {
	var out WatchInventory
	return out, c.do(ctx, "GET", "/api/watch/repos", nil, &out)
}

func (c *Client) PreviewWatch(ctx context.Context, cfg store.Config, revision string) (WatchPreview, error) {
	var out WatchPreview
	return out, c.do(ctx, "POST", "/api/watch/preview", configUpdate{Config: &cfg, Revision: revision}, &out)
}

func (c *Client) RefreshWatch(ctx context.Context) (WatchRefresh, error) {
	var out WatchRefresh
	return out, c.do(ctx, "POST", "/api/watch/refresh", struct{}{}, &out)
}

const acceptInvitationAsPath = "/api/watch/invitations/accept-as"

func (c *Client) AcceptRepoInvitationAs(ctx context.Context, repo, login string) (AcceptInvitationResult, error) {
	var out AcceptInvitationResult
	err := c.do(ctx, "POST", acceptInvitationAsPath, map[string]string{"repo": repo, "expected_login": login}, &out)
	return out, err
}

func (c *Client) AcceptRepoInvitation(ctx context.Context, repo string) (AcceptInvitationResult, error) {
	var out AcceptInvitationResult
	return out, c.do(ctx, "POST", "/api/watch/invitations/accept", map[string]string{"repo": repo}, &out)
}
