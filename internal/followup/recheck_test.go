package followup

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/state"
)

func TestRecheckMergeWindow(t *testing.T) {
	thread := Thread{PR: state.NewPRKey("o", "r", 7), RootID: 9}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var b Inbox
	for _, tc := range []struct {
		id    int64
		head  string
		delta time.Duration
		want  int64
	}{
		{10, "a", 0, 10},
		{11, "a", 4 * time.Minute, 10},
		{12, "b", 4 * time.Minute, 12},
		{13, "a", 5 * time.Minute, 13},
	} {
		b.enqueue(thread, tc.head, Trigger{CommentID: tc.id, UpdatedAt: at.Add(tc.delta)})
		q, ok := b.Request(tc.id)
		if !ok || q.ID != tc.want {
			t.Fatalf("reply %d got %+v, want request %d", tc.id, q, tc.want)
		}
	}
}
