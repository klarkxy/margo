package gitx

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/store"
)

var (
	hooksDirMu    sync.Mutex
	hooksDirReady = map[string]bool{}
)

func ensureHooksDir(hooksDir string) error {
	hooksDirMu.Lock()
	if hooksDirReady[hooksDir] {
		hooksDirMu.Unlock()
		return nil
	}
	hooksDirMu.Unlock()

	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return fmt.Errorf("create empty git hooks directory in Margo's cache dir: %w", err)
	}
	hooksDirMu.Lock()
	hooksDirReady[hooksDir] = true
	hooksDirMu.Unlock()
	return nil
}

// IsNetworkSubcommand reports whether args invoke a git subcommand that may
// talk to a remote over HTTPS and therefore requires cached-clone credentials.
// Purely local commands (merge-base, ls-tree, show, diff, grep, blame, etc.)
// skip credential resolution completely, avoiding repeated gh auth token spawns.
func IsNetworkSubcommand(args []string) bool {
	return isNetworkGitSubcommand(args)
}

func isNetworkGitSubcommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a == "--" {
			return false
		}
		if strings.HasPrefix(a, "-") {
			// Skip option value for flags that take a separate argument.
			switch a {
			case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env":
				i++
			}
			continue
		}
		switch a {
		case "clone", "fetch", "fetch-pack", "ls-remote", "pull", "push", "submodule":
			return true
		default:
			return false
		}
	}
	return false
}

// IsAuthFailure reports whether git command output indicates an HTTP/credential
// authentication failure that may be resolved by refreshing the cached token.
func IsAuthFailure(output string) bool {
	s := strings.ToLower(output)
	for _, needle := range []string{
		"authentication failed",
		"invalid username or token",
		"invalid username or password",
		"could not read username",
		"terminal prompts disabled",
		"returned error: 401",
		"http 401",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

var (
	permanentHTTP4xx = regexp.MustCompile(`(?:the requested url returned error:|returned error:|http)\s*(?:400|401|403|404|410|422|451)\b`)
	transientHTTP5xx = regexp.MustCompile(`the requested url returned error:\s*5\d\d`)
)

// TransientError marks a git network operation failure that is worth an
// automatic retry. The wrapped error keeps the original command context.
type TransientError struct{ Err error }

func (e *TransientError) Error() string { return e.Err.Error() }
func (e *TransientError) Unwrap() error { return e.Err }

// IsTransient reports whether err is a git network transient.
func IsTransient(err error) bool {
	var transient *TransientError
	return errors.As(err, &transient)
}

// IsTransientOutput reports whether git stderr/stdout text has the shape of
// a transport failure rather than an authentication or repository error.
func IsTransientOutput(output string) bool {
	s := strings.ToLower(output)
	if IsAuthFailure(output) {
		return false
	}
	if permanentHTTP4xx.MatchString(s) {
		return false
	}
	for _, needle := range []string{
		"repository not found",
		"permission denied",
		"access denied",
		"forbidden",
	} {
		if strings.Contains(s, needle) {
			return false
		}
	}
	for _, needle := range []string{
		"rpc failed",
		"curl ",
		"early eof",
		"unexpected disconnect",
		"the remote end hung up unexpectedly",
		"could not resolve host",
		"temporary failure in name resolution",
		"connection reset",
		"connection was reset",
		"connection was aborted",
		"connection closed by",
		"broken pipe",
		"network is unreachable",
		"connection timed out",
		"operation timed out",
		"failed to connect",
		"ssl_",
		"tls_",
		"tls handshake",
		"tls:",
		"schannel",
		"gnutls",
		"fetch-pack: unexpected",
		"returned error: 429",
		"http 429",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return transientHTTP5xx.MatchString(s)
}

// IsCachedCloneDir reports whether dir lies inside Margo's managed cached-clone
// tree (<CacheDir>/repos), where gitx injects cached GitHub credentials.
func IsCachedCloneDir(dir string) bool {
	cache, err := store.CacheDir()
	if err != nil {
		return false
	}
	return isCachedCloneDir(cache, dir)
}

func isCachedCloneDir(cache, dir string) bool {
	repos := filepath.Join(cache, "repos")
	rel, err := filepath.Rel(repos, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// Command returns a git command for dir with Margo's hardening (design 4.5).
func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Margo's cache dir for git hardening: %w", err)
	}
	hooksDir := filepath.Join(cache, "state", "nohooks")
	if err := ensureHooksDir(hooksDir); err != nil {
		return nil, err
	}
	all := []string{"-c", "core.quotepath=off", "-c", "gc.auto=0", "-c", "grep.threads=4", "-c", "pack.threads=2", "-c", "core.hooksPath=" + hooksDir, "-C", dir}
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	proc.HideWindow(cmd)
	cmd.Env = append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1")
	cmd.Env = append(cmd.Env, credentialEnv(ctx, cache, dir, isNetworkGitSubcommand(args))...)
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
func credentialEnv(ctx context.Context, cache, dir string, needsNetwork bool) []string {
	if !isCachedCloneDir(cache, dir) {
		return nil
	}
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if !needsNetwork {
		return env
	}
	// An empty credential.helper resets the helper list, so a missing token
	// can never make git fall back to whatever account the machine-wide
	// helper happens to hold; private repositories then fail fast instead
	// of silently using a different identity than the API client.
	if token := cachedCloneToken(ctx); token != "" {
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
var (
	githubUserMu  sync.Mutex
	githubUser    string
	githubUserSet bool
)

// SetGitHubUser freezes the github.user value used for clone credentials.
// It must be called once at startup after loading the configuration.
func SetGitHubUser(user string) {
	githubUserMu.Lock()
	githubUser = strings.TrimSpace(user)
	githubUserSet = true
	githubUserMu.Unlock()
	InvalidateCloneTokenCache()
}

// cloneUser returns the frozen user; when startup never froze one (its
// first config read failed), the first successful read here freezes it for
// the rest of the process, so a transiently broken or edited config.json
// cannot split or switch the git and API identities mid-process.
func cloneUser() string {
	githubUserMu.Lock()
	if githubUserSet {
		u := githubUser
		githubUserMu.Unlock()
		return u
	}
	githubUserMu.Unlock()
	if cfg, err := store.LoadConfig(); err == nil {
		SetGitHubUser(cfg.GitHub.User)
	}
	githubUserMu.Lock()
	u := githubUser
	githubUserMu.Unlock()
	return u
}

type tokenFlight struct {
	gen  uint64
	user string
	done chan struct{}
	tok  string
}

var (
	cloneTokenTTL      = 5 * time.Minute
	cloneTokenMu       sync.Mutex
	cloneTokenVal      string
	cloneTokenUser     string
	cloneTokenExp      time.Time
	cloneTokenGen      uint64
	cloneTokenInFlight *tokenFlight
)

// InvalidateCloneTokenCache drops the cached clone token and bumps the cache
// generation so any in-flight resolution cannot write a stale token back.
func InvalidateCloneTokenCache() {
	cloneTokenMu.Lock()
	cloneTokenGen++
	cloneTokenVal = ""
	cloneTokenUser = ""
	cloneTokenExp = time.Time{}
	cloneTokenInFlight = nil
	cloneTokenMu.Unlock()
}

func cachedCloneToken(ctx context.Context) string {
	for attempt := 0; attempt < 3; attempt++ {
		// Call cloneUser() outside cloneTokenMu because its cold-start path
		// calls SetGitHubUser -> InvalidateCloneTokenCache (which locks cloneTokenMu).
		user := cloneUser()
		cloneTokenMu.Lock()
		gen := cloneTokenGen
		now := time.Now()
		if cloneTokenVal != "" && cloneTokenUser == user && now.Before(cloneTokenExp) {
			tok := cloneTokenVal
			cloneTokenMu.Unlock()
			return tok
		}
		f := cloneTokenInFlight
		if f == nil || f.gen != gen || f.user != user {
			f = &tokenFlight{gen: gen, user: user, done: make(chan struct{})}
			cloneTokenInFlight = f
			go func(flight *tokenFlight) {
				resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				tok := resolveCloneToken(resolveCtx)
				actualUser := cloneUser()
				cloneTokenMu.Lock()
				flight.tok = tok
				if cloneTokenInFlight == flight {
					cloneTokenInFlight = nil
				}
				if tok != "" && cloneTokenGen == flight.gen && actualUser == flight.user {
					cloneTokenVal = tok
					cloneTokenUser = actualUser
					cloneTokenExp = time.Now().Add(cloneTokenTTL)
				}
				cloneTokenMu.Unlock()
				close(flight.done)
			}(f)
		}
		cloneTokenMu.Unlock()

		select {
		case <-f.done:
			curUser := cloneUser()
			cloneTokenMu.Lock()
			stillValid := cloneTokenGen == f.gen && curUser == f.user
			cloneTokenMu.Unlock()
			if stillValid {
				return f.tok
			}
		case <-ctx.Done():
			return ""
		}
	}
	return ""
}

// resolveCloneToken mirrors the API client's token chain: with github.user
// configured the token comes only from that gh account, otherwise GH_TOKEN,
// GITHUB_TOKEN and the active gh account are tried in order. It is a
// variable so tests can stub it.
var resolveCloneToken = func(ctx context.Context) string {
	if user := cloneUser(); user != "" {
		cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
		proc.HideWindow(cmd)
		if out, err := perf.Output(ctx, cmd); err == nil {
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
	if out, err := perf.Output(ctx, cmd); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}
