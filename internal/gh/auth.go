package gh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/secret"
)

type DefaultGHAccount struct {
	Login  string `json:"login"`
	Active bool   `json:"active"`
	State  string `json:"state,omitempty"`
}

type WebLoginState string

const (
	WebLoginIdle      WebLoginState = "idle"
	WebLoginStarting  WebLoginState = "starting"
	WebLoginAwaiting  WebLoginState = "awaiting_browser"
	WebLoginSucceeded WebLoginState = "succeeded"
	WebLoginFailed    WebLoginState = "failed"
	WebLoginCanceled  WebLoginState = "canceled"
)

type WebLoginSnapshot struct {
	SessionID       string        `json:"session_id,omitempty"`
	State           WebLoginState `json:"state"`
	UserCode        string        `json:"user_code,omitempty"`
	VerificationURI string        `json:"verification_uri,omitempty"`
	Login           string        `json:"login,omitempty"`
	Error           string        `json:"error,omitempty"`
}

func (s WebLoginSnapshot) InProgress() bool {
	return s.State == WebLoginStarting || s.State == WebLoginAwaiting
}

var ghDefaultAuthToken = func(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", "auth", "token")
	proc.HideWindow(cmd)
	out, err := perf.Output(ctx, cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

var ghLookPath = func() bool {
	_, err := exec.LookPath("gh")
	return err == nil
}

func GHAvailable() bool {
	return ghLookPath()
}

func ResolveDefaultToken(ctx context.Context) (token, source string, err error) {
	if token = strings.TrimSpace(os.Getenv("GH_TOKEN")); token != "" {
		return token, "env:GH_TOKEN", nil
	}
	if token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		return token, "env:GITHUB_TOKEN", nil
	}
	if out, gerr := ghDefaultAuthToken(ctx); gerr == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out), "gh", nil
	}
	return "", "none", fmt.Errorf("no GitHub token found; set GH_TOKEN or GITHUB_TOKEN, or authenticate gh")
}

func ResolveTokenForUser(ctx context.Context, user string) (token, source string, err error) {
	user = strings.TrimSpace(user)
	if user == "" {
		return ResolveDefaultToken(ctx)
	}
	if stored, kerr := secret.GetGitHub(user); kerr == nil && strings.TrimSpace(stored) != "" {
		return strings.TrimSpace(stored), "keyring", nil
	}
	if out, gerr := ghAuthToken(ctx, user); gerr == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out), "gh", nil
	}
	return "", "none", fmt.Errorf("no GitHub token for gh user %q; sign in from Margo or run gh auth login for that account", user)
}

func InspectStoredAccount(login string) (stored bool, keyStoreErr string) {
	login = strings.TrimSpace(login)
	if login == "" {
		return false, ""
	}
	tok, err := secret.GetGitHub(login)
	if err == nil {
		return strings.TrimSpace(tok) != "", ""
	}
	if errors.Is(err, secret.ErrNotFound) {
		return false, ""
	}
	return false, err.Error()
}

func VerifyTokenIdentity(ctx context.Context, baseURL string, httpClient *http.Client, token string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", errors.New("GitHub token must not be empty")
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://api.github.com"
	}
	c := &Client{BaseURL: baseURL, Token: token, HTTP: httpClient}
	login, err := c.CurrentUser(ctx)
	if err != nil {
		msg := strings.ReplaceAll(err.Error(), token, "[redacted]")
		return "", errors.New(msg)
	}
	login = strings.TrimSpace(login)
	if login == "" {
		return "", errors.New("GitHub did not return an account login")
	}
	return login, nil
}

// CleanDefaultGHEnv strips token and config-dir overrides while keeping HOME,
// APPDATA, XDG_CONFIG_HOME, PATH, and keyring variables intact so Margo reads
// the user's real default gh configuration without mutating it.
func CleanDefaultGHEnv(environ []string) []string {
	blocked := map[string]bool{
		"GH_TOKEN":                true,
		"GITHUB_TOKEN":            true,
		"GH_ENTERPRISE_TOKEN":     true,
		"GITHUB_ENTERPRISE_TOKEN": true,
		"GH_CONFIG_DIR":           true,
		"GH_DEBUG":                true,
		"GH_PROMPT_DISABLED":      true,
		"NO_COLOR":                true,
	}
	out := filterEnv(environ, blocked)
	return append(out, "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
}

// IsolatedWebLoginEnv confines gh auth login --insecure-storage to an ephemeral
// 0700 GH_CONFIG_DIR and ephemeral GIT_CONFIG_GLOBAL so it never touches the
// user's default ~/.config/gh, OS keyring gh:github.com, or ~/.gitconfig.
func IsolatedWebLoginEnv(environ []string, configDir string) []string {
	blocked := map[string]bool{
		"GH_TOKEN":                true,
		"GITHUB_TOKEN":            true,
		"GH_ENTERPRISE_TOKEN":     true,
		"GITHUB_ENTERPRISE_TOKEN": true,
		"GH_CONFIG_DIR":           true,
		"GH_DEBUG":                true,
		"GH_HOST":                 true,
		"GH_PROMPT_DISABLED":      true,
		"GIT_CONFIG_GLOBAL":       true,
		"NO_COLOR":                true,
	}
	out := filterEnv(environ, blocked)
	return append(out,
		"GH_CONFIG_DIR="+configDir,
		"GIT_CONFIG_GLOBAL="+filepath.Join(configDir, "gitconfig"),
		"NO_COLOR=1",
	)
}

func filterEnv(environ []string, blocked map[string]bool) []string {
	out := make([]string, 0, len(environ)+4)
	for _, entry := range environ {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if blocked[strings.ToUpper(key)] {
			continue
		}
		out = append(out, entry)
	}
	return out
}

type ghStatusJSON struct {
	Hosts map[string][]struct {
		State  string `json:"state"`
		Active bool   `json:"active"`
		Host   string `json:"host"`
		Login  string `json:"login"`
	} `json:"hosts"`
}

var runDefaultGHCommand = func(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = CleanDefaultGHEnv(os.Environ())
	proc.HideWindow(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if len(bytes.TrimSpace(out)) == 0 && stderr.Len() > 0 {
			return stderr.Bytes(), err
		}
		return out, err
	}
	return out, nil
}

func DefaultGHAccounts(ctx context.Context, baseURL string, httpClient *http.Client) ([]DefaultGHAccount, error) {
	out, err := runDefaultGHCommand(ctx, "auth", "status", "--hostname", "github.com", "--json", "hosts")
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var parsed ghStatusJSON
		if jerr := json.Unmarshal(trimmed, &parsed); jerr == nil {
			var accounts []DefaultGHAccount
			seen := map[string]bool{}
			for host, entries := range parsed.Hosts {
				if !strings.EqualFold(strings.TrimSpace(host), "github.com") {
					continue
				}
				for _, entry := range entries {
					login := strings.TrimSpace(entry.Login)
					key := strings.ToLower(login)
					if login == "" || seen[key] {
						continue
					}
					seen[key] = true
					accounts = append(accounts, DefaultGHAccount{
						Login:  login,
						Active: entry.Active,
						State:  strings.TrimSpace(entry.State),
					})
				}
			}
			// Keep the active default gh account first for one-click import.
			if len(accounts) > 1 {
				ordered := make([]DefaultGHAccount, 0, len(accounts))
				for _, acc := range accounts {
					if acc.Active {
						ordered = append(ordered, acc)
					}
				}
				for _, acc := range accounts {
					if !acc.Active {
						ordered = append(ordered, acc)
					}
				}
				accounts = ordered
			}
			return accounts, nil
		}
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) && errors.Is(execErr.Err, exec.ErrNotFound) {
		return nil, errors.New("gh CLI is not installed")
	}
	// Older gh versions without --json support: resolve the active token and verify its login.
	tokOut, terr := runDefaultGHCommand(ctx, "auth", "token", "--hostname", "github.com")
	if terr != nil {
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			return nil, errors.New(firstLine(msg))
		}
		return nil, errors.New(firstLine(terr.Error()))
	}
	token := strings.TrimSpace(string(tokOut))
	if token == "" {
		return []DefaultGHAccount{}, nil
	}
	login, verr := VerifyTokenIdentity(ctx, baseURL, httpClient, token)
	if verr != nil {
		return nil, verr
	}
	return []DefaultGHAccount{{Login: login, Active: true, State: "success"}}, nil
}

func DefaultGHToken(ctx context.Context, login string) (string, error) {
	login = strings.TrimSpace(login)
	args := []string{"auth", "token", "--hostname", "github.com"}
	if login != "" {
		args = append(args, "--user", login)
	}
	out, err := runDefaultGHCommand(ctx, args...)
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) && errors.Is(execErr.Err, exec.ErrNotFound) {
			return "", errors.New("gh CLI is not installed")
		}
		if login != "" {
			return "", fmt.Errorf("default gh has no token for %q", login)
		}
		return "", errors.New("default gh is not signed in")
	}
	token := strings.TrimSpace(string(out))
	if token == "" {
		if login != "" {
			return "", fmt.Errorf("default gh returned an empty token for %q", login)
		}
		return "", errors.New("default gh returned an empty token")
	}
	return token, nil
}

var (
	ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	deviceCodeRE = regexp.MustCompile(`(?i)one-time code(?:\s*\(|:\s*)([A-Z0-9]{4}-[A-Z0-9]{4}|[A-Z0-9-]{6,})`)
	deviceURLRE  = regexp.MustCompile(`https://[^\s"'<>]+/login/device[^\s"'<>]*`)
)

func ParseDeviceFlowLine(line string) (code, uri string) {
	clean := ansiEscapeRE.ReplaceAllString(line, "")
	if m := deviceCodeRE.FindStringSubmatch(clean); len(m) == 2 {
		code = strings.ToUpper(strings.TrimSpace(m[1]))
	}
	if u := deviceURLRE.FindString(clean); u != "" {
		uri = strings.TrimRight(u, ".,;)")
	}
	return code, uri
}

func firstLine(s string) string {
	s = strings.TrimSpace(ansiEscapeRE.ReplaceAllString(s, ""))
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

type WebLoginRunner func(ctx context.Context, onCode func(code, uri string)) (token string, err error)

var (
	webLoginGHBinary  = "gh"
	webLoginWaitDelay = 2 * time.Second
)

func wipeFileBestEffort(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	_ = os.Chmod(path, 0o600)
	if size := info.Size(); size > 0 && size <= 1<<20 {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			zeros := make([]byte, size)
			_, _ = f.WriteAt(zeros, 0)
			_ = f.Sync()
			_ = f.Close()
		}
	}
	_ = os.Remove(path)
}

func cleanupTempAuthDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		wipeFileBestEffort(path)
		return nil
	})
	delay := 20 * time.Millisecond
	for attempt := 0; attempt < 5; attempt++ {
		if err := os.RemoveAll(dir); err == nil || errors.Is(err, os.ErrNotExist) {
			return
		}
		time.Sleep(delay)
		delay *= 2
	}
}

func waitDelayTolerated(cmd *exec.Cmd, err error) bool {
	return errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0
}

func DefaultWebLoginRunner(ctx context.Context, onCode func(code, uri string)) (string, error) {
	tmpDir, err := os.MkdirTemp("", "margo-gh-login-*")
	if err != nil {
		return "", fmt.Errorf("create temporary gh config dir: %w", err)
	}
	defer cleanupTempAuthDir(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return "", fmt.Errorf("secure temporary gh config dir: %w", err)
	}

	env := IsolatedWebLoginEnv(os.Environ(), tmpDir)
	cmd := exec.CommandContext(ctx, webLoginGHBinary, "auth", "login",
		"--hostname", "github.com",
		"--git-protocol", "https",
		"--web",
		"--insecure-storage",
		"--scopes", "repo,read:org",
	)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.WaitDelay = webLoginWaitDelay
	proc.HideWindow(cmd)

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		var execErr *exec.Error
		if errors.As(err, &execErr) && errors.Is(execErr.Err, exec.ErrNotFound) {
			return "", errors.New("gh CLI is not installed; install GitHub CLI or sign in with a token")
		}
		return "", err
	}

	var outputLines []string
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var seenCode, seenURI string
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			line := scanner.Text()
			if trimmed := firstLine(line); trimmed != "" && len(outputLines) < 20 {
				outputLines = append(outputLines, trimmed)
			}
			code, uri := ParseDeviceFlowLine(line)
			changed := false
			if code != "" && code != seenCode {
				seenCode = code
				changed = true
			}
			if uri != "" && uri != seenURI {
				seenURI = uri
				changed = true
			}
			if seenCode != "" && seenURI == "" {
				seenURI = "https://github.com/login/device"
				changed = true
			}
			if changed && seenCode != "" && onCode != nil {
				onCode(seenCode, seenURI)
			}
		}
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-readDone
	_ = pr.Close()

	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if waitErr != nil && !waitDelayTolerated(cmd, waitErr) {
		for i := len(outputLines) - 1; i >= 0; i-- {
			line := outputLines[i]
			if !strings.Contains(strings.ToLower(line), "one-time code") && !strings.Contains(line, "/login/device") {
				return "", errors.New(line)
			}
		}
		return "", waitErr
	}

	tokCmd := exec.CommandContext(ctx, webLoginGHBinary, "auth", "token", "--hostname", "github.com")
	tokCmd.Env = env
	tokCmd.WaitDelay = webLoginWaitDelay
	proc.HideWindow(tokCmd)
	tokOut, err := tokCmd.Output()
	if err != nil && !waitDelayTolerated(tokCmd, err) {
		return "", fmt.Errorf("read completed gh login token: %w", err)
	}
	token := strings.TrimSpace(string(tokOut))
	if token == "" {
		return "", errors.New("gh login completed without producing an access token")
	}
	return token, nil
}

type WebLoginManager struct {
	Runner     WebLoginRunner
	Verify     func(ctx context.Context, token string) (string, error)
	OnComplete func(ctx context.Context, login, token string) error
	Timeout    time.Duration

	mu     sync.Mutex
	snap   WebLoginSnapshot
	cancel context.CancelFunc
	ready  chan struct{}
	done   chan struct{}
}

func newLoginSessionID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("gh-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (m *WebLoginManager) Snapshot() WebLoginSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.snap.State == "" {
		return WebLoginSnapshot{State: WebLoginIdle}
	}
	return m.snap
}

func (m *WebLoginManager) Cancel(sessionID string) WebLoginSnapshot {
	m.mu.Lock()
	if !m.snap.InProgress() || (sessionID != "" && m.snap.SessionID != sessionID) {
		snap := m.snap
		if snap.State == "" {
			snap.State = WebLoginIdle
		}
		m.mu.Unlock()
		return snap
	}
	cancel := m.cancel
	m.cancel = nil
	m.snap.State = WebLoginCanceled
	m.snap.Error = ""
	snap := m.snap
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return snap
}

func (m *WebLoginManager) Start(parent context.Context, waitReady time.Duration) WebLoginSnapshot {
	m.mu.Lock()
	if prev := m.cancel; prev != nil {
		prev()
		m.cancel = nil
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), timeout)
	sessionID := newLoginSessionID()
	ready := make(chan struct{})
	done := make(chan struct{})
	var readyOnce sync.Once
	signalReady := func() { readyOnce.Do(func() { close(ready) }) }

	m.cancel = cancel
	m.ready = ready
	m.done = done
	m.snap = WebLoginSnapshot{
		SessionID: sessionID,
		State:     WebLoginStarting,
	}
	runner := m.Runner
	if runner == nil {
		runner = DefaultWebLoginRunner
	}
	verify := m.Verify
	onComplete := m.OnComplete
	m.mu.Unlock()

	go func() {
		defer close(done)
		defer cancel()
		defer signalReady()

		token, err := runner(ctx, func(code, uri string) {
			m.mu.Lock()
			if m.snap.SessionID == sessionID && m.snap.InProgress() {
				m.snap.State = WebLoginAwaiting
				m.snap.UserCode = code
				if uri == "" {
					uri = "https://github.com/login/device"
				}
				m.snap.VerificationURI = uri
			}
			m.mu.Unlock()
			signalReady()
		})
		if err != nil {
			m.mu.Lock()
			if m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled {
				if errors.Is(err, context.Canceled) {
					m.snap.State = WebLoginCanceled
				} else {
					m.snap.State = WebLoginFailed
					m.snap.Error = err.Error()
				}
			}
			m.mu.Unlock()
			return
		}

		m.mu.Lock()
		active := m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled
		m.mu.Unlock()
		if !active || ctx.Err() != nil {
			return
		}

		login := ""
		if verify != nil {
			login, err = verify(ctx, token)
		} else {
			login, err = VerifyTokenIdentity(ctx, "", nil, token)
		}
		if err != nil {
			m.mu.Lock()
			if m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled {
				m.snap.State = WebLoginFailed
				m.snap.Error = err.Error()
			}
			m.mu.Unlock()
			return
		}

		m.mu.Lock()
		active = m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled
		m.mu.Unlock()
		if !active || ctx.Err() != nil {
			return
		}

		if onComplete != nil {
			if err := onComplete(ctx, login, token); err != nil {
				m.mu.Lock()
				if m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled {
					m.snap.State = WebLoginFailed
					m.snap.Error = strings.ReplaceAll(err.Error(), token, "[redacted]")
				}
				m.mu.Unlock()
				return
			}
		}

		m.mu.Lock()
		if m.snap.SessionID == sessionID && m.snap.State != WebLoginCanceled {
			m.snap.State = WebLoginSucceeded
			m.snap.Login = login
			m.snap.UserCode = ""
			m.snap.Error = ""
		}
		m.mu.Unlock()
	}()

	if waitReady > 0 {
		timer := time.NewTimer(waitReady)
		select {
		case <-ready:
			timer.Stop()
		case <-timer.C:
		}
	}
	return m.Snapshot()
}
