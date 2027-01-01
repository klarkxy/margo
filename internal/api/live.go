package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
)

type LivePR struct {
	PR             string                 `json:"pr"`
	Title          string                 `json:"title,omitempty"`
	AttemptID      string                 `json:"attempt_id"`
	Stage          string                 `json:"stage,omitempty"`
	Model          string                 `json:"model,omitempty"`
	Trigger        string                 `json:"trigger,omitempty"`
	StartedAt      time.Time              `json:"started_at"`
	StageAt        time.Time              `json:"stage_at,omitempty,omitzero"`
	ActiveWorkers  int                    `json:"active_workers"`
	WaitingWorkers int                    `json:"waiting_workers"`
	TotalWorkers   int                    `json:"total_workers"`
	Directions     []review.LiveDirection `json:"directions,omitempty"`
}

type LiveSnapshot struct {
	PRConcurrency int                 `json:"pr_concurrency"`
	PRRunning     int                 `json:"pr_running"`
	PRReady       int                 `json:"pr_ready"`
	Pool          review.PoolSnapshot `json:"pool"`
	PRs           []LivePR            `json:"prs"`
	Workers       []review.LiveWorker `json:"workers"`
}

func (h *Handler) registerLive() {
	h.mux.HandleFunc("GET /api/live", func(w http.ResponseWriter, r *http.Request) {
		snap := h.engine.Snapshot()
		ready := 0
		for _, pv := range snap.PRs {
			if pv.Action == policy.ActionRun {
				ready++
			}
		}
		var poolSnap review.PoolSnapshot
		if h.pool != nil {
			poolSnap = h.pool.Snapshot()
		}
		workers := []review.LiveWorker{}
		if h.live != nil {
			if list := h.live.Snapshot(); len(list) > 0 {
				workers = list
			}
		}
		type workerCounts struct {
			active, waiting, total int
		}
		countsByAttempt := map[string]*workerCounts{}
		for _, worker := range workers {
			if worker.State.Terminal() {
				continue
			}
			c := countsByAttempt[worker.AttemptID]
			if c == nil {
				c = &workerCounts{}
				countsByAttempt[worker.AttemptID] = c
			}
			c.total++
			if worker.State == review.WorkerQueued || worker.State == review.WorkerRetrying {
				c.waiting++
			} else {
				c.active++
			}
		}
		prs := []LivePR{}
		for _, pv := range snap.PRs {
			if pv.Running == nil {
				continue
			}
			a := pv.Running
			item := LivePR{
				PR:         pv.Key.String(),
				Title:      pv.Title,
				AttemptID:  a.ID,
				Stage:      a.Stage,
				Model:      a.Model,
				Trigger:    string(a.Trigger),
				StartedAt:  a.StartedAt,
				StageAt:    a.StageAt,
				Directions: h.live.Directions(a.ID),
			}
			if c := countsByAttempt[a.ID]; c != nil {
				item.ActiveWorkers = c.active
				item.WaitingWorkers = c.waiting
				item.TotalWorkers = c.total
			}
			prs = append(prs, item)
		}
		slices.SortFunc(prs, func(a, b LivePR) int {
			if !a.StartedAt.Equal(b.StartedAt) {
				if a.StartedAt.Before(b.StartedAt) {
					return -1
				}
				return 1
			}
			return strings.Compare(a.PR, b.PR)
		})
		writeJSON(w, http.StatusOK, LiveSnapshot{
			PRConcurrency: snap.Concurrency,
			PRRunning:     snap.Running,
			PRReady:       ready,
			Pool:          poolSnap,
			PRs:           prs,
			Workers:       workers,
		})
	})

	h.mux.HandleFunc("GET /api/live/workers/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		if h.live == nil {
			writeError(w, fmt.Errorf("%w: live stream unavailable", errNotFound))
			return
		}
		workerID := r.PathValue("id")
		workerSnap, replay, ch, unsub, ok := h.live.Subscribe(workerID)
		if !ok {
			writeError(w, fmt.Errorf("%w: worker %s", errNotFound, workerID))
			return
		}
		defer unsub()

		sw, ok := newSSEWriter(w)
		if !ok {
			return
		}

		ws := workerSnap
		if err := sw.send(review.LiveStreamPacket{Op: "worker", Worker: &ws}); err != nil {
			return
		}
		for i := range replay {
			entry := replay[i]
			if err := sw.send(review.LiveStreamPacket{Op: "add", Entry: &entry}); err != nil {
				return
			}
		}
		if workerSnap.State.Terminal() {
			_ = sw.send(review.LiveStreamPacket{Op: "eof", Worker: &ws})
			return
		}

		var lastSentSeq uint64
		if len(replay) > 0 {
			lastSentSeq = replay[len(replay)-1].Seq
		}
		serveSSE(r.Context(), sw, ch, func(pkt review.LiveStreamPacket) (bool, error) {
			if pkt.Entry != nil && pkt.Entry.Seq > lastSentSeq {
				lastSentSeq = pkt.Entry.Seq
			}
			if err := sw.send(pkt); err != nil {
				return false, err
			}
			return pkt.Op == "eof", nil
		}, func() {
			if finalSnap, finalEntry, ok := h.live.WorkerTerminal(workerID); ok {
				if finalEntry != nil && finalEntry.Seq > lastSentSeq {
					_ = sw.send(review.LiveStreamPacket{Op: "add", Entry: finalEntry})
				}
				_ = sw.send(review.LiveStreamPacket{Op: "worker", Worker: &finalSnap})
				_ = sw.send(review.LiveStreamPacket{Op: "eof", Worker: &finalSnap})
			}
		})
	})
}

func (c *Client) Live(ctx context.Context) (LiveSnapshot, error) {
	var out LiveSnapshot
	return out, c.do(ctx, http.MethodGet, "/api/live", nil, &out)
}

func (c *Client) StreamWorker(ctx context.Context, workerID string, onPacket func(review.LiveStreamPacket)) error {
	path := "/api/live/workers/" + url.PathEscape(workerID) + "/stream"
	return streamSSE(ctx, c, path, 1<<20, func(pkt review.LiveStreamPacket) bool {
		if onPacket != nil {
			onPacket(pkt)
		}
		return pkt.Op == "eof"
	})
}
