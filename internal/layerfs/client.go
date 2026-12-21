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
	command, distro, root string
	wsl, managed          bool
	timeout               time.Duration
}

func New(cfg Config, root string) (*Client, error) {
	c := &Client{command: cfg.Command, managed: root == "", timeout: 15 * time.Second}
	if cfg.CallTimeout != "" {
		d, err := time.ParseDuration(cfg.CallTimeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid layerfs call_timeout %q", cfg.CallTimeout)
		}
		c.timeout = d
	}
	if c.command == "" && runtime.GOOS == "windows" {
		c.command, c.distro, c.wsl = "wsl.exe", cfg.WSLDistro, true
		if !c.managed {
			root = path.Clean(root)
			if !path.IsAbs(root) || root == "/mnt" || strings.HasPrefix(root, "/mnt/") {
				return nil, errors.New("layerfs requires a native absolute WSL2 root outside /mnt")
			}
		}
	} else {
		if c.command == "" {
			c.command = "layerfs"
		}
		if c.managed {
			cache, err := os.UserCacheDir()
			if err != nil {
				return nil, err
			}
			root = filepath.Join(cache, "margo", "layerfs")
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		root = abs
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

// Root identifies the cache across clients. WSL resolves HOME inside the distro.
func (c *Client) Root() string {
	if c.wsl {
		root := c.root
		if root == "" {
			root = "$HOME/.cache/margo/layerfs"
		}
		return "wsl:" + c.distro + ":" + root
	}
	return c.root
}

type probeResult struct {
	done    chan struct{}
	expires time.Time
	err     error
}

var probes = struct {
	sync.Mutex
	entries map[Client]*probeResult
}{entries: make(map[Client]*probeResult)}

// Probe coalesces concurrent checks across reviews. A canceled leader must
// not poison a later review's cache.
func (c *Client) Probe(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		probes.Lock()
		now := time.Now()
		for key, p := range probes.entries {
			if !p.expires.IsZero() && !now.Before(p.expires) {
				delete(probes.entries, key)
			}
		}
		if p := probes.entries[*c]; p != nil {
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
		probes.entries[*c] = p
		probes.Unlock()
		p.err = c.check(ctx)
		probes.Lock()
		p.expires = time.Now().Add(time.Minute)
		if errors.Is(p.err, context.Canceled) || errors.Is(p.err, context.DeadlineExceeded) {
			delete(probes.entries, *c)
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

// InitProject never passes the review checkout to LayerFS's recursive importer.
func (c *Client) InitProject(ctx context.Context, project string) error {
	if c.wsl {
		return c.Call(ctx, nil, nil, "project", "init", project)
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
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if c.wsl {
		var prefix []string
		if c.distro != "" {
			prefix = []string{"-d", c.distro}
		}
		prefix = append(prefix, "--exec", "/bin/sh", "-c", wslScript, "margo", c.root)
		args = append(prefix, args...)
	}
	cmd := exec.CommandContext(ctx, c.command, append(args, "--json")...)
	proc.HideWindow(cmd)
	cmd.WaitDelay = time.Second
	if !c.wsl {
		cmd.Env = append(os.Environ(), "LAYERFS_ROOT="+c.root, "LAYERFS_CALLER=margo")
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
		if cmd.ProcessState == nil || (c.wsl && cmd.ProcessState.ExitCode() == 127) {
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
