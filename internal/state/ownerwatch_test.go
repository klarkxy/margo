package state

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestOwnerWatchSnapshotRoundTrip(t *testing.T) {
	s := openTestStore(t)
	snapshot, err := s.LoadOwnerWatchSnapshot("o")
	if err != nil || snapshot != nil {
		t.Fatalf("empty load = %v, %v", snapshot, err)
	}
	deadline := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	in := store.OwnerWatchSnapshot{Private: []string{"o/a", "o/b"}, UnknownUntil: map[string]time.Time{"o/c": deadline}}
	if err := s.SaveOwnerWatchSnapshot("O", in); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadOwnerWatchSnapshot("o")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got.Private) != 2 || got.Private[0] != "o/a" || !got.UnknownUntil["o/c"].Equal(deadline) {
		t.Fatalf("round trip = %+v", got)
	}
	// A second owner does not clobber the first.
	if err := s.SaveOwnerWatchSnapshot("p", store.OwnerWatchSnapshot{Private: []string{"p/x"}}); err != nil {
		t.Fatal(err)
	}
	again, err := s.LoadOwnerWatchSnapshot("o")
	if err != nil || again == nil || len(again.Private) != 2 {
		t.Fatalf("first snapshot clobbered: %+v, %v", again, err)
	}
	// Persisted across reopen.
	reopened, err := Open(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.LoadOwnerWatchSnapshot("o")
	if err != nil || after == nil || len(after.Private) != 2 {
		t.Fatalf("reopen load = %+v, %v", after, err)
	}
}
