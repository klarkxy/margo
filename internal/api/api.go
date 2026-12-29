package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

var ErrNotRunning = errors.New("margo serve is not running")

var errNotFound = errors.New("not found")

const readTimeout = 3 * time.Second

const configSavePath = "/api/config/v2"

type metricsCacheState struct {
	mu           sync.Mutex
	valid        bool
	version      uint64
	doctorHash   [32]byte
	doctorExists bool
	response     metricsResponse
}

type RepoInfo interface {
	RepoAccess() []gh.RepoAccess
	CanWriteReview(owner, repo string) error
	WriteReviewAvailable(owner, repo string) bool
	WatchedRepoNames(cfg store.Config) []string
	Health() watch.Health
}

type Backend struct {
	BeginHandoff    func(context.Context, HandoffRequest) error
	Engine          *engine.Engine
	Watcher         RepoInfo
	GitHub          *gh.Client
	GitHubBaseURL   string
	GitHubHTTP      *http.Client
	NewGitHub       func(ctx context.Context, user string) (*gh.Client, error)
	OnGitHubChanged func(ctx context.Context, client *gh.Client, cfg store.GitHubConfig)
	WebLogin        *gh.WebLoginManager
	Config          func() (store.Config, error)
	ConfigFile      *ConfigFile
	Sampler         *perf.Sampler
	Pool            *review.WorkerPool
	Live            *review.LiveTracker
	StateDir        string
	AssistantStream assistant.StreamFunc
}

type Handler struct {
	handoff         serviceHandoff
	mux             *http.ServeMux
	token           string
	addr            string
	engine          *engine.Engine
	watcher         RepoInfo
	githubMu        sync.RWMutex
	github          *gh.Client
	githubBaseURL   string
	githubHTTP      *http.Client
	newGitHub       func(ctx context.Context, user string) (*gh.Client, error)
	onGitHubChanged func(ctx context.Context, client *gh.Client, cfg store.GitHubConfig)
	webLogin        *gh.WebLoginManager
	authOpMu        sync.Mutex
	identityCache   cachedGitHubIdentity
	cfg             func() (store.Config, error)
	metricsCache    metricsCacheState
	sampler         *perf.Sampler
	pool            *review.WorkerPool
	live            *review.LiveTracker
	assistant       *assistant.Service
	providerCleanup keyCleanupState
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = encodeJSON(w, value)
}

func encodeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

func checkETagMatch(w http.ResponseWriter, r *http.Request, etag string) bool {
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	w.Header().Set("ETag", etag)
	return false
}

func writeError(w http.ResponseWriter, err error) {
	writeJSON(w, errorStatus(err), map[string]string{"error": llm.SanitizeErrorText(err.Error())})
}

func writePostResult(w http.ResponseWriter, result runner.PostResult, err error) {
	if err == nil {
		writeJSON(w, http.StatusOK, result)
	} else if result.ReviewID == 0 {
		writeError(w, err)
	} else {
		writeJSON(w, errorStatus(err), struct {
			runner.PostResult
			Error string `json:"error"`
		}{result, llm.SanitizeErrorText(err.Error())})
	}
}

type draftResponse struct {
	store.Draft
	Posting          bool     `json:"posting"`
	PreviouslyPosted []string `json:"previously_posted,omitempty"`
}

func draftForAPI(draft store.Draft) draftResponse {
	return draftResponse{Draft: draft.ForReport(), Posting: draft.Posting, PreviouslyPosted: draft.PreviouslyPosted}
}

// inlineMinSeverityForPreview resolves the live threshold for an open draft.
// Published and pending drafts keep their snapshot and do not depend on the
// current config being readable.
func inlineMinSeverityForPreview(draft *store.Draft, cfg func() (store.Config, error)) error {
	if draft.Posted != nil || draft.PublishIntent != nil {
		draft.InlineMinSeverity = store.DraftInlineMinSeverity(*draft, store.Config{})
		return nil
	}
	config, err := cfg()
	if err != nil {
		return err
	}
	draft.InlineMinSeverity = store.DraftInlineMinSeverity(*draft, config)
	return nil
}

func (d draftResponse) toDraft() store.Draft {
	// Clients may be reading drafts from a service predating this guard.
	draft := d.Draft.ForReport()
	draft.Posting = d.Posting
	draft.PreviouslyPosted = d.PreviouslyPosted
	return draft
}

func errorStatus(err error) int {
	var pendingPublish *store.PublishPendingError
	switch {
	case errors.Is(err, engine.ErrBatchInvalid), errors.Is(err, runner.ErrUsage), errors.Is(err, store.ErrInvalidDraftID), errors.Is(err, store.ErrInvalidConfig), errors.Is(err, llm.ErrMissingAPIKey), errors.Is(err, assistant.ErrEmptyMessage):
		return 400
	case errors.Is(err, engine.ErrBatchNotFound), errors.Is(err, store.ErrDraftNotFound), errors.Is(err, errNotFound), errors.Is(err, assistant.ErrConfirmNotFound):
		return 404
	case errors.Is(err, assistant.ErrBusy):
		return 409
	case errors.Is(err, engine.ErrBatchConflict), errors.Is(err, runner.ErrRefused),
		errors.Is(err, store.ErrDraftBusy),
		errors.Is(err, store.ErrDraftNotOpen),
		errors.Is(err, store.ErrDraftPosted),
		errors.Is(err, store.ErrPublishPending),
		errors.Is(err, store.ErrConfigConflict),
		errors.As(err, &pendingPublish):
		return 409
	default:
		return 500
	}
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid json: " + llm.SanitizeErrorText(err.Error())})
		return false
	}
	return true
}

func readDoctorRaw() ([]byte, bool, store.DoctorState, error) {
	state, err := store.StateDir()
	if err != nil {
		return nil, false, store.DoctorState{}, err
	}
	path := filepath.Join(state, "doctor.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, store.DoctorState{}, nil
	}
	if err != nil {
		return nil, false, store.DoctorState{}, err
	}
	var doc store.DoctorState
	if err := json.Unmarshal(raw, &doc); err != nil {
		return raw, true, store.DoctorState{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return raw, true, doc, nil
}

// Discovery and worker availability can advance the snapshot without
// changing metrics. Validate the exact bytes served on misses and hits.
type metricsResponse struct {
	etag string
	body []byte
}

func newMetricsResponse(m Metrics) (metricsResponse, error) {
	var buf bytes.Buffer
	if err := encodeJSON(&buf, m); err != nil {
		return metricsResponse{}, err
	}
	body := buf.Bytes()
	return metricsResponse{etag: fmt.Sprintf(`"m-%x"`, sha256.Sum256(body)), body: body}, nil
}

func (resp metricsResponse) write(w http.ResponseWriter, r *http.Request) {
	if checkETagMatch(w, r, resp.etag) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp.body)
}

type ConfigFile struct {
	// LoadActive reads the runtime config and its matching last-good revision.
	LoadActive func() (store.Config, string, error)
	// LoadSnapshot pins both revisions to the same read even on a failed reload.
	LoadSnapshot            func() (store.Config, string, string, error)
	Load                    func() (store.Config, string, error)
	Save                    func(store.Config, string) (string, error)
	SaveWithProviderCleanup func(store.Config, string, func(string) error) (string, *store.ProviderKeyCleanup, error)
	Raw                     func() ([]byte, error)
}

type ProviderStatus struct {
	Name          string `json:"name"`
	Protocol      string `json:"protocol"`
	BaseURL       string `json:"base_url"`
	APIKeyEnv     string `json:"api_key_env,omitempty"`
	KeySource     string `json:"key_source"`
	EnvSet        bool   `json:"env_set"`
	KeyStoreError string `json:"key_store_error,omitempty"`
}

func providerStatusForConfig(provider store.ProviderConfig) ProviderStatus {
	status := ProviderStatus{
		Name:      provider.Name,
		Protocol:  provider.Protocol,
		BaseURL:   provider.BaseURL,
		APIKeyEnv: provider.APIKeyEnv,
		KeySource: "none",
	}
	if provider.APIKeyEnv != "" && strings.TrimSpace(os.Getenv(provider.APIKeyEnv)) != "" {
		status.EnvSet = true
		status.KeySource = "env"
	}
	key, err := secret.Get(provider.Name)
	if err == nil {
		if strings.TrimSpace(key) != "" {
			status.KeySource = "keyring"
		}
	} else if !errors.Is(err, secret.ErrNotFound) {
		status.KeyStoreError = llm.SanitizeErrorText(err.Error())
	}
	return status
}

func magpieProviderStatus(provider llm.Provider) ProviderStatus {
	return ProviderStatus{
		Name:      provider.Name,
		Protocol:  provider.Protocol,
		BaseURL:   provider.BaseURL,
		APIKeyEnv: provider.APIKeyEnv,
		KeySource: "magpie",
	}
}

func providerStatuses(ctx context.Context, cfg store.Config) []ProviderStatus {
	statuses := make([]ProviderStatus, 0, len(cfg.Providers))
	if len(cfg.Providers) > 0 {
		for _, provider := range cfg.Providers {
			st := providerStatusForConfig(provider)
			if st.KeySource == "none" && provider.Name == store.LocalMagpieProviderName && strings.TrimSpace(provider.APIKeyEnv) == "" {
				if resolved, ok := llm.ApplyLocalMagpieAuth(ctx, cfg, llm.Provider{
					Name:      provider.Name,
					Protocol:  provider.Protocol,
					BaseURL:   provider.BaseURL,
					APIKeyEnv: provider.APIKeyEnv,
				}); ok {
					st = magpieProviderStatus(resolved)
				}
			}
			statuses = append(statuses, st)
		}
		return statuses
	}
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		return statuses
	}
	for _, provider := range providers {
		if provider.Name == store.LocalMagpieProviderName {
			statuses = append(statuses, magpieProviderStatus(provider))
		}
	}
	return statuses
}

func configuredProvider(cfg store.Config, name string) (store.ProviderConfig, bool) {
	for _, provider := range cfg.Providers {
		if provider.Name == name {
			return provider, true
		}
	}
	return store.ProviderConfig{}, false
}

func resolveAPIProvider(ctx context.Context, cfg store.Config, name string) (llm.Provider, error) {
	if len(cfg.Providers) > 0 {
		if _, ok := configuredProvider(cfg, name); !ok {
			return llm.Provider{}, fmt.Errorf("%w: provider %s", errNotFound, name)
		}
	}
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		return llm.Provider{}, err
	}
	for _, provider := range providers {
		if provider.Name == name {
			return provider, nil
		}
	}
	return llm.Provider{}, fmt.Errorf("%w: provider %s", errNotFound, name)
}

func NewServer(b Backend) *Handler {
	configFile := b.ConfigFile
	if configFile == nil {
		configFile = &ConfigFile{Load: store.LoadConfigRevision, Save: store.SaveConfigAtRevision, Raw: store.ReadConfigFile,
			SaveWithProviderCleanup: store.SaveConfigWithProviderCleanup}
	}
	eng := b.Engine
	cfg := b.Config
	if cfg == nil {
		cfg = store.LoadConfig
	}
	h := &Handler{
		mux:             http.NewServeMux(),
		engine:          eng,
		watcher:         b.Watcher,
		github:          b.GitHub,
		githubBaseURL:   b.GitHubBaseURL,
		githubHTTP:      b.GitHubHTTP,
		newGitHub:       b.NewGitHub,
		onGitHubChanged: b.OnGitHubChanged,
		webLogin:        b.WebLogin,
		cfg:             cfg,
		sampler:         b.Sampler,
		pool:            b.Pool,
		live:            b.Live,
	}

	if b.BeginHandoff != nil {
		h.handoff.begin = func(ctx context.Context, request HandoffRequest) error {
			if h.webLogin.Snapshot().InProgress() || h.assistant.Active() {
				return engine.ErrHandoffBusy
			}
			return b.BeginHandoff(ctx, request)
		}
		h.handoff.stop = func(ctx context.Context) error {
			if h.webLogin.Snapshot().InProgress() || eng.Snapshot().Readiness == DaemonStarting {
				return engine.ErrHandoffBusy
			}
			if h.assistant.Active() {
				h.assistant.Stop()
				return engine.ErrHandoffBusy
			}
			return eng.BeginStop(ctx)
		}
		h.mux.HandleFunc("POST "+handoffPath, h.handoff.request)
		h.mux.HandleFunc("POST "+stopPath, h.handoff.request)
	}
	h.registerWatch()
	h.registerWorkbench()
	h.registerBatchRetry()
	h.registerGitHubAuth(configFile)
	h.registerLive()
	h.registerAssistant(configFile, b.StateDir, b.AssistantStream)
	statusHandler := func(w http.ResponseWriter, r *http.Request) {
		snap := eng.Snapshot()
		language, settings, access := snap.WatchStatus()
		// CLI edits can predate the next poll. Only display settings come
		// from the live loader; discovery facts stay on one generation.
		if b.Config != nil && !h.handoff.accepted.Load() {
			if live, err := cfg(); err == nil {
				if current, err := store.ResolveWatch(live); err == nil {
					language, settings = live.Language, current
					if language == "" {
						language = "zh"
					}
				}
			}
		}
		watchedRepos := []string{}
		for _, repo := range snap.Watch.Repos {
			if repo.InScope {
				watchedRepos = append(watchedRepos, repo.Name)
			}
		}
		now := time.Now()
		status := Status{
			HandoffID:        h.handoff.id,
			CanStop:          h.handoff.stop != nil,
			Workbench:        true,
			Assistant:        true,
			AssistantRunning: h.assistant.Active(),
			TargetedActions:  true,
			InventoryVersion: snap.Watch.InventoryVersion,
			SnapshotVersion:  snap.Version,
			Version:          buildVersion,
			APIVersion:       APIVersion,
			FormatVersion:    state.FormatVersion,
			Paused:           snap.Paused,
			Language:         language,
			Readiness:        snap.Readiness,
			WatchedRepos:     watchedRepos,
			Concurrency:      snap.Concurrency,
			Running:          snap.Running,
		}
		if h.handoff.accepted.Load() {
			status.Readiness = DaemonRestarting
			if h.handoff.stopping {
				status.Readiness = DaemonStopping
			}
		}
		if h.pool != nil {
			ps := h.pool.Snapshot()
			status.Workers = &ps
		}
		if !snap.BreakerOpenUntil.IsZero() && snap.BreakerOpenUntil.After(now) {
			until := snap.BreakerOpenUntil
			status.BreakerOpenUntil = &until
		}
		// Startup recovery runs before the actor can serve requests.
		counts := map[string]int{}
		publish := map[string]int{}
		var watchHour, watchDay int
		var dayTokens int64
		var repoDayTokens map[string]int64
		if snap.Readiness != "starting" {
			summary := eng.StatusSummary(now)
			if summary.Attempts != nil {
				counts = summary.Attempts
			}
			if summary.Publish != nil {
				publish = summary.Publish
			}
			watchHour = summary.WatchHour
			watchDay = summary.WatchDay
			dayTokens = summary.DayTokens
			repoDayTokens = summary.RepoDayTokens
		}
		ready := 0
		for _, pv := range snap.PRs {
			if pv.Action == policy.ActionRun {
				ready++
			}
		}
		status.Ready = ready
		status.Attempts = counts
		status.Publish = publish
		status.Watch.Hour = watchHour
		status.Watch.HourLimit = settings.PerHour
		status.Watch.Day = watchDay
		status.Watch.DayLimit = settings.PerDay
		status.Watch.DayTokens = dayTokens
		status.Watch.DayTokenLimit = settings.TokensPerDay
		if len(repoDayTokens) > 0 {
			status.Watch.RepoDayTokens = repoDayTokens
		}
		if h.watcher != nil {
			wh := h.watcher.Health()
			health := DaemonHealth{
				LastFullCoverageAt:   snap.Watch.LastFullCoverageAt,
				Readiness:            status.Readiness,
				DiscoveryPaused:      snap.Paused,
				LastSuccessfulPollAt: cloneTimePtr(wh.LastSuccessfulPollAt),
			}
			if wh.PollSummary != nil {
				health.PollSummary = &PollSummary{
					FailureKind:      wh.PollSummary.FailureKind,
					FailedOwners:     wh.PollSummary.FailedOwners,
					FailedRepos:      wh.PollSummary.FailedRepos,
					SkippedRepos:     wh.PollSummary.SkippedRepos,
					RateLimited:      wh.PollSummary.RateLimited,
					RateLimitResetAt: cloneTimePtr(wh.PollSummary.RateLimitResetAt),
				}
			}
			status.Health = &health
			status.RepoAccess = access
			if access == nil {
				status.RepoAccess = h.watcher.RepoAccess()
			}
		}
		status.Alerts = ServiceAlerts(status, now)
		if r.URL.Path == "/api/alerts" {
			writeJSON(w, 200, map[string]any{"alerts": status.Alerts})
			return
		}
		writeJSON(w, 200, status)
	}
	h.mux.HandleFunc("GET /api/status", statusHandler)
	h.mux.HandleFunc("GET /api/alerts", statusHandler)

	h.mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		snap := eng.Snapshot()
		book := eng.Book()
		if checkETagMatch(w, r, fmt.Sprintf(`"p-%d-%s-%s"`, snap.Version, book.DraftsVersion(), snap.Watch.InventoryVersion)) {
			return
		}
		now := time.Now()
		pulls := []engine.PRView{}
		for _, pv := range snap.PRs {
			if pv.State == "closed" {
				if pv.Running != nil || book.HasPendingDraft(pv.Key) {
					pulls = append(pulls, *pv)
				}
				continue
			}
			if pv.State == "open" || pv.Request != nil || pv.Running != nil || book.HasPendingDraft(pv.Key) || hasRecentFailedAttempt(*pv, book, now) {
				pulls = append(pulls, *pv)
			}
		}
		if r.URL.Query().Get("view") == "workbench" {
			pending, _, _ := book.ListPendingDraftSummaries(0, 0, "")
			writeJSON(w, 200, map[string]any{"pulls": workbenchPulls(pulls, pending), "inventory_version": snap.Watch.InventoryVersion})
			return
		}
		writeJSON(w, 200, map[string]any{"pulls": pulls, "inventory_version": snap.Watch.InventoryVersion})
	})

	h.mux.HandleFunc("GET /api/pulls/{owner}/{repo}/{number}", func(w http.ResponseWriter, r *http.Request) {
		number, err := strconv.Atoi(r.PathValue("number"))
		if err != nil || number <= 0 {
			writeError(w, fmt.Errorf("%w: invalid number %q", runner.ErrUsage, r.PathValue("number")))
			return
		}
		key := state.NewPRKey(r.PathValue("owner"), r.PathValue("repo"), number)
		for _, pv := range eng.Snapshot().PRs {
			if pv.Key == key {
				view := *pv
				if book := eng.Book(); book != nil {
					tracked, hasPosted, _ := book.Facts(key)
					view.Tracked = tracked
					view.HasPostedDraft = &hasPosted
				}
				writeJSON(w, 200, map[string]any{"pull": view})
				return
			}
		}
		writeError(w, fmt.Errorf("%w: %s", errNotFound, key))
	})

	// One pull request's history from the complete index, so a detail view
	// keeps its own records when they fall outside the newest global page.
	h.mux.HandleFunc("GET /api/pulls/{owner}/{repo}/{number}/attempts", func(w http.ResponseWriter, r *http.Request) {
		number, err := strconv.Atoi(r.PathValue("number"))
		if err != nil || number <= 0 {
			writeError(w, fmt.Errorf("%w: invalid number %q", runner.ErrUsage, r.PathValue("number")))
			return
		}
		limit := 50
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, parseErr := strconv.Atoi(rawLimit)
			if parseErr != nil || parsed < 1 {
				writeError(w, fmt.Errorf("%w: invalid limit %q", runner.ErrUsage, rawLimit))
				return
			}
			limit = parsed
		}
		if limit > 200 {
			limit = 200
		}
		key := state.NewPRKey(r.PathValue("owner"), r.PathValue("repo"), number)
		before := r.URL.Query().Get("before")
		snap := eng.Snapshot()
		if checkETagMatch(w, r, fmt.Sprintf("pr-a-%d-%d-%s-%s", snap.Version, limit, before, key)) {
			return
		}
		writeJSON(w, 200, map[string]any{"attempts": eng.PRAttempts(key, before, limit)})
	})

	requestReview := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Target         *engine.ReviewTarget `json:"target"`
			PR             string               `json:"pr"`
			Model          string               `json:"model"`
			Effort         string               `json:"effort"`
			Plan           string               `json:"plan"`
			Timeout        string               `json:"timeout"`
			Full           bool                 `json:"full"`
			Fresh          bool                 `json:"fresh"`
			Intensity      string               `json:"intensity"`
			FSBackend      string               `json:"fs_backend"`
			Via            string               `json:"via"`
			FollowAutoPost bool                 `json:"follow_auto_post"`
		}
		if !decode(w, r, &body) {
			return
		}
		if (r.URL.Path == retryReviewPath || r.URL.Path == retryAttemptPath) != (body.Target != nil) {
			writeError(w, fmt.Errorf("%w: retry requires a review target", runner.ErrUsage))
			return
		}
		if body.FSBackend == "layerfs-strict" {
			writeError(w, fmt.Errorf("%w: layerfs-strict requires a foreground CLI review", runner.ErrUsage))
			return
		}
		owner, repo, number, err := gh.ParseRef(body.PR)
		if err != nil {
			writeError(w, fmt.Errorf("%w: %v", runner.ErrUsage, err))
			return
		}
		config, err := cfg()
		if err != nil {
			writeError(w, err)
			return
		}
		key := state.NewPRKey(owner, repo, number)
		snap := eng.Snapshot()
		me := strings.TrimSpace(snap.Me)
		if me == "" {
			me = strings.TrimSpace(config.GitHub.User)
		}
		hasPostedDraft := false
		if book := eng.Book(); book != nil {
			tracked, posted, _ := book.Facts(key)
			hasPostedDraft = tracked && posted
		}
		req := runner.PRRequest{
			Owner: owner, Repo: repo, Number: number,
			Me: me, HasPostedDraft: hasPostedDraft, HasPostedDraftKnown: true,
			Model: body.Model, Effort: body.Effort, Plan: body.Plan,
			Timeout: body.Timeout, Full: body.Full, Fresh: body.Fresh,
			Intensity: body.Intensity, FSBackend: body.FSBackend,
		}
		if err := runner.ValidatePRRequest(config, req); err != nil {
			writeError(w, err)
			return
		}
		via := body.Via
		if via == "" {
			via = "api"
		}
		knownClosed := false
		for _, pv := range snap.PRs {
			if pv.Key == key {
				knownClosed = pv.State == "closed"
				break
			}
		}
		if knownClosed && body.Target == nil {
			if cur := h.currentGitHub(); cur != nil {
				prCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				err := eng.RecheckClosed(prCtx, key, cur)
				cancel()
				if err != nil {
					writeError(w, err)
					return
				}
			}
		}
		params := state.ReviewParams{FollowAutoPost: body.FollowAutoPost, Model: body.Model, Effort: body.Effort, Plan: body.Plan, Timeout: body.Timeout, Full: body.Full, Fresh: body.Fresh, Intensity: body.Intensity, FSBackend: body.FSBackend}
		switch r.URL.Path {
		case retryReviewPath:
			via = "tray"
		case retryAttemptPath:
			via = engine.ViaCLIRetry
		}
		receipt, err := eng.RequestReceipt(r.Context(), key, params, via, body.Target)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, receipt)
	}
	h.mux.HandleFunc("POST /api/reviews", requestReview)
	h.mux.HandleFunc("POST "+retryReviewPath, requestReview)
	h.mux.HandleFunc("POST "+retryAttemptPath, requestReview)
	h.mux.HandleFunc("GET "+requestProgressPath+"{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !state.ValidRequestID(id) {
			writeError(w, fmt.Errorf("%w: invalid request ID", runner.ErrUsage))
			return
		}
		progress, err := eng.ReviewRequest(r.Context(), id)
		if errors.Is(err, engine.ErrReviewIdentityPending) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "identity_pending", "error": err.Error()})
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, progress)
	})

	cancelReview := func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PR     string               `json:"pr"`
			Target *engine.ReviewTarget `json:"target"`
		}
		if !decode(w, r, &body) {
			return
		}
		owner, repo, number, err := gh.ParseRef(body.PR)
		if err != nil {
			writeError(w, fmt.Errorf("%w: %v", runner.ErrUsage, err))
			return
		}
		key := state.NewPRKey(owner, repo, number)
		if (r.URL.Path == cancelTargetPath) != (body.Target != nil) {
			writeError(w, fmt.Errorf("%w: cancellation requires a review target", runner.ErrUsage))
			return
		}
		if body.Target != nil {
			err = eng.CancelTarget(r.Context(), key, *body.Target)
		} else {
			err = eng.Cancel(r.Context(), key)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	}
	h.mux.HandleFunc("POST /api/reviews/cancel", cancelReview)
	h.mux.HandleFunc("POST "+cancelTargetPath, cancelReview)

	h.mux.HandleFunc("GET /api/attempts", func(w http.ResponseWriter, r *http.Request) {
		limit := 200
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 {
				writeError(w, fmt.Errorf("%w: invalid limit %q", runner.ErrUsage, rawLimit))
				return
			}
			limit = parsed
		}
		if limit > 1000 {
			limit = 1000
		}
		before := r.URL.Query().Get("before")
		snap := eng.Snapshot()
		if checkETagMatch(w, r, fmt.Sprintf(`"a-%d-%d-%s"`, snap.Version, limit, before)) {
			return
		}
		writeJSON(w, 200, map[string]any{"attempts": eng.Attempts(before, limit)})
	})

	h.mux.HandleFunc("GET /api/attempts/{id}", func(w http.ResponseWriter, r *http.Request) {
		view, ok := eng.Attempt(r.PathValue("id"))
		if !ok {
			writeError(w, fmt.Errorf("%w: attempt %s", errNotFound, r.PathValue("id")))
			return
		}
		writeJSON(w, 200, map[string]any{"attempt": view})
	})

	book := eng.Book()
	deps := func(config store.Config) runner.Deps {
		out := runner.Deps{Config: config, Ledger: book, GitHub: h.currentGitHub(), NewGitHub: h.newGitHub}
		if h.watcher != nil {
			out.CanWriteReview = h.watcher.CanWriteReview
			out.WriteReviewAvailable = h.watcher.WriteReviewAvailable
		}
		return out
	}
	docChanged := func(draft store.Draft) {
		eng.DocChanged(state.NewPRKey(draft.Owner, draft.Repo, draft.Number))
	}

	draftSummaries := func(w http.ResponseWriter, r *http.Request) {
		pendingOnly := r.URL.Path == "/api/pending-drafts"
		limit := 200
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 {
				writeError(w, fmt.Errorf("%w: invalid limit %q", runner.ErrUsage, rawLimit))
				return
			}
			limit = parsed
		}
		if limit > 1000 {
			limit = 1000
		}
		var beforeCreated int64
		var beforeID string
		if rawBefore := r.URL.Query().Get("before"); rawBefore != "" {
			cursorParts := strings.SplitN(rawBefore, ":", 2)
			if len(cursorParts) != 2 {
				writeError(w, fmt.Errorf("%w: invalid before %q", runner.ErrUsage, rawBefore))
				return
			}
			parsed, err := strconv.ParseInt(cursorParts[0], 10, 64)
			if err != nil || (!pendingOnly && parsed < 0) || (pendingOnly && cursorParts[1] == "") {
				writeError(w, fmt.Errorf("%w: invalid before %q", runner.ErrUsage, rawBefore))
				return
			}
			beforeCreated = parsed
			beforeID = cursorParts[1]
		}
		draftMetaVer := uint64(0)
		readyForEnrich := false
		if eng != nil {
			draftMetaVer = eng.DraftMetaVersion()
			readyForEnrich = eng.Snapshot().Readiness != "starting"
		}
		enrichDraftSummaries := func(summaries []store.DraftSummary) {
			if !readyForEnrich || len(summaries) == 0 {
				return
			}
			ids := make([]string, len(summaries))
			for i, s := range summaries {
				ids[i] = s.ID
			}
			byDraft := eng.AttemptsByDraftIDs(r.Context(), ids)
			for i := range summaries {
				summaries[i].TakeoverSupported = true
				a, ok := byDraft[summaries[i].ID]
				if !ok {
					continue
				}
				summaries[i].ReviewLogin = a.ReviewLogin
				summaries[i].Trigger = string(a.Trigger)
				if a.Publish != nil {
					summaries[i].PublishStatus = a.Publish.Status
					summaries[i].PublishReason = a.Publish.Reason
					summaries[i].PublishRetryAt = a.Publish.RetryAt
					summaries[i].CanTakeOver = a.CanTakeOver && !summaries[i].Posting && !summaries[i].HasPublishIntent && summaries[i].Status == store.DraftOpen
					summaries[i].PublishError = a.Publish.Error
					summaries[i].PublishWarnings = slices.Clone(a.Publish.Warnings)
				}
			}
		}
		if pendingOnly {
			if checkETagMatch(w, r, fmt.Sprintf(`"pending-drafts-%s-%t-%d-%d-%d-%s"`, book.DraftsVersion(), readyForEnrich, draftMetaVer, limit, beforeCreated, beforeID)) {
				return
			}
			summaries, total, next := book.ListPendingDraftSummaries(limit, beforeCreated, beforeID)
			if summaries == nil {
				summaries = []store.DraftSummary{}
			}
			enrichDraftSummaries(summaries)
			writeJSON(w, 200, PendingDraftPage{Drafts: summaries, Total: total, NextBefore: next})
			return
		}
		if checkETagMatch(w, r, fmt.Sprintf(`"d-%s-%t-%d-%d-%d-%s"`, book.DraftsVersion(), readyForEnrich, draftMetaVer, limit, beforeCreated, beforeID)) {
			return
		}
		summaries, err := book.ListDraftSummaries(limit, beforeCreated, beforeID)
		if summaries == nil {
			summaries = []store.DraftSummary{}
		}
		if err != nil {
			writeError(w, err)
			return
		}
		enrichDraftSummaries(summaries)
		writeJSON(w, 200, map[string]any{"drafts": summaries})
	}
	h.mux.HandleFunc("GET /api/drafts", draftSummaries)
	h.mux.HandleFunc("GET /api/pending-drafts", draftSummaries)

	h.mux.HandleFunc("GET /api/drafts/{id}", func(w http.ResponseWriter, r *http.Request) {
		draft, err := book.LoadDraft(r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		var drop map[string]bool
		if query := r.URL.Query(); draft.PublishIntent == nil && query.Has("drop") {
			var unknown []string
			drop, unknown = runner.ValidateDropIDs(draft, runner.ParseDropIDs(query.Get("drop")))
			if len(unknown) > 0 {
				writeError(w, fmt.Errorf("%w: unknown drop ids: %s", runner.ErrUsage, strings.Join(unknown, ", ")))
				return
			}
		}
		if err := inlineMinSeverityForPreview(&draft, cfg); err != nil {
			writeError(w, err)
			return
		}
		preview, previouslyPosted, err := runner.PreviewDraftDetails(book, draft, drop)
		if err != nil {
			writeError(w, err)
			return
		}
		draft.PreviouslyPosted = previouslyPosted
		writeJSON(w, 200, map[string]any{"draft": draftForAPI(draft), "preview": preview})
	})

	h.mux.HandleFunc("GET /api/drafts/{id}/review", func(w http.ResponseWriter, r *http.Request) {
		draft, err := book.LoadDraft(r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		var drop map[string]bool
		if query := r.URL.Query(); draft.PublishIntent == nil && query.Has("drop") {
			var unknown []string
			drop, unknown = runner.ValidateDropIDs(draft, runner.ParseDropIDs(query.Get("drop")))
			if len(unknown) > 0 {
				writeError(w, fmt.Errorf("%w: unknown drop ids: %s", runner.ErrUsage, strings.Join(unknown, ", ")))
				return
			}
		}
		if err := inlineMinSeverityForPreview(&draft, cfg); err != nil {
			writeError(w, err)
			return
		}
		review, err := runner.PreviewReviewPlan(book, draft, drop)
		if err != nil {
			writeError(w, err)
			return
		}
		comments := review.Comments
		if comments == nil {
			comments = []gh.ReviewComment{}
		}
		digest := reviewDigest(draft, review)
		if digest == "" {
			writeError(w, errors.New("could not fingerprint review"))
			return
		}
		out := DraftReview{
			Owner: draft.Owner, Repo: draft.Repo, Number: draft.Number, HeadSHA: review.CommitID,
			Body: review.Body, Comments: comments, Digest: digest,
			BodyTruncated: review.UntruncatedBody != "", ResolutionReplies: len(review.ResolutionCommentIDs),
			Rechecks: draft.ReviewRechecks(), PendingRechecks: len(draft.PendingRechecks), PendingRecheckIDs: append([]string{}, draft.PendingRechecks...),
			Incomplete: draft.IsIncomplete() || draft.Coverage.IsIncomplete(),
		}
		if draft.Posted != nil && draft.Posted.Partial {
			out.Partial = true
			out.PlannedVerdict = draft.Posted.Verdict
		}
		writeJSON(w, 200, out)
	})

	h.mux.HandleFunc("POST /api/drafts/{id}/manual", h.takeOverDraft)
	h.mux.HandleFunc("POST /api/drafts/{id}/post", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Drop           []string
			Confirm        bool
			ExpectedLogin  string `json:"expected_login"`
			ExpectedHead   string `json:"expected_head"`
			ExpectedReview string `json:"expected_review"`
		}
		if !decode(w, r, &body) {
			return
		}
		if !body.Confirm {
			writeJSON(w, 400, map[string]string{"error": "confirm must be true"})
			return
		}
		config, cfgErr := cfg()
		if cfgErr != nil {
			writeError(w, cfgErr)
			return
		}
		draftID := r.PathValue("id")
		d := deps(config)
		ctx := r.Context()
		if body.ExpectedLogin != "" || body.ExpectedHead != "" || body.ExpectedReview != "" {
			// Bind the confirmation to this exact client, even if a new default
			// GitHub account is selected between the preview and the click.
			if d.GitHub == nil || body.ExpectedLogin == "" || body.ExpectedHead == "" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "incomplete publication identity"})
				return
			}
			var ok bool
			if ctx, ok = checkPublicationLogin(w, ctx, d.GitHub, body.ExpectedLogin); !ok {
				return
			}
			d.ReviewGuard = reviewGuard(body.ExpectedHead, body.ExpectedReview)
		}
		result, err := runner.Post(ctx, d, draftID, body.Drop, func(store.Draft, string) bool { return true })
		if draft, derr := book.LoadDraft(draftID); derr == nil {
			docChanged(draft)
		}
		writePostResult(w, result, err)
	})

	h.mux.HandleFunc("POST /api/drafts/{id}/discard", func(w http.ResponseWriter, r *http.Request) {
		draftID := r.PathValue("id")
		draft, err := book.LoadDraft(draftID)
		if err != nil {
			writeError(w, err)
			return
		}
		if err := book.DiscardDraft(draftID); err != nil {
			writeError(w, err)
			return
		}
		docChanged(draft)
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h.mux.HandleFunc("POST /api/drafts/{id}/reconcile", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IntentID      string  `json:"intent_id"`
			ExpectedLogin *string `json:"expected_login,omitempty"`
		}
		if !decode(w, r, &body) {
			return
		}
		config, cfgErr := cfg()
		if cfgErr != nil {
			writeError(w, cfgErr)
			return
		}
		draftID := r.PathValue("id")
		d := deps(config)
		ctx := r.Context()
		if body.ExpectedLogin != nil {
			var ok bool
			if ctx, ok = checkPublicationLogin(w, ctx, d.GitHub, *body.ExpectedLogin); !ok {
				return
			}
		}
		result, err := runner.Reconcile(ctx, d, draftID, body.IntentID)
		if draft, derr := book.LoadDraft(draftID); derr == nil {
			docChanged(draft)
		}
		writePostResult(w, result, err)
	})

	h.mux.HandleFunc("POST /api/watch/pause", func(w http.ResponseWriter, r *http.Request) {
		if err := eng.SetPaused(r.Context(), true); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h.mux.HandleFunc("POST /api/watch/resume", func(w http.ResponseWriter, r *http.Request) {
		if err := eng.SetPaused(r.Context(), false); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

	h.mux.HandleFunc("GET /api/config/effective", func(w http.ResponseWriter, r *http.Request) {
		config, err := cfg()
		if err != nil {
			writeError(w, err)
			return
		}
		settings, err := store.ExplainConfig(config, store.ExplainScope{RepoIndex: -1, PersonIndex: -1})
		if err != nil {
			writeError(w, err)
			return
		}
		var unknown []store.UnknownKey
		var notices []store.ConfigNotice
		if configFile.Raw != nil {
			if data, rerr := configFile.Raw(); rerr == nil {
				if keys, kerr := store.UnknownConfigKeys(data); kerr == nil {
					unknown = keys
				}
				if found, nerr := store.LegacyConfigNotices(data); nerr == nil {
					notices = found
				}
			}
		}
		if unknown == nil {
			unknown = []store.UnknownKey{}
		}
		if notices == nil {
			notices = []store.ConfigNotice{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "unknown_keys": unknown, "notices": notices})
	})

	h.mux.HandleFunc("GET /api/github/identity", func(w http.ResponseWriter, r *http.Request) {
		if cur := h.currentGitHub(); cur != nil {
			if login, err := cur.VerifyIdentity(r.Context()); err == nil && login != "" {
				writeJSON(w, http.StatusOK, map[string]string{"login": login})
				return
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not verify the service's GitHub identity"})
	})

	snapshotCfg := func(config store.Config, revision string) ConfigSnapshot {
		path, _ := store.ConfigPath()
		logs := ""
		if dir, err := store.CacheDir(); err == nil && dir != "" {
			logs = filepath.Join(dir, "logs")
		}
		return ConfigSnapshot{
			LogDir: logs,
			Config: config, Path: path, Revision: revision, ActiveGitHubUser: h.activeGitHubUser(), Issues: store.ConfigIssues(config), ActiveRevision: revision,
			RestartRequired: h.restartRequiredFor(config),
		}
	}
	loadSavedConfig := func(w http.ResponseWriter) (store.Config, bool) {
		config, _, err := configFile.Load()
		if err != nil {
			writeError(w, err)
			return store.Config{}, false
		}
		return config, true
	}

	h.mux.HandleFunc("GET /api/providers", func(w http.ResponseWriter, r *http.Request) {
		config, ok := loadSavedConfig(w)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"providers": providerStatuses(r.Context(), config)})
	})

	// A legacy default provider has an empty name. An empty path segment
	// would be redirected by ServeMux before reaching the handler.
	registerProvider := func(method, operation string, handler http.HandlerFunc) {
		h.mux.HandleFunc(method+" /api/providers/{name}/"+operation, handler)
		h.mux.HandleFunc(method+" /api/default-provider/"+operation, handler)
	}
	registerProvider("PUT", "key", func(w http.ResponseWriter, r *http.Request) {
		config, ok := loadSavedConfig(w)
		if !ok {
			return
		}
		name := r.PathValue("name")
		provider, found := configuredProvider(config, name)
		if !found {
			writeError(w, fmt.Errorf("%w: provider %s", errNotFound, name))
			return
		}
		var body struct {
			Key string `json:"key"`
		}
		if !decode(w, r, &body) {
			return
		}
		key := strings.TrimSpace(body.Key)
		if key == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "key must not be empty"})
			return
		}
		if err := secret.Set(provider.Name, key); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not store the API key in the OS credential store; configure api_key_env for this provider instead: " + llm.SanitizeErrorText(err.Error())})
			return
		}
		llm.ResetMagpieCache()
		writeJSON(w, http.StatusOK, providerStatusForConfig(provider))
	})

	registerProvider("DELETE", "key", func(w http.ResponseWriter, r *http.Request) {
		config, ok := loadSavedConfig(w)
		if !ok {
			return
		}
		name := r.PathValue("name")
		provider, found := configuredProvider(config, name)
		if !found {
			writeError(w, fmt.Errorf("%w: provider %s", errNotFound, name))
			return
		}
		if err := secret.Delete(provider.Name); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not delete the API key from the OS credential store: " + llm.SanitizeErrorText(err.Error())})
			return
		}
		llm.ResetMagpieCache()
		writeJSON(w, http.StatusOK, providerStatusForConfig(provider))
	})

	registerProvider("GET", "models", func(w http.ResponseWriter, r *http.Request) {
		config, ok := loadSavedConfig(w)
		if !ok {
			return
		}
		provider, err := resolveAPIProvider(r.Context(), config, r.PathValue("name"))
		if err != nil {
			writeError(w, err)
			return
		}
		models, err := llm.ListProviderModels(r.Context(), provider, r.URL.Query().Get("refresh") == "1")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": llm.SanitizeErrorText(err.Error())})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": models})
	})

	registerProvider("POST", "probe", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if !decode(w, r, &body) {
			return
		}
		if strings.TrimSpace(body.Model) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model must not be empty"})
			return
		}
		config, ok := loadSavedConfig(w)
		if !ok {
			return
		}
		provider, err := resolveAPIProvider(r.Context(), config, r.PathValue("name"))
		if err != nil {
			writeError(w, err)
			return
		}
		probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		results, selected, err := llm.Reprobe(probeCtx, provider, strings.TrimSpace(body.Model))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results, "selected": selected})
	})
	h.mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		var config store.Config
		var revision, active string
		var err error
		if configFile.LoadSnapshot != nil {
			config, revision, active, err = configFile.LoadSnapshot()
		} else {
			config, revision, err = configFile.Load()
			if err == nil {
				active = revision
			}
		}
		snapshot := snapshotCfg(config, revision)
		snapshot.ActiveRevision = active
		if revision != "" && errors.Is(err, store.ErrInvalidConfig) {
			writeJSON(w, http.StatusBadRequest, struct {
				ConfigSnapshot
				Error string `json:"error"`
			}{snapshot, llm.SanitizeErrorText(err.Error())})
			return
		}
		if err != nil {
			path, _ := store.ConfigPath()
			writeJSON(w, errorStatus(err), map[string]string{"error": llm.SanitizeErrorText(err.Error()), "path": path})
			return
		}
		writeJSON(w, 200, snapshot)
	})
	h.mux.HandleFunc("POST "+keyCleanupPath, h.providerCleanup.retry)
	h.mux.HandleFunc("PUT "+configSavePath, func(w http.ResponseWriter, r *http.Request) {
		var update configUpdate
		if !decode(w, r, &update) {
			return
		}
		if update.Config == nil {
			writeJSON(w, 400, map[string]string{"error": "config is required"})
			return
		}
		next := *update.Config
		for i := range next.Repos {
			next.Repos[i].Name = strings.TrimSpace(next.Repos[i].Name)
		}
		previous, _, loadErr := configFile.Load()
		if loadErr != nil && configFile.Raw != nil {
			if raw, rerr := configFile.Raw(); rerr == nil {
				var rawCfg store.Config
				if json.Unmarshal(raw, &rawCfg) == nil {
					previous = rawCfg
				}
			}
		}
		if issues := store.ValidateConfigDraft(next); len(issues) > 0 {
			writeConfigIssues(w, issues)
			return
		}
		if err := store.ValidateModelTransition(previous, next); err != nil {
			writeError(w, err)
			return
		}
		if (h.onGitHubChanged != nil || h.newGitHub != nil) && next.AnyAutoPostEnabled() {
			cur := h.currentGitHub()
			prevUser := strings.TrimSpace(previous.GitHub.User)
			if cur != nil {
				prevUser = strings.TrimSpace(cur.User)
			}
			nextUser := strings.TrimSpace(next.GitHub.User)
			if !strings.EqualFold(prevUser, nextUser) || (cur == nil && nextUser != "") {
				next.DisableAllAutoPost()
			}
		}
		revision, cleanup, err := h.providerCleanup.save(configFile, next, update.Revision)
		if err != nil {
			writeError(w, err)
			return
		}
		llm.ResetMagpieCache()
		h.tryApplyConfiguredGitHub(r.Context(), next.GitHub)
		eng.ConfigChanged()
		saved := snapshotCfg(next, revision)
		// During repair the prior file may not describe all providers from
		// the last good snapshot. Never attest to cleanup we cannot verify.
		if loadErr == nil || cleanup != nil && (len(cleanup.Failed) != 0 || len(cleanup.Check) != 0) {
			saved.KeyCleanup = cleanup
		}
		writeJSON(w, 200, saved)
	})

	h.mux.HandleFunc("GET /api/perf", func(w http.ResponseWriter, r *http.Request) {
		if h.sampler == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "perf sampling is not enabled on this service"})
			return
		}
		sample := h.sampler.Snapshot()
		if dir, err := store.StateDir(); err == nil {
			sample.DiskFree, sample.DiskTotal = diskSpace(dir)
		}
		writeJSON(w, 200, sample)
	})

	h.mux.HandleFunc("GET /api/metrics", func(w http.ResponseWriter, r *http.Request) {
		rawRange := r.URL.Query().Get("range")
		rangeName, since, until, ok := resolveMetricsWindow(rawRange, eng.Now())
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("invalid metrics range %q", rawRange)})
			return
		}
		snap := eng.Snapshot()
		docRaw, docExists, doc, docErr := readDoctorRaw()
		var docHash [32]byte
		if docExists {
			docHash = sha256.Sum256(docRaw)
		}
		if docErr == nil && rangeName == MetricsRangeAll {
			h.metricsCache.mu.Lock()
			if h.metricsCache.valid && h.metricsCache.version == snap.Version && h.metricsCache.doctorExists == docExists && h.metricsCache.doctorHash == docHash {
				resp := h.metricsCache.response
				h.metricsCache.mu.Unlock()
				resp.write(w, r)
				return
			}
			h.metricsCache.mu.Unlock()
		}

		var attempts []engine.AttemptView
		if rangeName == MetricsRangeAll {
			attempts = eng.Attempts("", 0)
		} else {
			attempts = eng.AttemptsInWindow(since, until)
		}
		computed := buildMetricsForWindow(attempts, snap, doc.Results, docErr, rangeName, since, until)
		if docErr == nil && rangeName == MetricsRangeAll && computed.RunningJobs == 0 {
			resp, err := newMetricsResponse(computed)
			if err != nil {
				writeError(w, err)
				return
			}
			h.metricsCache.mu.Lock()
			if !h.metricsCache.valid || snap.Version >= h.metricsCache.version {
				h.metricsCache.valid = true
				h.metricsCache.version = snap.Version
				h.metricsCache.doctorExists = docExists
				h.metricsCache.doctorHash = docHash
				h.metricsCache.response = resp
			}
			h.metricsCache.mu.Unlock()
			resp.write(w, r)
			return
		}
		writeJSON(w, 200, computed)
	})
	return h
}

func hasRecentFailedAttempt(pv engine.PRView, book *state.Book, now time.Time) bool {
	if pv.State == "closed" || pv.Reason == policy.ReasonClosed {
		return false
	}
	if pv.Last == nil || pv.Last.FinishedAt.IsZero() || now.Sub(pv.Last.FinishedAt) >= 7*24*time.Hour {
		return false
	}
	if pv.Head != "" && pv.Last.Head != "" && !strings.EqualFold(pv.Last.Head, pv.Head) {
		return false
	}
	if pv.Last.Outcome == state.OutcomeFailed || pv.Last.Outcome == state.OutcomeTimedOut {
		return true
	}
	if pv.Last.Publish != nil && pv.Last.Publish.Status == "failed" {
		if book != nil && pv.Last.DraftID != "" {
			if draft, err := book.LoadDraft(pv.Last.DraftID); err == nil {
				if (draft.Status == store.DraftPosted && draft.PublishIntent == nil) || draft.Status == store.DraftDiscarded {
					return false
				}
			}
		}
		return true
	}
	return false
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	out := *t
	return &out
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, port, _ := net.SplitHostPort(h.addr)
	if port == "" || (r.Host != "127.0.0.1:"+port && !strings.EqualFold(r.Host, "localhost:"+port)) {
		writeJSON(w, 403, map[string]string{"error": "forbidden host"})
		return
	}
	auth := r.Header.Get("Authorization")
	if h.token == "" || !strings.HasPrefix(auth, "Bearer ") || subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(h.token)) != 1 {
		writeJSON(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	if h.handoff.begin != nil && !(r.Method == http.MethodPost && (r.URL.Path == handoffPath || r.URL.Path == stopPath)) {
		// Even a GET can persist config migrations. Only the live stream
		// may stay open across the switch; it reads from the tracker alone.
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		_, pattern := h.mux.Handler(r)
		if pattern != "GET /api/live/workers/{id}/stream" && pattern != assistantStreamPattern {
			h.handoff.writes.RLock()
			defer h.handoff.writes.RUnlock()
		}
		if h.handoff.accepted.Load() && !(read && (r.URL.Path == "/api/status" || r.URL.Path == "/api/alerts")) {
			if h.handoff.stopping {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "service is stopping", "code": DaemonStopping})
				return
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "service is restarting", "code": "restarting"})
			return
		}
	}
	h.mux.ServeHTTP(w, r.WithContext(gh.WithReadClass(r.Context(), gh.ReadInteractive)))
}

type serveInfo struct {
	Addr    string `json:"addr"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
	Token   string `json:"token"`
}

func randomToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func Listen(ctx context.Context, handler *Handler, addr string) (string, func(), error) {
	dir, err := store.StateDir()
	if err != nil {
		return "", nil, err
	}
	return ListenIn(ctx, handler, addr, dir)
}

func ListenIn(ctx context.Context, handler *Handler, addr, stateDir string) (string, func(), error) {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	actual := listener.Addr().String()
	token, err := randomToken()
	if err != nil {
		_ = listener.Close()
		return "", nil, err
	}
	handler.token = token
	if handler.handoff.begin != nil {
		// Public generation identifier, independent of the API credential.
		id, err := randomToken()
		if err != nil {
			_ = listener.Close()
			return "", nil, err
		}
		handler.handoff.id = id[:32]
	}
	handler.addr = actual
	dir := stateDir
	if dir == "" {
		resolved, err := store.StateDir()
		if err != nil {
			_ = listener.Close()
			return "", nil, err
		}
		dir = resolved
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		_ = listener.Close()
		return "", nil, err
	}
	infoPath := filepath.Join(dir, "serve.json")
	data, _ := json.Marshal(serveInfo{Addr: actual, PID: os.Getpid(), Version: buildVersion, Token: token})
	tmp, err := os.CreateTemp(dir, "serve-*.json")
	if err != nil {
		_ = listener.Close()
		return "", nil, err
	}
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		_ = listener.Close()
		return "", nil, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		_ = listener.Close()
		return "", nil, err
	}
	if err := state.RenameFile(tmp.Name(), infoPath); err != nil {
		_ = os.Remove(tmp.Name())
		_ = listener.Close()
		return "", nil, err
	}
	server := &http.Server{Handler: handler}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = server.Serve(listener)
	}()
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				_ = server.Close()
			}
			<-serveDone
			_ = os.Remove(infoPath)
		})
	}
	stopCancel := context.AfterFunc(ctx, shutdown)
	stop := func() {
		stopCancel()
		shutdown()
	}
	return actual, stop, nil
}
