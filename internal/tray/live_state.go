package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/review"
)

const (
	trayMaxStreamEntries = 300
	streamRedrawInterval = 120 * time.Millisecond
)

type streamEntry struct {
	review.LiveStreamEntry
	gapBefore bool
}

type workerStreamState struct {
	workerID    string
	worker      *review.LiveWorker
	entries     []streamEntry
	lastSeq     uint64
	loading     bool
	connected   bool
	eof         bool
	err         error
	stepsOnly   bool
	cancel      context.CancelFunc
	gen         uint64
	rev         uint64
	redrawTimer *time.Timer
}

type workerStreamView struct {
	gen       uint64
	rev       uint64
	workerID  string
	worker    *review.LiveWorker
	entries   []streamEntry
	loading   bool
	connected bool
	eof       bool
	err       error
	stepsOnly bool
}

func isNotFoundAPIError(err error) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func (m *Model) liveSnapshot() (api.LiveSnapshot, panelFreshness, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := m.live
	snap.Pool.Buckets = append([]review.PoolBucketSnapshot(nil), m.live.Pool.Buckets...)
	snap.PRs = append([]api.LivePR(nil), m.live.PRs...)
	snap.Workers = append([]review.LiveWorker(nil), m.live.Workers...)
	return snap, m.liveFresh, m.liveUnsupported
}

func (m *Model) liveWorkersForAttempt(attemptID string) []review.LiveWorker {
	if attemptID == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.liveUnsupported {
		return nil
	}
	var out []review.LiveWorker
	for _, w := range m.live.Workers {
		if w.AttemptID == attemptID {
			out = append(out, w)
		}
	}
	return out
}

func (m *Model) refreshLiveAsync() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		defer cancel()
		snap, err := m.client.Live(ctx)
		m.mu.Lock()
		if isNotFoundAPIError(err) {
			m.liveUnsupported = true
			m.live = api.LiveSnapshot{}
			m.liveFresh.err = nil
		} else {
			if err == nil {
				m.liveUnsupported = false
				m.live = snap
			}
			m.liveFresh.record(err)
		}
		redraw := m.Redraw
		m.mu.Unlock()
		if redraw != nil {
			redraw()
		}
	}()
}

func (m *Model) workerStreamSnapshot() workerStreamView {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.stream
	var workerCopy *review.LiveWorker
	if s.worker != nil {
		cp := *s.worker
		cp.ActiveTools = append([]string(nil), s.worker.ActiveTools...)
		workerCopy = &cp
	}
	entries := append([]streamEntry(nil), s.entries...)
	return workerStreamView{
		gen:       s.gen,
		rev:       s.rev,
		workerID:  s.workerID,
		worker:    workerCopy,
		entries:   entries,
		loading:   s.loading,
		connected: s.connected,
		eof:       s.eof,
		err:       s.err,
		stepsOnly: s.stepsOnly,
	}
}

func (m *Model) setStreamStepsOnly(stepsOnly bool) {
	m.mu.Lock()
	if m.stream.stepsOnly != stepsOnly {
		m.stream.stepsOnly = stepsOnly
		m.stream.rev++
	}
	m.mu.Unlock()
}

func (m *Model) openWorkerStream(worker review.LiveWorker) {
	m.mu.Lock()
	m.stopWorkerStreamLocked()
	m.stream.gen++
	m.stream.rev++
	gen := m.stream.gen
	cp := worker
	cp.ActiveTools = append([]string(nil), worker.ActiveTools...)
	m.stream.workerID = worker.ID
	m.stream.worker = &cp
	m.stream.entries = nil
	m.stream.lastSeq = 0
	m.stream.connected = false
	m.stream.eof = false
	m.stream.err = nil
	ctx, cancel := context.WithCancel(context.Background())
	m.stream.cancel = cancel
	m.stream.loading = true
	redraw := m.Redraw
	m.mu.Unlock()
	if redraw != nil {
		redraw()
	}

	go func() {
		err := m.client.StreamWorker(ctx, worker.ID, func(pkt review.LiveStreamPacket) {
			m.applyWorkerStreamPacket(gen, pkt)
		})
		m.mu.Lock()
		if m.stream.gen != gen {
			m.mu.Unlock()
			return
		}
		m.stream.loading = false
		if err != nil && !errors.Is(err, context.Canceled) {
			m.stream.connected = false
			m.stream.err = err
			m.stream.rev++
		} else if err == nil {
			m.stream.eof = true
			m.stream.rev++
		}
		if m.stream.redrawTimer != nil {
			m.stream.redrawTimer.Stop()
			m.stream.redrawTimer = nil
		}
		redraw := m.Redraw
		m.mu.Unlock()
		if redraw != nil {
			redraw()
		}
	}()
}

func (m *Model) applyWorkerStreamPacket(gen uint64, pkt review.LiveStreamPacket) {
	m.mu.Lock()
	if m.stream.gen != gen {
		m.mu.Unlock()
		return
	}
	m.stream.loading = false
	m.stream.connected = true
	immediate := false
	switch pkt.Op {
	case "worker":
		if pkt.Worker != nil {
			cp := *pkt.Worker
			cp.ActiveTools = append([]string(nil), pkt.Worker.ActiveTools...)
			m.stream.worker = &cp
			immediate = true
		}
	case "add":
		if pkt.Entry != nil {
			gap := m.stream.lastSeq > 0 && pkt.Entry.Seq > m.stream.lastSeq+1
			if pkt.Entry.Seq > m.stream.lastSeq {
				m.stream.lastSeq = pkt.Entry.Seq
			}
			m.stream.entries = append(m.stream.entries, streamEntry{
				LiveStreamEntry: *pkt.Entry,
				gapBefore:       gap,
			})
			if len(m.stream.entries) > trayMaxStreamEntries {
				m.stream.entries = m.stream.entries[len(m.stream.entries)-trayMaxStreamEntries:]
			}
			m.stream.rev++
			if pkt.Entry.Kind != "reasoning" && pkt.Entry.Kind != "text" {
				immediate = true
			}
		}
	case "append":
		if pkt.Entry != nil {
			n := len(m.stream.entries)
			if n > 0 && m.stream.entries[n-1].Seq == pkt.Entry.Seq {
				m.stream.entries[n-1].Text += pkt.Entry.Text
				m.stream.entries[n-1].At = pkt.Entry.At
			} else {
				m.stream.entries = append(m.stream.entries, streamEntry{
					LiveStreamEntry: *pkt.Entry,
					gapBefore:       true,
				})
				if len(m.stream.entries) > trayMaxStreamEntries {
					m.stream.entries = m.stream.entries[len(m.stream.entries)-trayMaxStreamEntries:]
				}
			}
			if pkt.Entry.Seq > m.stream.lastSeq {
				m.stream.lastSeq = pkt.Entry.Seq
			}
			m.stream.rev++
		}
	case "truncate_turn":
		if pkt.Entry != nil {
			turn := pkt.Entry.Turn
			for len(m.stream.entries) > 0 {
				last := m.stream.entries[len(m.stream.entries)-1]
				if last.Turn != turn || (last.Kind != "reasoning" && last.Kind != "text") {
					break
				}
				m.stream.entries = m.stream.entries[:len(m.stream.entries)-1]
			}
			m.stream.rev++
			immediate = true
		}
	case "eof":
		if pkt.Worker != nil {
			cp := *pkt.Worker
			cp.ActiveTools = append([]string(nil), pkt.Worker.ActiveTools...)
			m.stream.worker = &cp
		}
		m.stream.eof = true
		m.stream.rev++
		immediate = true
	}
	if immediate {
		if m.stream.redrawTimer != nil {
			m.stream.redrawTimer.Stop()
			m.stream.redrawTimer = nil
		}
		redraw := m.Redraw
		m.mu.Unlock()
		if redraw != nil {
			redraw()
		}
		return
	}
	m.scheduleStreamRedrawLocked(gen)
	m.mu.Unlock()
}

func (m *Model) scheduleStreamRedrawLocked(gen uint64) {
	if m.Redraw == nil || m.stream.redrawTimer != nil {
		return
	}
	m.stream.redrawTimer = time.AfterFunc(streamRedrawInterval, func() {
		m.mu.Lock()
		if m.stream.gen != gen {
			m.mu.Unlock()
			return
		}
		m.stream.redrawTimer = nil
		redraw := m.Redraw
		m.mu.Unlock()
		if redraw != nil {
			redraw()
		}
	})
}

func (m *Model) closeWorkerStream() {
	m.mu.Lock()
	changed := m.stream.workerID != "" || m.stream.cancel != nil
	m.stopWorkerStreamLocked()
	m.stream.workerID = ""
	m.stream.worker = nil
	m.stream.entries = nil
	m.stream.lastSeq = 0
	m.stream.loading = false
	m.stream.connected = false
	m.stream.eof = false
	m.stream.err = nil
	redraw := m.Redraw
	m.mu.Unlock()
	if changed && redraw != nil {
		redraw()
	}
}

func (m *Model) stopWorkerStreamLocked() {
	if m.stream.cancel != nil {
		m.stream.cancel()
		m.stream.cancel = nil
	}
	if m.stream.redrawTimer != nil {
		m.stream.redrawTimer.Stop()
		m.stream.redrawTimer = nil
	}
	m.stream.gen++
}

func effectivePRConcurrency(status api.Status) int {
	if status.Concurrency > 0 {
		return status.Concurrency
	}
	return 2
}

func poolBucketsTooltip(buckets []review.PoolBucketSnapshot) string {
	if len(buckets) == 0 {
		return ""
	}
	lines := make([]string, 0, len(buckets))
	for _, b := range buckets {
		line := fmt.Sprintf("%s: %d", b.Model, b.Active)
		if b.Limit > 0 {
			line = fmt.Sprintf("%s: %d/%d", b.Model, b.Active, b.Limit)
		}
		if b.Waiting > 0 {
			line += fmt.Sprintf(" (+%d)", b.Waiting)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
