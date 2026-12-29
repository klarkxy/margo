package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

func (s *toolSession) proposeConfigSave(ctx context.Context, msgID, toolID string, prev, next store.Config, rev string, deletePool string) toolOutcome {
	for i := range next.Repos {
		next.Repos[i].Name = strings.TrimSpace(next.Repos[i].Name)
	}
	if issues := store.ValidateConfigDraft(next); len(issues) > 0 {
		return errOutcome(fmt.Errorf("invalid configuration: %s: %s", issues[0].Field, issues[0].Message))
	}
	if err := store.ValidateModelTransition(prev, next); err != nil {
		return errOutcome(err)
	}
	changes := diffConfigs(prev, next)
	if len(changes) == 0 {
		return toolOutcome{
			Summary: "No configuration changes needed",
			Output:  marshalToolJSON(map[string]any{"status": "unchanged", "changes": []FieldChange{}}),
		}
	}

	if s.plan != nil {
		if err := store.ValidateModelTransition(s.plan.input, next); err != nil {
			return errOutcome(err)
		}
		s.plan.work = cloneConfig(next)
		return toolOutcome{
			Summary: fmt.Sprintf("Proposed %d change(s)", len(changes)),
			Changes: changes,
			Output:  marshalToolJSON(map[string]any{"status": "proposed", "saved": false, "changes": changes}),
		}
	}
	// Gate auto-post scope expansions with WatchPreview verification.
	if next.AnyAutoPostEnabled() && (affectsScope(prev, next) || store.AutoPostMayExpand(prev, next)) {
		preview, err := s.backend.PreviewWatch(next, rev)
		if err != nil {
			return errOutcome(fmt.Errorf("preview watch scope: %w", err))
		}
		if preview.RequiresConfirmation || store.AutoPostMayExpand(prev, next) {
			details := []string{}
			if preview.Login != "" {
				details = append(details, "Publishing as @"+preview.Login)
			}
			for _, a := range preview.Added {
				details = append(details, "+ "+a)
			}
			for _, r := range preview.Removed {
				details = append(details, "- "+r)
			}
			if len(preview.UnknownOwners) > 0 {
				details = append(details, "Unresolved owners: "+strings.Join(preview.UnknownOwners, ", "))
			}
			if !preview.UnknownCountsKnown || preview.UnknownOpenPRs > 0 {
				details = append(details, "Some matching PR counts are still unknown.")
			}
			for _, ch := range changes {
				details = append(details, fmt.Sprintf("%s: %s -> %s", ch.Field, ch.Before, ch.After))
			}
			confirmID := newID("cfm")
			nextCopy := cloneConfig(next)
			prevCopy := preview
			info := &ConfirmInfo{
				ID:      confirmID,
				Action:  ConfirmActionConfigAutoPost,
				Title:   "Confirm automatic publication scope",
				Summary: fmt.Sprintf("This change enables or expands automatic GitHub posting (%d setting change(s)).", len(changes)),
				Details: details,
				Danger:  true,
			}
			return toolOutcome{
				Summary: "Awaiting confirmation for auto-post expansion",
				Changes: changes,
				Output:  marshalToolJSON(map[string]any{"status": "pending_confirmation", "confirm_id": confirmID, "action": info.Action, "changes": changes, "details": details}),
				Confirm: info,
				Pending: &pendingAction{
					ID:             confirmID,
					MessageID:      msgID,
					ToolID:         toolID,
					Action:         ConfirmActionConfigAutoPost,
					Config:         &nextCopy,
					ConfigRevision: rev,
					Preview:        &prevCopy,
					Changes:        changes,
				},
			}
		}
	}

	// Gate deleting a model pool.
	if deletePool != "" {
		confirmID := newID("cfm")
		nextCopy := cloneConfig(next)
		details := []string{"Remove model pool @" + deletePool}
		for _, ch := range changes {
			details = append(details, fmt.Sprintf("%s: %s -> %s", ch.Field, ch.Before, ch.After))
		}
		info := &ConfirmInfo{
			ID:      confirmID,
			Action:  ConfirmActionDeletePool,
			Title:   "Confirm removing model pool @" + deletePool,
			Summary: "Removing this pool updates the saved configuration.",
			Details: details,
			Danger:  true,
		}
		return toolOutcome{
			Summary: "Awaiting confirmation to remove pool @" + deletePool,
			Changes: changes,
			Output:  marshalToolJSON(map[string]any{"status": "pending_confirmation", "confirm_id": confirmID, "action": info.Action, "changes": changes}),
			Confirm: info,
			Pending: &pendingAction{
				ID:             confirmID,
				MessageID:      msgID,
				ToolID:         toolID,
				Action:         ConfirmActionDeletePool,
				Config:         &nextCopy,
				ConfigRevision: rev,
				Changes:        changes,
				PoolName:       deletePool,
			},
		}
	}

	saved, newRev, err := s.backend.SaveConfig(ctx, next, rev)
	if err != nil {
		return errOutcome(err)
	}
	return toolOutcome{
		Summary: fmt.Sprintf("Updated %d setting(s)", len(changes)),
		Changes: changes,
		Output: marshalToolJSON(map[string]any{
			"status":   "saved",
			"revision": newRev,
			"changes":  changes,
			"model":    saved.Model,
		}),
		Mutated: true,
	}
}

func (s *toolSession) toolUpdateSettings(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		Model              *string  `json:"model"`
		Effort             *string  `json:"effort"`
		Intensity          *string  `json:"intensity"`
		Plan               *string  `json:"plan"`
		Language           *string  `json:"language"`
		Concurrency        *int     `json:"concurrency"`
		WorkerConcurrency  *int     `json:"worker_concurrency"`
		ProcessPriority    *string  `json:"process_priority"`
		MaxLines           *int     `json:"max_lines"`
		Timeout            *string  `json:"timeout"`
		IdleTimeout        *string  `json:"idle_timeout"`
		InlineMinSeverity  *string  `json:"inline_min_severity"`
		ConservativeFilter *bool    `json:"conservative_filter"`
		GeneratedGlobs     []string `json:"generated_globs"`
		HasGeneratedGlobs  bool     `json:"-"`

		WatchInterval      *string `json:"watch_interval"`
		WatchDebounce      *string `json:"watch_debounce"`
		WatchJobTimeout    *string `json:"watch_job_timeout"`
		WatchMaxRetries    *int    `json:"watch_max_retries"`
		WatchWaitForChecks *bool   `json:"watch_wait_for_checks"`
		WatchFollowUp      *bool   `json:"watch_followup"`
		WatchAutoPost      *bool   `json:"watch_auto_post"`

		LimitPerHour      *int   `json:"limit_per_hour"`
		LimitPerDay       *int   `json:"limit_per_day"`
		LimitTokensPerDay *int64 `json:"limit_tokens_per_day"`

		Labels *struct {
			Approved         *string `json:"approved"`
			ChangesRequested *string `json:"changes_requested"`
			NeedsDecision    *string `json:"needs_decision"`
			ReReview         *string `json:"re_review"`
			Reviewer         *string `json:"reviewer"`
		} `json:"labels"`

		LogsKeepDays     *int     `json:"logs_keep_days"`
		LogsDebug        *bool    `json:"logs_debug"`
		LogsMaxDebugRuns *int     `json:"logs_max_debug_runs"`
		FSBackend        *string  `json:"fs_backend"`
		ClearFields      []string `json:"clear_fields"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	var rawMap map[string]json.RawMessage
	_ = decodeArgs(raw, &rawMap)
	_, in.HasGeneratedGlobs = rawMap["generated_globs"]

	prev, rev, _, err := s.config()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)

	if in.Model != nil {
		next.Model = strings.TrimSpace(*in.Model)
	}
	if in.Effort != nil {
		next.Effort = strings.TrimSpace(*in.Effort)
	}
	if in.Intensity != nil {
		next.Intensity = strings.TrimSpace(*in.Intensity)
	}
	if in.Plan != nil {
		next.Plan = strings.TrimSpace(*in.Plan)
	}
	if in.Language != nil {
		next.Language = strings.TrimSpace(*in.Language)
	}
	if in.Concurrency != nil {
		next.Concurrency = *in.Concurrency
	}
	if in.WorkerConcurrency != nil {
		next.WorkerConcurrency = *in.WorkerConcurrency
	}
	if in.ProcessPriority != nil {
		next.ProcessPriority = strings.TrimSpace(*in.ProcessPriority)
	}
	if in.MaxLines != nil {
		next.MaxLines = *in.MaxLines
	}
	if in.Timeout != nil {
		next.Timeout = strings.TrimSpace(*in.Timeout)
	}
	if in.IdleTimeout != nil {
		next.IdleTimeout = strings.TrimSpace(*in.IdleTimeout)
	}
	if in.InlineMinSeverity != nil {
		next.InlineMinSeverity = strings.TrimSpace(*in.InlineMinSeverity)
	}
	if in.ConservativeFilter != nil {
		v := *in.ConservativeFilter
		next.ConservativeFilter = &v
	}
	if in.HasGeneratedGlobs {
		next.GeneratedGlobs = slices.Clone(in.GeneratedGlobs)
	}
	if in.WatchInterval != nil {
		next.Watch.Interval = strings.TrimSpace(*in.WatchInterval)
	}
	if in.WatchDebounce != nil {
		next.Watch.Debounce = strings.TrimSpace(*in.WatchDebounce)
	}
	if in.WatchJobTimeout != nil {
		next.Watch.JobTimeout = strings.TrimSpace(*in.WatchJobTimeout)
	}
	if in.WatchMaxRetries != nil {
		v := *in.WatchMaxRetries
		next.Watch.MaxRetries = &v
	}
	if in.WatchWaitForChecks != nil {
		v := *in.WatchWaitForChecks
		next.Watch.WaitForChecks = &v
	}
	if in.WatchFollowUp != nil {
		v := *in.WatchFollowUp
		next.Watch.FollowUp = &v
	}
	if in.WatchAutoPost != nil {
		next.Watch.AutoPost = *in.WatchAutoPost
	}
	if in.LimitPerHour != nil {
		next.Watch.Limits.PerHour = *in.LimitPerHour
	}
	if in.LimitPerDay != nil {
		next.Watch.Limits.PerDay = *in.LimitPerDay
	}
	if in.LimitTokensPerDay != nil {
		next.Watch.Limits.TokensPerDay = *in.LimitTokensPerDay
	}
	if in.Labels != nil {
		if in.Labels.Approved != nil {
			next.Labels.Approved = strings.TrimSpace(*in.Labels.Approved)
		}
		if in.Labels.ChangesRequested != nil {
			next.Labels.ChangesRequested = strings.TrimSpace(*in.Labels.ChangesRequested)
		}
		if in.Labels.NeedsDecision != nil {
			next.Labels.NeedsDecision = strings.TrimSpace(*in.Labels.NeedsDecision)
		}
		if in.Labels.ReReview != nil {
			next.Labels.ReReview = strings.TrimSpace(*in.Labels.ReReview)
		}
		if in.Labels.Reviewer != nil {
			next.Labels.Reviewer = strings.TrimSpace(*in.Labels.Reviewer)
		}
	}
	if in.LogsKeepDays != nil {
		next.Logs.KeepDays = *in.LogsKeepDays
	}
	if in.LogsDebug != nil {
		next.Logs.Debug = *in.LogsDebug
	}
	if in.LogsMaxDebugRuns != nil {
		next.Logs.MaxDebugRuns = *in.LogsMaxDebugRuns
	}
	if in.FSBackend != nil {
		next.FS.Backend = strings.TrimSpace(*in.FSBackend)
	}
	for _, f := range in.ClearFields {
		switch strings.TrimSpace(f) {
		case "effort":
			next.Effort = ""
		case "intensity":
			next.Intensity = ""
		case "plan":
			next.Plan = ""
		case "language":
			next.Language = ""
		case "timeout":
			next.Timeout = ""
		case "idle_timeout":
			next.IdleTimeout = ""
		case "inline_min_severity":
			next.InlineMinSeverity = ""
		case "conservative_filter":
			next.ConservativeFilter = nil
		case "generated_globs":
			next.GeneratedGlobs = nil
		case "process_priority":
			next.ProcessPriority = ""
		case "worker_concurrency":
			next.WorkerConcurrency = 0
		case "max_lines":
			next.MaxLines = 0
		case "watch_interval":
			next.Watch.Interval = ""
		case "watch_debounce":
			next.Watch.Debounce = ""
		case "watch_job_timeout":
			next.Watch.JobTimeout = ""
		case "watch_max_retries":
			next.Watch.MaxRetries = nil
		case "watch_wait_for_checks":
			next.Watch.WaitForChecks = nil
		case "watch_followup":
			next.Watch.FollowUp = nil
		case "limit_tokens_per_day":
			next.Watch.Limits.TokensPerDay = 0
		case "fs_backend":
			next.FS.Backend = ""
		}
	}
	return s.proposeConfigSave(ctx, msgID, toolID, prev, next, rev, "")
}

func (s *toolSession) toolDisableAllAutoPost(ctx context.Context) toolOutcome {
	prev, rev, _, err := s.config()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)
	if !next.DisableAllAutoPost() {
		return toolOutcome{
			Summary: "Automatic posting is already disabled everywhere",
			Output:  marshalToolJSON(map[string]any{"status": "unchanged", "auto_post_enabled": false}),
		}
	}
	if s.plan != nil {
		return s.proposeConfigSave(ctx, "", "", prev, next, rev, "")
	}
	changes := diffConfigs(prev, next)
	_, newRev, err := s.backend.SaveConfig(ctx, next, rev)
	if err != nil {
		return errOutcome(err)
	}
	return toolOutcome{
		Summary: "Disabled all automatic posting",
		Changes: changes,
		Output:  marshalToolJSON(map[string]any{"status": "saved", "revision": newRev, "changes": changes}),
		Mutated: true,
	}
}

func (s *toolSession) toolManageRepos(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		SetOwners    []string `json:"set_owners"`
		AddOwners    []string `json:"add_owners"`
		RemoveOwners []string `json:"remove_owners"`
		IncludeForks *bool    `json:"include_forks"`
		UpsertRepos  []struct {
			Name              string   `json:"name"`
			WatchMode         *string  `json:"watch_mode"`
			Model             *string  `json:"model"`
			Effort            *string  `json:"effort"`
			Intensity         *string  `json:"intensity"`
			Plan              *string  `json:"plan"`
			Timeout           *string  `json:"timeout"`
			IdleTimeout       *string  `json:"idle_timeout"`
			MaxLines          *int     `json:"max_lines"`
			InlineMinSeverity *string  `json:"inline_min_severity"`
			Language          *string  `json:"language"`
			TokensPerDay      *int64   `json:"tokens_per_day"`
			AutoPost          *bool    `json:"auto_post"`
			ClearAutoPost     bool     `json:"clear_auto_post"`
			GeneratedGlobs    []string `json:"generated_globs"`
		} `json:"upsert_repos"`
		RemoveRepos []string `json:"remove_repos"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	var rawMap map[string]json.RawMessage
	_ = decodeArgs(raw, &rawMap)
	_, hasSetOwners := rawMap["set_owners"]

	prev, rev, _, err := s.config()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)

	if hasSetOwners {
		next.Watch.Owners = nil
		for _, o := range in.SetOwners {
			o = strings.TrimSpace(o)
			if o != "" && !next.Watch.HasOwner(o) {
				next.Watch.Owners = append(next.Watch.Owners, o)
			}
		}
	}
	for _, o := range in.AddOwners {
		o = strings.TrimSpace(o)
		if o != "" && !next.Watch.HasOwner(o) {
			next.Watch.Owners = append(next.Watch.Owners, o)
		}
	}
	for _, rem := range in.RemoveOwners {
		rem = strings.TrimSpace(rem)
		next.Watch.Owners = slices.DeleteFunc(next.Watch.Owners, func(cur string) bool {
			return strings.EqualFold(strings.TrimSpace(cur), rem)
		})
	}
	if in.IncludeForks != nil {
		next.Watch.IncludeForks = *in.IncludeForks
	}

	// Track whether generated_globs was explicitly sent per upsert_repos element.
	var rawUpserts []map[string]json.RawMessage
	if r, ok := rawMap["upsert_repos"]; ok {
		_ = json.Unmarshal(r, &rawUpserts)
	}
	for idx, u := range in.UpsertRepos {
		name := strings.TrimSpace(u.Name)
		if !store.ValidRepoName(name) {
			return errOutcome(fmt.Errorf("invalid repository name %q: expected owner/repo", u.Name))
		}
		ids := store.RepoIndices(next, name)
		var rc store.RepoConfig
		if len(ids) > 0 {
			rc = store.CloneRepoConfig(next.Repos[ids[0]])
		} else {
			rc = store.RepoConfig{Name: name}
		}
		if u.WatchMode != nil {
			switch strings.ToLower(strings.TrimSpace(*u.WatchMode)) {
			case store.RepoWatchInclude:
				rc.SetWatchMode(store.RepoWatchInclude)
			case store.RepoWatchExclude:
				rc.SetWatchMode(store.RepoWatchExclude)
			case "follow", "":
				rc.SetWatchMode("")
			default:
				return errOutcome(fmt.Errorf("invalid watch_mode %q", *u.WatchMode))
			}
		}
		if u.Model != nil {
			rc.Model = strings.TrimSpace(*u.Model)
		}
		if u.Effort != nil {
			rc.Effort = strings.TrimSpace(*u.Effort)
		}
		if u.Intensity != nil {
			rc.Intensity = strings.TrimSpace(*u.Intensity)
		}
		if u.Plan != nil {
			rc.Plan = strings.TrimSpace(*u.Plan)
		}
		if u.Timeout != nil {
			rc.Timeout = strings.TrimSpace(*u.Timeout)
		}
		if u.IdleTimeout != nil {
			rc.IdleTimeout = strings.TrimSpace(*u.IdleTimeout)
		}
		if u.MaxLines != nil {
			rc.MaxLines = *u.MaxLines
		}
		if u.InlineMinSeverity != nil {
			rc.InlineMinSeverity = strings.TrimSpace(*u.InlineMinSeverity)
		}
		if u.Language != nil {
			rc.Language = strings.TrimSpace(*u.Language)
		}
		if u.TokensPerDay != nil {
			rc.TokensPerDay = *u.TokensPerDay
		}
		if u.ClearAutoPost {
			rc.AutoPost = nil
		} else if u.AutoPost != nil {
			v := *u.AutoPost
			rc.AutoPost = &v
		}
		if idx < len(rawUpserts) {
			if _, hasGlobs := rawUpserts[idx]["generated_globs"]; hasGlobs {
				rc.GeneratedGlobs = slices.Clone(u.GeneratedGlobs)
			}
		}
		if len(ids) > 0 {
			next.Repos[ids[0]] = rc
		} else {
			next.Repos = append(next.Repos, rc)
		}
	}
	for _, rem := range in.RemoveRepos {
		rem = strings.TrimSpace(rem)
		next.Repos = slices.DeleteFunc(next.Repos, func(r store.RepoConfig) bool {
			return strings.EqualFold(strings.TrimSpace(r.Name), rem)
		})
	}
	return s.proposeConfigSave(ctx, msgID, toolID, prev, next, rev, "")
}

func (s *toolSession) toolManageRules(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		ReplaceRoutes []store.RouteConfig  `json:"replace_routes"`
		ReplacePeople []store.PersonConfig `json:"replace_people"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	var rawMap map[string]json.RawMessage
	_ = decodeArgs(raw, &rawMap)
	_, hasRoutes := rawMap["replace_routes"]
	_, hasPeople := rawMap["replace_people"]

	prev, rev, _, err := s.config()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)
	if hasRoutes {
		next.Routes = in.ReplaceRoutes
	}
	if hasPeople {
		next.People = in.ReplacePeople
	}
	return s.proposeConfigSave(ctx, msgID, toolID, prev, next, rev, "")
}

func (s *toolSession) toolManageModels(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		UpsertPool *struct {
			Name        string   `json:"name"`
			Models      []string `json:"models"`
			Strategy    *string  `json:"strategy"`
			Overflow    *bool    `json:"overflow"`
			Effort      *string  `json:"effort"`
			IdleTimeout *string  `json:"idle_timeout"`
		} `json:"upsert_pool"`
		DeletePool          string `json:"delete_pool"`
		UpsertModelSettings *struct {
			Model          string  `json:"model"`
			MaxConcurrency *int    `json:"max_concurrency"`
			Effort         *string `json:"effort"`
			IdleTimeout    *string `json:"idle_timeout"`
			Protocol       *string `json:"protocol"`
		} `json:"upsert_model_settings"`
		RemoveModelSettings string `json:"remove_model_settings"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	prev, rev, _, err := s.config()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)
	deletePool := ""
	setString := func(dst *string, value *string) {
		if value != nil {
			*dst = strings.TrimSpace(*value)
		}
	}

	if p := in.UpsertPool; p != nil {
		name := strings.TrimPrefix(strings.TrimSpace(p.Name), "@")
		if !store.ValidPoolName(name) {
			return errOutcome(fmt.Errorf("invalid pool name %q", p.Name))
		}
		if next.Pools == nil {
			next.Pools = map[string]store.PoolConfig{}
		}
		pool, key, found := store.LookupPool(next.Pools, name)
		if found {
			name = key
		}
		if p.Models != nil {
			pool.Models = slices.Clone(p.Models)
		}
		if p.Overflow != nil {
			pool.Overflow = *p.Overflow
		}
		setString(&pool.Strategy, p.Strategy)
		setString(&pool.Effort, p.Effort)
		setString(&pool.IdleTimeout, p.IdleTimeout)
		next.Pools[name] = pool
	}
	if p := strings.TrimPrefix(strings.TrimSpace(in.DeletePool), "@"); p != "" {
		foundKey := ""
		for existing := range maps.Keys(next.Pools) {
			if strings.EqualFold(existing, p) {
				foundKey = existing
				break
			}
		}
		if foundKey == "" {
			return errOutcome(fmt.Errorf("model pool @%s does not exist", p))
		}
		if poolReferenced(next, foundKey) {
			return errOutcome(fmt.Errorf("model pool @%s is currently referenced by default model, repos, routes, or people; replace references first", foundKey))
		}
		delete(next.Pools, foundKey)
		deletePool = foundKey
	}
	remove := strings.TrimSpace(in.RemoveModelSettings)
	if p := in.UpsertModelSettings; p != nil {
		m := strings.TrimSpace(p.Model)
		if m == "" || store.IsPoolSyntax(m) {
			return errOutcome(fmt.Errorf("invalid model reference %q", p.Model))
		}
		hasEdits := p.MaxConcurrency != nil || p.Effort != nil || p.IdleTimeout != nil || p.Protocol != nil
		bare := modelSettingsFallback(next, m)
		base, exists := next.Models[m]
		// A bare key resolving to the first provider cannot be copied
		// into a different endpoint, even if the upstream ID is identical.
		canon := store.CanonicalModelEndpoint(next, m)
		collision := bare != "" && store.ValidateModelSelection(next, bare) == nil && store.CanonicalModelEndpoint(next, bare) != canon
		if !exists && hasEdits && bare != "" && !collision && modelSettingsFallback(next, bare) == "" {
			inherited := next.Models[bare]
			base.Protocol, base.Effort, base.IdleTimeout = inherited.Protocol, inherited.Effort, inherited.IdleTimeout
		}
		settings := base
		if p.MaxConcurrency != nil {
			settings.MaxConcurrency = *p.MaxConcurrency
		}
		setString(&settings.Effort, p.Effort)
		setString(&settings.IdleTimeout, p.IdleTimeout)
		setString(&settings.Protocol, p.Protocol)
		// A model-only upsert explicitly requests an override, even if empty.
		if !hasEdits || settings != base {
			if next.Models == nil {
				next.Models = map[string]store.ModelSettings{}
			}
			next.Models[m] = settings
		}
		if p.MaxConcurrency != nil && *p.MaxConcurrency == 0 && bare != "" {
			// ModelConcurrency skips zero and checks the canonical key before
			// the bare ID. Never clear another key on the caller's behalf.
			for _, key := range []string{canon, bare} {
				if key == bare && collision {
					continue
				}
				if limit := next.Models[key].MaxConcurrency; key != remove && limit > 0 {
					return errOutcome(fmt.Errorf("cannot clear max_concurrency for %q: models[%q] would still limit it to %d; changing that key may affect other models", m, key, limit))
				}
			}
		}
	}
	if remove != "" {
		delete(next.Models, remove)
	}
	return s.proposeConfigSave(ctx, msgID, toolID, prev, next, rev, deletePool)
}

// modelSettingsFallback returns the bare ID for a qualified or escaped selection.
func modelSettingsFallback(cfg store.Config, model string) string {
	provider, bare, err := store.ParseModelSelection(model)
	if err != nil || bare == model {
		return ""
	}
	// With a single unnamed provider, vendor/model is itself the upstream ID.
	if provider != "" && !slices.ContainsFunc(cfg.Providers, func(p store.ProviderConfig) bool { return p.Name == provider }) {
		return ""
	}
	return bare
}

func poolReferenced(cfg store.Config, name string) bool {
	match := func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "@"+name) }
	return match(cfg.Model) ||
		slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.Routes, func(r store.RouteConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.People, func(p store.PersonConfig) bool { return match(p.Model) })
}
