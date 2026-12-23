package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

const inviteAcceptTimeout = 25 * time.Second

type repoInviteHelperKind uint8

const (
	inviteHelperNoAccess repoInviteHelperKind = iota
	inviteHelperUnlisted
	inviteHelperPending
)

type repoInviteUIState struct {
	inFlightRepo string
	lastRepo     string
	lastOK       bool
	lastMessage  string
	copiedLogin  string
}

func repoSettingsAccessURL(name string) string {
	name = strings.TrimSpace(name)
	if !store.ValidRepoName(name) {
		return ""
	}
	owner, repo, ok := strings.Cut(name, "/")
	if !ok {
		return ""
	}
	return "https://github.com/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/settings/access"
}

func repoHasPendingInvite(r api.WatchRepo) bool {
	if r.ReadPulls == "pending_invitation" || r.WriteReview == "pending_invitation" {
		return true
	}
	return slices.Contains(r.Sources, "invitation") && r.ReadPulls != "available" && r.WriteReview != "available"
}

func repoHasAccessIssue(r api.WatchRepo) bool {
	return r.ReadPulls == "no_access" || r.WriteReview == "no_access" || repoHasPendingInvite(r)
}

func (m *Model) inviteSnapshot() repoInviteUIState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inviteState
}

func (m *Model) formatInviteError(err error, repo, login string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return m.Text("inviteTimeout")
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		if apiErr.Code == "invitation_not_found" {
			if strings.TrimSpace(login) != "" {
				return fmt.Sprintf(m.Text("inviteNotFound"), repo, login)
			}
			return fmt.Sprintf(m.Text("inviteNotFoundAnon"), repo)
		}
		if apiErr.Status == http.StatusNotFound && apiErr.Code == "" {
			return m.Text("inviteLegacyService")
		}
		if (apiErr.Status == http.StatusTooManyRequests || apiErr.Code == "rate_limited") && apiErr.RetryAfter > 0 {
			return fmt.Sprintf(m.Text("inviteRateLimited"), apiErr.RetryAfter)
		}
	}
	return err.Error()
}

func (m *Model) acceptRepoInvitation(repo, login string) {
	repo = strings.TrimSpace(repo)
	key := store.RepoKey(repo)
	if key == "" {
		return
	}
	m.mu.Lock()
	if m.inviteState.inFlightRepo != "" {
		m.mu.Unlock()
		return
	}
	m.inviteState.inFlightRepo = key
	if m.inviteState.lastRepo == key {
		m.inviteState.lastMessage = ""
	}
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
	m.Run(func(ctx context.Context) error {
		callCtx, cancel := context.WithTimeout(ctx, inviteAcceptTimeout)
		defer cancel()
		res, err := m.client.AcceptRepoInvitation(callCtx, repo)
		var ok bool
		var msg string
		if err != nil {
			msg = m.formatInviteError(err, repo, login)
		} else {
			accepted := res.Repo
			if accepted == "" {
				accepted = repo
			}
			ok = true
			if res.Refresh != nil {
				msg = fmt.Sprintf(m.Text("inviteAccepted"), accepted)
			} else {
				msg = fmt.Sprintf(m.Text("inviteAcceptedNoRefresh"), accepted)
			}
		}
		m.mu.Lock()
		m.inviteState.inFlightRepo = ""
		m.inviteState.lastRepo = key
		m.inviteState.lastOK = ok
		m.inviteState.lastMessage = msg
		if ok && res.Refresh != nil {
			m.rediscovery = *res.Refresh
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
		return nil
	})
}

func (m *Model) copyReviewerButton(c *ui.Context, login string) {
	login = strings.TrimSpace(login)
	if login == "" {
		return
	}
	st := m.inviteSnapshot()
	label := fmt.Sprintf(m.Text("inviteCopyLogin"), login)
	if st.copiedLogin == login {
		label = fmt.Sprintf(m.Text("inviteCopiedLogin"), login)
	}
	if uiButtonSmall(c, label, btnSecondary).Key("copy-login:" + strings.ToLower(login)).Clicked() {
		c.WriteClipboard(login)
		m.mu.Lock()
		m.inviteState.copiedLogin = login
		m.mu.Unlock()
	}
}

func (m *Model) acceptInviteButton(c *ui.Context, repo, login string, primary bool) {
	key := store.RepoKey(repo)
	if key == "" {
		return
	}
	st := m.inviteSnapshot()
	busy := st.inFlightRepo != ""
	label := m.Text("inviteAccept")
	if st.inFlightRepo == key {
		label = m.Text("inviteAccepting")
	}
	variant := btnSecondary
	if primary && !busy {
		variant = btnPrimary
	}
	if uiButtonSmall(c, label, variant).Key("accept-invite:" + key).Disabled(busy).Clicked() {
		m.acceptRepoInvitation(repo, login)
	}
}

func (m *Model) repoInviteFeedback(c *ui.Context, pal palette, repo string) {
	key := store.RepoKey(repo)
	st := m.inviteSnapshot()
	if key == "" || st.lastRepo != key || st.lastMessage == "" {
		return
	}
	color := pal.Danger
	if st.lastOK {
		color = pal.Success
	}
	ui.Text(c, st.lastMessage).FillWidth().FontSize(12).TextColor(color)
}

func (m *Model) repoInviteHelper(c *ui.Context, pal palette, repo, login string, kind repoInviteHelperKind) {
	login = strings.TrimSpace(login)
	settingsURL := repoSettingsAccessURL(repo)
	if login == "" || settingsURL == "" {
		return
	}
	pendingInvite := kind == inviteHelperPending
	ui.Column(c).Key("invite-helper:"+store.RepoKey(repo)).FillWidth().Padding(8, 10, 8, 10).Gap(6).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		switch kind {
		case inviteHelperPending:
			ui.Text(c, fmt.Sprintf(m.Text("inviteHintPending"), repo)).FillWidth().FontSize(12).TextColor(pal.Text)
		case inviteHelperUnlisted:
			ui.Text(c, fmt.Sprintf(m.Text("inviteHintUnlisted"), login)).FillWidth().FontSize(12).TextColor(pal.TextMuted)
		default:
			ui.Text(c, fmt.Sprintf(m.Text("inviteHintPrivate"), login)).FillWidth().FontSize(12).TextColor(pal.TextMuted)
		}
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			if !pendingInvite {
				m.copyReviewerButton(c, login)
				ui.Link(c, m.Text("inviteOpenSettings"), settingsURL).TextColor(pal.Accent)
			}
			m.acceptInviteButton(c, repo, login, pendingInvite)
		})
		m.repoInviteFeedback(c, pal, repo)
	})
}
