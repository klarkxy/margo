package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func (m *Model) ruleActionLabel(action string) string {
	switch strings.TrimSpace(action) {
	case store.RouteActionReview:
		return m.Text("ruleActionReview")
	case store.RouteActionSkip:
		return m.Text("ruleActionSkip")
	default:
		return m.Text("ruleActionModelOnly")
	}
}

func (m *Model) ruleActionTone(action string) tone {
	switch strings.TrimSpace(action) {
	case store.RouteActionReview:
		return toneSuccess
	case store.RouteActionSkip:
		return toneDanger
	default:
		return toneNeutral
	}
}

func (m *Model) ruleWhoTokenLabel(token string) string {
	neg := strings.HasPrefix(token, "!")
	core := strings.TrimPrefix(token, "!")
	label := core
	switch core {
	case store.RouteWhoMe:
		label = m.Text("ruleWhoMe")
	case store.RouteWhoRequested:
		label = m.Text("ruleWhoRequested")
	}
	if neg {
		return "!" + label
	}
	return label
}

func (m *Model) autoDiscoveryCard(c *ui.Context, pal palette, d discoveryRead) {
	owners, _, ownerErr := parseWatchOwners(m.cfgForm.WatchOwners)
	hasOwnerIssue := ownerErr != nil
	for _, issue := range store.ConfigIssues(m.cfgBase) {
		if issue.Code == "invalid_owner" && !m.cfgForm.ConfirmOwnerRepair {
			hasOwnerIssue = true
			break
		}
	}
	expanded := m.autoDiscoveryOpen || hasOwnerIssue
	summary := m.Text("ruleAutoDiscoveryEmpty")
	if len(owners) > 0 {
		summary = fmt.Sprintf(m.Text("ruleAutoDiscoverySummary"), len(owners)) + " · " + strings.Join(owners, ", ")
	}
	ui.Column(c).Key("repos:auto-discovery").FillWidth().Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.Surface, pal.Border)
	}).Children(func() {
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			if uiDisclosure(c, m.Text("ruleAutoDiscoveryTitle"), expanded).Clicked() {
				m.autoDiscoveryOpen = !expanded
			}
			ui.Text(c, summary).FontSize(12).TextColor(pal.TextMuted).Grow(1).Shrink(1).MinWidth(0).MaxLines(1).Ellipsis("...")
		})
		if expanded {
			m.ownerField(c, pal)
			m.ownerPanel(c, pal, d)
			m.sourceList(c, pal, d)
		}
	})
}

func (m *Model) repoPostAddStats(repo string, d discoveryRead) (openCount, reviewCount int, known bool) {
	key := store.RepoKey(repo)
	// Prefer live server PreviewWatch RepoHits when current.
	m.mu.Lock()
	previewValid := m.rulePreviewValid && m.rulePreviewRev == m.cfgRevision && m.rulePreviewEdit == m.cfgEditRev
	preview := m.rulePreview
	prs := m.prs
	m.mu.Unlock()
	if previewValid {
		for _, rh := range preview.RepoHits {
			if store.RepoKey(rh.Name) == key {
				return rh.OpenPRs, rh.ReviewPRs, true
			}
		}
	}
	// Fallback: check inventory open count + locally observed PRs for this repo.
	var invOpen *int
	for _, r := range d.inventory.Repos {
		if store.RepoKey(r.Name) == key && r.Scan == "success" && !r.Stale && r.OpenCount != nil {
			v := *r.OpenCount
			invOpen = &v
			break
		}
	}
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		cfg = m.cfgBase
	}
	routes := store.EffectiveRoutes(cfg)
	me := strings.TrimSpace(d.inventory.Login)
	if me == "" {
		me = strings.TrimSpace(cfg.GitHub.User)
	}
	obsOpen, obsReview := 0, 0
	for _, pr := range prs {
		if pr.State != "open" || store.RepoKey(pr.Key.FullName()) != key {
			continue
		}
		obsOpen++
		eval := store.EvaluateReviewRules(routes, store.RouteContext{
			RepoName:          pr.Key.FullName(),
			Author:            pr.Author,
			AuthorAssociation: pr.AuthorAssociation,
			Me:                me,
		})
		if eval.State == store.RuleEvalMatched && eval.Action == store.RouteActionReview {
			obsReview++
		}
	}
	if obsOpen > 0 {
		total := obsOpen
		if invOpen != nil && *invOpen > total {
			total = *invOpen
		}
		return total, obsReview, true
	}
	if invOpen != nil {
		return *invOpen, 0, true
	}
	return 0, 0, false
}

func (m *Model) renderPostAddRepoPrompt(c *ui.Context, pal palette, d discoveryRead) {
	repo := strings.TrimSpace(m.justAddedRepo)
	if repo == "" {
		return
	}
	if len(store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, repo)) == 0 {
		m.justAddedRepo = ""
		return
	}
	m.ensureRulePreview()
	openCount, reviewCount, known := m.repoPostAddStats(repo, d)
	msg := fmt.Sprintf(m.Text("repoPostAddPromptPending"), repo)
	if known {
		msg = fmt.Sprintf(m.Text("repoPostAddPrompt"), repo, openCount, reviewCount)
	}
	ui.Column(c).Key("repos:post-add-prompt").FillWidth().Padding(12, 14, 12, 14).Gap(8).Draw(func(p *ui.Painter, r ui.Rect) {
		drawPanel(p, r, pal.AccentSoft, pal.Accent)
	}).Children(func() {
		ui.Text(c, msg).FillWidth().FontSize(13).Bold().TextColor(pal.Text).MaxLines(3)
		ui.Row(c).FillWidth().Gap(8).Wrap().AlignItems(ui.Center).Children(func() {
			if uiButtonSmall(c, m.Text("repoPostAddQuickRule"), btnPrimary).Clicked() {
				m.createReviewAllRuleForRepo(repo)
			}
			if uiButtonSmall(c, m.Text("repoPostAddDismiss"), btnSecondary).Clicked() {
				m.justAddedRepo = ""
			}
		})
	})
}

func (m *Model) ensureRulePreview() {
	if m.client == nil || m.cfgRevision == "" {
		return
	}
	m.mu.Lock()
	if m.rulePreviewBusy || (m.rulePreviewValid && m.rulePreviewRev == m.cfgRevision && m.rulePreviewEdit == m.cfgEditRev) {
		m.mu.Unlock()
		return
	}
	m.rulePreviewBusy = true
	rev := m.cfgRevision
	editRev := m.cfgEditRev
	m.mu.Unlock()

	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		m.mu.Lock()
		m.rulePreviewBusy = false
		m.mu.Unlock()
		return
	}
	cfg.Routes = m.previewRoutes(cfg.Routes)
	m.Run(func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		p, err := m.client.PreviewWatch(ctx, cfg, rev)
		m.mu.Lock()
		m.rulePreviewBusy = false
		if err == nil {
			m.rulePreview = p
			m.rulePreviewRev = rev
			m.rulePreviewEdit = editRev
			m.rulePreviewValid = true
		}
		m.mu.Unlock()
		return nil
	})
}

// ruleLiveHitCounts returns per-rule open PR hit counts and unmatched count.
// Uses the server's POST /api/watch/preview when current, and falls back to
// evaluating currently observed open PRs locally so editing stays responsive.
func (m *Model) ruleLiveHitCounts() (hits []int, unmatched int, hasData bool) {
	routes := m.previewRoutes(m.cfgForm.Routes)
	m.mu.Lock()
	valid := m.rulePreviewValid && m.rulePreviewRev == m.cfgRevision && m.rulePreviewEdit == m.cfgEditRev
	preview := m.rulePreview
	prs := m.prs
	login := m.discovery.inventory.Login
	m.mu.Unlock()

	if valid && len(preview.RuleHits) == len(routes) {
		hits = make([]int, len(routes))
		for i, rh := range preview.RuleHits {
			hits[i] = rh.OpenPRs
		}
		return hits, preview.UnmatchedOpenPRs, true
	}

	openCount := 0
	for _, pr := range prs {
		if pr.State == "open" {
			openCount++
		}
	}
	if openCount == 0 {
		return nil, 0, false
	}
	hits = make([]int, len(routes))
	me := strings.TrimSpace(login)
	if me == "" {
		me = strings.TrimSpace(m.cfgBase.GitHub.User)
	}
	for _, pr := range prs {
		if pr.State != "open" {
			continue
		}
		ctx := store.RouteContext{
			RepoName:          pr.Key.FullName(),
			Author:            pr.Author,
			AuthorAssociation: pr.AuthorAssociation,
			Me:                me,
		}
		for i, r := range routes {
			if r.Action == "" && store.MatchRouteConditions(r, ctx) {
				hits[i]++
			}
		}
		d := store.EvaluateReviewRules(routes, ctx)
		switch d.State {
		case store.RuleEvalMatched:
			hits[d.Index]++
		case store.RuleEvalNoMatch:
			unmatched++
		}
	}
	return hits, unmatched, true
}

func (m *Model) renderRuleConditionChips(c *ui.Context, pal palette, route store.RouteConfig) {
	ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
		for _, w := range route.Who {
			uiBadge(c, m.Text("ruleWhoLabel")+": "+m.ruleWhoTokenLabel(w), toneInfo)
		}
		if len(route.Repos) > 0 {
			for _, repo := range route.Repos {
				uiCodeChip(c, repo)
			}
		} else if len(route.Who) == 0 && len(route.Authors) == 0 {
			uiBadge(c, m.Text("ruleChipAllRepos"), toneNeutral)
		}
		for _, a := range route.Authors {
			uiBadge(c, m.localizedAuthorToken(a), toneNeutral)
		}
		if route.Model != "" {
			uiBadge(c, m.Text("runPreviewModel")+": "+route.Model, toneAccent)
		}
		if route.Intensity != "" {
			uiBadge(c, m.Text("cfgIntensity")+": "+m.intensityValueLabel(route.Intensity), toneNeutral)
		}
		if route.Effort != "" {
			uiBadge(c, m.Text("runPreviewEffort")+": "+m.effortValueLabel(route.Effort), toneNeutral)
		}
	})
}

func (m *Model) ruleActionAndAutoPostEditor(c *ui.Context, pal palette, keyPrefix string, action *string, autoPost **bool, stagesChanges bool) {
	changed := func() {
		if stagesChanges {
			m.stageConfigEdit()
		} else {
			m.cfgEditRev++
		}
	}
	actions := []string{store.RouteActionReview, store.RouteActionSkip, ""}
	actIdx := slices.Index(actions, *action)
	if actIdx < 0 {
		actIdx = 2
	}
	prevAct := actIdx
	ui.Column(c).FillWidth().Gap(4).Children(func() {
		ui.Text(c, m.Text("ruleActionLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
		uiSegmented(c, &actIdx, []string{m.Text("ruleActionReview"), m.Text("ruleActionSkip"), m.Text("ruleActionModelOnly")}, keyPrefix+":action")
	})
	if actIdx != prevAct {
		*action = actions[actIdx]
		if *action == store.RouteActionSkip {
			*autoPost = nil
		}
		changed()
	}

	if *action != store.RouteActionSkip {
		apIdx := 0
		if *autoPost != nil {
			if **autoPost {
				apIdx = 2
			} else {
				apIdx = 1
			}
		}
		prevAP := apIdx
		ui.Column(c).FillWidth().Gap(4).Children(func() {
			ui.Text(c, m.Text("ruleAutoPostLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
			uiSegmented(c, &apIdx, []string{m.Text("ruleAutoPostFollow"), m.Text("ruleAutoPostOff"), m.Text("ruleAutoPostOn")}, keyPrefix+":autopost")
		})
		if apIdx != prevAP {
			switch apIdx {
			case 1:
				v := false
				*autoPost = &v
			case 2:
				v := true
				*autoPost = &v
			default:
				*autoPost = nil
			}
			changed()
		}
	}
}

func (m *Model) ruleWhoEditor(c *ui.Context, pal palette, who *[]string, stagesChanges bool) {
	changed := func() {
		if stagesChanges {
			m.stageConfigEdit()
		} else {
			m.cfgEditRev++
		}
	}
	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Text(c, m.Text("ruleWhoLabel")).FontSize(12).Bold().TextColor(pal.TextMuted)
		ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
			for _, token := range []string{store.RouteWhoMe, store.RouteWhoRequested} {
				active := slices.Contains(*who, token)
				if uiButtonChoice(c, m.ruleWhoTokenLabel(token), active).Clicked() {
					if active {
						*who = slices.DeleteFunc(slices.Clone(*who), func(s string) bool { return s == token })
						if len(*who) == 0 {
							*who = nil
						}
					} else {
						*who = append(slices.Clone(*who), token)
					}
					changed()
				}
			}
		})
	})
}

func (m *Model) ruleRoleChipsEditor(c *ui.Context, pal palette, authors *[]string, creating bool) {
	ui.Column(c).FillWidth().Gap(5).Children(func() {
		ui.Text(c, m.Text("ruleAuthorsChipsHint")).FontSize(12).Bold().TextColor(pal.TextMuted)
		ui.Row(c).FillWidth().Wrap().Gap(5).Children(func() {
			for _, role := range knownRoles {
				role := role
				active := slices.ContainsFunc(*authors, func(a string) bool { return strings.EqualFold(a, role) })
				if uiButtonChoice(c, m.roleLabel(role), active).Clicked() {
					if active {
						*authors = slices.DeleteFunc(slices.Clone(*authors), func(a string) bool { return strings.EqualFold(a, role) })
						if len(*authors) == 0 {
							*authors = nil
						}
					} else {
						*authors = append(slices.Clone(*authors), role)
					}
					if creating {
						m.cfgForm.NewRouteAuthors = strings.Join(*authors, ", ")
						m.cfgEditRev++
					} else {
						m.stageConfigEdit()
					}
				}
			}
		})
	})
}
