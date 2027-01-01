package review

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestLiveDirectionsSurviveWorkerEviction(t *testing.T) {
	tracker := NewLiveTracker()
	now := time.Now()
	tracker.now = func() time.Time { return now }
	plan := []Direction{
		{Name: "scope", Focus: "review coverage", Questions: []string{"Covered?"}, Files: []string{"main.go", ".env.local"}},
		{Name: "queue"}, {Name: "replay"}, {Name: "pending"},
	}
	clearPlan := tracker.trackDirections("first", plan)
	worker := tracker.StartWorker("first", "o/r#1", "reviewer-d1", "reviewer", "1. scope", "model")
	worker.Finish(nil)
	tracker.finishDirection("first", &reviewerOutcome{group: 1})
	tracker.finishDirection("first", &reviewerOutcome{group: 2, reused: true})
	tracker.finishDirection("first", &reviewerOutcome{group: 3, err: context.DeadlineExceeded})
	now = now.Add(2 * time.Minute)
	if len(tracker.Snapshot()) != 0 || tracker.Directions("second") != nil {
		t.Fatal("unexpected retained worker or plan from another attempt")
	}
	rows := tracker.Directions("first")
	if len(rows) != 4 || rows[0].WorkerName != "reviewer-d1" || rows[0].Label != "1. scope" || rows[0].State != "done" ||
		rows[1].State != "reused" || rows[2].State != "failed" || rows[3].State != "" || len(rows[0].Files) != 1 {
		t.Fatalf("directions = %+v", rows)
	}
	rows[0].Questions[0] = "changed"
	plan[0].Files[0] = "changed"
	if row := tracker.Directions("first")[0]; row.Questions[0] != "Covered?" || row.Files[0] != "main.go" {
		t.Fatal("mutable plan leaked")
	}
	clearPlan()
	if tracker.Directions("first") != nil {
		t.Fatal("plan retained beyond review")
	}
}

func TestLiveDirectionPassSurvivesWorkerEviction(t *testing.T) {
	tracker := NewLiveTracker()
	now := time.Now()
	tracker.now = func() time.Time { return now }
	seen := map[uint64]bool{}
	for pass := range 3 {
		clearPlan := tracker.trackDirections("run", []Direction{{Name: "scope"}})
		d := tracker.Directions("run")[0]
		if d.PassID == 0 || seen[d.PassID] {
			t.Fatalf("pass %d reused a plan identity: %+v", pass, d)
		}
		seen[d.PassID] = true
		w := tracker.StartWorker("run", "acme/app#1", d.WorkerName, "reviewer", d.Label, "example/model")
		w.Finish(nil)
		meta, _, _, _, ok := tracker.Subscribe(w.id)
		if !ok || meta.PassID != d.PassID || pass == 0 && meta.ID != "run:reviewer-d1" {
			t.Fatalf("pass %d worker = %+v, plan = %+v", pass, meta, d)
		}
		clearPlan()
		if pass == 1 {
			now = now.Add(2 * time.Minute)
			if len(tracker.Snapshot()) != 0 {
				t.Fatal("replays did not expire")
			}
		}
	}
}

func TestWorkerPoolSnapshotReportsBucketsAndWaiters(t *testing.T) {
	pool := NewWorkerPool(3)
	pool.SetPolicy(
		3,
		func(ep string) string { return ep },
		func(ep string) int {
			if ep == "p/fast" {
				return 1
			}
			return 2
		},
	)

	idle := pool.Snapshot()
	if idle.Active != 0 || idle.Waiting != 0 || idle.Limit != 3 || len(idle.Buckets) != 0 {
		t.Fatalf("idle snapshot = %+v", idle)
	}

	lane := &poolLane{}
	ep1, err := pool.acquire(context.Background(), slotRequest{lane: lane, home: "p/fast"})
	if err != nil || ep1.endpoint != "p/fast" || ep1.bucket != "p/fast" {
		t.Fatalf("acquire 1 = %+v, %v", ep1, err)
	}
	defer pool.releaseBucket(lane, ep1.bucket)

	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	waitErr := make(chan error, 1)
	go func() {
		_, err := pool.acquire(waitCtx, slotRequest{lane: &poolLane{}, home: "p/fast"})
		waitErr <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := pool.Snapshot()
		if snap.Waiting == 1 {
			if snap.Active != 1 || snap.Limit != 3 || len(snap.Buckets) != 1 {
				t.Fatalf("active snapshot = %+v", snap)
			}
			b := snap.Buckets[0]
			if b.Model != "p/fast" || b.Active != 1 || b.Waiting != 1 || b.Limit != 1 {
				t.Fatalf("bucket = %+v", b)
			}
			cancelWait()
			err := <-waitErr
			_ = err
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waiter never registered in snapshot: %+v", pool.Snapshot())
}

func TestLiveTrackerLifecycleCoalescingAndReplay(t *testing.T) {
	now := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	tracker := NewLiveTracker()
	tracker.now = func() time.Time { return now }

	w := tracker.StartWorker("att-1", "o/r#42", "reviewer-d1", "reviewer", "1. Concurrency", "p/home")
	snap := tracker.Snapshot()
	if len(snap) != 1 || snap[0].State != WorkerQueued || snap[0].Model != "p/home" {
		t.Fatalf("queued snap = %+v", snap)
	}

	w.SlotAcquired("p/overflow", true)
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventReasoningDelta, Turn: 1, Text: "checking "})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventReasoningDelta, Turn: 1, Text: "locks"})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventToolStart, Turn: 1, ToolID: "tc1", Tool: "read_files", ArgsSummary: "internal/review/pool.go"})

	worker, replay, ch, unsub, ok := tracker.Subscribe(snap[0].ID)
	if !ok {
		t.Fatal("expected subscribe to find active worker")
	}
	defer unsub()
	if worker.State != WorkerTool || !worker.Spilled || worker.Model != "p/overflow" || worker.Turn != 1 {
		t.Fatalf("worker meta = %+v", worker)
	}
	if len(worker.ActiveTools) != 1 || worker.ActiveTools[0] != "read_files" {
		t.Fatalf("active tools = %+v", worker.ActiveTools)
	}
	// Expect coalesced reasoning entry in replay.
	foundReasoning := false
	for _, entry := range replay {
		if entry.Kind == "reasoning" && entry.Text == "checking locks" {
			foundReasoning = true
		}
	}
	if !foundReasoning {
		t.Fatalf("coalesced reasoning missing from replay: %+v", replay)
	}

	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventToolDone, Turn: 1, ToolID: "tc1", Tool: "read_files", DurationMs: 45})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "hello "})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "world"})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnDone, Turn: 1, StopReason: "end_turn", Usage: &llm.Usage{UncachedInput: 100, Output: 25}})
	w.Finish(nil)

	var ops []string
	var sawAppend, sawUsage bool
	for pkt := range ch {
		ops = append(ops, pkt.Op)
		if pkt.Entry != nil && pkt.Entry.Kind == "turn_done" && pkt.Entry.Usage.UncachedInput == 100 && pkt.Entry.Usage.Output == 25 {
			sawUsage = true
		}
		if pkt.Op == "append" && pkt.Entry != nil && pkt.Entry.Text == "world" {
			sawAppend = true
		}
	}
	if !sawUsage {
		t.Fatal("turn usage missing from worker stream")
	}
	if !sawAppend {
		t.Fatalf("expected live append packet for coalesced delta, got ops=%v", ops)
	}

	doneSnap := tracker.Snapshot()
	if len(doneSnap) != 1 || doneSnap[0].State != WorkerDone || doneSnap[0].Usage == nil || doneSnap[0].Usage.Output != 25 {
		t.Fatalf("done snap = %+v", doneSnap)
	}

	// Retention pruning holds while a subscriber is still attached and prunes once unsubscribed.
	now = now.Add(liveFinishedRetention + time.Second)
	if kept := tracker.Snapshot(); len(kept) != 1 {
		t.Fatalf("expected active subscriber to protect finished worker from pruning, got %+v", kept)
	}
	unsub()
	if pruned := tracker.Snapshot(); len(pruned) != 0 {
		t.Fatalf("expected finished worker to prune after unsubscribe, got %+v", pruned)
	}

	// Failure state preserves sanitized error.
	w2 := tracker.StartWorker("att-2", "o/r#43", "survey", "survey", "", "p/home")
	w2.Finish(errors.New("upstream 502"))
	s2 := tracker.Snapshot()
	if len(s2) != 1 || s2[0].State != WorkerFailed || s2[0].Error != "upstream 502" {
		t.Fatalf("failed snap = %+v", s2)
	}
}

func TestWorkerPoolSnapshotIncludesIdleOverflowPoolMembers(t *testing.T) {
	pool := NewWorkerPool(16)
	pool.SetPolicy(
		16,
		func(ep string) string { return ep },
		func(string) int { return 8 },
	)
	pool.SetDefaultBuckets([]string{"p1/m1", "p2/m2"})

	lane := &poolLane{}
	ep, err := pool.acquire(context.Background(), slotRequest{lane: lane, home: "p1/m1"})
	if err != nil || ep.endpoint != "p1/m1" || ep.bucket != "p1/m1" {
		t.Fatalf("acquire = %+v, %v", ep, err)
	}
	defer pool.releaseBucket(lane, ep.bucket)

	snap := pool.Snapshot()
	if snap.Active != 1 || snap.Limit != 16 || len(snap.Buckets) != 2 {
		t.Fatalf("overflow pool snapshot = %+v, want active=1 limit=16 buckets=2", snap)
	}
	if snap.Buckets[0].Model != "p1/m1" || snap.Buckets[0].Active != 1 || snap.Buckets[1].Model != "p2/m2" || snap.Buckets[1].Active != 0 {
		t.Fatalf("unexpected buckets = %+v", snap.Buckets)
	}
	if pool.Limit() != 16 {
		t.Fatalf("pool.Limit() = %d, want 16", pool.Limit())
	}
}

func TestLiveTrackerChunksLargeDeltasAndClearsRetryTail(t *testing.T) {
	tracker := NewLiveTracker()
	w := tracker.StartWorker("att-1", "o/r#1", "survey", "survey", "", "p/m1")
	w.SlotAcquired("p/m1", false)
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "partial failed output"})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnRetry, Turn: 1, Error: "stream closed"})
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "clean retry output"})

	_, replay, _, unsub, ok := tracker.Subscribe("att-1:survey")
	if !ok {
		t.Fatal("expected subscribe to succeed")
	}
	unsub()
	for _, entry := range replay {
		if entry.Kind == "text" && entry.Text == "partial failed output" {
			t.Fatalf("retry should have discarded failed attempt tail: %+v", replay)
		}
	}

	// Huge single delta (>64KB) must be split into bounded UTF-8 chunks and trimmed to <=64KB.
	huge := strings.Repeat("中", 40000) // 3 bytes each => 120,000 bytes
	w.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: huge})
	_, replay2, _, unsub2, ok := tracker.Subscribe("att-1:survey")
	if !ok {
		t.Fatal("expected subscribe to succeed")
	}
	unsub2()
	totalBytes := 0
	for _, entry := range replay2 {
		if len(entry.Text) > liveSingleEntryMaxBytes {
			t.Fatalf("entry len %d exceeds single entry cap %d", len(entry.Text), liveSingleEntryMaxBytes)
		}
		totalBytes += len(entry.Text)
	}
	if totalBytes > liveWorkerMaxBytes {
		t.Fatalf("total buffered bytes %d exceeds cap %d", totalBytes, liveWorkerMaxBytes)
	}
	w.Finish(nil)
}

func TestLiveTrackerReplayIsImmutableAcrossAppendsAndRetries(t *testing.T) {
	tracker := NewLiveTracker()
	w := tracker.StartWorker("att", "o/r#1", "survey", "survey", "", "p/m")
	w.SlotAcquired("p/m", false)
	add := func(kind agent.LiveEventKind, text string) {
		w.OnAgentEvent(agent.LiveEvent{Kind: kind, Turn: 1, Text: text})
	}
	add(agent.LiveEventTurnStart, "")
	add(agent.LiveEventTextDelta, "first")
	add(agent.LiveEventTextDelta, " reply")
	_, replay, ch, release, ok := tracker.Subscribe("att:survey")
	if !ok || len(replay) == 0 {
		t.Fatal("missing initial replay")
	}
	defer release()
	add(agent.LiveEventTextDelta, " more")
	add(agent.LiveEventTurnRetry, "")
	add(agent.LiveEventReasoningDelta, "new")
	add(agent.LiveEventReasoningDelta, " reasoning")
	add(agent.LiveEventTextDelta, "next")
	add(agent.LiveEventTextDelta, " answer")
	if last := replay[len(replay)-1]; last.Text != "first reply" {
		t.Fatalf("old replay changed: %q", last.Text)
	}
	select {
	case pkt := <-ch:
		if pkt.Op != "append" || pkt.Entry == nil || pkt.Entry.Text != " more" {
			t.Fatalf("append packet: %+v", pkt)
		}
	default:
		t.Fatal("missing append")
	}
	_, entries, _, release2, ok := tracker.Subscribe("att:survey")
	if !ok || len(entries) < 2 {
		t.Fatal("missing new replay")
	}
	defer release2()
	if entries[len(entries)-2].Text != "new reasoning" || entries[len(entries)-1].Text != "next answer" {
		t.Fatalf("stale or interleaved deltas: %+v", entries)
	}
}

func BenchmarkLiveTrackerFragments(b *testing.B) {
	for _, name := range []string{"idle", "subscribed"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tracker := NewLiveTracker()
				h := tracker.StartWorker("att", "o/r#1", "survey", "survey", "", "p/m")
				h.SlotAcquired("p/m", false)
				h.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
				var ch <-chan LiveStreamPacket
				var unsub func()
				if name == "subscribed" {
					_, _, ch, unsub, _ = tracker.Subscribe("att:survey")
				}
				for i := range 4096 {
					h.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "abcd"})
					if ch != nil && i%64 == 63 {
						for len(ch) > 0 {
							<-ch
						}
					}
				}
				if unsub != nil {
					unsub()
				}
				h.Finish(nil)
			}
		})
	}
}
