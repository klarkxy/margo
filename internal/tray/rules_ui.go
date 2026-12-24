package tray

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

func (m *Model) autoPostSourceLabel(src string) string {
	trimmed := strings.TrimSpace(src)
	if trimmed == "" || trimmed == "watch.auto_post" || trimmed == "watch" {
		return m.Text("sourceGlobalDefault")
	}
	return m.localizedResolutionSource(strings.TrimSuffix(trimmed, ".auto_post"))
}

func (m *Model) rulePreviewCandidate(includeDraft bool) (store.Config, string, bool) {
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		return store.Config{}, "", false
	}
	if includeDraft {
		cfg.Routes = m.previewRoutes(cfg.Routes)
	}
	return cfg, m.rulePreviewCacheKey(cfg), true
}

func (m *Model) rulePreviewCacheKey(cfg store.Config) string {
	m.mu.Lock()
	invVer := m.status.InventoryVersion
	if invVer == "" {
		invVer = m.discovery.inventory.InventoryVersion
	}
	snapVer := m.status.SnapshotVersion
	readiness := m.status.Readiness
	login := m.discovery.inventory.Login
	pullsVer := m.pullsVersion
	m.mu.Unlock()
	payload, _ := json.Marshal(struct {
		Rev      string              `json:"rev"`
		Inv      string              `json:"inv"`
		Snap     uint64              `json:"snap"`
		Ready    string              `json:"ready"`
		Login    string              `json:"login"`
		Pulls    string              `json:"pulls"`
		Owners   []string            `json:"owners"`
		Repos    []store.RepoConfig  `json:"repos"`
		Routes   []store.RouteConfig `json:"routes"`
		AutoPost bool                `json:"auto_post"`
		User     string              `json:"user"`
	}{
		Rev:      m.cfgRevision,
		Inv:      invVer,
		Snap:     snapVer,
		Ready:    readiness,
		Login:    login,
		Pulls:    pullsVer,
		Owners:   cfg.Watch.Owners,
		Repos:    cfg.Repos,
		Routes:   cfg.Routes,
		AutoPost: cfg.Watch.AutoPost,
		User:     cfg.GitHub.User,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

func (m *Model) repoPostAddStats(repo string, d discoveryRead) (openCount, reviewCount, unknownCount int, known bool) {
	key := store.RepoKey(repo)
	// Require live server PreviewWatch so open PR / rule evaluation counts are
	// never fabricated from incomplete local PRView fields. Evaluate against
	// staged/saved rules only (never an unsaved new-rule draft on another tab).
	_, previewKey, ok := m.rulePreviewCandidate(false)
	if !ok {
		return 0, 0, 0, false
	}
	m.mu.Lock()
	previewValid := m.rulePreviewValid && m.rulePreviewKey == previewKey
	preview := m.rulePreview
	m.mu.Unlock()
	if !previewValid {
		return 0, 0, 0, false
	}
	for _, rh := range preview.RepoHits {
		if store.RepoKey(rh.Name) == key {
			if rh.Complete || preview.UnknownCountsKnown {
				return rh.OpenPRs, rh.ReviewPRs, rh.UnknownPRs, true
			}
			return 0, 0, 0, false
		}
	}
	if !preview.UnknownCountsKnown {
		return 0, 0, 0, false
	}
	// If the server preview succeeded and inventory confirmed this repo was
	// scanned cleanly with 0 open PRs, report 0/0; otherwise stay pending.
	for _, r := range d.inventory.Repos {
		if store.RepoKey(r.Name) == key && r.Scan == "success" && !r.Stale && r.OpenCount != nil && *r.OpenCount == 0 {
			return 0, 0, 0, true
		}
	}
	return 0, 0, 0, false
}

func (m *Model) renderPostAddRepoPrompt(c *ui.Context, pal palette, d discoveryRead) {
	repo := strings.TrimSpace(m.justAddedRepo)
	if repo == "" {
		return
	}
	ids := store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, repo)
	if len(ids) == 0 || m.cfgForm.Repos[ids[0]].EffectiveWatchMode() == store.RepoWatchExclude {
		m.justAddedRepo = ""
		return
	}
	baseIds := store.RepoIndices(m.cfgBase, repo)
	savedPolled := len(baseIds) == 1 && m.cfgBase.Repos[baseIds[0]].EffectiveWatchMode() == store.RepoWatchInclude
	m.ensureRulePreview(false)
	openCount, reviewCount, unknownCount, known := m.repoPostAddStats(repo, d)
	msg := fmt.Sprintf(m.Text("repoPostAddPromptStaged"), repo)
	if savedPolled {
		msg = fmt.Sprintf(m.Text("repoPostAddPromptPending"), repo)
	}
	if known {
		if unknownCount > 0 {
			msg = fmt.Sprintf(m.Text("repoPostAddPromptUnknown"), repo, openCount, reviewCount, unknownCount)
		} else {
			msg = fmt.Sprintf(m.Text("repoPostAddPrompt"), repo, openCount, reviewCount)
		}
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

func (m *Model) retryRulePreview(includeDraft bool) {
	m.mu.Lock()
	m.rulePreviewAttemptKey = ""
	m.rulePreviewErr = nil
	m.mu.Unlock()
	m.ensureRulePreview(includeDraft)
}

func (m *Model) ensureRulePreview(includeDraft bool) {
	if m.client == nil || m.cfgRevision == "" {
		return
	}
	cfg, key, ok := m.rulePreviewCandidate(includeDraft)
	if !ok {
		return
	}
	m.mu.Lock()
	if m.rulePreviewBusy || (m.rulePreviewValid && m.rulePreviewKey == key) || m.rulePreviewAttemptKey == key {
		m.mu.Unlock()
		return
	}
	m.rulePreviewBusy = true
	m.rulePreviewAttemptKey = key
	m.rulePreviewErr = nil
	rev := m.cfgRevision
	wantInv := m.status.InventoryVersion
	if wantInv == "" {
		wantInv = m.discovery.inventory.InventoryVersion
	}
	wantLogin := m.discovery.inventory.Login
	m.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		defer cancel()
		p, err := m.client.PreviewWatch(ctx, cfg, rev)
		m.mu.Lock()
		m.rulePreviewBusy = false
		if err != nil {
			m.rulePreviewErr = err
		} else if (wantInv != "" && p.InventoryVersion != "" && p.InventoryVersion != wantInv) ||
			(wantLogin != "" && p.Login != "" && !strings.EqualFold(p.Login, wantLogin)) {
			// Snapshot generation or active account changed mid-flight; keep
			// rulePreviewAttemptKey so we wait for Refresh to advance the key
			// instead of spinning in a tight retry loop.
			m.rulePreviewErr = nil
		} else {
			m.rulePreview = p
			m.rulePreviewKey = key
			m.rulePreviewValid = true
			m.rulePreviewErr = nil
		}
		m.mu.Unlock()
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

// ruleLiveHitCounts returns per-rule open PR hit counts, per-rule unknown/pending
// counts, unmatched count, total unknown count, whether valid preview data is
// available for the current rules, and any preview error for the current key.
func (m *Model) ruleLiveHitCounts() (hits, ruleUnknown []int, unmatched, unknown int, hasData bool, previewErr error) {
	cfg, key, ok := m.rulePreviewCandidate(m.routeAddOpen)
	if !ok {
		return nil, nil, 0, 0, false, nil
	}
	m.mu.Lock()
	valid := m.rulePreviewValid && m.rulePreviewKey == key
	preview := m.rulePreview
	if !m.rulePreviewBusy && m.rulePreviewAttemptKey == key {
		previewErr = m.rulePreviewErr
	}
	m.mu.Unlock()

	if valid && preview.UnknownCountsKnown && len(preview.RuleHits) == len(cfg.Routes) {
		hits = make([]int, len(cfg.Routes))
		ruleUnknown = make([]int, len(cfg.Routes))
		for i, rh := range preview.RuleHits {
			hits[i] = rh.OpenPRs
			ruleUnknown[i] = rh.UnknownPRs
		}
		return hits, ruleUnknown, preview.UnmatchedOpenPRs, preview.UnknownOpenPRs, true, nil
	}
	return nil, nil, 0, 0, false, previewErr
}

func (m *Model) renderRuleConditionChips(c *ui.Context, pal palette, route store.RouteConfig, rowIndex ...int) {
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
	})
	if route.Action == store.RouteActionReview && route.AutoPost == nil {
		ui.Text(c, m.Text("rulePostInherits")).FontSize(12).TextColor(pal.TextMuted)
	}
	if route.Model == "" && route.Intensity == "" && route.Effort == "" && route.Plan == "" && route.Timeout == "" {
		return
	}
	index := 0
	if len(rowIndex) > 0 {
		index = rowIndex[0]
	}
	key := fmt.Sprintf("rule-card:overrides:%d", index)
	open := m.IsExpanded(key)
	if uiDisclosure(c, m.Text("ruleModelOptions"), open).Key(key).Label(fmt.Sprintf("%s #%d", m.Text("ruleModelOptions"), index+1)).Clicked() {
		m.SetExpanded(key, !open)
	}
	if !open {
		return
	}
	ui.Row(c).FillWidth().Wrap().Gap(6).AlignItems(ui.Center).Children(func() {
		if route.Model != "" {
			uiBadge(c, m.Text("runPreviewModel")+": "+route.Model, toneAccent)
		}
		if route.Intensity != "" {
			uiBadge(c, m.Text("cfgIntensity")+": "+m.intensityValueLabel(route.Intensity), toneNeutral)
		}
		if route.Effort != "" {
			uiBadge(c, m.Text("runPreviewEffort")+": "+m.effortValueLabel(route.Effort), toneNeutral)
		}
		if route.Plan != "" {
			uiBadge(c, m.Text("runPreviewPlan")+": "+m.planValueLabel(route.Plan), toneNeutral)
		}
		if route.Timeout != "" {
			uiBadge(c, m.Text("cfgTimeout")+": "+route.Timeout, toneNeutral)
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
		uiSegmentedCompact(c, &actIdx, []string{m.Text("ruleActionReview"), m.Text("ruleActionSkip"), m.Text("ruleActionModelOnly")}, keyPrefix+":action")
	})
	if actIdx != prevAct {
		*action = actions[actIdx]
		if *action == store.RouteActionSkip {
			*autoPost = nil
		}
		changed()
	}

	if *action == store.RouteActionSkip {
		ui.Text(c, m.Text("ruleSkipOutcome")).FillWidth().FontSize(12).TextColor(pal.TextMuted)
	} else {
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
			uiSegmentedCompact(c, &apIdx, []string{m.Text("ruleAutoPostFollow"), m.Text("ruleAutoPostOff"), m.Text("ruleAutoPostOn")}, keyPrefix+":autopost")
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
		outcome := []string{"rulePostInherits", "rulePostLocalOutcome", "repoPostConditions"}[apIdx]
		if *action == "" {
			ui.Text(c, m.Text("ruleOverrideOutcome")).FillWidth().FontSize(12).TextColor(pal.TextMuted)
		}
		ui.Text(c, m.Text(outcome)).FillWidth().FontSize(12).TextColor(pal.TextMuted)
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
					next := slices.Clone(*who)
					if active {
						next = slices.DeleteFunc(next, func(s string) bool { return s == token })
					} else {
						// Strip any contradictory negation (!token) before adding positive token.
						neg := "!" + token
						next = slices.DeleteFunc(next, func(s string) bool { return s == neg })
						next = append(next, token)
					}
					if len(next) == 0 {
						next = nil
					}
					*who = next
					changed()
				}
			}
			// Show existing negated who tokens so the user can see and remove them.
			for _, token := range slices.Clone(*who) {
				if !strings.HasPrefix(token, "!") {
					continue
				}
				negToken := token
				if uiButtonChoice(c, m.ruleWhoTokenLabel(negToken), true).Clicked() {
					next := slices.DeleteFunc(slices.Clone(*who), func(s string) bool { return s == negToken })
					if len(next) == 0 {
						next = nil
					}
					*who = next
					changed()
				}
			}
		})
	})
}

func (m *Model) ruleRoleChipsEditor(c *ui.Context, pal palette, authors *[]string, creating bool) {
	syncAuthors := func() {
		if creating {
			m.cfgForm.NewRouteAuthors = strings.Join(*authors, ", ")
			m.cfgEditRev++
		} else {
			m.stageConfigEdit()
		}
	}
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
						neg := "!" + role
						next := slices.DeleteFunc(slices.Clone(*authors), func(a string) bool { return strings.EqualFold(a, neg) })
						*authors = append(next, role)
					}
					syncAuthors()
				}
			}
			// Show existing negated role tokens so users can inspect and remove them.
			for _, token := range slices.Clone(*authors) {
				if !strings.HasPrefix(token, "!") || !store.IsGitHubAuthorRole(strings.TrimPrefix(token, "!")) {
					continue
				}
				negToken := token
				if uiButtonChoice(c, "!"+m.roleLabel(strings.ToUpper(strings.TrimPrefix(negToken, "!"))), true).Clicked() {
					next := slices.DeleteFunc(slices.Clone(*authors), func(a string) bool { return strings.EqualFold(a, negToken) })
					if len(next) == 0 {
						next = nil
					}
					*authors = next
					syncAuthors()
				}
			}
		})
	})
}
