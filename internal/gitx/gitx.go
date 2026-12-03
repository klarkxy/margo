package gitx

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/store"
)

// Command returns a git command for dir with Margo's hardening (design 4.5).
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Margo's cache dir for git hardening: %w", err)
	}
	hooksDir := filepath.Join(cache, "state", "nohooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("create empty git hooks directory in Margo's cache dir: %w", err)
	}
	all := []string{"-c", "core.quotepath=off", "-c", "core.hooksPath=" + hooksDir, "-C", dir}
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	proc.HideWindow(cmd)
	cmd.Env = append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1")
	cmd.Env = append(cmd.Env, credentialEnv(ctx, cache, dir)...)
	return cmd, nil
}

// credentialEnv authenticates git operations inside cached clones
// (<CacheDir>/repos/<owner>/<repo>). Those clones back unattended service
// work: they must never block on an interactive credential prompt, and the
// token must match the identity the API client uses, because that identity
// is what can see private discovered repositories. The extraheader key is
// scoped to https://github.com/, so git never sends the token elsewhere.
// Operations in regular working copies are untouched, so interactive CLI
// use keeps git's normal credential prompting.
func credentialEnv(ctx context.Context, cache, dir string) []string {
	repos := filepath.Join(cache, "repos")
	rel, err := filepath.Rel(repos, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil
	}
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	// An empty credential.helper resets the helper list, so a missing token
	// can never make git fall back to whatever account the machine-wide
	// helper happens to hold; private repositories then fail fast instead
	// of silently using a different identity than the API client.
	if token := resolveCloneToken(ctx); token != "" {
		env = append(env,
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
			"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)),
			"GIT_CONFIG_KEY_1=credential.helper",
			"GIT_CONFIG_VALUE_1=",
		)
	} else {
		env = append(env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=",
		)
	}
	return env
}

// githubUser is frozen at startup so git credentials and the API client
// resolve the same identity even if config.json is edited or unreadable
// later; github.user is documented as requiring a restart.
var githubUser string
var githubUserSet bool

// SetGitHubUser freezes the github.user value used for clone credentials.
// It must be called once at startup after loading the configuration.
func SetGitHubUser(user string) {
	githubUser = strings.TrimSpace(user)
	githubUserSet = true
}

// cloneUser returns the frozen user; when startup never froze one (its
// first config read failed), the first successful read here freezes it for
// the rest of the process, so a transiently broken or edited config.json
// cannot split or switch the git and API identities mid-process.
func cloneUser() string {
	if githubUserSet {
		return githubUser
	}
	if cfg, err := store.LoadConfig(); err == nil {
		SetGitHubUser(cfg.GitHub.User)
	}
	return githubUser
}

// resolveCloneToken mirrors the API client's token chain: with github.user
// configured the token comes only from that gh account, otherwise GH_TOKEN,
// GITHUB_TOKEN and the active gh account are tried in order. It is a
// variable so tests can stub it.
var resolveCloneToken = func(ctx context.Context) string {
	if user := cloneUser(); user != "" {
		cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
		proc.HideWindow(cmd)
		if out, err := cmd.Output(); err == nil {
			return strings.TrimSpace(string(out))
		}
		return ""
	}
	if token := strings.TrimSpace(os.Getenv("GH_TOKEN")); token != "" {
		return token
	}
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		return token
	}
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	proc.HideWindow(cmd)
	if out, err := cmd.Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}
