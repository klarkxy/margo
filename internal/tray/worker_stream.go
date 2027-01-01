package tray

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/review"
)

const maxStreamEntries = 300

type streamEntry struct {
	review.LiveStreamEntry
	gapBefore bool
}

type streamSnapshot struct {
	worker                      review.LiveWorker
	entries                     []streamEntry
	connected, ended, truncated bool
	reconnecting                int
	err                         error
	revision                    uint64
}

type workerFeed struct {
	mu sync.Mutex
	streamSnapshot
	entriesSnap       []streamEntry
	lastSeq           uint64
	redraw            *time.Timer
	cancel            context.CancelFunc
	pr                string
	epoch, generation uint64
	viewer            streamViewer
}

func (app *App) activeWorkerFeed() *workerFeed {
	app.mu.Lock()
	defer app.mu.Unlock()
	return app.workerFeed
}

func (app *App) closeWorkerLocked() {
	if feed := app.workerFeed; feed != nil {
		feed.cancel()
		app.workerFeed = nil
	}
}

func (app *App) closeWorkerStream() {
	app.mu.Lock()
	app.closeWorkerLocked()
	app.mu.Unlock()
}

func sameLiveWorker(a, b review.LiveWorker) bool {
	return a.ID == b.ID && a.AttemptID == b.AttemptID && a.PassID == b.PassID
}

func (app *App) openWorkerStream(pr string, worker review.LiveWorker) {
	if worker.ID == "" || worker.AttemptID == "" || !app.snap.Online || app.snap.accountPending || app.exiting ||
		worker.PR != "" && !strings.EqualFold(worker.PR, pr) {
		return
	}
	app.mu.Lock()
	if !app.visible || app.last != nil && app.last.accountEpoch != app.snap.accountEpoch {
		app.mu.Unlock()
		return
	}
	app.closeWorkerLocked()
	ctx, cancel := context.WithCancel(context.Background())
	feed := &workerFeed{pr: pr, epoch: app.snap.accountEpoch, generation: app.snap.generation, cancel: cancel,
		streamSnapshot: streamSnapshot{worker: worker}, viewer: streamViewer{open: true, follow: true}}
	app.workerFeed = feed
	app.mu.Unlock()
	app.requestRedraw()
	go app.followWorker(ctx, feed, worker)
}

const maxWorkerReconnects = 3

func retryWorkerRead(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errStreamChanged) {
		return false
	}
	var response *api.Error
	if errors.As(err, &response) {
		return response.Status == 408 || response.Status == 429 || response.Status >= 500 && response.Status <= 599
	}
	var network net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network)
}

func (app *App) followWorker(ctx context.Context, feed *workerFeed, worker review.LiveWorker) {
	defer feed.cancel()
	var err error
	for reconnect := 0; ; reconnect++ {
		if reconnect > 0 {
			feed.mu.Lock()
			feed.connected = false
			feed.reconnecting = reconnect
			feed.mu.Unlock()
			app.requestRedraw()
			timer := time.NewTimer((1 << uint(reconnect-1)) * 500 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if app.activeWorkerFeed() != feed || !app.currentAccount(feed.epoch) {
				return
			}
		}
		expectReplay := reconnect > 0
		var staging *workerFeed
		var replayTarget uint64
		err = app.client.StreamWorker(ctx, worker.ID, func(packet review.LiveStreamPacket) {
			feed.mu.Lock()
			defer feed.mu.Unlock()
			if ctx.Err() != nil || feed.ended {
				return
			}
			meta := packet.Worker
			if expectReplay && (packet.Op != "worker" || meta == nil) ||
				meta != nil && (!sameLiveWorker(*meta, worker) || meta.PR != "" && !strings.EqualFold(meta.PR, feed.pr)) {
				feed.err = errStreamChanged
				feed.reconnecting = 0
				feed.cancel()
				return
			}
			if expectReplay {
				expectReplay = false
				staging = &workerFeed{streamSnapshot: streamSnapshot{worker: *meta}}
				replayTarget = max(meta.EventCount, feed.lastSeq)
			}
			if staging != nil {
				staging.apply(packet)
				replayDone := staging.lastSeq >= replayTarget ||
					packet.Op == "eof" || packet.Op == "append" || packet.Op == "truncate_turn" ||
					(packet.Op == "worker" && staging.revision > 1)
				if !replayDone {
					return
				}
				feed.worker = staging.worker
				feed.entries = staging.entries
				feed.entriesSnap = nil
				feed.lastSeq = staging.lastSeq
				feed.truncated = staging.truncated
				feed.connected = true
				feed.ended = staging.ended
				feed.reconnecting = 0
				feed.revision++
				staging = nil
			} else {
				feed.apply(packet)
			}
			if feed.redraw == nil {
				feed.redraw = time.AfterFunc(90*time.Millisecond, func() {
					feed.mu.Lock()
					feed.redraw = nil
					feed.mu.Unlock()
					if ctx.Err() == nil {
						app.requestRedraw()
					}
				})
			}
		})
		feed.mu.Lock()
		if feed.redraw != nil {
			feed.redraw.Stop()
			feed.redraw = nil
		}
		finished := feed.ended || feed.err != nil || ctx.Err() != nil
		feed.mu.Unlock()
		if err == nil && !finished {
			err = io.ErrUnexpectedEOF
		}
		if finished || reconnect >= maxWorkerReconnects || !retryWorkerRead(err) {
			break
		}
	}
	feed.mu.Lock()
	feed.reconnecting = 0
	if feed.err == nil && !feed.ended {
		feed.err = err
	}
	feed.mu.Unlock()
	if app.activeWorkerFeed() == feed {
		app.requestRedraw()
	}
}

func (feed *workerFeed) snapshot() streamSnapshot {
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if feed.entriesSnap == nil && len(feed.entries) > 0 {
		feed.entriesSnap = slices.Clone(feed.entries)
	}
	view := feed.streamSnapshot
	view.entries = feed.entriesSnap
	return view
}

func streamText(kind string) bool { return kind == "text" || kind == "reasoning" }

func (feed *workerFeed) apply(packet review.LiveStreamPacket) {
	feed.connected = true
	entry := packet.Entry
	count := len(feed.entries)
	switch packet.Op {
	case "worker", "eof":
		if packet.Worker != nil {
			feed.worker = *packet.Worker
		}
		feed.ended = packet.Op == "eof"
	case "add", "append":
		if entry == nil || entry.Seq < feed.lastSeq {
			return
		}
		if packet.Op == "append" && count > 0 && feed.entries[count-1].Seq == entry.Seq {
			last := &feed.entries[count-1]
			last.Text += entry.Text
			last.At = entry.At
		} else {
			if entry.Seq == feed.lastSeq && feed.lastSeq != 0 {
				return
			}
			gap := packet.Op == "append" || entry.Seq > feed.lastSeq+1
			feed.entries = append(feed.entries, streamEntry{*entry, gap})
			feed.lastSeq = entry.Seq
			if len(feed.entries) > maxStreamEntries {
				feed.entries[0] = streamEntry{}
				feed.entries = feed.entries[1:]
				feed.truncated = true
			}
		}
		feed.entriesSnap = nil
	case "truncate_turn":
		if entry == nil {
			return
		}
		for count > 0 && feed.entries[count-1].Turn == entry.Turn && streamText(feed.entries[count-1].Kind) {
			count--
		}
		if count < len(feed.entries) {
			feed.entries = slices.Delete(feed.entries, count, len(feed.entries))
			feed.entriesSnap = nil
		}
	default:
		return
	}
	feed.revision++
}

func coalesceStreamEntries(entries []streamEntry, stepsOnly bool) []streamEntry {
	rows := make([]streamEntry, 0, len(entries))
	for start := 0; start < len(entries); {
		entry := entries[start]
		start++
		if streamText(entry.Kind) {
			if stepsOnly {
				continue
			}
			var text strings.Builder
			text.WriteString(entry.Text)
			for start < len(entries) && !entries[start].gapBefore && entries[start].Kind == entry.Kind && entries[start].Turn == entry.Turn {
				text.WriteString(entries[start].Text)
				entry.At = entries[start].At
				start++
			}
			entry.Text = text.String()
			if strings.TrimSpace(entry.Text) == "" {
				continue
			}
		}
		rows = append(rows, entry)
	}
	return rows
}
