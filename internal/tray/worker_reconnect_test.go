package tray

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/review"
)

func init() {
	extraShots["worker-stream-reconnecting"] = func(a *App) {
		showSampleWorkerStream(a)
		a.workerFeed.connected = false
		a.workerFeed.reconnecting = 2
	}
}

func TestWorkerRecoversFromLostStream(t *testing.T) {
	for _, mode := range []string{"resume", "superseded", "no identity", "close", "expired"} {
		t.Run(mode, func(t *testing.T) {
			client := sampleClient()
			var tries atomic.Int32
			client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
				attempt := tries.Add(1)
				meta := review.LiveWorker{ID: id, AttemptID: "att-run", PR: sampleStreamPR, State: review.WorkerStreaming}
				send := func(text string) {
					emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "text", Turn: 1, Text: text}})
				}
				if attempt == 1 {
					emit(review.LiveStreamPacket{Op: "worker", Worker: &meta})
					send("incomplete")
					return io.ErrUnexpectedEOF
				}
				switch mode {
				case "superseded":
					meta.AttemptID = "different"
				case "expired":
					return &api.Error{Status: 404}
				case "no identity":
					send("unverified")
					return ctx.Err()
				}
				emit(review.LiveStreamPacket{Op: "worker", Worker: &meta})
				send("replayed")
				emit(review.LiveStreamPacket{Op: "append", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "text", Turn: 1, Text: " once"}})
				meta.State = review.WorkerDone
				emit(review.LiveStreamPacket{Op: "eof", Worker: &meta})
				return nil
			}
			app, window := newWindow(t, client)
			defer app.closeWorkerStream()
			showSampleDirections(app)
			app.openWorkerStream(sampleStreamPR, app.snap.Live.Workers[0])
			syncFrame(app, window)
			framesUntil(t, window, func() bool { return window.HasText(app.Tf("stream.reconnecting", 1, maxWorkerReconnects)) })
			if !window.HasText("incomplete") {
				t.Fatal("lost last output while reconnecting")
			}
			if mode == "close" {
				click(t, window, app.T("common.close"))
				time.Sleep(550 * time.Millisecond)
				if tries.Load() != 1 || app.activeWorkerFeed() != nil {
					t.Fatal("closed viewer resubscribed")
				}
				return
			}
			feed := app.activeWorkerFeed()
			wantBanner := app.T("pr.changed")
			switch mode {
			case "resume":
				wantBanner = app.T("stream.ended")
			case "expired":
				wantBanner = app.T("stream.expired")
			}
			framesUntil(t, window, func() bool {
				view := feed.snapshot()
				return view.reconnecting == 0 && (view.ended || view.err != nil) && window.HasText(wantBanner)
			})
			got := feed.snapshot()
			if tries.Load() != 2 || got.reconnecting != 0 {
				t.Fatalf("unexpected retries: %d, %+v", tries.Load(), got)
			}
			switch mode {
			case "resume":
				if !got.ended || len(got.entries) != 1 || got.entries[0].Text != "replayed once" || window.HasText("incomplete") || !window.HasText(app.T("stream.ended")) {
					t.Fatalf("partial data duplicated: %+v", got)
				}
			case "expired":
				if !window.HasText(app.T("stream.expired")) || !window.HasText("incomplete") {
					t.Fatal(window.Texts())
				}
			default:
				if !errors.Is(got.err, errStreamChanged) || window.HasText("replayed") || window.HasText("unverified") {
					t.Fatal(window.Texts())
				}
			}
		})
	}
}

func TestWorkerPartialReplayDropPreservesPreviousOutput(t *testing.T) {
	client := sampleClient()
	var tries atomic.Int32
	client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
		attempt := tries.Add(1)
		meta := review.LiveWorker{ID: id, AttemptID: "att-run", PR: sampleStreamPR, State: review.WorkerStreaming, EventCount: 2}
		switch attempt {
		case 1:
			emit(review.LiveStreamPacket{Op: "worker", Worker: &meta})
			emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "status", Turn: 1, Text: "step-one"}})
			emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 2, Kind: "status", Turn: 1, Text: "step-two"}})
			return io.ErrUnexpectedEOF
		case 2:
			meta.EventCount = 3
			emit(review.LiveStreamPacket{Op: "worker", Worker: &meta})
			emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "status", Turn: 1, Text: "partial-only"}})
			return io.ErrUnexpectedEOF
		default:
			return &api.Error{Status: 404}
		}
	}
	app, window := newWindow(t, client)
	defer app.closeWorkerStream()
	showSampleDirections(app)
	app.openWorkerStream(sampleStreamPR, app.snap.Live.Workers[0])
	syncFrame(app, window)
	framesUntil(t, window, func() bool {
		return window.HasText(app.Tf("stream.reconnecting", 1, maxWorkerReconnects))
	})
	if !window.HasText("step-one") || !window.HasText("step-two") {
		t.Fatalf("missing initial entries during first reconnect: %v", window.Texts())
	}
	feed := app.activeWorkerFeed()
	framesUntil(t, window, func() bool {
		view := feed.snapshot()
		return view.reconnecting == 0 && view.err != nil && window.HasText(app.T("stream.expired"))
	})
	if tries.Load() != 3 {
		t.Fatalf("unexpected retry count: %d", tries.Load())
	}
	if !window.HasText("step-one") || !window.HasText("step-two") || window.HasText("partial-only") {
		t.Fatalf("partial replay overwrote prior output: %v", window.Texts())
	}
}

func TestWorkerReconnectErrorClassification(t *testing.T) {
	for _, err := range []error{io.EOF, io.ErrUnexpectedEOF, context.DeadlineExceeded, &api.Error{Status: 408}, &api.Error{Status: 429}, &api.Error{Status: 503}} {
		if !retryWorkerRead(err) {
			t.Errorf("not retried: %v", err)
		}
	}
	for _, err := range []error{nil, context.Canceled, &api.Error{Status: 401}, &api.Error{Status: 403}, &api.Error{Status: 404}, errStreamChanged} {
		if retryWorkerRead(err) {
			t.Errorf("unsafe resubscription: %v", err)
		}
	}
}
