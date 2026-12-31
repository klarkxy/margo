package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

const assistantStreamPattern = "GET /api/assistant/stream"

type apiAssistantBackend struct {
	h          *Handler
	configFile *ConfigFile
}

func (b *apiAssistantBackend) LoadConfig() (store.Config, string, string, error) {
	if b.configFile.LoadSnapshot != nil {
		return b.configFile.LoadSnapshot()
	}
	cfg, rev, err := b.configFile.Load()
	return cfg, rev, rev, err
}

func (b *apiAssistantBackend) SaveConfig(ctx context.Context, next store.Config, revision string) (store.Config, string, error) {
	for i := range next.Repos {
		next.Repos[i].Name = strings.TrimSpace(next.Repos[i].Name)
	}
	previous, _, loadErr := b.configFile.Load()
	if loadErr != nil && b.configFile.Raw != nil {
		if raw, rerr := b.configFile.Raw(); rerr == nil {
			var rawCfg store.Config
			if json.Unmarshal(raw, &rawCfg) == nil {
				previous = rawCfg
			}
		}
	}
	if issues := store.ValidateConfigDraft(next); len(issues) > 0 {
		return store.Config{}, "", fmt.Errorf("%w: %s: %s", store.ErrInvalidConfig, issues[0].Field, issues[0].Message)
	}
	if err := store.ValidateModelTransition(previous, next); err != nil {
		return store.Config{}, "", err
	}
	if (b.h.onGitHubChanged != nil || b.h.newGitHub != nil) && next.AnyAutoPostEnabled() {
		cur := b.h.currentGitHub()
		prevUser := strings.TrimSpace(previous.GitHub.User)
		if cur != nil {
			prevUser = strings.TrimSpace(cur.User)
		}
		nextUser := strings.TrimSpace(next.GitHub.User)
		if !strings.EqualFold(prevUser, nextUser) || (cur == nil && nextUser != "") {
			next.DisableAllAutoPost()
		}
	}
	if err := ctx.Err(); err != nil {
		return store.Config{}, "", err
	}
	newRev, _, err := b.h.providerCleanup.save(b.configFile, next, revision)
	if err != nil {
		return store.Config{}, "", err
	}
	b.h.tryApplyConfiguredGitHub(ctx, next.GitHub)
	if b.h.engine != nil {
		b.h.engine.ConfigChanged()
	}
	return next, newRev, nil
}

func (b *apiAssistantBackend) PreviewWatch(cfg store.Config, revision string) (assistant.WatchPreview, error) {
	snap := b.h.engine.Snapshot()
	if snap.Readiness != "ready" || snap.Watch.ConfigRevision == "" {
		return assistant.WatchPreview{}, errors.New("discovery is unavailable; wait for service readiness")
	}
	prev, err := snap.PreviewWatch(cfg, revision)
	if err != nil {
		return assistant.WatchPreview{}, err
	}
	return assistant.WatchPreview{
		Login:                prev.Login,
		InventoryVersion:     prev.InventoryVersion,
		Added:                slices.Clone(prev.Added),
		Removed:              slices.Clone(prev.Removed),
		UnknownOwners:        slices.Clone(prev.UnknownOwners),
		UnknownOpenPRs:       prev.UnknownOpenPRs,
		UnknownCountsKnown:   prev.UnknownCountsKnown,
		RequiresConfirmation: prev.RequiresConfirmation,
	}, nil
}

func (b *apiAssistantBackend) TestRules(cfg store.Config, ref, author string) ([]store.EffectiveSetting, error) {
	return testRules(RuleTest{Config: cfg, Ref: ref, Author: author}, b.h.engine.Snapshot())
}

func (b *apiAssistantBackend) Status(ctx context.Context) (any, error) {
	snap := b.h.engine.Snapshot()
	now := time.Now()
	summary := b.h.engine.StatusSummary(now)
	cfg, _, _, _ := b.LoadConfig()
	settings, _ := store.ResolveWatch(cfg)
	ready := 0
	for _, pv := range snap.PRs {
		if pv.Action == policy.ActionRun {
			ready++
		}
	}
	out := map[string]any{
		"version":       buildVersion,
		"readiness":     snap.Readiness,
		"paused":        snap.Paused,
		"running":       snap.Running,
		"concurrency":   snap.Concurrency,
		"ready":         ready,
		"github_user":   b.h.activeGitHubUser(),
		"default_model": cfg.Model,
		"watch": map[string]any{
			"hour":                   summary.WatchHour,
			"hour_limit":             settings.PerHour,
			"day":                    summary.WatchDay,
			"day_limit":              settings.PerDay,
			"day_tokens":             summary.DayTokens,
			"day_token_limit":        settings.TokensPerDay,
			"owner_day_tokens":       summary.OwnerDayTokens,
			"owner_day_token_limits": summary.OwnerDayTokenLimits,
		},
		"attempts": summary.Attempts,
	}
	if b.h.pool != nil {
		out["workers"] = b.h.pool.Snapshot()
	}
	if b.h.watcher != nil {
		wh := b.h.watcher.Health()
		out["last_successful_poll_at"] = wh.LastSuccessfulPollAt
		out["poll_summary"] = wh.PollSummary
	}
	return out, nil
}

func (b *apiAssistantBackend) ListProviders(ctx context.Context) (any, error) {
	cfg, _, _, err := b.LoadConfig()
	if err != nil {
		return nil, err
	}
	return providerStatuses(cfg), nil
}

func (b *apiAssistantBackend) ListRepos(_ context.Context, filter, query string) (any, error) {
	cfg, _, _, err := b.LoadConfig()
	if err != nil {
		return nil, err
	}
	snap := b.h.engine.Snapshot()
	inv := snap.Watch
	resolver := watch.NewScopeResolver(cfg)
	q := strings.ToLower(strings.TrimSpace(query))
	filter = strings.ToLower(strings.TrimSpace(filter))
	if filter == "" {
		filter = "all"
	}

	type repoItem struct {
		Name        string   `json:"name"`
		Watched     bool     `json:"watched"`
		Problem     bool     `json:"problem,omitempty"`
		OpenPRs     *int     `json:"open_prs,omitempty"`
		Sources     []string `json:"sources,omitempty"`
		Flags       []string `json:"flags,omitempty"`
		ReadPulls   string   `json:"read_pulls,omitempty"`
		WriteReview string   `json:"write_review,omitempty"`
		ErrorCode   *string  `json:"error_code,omitempty"`
		HoldReason  string   `json:"hold_reason,omitempty"`
		ScopeReason string   `json:"scope_reason,omitempty"`
	}

	all := slices.Clone(inv.Repos)
	seen := map[string]bool{}
	for _, r := range all {
		seen[store.RepoKey(r.Name)] = true
	}
	for _, r := range cfg.Repos {
		k := store.RepoKey(r.Name)
		if !seen[k] {
			all = append(all, engine.WatchRepo{Name: r.Name, ScopeReason: "pending_discovery"})
			seen[k] = true
		}
	}

	var rows []repoItem
	for _, r := range all {
		key := store.RepoKey(r.Name)
		if q != "" && !strings.Contains(key, q) {
			continue
		}
		facts := watch.RepoFacts{
			Listed:            slices.Contains(r.Sources, "owner"),
			Disabled:          slices.Contains(r.Flags, "disabled"),
			Archived:          slices.Contains(r.Flags, "archived"),
			Fork:              slices.Contains(r.Flags, "fork"),
			Invitation:        slices.Contains(r.Sources, "invitation"),
			Blocked:           r.ScopeReason == "retained_blocked",
			PreviouslyInScope: r.InScope,
		}
		scope := resolver.Resolve(r.Name, facts)
		problem := r.Stale || r.ErrorCode != nil || r.AutoHoldReason != "" ||
			r.Scan == "blocked" || r.Scan == "failed" || r.Scan == "rate_limited" ||
			r.ReadPulls == "no_access" || r.WriteReview == "no_access" ||
			r.ReadPulls == "pending_invitation" || r.WriteReview == "pending_invitation" ||
			slices.Contains(r.Sources, "invitation")
		switch filter {
		case "watched":
			if !scope.InScope {
				continue
			}
		case "excluded":
			if scope.InScope {
				continue
			}
		case "problem":
			if !problem {
				continue
			}
		}
		rows = append(rows, repoItem{
			Name:        r.Name,
			Watched:     scope.InScope,
			Problem:     problem,
			OpenPRs:     r.OpenCount,
			Sources:     r.Sources,
			Flags:       r.Flags,
			ReadPulls:   r.ReadPulls,
			WriteReview: r.WriteReview,
			ErrorCode:   r.ErrorCode,
			HoldReason:  r.AutoHoldReason,
			ScopeReason: scope.ScopeReason,
		})
	}
	return map[string]any{
		"watch_owners":  cfg.Watch.Owners,
		"include_forks": cfg.Watch.IncludeForks,
		"total":         len(rows),
		"repos":         rows,
		"repo_configs":  cfg.Repos,
		"owner_configs": cfg.Owners,
		"routes":        cfg.Routes,
		"people":        cfg.People,
	}, nil
}

func (b *apiAssistantBackend) ListPulls(ctx context.Context, filter, repo, query string, limit int) (any, error) {
	snap := b.h.engine.Snapshot()
	book := b.h.engine.Book()
	now := time.Now()
	scope := assistantReviews(snap)
	pending := b.reviewDrafts(ctx, scope, nil)
	hasDraft := make(map[state.PRKey]bool, len(pending))
	for _, d := range pending {
		hasDraft[state.NewPRKey(d.Owner, d.Repo, d.Number)] = true
	}
	pulls := []engine.PRView{}
	for _, row := range snap.PRs {
		pv := scope.pull(*row, hasDraft[row.Key])
		if pv == nil {
			continue
		}
		if pv.State == "closed" {
			if pv.Running != nil || hasDraft[pv.Key] {
				pulls = append(pulls, *pv)
			}
			continue
		}
		if pv.State == "open" || pv.Request != nil || pv.Running != nil || hasDraft[pv.Key] || hasRecentFailedAttempt(*pv, book, now) {
			pulls = append(pulls, *pv)
		}
	}
	wb := workbenchPulls(pulls, pending)
	filter = strings.ToLower(strings.TrimSpace(filter))
	repoFilter := strings.ToLower(strings.TrimSpace(repo))
	q := strings.ToLower(strings.TrimSpace(query))

	type pullSummary struct {
		PR        string `json:"pr"`
		Title     string `json:"title,omitempty"`
		Author    string `json:"author,omitempty"`
		State     string `json:"state"`
		Attention string `json:"attention,omitempty"`
		Reason    string `json:"reason,omitempty"`
		DraftID   string `json:"draft_id,omitempty"`
		LastError string `json:"last_error,omitempty"`
	}

	var out []pullSummary
	for _, p := range wb {
		if repoFilter != "" && !strings.EqualFold(p.Key.FullName(), repoFilter) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(p.Key.String()+" "+p.Title+" "+p.Author), q) {
			continue
		}
		st := p.Review.State
		attn := p.Review.Attention
		switch filter {
		case "", "all":
		case "attention":
			if !p.Review.NeedsDecision(p.PRView) {
				continue
			}
		case "active":
			if st != "running" && st != "queued" && st != "ci" {
				continue
			}
		case "running":
			if st != "running" {
				continue
			}
		case "waiting":
			if st != "queued" && st != "ci" {
				continue
			}
		case "failed":
			if st != "failed" {
				continue
			}
		case "drafts":
			if st != "draft" {
				continue
			}
		case "done":
			if st != "done" {
				continue
			}
		case "skipped":
			if st != "skipped" {
				continue
			}
		}
		lastErr := ""
		if p.Last != nil && p.Last.Error != "" {
			lastErr = llm.SanitizeErrorText(p.Last.Error)
		}
		out = append(out, pullSummary{
			PR:        p.Key.String(),
			Title:     p.Title,
			Author:    p.Author,
			State:     st,
			Attention: attn,
			Reason:    p.Review.Reason,
			DraftID:   p.Review.DraftID,
			LastError: lastErr,
		})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return b.reviewResult(snap, map[string]any{"count": len(out), "pulls": out})
}

func (b *apiAssistantBackend) GetPRDetail(ctx context.Context, pr string, focus *assistant.Focus) (any, error) {
	owner, repo, number, err := gh.ParseRef(strings.TrimSpace(pr))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", runner.ErrUsage, err)
	}
	key := state.NewPRKey(owner, repo, number)
	snap := b.h.engine.Snapshot()
	var pv *engine.PRView
	for _, p := range snap.PRs {
		if p.Key == key {
			cp := *p
			pv = &cp
			break
		}
	}
	attempts := b.h.engine.PRAttempts(key, "", 20)
	if focus != nil && strings.EqualFold(focus.PR, key.String()) {
		return b.reviewResult(snap, b.focusedReview(ctx, *focus, pv, snap, key, attempts))
	}
	scope := assistantReviews(snap)
	attempts = slices.DeleteFunc(attempts, func(at engine.AttemptView) bool { return !scope.attempt(at) })
	drafts := b.reviewDrafts(ctx, scope, &key)
	if pv != nil {
		pv = scope.pull(*pv, len(attempts) != 0 || len(drafts) != 0)
	}
	tl := BuildTimeline(pv, attempts, 20)
	out := map[string]any{
		"pr":       key.String(),
		"pull":     pv,
		"timeline": tl,
	}
	if book := b.h.engine.Book(); book != nil {
		out["drafts"] = drafts
		if pv != nil {
			if rd := ReviewDraft(*pv, drafts); rd != nil {
				if full, derr := book.LoadDraft(rd.ID); derr == nil && full.ID == rd.ID && full.Reply == nil &&
					state.NewPRKey(full.Owner, full.Repo, full.Number) == key && strings.EqualFold(full.HeadSHA, rd.HeadSHA) {
					out["active_draft"] = map[string]any{
						"id":         full.ID,
						"status":     full.Status,
						"head_sha":   full.HeadSHA,
						"assessment": full.Assessment,
						"findings":   full.Findings,
						"warnings":   full.Warnings,
					}
				}
			}
		}
	}
	return b.reviewResult(snap, out)
}

func (b *apiAssistantBackend) GetUsage(_ context.Context, window string) (any, error) {
	rangeName, since, until, ok := resolveMetricsWindow(window, b.h.engine.Now())
	if !ok {
		return nil, fmt.Errorf("%w: invalid metrics range %q", runner.ErrUsage, window)
	}
	snap := b.h.engine.Snapshot()
	var attempts []engine.AttemptView
	if rangeName == MetricsRangeAll {
		attempts = b.h.engine.Attempts("", 0)
	} else {
		attempts = b.h.engine.AttemptsInWindow(since, until)
	}
	m := buildMetricsForWindow(attempts, snap, nil, nil, rangeName, since, until)
	// Keep the attribution and coverage ahead of potentially large tables.
	// Only the leading groups are needed for a conversational summary.
	m.ByRepo = m.ByRepo[:min(8, len(m.ByRepo))]
	m.ByModel = m.ByModel[:min(8, len(m.ByModel))]
	m.Recent = m.Recent[:min(5, len(m.Recent))]
	return m, nil
}

func (b *apiAssistantBackend) SetPaused(ctx context.Context, paused bool) error {
	return b.h.engine.SetPaused(ctx, paused)
}

func (b *apiAssistantBackend) RequestReview(ctx context.Context, pr string, params state.ReviewParams) (string, string, error) {
	owner, repo, number, err := gh.ParseRef(strings.TrimSpace(pr))
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", runner.ErrUsage, err)
	}
	key := state.NewPRKey(owner, repo, number)
	id, err := b.h.engine.Request(ctx, key, params, "assistant")
	return key.String(), id, err
}

func (b *apiAssistantBackend) RetryReview(ctx context.Context, pr string, params state.ReviewParams) (string, string, error) {
	owner, repo, number, err := gh.ParseRef(strings.TrimSpace(pr))
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", runner.ErrUsage, err)
	}
	key := state.NewPRKey(owner, repo, number)
	id, err := b.h.engine.Request(ctx, key, params, "assistant")
	return key.String(), id, err
}

func (b *apiAssistantBackend) BatchRetryFailed(ctx context.Context, repo string) (any, error) {
	filter := engine.BatchFilter{Repo: strings.TrimSpace(repo)}
	preview, err := b.h.engine.PreviewBatchRetry(ctx, filter)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, fmt.Errorf("%w: %w", assistant.ErrNotCommitted, err)
		}
		return nil, err
	}
	var ids []string
	for _, it := range preview.Items {
		if it.Status == "ready" && it.AttemptID != "" {
			ids = append(ids, it.AttemptID)
		}
	}
	if len(ids) == 0 {
		return map[string]any{"status": "none_eligible", "preview_count": len(preview.Items)}, nil
	}
	batchID := fmt.Sprintf("asst-batch-%d", time.Now().UnixNano())
	return b.h.engine.CommitBatchRetry(ctx, engine.BatchCommit{
		BatchID:    batchID,
		PreviewID:  preview.ID,
		Account:    preview.Account,
		AttemptIDs: ids,
	})
}

func (b *apiAssistantBackend) CancelReview(ctx context.Context, pr string) error {
	owner, repo, number, err := gh.ParseRef(strings.TrimSpace(pr))
	if err != nil {
		return fmt.Errorf("%w: %v", runner.ErrUsage, err)
	}
	return b.h.engine.Cancel(ctx, state.NewPRKey(owner, repo, number))
}

func (b *apiAssistantBackend) RefreshWatch(ctx context.Context) (any, error) {
	return b.h.engine.RefreshWatch(ctx)
}

func (b *apiAssistantBackend) runnerDeps(cfg store.Config) runner.Deps {
	out := runner.Deps{Config: cfg, Ledger: b.h.engine.Book(), GitHub: b.h.currentGitHub(), NewGitHub: b.h.newGitHub}
	if b.h.watcher != nil {
		out.CanWriteReview = b.h.watcher.CanWriteReview
		out.WriteReviewAvailable = b.h.watcher.WriteReviewAvailable
	}
	return out
}

func (b *apiAssistantBackend) PreparePostDraft(ctx context.Context, draftID string, dropList []string) (*assistant.PreparedPost, error) {
	book := b.h.engine.Book()
	draft, err := book.LoadDraft(draftID)
	if err != nil {
		return nil, err
	}
	if draft.Status != store.DraftOpen {
		return nil, fmt.Errorf("draft %s is not open (status=%s)", draftID, draft.Status)
	}
	ghClient := b.h.currentGitHub()
	if ghClient == nil {
		return nil, errors.New("no active GitHub account; connect GitHub in Settings first")
	}
	login, err := ghClient.VerifyIdentity(ctx)
	if err != nil || strings.TrimSpace(login) == "" {
		return nil, fmt.Errorf("cannot verify GitHub identity: %v", err)
	}
	var drop map[string]bool
	if len(dropList) > 0 {
		var unknown []string
		drop, unknown = runner.ValidateDropIDs(draft, dropList)
		if len(unknown) > 0 {
			return nil, fmt.Errorf("%w: unknown drop ids: %s", runner.ErrUsage, strings.Join(unknown, ", "))
		}
	}
	if err := inlineMinSeverityForPreview(&draft, b.h.cfg); err != nil {
		return nil, err
	}
	plan, err := runner.PreviewReviewPlan(book, draft, drop)
	if err != nil {
		return nil, err
	}
	digest := reviewDigest(draft, plan)
	if digest == "" {
		return nil, errors.New("could not fingerprint review")
	}
	kept := 0
	for _, f := range draft.Findings {
		if !drop[f.ID] {
			kept++
		}
	}
	return &assistant.PreparedPost{
		DraftID:        draft.ID,
		PR:             state.NewPRKey(draft.Owner, draft.Repo, draft.Number).String(),
		Drop:           slices.Clone(dropList),
		ExpectedLogin:  login,
		ExpectedHead:   plan.CommitID,
		ExpectedReview: digest,
		FindingsCount:  kept,
		InlineCount:    len(plan.Comments),
		Incomplete:     draft.IsIncomplete() || draft.Coverage.IsIncomplete(),
		BodyPreview:    assistantPostPreview(plan.Body),
	}, nil
}

func assistantPostPreview(body string) string {
	text := strings.TrimSpace(body)
	if len(text) <= 220 {
		return text
	}
	return strings.ToValidUTF8(text[:220], "") + "..."
}

func (b *apiAssistantBackend) ExecutePostDraft(ctx context.Context, p assistant.PreparedPost) (any, error) {
	cfg, err := b.h.cfg()
	if err != nil {
		return nil, err
	}
	d := b.runnerDeps(cfg)
	if d.GitHub == nil {
		return nil, errors.New("no active GitHub client")
	}
	ctx = d.GitHub.BindPublication(ctx)
	login, err := d.GitHub.VerifyIdentity(ctx)
	if err != nil || !strings.EqualFold(login, p.ExpectedLogin) || d.GitHub.CheckPublicationCredential(ctx) != nil {
		return nil, errors.New("publication identity changed; please ask again to re-verify")
	}
	d.ReviewGuard = reviewGuard(p.ExpectedHead, p.ExpectedReview)
	res, err := runner.Post(ctx, d, p.DraftID, p.Drop, func(store.Draft, string) bool { return true })
	if draft, derr := b.h.engine.Book().LoadDraft(p.DraftID); derr == nil {
		b.h.engine.DocChanged(state.NewPRKey(draft.Owner, draft.Repo, draft.Number))
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (b *apiAssistantBackend) PrepareDiscardDraft(_ context.Context, draftID string) (*assistant.PreparedDiscard, error) {
	draft, err := b.h.engine.Book().LoadDraft(draftID)
	if err != nil {
		return nil, err
	}
	return &assistant.PreparedDiscard{
		DraftID: draft.ID,
		PR:      state.NewPRKey(draft.Owner, draft.Repo, draft.Number).String(),
		Status:  string(draft.Status),
	}, nil
}

func (b *apiAssistantBackend) ExecuteDiscardDraft(ctx context.Context, draftID string) error {
	book := b.h.engine.Book()
	draft, err := book.LoadDraft(draftID)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := book.DiscardDraft(draftID); err != nil {
		return err
	}
	b.h.engine.DocChanged(state.NewPRKey(draft.Owner, draft.Repo, draft.Number))
	return nil
}

func (b *apiAssistantBackend) PrepareAcceptInvitation(ctx context.Context, repo string) (*assistant.PreparedInvitation, error) {
	repo = strings.TrimSpace(repo)
	if !store.ValidRepoName(repo) {
		return nil, fmt.Errorf("%w: expected owner/repo", runner.ErrUsage)
	}
	ghClient := b.h.currentGitHub()
	if ghClient == nil {
		return nil, errors.New("no active GitHub account; connect GitHub in Settings first")
	}
	login, err := ghClient.VerifyIdentity(ctx)
	if err != nil || strings.TrimSpace(login) == "" {
		return nil, fmt.Errorf("cannot verify GitHub identity: %v", err)
	}
	inv := b.h.engine.Snapshot().Watch
	if !hasAssistantInvitation(inv, repo, login) {
		return nil, fmt.Errorf("%w: no pending invitation found for %s", errNotFound, repo)
	}
	return &assistant.PreparedInvitation{
		Repo:             repo,
		ExpectedLogin:    login,
		InventoryVersion: inv.InventoryVersion,
	}, nil
}

func hasAssistantInvitation(inv engine.WatchInventory, repo, login string) bool {
	return inv.InventoryVersion != "" && login != "" && strings.EqualFold(inv.Login, login) &&
		slices.ContainsFunc(inv.Repos, func(row engine.WatchRepo) bool {
			return strings.EqualFold(row.Name, repo) && slices.Contains(row.Sources, "invitation")
		})
}

func (b *apiAssistantBackend) ExecuteAcceptInvitation(ctx context.Context, p assistant.PreparedInvitation) (any, error) {
	ghClient := b.h.currentGitHub()
	if ghClient == nil {
		return nil, errors.New("no active GitHub client")
	}
	acceptCtx, cancel := context.WithTimeout(ctx, acceptInvitationServerTimeout)
	defer cancel()
	token := ghClient.CurrentToken()
	acceptCtx = ghClient.BindWrite(acceptCtx)
	login, err := ghClient.VerifyIdentity(acceptCtx)
	if err != nil {
		return nil, err
	}
	current := func() bool {
		inv := b.h.engine.Snapshot().Watch
		return b.h.currentGitHub() == ghClient && ghClient.CurrentToken() == token &&
			inv.InventoryVersion == p.InventoryVersion && hasAssistantInvitation(inv, p.Repo, p.ExpectedLogin)
	}
	if !current() || !strings.EqualFold(login, p.ExpectedLogin) {
		return nil, errInvitationAccountChanged
	}
	guard := func() (func(), error) {
		b.h.authOpMu.Lock()
		if err := acceptCtx.Err(); err != nil {
			b.h.authOpMu.Unlock()
			return nil, err
		}
		if !current() {
			b.h.authOpMu.Unlock()
			return nil, errInvitationAccountChanged
		}
		return b.h.authOpMu.Unlock, nil
	}
	accepted, err := ghClient.AcceptRepositoryInvitationGuarded(acceptCtx, p.Repo, guard)
	if err != nil {
		return nil, err
	}
	out := AcceptInvitationResult{Repo: accepted}
	if b.h.engine != nil {
		if refresh, err := b.h.engine.ForceRefreshWatch(ctx); err == nil {
			out.Refresh = &refresh
		}
	}
	return out, nil
}

func (h *Handler) registerAssistant(configFile *ConfigFile, stateDir string, streamFn assistant.StreamFunc) {
	h.assistant = assistant.NewService(assistant.Options{
		StateDir: stateDir,
		Backend:  &apiAssistantBackend{h: h, configFile: configFile},
		Stream:   streamFn,
	})

	h.mux.HandleFunc("GET /api/assistant", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, h.assistant.Snapshot())
	})

	h.mux.HandleFunc("POST /api/assistant/messages", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text  string `json:"text"`
			Model string `json:"model"`
		}
		if !decode(w, r, &body) {
			return
		}
		snap, err := h.assistant.SendMessage(body.Text, body.Model)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, snap)
	})

	h.mux.HandleFunc("POST /api/assistant/confirm", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID       string `json:"id"`
			Approved bool   `json:"approved"`
		}
		if !decode(w, r, &body) {
			return
		}
		snap, err := h.assistant.Confirm(r.Context(), strings.TrimSpace(body.ID), body.Approved)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, snap)
	})

	h.mux.HandleFunc("POST /api/assistant/stop", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, h.assistant.Stop())
	})

	h.mux.HandleFunc("POST /api/assistant/clear", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, h.assistant.Clear())
	})

	h.mux.HandleFunc("PUT /api/assistant/model", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if !decode(w, r, &body) {
			return
		}
		writeJSON(w, http.StatusOK, h.assistant.SetModel(body.Model))
	})

	h.mux.HandleFunc(assistantStreamPattern, func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeError(w, errors.New("streaming unsupported"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		snap, ch, unsub := h.assistant.Subscribe()
		defer unsub()

		send := func(ev assistant.StreamEvent) error {
			data, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return err
			}
			flusher.Flush()
			return nil
		}

		if err := send(assistant.StreamEvent{Op: "snapshot", Snapshot: &snap}); err != nil {
			return
		}

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev, open := <-ch:
				if !open {
					return
				}
				if err := send(ev); err != nil {
					return
				}
			case <-keepalive.C:
				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})
}

// Client methods for the Margo Assistant endpoints.

func (c *Client) Assistant(ctx context.Context) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodGet, "/api/assistant", nil, &out)
}

func (c *Client) SendAssistantMessage(ctx context.Context, text, model string) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPost, "/api/assistant/messages", map[string]string{"text": text, "model": model}, &out)
}

func (c *Client) ConfirmAssistantAction(ctx context.Context, id string, approved bool) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPost, "/api/assistant/confirm", map[string]any{"id": id, "approved": approved}, &out)
}

func (c *Client) StopAssistant(ctx context.Context) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPost, "/api/assistant/stop", nil, &out)
}

func (c *Client) ClearAssistant(ctx context.Context) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPost, "/api/assistant/clear", nil, &out)
}

func (c *Client) SetAssistantModel(ctx context.Context, model string) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPut, "/api/assistant/model", map[string]string{"model": model}, &out)
}

func (c *Client) StreamAssistant(ctx context.Context, onEvent func(assistant.StreamEvent)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/assistant/stream", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		if failure.Error == "" {
			failure.Error = http.StatusText(resp.StatusCode)
		}
		return &Error{Status: resp.StatusCode, Message: failure.Error}
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 2<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev assistant.StreamEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		if onEvent != nil {
			onEvent(ev)
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return io.ErrUnexpectedEOF
}
