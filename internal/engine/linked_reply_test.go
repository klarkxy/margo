package engine

import (
	"context"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
	"testing"
	"time"
)

type replyRecoveryPublisher struct {
	*fakePublisher
	book   *state.Book
	t      *testing.T
	writes int
}

func (p *replyRecoveryPublisher) AutoPost(ctx context.Context, id string, allow func(gh.PR, store.Config) bool) state.Publication {
	if id != "child" {
		p.t.Errorf("unexpected publication %s", id)
		return state.Publication{Status: "failed"}
	}
	if p.publication.Status != "posted" {
		return p.publication
	}
	_, token, err := p.book.ClaimDraft(id)
	if err != nil {
		p.t.Error(err)
		return state.Publication{Status: "failed"}
	}
	defer func() { _ = p.book.ReleaseDraft(id, token) }()
	intent, err := p.book.BeginPublish(id, token, store.PublishIntent{})
	if err != nil {
		p.t.Error(err)
		return state.Publication{Status: "failed"}
	}
	p.writes++
	if err := p.book.FinishPublish(id, token, store.PostRecord{PublishID: intent.ID, ReplyIDs: map[int64]int64{101: 9}}, nil, false); err != nil {
		p.t.Error(err)
	}
	return state.Publication{Status: "posted"}
}

func TestLinkedReplyRecovery(t *testing.T) {
	for _, mode := range []string{"receipt", "defer", "closed", "disabled", "manual", "head"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			parent := draftFor("o", "r", 1, "aaa111")
			parent.ID = "parent"
			parent.ReplyDraftIDs = []string{"child"}
			child := draftFor("o", "r", 1, "aaa111")
			child.ID = "child"
			child.Reply = &store.ReplyDraft{ParentID: parent.ID, Body: "result"}
			for _, d := range []*store.Draft{parent, child} {
				if err := h.book.SaveDraft(d); err != nil {
					t.Fatal(err)
				}
			}
			_, token, err := h.book.ClaimDraft(parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := h.book.BeginPublish(parent.ID, token, store.PublishIntent{AutoReplies: mode != "manual"})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.book.FinishPublish(parent.ID, token, store.PostRecord{PublishID: intent.ID, ReviewID: 77}, nil, false); err != nil {
				t.Fatal(err)
			}
			if err := h.book.ReleaseDraft(parent.ID, token); err != nil {
				t.Fatal(err)
			}
			pub := &replyRecoveryPublisher{fakePublisher: newFakePublisher(), t: t}
			head := "aaa111"
			if mode == "head" {
				head = "bbb222"
			}
			run := func(enabled bool) store.Draft {
				b, err := state.OpenBook(h.store, h.clock.Now)
				if err != nil {
					t.Fatal(err)
				}
				pub.book = b
				cfg := h.cfg
				cfg.Watch.AutoPost = enabled
				w := newFakeWatcher()
				w.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", head))}
				e, err := New(Options{Store: h.store, Book: b, Watcher: w, Executor: h.exec, Publisher: pub, Clock: h.clock, LoadConfig: func() (store.Config, error) { return cfg, nil }})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				x := &harness{t: t, engine: e, clock: h.clock, watcher: w, ctx: ctx, cancel: cancel, done: make(chan error, 1)}
				x.start()
				x.releasePoll()
				e.pubWG.Wait()
				x.barrier()
				x.stop()
				d, err := b.LoadDraft(child.ID)
				if err != nil {
					t.Fatal(err)
				}
				saved, err := b.LoadDraft(parent.ID)
				if err != nil || saved.Posted == nil || saved.Posted.ReviewID != 77 {
					t.Fatal("parent receipt changed")
				}
				return d
			}
			if mode == "defer" {
				until := h.clock.Now().Add(time.Minute)
				pub.publication = state.Publication{Status: PublicationDeferred, Reason: "github_read_timeout", RetryAt: until}
				d := run(true)
				if !d.Reply.AutoPending || d.Reply.LocalReason != "github_read_timeout" || !d.Reply.RetryAt.Equal(until) {
					t.Fatal(d.Reply)
				}
				pub.publication = state.Publication{Status: "posted"}
				run(true)
				if pub.writes != 0 {
					t.Fatal("ignored retry time")
				}
				h.clock.Advance(time.Minute)
			}
			if mode == "closed" {
				pub.publication = state.Publication{Status: "skipped", Reason: "thread_closed"}
			}
			d := run(mode != "disabled")
			head = "aaa111"
			pub.publication = state.Publication{Status: "posted"}
			run(true)
			want := map[string]string{"head": ReasonHeadChanged, "disabled": ReasonAutoPostDisabled, "closed": "thread_closed"}[mode]
			if d.Reply.AutoPending || d.Reply.LocalReason != want || d.Reply.Body != "result" {
				t.Fatal(d.Reply)
			}
			if mode == "receipt" || mode == "defer" {
				if pub.writes != 1 || d.Posted == nil || d.Posted.ReplyIDs[101] != 9 {
					t.Fatal(pub.writes, d.Posted)
				}
			} else if pub.writes != 0 {
				t.Fatal(pub.writes)
			}
		})
	}
}
