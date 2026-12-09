package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type Error struct {
	Status  int
	Message string

	configPath string
	config     *ConfigSnapshot
}

func (e *Error) Error() string { return e.Message }

// ConfigPath is the config file path the server reported, when present.
func (e *Error) ConfigPath() string { return e.configPath }

// ConfigSnapshot is the invalid config snapshot the server reported, when present.
func (e *Error) Config() *ConfigSnapshot { return e.config }

type Status struct {
	Version       string        `json:"version"`
	APIVersion    int           `json:"api_version,omitempty"`
	FormatVersion int           `json:"format_version,omitempty"`
	Paused        bool          `json:"paused"`
	Language      string        `json:"language"`
	Readiness     string        `json:"readiness"`
	Health        *DaemonHealth `json:"health,omitempty"`
	Watch         struct {
		Hour      int `json:"hour"`
		HourLimit int `json:"hour_limit"`
		Day       int `json:"day"`
		DayLimit  int `json:"day_limit"`
	} `json:"watch"`
	RepoAccess       []gh.RepoAccess `json:"repo_access"`
	WatchedRepos     []string        `json:"watched_repos"`
	Concurrency      int             `json:"concurrency"`
	Running          int             `json:"running"`
	Ready            int             `json:"ready"`
	BreakerOpenUntil *time.Time      `json:"breaker_open_until,omitempty"`
	Attempts         map[string]int  `json:"attempts"`
	Publish          map[string]int  `json:"publish"`
}

const (
	DaemonStarting       = "starting"
	DaemonReady          = "ready"
	DaemonRecoveryFailed = "recovery_failed"
)

type DaemonHealth struct {
	Readiness            string       `json:"readiness"`
	DiscoveryPaused      bool         `json:"discovery_paused"`
	LastSuccessfulPollAt *time.Time   `json:"last_successful_poll_at"`
	PollSummary          *PollSummary `json:"poll_summary"`
}

type PollSummary struct {
	FailureKind      string     `json:"failure_kind,omitempty"`
	FailedOwners     int        `json:"failed_owners"`
	FailedRepos      int        `json:"failed_repos"`
	SkippedRepos     int        `json:"skipped_repos"`
	RateLimited      bool       `json:"rate_limited"`
	RateLimitResetAt *time.Time `json:"rate_limit_reset_at,omitempty"`
}

const maxClientETags = 256

type clientCachedEntry struct {
	etag string
	data []byte
}

type Client struct {
	base  string
	token string
	http  *http.Client

	cacheMu sync.Mutex
	etags   map[string]clientCachedEntry
}

// NewClient returns a client for an in-process or test service listener.
func NewClient(base, token string) *Client {
	return &Client{base: strings.TrimSuffix(base, "/"), token: token, http: http.DefaultClient, etags: map[string]clientCachedEntry{}}
}

func Discover() (*Client, error) {
	return DiscoverContext(context.Background())
}

func DiscoverContext(ctx context.Context) (*Client, error) {
	state, err := store.StateDir()
	if err != nil {
		return nil, err
	}
	return discoverIn(ctx, state)
}

func DiscoverIn(stateDir string) (*Client, error) {
	return discoverIn(context.Background(), stateDir)
}

func discoverIn(ctx context.Context, stateDir string) (*Client, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, "serve.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isSharingViolation(err) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	var info serveInfo
	if err := json.Unmarshal(data, &info); err != nil || info.Addr == "" || info.Token == "" {
		// A partially written discovery file is the service still starting
		// up, not a hard error.
		return nil, ErrNotRunning
	}
	client := &Client{base: "http://" + info.Addr, token: info.Token, http: &http.Client{}, etags: map[string]clientCachedEntry{}}
	if _, err := client.Status(ctx); err != nil {
		if isConnectionRefused(err) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	return client, nil
}

func (c *Client) doRaw(ctx context.Context, method, path string, body any, prevETag string) ([]byte, string, bool, error) {
	if method == http.MethodGet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, readTimeout)
		defer cancel()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, "", false, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if method == "GET" && prevETag != "" {
		req.Header.Set("If-None-Match", prevETag)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && prevETag != "" {
		return nil, prevETag, true, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, "", false, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
			Path  string `json:"path"`
		}
		_ = json.Unmarshal(data, &failure)
		if failure.Error == "" {
			failure.Error = http.StatusText(resp.StatusCode)
		}
		apiErr := &Error{Status: resp.StatusCode, Message: failure.Error, configPath: failure.Path}
		if method == http.MethodGet && path == "/api/config" && resp.StatusCode == http.StatusBadRequest {
			var snap ConfigSnapshot
			if json.Unmarshal(data, &snap) == nil && snap.Revision != "" {
				apiErr.config = &snap
			}
		}
		return data, "", false, apiErr
	}
	return data, resp.Header.Get("ETag"), false, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var prevETag string
	var prevData []byte
	if method == "GET" {
		c.cacheMu.Lock()
		if entry, ok := c.etags[path]; ok {
			prevETag = entry.etag
			prevData = entry.data
		}
		c.cacheMu.Unlock()
	}
	data, etag, notModified, err := c.doRaw(ctx, method, path, body, prevETag)
	if err != nil {
		return err
	}
	if notModified {
		data = prevData
	} else if method == "GET" && etag != "" {
		c.cacheMu.Lock()
		if c.etags == nil {
			c.etags = map[string]clientCachedEntry{}
		} else if _, exists := c.etags[path]; !exists && len(c.etags) >= maxClientETags {
			clear(c.etags)
		}
		c.etags[path] = clientCachedEntry{etag: etag, data: data}
		c.cacheMu.Unlock()
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var out Status
	return out, c.do(ctx, "GET", "/api/status", nil, &out)
}

// PRs fetches the current PR views (ETag-cached).
func (c *Client) PRs(ctx context.Context) ([]engine.PRView, error) {
	var out struct {
		Pulls []engine.PRView `json:"pulls"`
	}
	if err := c.do(ctx, "GET", "/api/pulls", nil, &out); err != nil {
		return nil, err
	}
	return out.Pulls, nil
}

// PR fetches one PR view by key.
func (c *Client) PR(ctx context.Context, key state.PRKey) (engine.PRView, error) {
	var out struct {
		Pull engine.PRView `json:"pull"`
	}
	path := fmt.Sprintf("/api/pulls/%s/%s/%d", url.PathEscape(key.Owner), url.PathEscape(key.Repo), key.Number)
	return out.Pull, c.do(ctx, "GET", path, nil, &out)
}

// RequestReview asks for a manual review of one PR; the attempt id is empty
// when the attempt did not start immediately.
func (c *Client) RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	var out struct {
		PR        string `json:"pr"`
		AttemptID string `json:"attempt_id"`
	}
	body := map[string]any{
		"pr": pr, "model": params.Model, "effort": params.Effort, "plan": params.Plan,
		"timeout": params.Timeout, "full": params.Full, "intensity": params.Intensity, "via": via,
	}
	if err := c.do(ctx, "POST", "/api/reviews", body, &out); err != nil {
		return state.PRKey{}, "", err
	}
	key, err := state.ParsePRKey(out.PR)
	if err != nil {
		return state.PRKey{}, "", err
	}
	return key, out.AttemptID, nil
}

// CancelReview drops the manual request of one PR and stops a running attempt.
func (c *Client) CancelReview(ctx context.Context, pr string) error {
	return c.do(ctx, "POST", "/api/reviews/cancel", map[string]string{"pr": pr}, nil)
}

// Attempts fetches one page of attempts newest first (ETag-cached); limit 0
// uses the server default page size, before is the attempt ID cursor.
func (c *Client) Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if before != "" {
		q.Set("before", before)
	}
	path := "/api/attempts"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Attempts []engine.AttemptView `json:"attempts"`
	}
	if err := c.do(ctx, "GET", path, nil, &out); err != nil {
		return nil, err
	}
	return out.Attempts, nil
}

// Attempt fetches one attempt by ID.
func (c *Client) Attempt(ctx context.Context, id string) (engine.AttemptView, error) {
	var out struct {
		Attempt engine.AttemptView `json:"attempt"`
	}
	return out.Attempt, c.do(ctx, "GET", "/api/attempts/"+url.PathEscape(id), nil, &out)
}

func (c *Client) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	return c.DraftsPaged(ctx, 0, "")
}

func (c *Client) DraftsPaged(ctx context.Context, limit int, before string) ([]store.DraftSummary, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if before != "" {
		q.Set("before", before)
	}
	path := "/api/drafts"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Drafts []store.DraftSummary `json:"drafts"`
	}
	if err := c.do(ctx, "GET", path, nil, &out); err != nil {
		return nil, err
	}
	return out.Drafts, nil
}

func (c *Client) Draft(ctx context.Context, id string) (store.Draft, string, error) {
	return c.draftPreview(ctx, id, nil)
}

func (c *Client) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	return c.draftPreview(ctx, id, drop)
}

func (c *Client) draftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	path := "/api/drafts/" + url.PathEscape(id)
	if drop != nil {
		q := url.Values{}
		q.Set("drop", strings.Join(drop, ","))
		path += "?" + q.Encode()
	}
	var out struct {
		Draft   draftResponse `json:"draft"`
		Preview string        `json:"preview"`
	}
	if err := c.do(ctx, "GET", path, nil, &out); err != nil {
		return store.Draft{}, "", err
	}
	return out.Draft.toDraft(), out.Preview, nil
}

type DraftReview struct {
	Owner    string             `json:"owner"`
	Repo     string             `json:"repo"`
	Number   int                `json:"number"`
	HeadSHA  string             `json:"head_sha"`
	Body     string             `json:"body"`
	Comments []gh.ReviewComment `json:"comments"`
}

func (c *Client) DraftReview(ctx context.Context, id string, drop []string) (DraftReview, error) {
	path := "/api/drafts/" + url.PathEscape(id) + "/review"
	if drop != nil {
		q := url.Values{}
		q.Set("drop", strings.Join(drop, ","))
		path += "?" + q.Encode()
	}
	var out DraftReview
	err := c.do(ctx, "GET", path, nil, &out)
	return out, err
}

func (c *Client) PostDraft(ctx context.Context, id string, drop []string) (runner.PostResult, error) {
	return c.publishDraft(ctx, "/api/drafts/"+url.PathEscape(id)+"/post", map[string]any{"drop": drop, "confirm": true})
}

func (c *Client) ReconcileDraft(ctx context.Context, id, intentID string) (runner.PostResult, error) {
	return c.publishDraft(ctx, "/api/drafts/"+url.PathEscape(id)+"/reconcile", map[string]any{"intent_id": intentID})
}

func (c *Client) publishDraft(ctx context.Context, path string, body any) (runner.PostResult, error) {
	var out runner.PostResult
	data, _, _, err := c.doRaw(ctx, http.MethodPost, path, body, "")
	if data != nil {
		if decodeErr := json.Unmarshal(data, &out); decodeErr != nil && err == nil {
			err = decodeErr
		}
	}
	return out, err
}

func (c *Client) DiscardDraft(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/api/drafts/"+url.PathEscape(id)+"/discard", map[string]bool{}, nil)
}

// Perf returns the local resource snapshot of the service process.
func (c *Client) Perf(ctx context.Context) (perf.Snapshot, error) {
	var out perf.Snapshot
	err := c.do(ctx, "GET", "/api/perf", nil, &out)
	return out, err
}

func (c *Client) Pause(ctx context.Context) error {
	return c.do(ctx, "POST", "/api/watch/pause", map[string]bool{}, nil)
}

func (c *Client) Resume(ctx context.Context) error {
	return c.do(ctx, "POST", "/api/watch/resume", map[string]bool{}, nil)
}

type ConfigSnapshot struct {
	Config           store.Config `json:"config"`
	Path             string       `json:"path"`
	Revision         string       `json:"revision"`
	ActiveGitHubUser string       `json:"active_github_user"`
	RestartRequired  bool         `json:"restart_required"`
}

type configUpdate struct {
	Config   *store.Config `json:"config"`
	Revision string        `json:"revision"`
}

func (c *Client) Config(ctx context.Context) (ConfigSnapshot, error) {
	var out ConfigSnapshot
	err := c.do(ctx, "GET", "/api/config", nil, &out)
	if isConnectionRefused(err) {
		return out, ErrNotRunning
	}
	return out, err
}

type EffectiveConfig struct {
	Settings    []store.EffectiveSetting `json:"settings"`
	UnknownKeys []store.UnknownKey       `json:"unknown_keys"`
}

func (c *Client) ConfigEffective(ctx context.Context) (EffectiveConfig, error) {
	var out EffectiveConfig
	return out, c.do(ctx, "GET", "/api/config/effective", nil, &out)
}

func (c *Client) GitHubIdentity(ctx context.Context) (string, error) {
	var out struct {
		Login string `json:"login"`
	}
	return out.Login, c.do(ctx, "GET", "/api/github/identity", nil, &out)
}

func (c *Client) SaveConfig(ctx context.Context, cfg store.Config, revision string) (ConfigSnapshot, error) {
	var out ConfigSnapshot
	err := c.do(ctx, "PUT", configSavePath, configUpdate{Config: &cfg, Revision: revision}, &out)
	return out, err
}

func (c *Client) Metrics(ctx context.Context) (Metrics, error) {
	var out Metrics
	return out, c.do(ctx, "GET", "/api/metrics", nil, &out)
}
