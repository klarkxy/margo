package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestLiveSnapshotAndWorkerStreamSSE(t *testing.T) {
	dir := t.TempDir()
	st, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	pool := review.NewWorkerPool(4)
	pool.SetPolicy(4, func(s string) string { return s }, func(string) int { return 4 })
	live := review.NewLiveTracker()
	eng, err := engine.New(engine.Options{
		Store: st,
		Book:  book,
		Pool:  pool,
		LoadConfig: func() (store.Config, error) {
			cfg := store.DefaultConfig()
			cfg.Concurrency = 2
			return cfg, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	h := NewServer(Backend{Engine: eng, Pool: pool, Live: live})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := ListenIn(ctx, h, "127.0.0.1:0", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := NewClient("http://"+addr, h.token)

	// Start a live worker and push initial + subsequent streaming events.
	w := live.StartWorker("att-1", "o/r#7", "reviewer-d1", "reviewer", "1. Safety", "p/model-a")
	w.SlotAcquired("p/model-a", false)
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "initial "})

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Workers == nil || status.Workers.Limit != 4 {
		t.Fatalf("status.Workers = %+v, want limit 4", status.Workers)
	}

	snap, err := client.Live(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Pool.Limit != 4 || len(snap.Workers) != 1 || snap.Workers[0].ID != "att-1:reviewer-d1" {
		t.Fatalf("live snapshot = %+v", snap)
	}

	// Transitioning to WorkerRetrying exposes retry metadata and keeps the stream open.
	w.Retrying(1, 3, 5*time.Second, errors.New("stream closed"))
	retrySnap, err := client.Live(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(retrySnap.Workers) != 1 || retrySnap.Workers[0].State != review.WorkerRetrying || retrySnap.Workers[0].Retry != 1 || retrySnap.Workers[0].MaxRetries != 3 {
		t.Fatalf("retrying snapshot = %+v", retrySnap.Workers)
	}
	w.SlotAcquired("p/model-a", false)
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "initial "})

	// Missing worker returns 404.
	err = client.StreamWorker(ctx, "nonexistent", nil)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("missing worker stream err = %v, want 404", err)
	}

	// Stream active worker: receive replay, live delta, and terminal EOF.
	packets := make(chan review.LiveStreamPacket, 32)
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- client.StreamWorker(ctx, snap.Workers[0].ID, func(pkt review.LiveStreamPacket) {
			packets <- pkt
		})
	}()

	// Wait until initial replay arrives before emitting live delta and finish.
	sawInitial := false
	deadline := time.After(3 * time.Second)
	for !sawInitial {
		select {
		case pkt := <-packets:
			if pkt.Op == "add" && pkt.Entry != nil && pkt.Entry.Text == "initial " {
				sawInitial = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial replay packet")
		}
	}

	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "delta"})
	w.Finish(nil)

	select {
	case err := <-streamDone:
		if err != nil {
			t.Fatalf("StreamWorker returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for StreamWorker EOF")
	}

	close(packets)
	sawDelta := false
	sawEOF := false
	for pkt := range packets {
		if pkt.Op == "append" && pkt.Entry != nil && pkt.Entry.Text == "delta" {
			sawDelta = true
		}
		if pkt.Op == "eof" && pkt.Worker != nil && pkt.Worker.State == review.WorkerDone {
			sawEOF = true
		}
	}
	if !sawDelta || !sawEOF {
		t.Fatalf("stream missing expected events: sawDelta=%v sawEOF=%v", sawDelta, sawEOF)
	}

	// Slow subscriber whose channel overflows still receives terminal worker state + eof.
	w2 := live.StartWorker("att-2", "o/r#8", "reviewer-d2", "reviewer", "2. Burst", "p/model-a")
	w2.SlotAcquired("p/model-a", false)
	w2.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
	// Block reading in callback until burst + Finish complete.
	firstPacket := make(chan struct{})
	releaseReader := make(chan struct{})
	var finalPkt *review.LiveWorker
	var gotEOF bool
	burstDone := make(chan error, 1)
	go func() {
		var once bool
		burstDone <- client.StreamWorker(ctx, "att-2:reviewer-d2", func(pkt review.LiveStreamPacket) {
			if !once {
				once = true
				close(firstPacket)
				<-releaseReader
			}
			if pkt.Worker != nil {
				cp := *pkt.Worker
				finalPkt = &cp
			}
			if pkt.Op == "eof" {
				gotEOF = true
			}
		})
	}()
	select {
	case <-firstPacket:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first burst packet")
	}
	for i := 0; i < 200; i++ {
		w2.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventToolStart, Turn: 1, ToolID: "t", Tool: "read_files", ArgsSummary: "a.go"})
	}
	w2.Finish(errors.New("boom"))
	close(releaseReader)
	select {
	case err := <-burstDone:
		if err != nil {
			t.Fatalf("burst StreamWorker returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for burst StreamWorker completion")
	}
	if !gotEOF || finalPkt == nil || finalPkt.State != review.WorkerFailed {
		t.Fatalf("slow subscriber missed terminal state: gotEOF=%v final=%+v", gotEOF, finalPkt)
	}

	// Premature server close without eof packet returns io.ErrUnexpectedEOF.
	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"op\":\"worker\",\"worker\":{\"id\":\"x\"}}\n\n"))
	}))
	defer truncated.Close()
	truncClient := NewClient(truncated.URL, "tok")
	if err := truncClient.StreamWorker(ctx, "x", nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated stream err = %v, want io.ErrUnexpectedEOF", err)
	}
}
