package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestDiscussionRequestBudget(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "unavailable", 403)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx := context.Background()
	if _, err := d.comments(ctx, 7, 1); err == nil {
		t.Fatal("expected failure")
	}
	for page := 1; page < 20; page++ {
		if _, err := d.comments(ctx, 7, page); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.comments(ctx, 7, 20); err == nil {
		t.Fatal("exceeded review request budget")
	}
	if _, err := d.comments(ctx, 7, 1); err != nil || calls.Load() != 20 {
		t.Fatalf("cached page unavailable or refetched: calls=%d err=%v", calls.Load(), err)
	}
}

func TestDiscussionCanceledWait(t *testing.T) {
	started := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := d.comments(ctx, 7, 1); done <- err }()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller still waiting")
	}
}

func TestDiscussionCommentCursor(t *testing.T) {
	long := strings.Repeat("a", 20000) + " tail"
	snapshot := func(id int, body string) *Discussions {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode([]map[string]any{{"id": id, "body": body}, {"id": 2, "body": long}})
		}))
		t.Cleanup(s.Close)
		return NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	}
	read := func(d *Discussions, page, offset int, cursor string) string {
		raw := fmt.Sprintf(`{"number":7,"kind":"comments","keyword":"tail","page":%d,"offset":%d,"cursor":%q}`, page, offset, cursor)
		text, err := (Env{Discussions: d}).readDiscussion(context.Background(), json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	first := read(snapshot(1, "proposal"), 1, 0, "")
	var chunk discussionResult
	if json.Unmarshal([]byte(first), &chunk) != nil || chunk.NextOffset <= 0 || chunk.NextCursor == "" {
		t.Fatal("missing continuation")
	}
	for _, tc := range []struct {
		name         string
		id, page     int
		body, cursor string
	}{
		{"edited into match", 1, 1, "DECISION tail", chunk.NextCursor},
		{"replaced entry", 3, 1, "proposal", chunk.NextCursor},
		{"page changed", 1, 2, "proposal", chunk.NextCursor},
		{"legacy offset", 1, 1, "proposal", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := snapshot(tc.id, tc.body)
			if got := read(d, tc.page, chunk.NextOffset, tc.cursor); !strings.Contains(got, "offset 0") || !d.Incomplete() {
				t.Fatalf("accepted stale cursor: %.100s", got)
			}
			if tc.body == "DECISION tail" && !strings.Contains(read(d, 1, 0, ""), tc.body) {
				t.Fatal("new decision missing after restart")
			}
		})
	}
}

func TestDiscussionWaitLimit(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	start := time.Now()
	got, err := (Env{Discussions: d}).readDiscussion(ctx, json.RawMessage(`{"number":7,"kind":"comments"}`))
	elapsed := time.Since(start)
	if elapsed < 7500*time.Millisecond || elapsed > 11*time.Second || !d.Incomplete() || err != nil || !strings.Contains(got, "unavailable") {
		t.Fatalf("wait=%v incomplete=%v result=%s err=%v", elapsed, d.Incomplete(), got, err)
	}
}

func TestDiscussionPageContinuity(t *testing.T) {
	for _, mode := range []string{"stable", "deleted", "recheck failed"} {
		t.Run(mode, func(t *testing.T) {
			var shift, firstCalls, secondCalls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page := r.URL.Query().Get("page")
				start := 1 + int(shift.Load())
				if page == "2" {
					secondCalls.Add(1)
					start += 20
				} else if firstCalls.Add(1) > 1 && mode == "recheck failed" {
					http.Error(w, "unavailable", 403)
					return
				}
				rows := []map[string]any{}
				for id := start; id < start+20 && id <= 31; id++ {
					rows = append(rows, map[string]any{"id": id, "body": fmt.Sprintf("decision %d", id)})
				}
				json.NewEncoder(w).Encode(rows)
			}))
			defer s.Close()
			d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
			read := func(page int) discussionResult {
				text, err := (Env{Discussions: d}).readDiscussion(context.Background(), json.RawMessage(fmt.Sprintf(`{"number":7,"kind":"comments","page":%d}`, page)))
				var result discussionResult
				if err != nil || json.Unmarshal([]byte(text), &result) != nil {
					t.Fatalf("page %d: %s %v", page, text, err)
				}
				return result
			}
			first := read(1)
			if first.NextPage != 2 || len(first.Entries) != 20 {
				t.Fatal("bad first page")
			}
			if mode == "deleted" {
				shift.Store(1)
			}
			var wg sync.WaitGroup
			for range 12 {
				wg.Go(func() {
					if _, err := d.comments(context.Background(), 7, first.NextPage); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			second := read(first.NextPage)
			if firstCalls.Load() != 2 || secondCalls.Load() != 1 {
				t.Fatalf("first page reads=%d second=%d", firstCalls.Load(), secondCalls.Load())
			}
			if len(second.Entries) == 0 {
				t.Fatal("lost available comments")
			}
			if mode != "stable" {
				if !d.Incomplete() || !strings.Contains(second.Coverage, "incomplete") || !strings.Contains(second.Coverage, "reread") {
					t.Fatalf("first result=%q incomplete=%t coverage=%q", second.Entries[0].Text, d.Incomplete(), second.Coverage)
				}
			} else if d.Incomplete() || second.Entries[0].Text != "decision 21" {
				t.Fatal("stable boundary lost")
			}
		})
	}
}
