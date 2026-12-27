package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const maxToolOutputBytes = 16 * 1024

type toolOutcome struct {
	Summary string
	Changes []FieldChange
	Output  string
	IsError bool
	Confirm *ConfirmInfo
	Pending *pendingAction
	Mutated bool // true when service state/config changed so clients should refresh
}

func toolDefs() []llm.ToolDef {
	def := func(name, desc, schema string) llm.ToolDef {
		return llm.ToolDef{Name: name, Description: desc, Schema: json.RawMessage(schema)}
	}
	return []llm.ToolDef{
		def("get_status",
			"Read Margo service status, readiness, pause state, concurrency, active alerts, watch quotas, GitHub account status, and configured providers/models (no secrets).",
			`{"type":"object","properties":{}}`),

		def("get_config",
			"Read the current saved Margo configuration, revision, validation issues, and effective resolved settings.",
			`{"type":"object","properties":{}}`),

		def("update_settings",
			"Update global Margo review, scheduling, quota limit, label sync, log, or filesystem settings. Omit fields to leave them unchanged. Use clear_fields to reset optional fields back to defaults. Enabling or expanding auto_post triggers a confirmation card.",
			`{"type":"object","properties":{
				"model":{"type":"string","description":"Default review model (provider/model or @pool)."},
				"effort":{"type":"string","enum":["low","medium","high"],"description":"Reasoning effort."},
				"intensity":{"type":"string","enum":["light","medium","heavy"],"description":"Review intensity."},
				"plan":{"type":"string","enum":["survey","groups"],"description":"Review planning mode."},
				"language":{"type":"string","enum":["zh","en","ja"],"description":"Review output language."},
				"concurrency":{"type":"integer","minimum":1,"description":"Maximum concurrent PR reviews."},
				"worker_concurrency":{"type":"integer","minimum":0,"description":"Maximum concurrent review workers (0 for automatic)."},
				"process_priority":{"type":"string","enum":["low","normal"],"description":"Background process priority."},
				"max_lines":{"type":"integer","minimum":0,"description":"Maximum changed lines per PR (0 for unlimited)."},
				"timeout":{"type":"string","description":"Per-review timeout duration, e.g. 30m (empty/cleared for unlimited)."},
				"idle_timeout":{"type":"string","description":"Model stream idle timeout duration, e.g. 2m."},
				"inline_min_severity":{"type":"string","enum":["critical","error","warning","info"],"description":"Minimum severity posted as inline PR comments."},
				"conservative_filter":{"type":"boolean","description":"Enable conservative secondary filtering."},
				"generated_globs":{"type":"array","items":{"type":"string"},"description":"Glob patterns treated as generated files."},
				"allow_local_magpie":{"type":"boolean","description":"Allow using a verified local Magpie gateway."},
				"watch_interval":{"type":"string","description":"Watch poll interval duration, e.g. 2m."},
				"watch_debounce":{"type":"string","description":"Delay after push before reviewing, e.g. 5m."},
				"watch_job_timeout":{"type":"string","description":"Background job timeout duration, e.g. 45m."},
				"watch_max_retries":{"type":"integer","minimum":0,"description":"Automatic retry count (0 disables retries)."},
				"watch_wait_for_checks":{"type":"boolean","description":"Wait for GitHub CI checks before starting automatic reviews."},
				"watch_followup":{"type":"boolean","description":"Enable follow-up reviews on PR comments/updates."},
				"watch_auto_post":{"type":"boolean","description":"Enable or disable global automatic posting to GitHub."},
				"limit_per_hour":{"type":"integer","minimum":0,"description":"Max automatic reviews started per hour (0 for default/unlimited)."},
				"limit_per_day":{"type":"integer","minimum":0,"description":"Max automatic reviews started per 24 hours."},
				"limit_tokens_per_day":{"type":"integer","minimum":0,"description":"Daily token budget across automatic reviews (0 for unlimited)."},
				"labels":{"type":"object","properties":{
					"approved":{"type":"string"},
					"changes_requested":{"type":"string"},
					"needs_decision":{"type":"string"},
					"re_review":{"type":"string"},
					"reviewer":{"type":"string"}
				}},
				"logs_keep_days":{"type":"integer","minimum":1,"description":"Days to retain review logs."},
				"logs_debug":{"type":"boolean","description":"Enable debug logging."},
				"logs_max_debug_runs":{"type":"integer","minimum":0,"description":"Max debug run directories to retain."},
				"fs_backend":{"type":"string","enum":["local","git-tree","layerfs"],"description":"Repository filesystem backend."},
				"clear_fields":{"type":"array","items":{"type":"string"},"description":"Optional field names to clear back to default: effort, intensity, plan, language, timeout, idle_timeout, inline_min_severity, conservative_filter, generated_globs, process_priority, worker_concurrency, max_lines, watch_interval, watch_debounce, watch_job_timeout, watch_max_retries, watch_wait_for_checks, watch_followup, limit_tokens_per_day, fs_backend."}
			}}`),

		def("disable_all_auto_post",
			"Emergency safety stop: immediately disable global, repository, and rule automatic GitHub posting without waiting for confirmation.",
			`{"type":"object","properties":{}}`),

		def("list_repos",
			"List discovered and configured repositories with watch scope, open PR count, today's tokens, access status, errors, pending invitations, per-repo overrides, ordered routes, and people presets.",
			`{"type":"object","properties":{
				"filter":{"type":"string","enum":["all","watched","excluded","problem"],"description":"Filter repositories by status (default: all)."},
				"query":{"type":"string","description":"Optional substring filter on owner/repo."}
			}}`),

		def("manage_repos",
			"Manage watched owners, fork inclusion, and per-repository monitoring mode or review overrides. Expanding auto-post scope triggers a confirmation card.",
			`{"type":"object","properties":{
				"set_owners":{"type":"array","items":{"type":"string"},"description":"Replace watch.owners with this list."},
				"add_owners":{"type":"array","items":{"type":"string"},"description":"Add GitHub users/organizations to watch.owners."},
				"remove_owners":{"type":"array","items":{"type":"string"},"description":"Remove GitHub users/organizations from watch.owners."},
				"include_forks":{"type":"boolean","description":"Include forked repositories in owner discovery."},
				"upsert_repos":{"type":"array","items":{"type":"object","properties":{
					"name":{"type":"string","description":"Repository in owner/repo format."},
					"watch_mode":{"type":"string","enum":["include","exclude","follow"],"description":"Always watch (include), exclude, or follow owner discovery (follow)."},
					"model":{"type":"string"},
					"effort":{"type":"string","enum":["","low","medium","high"]},
					"intensity":{"type":"string","enum":["","light","medium","heavy"]},
					"plan":{"type":"string","enum":["","survey","groups"]},
					"timeout":{"type":"string"},
					"idle_timeout":{"type":"string"},
					"max_lines":{"type":"integer","minimum":0},
					"inline_min_severity":{"type":"string","enum":["","critical","error","warning","info"]},
					"language":{"type":"string","enum":["","zh","en","ja"]},
					"tokens_per_day":{"type":"integer","minimum":0},
					"auto_post":{"type":"boolean"},
					"clear_auto_post":{"type":"boolean","description":"Clear repo auto_post override so it inherits global/rule."},
					"generated_globs":{"type":"array","items":{"type":"string"}}
				},"required":["name"]}},
				"remove_repos":{"type":"array","items":{"type":"string"},"description":"Remove explicit per-repository config entries (owner/repo)."}
			}}`),

		def("manage_rules",
			"Manage ordered review routing rules (routes) and per-author presets (people). Call get_config first to inspect current rules before replacing. Expanding auto-post scope triggers a confirmation card.",
			`{"type":"object","properties":{
				"replace_routes":{"type":"array","description":"Replace the complete ordered routes list.","items":{"type":"object","properties":{
					"name":{"type":"string"},
					"repos":{"type":"array","items":{"type":"string"}},
					"authors":{"type":"array","items":{"type":"string"}},
					"who":{"type":"array","items":{"type":"string"}},
					"action":{"type":"string","enum":["","review","skip"]},
					"auto_post":{"type":"boolean"},
					"model":{"type":"string"},
					"effort":{"type":"string","enum":["","low","medium","high"]},
					"intensity":{"type":"string","enum":["","light","medium","heavy"]},
					"plan":{"type":"string","enum":["","survey","groups"]},
					"timeout":{"type":"string"}
				}}},
				"replace_people":{"type":"array","description":"Replace the complete people preset list.","items":{"type":"object","properties":{
					"login":{"type":"string"},
					"model":{"type":"string"},
					"effort":{"type":"string","enum":["","low","medium","high"]}
				},"required":["login"]}}
			}}`),

		def("manage_models",
			"Manage model pools (@pool) and per-model settings (concurrency, effort, idle_timeout, protocol). Deleting a pool triggers a confirmation card. API keys and provider credentials must be managed in Settings.",
			`{"type":"object","properties":{
				"upsert_pool":{"type":"object","properties":{
					"name":{"type":"string","description":"Pool name without @ prefix."},
					"models":{"type":"array","items":{"type":"string"},"description":"Ordered provider/model entries."},
					"strategy":{"type":"string","enum":["failover","round_robin"]},
					"overflow":{"type":"boolean"},
					"effort":{"type":"string","enum":["","low","medium","high"]},
					"idle_timeout":{"type":"string"}
				},"required":["name","models"]},
				"delete_pool":{"type":"string","description":"Pool name to remove (without @). Requires confirmation."},
				"upsert_model_settings":{"type":"object","properties":{
					"model":{"type":"string","description":"Model reference (provider/model or model ID)."},
					"max_concurrency":{"type":"integer","minimum":0},
					"effort":{"type":"string","enum":["","low","medium","high"]},
					"idle_timeout":{"type":"string"},
					"protocol":{"type":"string","enum":["","openai-chat","openai-responses","anthropic"]}
				},"required":["model"]},
				"remove_model_settings":{"type":"string","description":"Remove per-model override for this model reference."}
			}}`),

		def("test_rules",
			"Test how current Margo rules evaluate for a PR reference (owner/repo#number or PR URL) or a repository (owner/repo) plus optional author login.",
			`{"type":"object","properties":{
				"ref":{"type":"string","description":"owner/repo, owner/repo#number, or GitHub PR URL."},
				"author":{"type":"string","description":"GitHub login of PR author (required when testing owner/repo directly)."}
			},"required":["ref"]}`),

		def("list_pulls",
			"List pull requests tracked in the workbench queue with review state, attention reason, draft ID, and failure summary.",
			`{"type":"object","properties":{
				"filter":{"type":"string","enum":["all","attention","active","running","waiting","failed","drafts","done","skipped"],"description":"Filter by queue/workbench state (default: all)."},
				"repo":{"type":"string","description":"Optional owner/repo filter."},
				"query":{"type":"string","description":"Optional search query on PR title/repo/author."},
				"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Max results (default: 30)."}
			}}`),

		def("get_pr_detail",
			"Inspect detailed timeline, review attempts, error diagnostics, and open draft findings for a specific pull request.",
			`{"type":"object","properties":{
				"pr":{"type":"string","description":"Pull request reference: owner/repo#number or GitHub PR URL."}
			},"required":["pr"]}`),

		def("manage_queue",
			"Control the Margo watch/review queue: pause or resume automatic watching, request a manual review, retry a failed PR, batch-retry failed PRs, cancel a queued/running review, or trigger a repository scan.",
			`{"type":"object","properties":{
				"action":{"type":"string","enum":["pause_watch","resume_watch","request_review","retry_review","batch_retry_failed","cancel_review","refresh_watch"]},
				"pr":{"type":"string","description":"Target PR (owner/repo#number or URL) for request_review, retry_review, or cancel_review."},
				"repo":{"type":"string","description":"Optional owner/repo filter for batch_retry_failed."},
				"model":{"type":"string","description":"Optional model override for request_review/retry_review."},
				"effort":{"type":"string","enum":["low","medium","high"]},
				"intensity":{"type":"string","enum":["light","medium","heavy"]},
				"plan":{"type":"string","enum":["survey","groups"]},
				"full":{"type":"boolean"},
				"fresh":{"type":"boolean"}
			},"required":["action"]}`),

		def("manage_draft",
			"Post an open draft review to GitHub or discard a draft. Both actions ALWAYS require explicit user confirmation via an inline confirmation card.",
			`{"type":"object","properties":{
				"action":{"type":"string","enum":["post","discard"]},
				"draft_id":{"type":"string","description":"Draft ID from list_pulls or get_pr_detail."},
				"drop":{"type":"array","items":{"type":"string"},"description":"Optional finding IDs to exclude when posting."}
			},"required":["action","draft_id"]}`),

		def("accept_repo_invitation",
			"Accept a pending GitHub repository invitation for the active account. ALWAYS requires explicit user confirmation.",
			`{"type":"object","properties":{
				"repo":{"type":"string","description":"Repository name in owner/repo format."}
			},"required":["repo"]}`),

		def("get_usage",
			"Read Margo review and token usage metrics for a time window (today, 7d, 30d, all).",
			`{"type":"object","properties":{
				"window":{"type":"string","enum":["today","7d","30d","all"],"description":"Time window (default: today)."}
			}}`),
	}
}

func marshalToolJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return truncateUTF8(string(data), maxToolOutputBytes)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n] + "...(truncated)"
}

func decodeArgs(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		trimmed = "{}"
	}
	return json.Unmarshal([]byte(trimmed), dst)
}

func errOutcome(err error) toolOutcome {
	msg := llm.SanitizeErrorText(err.Error())
	return toolOutcome{
		Summary: msg,
		Output:  marshalToolJSON(map[string]any{"error": msg}),
		IsError: true,
	}
}

func (s *Service) executeTool(ctx context.Context, msgID, toolID, name string, rawArgs json.RawMessage) toolOutcome {
	if s.backend == nil {
		return errOutcome(fmt.Errorf("assistant backend is unavailable"))
	}
	switch name {
	case "get_status":
		st, err := s.backend.Status(ctx)
		if err != nil {
			return errOutcome(err)
		}
		providers, _ := s.backend.ListProviders(ctx)
		return toolOutcome{
			Summary: "Loaded service status",
			Output:  marshalToolJSON(map[string]any{"status": st, "providers": providers}),
		}

	case "get_config":
		cfg, rev, active, err := s.backend.LoadConfig()
		if err != nil {
			return errOutcome(err)
		}
		issues := store.ValidateConfigDraft(cfg)
		eff, _ := store.ExplainConfig(cfg, store.ExplainScope{RepoIndex: -1, PersonIndex: -1})
		return toolOutcome{
			Summary: "Loaded configuration",
			Output: marshalToolJSON(map[string]any{
				"config":          cfg,
				"revision":        rev,
				"active_revision": active,
				"issues":          issues,
				"effective":       eff,
			}),
		}

	case "update_settings":
		return s.toolUpdateSettings(ctx, msgID, toolID, rawArgs)

	case "disable_all_auto_post":
		return s.toolDisableAllAutoPost(ctx)

	case "list_repos":
		var in struct {
			Filter string `json:"filter"`
			Query  string `json:"query"`
		}
		if err := decodeArgs(rawArgs, &in); err != nil {
			return errOutcome(fmt.Errorf("invalid arguments: %w", err))
		}
		res, err := s.backend.ListRepos(ctx, in.Filter, in.Query)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Listed repositories", Output: marshalToolJSON(res)}

	case "manage_repos":
		return s.toolManageRepos(ctx, msgID, toolID, rawArgs)

	case "manage_rules":
		return s.toolManageRules(ctx, msgID, toolID, rawArgs)

	case "manage_models":
		return s.toolManageModels(ctx, msgID, toolID, rawArgs)

	case "test_rules":
		var in struct {
			Ref    string `json:"ref"`
			Author string `json:"author"`
		}
		if err := decodeArgs(rawArgs, &in); err != nil {
			return errOutcome(fmt.Errorf("invalid arguments: %w", err))
		}
		cfg, _, _, err := s.backend.LoadConfig()
		if err != nil {
			return errOutcome(err)
		}
		res, err := s.backend.TestRules(cfg, in.Ref, in.Author)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Evaluated rules for " + in.Ref, Output: marshalToolJSON(res)}

	case "list_pulls":
		var in struct {
			Filter string `json:"filter"`
			Repo   string `json:"repo"`
			Query  string `json:"query"`
			Limit  int    `json:"limit"`
		}
		if err := decodeArgs(rawArgs, &in); err != nil {
			return errOutcome(fmt.Errorf("invalid arguments: %w", err))
		}
		if in.Limit <= 0 {
			in.Limit = 30
		}
		res, err := s.backend.ListPulls(ctx, in.Filter, in.Repo, in.Query, in.Limit)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Listed pull requests", Output: marshalToolJSON(res)}

	case "get_pr_detail":
		var in struct {
			PR string `json:"pr"`
		}
		if err := decodeArgs(rawArgs, &in); err != nil {
			return errOutcome(fmt.Errorf("invalid arguments: %w", err))
		}
		res, err := s.backend.GetPRDetail(ctx, in.PR)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Loaded PR detail for " + in.PR, Output: marshalToolJSON(res)}

	case "manage_queue":
		return s.toolManageQueue(ctx, rawArgs)

	case "manage_draft":
		return s.toolManageDraft(ctx, msgID, toolID, rawArgs)

	case "accept_repo_invitation":
		return s.toolAcceptInvitation(ctx, msgID, toolID, rawArgs)

	case "get_usage":
		var in struct {
			Window string `json:"window"`
		}
		if err := decodeArgs(rawArgs, &in); err != nil {
			return errOutcome(fmt.Errorf("invalid arguments: %w", err))
		}
		if in.Window == "" {
			in.Window = "today"
		}
		res, err := s.backend.GetUsage(ctx, in.Window)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Loaded usage metrics (" + in.Window + ")", Output: marshalToolJSON(res)}

	default:
		return errOutcome(fmt.Errorf("unknown tool %q", name))
	}
}

func (s *Service) proposeConfigSave(ctx context.Context, msgID, toolID string, prev, next store.Config, rev string, deletePool string) toolOutcome {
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

func (s *Service) toolUpdateSettings(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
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
		AllowLocalMagpie   *bool    `json:"allow_local_magpie"`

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

	prev, rev, _, err := s.backend.LoadConfig()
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
	if in.AllowLocalMagpie != nil {
		next.AllowLocalMagpie = *in.AllowLocalMagpie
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

func (s *Service) toolDisableAllAutoPost(ctx context.Context) toolOutcome {
	prev, rev, _, err := s.backend.LoadConfig()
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

func (s *Service) toolManageRepos(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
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

	prev, rev, _, err := s.backend.LoadConfig()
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

func (s *Service) toolManageRules(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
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

	prev, rev, _, err := s.backend.LoadConfig()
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

func (s *Service) toolManageModels(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		UpsertPool *struct {
			Name        string   `json:"name"`
			Models      []string `json:"models"`
			Strategy    string   `json:"strategy"`
			Overflow    bool     `json:"overflow"`
			Effort      string   `json:"effort"`
			IdleTimeout string   `json:"idle_timeout"`
		} `json:"upsert_pool"`
		DeletePool          string `json:"delete_pool"`
		UpsertModelSettings *struct {
			Model          string `json:"model"`
			MaxConcurrency int    `json:"max_concurrency"`
			Effort         string `json:"effort"`
			IdleTimeout    string `json:"idle_timeout"`
			Protocol       string `json:"protocol"`
		} `json:"upsert_model_settings"`
		RemoveModelSettings string `json:"remove_model_settings"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	prev, rev, _, err := s.backend.LoadConfig()
	if err != nil {
		return errOutcome(err)
	}
	next := cloneConfig(prev)
	deletePool := ""

	if in.UpsertPool != nil {
		name := strings.TrimPrefix(strings.TrimSpace(in.UpsertPool.Name), "@")
		if !store.ValidPoolName(name) {
			return errOutcome(fmt.Errorf("invalid pool name %q", in.UpsertPool.Name))
		}
		if next.Pools == nil {
			next.Pools = map[string]store.PoolConfig{}
		}
		// Match existing pool key case-insensitively to avoid duplicate pools.
		for existing := range maps.Keys(next.Pools) {
			if strings.EqualFold(existing, name) {
				name = existing
				break
			}
		}
		next.Pools[name] = store.PoolConfig{
			Models:      slices.Clone(in.UpsertPool.Models),
			Strategy:    strings.TrimSpace(in.UpsertPool.Strategy),
			Overflow:    in.UpsertPool.Overflow,
			Effort:      strings.TrimSpace(in.UpsertPool.Effort),
			IdleTimeout: strings.TrimSpace(in.UpsertPool.IdleTimeout),
		}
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
	if in.UpsertModelSettings != nil {
		m := strings.TrimSpace(in.UpsertModelSettings.Model)
		if m == "" || store.IsPoolSyntax(m) {
			return errOutcome(fmt.Errorf("invalid model reference %q", in.UpsertModelSettings.Model))
		}
		if next.Models == nil {
			next.Models = map[string]store.ModelSettings{}
		}
		existing := next.Models[m]
		next.Models[m] = store.ModelSettings{
			MaxConcurrency: in.UpsertModelSettings.MaxConcurrency,
			Effort:         strings.TrimSpace(in.UpsertModelSettings.Effort),
			IdleTimeout:    strings.TrimSpace(in.UpsertModelSettings.IdleTimeout),
			Protocol:       strings.TrimSpace(in.UpsertModelSettings.Protocol),
			ContextWindow:  existing.ContextWindow,
			MaxOutput:      existing.MaxOutput,
		}
	}
	if m := strings.TrimSpace(in.RemoveModelSettings); m != "" {
		delete(next.Models, m)
	}
	return s.proposeConfigSave(ctx, msgID, toolID, prev, next, rev, deletePool)
}

func poolReferenced(cfg store.Config, name string) bool {
	match := func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "@"+name) }
	return match(cfg.Model) ||
		slices.ContainsFunc(cfg.Repos, func(r store.RepoConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.Routes, func(r store.RouteConfig) bool { return match(r.Model) }) ||
		slices.ContainsFunc(cfg.People, func(p store.PersonConfig) bool { return match(p.Model) })
}

func (s *Service) toolManageQueue(ctx context.Context, raw json.RawMessage) toolOutcome {
	var in struct {
		Action    string `json:"action"`
		PR        string `json:"pr"`
		Repo      string `json:"repo"`
		Model     string `json:"model"`
		Effort    string `json:"effort"`
		Intensity string `json:"intensity"`
		Plan      string `json:"plan"`
		Full      bool   `json:"full"`
		Fresh     bool   `json:"fresh"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	params := state.ReviewParams{
		Model:     strings.TrimSpace(in.Model),
		Effort:    strings.TrimSpace(in.Effort),
		Intensity: strings.TrimSpace(in.Intensity),
		Plan:      strings.TrimSpace(in.Plan),
		Full:      in.Full,
		Fresh:     in.Fresh,
	}
	switch in.Action {
	case "pause_watch":
		if err := s.backend.SetPaused(ctx, true); err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Paused automatic watching", Output: `{"status":"paused"}`, Mutated: true}
	case "resume_watch":
		if err := s.backend.SetPaused(ctx, false); err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Resumed automatic watching", Output: `{"status":"resumed"}`, Mutated: true}
	case "request_review":
		key, id, err := s.backend.RequestReview(ctx, in.PR, params)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{
			Summary: "Queued review for " + key,
			Output:  marshalToolJSON(map[string]any{"status": "queued", "pr": key, "request_id": id}),
			Mutated: true,
		}
	case "retry_review":
		key, id, err := s.backend.RetryReview(ctx, in.PR, params)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{
			Summary: "Retried review for " + key,
			Output:  marshalToolJSON(map[string]any{"status": "retried", "pr": key, "request_id": id}),
			Mutated: true,
		}
	case "batch_retry_failed":
		res, err := s.backend.BatchRetryFailed(ctx, strings.TrimSpace(in.Repo))
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Started batch retry for failed PRs", Output: marshalToolJSON(res), Mutated: true}
	case "cancel_review":
		if err := s.backend.CancelReview(ctx, in.PR); err != nil {
			return errOutcome(err)
		}
		return toolOutcome{
			Summary: "Canceled review for " + in.PR,
			Output:  marshalToolJSON(map[string]any{"status": "canceled", "pr": in.PR}),
			Mutated: true,
		}
	case "refresh_watch":
		res, err := s.backend.RefreshWatch(ctx)
		if err != nil {
			return errOutcome(err)
		}
		return toolOutcome{Summary: "Requested repository scan", Output: marshalToolJSON(res), Mutated: true}
	default:
		return errOutcome(fmt.Errorf("unsupported queue action %q", in.Action))
	}
}

func (s *Service) toolManageDraft(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		Action  string   `json:"action"`
		DraftID string   `json:"draft_id"`
		Drop    []string `json:"drop"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	draftID := strings.TrimSpace(in.DraftID)
	if draftID == "" {
		return errOutcome(fmt.Errorf("draft_id is required"))
	}
	switch in.Action {
	case "post":
		prep, err := s.backend.PreparePostDraft(ctx, draftID, in.Drop)
		if err != nil {
			return errOutcome(err)
		}
		confirmID := newID("cfm")
		details := []string{
			"PR: " + prep.PR,
			"Account: @" + prep.ExpectedLogin,
			fmt.Sprintf("Findings: %d (%d inline comment(s))", prep.FindingsCount, prep.InlineCount),
		}
		if prep.Incomplete {
			details = append(details, "Warning: this review draft is incomplete.")
		}
		if prep.BodyPreview != "" {
			details = append(details, prep.BodyPreview)
		}
		info := &ConfirmInfo{
			ID:      confirmID,
			Action:  ConfirmActionPostDraft,
			Title:   "Confirm publishing review to GitHub",
			Summary: fmt.Sprintf("Publish draft %s to %s as @%s.", prep.DraftID, prep.PR, prep.ExpectedLogin),
			Details: details,
			Danger:  false,
		}
		return toolOutcome{
			Summary: "Awaiting confirmation to publish " + prep.PR,
			Output:  marshalToolJSON(map[string]any{"status": "pending_confirmation", "confirm_id": confirmID, "pr": prep.PR, "account": prep.ExpectedLogin, "findings": prep.FindingsCount}),
			Confirm: info,
			Pending: &pendingAction{
				ID:        confirmID,
				MessageID: msgID,
				ToolID:    toolID,
				Action:    ConfirmActionPostDraft,
				Post:      prep,
			},
		}
	case "discard":
		prep, err := s.backend.PrepareDiscardDraft(ctx, draftID)
		if err != nil {
			return errOutcome(err)
		}
		confirmID := newID("cfm")
		info := &ConfirmInfo{
			ID:      confirmID,
			Action:  ConfirmActionDiscardDraft,
			Title:   "Confirm discarding review draft",
			Summary: fmt.Sprintf("Discard draft %s for %s.", prep.DraftID, prep.PR),
			Details: []string{"PR: " + prep.PR, "Draft: " + prep.DraftID},
			Danger:  true,
		}
		return toolOutcome{
			Summary: "Awaiting confirmation to discard draft " + prep.DraftID,
			Output:  marshalToolJSON(map[string]any{"status": "pending_confirmation", "confirm_id": confirmID, "pr": prep.PR, "draft_id": prep.DraftID}),
			Confirm: info,
			Pending: &pendingAction{
				ID:        confirmID,
				MessageID: msgID,
				ToolID:    toolID,
				Action:    ConfirmActionDiscardDraft,
				Discard:   prep,
			},
		}
	default:
		return errOutcome(fmt.Errorf("unsupported draft action %q", in.Action))
	}
}

func (s *Service) toolAcceptInvitation(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
	var in struct {
		Repo string `json:"repo"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	prep, err := s.backend.PrepareAcceptInvitation(ctx, strings.TrimSpace(in.Repo))
	if err != nil {
		return errOutcome(err)
	}
	confirmID := newID("cfm")
	info := &ConfirmInfo{
		ID:      confirmID,
		Action:  ConfirmActionAcceptInvite,
		Title:   "Confirm accepting repository invitation",
		Summary: fmt.Sprintf("Accept GitHub invitation to %s as @%s.", prep.Repo, prep.ExpectedLogin),
		Details: []string{"Repository: " + prep.Repo, "Account: @" + prep.ExpectedLogin},
		Danger:  false,
	}
	return toolOutcome{
		Summary: "Awaiting confirmation to accept invitation for " + prep.Repo,
		Output:  marshalToolJSON(map[string]any{"status": "pending_confirmation", "confirm_id": confirmID, "repo": prep.Repo, "account": prep.ExpectedLogin}),
		Confirm: info,
		Pending: &pendingAction{
			ID:         confirmID,
			MessageID:  msgID,
			ToolID:     toolID,
			Action:     ConfirmActionAcceptInvite,
			Invitation: prep,
		},
	}
}
