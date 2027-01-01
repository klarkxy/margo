package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const maxToolOutputBytes = 16 * 1024

var (
	// ErrNotCommitted marks a canceled backend operation that never reached commit.
	ErrNotCommitted = errors.New("operation canceled before commit")
)

type toolOutcome struct {
	Suggestion       *QueueSuggestion
	Summary          string
	Changes          []FieldChange
	Output           string
	IsError          bool
	Err              error
	OutcomeUncertain bool
	Confirm          *ConfirmInfo
	Pending          *pendingAction
	Mutated          bool // true when service state/config changed so clients should refresh
}

func toolDefs() []llm.ToolDef {
	def := func(name, desc, schema string) llm.ToolDef {
		return llm.ToolDef{Name: name, Description: desc, Schema: json.RawMessage(schema)}
	}
	return []llm.ToolDef{
		def("read_guide",
			"Read built-in Margo behavior guides for one or more topics before explaining internal behavior, predicting side effects, or warning about configuration risks.",
			readGuideSchema()),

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
				"timeout":{"type":"string","description":"Per-review time limit, e.g. 30m. Clearing restores automatic timing (background reviews use 80% of the time remaining after preparation). Use 0s for no separate review limit. The job deadline still applies."},
				"idle_timeout":{"type":"string","description":"Model stream idle timeout duration, e.g. 2m."},
				"inline_min_severity":{"type":"string","enum":["critical","error","warning","info","none"],"description":"Minimum severity for inline PR comments. Use none for summary only."},
				"conservative_filter":{"type":"boolean","description":"Enable conservative secondary filtering."},
				"generated_globs":{"type":"array","items":{"type":"string"},"description":"Glob patterns treated as generated files."},
				"watch_interval":{"type":"string","description":"Watch poll interval duration, e.g. 2m."},
				"watch_debounce":{"type":"string","description":"Delay after push before reviewing, e.g. 5m."},
				"watch_job_timeout":{"type":"string","description":"Background job timeout duration, e.g. 45m."},
				"watch_max_retries":{"type":"integer","minimum":0,"description":"Automatic retry count (0 disables retries)."},
				"watch_wait_for_checks":{"type":"boolean","description":"Wait for GitHub CI checks before starting automatic reviews."},
				"watch_followup":{"type":"boolean","description":"Enable follow-up reviews on PR comments/updates."},
				"watch_auto_post":{"type":"boolean","description":"Enable or disable global automatic posting to GitHub."},
				"limit_per_hour":{"type":"integer","minimum":0,"description":"Max automatic reviews started per hour (0 restores the default of 3)."},
				"limit_per_day":{"type":"integer","minimum":0,"description":"Max automatic reviews started per 24 hours (0 restores the default of 20)."},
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
					"inline_min_severity":{"type":"string","enum":["","critical","error","warning","info","none"]},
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
					"models":{"type":"array","items":{"type":"string"},"description":"Ordered provider/model entries. Required for new pools. Omit to keep existing members."},
					"strategy":{"type":"string","enum":["","failover","round_robin"]},
					"overflow":{"type":"boolean"},
					"effort":{"type":"string","enum":["","low","medium","high"]},
					"idle_timeout":{"type":"string"}
				},"required":["name"]},
				"delete_pool":{"type":"string","description":"Pool name to remove (without @). Requires confirmation."},
				"upsert_model_settings":{"type":"object","properties":{
					"model":{"type":"string","description":"Model reference (provider/model or model ID)."},
					"max_pr_concurrency":{"type":"integer","minimum":0},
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
				"timeout":{"type":"string","description":"Optional per-review time limit for this run, for example 15m."},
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
			"Read Margo review and token usage metrics for a time window (today, 24h, 7d, 30d, all).",
			`{"type":"object","properties":{
				"window":{"type":"string","enum":["today","24h","7d","30d","all"],"description":"Time window (default: today)."}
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
		Err:     err,
	}
}

func (s *toolSession) executeTool(ctx context.Context, msgID, toolID, name string, rawArgs json.RawMessage) toolOutcome {
	if name == "read_guide" {
		return toolReadGuide(rawArgs)
	}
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
		cfg, rev, active, err := s.config()
		if err != nil {
			return errOutcome(err)
		}
		issues := store.ValidateConfigDraft(cfg)
		// Draft provider endpoints and key sources belong to the local editor.
		if s.plan != nil {
			for i := range cfg.Providers {
				cfg.Providers[i].BaseURL = ""
				cfg.Providers[i].APIKeyEnv = ""
			}
			cfg.GitHub.Accounts = nil
		}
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
		cfg, _, _, err := s.config()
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
		var focus *Focus
		if s.plan != nil {
			focus = s.plan.focus
		}
		res, err := s.backend.GetPRDetail(ctx, in.PR, focus)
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
			if s.plan != nil && s.plan.focus != nil && s.plan.focus.Area == "usage" && s.plan.focus.Window != "" {
				in.Window = s.plan.focus.Window
			}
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

func (s *toolSession) toolManageQueue(ctx context.Context, raw json.RawMessage) toolOutcome {
	var in struct {
		Action    string `json:"action"`
		PR        string `json:"pr"`
		Repo      string `json:"repo"`
		Model     string `json:"model"`
		Effort    string `json:"effort"`
		Intensity string `json:"intensity"`
		Plan      string `json:"plan"`
		Timeout   string `json:"timeout"`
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
		Timeout:   strings.TrimSpace(in.Timeout),
		Full:      in.Full,
		Fresh:     in.Fresh,
	}
	if s.plan != nil {
		intent := QueueSuggestion{Action: in.Action, PR: strings.TrimSpace(in.PR), Repo: strings.TrimSpace(in.Repo), Params: params}
		switch in.Action {
		case "request_review", "retry_review", "cancel_review":
			if intent.PR == "" {
				return errOutcome(fmt.Errorf("missing pull request"))
			}
		case "batch_retry_failed":
			if intent.Repo != "" && !store.ValidRepoName(intent.Repo) {
				return errOutcome(fmt.Errorf("invalid repository"))
			}
		case "pause_watch", "resume_watch", "refresh_watch":
		default:
			return errOutcome(fmt.Errorf("unknown queue operation"))
		}
		return toolOutcome{Summary: "Review in workbench", Suggestion: &intent, Output: marshalToolJSON(map[string]any{"status": "suggested", "executed": false, "action": in.Action})}
	}
	queueErrOutcome := func(err error) toolOutcome {
		out := errOutcome(err)
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) && !errors.Is(err, ErrNotCommitted) {
			out.OutcomeUncertain = true
		}
		return out
	}
	switch in.Action {
	case "pause_watch":
		if err := s.backend.SetPaused(ctx, true); err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{Summary: "Paused automatic watching", Output: `{"status":"paused"}`, Mutated: true}
	case "resume_watch":
		if err := s.backend.SetPaused(ctx, false); err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{Summary: "Resumed automatic watching", Output: `{"status":"resumed"}`, Mutated: true}
	case "request_review":
		key, id, err := s.backend.RequestReview(ctx, in.PR, params)
		if err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{
			Summary: "Queued review for " + key,
			Output:  marshalToolJSON(map[string]any{"status": "queued", "pr": key, "request_id": id}),
			Mutated: true,
		}
	case "retry_review":
		key, id, err := s.backend.RetryReview(ctx, in.PR, params)
		if err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{
			Summary: "Retried review for " + key,
			Output:  marshalToolJSON(map[string]any{"status": "retried", "pr": key, "request_id": id}),
			Mutated: true,
		}
	case "batch_retry_failed":
		res, err := s.backend.BatchRetryFailed(ctx, strings.TrimSpace(in.Repo))
		if err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{Summary: "Started batch retry for failed PRs", Output: marshalToolJSON(res), Mutated: true}
	case "cancel_review":
		if err := s.backend.CancelReview(ctx, in.PR); err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{
			Summary: "Canceled review for " + in.PR,
			Output:  marshalToolJSON(map[string]any{"status": "canceled", "pr": in.PR}),
			Mutated: true,
		}
	case "refresh_watch":
		res, err := s.backend.RefreshWatch(ctx)
		if err != nil {
			return queueErrOutcome(err)
		}
		return toolOutcome{Summary: "Requested repository scan", Output: marshalToolJSON(res), Mutated: true}
	default:
		return errOutcome(fmt.Errorf("unsupported queue action %q", in.Action))
	}
}

func (s *toolSession) toolManageDraft(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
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
		info := postDraftConfirmInfo(confirmID, prep)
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
		info := discardDraftConfirmInfo(confirmID, prep)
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

func (s *toolSession) toolAcceptInvitation(ctx context.Context, msgID, toolID string, raw json.RawMessage) toolOutcome {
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
	info := acceptInvitationConfirmInfo(confirmID, prep)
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

func postDraftConfirmInfo(confirmID string, prep *PreparedPost) *ConfirmInfo {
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
	return &ConfirmInfo{
		ID:      confirmID,
		Action:  ConfirmActionPostDraft,
		Title:   "Confirm publishing review to GitHub",
		Summary: fmt.Sprintf("Publish draft %s to %s as @%s.", prep.DraftID, prep.PR, prep.ExpectedLogin),
		Details: details,
		Danger:  false,
	}
}

func discardDraftConfirmInfo(confirmID string, prep *PreparedDiscard) *ConfirmInfo {
	return &ConfirmInfo{
		ID:      confirmID,
		Action:  ConfirmActionDiscardDraft,
		Title:   "Confirm discarding review draft",
		Summary: fmt.Sprintf("Discard draft %s for %s.", prep.DraftID, prep.PR),
		Details: []string{"PR: " + prep.PR, "Draft: " + prep.DraftID},
		Danger:  true,
	}
}

func acceptInvitationConfirmInfo(confirmID string, prep *PreparedInvitation) *ConfirmInfo {
	return &ConfirmInfo{
		ID:      confirmID,
		Action:  ConfirmActionAcceptInvite,
		Title:   "Confirm accepting repository invitation",
		Summary: fmt.Sprintf("Accept GitHub invitation to %s as @%s.", prep.Repo, prep.ExpectedLogin),
		Details: []string{"Repository: " + prep.Repo, "Account: @" + prep.ExpectedLogin},
		Danger:  false,
	}
}
