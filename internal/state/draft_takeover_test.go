package state

import (
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestDraftTakeoverSerializesWithdrawalWithClaim(t *testing.T) {
	b := openTestBook(t)
	d := bookTestDraft()
	if err := b.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	k := NewPRKey(d.Owner, d.Repo, d.Number)
	ev := AttemptEvent{Ev: EvPublished, ID: "attempt", DraftID: d.ID, At: time.Now(), Publish: &Publication{Status: "skipped", Reason: "manual_takeover"}}

	// Stall the journal, after the takeover has inspected the posting lease.
	checked := make(chan struct{}, 1)
	b.now = func() time.Time {
		select {
		case checked <- struct{}{}:
		default:
		}
		return time.Now()
	}
	b.store.mu.Lock()
	result := make(chan error, 1)
	go func() { result <- b.RecordDraftTakeover(k, d.HeadSHA, ev) }()
	select {
	case <-checked:
	case <-time.After(3 * time.Second):
		b.store.mu.Unlock()
		t.Fatal("takeover did not inspect the claim")
	}
	if b.writeMu.TryLock() {
		b.writeMu.Unlock()
		b.store.mu.Unlock()
		t.Fatal("claim can slip between the check and journal append")
	}
	claimed := make(chan error, 1)
	go func() { _, _, err := b.ClaimDraft(d.ID); claimed <- err }()
	b.store.mu.Unlock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err != nil {
		t.Fatalf("manual claim after takeover: %v", err)
	}
	if err := b.RecordDraftTakeover(k, d.HeadSHA, ev); !errors.Is(err, store.ErrDraftBusy) {
		t.Fatalf("second withdrawal after claim: %v", err)
	}
	count := 0
	if _, err := b.store.ScanAttempts(func(e AttemptEvent) error { count++; return nil }); err != nil || count != 1 {
		t.Fatalf("withdrawal events=%d err=%v", count, err)
	}
}
