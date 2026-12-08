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
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

var ErrNotRunning = errors.New("margo serve is not running")

const readTimeout = 3 * time.Second

const configSavePath = "/api/config/v2"

type metricsCacheState struct {
	mu           sync.Mutex
	valid        bool
	jobsVersion  string
	doctorHash   [32]byte
	doctorExists bool
	etag         string
	metrics      Metrics
}

type Handler struct {
	mux          *http.ServeMux
	token        string
	addr         string
	health       func() DaemonHealth
	wakeMu       sync.RWMutex
	wakeFn       func()
	metricsCache metricsCacheState

	repoAccess     func() []gh.RepoAccess
	canWriteReview func(owner, repo string) error
	watchedRepos   func(store.Config) []string
	sampler        *perf.Sampler
}

func (h *Handler) SetWatchedRepos(names func(store.Config) []string) {
	h.watchedRepos = names
}

// SetRepoAccess connects repository diagnostics and write protection before serving.
func (h *Handler) SetRepoAccess(status func() []gh.RepoAccess, canWriteReview func(owner, repo string) error) {
	h.repoAccess = status
	h.canWriteReview = canWriteReview
}

// SetHealth registers the status snapshot provider before the handler is served.
func (h *Handler) SetHealth(snapshot func() DaemonHealth) {
	h.health = snapshot
}

// SetSampler connects the local-resource sampler serving GET /api/perf.
func (h *Handler) SetSampler(sampler *perf.Sampler) {
	h.sampler = sampler
}

// SetWake registers a non-blocking callback invoked after API mutations
// (enqueue, retry, resume) so the service worker wakes immediately instead of
// waiting for the next worker tick.
func (h *Handler) SetWake(fn func()) {
	h.wakeMu.Lock()
	h.wakeFn = fn
	h.wakeMu.Unlock()
}

func (h *Handler) triggerWake() {
	h.wakeMu.RLock()
	fn := h.wakeFn
	h.wakeMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func checkETagMatch(w http.ResponseWriter, r *http.Request, etag string) bool {
	if etag == "" {
		return false
	}
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

func writeError(w http.ResponseWriter, err error) {
	writeJSON(w, errorStatus(err), map[string]string{"error": err.Error()})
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
		}{result, err.Error()})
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
	d.Draft.Posting = d.Posting
	return d.Draft
}

func errorStatus(err error) int {
	switch {
	case errors.Is(err, runner.ErrUsage) || errors.Is(err, store.ErrInvalidDraftID) || errors.Is(err, store.ErrInvalidConfig):
		return http.StatusBadRequest
	case errors.Is(err, store.ErrDraftNotFound) || errors.Is(err, store.ErrJobNotFound):
		return http.StatusNotFound
	case errors.Is(err, runner.ErrRefused) || errors.Is(err, store.ErrDraftBusy) || errors.Is(err, store.ErrDraftNotOpen) || errors.Is(err, store.ErrDraftPosted) || errors.Is(err, store.ErrJobNotRetryable) || errors.Is(err, store.ErrJobNotDiscardable) || errors.Is(err, store.ErrConfigConflict):
		return http.StatusConflict
	case errors.Is(err, store.ErrPublishPending):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON: " + err.Error()})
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
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, store.DoctorState{}, nil
	}
	if err != nil {
		return nil, false, store.DoctorState{}, err
	}
	var st store.DoctorState
	if err := json.Unmarshal(data, &st); err != nil {
		return data, true, store.DoctorState{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return data, true, st, nil
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneJobs(in []store.Job) []store.Job {
	if in == nil {
		return nil
	}
	out := make([]store.Job, len(in))
	for i, j := range in {
		j.StageChangedAt = cloneTimePtr(j.StageChangedAt)
		j.NotBefore = cloneTimePtr(j.NotBefore)
		j.HeartbeatAt = cloneTimePtr(j.HeartbeatAt)
		j.StartedAt = cloneTimePtr(j.StartedAt)
		j.FinishedAt = cloneTimePtr(j.FinishedAt)
		if j.PublishWarnings != nil {
			j.PublishWarnings = append([]string(nil), j.PublishWarnings...)
		}
		out[i] = j
	}
	return out
}

func clonePulls(in []store.Pull) []store.Pull {
	if in == nil {
		return nil
	}
	out := make([]store.Pull, len(in))
	for i, p := range in {
		p.HeadSeenAt = cloneTimePtr(p.HeadSeenAt)
		p.UpdatedAt = cloneTimePtr(p.UpdatedAt)
		out[i] = p
	}
	return out
}

func cloneDrafts(in []store.Draft) []store.Draft {
	if in == nil {
		return nil
	}
	out := make([]store.Draft, len(in))
	for i, d := range in {
		if d.Findings != nil {
			findings := make([]finding.Finding, len(d.Findings))
			for k, f := range d.Findings {
				if f.Evidence != nil {
					f.Evidence = append([]finding.Ref(nil), f.Evidence...)
				}
				findings[k] = f
			}
			d.Findings = findings
		}
		if d.Excluded != nil {
			d.Excluded = append([]store.DraftExcluded(nil), d.Excluded...)
		}
		if d.IncompleteDirections != nil {
			d.IncompleteDirections = append([]string(nil), d.IncompleteDirections...)
		}
		if d.Rechecks != nil {
			d.Rechecks = append([]finding.Recheck(nil), d.Rechecks...)
		}
		d.RetryDrops = slices.Clone(d.RetryDrops)
		if d.Posted != nil {
			posted := *d.Posted
			if posted.Dropped != nil {
				posted.Dropped = append([]string(nil), posted.Dropped...)
			}
			posted.Rechecks = slices.Clone(posted.Rechecks)
			posted.RecheckCommentIDs = maps.Clone(posted.RecheckCommentIDs)
			d.Posted = &posted
		}
		if d.PublishIntent != nil {
			intent := *d.PublishIntent
			intent.Dropped = slices.Clone(intent.Dropped)
			intent.Rechecks = slices.Clone(intent.Rechecks)
			intent.RecheckCommentIDs = maps.Clone(intent.RecheckCommentIDs)
			intent.ResolutionCommentIDs = maps.Clone(intent.ResolutionCommentIDs)
			d.PublishIntent = &intent
		}
		out[i] = d
	}
	return out
}

func cloneMetrics(m Metrics) Metrics {
	out := m
	out.ByModel = append([]ModelMetrics(nil), m.ByModel...)
	out.ByRepo = append([]RepoMetrics(nil), m.ByRepo...)
	out.Recent = append([]RunMetric(nil), m.Recent...)
	for i := range out.Recent {
		if out.Recent[i].Perf != nil {
			perf := *out.Recent[i].Perf
			out.Recent[i].Perf = &perf
		}
	}
	out.Doctor = append([]store.DoctorResult(nil), m.Doctor...)
	return out
}

type ConfigFile struct {
	Load func() (store.Config, string, error)
	Save func(store.Config, string) (string, error)
	// Raw returns the on-disk config bytes for unknown-key checks; nil skips them.
	Raw func() ([]byte, error)
}

func readConfigFile() ([]byte, error) {
	path, err := store.ConfigPath()
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func NewServer(db *store.DB, github *gh.Client, cfg func() (store.Config, error), configFile *ConfigFile) *Handler {
	if configFile == nil {
		configFile = &ConfigFile{Load: store.LoadConfigRevision, Save: store.SaveConfigAtRevision, Raw: readConfigFile}
	}
	h := &Handler{mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		schemaVersion, err := db.CurrentSchemaVersion()
		if err != nil {
			writeError(w, err)
			return
		}
		counts, publishCounts, watchHour, watchDay, err := db.JobStatusSummary(time.Now())
		if err != nil {
			writeError(w, err)
			return
		}
		settings := store.WatchSettings{PerHour: 3, PerDay: 20}
		language := "zh"
		var watchedRepos []string
		if cfg != nil {
			if config, err := cfg(); err == nil {
				if h.watchedRepos != nil {
					watchedRepos = h.watchedRepos(config)
				}
				if config.Language != "" {
					language = config.Language
				}
				if resolved, err := store.ResolveWatch(config); err == nil {
					settings = resolved
				}
			}
		}
		status := Status{Version: buildVersion, SchemaVersion: schemaVersion, Paused: db.Paused(), Language: language, Jobs: counts, Publish: publishCounts, WatchedRepos: watchedRepos}
		if h.health != nil {
			health := h.health()
			health.DiscoveryPaused = status.Paused
			status.Health = &health
		}
		if h.repoAccess != nil {
			status.RepoAccess = h.repoAccess()
		}
		status.Watch.Hour = watchHour
		status.Watch.HourLimit = settings.PerHour
		status.Watch.Day = watchDay
		status.Watch.DayLimit = settings.PerDay
		writeJSON(w, 200, status)
	})
	h.mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		limit := 200
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed < 0 {
				writeError(w, fmt.Errorf("%w: invalid limit %q", runner.ErrUsage, rawLimit))
				return
			}
			limit = parsed
		}
		if limit > 1000 {
			limit = 1000
		}
		var before int64
		if rawBefore := r.URL.Query().Get("before"); rawBefore != "" {
			parsed, err := strconv.ParseInt(rawBefore, 10, 64)
			if err != nil || parsed < 0 {
				writeError(w, fmt.Errorf("%w: invalid before %q", runner.ErrUsage, rawBefore))
				return
			}
			before = parsed
		}
		if ver, ok := db.TableVersion("jobs_version"); ok {
			if checkETagMatch(w, r, fmt.Sprintf(`"j-%s-%d-%d"`, ver, limit, before)) {
				return
			}
		}
		jobs, err := db.ListJobsBefore(int64(limit), before)
		if jobs == nil {
			jobs = []store.Job{}
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"jobs": jobs})
	})
	h.mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		job, err := db.GetJob(id)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"job": job})
	})
	h.mux.HandleFunc("POST /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PR        string `json:"pr"`
			Model     string `json:"model"`
			Effort    string `json:"effort"`
			Plan      string `json:"plan"`
			Timeout   string `json:"timeout"`
			Full      bool   `json:"full"`
			Intensity string `json:"intensity"`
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
		req := runner.PRRequest{Owner: owner, Repo: repo, Number: number, Model: body.Model, Effort: body.Effort, Plan: body.Plan, Timeout: body.Timeout, Full: body.Full, Intensity: body.Intensity}
		if err := runner.ValidatePRRequest(config, req); err != nil {
			writeError(w, err)
			return
		}
		request, _ := json.Marshal(map[string]any{"model": body.Model, "effort": body.Effort, "plan": body.Plan, "timeout": body.Timeout, "full": body.Full, "intensity": body.Intensity})
		// Preempt any stale running service job for this PR so manual enqueue takes over promptly.
		_ = db.RequestCancel(owner+"/"+repo, number, store.CancelStop)
		id, err := db.EnqueueJob(store.JobKindQueued, owner+"/"+repo, number, "", string(request))
		if err != nil {
			writeError(w, err)
			return
		}
		h.triggerWake()
		writeJSON(w, 200, map[string]int64{"job_id": id})
	})
	h.mux.HandleFunc("POST /api/jobs/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err := db.RetryJob(id); err != nil {
			writeError(w, err)
			return
		}
		h.triggerWake()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h.mux.HandleFunc("POST /api/jobs/{id}/discard", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err := db.DiscardJob(id); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h.mux.HandleFunc("GET /api/pulls", func(w http.ResponseWriter, r *http.Request) {
		if ver, ok := db.TableVersion("pulls_version"); ok {
			if checkETagMatch(w, r, fmt.Sprintf(`"p-%s"`, ver)) {
				return
			}
		}
		pulls, err := db.OpenTrackedPulls()
		if err != nil {
			writeError(w, err)
			return
		}
		if pulls == nil {
			pulls = []store.Pull{}
		}
		writeJSON(w, 200, map[string]any{"pulls": pulls})
	})
	h.mux.HandleFunc("GET /api/drafts", func(w http.ResponseWriter, r *http.Request) {
		limit := 200
		if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed < 0 {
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
			if err != nil || parsed < 0 {
				writeError(w, fmt.Errorf("%w: invalid before %q", runner.ErrUsage, rawBefore))
				return
			}
			beforeCreated = parsed
			beforeID = cursorParts[1]
		}
		if ver, ok := db.DraftsVersion(); ok {
			if checkETagMatch(w, r, fmt.Sprintf(`"d-%s-%d-%d-%s"`, ver, limit, beforeCreated, beforeID)) {
				return
			}
		}
		summaries, err := db.ListDraftSummaries(limit, beforeCreated, beforeID)
		if summaries == nil {
			summaries = []store.DraftSummary{}
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"drafts": summaries})
	})
	h.mux.HandleFunc("GET /api/drafts/{id}", func(w http.ResponseWriter, r *http.Request) {
		draft, err := db.LoadDraft(r.PathValue("id"))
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
		preview, err := runner.PreviewDraft(db, draft, drop)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"draft": draftForAPI(draft), "preview": preview})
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
		result, err := runner.Post(r.Context(), runner.Deps{Config: config, Ledger: db, GitHub: github, CanWriteReview: h.canWriteReview}, r.PathValue("id"), body.Drop, func(store.Draft, string) bool { return true })
		writePostResult(w, result, err)
	})
	h.mux.HandleFunc("POST /api/drafts/{id}/discard", func(w http.ResponseWriter, r *http.Request) {
		if err := db.DiscardDraft(r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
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
		result, err := runner.Reconcile(r.Context(), runner.Deps{Config: config, Ledger: db, GitHub: github, CanWriteReview: h.canWriteReview}, r.PathValue("id"), body.IntentID)
		writePostResult(w, result, err)
	})
	h.mux.HandleFunc("POST /api/watch/pause", func(w http.ResponseWriter, r *http.Request) {
		if err := db.SetPaused(true); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h.mux.HandleFunc("POST /api/watch/resume", func(w http.ResponseWriter, r *http.Request) {
		if err := db.SetPaused(false); err != nil {
			writeError(w, err)
			return
		}
		h.triggerWake()
		writeJSON(w, 200, map[string]bool{"ok": true})
	})
	h.mux.HandleFunc("GET /api/config/effective", func(w http.ResponseWriter, r *http.Request) {
		cfg, err := cfg()
		if err != nil {
			writeError(w, err)
			return
		}
		settings, err := store.ExplainConfig(cfg, store.ExplainScope{RepoIndex: -1, PersonIndex: -1})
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
		if github != nil {
			if login, err := github.VerifyIdentity(r.Context()); err == nil && login != "" {
				writeJSON(w, http.StatusOK, map[string]string{"login": login})
				return
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "could not verify the service's GitHub identity"})
	})
	activeGitHubUser := ""
	if github != nil {
		activeGitHubUser = github.User
	}
	snapshot := func(config store.Config, revision string) ConfigSnapshot {
		path, _ := store.ConfigPath()
		return ConfigSnapshot{
			Config: config, Path: path, Revision: revision, ActiveGitHubUser: activeGitHubUser,
			RestartRequired: !strings.EqualFold(strings.TrimSpace(config.GitHub.User), activeGitHubUser),
		}
	}
	h.mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		config, revision, err := configFile.Load()
		if revision != "" && errors.Is(err, store.ErrInvalidConfig) {
			writeJSON(w, http.StatusBadRequest, struct {
				ConfigSnapshot
				Error string `json:"error"`
			}{snapshot(config, revision), err.Error()})
			return
		}
		if err != nil {
			path, _ := store.ConfigPath()
			writeJSON(w, errorStatus(err), map[string]string{"error": err.Error(), "path": path})
			return
		}
		writeJSON(w, 200, snapshot(config, revision))
	})
	h.mux.HandleFunc("PUT "+configSavePath, func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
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
		revision, err := configFile.Save(next, update.Revision)
		if err != nil {
			writeError(w, err)
			return
		}
		llm.ResetMagpieCache()
		writeJSON(w, 200, snapshot(next, revision))
	})
	h.mux.HandleFunc("GET /api/perf", func(w http.ResponseWriter, r *http.Request) {
		if h.sampler == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "perf sampling is not enabled on this service"})
			return
		}
		writeJSON(w, 200, h.sampler.Snapshot())
	})
	h.mux.HandleFunc("GET /api/metrics", func(w http.ResponseWriter, r *http.Request) {
		jobsVer, verOK := db.TableVersion("jobs_version")
		docRaw, docExists, doc, docErr := readDoctorRaw()
		var docHash [32]byte
		if docExists {
			docHash = sha256.Sum256(docRaw)
		}
		if verOK && docErr == nil {
			h.metricsCache.mu.Lock()
			if h.metricsCache.valid && h.metricsCache.jobsVersion == jobsVer && h.metricsCache.doctorExists == docExists && h.metricsCache.doctorHash == docHash {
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

		computed, err := buildMetrics(db, doc.Results, docErr)
		if err != nil {
			writeError(w, err)
			return
		}
		if verOK && docErr == nil && computed.RunningJobs == 0 {
			etag := fmt.Sprintf(`"m-%s-%x"`, jobsVer, docHash[:8])
			h.metricsCache.mu.Lock()
			h.metricsCache.valid = true
			h.metricsCache.jobsVersion = jobsVer
			h.metricsCache.doctorExists = docExists
			h.metricsCache.doctorHash = docHash
			h.metricsCache.etag = etag
			h.metricsCache.metrics = cloneMetrics(computed)
			h.metricsCache.mu.Unlock()
			if checkETagMatch(w, r, etag) {
				return
			}
		}
		writeJSON(w, 200, computed)
	})
	return h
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
	state, err := store.StateDir()
	if err != nil {
		return "", nil, err
	}
	return ListenIn(ctx, handler, addr, state)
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
	state := stateDir
	if state == "" {
		resolved, err := store.StateDir()
		if err != nil {
			_ = listener.Close()
			return "", nil, err
		}
		state = resolved
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		_ = listener.Close()
		return "", nil, err
	}
	infoPath := filepath.Join(state, "serve.json")
	data, _ := json.Marshal(serveInfo{Addr: actual, PID: os.Getpid(), Version: buildVersion, Token: token})
	tmp, err := os.CreateTemp(state, "serve-*.json")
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
	if err := os.Rename(tmp.Name(), infoPath); err != nil {
		_ = os.Remove(tmp.Name())
		_ = listener.Close()
		return "", nil, err
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = server.Close()
			_ = os.Remove(infoPath)
		})
	}
	go func() {
		<-ctx.Done()
		stop()
	}()
	return actual, stop, nil
}

type Error struct {
	Status     int
	Message    string
	configPath string
	config     *ConfigSnapshot
}

func (e *Error) Error() string { return e.Message }

type Status struct {
	Version       string         `json:"version"`
	SchemaVersion int            `json:"schema_version"`
	Paused        bool           `json:"paused"`
	Language      string         `json:"language"`
	Jobs          map[string]int `json:"jobs"`
	Publish       map[string]int `json:"publish"`
	Health        *DaemonHealth  `json:"health,omitempty"`
	Watch         struct {
		Hour      int `json:"hour"`
		HourLimit int `json:"hour_limit"`
		Day       int `json:"day"`
		DayLimit  int `json:"day_limit"`
	} `json:"watch"`

	RepoAccess   []gh.RepoAccess `json:"repo_access"`
	WatchedRepos []string        `json:"watched_repos"`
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

type clientCachedEntry struct {
	etag string
	data []byte
}

type Client struct {
	base    string
	token   string
	http    *http.Client
	cacheMu sync.Mutex
	etags   map[string]clientCachedEntry

	jobsETag    string
	jobsSnap    []store.Job
	pullsETag   string
	pullsSnap   []store.Pull
	draftsETag  string
	draftsSnap  []store.DraftSummary
	metricsETag string
	metricsSnap Metrics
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

func (c *Client) EnqueueJob(ctx context.Context, pr, model, effort, plan, timeout, intensity string, full bool) (int64, error) {
	var out struct {
		JobID int64 `json:"job_id"`
	}
	err := c.do(ctx, "POST", "/api/jobs", map[string]any{"pr": pr, "model": model, "effort": effort, "plan": plan, "timeout": timeout, "full": full, "intensity": intensity}, &out)
	return out.JobID, err
}

func (c *Client) Jobs(ctx context.Context) ([]store.Job, error) {
	return c.JobsPaged(ctx, 0, 0)
}

// JobsPaged fetches one page of jobs newest first; limit 0 uses the server
// default page size, before restricts to jobs older than the given id. Pages
// other than the first bypass the single-flight ETag cache.
func (c *Client) JobsPaged(ctx context.Context, limit int, before int64) ([]store.Job, error) {
	if limit != 0 || before != 0 {
		query := fmt.Sprintf("?limit=%d&before=%d", limit, before)
		var out struct {
			Jobs []store.Job `json:"jobs"`
		}
		return out.Jobs, c.do(ctx, "GET", "/api/jobs"+query, nil, &out)
	}
	c.cacheMu.Lock()
	prevETag := c.jobsETag
	c.cacheMu.Unlock()
	data, etag, notModified, err := c.doRaw(ctx, "GET", "/api/jobs", nil, prevETag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.cacheMu.Lock()
		snap := cloneJobs(c.jobsSnap)
		c.cacheMu.Unlock()
		return snap, nil
	}
	var out struct {
		Jobs []store.Job `json:"jobs"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if etag != "" {
		c.cacheMu.Lock()
		c.jobsETag = etag
		c.jobsSnap = cloneJobs(out.Jobs)
		c.cacheMu.Unlock()
	}
	return out.Jobs, nil
}

func (c *Client) Job(ctx context.Context, id int64) (store.Job, error) {
	var out struct {
		Job store.Job `json:"job"`
	}
	return out.Job, c.do(ctx, "GET", "/api/jobs/"+strconv.FormatInt(id, 10), nil, &out)
}

func (c *Client) RetryJob(ctx context.Context, id int64) error {
	return c.do(ctx, "POST", "/api/jobs/"+strconv.FormatInt(id, 10)+"/retry", map[string]bool{}, nil)
}

func (c *Client) DiscardJob(ctx context.Context, id int64) error {
	return c.do(ctx, "POST", "/api/jobs/"+strconv.FormatInt(id, 10)+"/discard", map[string]bool{}, nil)
}

func (c *Client) Pulls(ctx context.Context) ([]store.Pull, error) {
	c.cacheMu.Lock()
	prevETag := c.pullsETag
	c.cacheMu.Unlock()
	data, etag, notModified, err := c.doRaw(ctx, "GET", "/api/pulls", nil, prevETag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.cacheMu.Lock()
		snap := clonePulls(c.pullsSnap)
		c.cacheMu.Unlock()
		return snap, nil
	}
	var out struct {
		Pulls []store.Pull `json:"pulls"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if etag != "" {
		c.cacheMu.Lock()
		c.pullsETag = etag
		c.pullsSnap = clonePulls(out.Pulls)
		c.cacheMu.Unlock()
	}
	return out.Pulls, nil
}

func (c *Client) Drafts(ctx context.Context) ([]store.DraftSummary, error) {
	return c.DraftsPaged(ctx, 0, "")
}

// DraftsPaged fetches one page of draft summaries newest first; limit 0 uses
// the server default page size and before is the cursor of the last summary
// of the previous page. Non-first pages bypass the ETag cache.
func (c *Client) DraftsPaged(ctx context.Context, limit int, before string) ([]store.DraftSummary, error) {
	if limit != 0 || before != "" {
		var out struct {
			Drafts []store.DraftSummary `json:"drafts"`
		}
		query := fmt.Sprintf("?limit=%d&before=%s", limit, before)
		err := c.do(ctx, "GET", "/api/drafts"+query, nil, &out)
		return out.Drafts, err
	}
	c.cacheMu.Lock()
	prevETag := c.draftsETag
	c.cacheMu.Unlock()
	data, etag, notModified, err := c.doRaw(ctx, "GET", "/api/drafts", nil, prevETag)
	if err != nil {
		return nil, err
	}
	if notModified {
		c.cacheMu.Lock()
		snap := cloneDraftSummaries(c.draftsSnap)
		c.cacheMu.Unlock()
		return snap, nil
	}
	var out struct {
		Drafts []store.DraftSummary `json:"drafts"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if etag != "" {
		c.cacheMu.Lock()
		c.draftsETag = etag
		c.draftsSnap = cloneDraftSummaries(out.Drafts)
		c.cacheMu.Unlock()
	}
	return out.Drafts, nil
}

func cloneDraftSummaries(in []store.DraftSummary) []store.DraftSummary {
	out := make([]store.DraftSummary, len(in))
	for i, sum := range in {
		out[i] = sum
		if sum.RetryDrops != nil {
			out[i].RetryDrops = append([]string(nil), sum.RetryDrops...)
		}
		if sum.FindingCounts != nil {
			counts := make(map[string]int, len(sum.FindingCounts))
			for k, v := range sum.FindingCounts {
				counts[k] = v
			}
			out[i].FindingCounts = counts
		}
	}
	return out
}

func (c *Client) Draft(ctx context.Context, id string) (store.Draft, string, error) {
	return c.DraftPreview(ctx, id, nil)
}

func (c *Client) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	var out struct {
		Draft   draftResponse `json:"draft"`
		Preview string        `json:"preview"`
	}
	path := "/api/drafts/" + id
	if drop != nil {
		path += "?drop=" + url.QueryEscape(strings.Join(drop, ","))
	}
	err := c.do(ctx, "GET", path, nil, &out)
	return out.Draft.toDraft(), out.Preview, err
}

func (c *Client) PostDraft(ctx context.Context, id string, drop []string) (runner.PostResult, error) {
	return c.publishDraft(ctx, "/api/drafts/"+id+"/post", map[string]any{"drop": drop, "confirm": true})
}

func (c *Client) ReconcileDraft(ctx context.Context, id, intentID string) (runner.PostResult, error) {
	return c.publishDraft(ctx, "/api/drafts/"+id+"/reconcile", map[string]string{"intent_id": intentID})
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
	return c.do(ctx, "POST", "/api/drafts/"+id+"/discard", map[string]bool{}, nil)
}

func (c *Client) Pause(ctx context.Context) error {
	return c.do(ctx, "POST", "/api/watch/pause", map[string]bool{}, nil)
}

func (c *Client) Resume(ctx context.Context) error {
	return c.do(ctx, "POST", "/api/watch/resume", map[string]bool{}, nil)
}

type ConfigSnapshot struct {
	Config           store.Config `json:"config"`
	Path             string       `json:"path,omitempty"`
	Revision         string       `json:"revision"`
	ActiveGitHubUser string       `json:"active_github_user"`
	RestartRequired  bool         `json:"restart_required"`
}

type configUpdate struct {
	Config   *store.Config `json:"config"`
	Revision string        `json:"revision"`
}

type RunMetric struct {
	JobID        int64          `json:"job_id"`
	Repo         string         `json:"repo"`
	Number       int            `json:"number"`
	Model        string         `json:"model,omitempty"`
	Status       string         `json:"status"`
	DurationSec  float64        `json:"duration_sec"`
	Usage        llm.Usage      `json:"usage"`
	HasUsage     bool           `json:"has_usage"`
	CacheHitRate float64        `json:"cache_hit_rate"`
	OutputTokSec float64        `json:"output_tok_sec"`
	CreatedAt    time.Time      `json:"created_at"`
	Perf         *store.JobPerf `json:"perf,omitempty"`
}

type ModelMetrics struct {
	Model        string    `json:"model"`
	Runs         int       `json:"runs"`
	Errors       int       `json:"errors"`
	UsageRuns    int       `json:"usage_runs"`
	Usage        llm.Usage `json:"usage"`
	CacheHitRate float64   `json:"cache_hit_rate"`
	AvgDuration  float64   `json:"avg_duration_sec"`
	AvgTokSec    float64   `json:"avg_tok_sec"`
}

type RepoMetrics struct {
	Repo        string    `json:"repo"`
	Runs        int       `json:"runs"`
	Errors      int       `json:"errors"`
	UsageRuns   int       `json:"usage_runs"`
	Usage       llm.Usage `json:"usage"`
	AvgDuration float64   `json:"avg_duration_sec"`
}

type Metrics struct {
	TotalJobs         int                  `json:"total_jobs"`
	DoneJobs          int                  `json:"done_jobs"`
	ErrorJobs         int                  `json:"error_jobs"`
	RunningJobs       int                  `json:"running_jobs"`
	QueuedJobs        int                  `json:"queued_jobs"`
	CanceledJobs      int                  `json:"canceled_jobs"`
	DiscardedJobs     int                  `json:"discarded_jobs"`
	SuccessRate       float64              `json:"success_rate"`
	UsageJobs         int                  `json:"usage_jobs"`
	FinishedUsageJobs int                  `json:"finished_usage_jobs"`
	MissingUsageJobs  int                  `json:"missing_usage_jobs"`
	Usage             llm.Usage            `json:"usage"`
	CacheHitRate      float64              `json:"cache_hit_rate"`
	AvgDurationSec    float64              `json:"avg_duration_sec"`
	AvgTokSec         float64              `json:"avg_tok_sec"`
	ByModel           []ModelMetrics       `json:"by_model"`
	ByRepo            []RepoMetrics        `json:"by_repo"`
	Recent            []RunMetric          `json:"recent"`
	Doctor            []store.DoctorResult `json:"doctor"`
	DoctorError       string               `json:"doctor_error,omitempty"`
	Perf              PerfTotals           `json:"perf"`
}

// PerfTotals aggregates the local-resource footprint across all jobs.
type PerfTotals = store.MetricsPerfTotals

func (c *Client) Config(ctx context.Context) (ConfigSnapshot, error) {
	var out ConfigSnapshot
	err := c.do(ctx, "GET", "/api/config", nil, &out)
	if isConnectionRefused(err) {
		return out, fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	var apiErr *Error
	if errors.As(err, &apiErr) {
		if apiErr.config != nil {
			out = *apiErr.config
		} else {
			out.Path = apiErr.configPath
		}
	}
	return out, err
}

type EffectiveConfig struct {
	Settings    []store.EffectiveSetting `json:"settings"`
	UnknownKeys []store.UnknownKey       `json:"unknown_keys"`
}

func (c *Client) ConfigEffective(ctx context.Context) (EffectiveConfig, error) {
	var out EffectiveConfig
	err := c.do(ctx, "GET", "/api/config/effective", nil, &out)
	if isConnectionRefused(err) {
		return out, fmt.Errorf("%w: %w", ErrNotRunning, err)
	}
	return out, err
}

func (c *Client) GitHubIdentity(ctx context.Context) (string, error) {
	var out struct {
		Login string `json:"login"`
	}
	err := c.do(ctx, "GET", "/api/github/identity", nil, &out)
	return out.Login, err
}

func (c *Client) SaveConfig(ctx context.Context, cfg store.Config, revision string) (ConfigSnapshot, error) {
	var out ConfigSnapshot
	return out, c.do(ctx, "PUT", configSavePath, configUpdate{Config: &cfg, Revision: revision}, &out)
}

func (c *Client) Metrics(ctx context.Context) (Metrics, error) {
	c.cacheMu.Lock()
	prevETag := c.metricsETag
	c.cacheMu.Unlock()
	data, etag, notModified, err := c.doRaw(ctx, "GET", "/api/metrics", nil, prevETag)
	if err != nil {
		return Metrics{}, err
	}
	if notModified {
		c.cacheMu.Lock()
		snap := cloneMetrics(c.metricsSnap)
		c.cacheMu.Unlock()
		return snap, nil
	}
	var out Metrics
	if err := json.Unmarshal(data, &out); err != nil {
		return Metrics{}, err
	}
	if etag != "" {
		c.cacheMu.Lock()
		c.metricsETag = etag
		c.metricsSnap = cloneMetrics(out)
		c.cacheMu.Unlock()
	}
	return out, nil
}

// Perf returns the local-resource snapshot of the running service.
func (c *Client) Perf(ctx context.Context) (perf.Snapshot, error) {
	var out perf.Snapshot
	err := c.do(ctx, "GET", "/api/perf", nil, &out)
	return out, err
}

func buildMetrics(db *store.DB, doctor []store.DoctorResult, docErr error) (Metrics, error) {
	m := Metrics{
		Doctor: make([]store.DoctorResult, len(doctor)),
	}
	for i, dr := range doctor {
		if dr.Error != "" {
			dr.Error = llm.SanitizeErrorText(dr.Error)
		}
		m.Doctor[i] = dr
	}
	if docErr != nil {
		m.DoctorError = llm.SanitizeErrorText(docErr.Error())
	}
	counts, err := db.MetricsStatusCounts()
	if err != nil {
		return m, err
	}
	m.TotalJobs = counts.Total
	m.DoneJobs = counts.Done
	m.ErrorJobs = counts.Error
	m.RunningJobs = counts.Running
	m.QueuedJobs = counts.Queued
	m.CanceledJobs = counts.Canceled
	m.DiscardedJobs = counts.Discarded

	usageJobs, finishedUsageJobs, missingUsageJobs, usage, durSum, durN, tokSecSum, tokSecN, err := db.MetricsOverall()
	if err != nil {
		return m, err
	}
	m.UsageJobs = usageJobs
	m.FinishedUsageJobs = finishedUsageJobs
	m.MissingUsageJobs = missingUsageJobs
	m.Usage = llm.Usage{UncachedInput: usage.UncachedInput, CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite, Output: usage.Output, Reasoning: usage.Reasoning}

	if finished := m.DoneJobs + m.ErrorJobs; finished > 0 {
		m.SuccessRate = float64(m.DoneJobs) / float64(finished)
	}
	m.CacheHitRate = m.Usage.CacheHitRate()
	if durN > 0 {
		m.AvgDurationSec = durSum / float64(durN)
	}
	if tokSecN > 0 {
		m.AvgTokSec = tokSecSum / float64(tokSecN)
	}

	modelRows, err := db.MetricsByModel()
	if err != nil {
		return m, err
	}
	for _, row := range modelRows {
		mu := llm.Usage{UncachedInput: row.Usage.UncachedInput, CacheRead: row.Usage.CacheRead, CacheWrite: row.Usage.CacheWrite, Output: row.Usage.Output, Reasoning: row.Usage.Reasoning}
		mm := ModelMetrics{
			Model:        row.Key,
			Runs:         row.Runs,
			Errors:       row.Errors,
			UsageRuns:    row.UsageRuns,
			Usage:        mu,
			CacheHitRate: mu.CacheHitRate(),
		}
		if row.DurN > 0 {
			mm.AvgDuration = row.DurSum / float64(row.DurN)
		}
		if row.TokSecN > 0 {
			mm.AvgTokSec = row.TokSecSum / float64(row.TokSecN)
		}
		m.ByModel = append(m.ByModel, mm)
	}
	sort.Slice(m.ByModel, func(i, j int) bool {
		ti, tj := m.ByModel[i].Usage.Total(), m.ByModel[j].Usage.Total()
		if ti != tj {
			return ti > tj
		}
		if m.ByModel[i].Runs != m.ByModel[j].Runs {
			return m.ByModel[i].Runs > m.ByModel[j].Runs
		}
		return m.ByModel[i].Model < m.ByModel[j].Model
	})

	repoRows, err := db.MetricsByRepo()
	if err != nil {
		return m, err
	}
	for _, row := range repoRows {
		ru := llm.Usage{UncachedInput: row.Usage.UncachedInput, CacheRead: row.Usage.CacheRead, CacheWrite: row.Usage.CacheWrite, Output: row.Usage.Output, Reasoning: row.Usage.Reasoning}
		rm := RepoMetrics{
			Repo:      row.Key,
			Runs:      row.Runs,
			Errors:    row.Errors,
			UsageRuns: row.UsageRuns,
			Usage:     ru,
		}
		if row.DurN > 0 {
			rm.AvgDuration = row.DurSum / float64(row.DurN)
		}
		m.ByRepo = append(m.ByRepo, rm)
	}
	sort.Slice(m.ByRepo, func(i, j int) bool {
		ti, tj := m.ByRepo[i].Usage.Total(), m.ByRepo[j].Usage.Total()
		if ti != tj {
			return ti > tj
		}
		if m.ByRepo[i].Runs != m.ByRepo[j].Runs {
			return m.ByRepo[i].Runs > m.ByRepo[j].Runs
		}
		return m.ByRepo[i].Repo < m.ByRepo[j].Repo
	})

	perfTotals, err := db.MetricsPerfOverall()
	if err != nil {
		return m, err
	}
	m.Perf = perfTotals

	recent, err := db.MetricsRecentJobs(20)
	if err != nil {
		return m, err
	}
	for _, rj := range recent {
		var dur float64
		if rj.StartedAt.Valid && rj.FinishedAt.Valid && rj.FinishedAt.Int64 > rj.StartedAt.Int64 {
			dur = float64(rj.FinishedAt.Int64-rj.StartedAt.Int64) / 1000.0
		}
		ju := llm.Usage{UncachedInput: rj.Usage.UncachedInput, CacheRead: rj.Usage.CacheRead, CacheWrite: rj.Usage.CacheWrite, Output: rj.Usage.Output, Reasoning: rj.Usage.Reasoning}
		var tokSec float64
		if rj.HasUsage && dur > 0 && ju.Output > 0 {
			tokSec = float64(ju.Output) / dur
		}
		rm := RunMetric{
			JobID:        rj.ID,
			Repo:         rj.Repo,
			Number:       rj.Number,
			Model:        rj.Model,
			Status:       rj.Status,
			DurationSec:  dur,
			Usage:        ju,
			HasUsage:     rj.HasUsage,
			CacheHitRate: ju.CacheHitRate(),
			OutputTokSec: tokSec,
			CreatedAt:    time.UnixMilli(rj.CreatedAt).UTC(),
		}
		if rj.HasPerf {
			perf := rj.Perf
			rm.Perf = &perf
		}
		m.Recent = append(m.Recent, rm)
	}
	return m, nil
}
