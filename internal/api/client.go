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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type Error struct {
	Issues     []store.ConfigIssue
	Status     int
	Code       string
	RetryAfter int
	Message    string

	configPath string
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ConfigPath() string { return e.configPath }

type Status struct {
	TargetedActions  bool          `json:"targeted_actions,omitempty"`
	HandoffID        string        `json:"handoff_id,omitempty"`
	CanStop          bool          `json:"can_stop,omitempty"`
	Workbench        bool          `json:"workbench,omitempty"`
	RulePreviews     bool          `json:"rule_previews,omitempty"`
	Assistant        bool          `json:"assistant,omitempty"`
	AssistantDrafts  bool          `json:"assistant_drafts,omitempty"`
	AssistantRunning bool          `json:"assistant_running,omitempty"`
	AssistantPending bool          `json:"assistant_pending,omitempty"`
	Alerts           []Alert       `json:"alerts,omitempty"`
	InventoryVersion string        `json:"inventory_version,omitempty"`
	SnapshotVersion  uint64        `json:"snapshot_version,omitempty"`
	SnapshotAt       *time.Time    `json:"snapshot_at,omitempty"`
	EventBacklog     int           `json:"event_backlog,omitempty"`
	Version          string        `json:"version"`
	APIVersion       int           `json:"api_version,omitempty"`
	FormatVersion    int           `json:"format_version,omitempty"`
	Paused           bool          `json:"paused"`
	Language         string        `json:"language"`
	Readiness        string        `json:"readiness"`
	Health           *DaemonHealth `json:"health,omitempty"`
	Watch            struct {
		Hour                int              `json:"hour"`
		HourLimit           int              `json:"hour_limit"`
		Day                 int              `json:"day"`
		DayLimit            int              `json:"day_limit"`
		DayTokens           int64            `json:"day_tokens"`
		DayTokenLimit       int64            `json:"day_token_limit"`
		RepoDayTokens       map[string]int64 `json:"repo_day_tokens,omitempty"`
		OwnerDayTokens      map[string]int64 `json:"owner_day_tokens,omitempty"`
		OwnerDayTokenLimits map[string]int64 `json:"owner_day_token_limits,omitempty"`
	} `json:"watch"`
	RepoAccess       []gh.RepoAccess        `json:"repo_access"`
	WatchedRepos     []string               `json:"watched_repos"`
	Concurrency      int                    `json:"concurrency"`
	Running          int                    `json:"running"`
	Ready            int                    `json:"ready"`
	WaitingPRs       int                    `json:"waiting_prs,omitempty"`
	Models           []engine.ModelStatus   `json:"models,omitempty"`
	Workers          *review.PoolSnapshot   `json:"workers,omitempty"`
	BreakerOpenUntil *time.Time             `json:"breaker_open_until,omitempty"`
	BreakerDetails   []policy.BreakerDetail `json:"breaker_details,omitempty"`
	Attempts         map[string]int         `json:"attempts"`
	Publish          map[string]int         `json:"publish"`
}

const (
	DaemonStarting       = "starting"
	DaemonReady          = "ready"
	DaemonRestarting     = "restarting"
	DaemonStopping       = "stopping"
	DaemonRecoveryFailed = "recovery_failed"
)

type DaemonHealth struct {
	LastFullCoverageAt   *time.Time   `json:"last_full_coverage_at,omitempty"`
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
	pid   int
	base  string
	token string
	http  *http.Client

	cacheMu sync.Mutex
	etags   map[string]clientCachedEntry
}

func NewClient(base, token string) *Client {
	return &Client{base: strings.TrimSuffix(base, "/"), token: token, http: http.DefaultClient, etags: map[string]clientCachedEntry{}}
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
		return nil, ErrNotRunning
	}
	client := &Client{pid: info.PID, base: "http://" + info.Addr, token: info.Token, http: &http.Client{}, etags: map[string]clientCachedEntry{}}
	if _, err := client.Status(ctx); err != nil {
		if isConnectionRefused(err) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	return client, nil
}

func (c *Client) doRaw(ctx context.Context, method, path string, body any, prevETag string) ([]byte, string, bool, error) {
	return c.doRawWithReadTimeout(ctx, method, path, body, prevETag, readTimeout)
}

func (c *Client) doRawWithReadTimeout(ctx context.Context, method, path string, body any, prevETag string, timeout time.Duration) ([]byte, string, bool, error) {
	if method == http.MethodGet && timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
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
			Issues     []store.ConfigIssue `json:"issues"`
			Code       string              `json:"code"`
			RetryAfter int                 `json:"retry_after"`
			Error      string              `json:"error"`
			Path       string              `json:"path"`
		}
		_ = json.Unmarshal(data, &failure)
		if failure.Error == "" {
			failure.Error = http.StatusText(resp.StatusCode)
		}
		return data, "", false, &Error{Status: resp.StatusCode, Code: failure.Code, RetryAfter: failure.RetryAfter, Message: failure.Error, configPath: failure.Path, Issues: failure.Issues}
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

func (s Status) Draining() bool {
	return s.Readiness == DaemonRestarting || s.Readiness == DaemonStopping
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var out Status
	return out, c.do(ctx, "GET", "/api/status", nil, &out)
}

func (c *Client) PRs(ctx context.Context) ([]engine.PRView, error) {
	pulls, _, err := c.PRsWithInventory(ctx)
	return pulls, err
}

func (c *Client) PRsWithInventory(ctx context.Context) ([]engine.PRView, string, error) {
	var out struct {
		InventoryVersion string          `json:"inventory_version"`
		Pulls            []engine.PRView `json:"pulls"`
	}
	if err := c.do(ctx, "GET", "/api/pulls", nil, &out); err != nil {
		return nil, "", err
	}
	return out.Pulls, out.InventoryVersion, nil
}

func (c *Client) PR(ctx context.Context, key state.PRKey) (engine.PRView, error) {
	var out struct {
		Pull engine.PRView `json:"pull"`
	}
	path := fmt.Sprintf("/api/pulls/%s/%s/%d", url.PathEscape(key.Owner), url.PathEscape(key.Repo), key.Number)
	return out.Pull, c.do(ctx, "GET", path, nil, &out)
}

// PRAttempts reads one pull request's history from the complete index rather
// than the newest page.
func (c *Client) PRAttempts(ctx context.Context, key state.PRKey, limit int) ([]engine.AttemptView, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := fmt.Sprintf("/api/pulls/%s/%s/%d/attempts", url.PathEscape(key.Owner), url.PathEscape(key.Repo), key.Number)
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

// Separate paths prevent old servers from silently ignoring new conditions
// on the legacy endpoints, even if the service restarts after discovery.
const (
	retryAttemptPath    = "/api/reviews/retry-attempt"
	requestProgressPath = "/api/reviews/requests/"
	retryReviewPath     = "/api/reviews/retry"
	cancelTargetPath    = "/api/reviews/cancel-target"
)

func (c *Client) RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	r, err := c.RequestReviewReceipt(ctx, pr, params, via)
	return r.PR, r.AttemptID, err
}

func (c *Client) RequestReviewReceipt(ctx context.Context, pr string, params state.ReviewParams, via string) (engine.ReviewReceipt, error) {
	return c.requestReview(ctx, pr, params, via, nil)
}

func (c *Client) RetryReview(ctx context.Context, pr string, params state.ReviewParams, target engine.ReviewTarget) (state.PRKey, string, error) {
	r, err := c.requestReview(ctx, pr, params, "tray", &target)
	return r.PR, r.AttemptID, err
}

// RetryAttempt submits the exact source observed by the CLI. Older servers
// must reject the conditional path rather than accept a blind replacement.
func (c *Client) RetryAttempt(ctx context.Context, source engine.AttemptView, params state.ReviewParams) (engine.ReviewReceipt, error) {
	target := engine.ReviewTarget{AttemptID: source.ID, Head: source.Head, RequestID: source.RequestID}
	r, err := c.requestReview(ctx, source.PR, params, engine.ViaCLIRetry, &target)
	if err != nil {
		return engine.ReviewReceipt{}, receiptEndpointError(err)
	}
	if r.RequestID == "" || r.RequestID == source.RequestID || r.AttemptID == source.ID {
		return engine.ReviewReceipt{}, engine.ErrReviewChanged
	}
	return r, nil
}

func (c *Client) requestReview(ctx context.Context, pr string, params state.ReviewParams, via string, target *engine.ReviewTarget) (engine.ReviewReceipt, error) {
	var out engine.ReviewReceipt
	body := map[string]any{
		"pr": pr, "model": params.Model, "effort": params.Effort, "plan": params.Plan,
		"timeout": params.Timeout, "full": params.Full, "fresh": params.Fresh, "intensity": params.Intensity, "fs_backend": params.FSBackend, "via": via,
	}
	if params.FollowAutoPost {
		body["follow_auto_post"] = true
	}
	path := "/api/reviews"
	if target != nil {
		path = retryReviewPath
		if via == engine.ViaCLIRetry {
			path = retryAttemptPath
		}
		body["target"] = target
	}
	if err := c.do(ctx, "POST", path, body, &out); err != nil {
		return engine.ReviewReceipt{}, err
	}
	owner, repo, number, err := gh.ParseRef(pr)
	if err != nil || out.PR != state.NewPRKey(owner, repo, number) ||
		out.AttemptID != "" && !state.ValidAttemptID(out.AttemptID) ||
		out.RequestID != "" && !state.ValidRequestID(out.RequestID) {
		return engine.ReviewReceipt{}, fmt.Errorf("service returned an invalid review receipt for %s", pr)
	}
	return out, nil
}

func receiptEndpointError(err error) error {
	var failure *Error
	if errors.As(err, &failure) && failure.Status == http.StatusNotFound {
		return fmt.Errorf("service does not support review receipts, upgrade margo serve: %w", err)
	}
	return err
}

func (c *Client) ReviewRequest(ctx context.Context, id string) (engine.ReviewProgress, error) {
	var out engine.ReviewProgress
	if !state.ValidRequestID(id) {
		return out, fmt.Errorf("%w: invalid request ID %q", runner.ErrUsage, id)
	}
	if err := c.do(ctx, "GET", requestProgressPath+id, nil, &out); err != nil {
		return engine.ReviewProgress{}, receiptEndpointError(err)
	}
	if out.RequestID != id || state.ValidatePRKey(out.PR) != nil {
		return engine.ReviewProgress{}, engine.ErrRequestGone
	}
	a := out.Attempt
	if a != nil && (!state.ValidAttemptID(a.ID) || a.RequestID != id || a.PR != out.PR.String() || a.Trigger != "manual") {
		return engine.ReviewProgress{}, engine.ErrRequestGone
	}
	runningID := ""
	switch out.State {
	case "queued":
		if a != nil {
			return engine.ReviewProgress{}, engine.ErrRequestGone
		}
	case "running":
		if a == nil || a.Outcome != "" || !a.FinishedAt.IsZero() {
			return engine.ReviewProgress{}, engine.ErrRequestGone
		}
		runningID = a.ID
	case "retry", "finished":
		if a == nil || a.Outcome == "" || a.FinishedAt.IsZero() || out.State == "finished" && out.Target != nil {
			return engine.ReviewProgress{}, engine.ErrRequestGone
		}
	default:
		return engine.ReviewProgress{}, engine.ErrRequestGone
	}
	if target := out.Target; target != nil {
		if target.RequestID != id || target.AttemptID != runningID || !strings.EqualFold(target.Account, out.Account) {
			return engine.ReviewProgress{}, engine.ErrRequestGone
		}
	}
	return out, nil
}

func (c *Client) CancelReviewTarget(ctx context.Context, pr string, target engine.ReviewTarget) error {
	return c.do(ctx, "POST", cancelTargetPath, map[string]any{"pr": pr, "target": target}, nil)
}

func (c *Client) CancelReview(ctx context.Context, pr string) error {
	return c.do(ctx, "POST", "/api/reviews/cancel", map[string]string{"pr": pr}, nil)
}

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

// PendingDraftPage is separate from draft history so terminal drafts cannot
// displace review work or publication receipts that still need attention.
type PendingDraftPage struct {
	Drafts     []store.DraftSummary `json:"drafts"`
	Total      int                  `json:"total"`
	NextBefore string               `json:"next_before,omitempty"`
}

func (c *Client) PendingDraftsPaged(ctx context.Context, limit int, before string) (PendingDraftPage, error) {
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if before != "" {
		q.Set("before", before)
	}
	path := "/api/pending-drafts"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out PendingDraftPage
	if err := c.do(ctx, "GET", path, nil, &out); err != nil {
		return PendingDraftPage{}, err
	}
	return out, nil
}

// DraftsForTray retains recent history for receipts while taking pending work
// from its own paginated listing. Older daemons retain their previous behavior.
func (c *Client) DraftsForTray(ctx context.Context) ([]store.DraftSummary, error) {
	recent, err := c.Drafts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]store.DraftSummary, len(recent))
	for _, draft := range recent {
		if !store.NeedsDraftAttention(draft.Status, draft.HasPublishIntent) {
			byID[draft.ID] = draft
		}
	}
	seenCursors := map[string]bool{"": true}
	for before := ""; ; {
		page, err := c.PendingDraftsPaged(ctx, 0, before)
		if err != nil {
			var apiErr *Error
			if before == "" && errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
				return recent, nil
			}
			return nil, err
		}
		for _, draft := range page.Drafts {
			byID[draft.ID] = draft
		}
		if page.NextBefore == "" {
			break
		}
		if seenCursors[page.NextBefore] {
			return nil, fmt.Errorf("pending draft pagination repeated cursor %q", page.NextBefore)
		}
		seenCursors[page.NextBefore] = true
		before = page.NextBefore
	}
	drafts := make([]store.DraftSummary, 0, len(byID))
	for _, draft := range byID {
		drafts = append(drafts, draft)
	}
	sort.Slice(drafts, func(i, j int) bool {
		a, b := drafts[i].CreatedAt.UnixMilli(), drafts[j].CreatedAt.UnixMilli()
		if a != b {
			return a > b
		}
		return drafts[i].ID < drafts[j].ID
	})
	return drafts, nil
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
	// Local context for historical drafts and publication warnings. Only Body
	// and Comments form the GitHub preview.
	Rechecks          []finding.Recheck `json:"rechecks,omitempty"`
	Incomplete        bool              `json:"incomplete,omitempty"`
	PendingRechecks   int               `json:"pending_rechecks,omitempty"`
	PendingRecheckIDs []string          `json:"pending_recheck_ids"`
	Partial           bool              `json:"partial,omitempty"`
	PlannedVerdict    string            `json:"planned_verdict,omitempty"`
	BodyTruncated     bool              `json:"body_truncated,omitempty"`
	ResolutionReplies int               `json:"resolution_replies,omitempty"`

	Digest   string             `json:"review_digest,omitempty"`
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

// PostDraftAs carries the account and revision the user saw in the dialog.
func (c *Client) PostDraftAs(ctx context.Context, id string, drop []string, login, head string) (runner.PostResult, error) {
	if login == "" || head == "" {
		return runner.PostResult{}, errors.New("missing publication identity or head")
	}
	return c.publishDraft(ctx, "/api/drafts/"+url.PathEscape(id)+"/post", map[string]any{"drop": drop, "confirm": true, "expected_login": login, "expected_head": head})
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
	// Only returned for saves by services that report provider key cleanup.
	KeyCleanup *KeyCleanupResult `json:"key_cleanup,omitempty"`

	LogDir           string              `json:"log_dir,omitempty"`
	Issues           []store.ConfigIssue `json:"issues"`
	ActiveRevision   string              `json:"active_revision,omitempty"`
	Config           store.Config        `json:"config"`
	Path             string              `json:"path"`
	Revision         string              `json:"revision"`
	ActiveGitHubUser string              `json:"active_github_user"`
	RestartRequired  bool                `json:"restart_required"`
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
	Notices     []store.ConfigNotice     `json:"notices"`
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

func (c *Client) GitHubAuth(ctx context.Context, verify, discoverGH bool) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	vals := url.Values{}
	if verify {
		vals.Set("verify", "1")
	}
	if discoverGH {
		vals.Set("discover_gh", "1")
	}
	path := "/api/github/auth"
	if encoded := vals.Encode(); encoded != "" {
		path += "?" + encoded
	}
	data, _, _, err := c.doRawWithReadTimeout(ctx, http.MethodGet, path, nil, "", 20*time.Second)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(data, &out)
}

func (c *Client) ImportDefaultGitHub(ctx context.Context, login string) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodPost, "/api/github/auth/import", map[string]string{"login": login}, &out)
}

func (c *Client) LoginGitHubToken(ctx context.Context, token string) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodPost, "/api/github/auth/token", map[string]string{"token": token}, &out)
}

func (c *Client) StartGitHubWebLogin(ctx context.Context) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodPost, "/api/github/auth/web/start", map[string]any{}, &out)
}

func (c *Client) CancelGitHubWebLogin(ctx context.Context, sessionID string) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodPost, "/api/github/auth/web/cancel", map[string]string{"session_id": sessionID}, &out)
}

func (c *Client) SelectGitHubAccount(ctx context.Context, login string) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodPost, "/api/github/auth/select", map[string]string{"login": login}, &out)
}

func (c *Client) DeleteGitHubAccount(ctx context.Context, login string) (GitHubAuthStatus, error) {
	var out GitHubAuthStatus
	return out, c.do(ctx, http.MethodDelete, "/api/github/auth/accounts/"+url.PathEscape(login), nil, &out)
}

func (c *Client) SaveConfig(ctx context.Context, cfg store.Config, revision string) (ConfigSnapshot, error) {
	var out ConfigSnapshot
	err := c.do(ctx, "PUT", configSavePath, configUpdate{Config: &cfg, Revision: revision}, &out)
	return out, err
}

func (c *Client) Providers(ctx context.Context) ([]ProviderStatus, error) {
	var out struct {
		Providers []ProviderStatus `json:"providers"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/providers", nil, &out); err != nil {
		return nil, err
	}
	return out.Providers, nil
}

func providerPath(name, operation string) string {
	if name == "" {
		return "/api/default-provider/" + operation
	}
	return "/api/providers/" + url.PathEscape(name) + "/" + operation
}

func (c *Client) SetProviderKey(ctx context.Context, name, key string) (ProviderStatus, error) {
	var out ProviderStatus
	err := c.do(ctx, http.MethodPut, providerPath(name, "key"), map[string]string{"key": key}, &out)
	return out, err
}

func (c *Client) DeleteProviderKey(ctx context.Context, name string) (ProviderStatus, error) {
	var out ProviderStatus
	err := c.do(ctx, http.MethodDelete, providerPath(name, "key"), nil, &out)
	return out, err
}

func (c *Client) ProviderModels(ctx context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	path := providerPath(name, "models")
	if refresh {
		path += "?refresh=1"
	}
	data, _, _, err := c.doRawWithReadTimeout(ctx, http.MethodGet, path, nil, "", 25*time.Second)
	if err != nil {
		return nil, err
	}
	var out struct {
		Models []llm.ProviderModel `json:"models"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out.Models, nil
}

func (c *Client) ProbeProvider(ctx context.Context, name, model string) ([]store.DoctorResult, string, error) {
	var out struct {
		Results  []store.DoctorResult `json:"results"`
		Selected string               `json:"selected"`
	}
	err := c.do(ctx, http.MethodPost, providerPath(name, "probe"), map[string]string{"model": model}, &out)
	return out.Results, out.Selected, err
}

func (c *Client) Metrics(ctx context.Context) (Metrics, error) {
	return c.MetricsRange(ctx, "")
}

func (c *Client) MetricsRange(ctx context.Context, window string) (Metrics, error) {
	path := "/api/metrics"
	if w := strings.TrimSpace(window); w != "" && !strings.EqualFold(w, MetricsRangeAll) {
		q := url.Values{}
		q.Set("range", w)
		path += "?" + q.Encode()
	}
	var out Metrics
	return out, c.do(ctx, "GET", path, nil, &out)
}
