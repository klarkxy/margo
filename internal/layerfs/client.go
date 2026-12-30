package layerfs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
)

// Error retains the CLI refusal, including codes added by later 2.x releases.
type Error struct {
	Code    string          `json:"error"`
	Message string          `json:"message"`
	Fix     string          `json:"fix"`
	Detail  json.RawMessage `json:"detail"`
}

func (e *Error) Error() string { return "layerfs " + e.Code + ": " + e.Message }
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

type Client struct {
	command string
	args    []string
	distro  string
	root    string
	wsl     bool
	managed bool
	timeout time.Duration
}

func isPOSIXPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//")
}

func New(cfg Config, root string) (*Client, error) {
	if cfg.Command == "" && len(cfg.Args) > 0 {
		return nil, errors.New("layerfs args require command")
	}
	c := &Client{command: cfg.Command, managed: root == "", timeout: 15 * time.Second}
	if cfg.CallTimeout != "" {
		d, err := time.ParseDuration(cfg.CallTimeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid layerfs call_timeout %q", cfg.CallTimeout)
		}
		c.timeout = d
	}
	if root == "" {
		root = cfg.Root
	}
	if c.command == "" && runtime.GOOS == "windows" {
		c.command, c.distro, c.wsl = "wsl.exe", cfg.WSLDistro, true
		if root != "" {
			root = path.Clean(root)
			if !path.IsAbs(root) || root == "/mnt" || strings.HasPrefix(root, "/mnt/") {
				return nil, errors.New("layerfs requires a native absolute WSL2 root outside /mnt")
			}
		}
	} else if len(cfg.Args) > 0 {
		c.args = slices.Clone(cfg.Args)
		if root != "" {
			if runtime.GOOS == "windows" && (filepath.VolumeName(root) != "" || strings.Contains(root, "\\")) {
				abs, err := filepath.Abs(root)
				if err != nil {
					return nil, err
				}
				root = abs
			} else {
				root = path.Clean(root)
			}
		}
	} else {
		if c.command == "" {
			c.command = "layerfs"
		}
		if root == "" {
			cache, err := os.UserCacheDir()
			if err != nil {
				return nil, err
			}
			root = filepath.Join(cache, "margo", "layerfs")
		}
		if runtime.GOOS == "windows" && isPOSIXPath(root) {
			root = path.Clean(root)
		} else {
			abs, err := filepath.Abs(root)
			if err != nil {
				return nil, err
			}
			root = abs
		}
	}
	c.root = root
	return c, nil
}

// OpenExisting probes a user-selected project without initializing any store.
func OpenExisting(cfg Config, root string) (*Client, error) {
	c, err := New(cfg, root)
	if err != nil {
		return nil, err
	}
	c.managed = false
	return c, nil
}

// IsRemote reports whether the LayerFS command operates outside the local host
// filesystem (WSL2, a command+args bridge such as Docker/SSH, or a POSIX root
// path on Windows).
func (c *Client) IsRemote() bool {
	if c == nil {
		return false
	}
	if c.wsl || len(c.args) > 0 {
		return true
	}
	return runtime.GOOS == "windows" && isPOSIXPath(c.root)
}

// Root identifies the cache across clients. WSL resolves HOME inside the
// distro, and command+args clients return a stable non-abs exec identifier.
func (c *Client) Root() string {
	if c.wsl {
		root := c.root
		if root == "" {
			root = "$HOME/.cache/margo/layerfs"
		}
		return "wsl:" + c.distro + ":" + root
	}
	if len(c.args) > 0 {
		id := "exec:" + c.command + ":" + strings.Join(c.args, " ")
		if c.root != "" {
			return id + ":" + c.root
		}
		return id
	}
	return c.root
}

type probeKey struct {
	command string
	args    string
	distro  string
	root    string
	wsl     bool
	managed bool
	strict  bool
	timeout time.Duration
}

func (c *Client) probeKey(strict bool) probeKey {
	var b strings.Builder
	for _, a := range c.args {
		fmt.Fprintf(&b, "%d:%s;", len(a), a)
	}
	return probeKey{
		command: c.command,
		args:    b.String(),
		distro:  c.distro,
		root:    c.root,
		wsl:     c.wsl,
		managed: c.managed,
		strict:  strict,
		timeout: c.timeout,
	}
}

type probeResult struct {
	done    chan struct{}
	expires time.Time
	err     error
	cached  bool
}

var (
	probeCacheTTL        = time.Minute
	probeTimeoutCacheTTL = time.Minute
	probeNow             = time.Now
	probeCheck           = func(c *Client, ctx context.Context) error { return c.check(ctx) }
)

var probes = struct {
	sync.Mutex
	entries map[probeKey]*probeResult
}{entries: make(map[probeKey]*probeResult)}

func shouldCacheProbeResult(err error, strict bool) (bool, time.Duration) {
	if err == nil {
		return true, probeCacheTTL
	}
	if errors.Is(err, context.Canceled) {
		return false, 0
	}
	if errors.Is(err, context.DeadlineExceeded) {
		if !strict && IsCallTimeout(err) {
			return true, probeTimeoutCacheTTL
		}
		return false, 0
	}
	return true, probeCacheTTL
}

func wrapCallerContextErr(op string, elapsed time.Duration, err error) error {
	var src TimeoutSource
	if errors.Is(err, context.DeadlineExceeded) {
		src = TimeoutCaller
	}
	return &OpError{
		Op:      op,
		Source:  src,
		Elapsed: elapsed,
		Err:     err,
	}
}

// Probe coalesces concurrent checks across reviews. A canceled leader or caller
// deadline must not poison a later review's cache. In non-strict mode, probe
// call_timeout failures are negatively cached for 60s to avoid repeated startup
// timeouts while LayerFS is unresponsive.
func (c *Client) Probe(ctx context.Context) error {
	return c.probe(ctx, false)
}

// ProbeStrict probes LayerFS under a separate strict cache key that never
// caches timeout failures, so strict mode never skips probing on a cached
// non-strict timeout.
func (c *Client) ProbeStrict(ctx context.Context) error {
	return c.probe(ctx, true)
}

func (c *Client) probe(ctx context.Context, strict bool) error {
	key := c.probeKey(strict)
	for {
		if err := ctx.Err(); err != nil {
			return wrapCallerContextErr("probe", 0, err)
		}
		probes.Lock()
		now := probeNow()
		for k, p := range probes.entries {
			if p.cached && !p.expires.IsZero() && !now.Before(p.expires) {
				delete(probes.entries, k)
			}
		}
		if p := probes.entries[key]; p != nil {
			probes.Unlock()
			select {
			case <-ctx.Done():
				return wrapCallerContextErr("probe", 0, ctx.Err())
			case <-p.done:
				if !p.cached {
					continue
				}
				return p.err
			}
		}
		p := &probeResult{done: make(chan struct{})}
		probes.entries[key] = p
		probes.Unlock()

		err := probeCheck(c, ctx)
		cache, ttl := shouldCacheProbeResult(err, strict)

		probes.Lock()
		p.err = err
		p.cached = cache
		if cache {
			p.expires = probeNow().Add(ttl)
		} else if probes.entries[key] == p {
			delete(probes.entries, key)
		}
		close(p.done)
		probes.Unlock()
		return err
	}
}

func (c *Client) check(ctx context.Context) error {
	var v struct{ Version string }
	if err := c.callOp(ctx, "probe", nil, &v, "--version"); err != nil {
		return err
	}
	if !strings.HasPrefix(v.Version, "2.") {
		return &Error{Code: "Unsupported", Message: fmt.Sprintf("need 2.x, got %q", v.Version)}
	}
	if !c.managed {
		var home struct{ State, Reason string }
		if err := c.callOp(ctx, "probe", nil, &home, "home", "get"); err != nil {
			return err
		}
		if !strings.EqualFold(home.State, "ready") {
			return &Error{Code: "Unavailable", Message: "home " + home.State + " " + home.Reason}
		}
		return nil
	}
	if err := c.callOp(ctx, "probe", nil, nil, "home", "init"); err != nil {
		return err
	}
	err := c.callOp(ctx, "probe", nil, nil, "store", "create", "margo")
	if IsCode(err, "Exists") {
		return c.callOp(ctx, "probe", nil, nil, "store", "get", "margo")
	}
	return err
}

// All caller data crosses sh as positional arguments, including file names.
const wslScript = `set -eu
umask 077
case "$(uname -r)" in *[Ww][Ss][Ll]2*|*microsoft-standard*) ;; *) exit 125;; esac
export LAYERFS_CALLER=margo
export LAYERFS_ROOT="${1:-$HOME/.cache/margo/layerfs}"
shift
root=$(realpath -m -- "$LAYERFS_ROOT")
case "$root" in /mnt|/mnt/*) exit 125;; esac
while [ ! -e "$root" ]; do root=$(dirname -- "$root"); done
fs=$(stat -f -c %T -- "$root")
case "$fs" in 9p|drvfs|fuseblk) exit 125;; esac
if [ "$1" = project ] && [ "$2" = init ]; then
  empty=$(mktemp -d /tmp/margo-layerfs.XXXXXXXX)
  trap 'rmdir -- "$empty"' EXIT
  layerfs project init "$3" "$empty" --json
else
  exec layerfs "$@"
fi`

// remoteInitScript creates a temporary empty directory on the remote host/container
// so LayerFS never imports the live review checkout, and removes it on exit.
// All caller data crosses sh as positional arguments with zero shell interpolation.
const remoteInitScript = `set -eu
empty=$(mktemp -d /tmp/margo-layerfs.XXXXXXXX)
trap 'rmdir -- "$empty"' EXIT
"$@" "$empty" --json`

// execCommandContext is overridden in unit tests to inspect exact argv/env.
var execCommandContext = exec.CommandContext

func commandBaseName(command string) string {
	return strings.ToLower(path.Base(strings.ReplaceAll(command, `\`, "/")))
}

func isContainerExec(command string, args []string) bool {
	if len(args) == 0 || args[0] != "exec" {
		return false
	}
	switch commandBaseName(command) {
	case "docker", "docker.exe", "podman", "podman.exe":
		return true
	default:
		return false
	}
}

func isSSH(command string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch commandBaseName(command) {
	case "ssh", "ssh.exe":
		return true
	default:
		return false
	}
}

func recordEnvName(envVars map[string]bool, spec string) {
	name, _, _ := strings.Cut(spec, "=")
	if name != "" {
		envVars[name] = true
	}
}

// parseContainerExec splits "exec [OPTIONS] CONTAINER COMMAND [ARG...]" into
// the index of CONTAINER, any env variable names explicitly passed via
// -e/--env/--env-merge before CONTAINER, whether interactive stdin (-i /
// --interactive) was requested, and whether both CONTAINER and COMMAND were
// located.
func parseContainerExec(args []string) (containerIdx int, envVars map[string]bool, interactive bool, ok bool) {
	envVars = make(map[string]bool)
	if len(args) == 0 || args[0] != "exec" {
		return -1, envVars, false, false
	}
	i := 1
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasEq := strings.Cut(a, "=")
			if hasEq {
				switch name {
				case "--env", "--env-merge":
					recordEnvName(envVars, val)
				case "--interactive":
					if !strings.EqualFold(val, "false") && val != "0" {
						interactive = true
					}
				}
				i++
				continue
			}
			switch name {
			case "--env", "--env-merge":
				if i+1 >= len(args) {
					return -1, envVars, interactive, false
				}
				recordEnvName(envVars, args[i+1])
				i += 2
			case "--interactive":
				interactive = true
				i++
			case "--cap-add", "--cap-drop", "--cidfile", "--detach-keys", "--env-file", "--preserve-fd", "--preserve-fds", "--user", "--workdir":
				if i+1 >= len(args) {
					return -1, envVars, interactive, false
				}
				i += 2
			default:
				i++
			}
			continue
		}
		shorts := a[1:]
		consumedNext := false
		for j := 0; j < len(shorts); j++ {
			ch := shorts[j]
			switch ch {
			case 'e', 'u', 'w':
				rest := shorts[j+1:]
				var val string
				if len(rest) > 0 {
					val = strings.TrimPrefix(rest, "=")
				} else {
					if i+1 >= len(args) {
						return -1, envVars, interactive, false
					}
					val = args[i+1]
					consumedNext = true
				}
				if ch == 'e' {
					recordEnvName(envVars, val)
				}
				j = len(shorts)
			case 'i':
				interactive = true
			default:
			}
		}
		if consumedNext {
			i += 2
		} else {
			i++
		}
	}
	if i >= len(args) || i+1 >= len(args) {
		return -1, envVars, interactive, false
	}
	return i, envVars, interactive, true
}

func injectContainerEnv(args []string, envVars map[string]bool, root string, injectInteractive bool) []string {
	out := make([]string, 0, len(args)+5)
	out = append(out, args[0])
	if injectInteractive {
		out = append(out, "-i")
	}
	if !envVars["LAYERFS_CALLER"] {
		out = append(out, "-e", "LAYERFS_CALLER=margo")
	}
	if root != "" && !envVars["LAYERFS_ROOT"] {
		out = append(out, "-e", "LAYERFS_ROOT="+root)
	}
	out = append(out, args[1:]...)
	return out
}

// parseSSHExec splits "ssh [OPTIONS] destination command [args...]" into the
// index of destination and whether a remote command follows destination.
func parseSSHExec(args []string) (destIdx int, ok bool) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			break
		}
		shorts := a[1:]
		consumedNext := false
		for j := 0; j < len(shorts); j++ {
			switch shorts[j] {
			case 'B', 'b', 'c', 'D', 'E', 'e', 'F', 'I', 'i', 'J', 'L', 'l', 'm', 'O', 'o', 'P', 'p', 'Q', 'R', 'S', 'W', 'w':
				if j+1 == len(shorts) {
					if i+1 >= len(args) {
						return -1, false
					}
					consumedNext = true
				}
				j = len(shorts)
			default:
			}
		}
		if consumedNext {
			i += 2
		} else {
			i++
		}
	}
	if i >= len(args) || i+1 >= len(args) {
		return -1, false
	}
	return i, true
}

func isEnvAssignment(s string) (string, bool) {
	name, _, ok := strings.Cut(s, "=")
	if !ok || name == "" {
		return "", false
	}
	for i := 0; i < len(name); i++ {
		ch := name[i]
		if !(ch == '_' || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (i > 0 && ch >= '0' && ch <= '9')) {
			return "", false
		}
	}
	return name, true
}

func hasLeadingEnv(cmd []string, key string) bool {
	i := 0
	if len(cmd) > 0 && (cmd[0] == "env" || cmd[0] == "/usr/bin/env") {
		i = 1
	}
	for ; i < len(cmd); i++ {
		name, ok := isEnvAssignment(cmd[i])
		if !ok {
			break
		}
		if name == key {
			return true
		}
	}
	return false
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildSSHRemoteTokens(remoteCmd []string, root string, extraArgs ...string) []string {
	tokens := make([]string, 0, 3+len(remoteCmd)+len(extraArgs))
	tokens = append(tokens, "env")
	if !hasLeadingEnv(remoteCmd, "LAYERFS_CALLER") {
		tokens = append(tokens, "LAYERFS_CALLER=margo")
	}
	if root != "" && !hasLeadingEnv(remoteCmd, "LAYERFS_ROOT") {
		tokens = append(tokens, "LAYERFS_ROOT="+root)
	}
	tokens = append(tokens, remoteCmd...)
	tokens = append(tokens, extraArgs...)
	return tokens
}

// InitProject never passes the review checkout to LayerFS's recursive importer.
func (c *Client) InitProject(ctx context.Context, project string) error {
	if c.wsl {
		return c.callOp(ctx, "project_init", nil, nil, "project", "init", project)
	}
	if isContainerExec(c.command, c.args) {
		containerIdx, envVars, _, ok := parseContainerExec(c.args)
		if !ok {
			return &Error{Code: "Failed", Message: "cannot locate container and command in container exec args"}
		}
		execPrefix := injectContainerEnv(c.args[:containerIdx+1], envVars, c.root, false)
		innerCmd := c.args[containerIdx+1:]
		cmdArgs := make([]string, 0, len(execPrefix)+4+len(innerCmd)+3)
		cmdArgs = append(cmdArgs, execPrefix...)
		cmdArgs = append(cmdArgs, "/bin/sh", "-c", remoteInitScript, "margo")
		cmdArgs = append(cmdArgs, innerCmd...)
		cmdArgs = append(cmdArgs, "project", "init", project)
		return c.run(ctx, "project_init", nil, nil, cmdArgs)
	}
	if isSSH(c.command, c.args) {
		destIdx, ok := parseSSHExec(c.args)
		if !ok {
			return &Error{Code: "Failed", Message: "cannot locate destination and command in ssh args"}
		}
		sshPrefix := c.args[:destIdx+1]
		remoteCmd := c.args[destIdx+1:]
		posArgs := buildSSHRemoteTokens(remoteCmd, c.root, "project", "init", project)
		parts := make([]string, 0, 4+len(posArgs))
		parts = append(parts, "/bin/sh", "-c", shQuote(remoteInitScript), "margo")
		for _, a := range posArgs {
			parts = append(parts, shQuote(a))
		}
		cmdArgs := make([]string, 0, len(sshPrefix)+1)
		cmdArgs = append(cmdArgs, sshPrefix...)
		cmdArgs = append(cmdArgs, strings.Join(parts, " "))
		return c.run(ctx, "project_init", nil, nil, cmdArgs)
	}
	if c.IsRemote() {
		return &Error{Code: "Unsupported", Message: "remote LayerFS project init requires WSL2, docker/podman exec, or ssh"}
	}
	empty, err := os.MkdirTemp("", "margo-layerfs-*")
	if err != nil {
		return err
	}
	defer os.Remove(empty)
	return c.callOp(ctx, "project_init", nil, nil, "project", "init", project, empty)
}

type limitedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		b.overflow = true
		return 0, errors.New("layerfs output too large")
	}
	return b.buf.Write(p)
}

func callOpFromArgs(args []string) string {
	if len(args) == 0 {
		return "call"
	}
	switch args[0] {
	case "--version":
		return "probe"
	case "home":
		return "probe"
	case "store":
		if len(args) >= 2 && args[1] == "compact" {
			return "compact"
		}
		return "probe"
	case "project":
		if len(args) >= 2 && args[1] == "init" {
			return "project_init"
		}
		return "project"
	case "branch":
		if len(args) >= 2 {
			switch args[1] {
			case "get", "fork", "remove":
				return "branch_" + args[1]
			}
		}
		return "branch"
	case "file":
		if len(args) >= 2 {
			switch args[1] {
			case "read":
				return "tool_read"
			case "grep", "glob":
				return "tool_search"
			case "history":
				return "tool_history"
			case "blame":
				return "tool_blame"
			case "apply", "write":
				return "git_import"
			}
		}
		return "file"
	case "commit":
		if len(args) >= 2 && args[1] == "diff" {
			return "commit_diff"
		}
		return "commit"
	default:
		return "call"
	}
}

func (c *Client) Call(ctx context.Context, stdin []byte, out any, args ...string) error {
	return c.callOp(ctx, callOpFromArgs(args), stdin, out, args...)
}

func (c *Client) callOp(ctx context.Context, op string, stdin []byte, out any, args ...string) error {
	if isSSH(c.command, c.args) {
		destIdx, ok := parseSSHExec(c.args)
		if !ok {
			return &Error{Code: "Failed", Message: "cannot locate destination and command in ssh args"}
		}
		sshPrefix := c.args[:destIdx+1]
		remoteCmd := c.args[destIdx+1:]
		extra := make([]string, 0, len(args)+1)
		extra = append(extra, args...)
		extra = append(extra, "--json")
		tokens := buildSSHRemoteTokens(remoteCmd, c.root, extra...)
		quoted := make([]string, len(tokens))
		for i, tok := range tokens {
			quoted[i] = shQuote(tok)
		}
		cmdArgs := make([]string, 0, len(sshPrefix)+1)
		cmdArgs = append(cmdArgs, sshPrefix...)
		cmdArgs = append(cmdArgs, strings.Join(quoted, " "))
		return c.run(ctx, op, stdin, out, cmdArgs)
	}
	var cmdArgs []string
	if c.wsl {
		if c.distro != "" {
			cmdArgs = append(cmdArgs, "-d", c.distro)
		}
		cmdArgs = append(cmdArgs, "--exec", "/bin/sh", "-c", wslScript, "margo", c.root)
	} else if isContainerExec(c.command, c.args) {
		_, envVars, interactive, _ := parseContainerExec(c.args)
		cmdArgs = append(cmdArgs, injectContainerEnv(c.args, envVars, c.root, len(stdin) > 0 && !interactive)...)
	} else if len(c.args) > 0 {
		cmdArgs = append(cmdArgs, c.args...)
	}
	cmdArgs = append(cmdArgs, args...)
	cmdArgs = append(cmdArgs, "--json")
	return c.run(ctx, op, stdin, out, cmdArgs)
}

func (c *Client) run(ctx context.Context, op string, stdin []byte, out any, cmdArgs []string) error {
	if op == "" {
		op = "call"
	}
	start := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := execCommandContext(callCtx, c.command, cmdArgs...)
	proc.HideWindow(cmd)
	cmd.WaitDelay = time.Second
	if !c.wsl {
		env := append(os.Environ(), "LAYERFS_CALLER=margo")
		if c.root != "" {
			env = append(env, "LAYERFS_ROOT="+c.root)
		}
		cmd.Env = env
	}
	stdout, stderr := limitedOutput{limit: 32 << 20}, limitedOutput{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Stdin = bytes.NewReader(stdin)
	err := perf.Run(callCtx, cmd)
	if callCtx.Err() != nil {
		elapsed := time.Since(start)
		if parentErr := ctx.Err(); parentErr != nil {
			return wrapCallerContextErr(op, elapsed, parentErr)
		}
		return &OpError{
			Op:      op,
			Source:  TimeoutCall,
			Limit:   c.timeout,
			Elapsed: elapsed,
			Err:     callCtx.Err(),
		}
	}
	if stdout.overflow || stderr.overflow {
		return &Error{Code: "Failed", Message: "CLI output exceeds limit"}
	}
	if err != nil {
		var refusal Error
		if json.Unmarshal(stderr.buf.Bytes(), &refusal) == nil && refusal.Code != "" {
			return &refusal
		}
		code := "Failed"
		if cmd.ProcessState == nil || ((c.wsl || len(c.args) > 0) && cmd.ProcessState.ExitCode() == 127) {
			code = "Unavailable"
		}
		return &Error{Code: code, Message: err.Error()}
	}
	if !bytes.HasPrefix(bytes.TrimSpace(stdout.buf.Bytes()), []byte("{")) {
		return &Error{Code: "Failed", Message: "expected CLI JSON object"}
	}
	if out == nil {
		if !json.Valid(stdout.buf.Bytes()) {
			return &Error{Code: "Failed", Message: "invalid CLI JSON"}
		}
		return nil
	}
	if err := json.Unmarshal(stdout.buf.Bytes(), out); err != nil {
		return &Error{Code: "Failed", Message: "invalid CLI JSON: " + err.Error()}
	}
	return nil
}
