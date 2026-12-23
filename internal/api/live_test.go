package api

import (
	"context"
	"errors"
	"net/http"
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
	pool.SetModelPolicy(func(s string) string { return s }, func(string) int { return 4 }, 4)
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
}
