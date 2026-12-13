package store

import (
	"fmt"
	"regexp"
	"strings"
)

// RepoKey is only for named GitHub repositories. Path-only entries have no key.
func RepoKey(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

var (
	ownerPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9-]{0,38}$")
	repoPattern  = regexp.MustCompile("^[A-Za-z0-9_.-]{1,100}$")
)

func ValidOwner(owner string) bool {
	return ownerPattern.MatchString(owner) && !strings.HasSuffix(owner, "-") && !strings.Contains(owner, "--")
}

func ValidRepoName(name string) bool {
	owner, repo, ok := strings.Cut(strings.TrimSpace(name), "/")
	return ok && ValidOwner(owner) && repoPattern.MatchString(repo) && repo != "." && repo != ".."
}

func RepoIndex(cfg Config) map[string][]int {
	index := make(map[string][]int, len(cfg.Repos))
	for i, r := range cfg.Repos {
		if key := RepoKey(r.Name); key != "" {
			index[key] = append(index[key], i)
		}
	}
	return index
}

func RepoIndices(cfg Config, name string) []int {
	key := RepoKey(name)
	var matches []int
	if key != "" {
		for i, r := range cfg.Repos {
			if RepoKey(r.Name) == key {
				matches = append(matches, i)
			}
		}
	}
	return matches
}

// FindRepo never chooses a winner among conflicting entries.
func FindRepo(cfg Config, name string) *RepoConfig {
	if !ValidRepoName(name) {
		return nil
	}
	indices := RepoIndices(cfg, name)
	if len(indices) != 1 {
		return nil
	}
	return &cfg.Repos[indices[0]]
}

type ConfigIssue struct {
	Field   string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConfigIssues reports legacy problems that can be isolated at runtime. Never
// rewrite these inputs on load: users need the original values and indices.
func ConfigIssues(cfg Config) []ConfigIssue {
	issues := []ConfigIssue{}
	index := RepoIndex(cfg)
	for i, r := range cfg.Repos {
		key := RepoKey(r.Name)
		field := fmt.Sprintf("repos[%d].name", i)
		if ids := index[key]; len(ids) > 1 {
			issues = append(issues, ConfigIssue{field, "config_conflict", fmt.Sprintf("duplicate repository %q at indices %v; choose one value for each field", key, ids)})
		}
		if key != "" && !ValidRepoName(r.Name) {
			issues = append(issues, ConfigIssue{field, "invalid_repo", "expected a GitHub owner/repo"})
		}
	}
	for i, raw := range cfg.Watch.Owners {
		owner := strings.TrimSpace(raw)
		if !ValidOwner(owner) {
			msg := "expected one GitHub login without URLs, whitespace or separators"
			if strings.HasPrefix(owner, "@") {
				msg = "remove the @ prefix from the GitHub login"
			}
			issues = append(issues, ConfigIssue{fmt.Sprintf("watch.owners[%d]", i), "invalid_owner", msg})
		}
	}
	for i, a := range cfg.Watch.Authors {
		if !IsGitHubAuthorRole(a) || a != strings.TrimSpace(a) {
			msg := "invalid GitHub author role; automatic reviews paused"
			if IsGitHubAuthorRole(a) {
				msg = fmt.Sprintf("confirm role %q without surrounding whitespace; automatic reviews paused", strings.ToUpper(strings.TrimSpace(a)))
			}
			issues = append(issues, ConfigIssue{fmt.Sprintf("watch.authors[%d]", i), "invalid_role", msg})
		}
	}
	return issues
}

// ValidateConfigDraft performs the same config checks as a new write without
// touching disk. Transition checks additionally need the previous config.
func ValidateConfigDraft(cfg Config) []ConfigIssue {
	issues := ConfigIssues(cfg)
	if err := validateConfig(cfg); err != nil {
		issues = append(issues, ConfigIssue{"", "invalid_config", err.Error()})
	}
	return issues
}
