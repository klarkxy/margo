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
	timeout time.Duration
}

func (c *Client) probeKey() probeKey {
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
		timeout: c.timeout,
	}
}

type probeResult struct {
	done    chan struct{}
	expires time.Time
	err     error
}

var probes = struct {
	sync.Mutex
	entries map[probeKey]*probeResult
}{entries: make(map[probeKey]*probeResult)}

// Probe coalesces concurrent checks across reviews. A canceled leader must
// not poison a later review's cache.
func (c *Client) Probe(ctx context.Context) error {
	key := c.probeKey()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		probes.Lock()
		now := time.Now()
		for k, p := range probes.entries {
			if !p.expires.IsZero() && !now.Before(p.expires) {
				delete(probes.entries, k)
			}
		}
		if p := probes.entries[key]; p != nil {
			probes.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.done:
				if errors.Is(p.err, context.Canceled) || errors.Is(p.err, context.DeadlineExceeded) {
					continue
				}
				return p.err
			}
		}
		p := &probeResult{done: make(chan struct{})}
		probes.entries[key] = p
		probes.Unlock()
		p.err = c.check(ctx)
		probes.Lock()
		p.expires = time.Now().Add(time.Minute)
		if errors.Is(p.err, context.Canceled) || errors.Is(p.err, context.DeadlineExceeded) {
			delete(probes.entries, key)
		}
		close(p.done)
		probes.Unlock()
		return p.err
	}
}

func (c *Client) check(ctx context.Context) error {
	var v struct{ Version string }
	if err := c.Call(ctx, nil, &v, "--version"); err != nil {
		return err
	}
	if !strings.HasPrefix(v.Version, "2.") {
		return &Error{Code: "Unsupported", Message: fmt.Sprintf("need 2.x, got %q", v.Version)}
	}
	if !c.managed {
		var home struct{ State, Reason string }
		if err := c.Call(ctx, nil, &home, "home", "get"); err != nil {
			return err
		}
		if !strings.EqualFold(home.State, "ready") {
			return &Error{Code: "Unavailable", Message: "home " + home.State + " " + home.Reason}
		}
		return nil
	}
	if err := c.Call(ctx, nil, nil, "home", "init"); err != nil {
		return err
	}
	err := c.Call(ctx, nil, nil, "store", "create", "margo")
	if IsCode(err, "Exists") {
		return c.Call(ctx, nil, nil, "store", "get", "margo")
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
		return c.Call(ctx, nil, nil, "project", "init", project)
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
		return c.run(ctx, nil, nil, cmdArgs)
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
		return c.run(ctx, nil, nil, cmdArgs)
	}
	if c.IsRemote() {
		return &Error{Code: "Unsupported", Message: "remote LayerFS project init requires WSL2, docker/podman exec, or ssh"}
	}
	empty, err := os.MkdirTemp("", "margo-layerfs-*")
	if err != nil {
		return err
	}
	defer os.Remove(empty)
	return c.Call(ctx, nil, nil, "project", "init", project, empty)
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

func (c *Client) Call(ctx context.Context, stdin []byte, out any, args ...string) error {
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
		return c.run(ctx, stdin, out, cmdArgs)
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
	return c.run(ctx, stdin, out, cmdArgs)
}

func (c *Client) run(ctx context.Context, stdin []byte, out any, cmdArgs []string) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	cmd := execCommandContext(ctx, c.command, cmdArgs...)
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
	err := perf.Run(ctx, cmd)
	if ctx.Err() != nil {
		return fmt.Errorf("layerfs: %w", ctx.Err())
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
