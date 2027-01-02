package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// PRCacheDetail counts input tokens for all visible attempts or one selected attempt.
// Reported counts attempts with nonzero input. Divide Read by Input only when Input > 0.
type PRCacheDetail struct {
	PR        string         `json:"pr"`
	AttemptID string         `json:"attempt_id,omitempty"`
	Input     int64          `json:"input"`
	Read      int64          `json:"read"`
	Write     int64          `json:"write"`
	Attempts  int            `json:"attempts"`
	Reported  int            `json:"reported"`
	Stages    []PRCacheStage `json:"stages,omitempty"`
}

// PRCacheStage combines one kind and model. Prior estimates the portion of
// later prompts that fits the previous prompt. Unpaired input only affects totals.
type PRCacheStage struct {
	Kind        string `json:"kind"`
	Model       string `json:"model"`
	Turns       int    `json:"turns"`
	Drops       int    `json:"drops"`
	Input       int64  `json:"input"`
	Read        int64  `json:"read"`
	FirstInput  int64  `json:"first_input"`
	FirstRead   int64  `json:"first_read"`
	PriorInput  int64  `json:"prior_input"`
	PriorRead   int64  `json:"prior_read"`
	GrowthInput int64  `json:"growth_input"`
	GrowthRead  int64  `json:"growth_read"`
}

// PRCache returns the PR summary, or the selected attempt with any retained stage metrics.
func (c *Client) PRCache(ctx context.Context, key state.PRKey, attemptID string) (PRCacheDetail, error) {
	var detail PRCacheDetail
	path := fmt.Sprintf("/api/pulls/%s/%s/%d/cache", url.PathEscape(key.Owner), url.PathEscape(key.Repo), key.Number)
	if attemptID != "" {
		path += "?attempt_id=" + url.QueryEscape(attemptID)
	}
	err := c.do(ctx, http.MethodGet, path, nil, &detail)
	return detail, err
}

func (h *Handler) prCache(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	number, err := strconv.Atoi(r.PathValue("number"))
	key := state.NewPRKey(r.PathValue("owner"), r.PathValue("repo"), number)
	q, queryErr := url.ParseQuery(r.URL.RawQuery)
	if err != nil || number < 1 || !store.ValidRepoName(key.FullName()) || queryErr != nil ||
		len(q) != 0 && (len(q) != 1 || len(q["attempt_id"]) != 1) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid cache request"})
		return
	}
	if ctx.Err() != nil {
		return
	}
	snap := h.engine.Snapshot()
	if snap.Readiness == DaemonStarting {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "service is starting"})
		return
	}
	// Discovery can still refer to the previous account after a client swap.
	// Check before opening any logs and again after all reads.
	current := func() bool {
		_, err := (&apiAssistantBackend{h: h}).reviewResult(snap, nil)
		return err == nil
	}
	scope := assistantReviews(snap)
	detail := PRCacheDetail{PR: key.String()}
	if id := q.Get("attempt_id"); id != "" {
		// The ID is only an index key. Never use request data as an artifact path.
		at, ok := h.engine.Attempt(id)
		if !ok || at.ID != id || !strings.EqualFold(at.PR, detail.PR) || !scope.attempt(at) || !current() {
			writeError(w, errNotFound)
			return
		}
		detail.AttemptID = at.ID
		detail.AddUsage(at.Usage)
		detail.Stages = prCacheStages(ctx, at.LogDir)
	} else {
		// A zero limit reads the complete PR index in one snapshot. No log I/O
		// is needed for the summary, including for attempts whose logs expired.
		for _, at := range h.engine.PRAttempts(key, "", 0) {
			if ctx.Err() != nil {
				return
			}
			if strings.EqualFold(at.PR, detail.PR) && scope.attempt(at) {
				detail.AddUsage(at.Usage)
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	if !current() {
		writeError(w, errNotFound)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (d *PRCacheDetail) AddUsage(u *state.Usage) {
	d.Attempts++
	if u == nil {
		return
	}
	input := d.Input
	for _, n := range [...]int{u.UncachedInput, u.CacheRead, u.CacheWrite} {
		if n < 0 || int64(n) > math.MaxInt64-input {
			return
		}
		input += int64(n)
	}
	if input > d.Input {
		d.Reported++
		d.Input = input
		d.Read += int64(u.CacheRead)
		d.Write += int64(u.CacheWrite)
	}
}

const maxPRCacheMetricsBytes = 1 << 20

// Review artifacts are direct children of CacheDir()/logs. Pin each directory
// while descending so even a link to another run cannot redirect a lookup.
func readPRCacheMetrics(ctx context.Context, dir string) []byte {
	if ctx.Err() != nil || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil
	}
	cache, err := store.CacheDir()
	if err != nil {
		return nil
	}
	run, err := filepath.Rel(filepath.Join(cache, "logs"), dir)
	if err != nil || !filepath.IsLocal(run) || run == "." || filepath.Base(run) != run {
		return nil
	}
	root, err := os.OpenRoot(filepath.Dir(cache))
	if err != nil {
		return nil
	}
	defer root.Close()
	for _, part := range [...]string{filepath.Base(cache), "logs", run} {
		before, err := root.Lstat(part)
		if err != nil || before.Mode().Type() != os.ModeDir || ctx.Err() != nil {
			return nil
		}
		root, err = root.OpenRoot(part)
		if err != nil {
			return nil
		}
		defer root.Close()
		if info, err := root.Stat("."); err != nil || !os.SameFile(before, info) {
			return nil
		}
	}
	const name = "metrics.json"
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxPRCacheMetricsBytes || ctx.Err() != nil {
		return nil
	}
	f, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPRCacheMetricsBytes+1))
	if err != nil || len(data) > maxPRCacheMetricsBytes || ctx.Err() != nil {
		return nil
	}
	return data
}

// Only export known stage kinds and model IDs, never free-form labels,
// agent names, direction text or the contents of individual cache drops.
var prCacheModelID = regexp.MustCompile(`^[[:alnum:]][[:alnum:]._+-]*(/[[:alnum:]][[:alnum:]._+-]*)*(:[[:alnum:]][[:alnum:]._+-]*)*$`)

func prCacheStages(ctx context.Context, dir string) []PRCacheStage {
	data := readPRCacheMetrics(ctx, dir)
	var metrics struct {
		SchemaVersion string            `json:"schema_version"`
		Agents        []json.RawMessage `json:"agents"`
	}
	if len(data) == 0 || json.Unmarshal(data, &metrics) != nil ||
		metrics.SchemaVersion != "" && metrics.SchemaVersion != review.MetricsSchemaVersion {
		return nil
	}
	type group struct{ kind, model string }
	index := make(map[group]int)
	var stages []PRCacheStage
	for _, raw := range metrics.Agents {
		if ctx.Err() != nil {
			return nil
		}
		var a review.AgentMetrics
		if json.Unmarshal(raw, &a) != nil || a.Turns < 0 {
			continue
		}
		switch a.Kind {
		case "survey", "planner", "reviewer", "recheck", "filter":
		default:
			continue
		}
		if a.Model != "" && (len(a.Model) > 256 || !prCacheModelID.MatchString(a.Model) || llm.SanitizeErrorText(a.Model) != a.Model) {
			continue
		}
		p := a.PromptReuse
		var input, read int64
		for _, b := range [...]review.InputBucket{p.First, p.PriorSized, p.Growth, p.Unpaired} {
			if b.Read < 0 || b.Read > b.Input || b.Input > math.MaxInt64-input {
				return nil
			}
			input += b.Input
			read += b.Read
		}
		key := group{a.Kind, a.Model}
		i, ok := index[key]
		if !ok {
			i = len(stages)
			index[key] = i
			stages = append(stages, PRCacheStage{Kind: a.Kind, Model: a.Model})
		}
		s := &stages[i]
		if input > math.MaxInt64-s.Input || a.Turns > math.MaxInt-s.Turns {
			return nil
		}
		s.Turns += a.Turns
		s.Drops += len(a.CacheDrops)
		s.Input += input
		s.Read += read
		s.FirstInput += p.First.Input
		s.FirstRead += p.First.Read
		s.PriorInput += p.PriorSized.Input
		s.PriorRead += p.PriorSized.Read
		s.GrowthInput += p.Growth.Input
		s.GrowthRead += p.Growth.Read
	}
	filtered := stages[:0]
	for _, st := range stages {
		if st.Input > 0 {
			filtered = append(filtered, st)
		}
	}
	return filtered
}
