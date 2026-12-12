package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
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
	etag         string
	metrics      Metrics
}

type RepoInfo interface {
	RepoAccess() []gh.RepoAccess
	CanWriteReview(owner, repo string) error
	WriteReviewAvailable(owner, repo string) bool
	WatchedRepoNames(cfg store.Config) []string
	Health() watch.Health
}

type Backend struct {
	Engine     *engine.Engine
	Watcher    RepoInfo
	GitHub     *gh.Client
	Config     func() (store.Config, error)
	ConfigFile *ConfigFile
	Sampler    *perf.Sampler
}

type Handler struct {
	mux          *http.ServeMux
	token        string
	addr         string
	engine       *engine.Engine
	watcher      RepoInfo
	github       *gh.Client
	cfg          func() (store.Config, error)
	metricsCache metricsCacheState
	sampler      *perf.Sampler
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(value)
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
	Posting bool `json:"posting"`
}

func draftForAPI(draft store.Draft) draftResponse {
	return draftResponse{Draft: draft, Posting: draft.Posting}
}

func (d draftResponse) toDraft() store.Draft {
	draft := d.Draft
	draft.Posting = d.Posting
	return draft
}

func errorStatus(err error) int {
	var pendingPublish *store.PublishPendingError
	switch {
	case errors.Is(err, runner.ErrUsage), errors.Is(err, store.ErrInvalidDraftID), errors.Is(err, store.ErrInvalidConfig), errors.Is(err, llm.ErrMissingAPIKey):
		return 400
	case errors.Is(err, store.ErrDraftNotFound), errors.Is(err, errNotFound):
		return 404
	case errors.Is(err, runner.ErrRefused),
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

func cloneMetrics(m Metrics) Metrics {
	out := m
	out.ByModel = append([]ModelMetrics(nil), m.ByModel...)
	out.ByRepo = append([]RepoMetrics(nil), m.ByRepo...)
	out.Recent = append([]RunMetric(nil), m.Recent...)
	out.Doctor = append([]store.DoctorResult(nil), m.Doctor...)
	return out
}

type ConfigFile struct {
	Load func() (store.Config, string, error)
	Save func(store.Config, string) (string, error)
	Raw  func() ([]byte, error)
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

func sameRepoConfigSlot(a, b store.RepoConfig) bool {
	if a.Name != "" && b.Name != "" && strings.EqualFold(a.Name, b.Name) {
		return true
	}
	return a.Path != "" && b.Path != "" && filepath.Clean(a.Path) == filepath.Clean(b.Path)
}

func validateChangedModelSelections(previous, next store.Config) error {
	validate := func(slot, before, after string) error {
		if after == "" || after == before {
			return nil
		}
		if err := llm.ValidateModelSelection(next, after); err != nil {
			return fmt.Errorf("%w: %s: %w", store.ErrInvalidConfig, slot, err)
		}
		return nil
	}
	if err := validate("model", previous.Model, next.Model); err != nil {
		return err
	}
	for i := range next.Repos {
		before := ""
		if i < len(previous.Repos) {
			before = previous.Repos[i].Model
		}
		if next.Repos[i].Model != before {
			for _, old := range previous.Repos {
				if sameRepoConfigSlot(old, next.Repos[i]) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("repos[%d].model", i), before, next.Repos[i].Model); err != nil {
			return err
		}
	}
	for i := range next.People {
		before := ""
		if i < len(previous.People) {
			before = previous.People[i].Model
		}
		if next.People[i].Model != before {
			for _, old := range previous.People {
				if strings.EqualFold(old.Login, next.People[i].Login) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("people[%d].model", i), before, next.People[i].Model); err != nil {
			return err
		}
	}
	for name, pool := range next.Pools {
		prevPool, existed := previous.Pools[name]
		for j, member := range pool.Models {
			before := ""
			if existed && j < len(prevPool.Models) {
				before = prevPool.Models[j]
			} else if existed && slices.Contains(prevPool.Models, member) {
				before = member
			}
			if err := validate(fmt.Sprintf("pools[%q].models[%d]", name, j), before, member); err != nil {
				return err
			}
		}
	}
	for i := range next.Routes {
		before := ""
		if i < len(previous.Routes) {
			before = previous.Routes[i].Model
		}
		if next.Routes[i].Model != before && next.Routes[i].Name != "" {
			for _, old := range previous.Routes {
				if strings.EqualFold(old.Name, next.Routes[i].Name) {
					before = old.Model
					break
				}
			}
		}
		if err := validate(fmt.Sprintf("routes[%d].model", i), before, next.Routes[i].Model); err != nil {
			return err
		}
	}
	return nil
}

func deleteRemovedProviderKeys(previous, next store.Config) {
	kept := make(map[string]bool, len(next.Providers))
	for _, provider := range next.Providers {
		kept[provider.Name] = true
	}
	for _, provider := range previous.Providers {
		if !kept[provider.Name] {
			_ = secret.Delete(provider.Name)
		}
	}
}

func readConfigFile() ([]byte, error) {
	path, err := store.ConfigPath()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func NewServer(b Backend) *Handler {
	configFile := b.ConfigFile
	if configFile == nil {
		configFile = &ConfigFile{Load: store.LoadConfigRevision, Save: store.SaveConfigAtRevision, Raw: readConfigFile}
	}
	eng := b.Engine
	cfg := b.Config
	if cfg == nil {
		cfg = store.LoadConfig
	}
	h := &Handler{mux: http.NewServeMux(), engine: eng, watcher: b.Watcher, github: b.GitHub, cfg: cfg, sampler: b.Sampler}

	h.mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		snap := eng.Snapshot()
		settings := store.WatchSettings{PerHour: 3, PerDay: 20}
		language := "zh"
		var watchedRepos []string
		if cfg != nil {
			if config, err := cfg(); err == nil {
				if h.watcher != nil {
					watchedRepos = h.watcher.WatchedRepoNames(config)
				}
				if config.Language != "" {
					language = config.Language
				}
				if resolved, err := store.ResolveWatch(config); err == nil {
					settings = resolved
				}
			}
		}
		now := time.Now()
		status := Status{
			Version:       buildVersion,
			APIVersion:    APIVersion,
			FormatVersion: state.FormatVersion,
			Paused:        snap.Paused,
			Language:      language,
			Readiness:     snap.Readiness,
			WatchedRepos:  watchedRepos,
			Concurrency:   snap.Concurrency,
			Running:       snap.Running,
		}
		if !snap.BreakerOpenUntil.IsZero() && snap.BreakerOpenUntil.After(now) {
			until := snap.BreakerOpenUntil
			status.BreakerOpenUntil = &until
		}
		attempts := eng.Attempts("", 0)
		counts := map[string]int{}
		publish := map[string]int{}
		var watchHour, watchDay int
		for _, a := range attempts {
			if a.Outcome == "" {
				counts["running"]++
			} else {
				counts[a.Outcome]++
			}
			if a.Publish != nil {
				publish[a.Publish.Status]++
			}
			if a.Trigger == policy.TriggerWatch {
				if now.Sub(a.StartedAt) < time.Hour {
					watchHour++
				}
				if now.Sub(a.StartedAt) < 24*time.Hour {
					watchDay++
				}
			}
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
		if h.watcher != nil {
			wh := h.watcher.Health()
			health := DaemonHealth{
				Readiness:            snap.Readiness,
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
			status.RepoAccess = h.watcher.RepoAccess()
		}
		writeJSON(w, 200, status)
	})

	h.mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		snap := eng.Snapshot()
		book := eng.Book()
		if checkETagMatch(w, r, fmt.Sprintf(`"p-%d-%s"`, snap.Version, book.DraftsVersion())) {
			return
		}
		now := time.Now()
		pulls := []engine.PRView{}
		for _, pv := range snap.PRs {
			if pv.State == "closed" {
				if pv.Running != nil || book.HasOpenDraft(pv.Key) {
					pulls = append(pulls, *pv)
				}
				continue
			}
			if pv.State == "open" || pv.Request != nil || pv.Running != nil || book.HasOpenDraft(pv.Key) || hasRecentFailedAttempt(*pv, book, now) {
				pulls = append(pulls, *pv)
			}
		}
		writeJSON(w, 200, map[string]any{"pulls": pulls})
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
				writeJSON(w, 200, map[string]any{"pull": *pv})
				return
			}
		}
		writeError(w, fmt.Errorf("%w: %s", errNotFound, key))
	})

	h.mux.HandleFunc("POST /api/reviews", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PR        string `json:"pr"`
			Model     string `json:"model"`
			Effort    string `json:"effort"`
			Plan      string `json:"plan"`
			Timeout   string `json:"timeout"`
			Full      bool   `json:"full"`
			Fresh     bool   `json:"fresh"`
			Intensity string `json:"intensity"`
			Via       string `json:"via"`
		}
		if !decode(w, r, &body) {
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
		req := runner.PRRequest{Owner: owner, Repo: repo, Number: number, Model: body.Model, Effort: body.Effort, Plan: body.Plan, Timeout: body.Timeout, Full: body.Full, Fresh: body.Fresh, Intensity: body.Intensity}
		if err := runner.ValidatePRRequest(config, req); err != nil {
			writeError(w, err)
			return
		}
		via := body.Via
		if via == "" {
			via = "api"
		}
		key := state.NewPRKey(owner, repo, number)
		knownClosed := false
		for _, pv := range eng.Snapshot().PRs {
			if pv.Key == key {
				knownClosed = pv.State == "closed"
				break
			}
		}
		if knownClosed && h.github != nil {
			prCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			livePR, prErr := h.github.GetPR(prCtx, owner, repo, number)
			cancel()
			if prErr == nil {
				if livePR.State == "open" {
					_ = eng.ObservePull(r.Context(), key, gh.Pull{
						Number:            livePR.Number,
						Title:             livePR.Title,
						Author:            livePR.Author,
						AuthorAssociation: livePR.AuthorAssociation,
						State:             livePR.State,
						HTMLURL:           livePR.HTMLURL,
						HeadSHA:           livePR.HeadSHA,
						BaseRef:           livePR.BaseRef,
						Draft:             livePR.Draft,
						Locked:            livePR.Locked,
					})
				} else {
					writeError(w, fmt.Errorf("%w: PR %s/%s#%d is %s; only open PRs can be reviewed", runner.ErrRefused, owner, repo, number, livePR.State))
					return
				}
			} else {
				var apiErr *gh.APIError
				if errors.As(prErr, &apiErr) && (apiErr.Status == 404 || apiErr.Status == 410) {
					writeError(w, fmt.Errorf("%w: PR %s/%s#%d not found on GitHub (HTTP %d)", runner.ErrRefused, owner, repo, number, apiErr.Status))
					return
				}
			}
		}
		params := state.ReviewParams{Model: body.Model, Effort: body.Effort, Plan: body.Plan, Timeout: body.Timeout, Full: body.Full, Fresh: body.Fresh, Intensity: body.Intensity}
		id, err := eng.Request(r.Context(), key, params, via)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"pr": key.String(), "attempt_id": id})
	})

	h.mux.HandleFunc("POST /api/reviews/cancel", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PR string `json:"pr"`
		}
		if !decode(w, r, &body) {
			return
		}
		owner, repo, number, err := gh.ParseRef(body.PR)
		if err != nil {
			writeError(w, fmt.Errorf("%w: %v", runner.ErrUsage, err))
			return
		}
		if err := eng.Cancel(r.Context(), state.NewPRKey(owner, repo, number)); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})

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
		out := runner.Deps{Config: config, Ledger: book, GitHub: h.github}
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
		if pendingOnly {
			if checkETagMatch(w, r, fmt.Sprintf(`"pending-drafts-%s-%d-%d-%s"`, book.DraftsVersion(), limit, beforeCreated, beforeID)) {
				return
			}
			summaries, total, next := book.ListPendingDraftSummaries(limit, beforeCreated, beforeID)
			if summaries == nil {
				summaries = []store.DraftSummary{}
			}
			writeJSON(w, 200, PendingDraftPage{Drafts: summaries, Total: total, NextBefore: next})
			return
		}
		if checkETagMatch(w, r, fmt.Sprintf(`"d-%s-%d-%d-%s"`, book.DraftsVersion(), limit, beforeCreated, beforeID)) {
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
		preview, err := runner.PreviewDraft(book, draft, drop)
		if err != nil {
			writeError(w, err)
			return
		}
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
		review, err := runner.PreviewDraftReview(book, draft, drop)
		if err != nil {
			writeError(w, err)
			return
		}
		comments := review.Comments
		if comments == nil {
			comments = []gh.ReviewComment{}
		}
		writeJSON(w, 200, map[string]any{"owner": draft.Owner, "repo": draft.Repo, "number": draft.Number, "head_sha": review.CommitID, "body": review.Body, "comments": comments})
	})

	h.mux.HandleFunc("POST /api/drafts/{id}/post", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Drop    []string
			Confirm bool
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
		result, err := runner.Post(r.Context(), deps(config), draftID, body.Drop, func(store.Draft, string) bool { return true })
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
			IntentID string `json:"intent_id"`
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
		result, err := runner.Reconcile(r.Context(), deps(config), draftID, body.IntentID)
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
		if configFile.Raw != nil {
			if data, rerr := configFile.Raw(); rerr == nil {
				if keys, kerr := store.UnknownConfigKeys(data); kerr == nil {
					unknown = keys
				}
			}
		}
		if unknown == nil {
			unknown = []store.UnknownKey{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"settings": settings, "unknown_keys": unknown})
	})

	h.mux.HandleFunc("GET /api/github/identity", func(w http.ResponseWriter, r *http.Request) {
		if h.github != nil {
			if login, err := h.github.VerifyIdentity(r.Context()); err == nil && login != "" {
				writeJSON(w, http.StatusOK, map[string]string{"login": login})
				return
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not verify the service's GitHub identity"})
	})

	activeGitHubUser := ""
	if h.github != nil {
		activeGitHubUser = h.github.User
	}
	snapshotCfg := func(config store.Config, revision string) ConfigSnapshot {
		path, _ := store.ConfigPath()
		return ConfigSnapshot{
			Config: config, Path: path, Revision: revision, ActiveGitHubUser: activeGitHubUser,
			RestartRequired: !strings.EqualFold(strings.TrimSpace(config.GitHub.User), activeGitHubUser),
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

	h.mux.HandleFunc("PUT /api/providers/{name}/key", func(w http.ResponseWriter, r *http.Request) {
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

	h.mux.HandleFunc("DELETE /api/providers/{name}/key", func(w http.ResponseWriter, r *http.Request) {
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

	h.mux.HandleFunc("GET /api/providers/{name}/models", func(w http.ResponseWriter, r *http.Request) {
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

	h.mux.HandleFunc("POST /api/providers/{name}/probe", func(w http.ResponseWriter, r *http.Request) {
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
		config, revision, err := configFile.Load()
		if revision != "" && errors.Is(err, store.ErrInvalidConfig) {
			writeJSON(w, http.StatusBadRequest, struct {
				ConfigSnapshot
				Error string `json:"error"`
			}{snapshotCfg(config, revision), llm.SanitizeErrorText(err.Error())})
			return
		}
		if err != nil {
			path, _ := store.ConfigPath()
			writeJSON(w, errorStatus(err), map[string]string{"error": llm.SanitizeErrorText(err.Error()), "path": path})
			return
		}
		writeJSON(w, 200, snapshotCfg(config, revision))
	})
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
			next.Repos[i].Path = strings.TrimSpace(next.Repos[i].Path)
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
		if err := validateChangedModelSelections(previous, next); err != nil {
			writeError(w, err)
			return
		}
		revision, err := configFile.Save(next, update.Revision)
		if err != nil {
			writeError(w, err)
			return
		}
		deleteRemovedProviderKeys(previous, next)
		llm.ResetMagpieCache()
		eng.ConfigChanged()
		writeJSON(w, 200, snapshotCfg(next, revision))
	})

	h.mux.HandleFunc("GET /api/perf", func(w http.ResponseWriter, r *http.Request) {
		if h.sampler == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "perf sampling is not enabled on this service"})
			return
		}
		writeJSON(w, 200, h.sampler.Snapshot())
	})

	h.mux.HandleFunc("GET /api/metrics", func(w http.ResponseWriter, r *http.Request) {
		snap := eng.Snapshot()
		docRaw, docExists, doc, docErr := readDoctorRaw()
		var docHash [32]byte
		if docExists {
			docHash = sha256.Sum256(docRaw)
		}
		if docErr == nil {
			h.metricsCache.mu.Lock()
			if h.metricsCache.valid && h.metricsCache.version == snap.Version && h.metricsCache.doctorExists == docExists && h.metricsCache.doctorHash == docHash {
				etag := h.metricsCache.etag
				cached := cloneMetrics(h.metricsCache.metrics)
				h.metricsCache.mu.Unlock()
				if checkETagMatch(w, r, etag) {
					return
				}
				writeJSON(w, 200, cached)
				return
			}
			h.metricsCache.mu.Unlock()
		}

		computed := buildMetrics(eng.Attempts("", 0), snap, doc.Results, docErr)
		if docErr == nil && computed.RunningJobs == 0 {
			etag := fmt.Sprintf(`"m-%d-%x"`, snap.Version, docHash[:8])
			h.metricsCache.mu.Lock()
			if !h.metricsCache.valid || snap.Version >= h.metricsCache.version {
				h.metricsCache.valid = true
				h.metricsCache.version = snap.Version
				h.metricsCache.doctorExists = docExists
				h.metricsCache.doctorHash = docHash
				h.metricsCache.etag = etag
				h.metricsCache.metrics = cloneMetrics(computed)
			}
			h.metricsCache.mu.Unlock()
			if checkETagMatch(w, r, etag) {
				return
			}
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
	h.mux.ServeHTTP(w, r)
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
