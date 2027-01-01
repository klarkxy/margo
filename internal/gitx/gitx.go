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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/secret"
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

type TransientError struct {
	Err         error
	Interrupted bool // A dropped transfer, eligible for one in-place fetch retry.
}

func (e *TransientError) Error() string { return e.Err.Error() }
func (e *TransientError) Unwrap() error { return e.Err }

func IsTransient(err error) bool {
	var transient *TransientError
	return errors.As(err, &transient)
}

// Classify the original stderr, never the command line or a wrapped error.
// A timeout or HTTP rejection can also end with a disconnect diagnostic.
// Strip remote URLs before matching so repository names like timeout-utils or
// certificate-service do not skew transfer classification.
var (
	transferInterrupted = regexp.MustCompile(`\bcurl 56\b|\bssl_error_syscall\b|connection (?:was )?reset|(?:ssl|tls).*unexpected eof|tls connection was non-properly terminated`)
	deferToPolicy       = regexp.MustCompile(`\bcurl (?:22|28)\b|timed out|time-?out|operation too slow|certificate|(?:http(?:/[\d.]+)?|returned error:)\s*[45]\d\d\b|rate limit|too many requests|retry-after`)
	remoteURLPattern    = regexp.MustCompile(`(?:https?|ssh|git)://[^\s'"]+|[a-z0-9._-]+@[a-z0-9._-]+:[^\s'"]+`)
)

func WrapNetworkError(err error, stderr string) error {
	if !IsTransientOutput(stderr) {
		return err
	}
	s := remoteURLPattern.ReplaceAllString(strings.ToLower(stderr), " ")
	return &TransientError{Err: err, Interrupted: transferInterrupted.MatchString(s) && !deferToPolicy.MatchString(s)}
}

func IsTransientOutput(output string) bool {
	s := strings.ToLower(output)
	if IsAuthFailure(output) {
		return false
	}
	if permanentHTTP4xx.MatchString(s) {
		return false
	}
	// Permanent failures that the positive list below would otherwise match.
	// Certificate errors arrive with a "schannel:", "tls:" or "ssl " prefix,
	// so they have to be rejected before the transient keywords run.
	for _, needle := range []string{
		"repository not found",
		"permission denied",
		"access denied",
		"forbidden",
		"ssl certificate problem",
		"certificate verify failed",
		"certificate has expired",
		"server certificate verification failed",
		"failed to verify certificate",
		"x509: certificate",
		"no alternative certificate subject name",
		"sec_e_untrusted_root",
		"sec_e_cert_expired",
		"sec_e_wrong_principal",
		"crypt_e_revoked",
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
		"ssl connection timeout",
		"connection timeout",
		"connection time-out",
		"resolving timed out",
		"timeout was reached",
		"operation too slow",
		"ssl connect error",
		"tls connect error",
		"recv failure",
		"send failure",
		"empty reply from server",
		"http/2 stream",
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

func IsCachedCloneDir(dir string) bool {
	cache, err := store.CacheDir()
	if err != nil {
		return false
	}
	return isCachedCloneDir(cache, dir)
}

func isCachedCloneDir(cache, dir string) bool {
	if strings.TrimSpace(cache) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	repos := filepath.Join(cache, "repos")
	return pathx.IsWithin(repos, dir)
}

func hasCoreLongpathsArg(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "" {
			continue
		}
		if a == "--" || !strings.HasPrefix(a, "-") {
			return false
		}
		if a == "-c" {
			if i+1 < len(args) && isCoreLongpathsConfig(args[i+1]) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-c") && isCoreLongpathsConfig(a[2:]) {
			return true
		}
		switch a {
		case "-C", "--git-dir", "--work-tree", "--namespace", "--config-env":
			i++
		}
	}
	return false
}

func isCoreLongpathsConfig(kv string) bool {
	key, _, _ := strings.Cut(kv, "=")
	return strings.EqualFold(strings.TrimSpace(key), "core.longpaths")
}

func Command(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Margo's cache dir for git hardening: %w", err)
	}
	hooksDir := filepath.Join(cache, "state", "nohooks")
	if err := ensureHooksDir(hooksDir); err != nil {
		return nil, err
	}
	all := []string{"-c", "core.quotepath=off", "-c", "gc.auto=0", "-c", "grep.threads=4", "-c", "pack.threads=2", "-c", "core.hooksPath=" + hooksDir}
	if runtime.GOOS == "windows" && !hasCoreLongpathsArg(args) {
		all = append(all, "-c", "core.longpaths=true")
	}
	all = append(all, "-C", dir)
	all = append(all, args...)
	cmd := exec.CommandContext(ctx, "git", all...)
	proc.HideWindow(cmd)
	cmd.WaitDelay = proc.DefaultWaitDelay
	cmd.Env = append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1")
	cmd.Env = append(cmd.Env, credentialEnv(ctx, cache, dir, isNetworkGitSubcommand(args))...)
	return cmd, nil
}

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

var (
	githubUserMu  sync.Mutex
	githubUser    string
	githubUserSet bool
)

func SetGitHubUser(user string) {
	githubUserMu.Lock()
	githubUser = strings.TrimSpace(user)
	githubUserSet = true
	githubUserMu.Unlock()
	InvalidateCloneTokenCache()
}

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

var resolveCloneToken = func(ctx context.Context) string {
	if user := cloneUser(); user != "" {
		if tok, err := secret.GetGitHub(user); err == nil && strings.TrimSpace(tok) != "" {
			return strings.TrimSpace(tok)
		}
		cmd := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user)
		proc.HideWindow(cmd)
		cmd.WaitDelay = proc.DefaultWaitDelay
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
	cmd.WaitDelay = proc.DefaultWaitDelay
	if out, err := perf.Output(ctx, cmd); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}
