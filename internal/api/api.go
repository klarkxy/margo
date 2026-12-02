package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

var ErrNotRunning = errors.New("margo serve is not running")

type Handler struct {
	mux   *http.ServeMux
	token string
	addr  string
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, err error) {
	status := 500
	switch {
	case errors.Is(err, runner.ErrUsage) || errors.Is(err, store.ErrInvalidDraftID):
		status = 400
	case errors.Is(err, store.ErrDraftNotFound) || errors.Is(err, store.ErrJobNotFound):
		status = 404
	case errors.Is(err, runner.ErrRefused) || errors.Is(err, store.ErrDraftBusy) || errors.Is(err, store.ErrDraftNotOpen) || errors.Is(err, store.ErrDraftPosted) || errors.Is(err, store.ErrJobNotRetryable) || errors.Is(err, store.ErrJobNotDiscardable):
		status = 409
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid JSON: " + err.Error()})
		return false
	}
	return true
}

func NewServer(db *store.DB, github *gh.Client, cfg func() (store.Config, error)) *Handler {
	h := &Handler{mux: http.NewServeMux()}
	h.mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		jobs, _ := db.ListJobs(0)
		counts := map[string]int{}
		watchHour, watchDay := 0, 0
		now := time.Now()
		for _, job := range jobs {
			counts[job.Status]++
			if job.Kind == store.JobKindWatch && job.StartedAt != nil {
				if job.StartedAt.After(now.Add(-time.Hour)) {
					watchHour++
				}
				if job.StartedAt.After(now.Add(-24 * time.Hour)) {
					watchDay++
				}
			}
		}
		settings := store.WatchSettings{PerHour: 3, PerDay: 20}
		language := "zh"
		if cfg != nil {
			if config, err := cfg(); err == nil {
				if config.Language != "" {
					language = config.Language
				}
				if resolved, err := store.ResolveWatch(config); err == nil {
					settings = resolved
				}
			}
		}
		status := Status{Version: llm.Version, SchemaVersion: store.SchemaVersion, Paused: db.Paused(), Language: language, Jobs: counts}
		status.Watch.Hour = watchHour
		status.Watch.HourLimit = settings.PerHour
		status.Watch.Day = watchDay
		status.Watch.DayLimit = settings.PerDay
		writeJSON(w, 200, status)
	})
	h.mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobs, err := db.ListJobs(0)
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
			PR      string `json:"pr"`
			Model   string `json:"model"`
			Effort  string `json:"effort"`
			Plan    string `json:"plan"`
			Timeout string `json:"timeout"`
			Full    bool   `json:"full"`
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
		req := runner.PRRequest{Owner: owner, Repo: repo, Number: number, Model: body.Model, Effort: body.Effort, Plan: body.Plan, Timeout: body.Timeout, Full: body.Full}
		if err := runner.ValidatePRRequest(config, req); err != nil {
			writeError(w, err)
			return
		}
		request, _ := json.Marshal(map[string]any{"model": body.Model, "effort": body.Effort, "plan": body.Plan, "timeout": body.Timeout, "full": body.Full})
		id, err := db.EnqueueJob(store.JobKindQueued, owner+"/"+repo, number, "", string(request))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]int64{"job_id": id})
	})
	h.mux.HandleFunc("POST /api/jobs/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err := db.RetryJob(id); err != nil {
			writeError(w, err)
			return
		}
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
		pulls := []store.Pull{}
		for _, pull := range db.ListPulls() {
			if pull.Tracked && pull.State == "open" {
				pulls = append(pulls, pull)
			}
		}
		writeJSON(w, 200, map[string]any{"pulls": pulls})
	})
	h.mux.HandleFunc("GET /api/drafts", func(w http.ResponseWriter, r *http.Request) {
		drafts, err := db.ListDrafts()
		if drafts == nil {
			drafts = []store.Draft{}
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"drafts": drafts})
	})
	h.mux.HandleFunc("GET /api/drafts/{id}", func(w http.ResponseWriter, r *http.Request) {
		draft, err := db.LoadDraft(r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		dropIDs := runner.ParseDropIDs(r.URL.Query().Get("drop"))
		drop, unknown := runner.ValidateDropIDs(draft, dropIDs)
		if len(unknown) > 0 {
			writeError(w, fmt.Errorf("%w: unknown drop ids: %s", runner.ErrUsage, strings.Join(unknown, ", ")))
			return
		}
		writeJSON(w, 200, map[string]any{"draft": draft, "preview": runner.PreviewDraft(db, draft, drop)})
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
		result, err := runner.Post(r.Context(), runner.Deps{Config: config, DB: db, GitHub: github}, r.PathValue("id"), body.Drop, func(store.Draft, string) bool { return true })
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, result)
	})
	h.mux.HandleFunc("POST /api/drafts/{id}/discard", func(w http.ResponseWriter, r *http.Request) {
		if err := db.DiscardDraft(r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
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
		writeJSON(w, 200, map[string]bool{"ok": true})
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
	cache, err := store.CacheDir()
	if err != nil {
		return "", nil, err
	}
	return ListenIn(ctx, handler, addr, filepath.Join(cache, "state"))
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
		cache, err := store.CacheDir()
		if err != nil {
			_ = listener.Close()
			return "", nil, err
		}
		state = filepath.Join(cache, "state")
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		_ = listener.Close()
		return "", nil, err
	}
	infoPath := filepath.Join(state, "serve.json")
	data, _ := json.Marshal(serveInfo{Addr: actual, PID: os.Getpid(), Version: llm.Version, Token: token})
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
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

type Status struct {
	Version       string         `json:"version"`
	SchemaVersion int            `json:"schema_version"`
	Paused        bool           `json:"paused"`
	Language      string         `json:"language"`
	Jobs          map[string]int `json:"jobs"`
	Watch         struct {
		Hour      int `json:"hour"`
		HourLimit int `json:"hour_limit"`
		Day       int `json:"day"`
		DayLimit  int `json:"day_limit"`
	} `json:"watch"`
}

type Client struct {
	base  string
	token string
	http  *http.Client
}

func Discover() (*Client, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, err
	}
	return DiscoverIn(filepath.Join(cache, "state"))
}

func DiscoverIn(stateDir string) (*Client, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, "serve.json"))
	if err != nil {
		return nil, fmt.Errorf("%w", ErrNotRunning)
	}
	var info serveInfo
	if err := json.Unmarshal(data, &info); err != nil || info.Addr == "" || info.Token == "" {
		return nil, fmt.Errorf("%w", ErrNotRunning)
	}
	client := &Client{base: "http://" + info.Addr, token: info.Token, http: &http.Client{}}
	probe, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := client.Status(probe); err != nil {
		return nil, fmt.Errorf("%w", ErrNotRunning)
	}
	return client, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		if failure.Error == "" {
			failure.Error = http.StatusText(resp.StatusCode)
		}
		return &Error{Status: resp.StatusCode, Message: failure.Error}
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

func (c *Client) EnqueueJob(ctx context.Context, pr, model, effort, plan, timeout string, full bool) (int64, error) {
	var out struct {
		JobID int64 `json:"job_id"`
	}
	err := c.do(ctx, "POST", "/api/jobs", map[string]any{"pr": pr, "model": model, "effort": effort, "plan": plan, "timeout": timeout, "full": full}, &out)
	return out.JobID, err
}

func (c *Client) Jobs(ctx context.Context) ([]store.Job, error) {
	var out struct {
		Jobs []store.Job `json:"jobs"`
	}
	return out.Jobs, c.do(ctx, "GET", "/api/jobs", nil, &out)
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
	var out struct {
		Pulls []store.Pull `json:"pulls"`
	}
	return out.Pulls, c.do(ctx, "GET", "/api/pulls", nil, &out)
}

func (c *Client) Drafts(ctx context.Context) ([]store.Draft, error) {
	var out struct {
		Drafts []store.Draft `json:"drafts"`
	}
	return out.Drafts, c.do(ctx, "GET", "/api/drafts", nil, &out)
}

func (c *Client) Draft(ctx context.Context, id string) (store.Draft, string, error) {
	return c.DraftPreview(ctx, id, nil)
}

func (c *Client) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	var out struct {
		Draft   store.Draft `json:"draft"`
		Preview string      `json:"preview"`
	}
	path := "/api/drafts/" + id
	if len(drop) > 0 {
		path += "?drop=" + url.QueryEscape(strings.Join(drop, ","))
	}
	err := c.do(ctx, "GET", path, nil, &out)
	return out.Draft, out.Preview, err
}

func (c *Client) PostDraft(ctx context.Context, id string, drop []string) (runner.PostResult, error) {
	var out runner.PostResult
	err := c.do(ctx, "POST", "/api/drafts/"+id+"/post", map[string]any{"drop": drop, "confirm": true}, &out)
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
