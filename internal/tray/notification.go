package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

type notificationDetail struct {
	repo    string
	number  int
	loading bool
	notice  string
	errText string
	draft   *store.Draft
	preview string
	attempt *engine.AttemptView
}

func (n *notificationDetail) pullURL() string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", n.repo, n.number)
}

func (n *notificationDetail) prOnly() *notificationDetail {
	if n == nil {
		return nil
	}
	return &notificationDetail{repo: n.repo, number: n.number}
}

func (m *Model) OpenNotification(ctx context.Context, event Event) {
	var repo, draftID string
	var number int
	var attemptID string
	switch e := event.(type) {
	case EventDraftReady:
		repo, number, draftID = e.Repo, e.Number, e.DraftID
	case EventDraftPosted:
		repo, number, draftID = e.Repo, e.Number, e.DraftID
	case EventReviewError:
		repo, number, attemptID = e.Repo, e.Number, e.AttemptID
	default:
		return
	}
	pending := &notificationDetail{repo: strings.ToLower(repo), number: number, loading: true}
	mode := wbModePRs
	status, attempts, prs, drafts, _, _, _ := m.refreshSnapshot()
	for _, attention := range attentionItems(m.groupsFor(attempts, prs, drafts), status.RepoAccess) {
		if attention.Kind != AttentionAccess && strings.EqualFold(attention.Repo, pending.repo) && attention.Number == pending.number {
			mode = wbModeInbox
			break
		}
	}
	m.mu.Lock()
	m.SelectedRepo, m.SelectedNumber = pending.repo, number
	m.activePage, m.wbMode = PageWorkbench, mode
	m.notification = pending
	m.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		result := &notificationDetail{repo: pending.repo, number: pending.number}
		var err error
		switch {
		case draftID != "":
			var draft store.Draft
			draft, result.preview, err = m.client.DraftPreview(ctx, draftID, nil)
			if err == nil && draft.PublishIntent == nil && draft.Posted == nil {
				if dropped := m.DropList(draftID); dropped != nil && (len(dropped) > 0 || len(draft.RetryDrops) > 0) {
					draft, result.preview, err = m.client.DraftPreview(ctx, draftID, dropped)
				}
			}
			if err == nil && draft.ID == draftID && strings.EqualFold(draft.Owner+"/"+draft.Repo, repo) && draft.Number == number {
				result.draft = &draft
			}
		case attemptID != "":
			var attempt engine.AttemptView
			attempt, err = m.client.Attempt(ctx, attemptID)
			if err == nil && attempt.ID == attemptID {
				attemptRepo, attemptNumber := attemptPRParts(attempt)
				if strings.EqualFold(attemptRepo, repo) && attemptNumber == number {
					result.attempt = &attempt
				}
			}
		}
		if result.draft == nil && result.attempt == nil {
			result.notice = "notificationMissing"
			var apiErr *api.Error
			if err != nil && !(errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound) &&
				!errors.Is(err, store.ErrDraftNotFound) {
				result.notice = "notificationLoadFailed"
				result.errText = firstLine(err.Error())
			}
		}
		m.mu.Lock()
		current := m.notification == pending
		if current {
			m.notification = result
		}
		m.mu.Unlock()
		if current && m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func (m *Model) notificationView() *notificationDetail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.notification
}

func (m *Model) showNotificationPR(target *notificationDetail) {
	m.mu.Lock()
	current := m.notification == target
	if current {
		m.notification = target.prOnly()
	}
	m.mu.Unlock()
	if current && m.Redraw != nil {
		m.Redraw()
	}
}

func draftDisplayDrops(m *Model, draft *store.Draft) []string {
	if draft.PublishIntent != nil {
		return draft.PublishIntent.Dropped
	}
	if draft.Posted != nil {
		return draft.Posted.Dropped
	}
	return m.draftDropList(*draft)
}

func (m *Model) notificationObject(c *ui.Context, target *notificationDetail) {
	pal := pal(c)
	ui.Column(c).FillWidth().Gap(12).Children(func() {
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, prRef(target.repo, target.number)).FontSize(15).Bold().TextColor(pal.Text)
			if uiButtonSmall(c, m.Text("notificationViewPR"), btnSecondary).Clicked() {
				m.showNotificationPR(target)
			}
		})
		switch {
		case target.loading:
			ui.Text(c, m.Text("notificationLoading")).TextColor(pal.TextMuted)
		case target.attempt != nil:
			attempt := *target.attempt
			ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
				uiBadge(c, attemptStatusText(m, attempt), attemptTone(attempt)).Tooltip(attempt.ID)
				m.jobOpenLog(c, attempt)
			})
			_, _, _, drafts, _, _ := m.Snapshot()
			m.jobAttemptSections(c, attempt, drafts)
		case target.draft != nil:
			draft := target.draft
			ui.Text(c, fmt.Sprintf("%s: %s", m.Text("notificationDraft"), draft.ID)).FontSize(15).Bold().TextColor(pal.Text)
			ui.Text(c, fmt.Sprintf("%s · %s · %s", draft.Status, draft.CreatedAt.Local().Format(time.DateTime), draft.HeadSHA)).TextColor(pal.TextMuted)
			if draft.Posted != nil && strings.HasPrefix(draft.Posted.HTMLURL, "https://") {
				ui.Link(c, m.Text("notificationPostedReview"), draft.Posted.HTMLURL).TextColor(pal.Accent)
			}
			m.assessmentCard(c, *draft)
			if len(draft.Findings) > 0 {
				dropped := draftDisplayDrops(m, draft)
				uiSectionHeader(c, m.Text("findings"), fmt.Sprint(len(draft.Findings)))
				for _, f := range draft.Findings {
					kept := isPostableKind(f.Kind) && !slices.Contains(dropped, f.ID)
					m.findingCardForDraft(c, *draft, f, kept, false)
				}
			}
			ui.Text(c, target.preview).FontSize(13).LineHeight(1.45).TextColor(pal.Text)
		}
	})
}
