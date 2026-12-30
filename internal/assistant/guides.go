package assistant

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

//go:embed guides/*.md
var guideFS embed.FS

type guideEntry struct {
	ID      string
	File    string
	Summary string
}

var guideCatalog = []guideEntry{
	{
		ID:      "watch_scope",
		File:    "guides/watch_scope.md",
		Summary: "Owner discovery, forks and upstream sync behavior (open PRs only), archived/disabled repos, watch_mode precedence, invitations, access blocks.",
	},
	{
		ID:      "rules_routing",
		File:    "guides/rules_routing.md",
		Summary: "Ordered routes evaluation, repos/authors/who matching, action vs model-only routes, people presets, option precedence.",
	},
	{
		ID:      "auto_post",
		File:    "guides/auto_post.md",
		Summary: "Draft vs automatic posting, rule/repo/global auto_post precedence, incomplete draft and eligibility guards, inline severity folding, confirmations, emergency stop.",
	},
	{
		ID:      "review_lifecycle",
		File:    "guides/review_lifecycle.md",
		Summary: "Open PR triggers, draft/locked PRs, debounce, wait_for_checks, max_lines, timeouts, checkpoints/retries, follow-up and /margo recheck.",
	},
	{
		ID:      "models_pools",
		File:    "guides/models_pools.md",
		Summary: "provider/model and @pool syntax, failover vs round_robin, overflow, per-model overrides, credential boundaries.",
	},
	{
		ID:      "quotas_limits",
		File:    "guides/quotas_limits.md",
		Summary: "Hourly/daily review and token limits (wait vs drop), concurrency vs worker_concurrency, manual express priority, pause and rate-limit backoff.",
	},
}

func guideTopicIDs() []string {
	ids := make([]string, len(guideCatalog))
	for i, g := range guideCatalog {
		ids[i] = g.ID
	}
	return ids
}

func guideIndexPrompt() string {
	var sb strings.Builder
	sb.WriteString("Built-in Margo behavior guides (load on demand via read_guide):\n")
	for _, g := range guideCatalog {
		sb.WriteString("- ")
		sb.WriteString(g.ID)
		sb.WriteString(": ")
		sb.WriteString(g.Summary)
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n")
}

func readGuideSchema() string {
	ids, _ := json.Marshal(guideTopicIDs())
	return fmt.Sprintf(`{"type":"object","properties":{"topics":{"type":"array","items":{"type":"string","enum":%s},"minItems":1,"maxItems":%d,"description":"One or more guide topic IDs to read."}},"required":["topics"]}`, string(ids), len(guideCatalog))
}

func lookupGuide(topic string) (guideEntry, string, bool) {
	key := strings.ToLower(strings.TrimSpace(topic))
	for _, g := range guideCatalog {
		if g.ID == key {
			data, err := guideFS.ReadFile(g.File)
			if err != nil {
				return guideEntry{}, "", false
			}
			return g, strings.TrimSpace(string(data)), true
		}
	}
	return guideEntry{}, "", false
}

func toolReadGuide(raw json.RawMessage) toolOutcome {
	var in struct {
		Topics []string `json:"topics"`
		Topic  string   `json:"topic"`
	}
	if err := decodeArgs(raw, &in); err != nil {
		return errOutcome(fmt.Errorf("invalid arguments: %w", err))
	}
	requested := slices.Clone(in.Topics)
	if len(requested) == 0 && strings.TrimSpace(in.Topic) != "" {
		requested = []string{in.Topic}
	}
	if len(requested) == 0 {
		return errOutcome(fmt.Errorf("at least one topic is required; available topics: %s", strings.Join(guideTopicIDs(), ", ")))
	}

	type guideResult struct {
		Topic   string `json:"topic"`
		Content string `json:"content"`
	}
	seen := make(map[string]bool, len(requested))
	loaded := make([]guideResult, 0, len(requested))
	loadedIDs := make([]string, 0, len(requested))
	var unknown []string
	for _, rawTopic := range requested {
		key := strings.ToLower(strings.TrimSpace(rawTopic))
		if key == "" {
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		entry, content, ok := lookupGuide(key)
		if !ok {
			unknown = append(unknown, rawTopic)
			continue
		}
		loaded = append(loaded, guideResult{Topic: entry.ID, Content: content})
		loadedIDs = append(loadedIDs, entry.ID)
	}
	if len(unknown) > 0 {
		return errOutcome(fmt.Errorf("unknown guide topic(s): %s; available topics: %s", strings.Join(unknown, ", "), strings.Join(guideTopicIDs(), ", ")))
	}
	if len(loaded) == 0 {
		return errOutcome(fmt.Errorf("at least one topic is required; available topics: %s", strings.Join(guideTopicIDs(), ", ")))
	}

	summary := "Loaded guide: " + loadedIDs[0]
	if len(loadedIDs) > 1 {
		summary = "Loaded guides: " + strings.Join(loadedIDs, ", ")
	}
	return toolOutcome{
		Summary: summary,
		Output:  marshalToolJSON(map[string]any{"guides": loaded}),
	}
}
