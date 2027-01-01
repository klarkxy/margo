package state

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func recheckBook(t *testing.T) (*Book, PRKey, RecheckKey) {
	t.Helper()
	b := openTestBook(t)
	d := bookTestDraft()
	d.Status = store.DraftPosted
	d.Posted = &store.PostRecord{ReviewID: 11, PostedAt: d.CreatedAt}
	if err := b.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	f := d.Findings[0]
	f.Evidence = []finding.Ref{{Note: "original"}}
	a := store.PRFinding{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 1, PostedDraftID: d.ID, LastCheckedHead: d.HeadSHA}
	other := a
	other.Finding.ID, other.CommentID = "f2", 2
	if err := b.UpsertPRFindings([]store.PRFinding{a, other}); err != nil {
		t.Fatal(err)
	}
	return b, NewPRKey("o", "r", 7), RecheckKey{FindingID: f.ID, DraftID: d.ID, Head: "new", RootID: 1, CommentID: 3, UpdatedAt: d.CreatedAt}
}

func recheckFinish(k PRKey, key RecheckKey) AttemptEvent {
	return AttemptEvent{
		Ev: EvFinished, ID: "recheck", At: key.UpdatedAt, Outcome: OutcomeSucceeded,
		PR: k.String(), Head: key.Head, Usage: &Usage{UncachedInput: 42, Output: 7},
	}
}

func TestBookRecheckPersistsOnlyTarget(t *testing.T) {
	b, k, key := recheckBook(t)
	draft, err := b.LoadDraft(key.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	before, ok := b.RecheckTarget(k, key)
	if !ok {
		t.Fatal("old checked head prevented handoff")
	}
	finish := recheckFinish(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved, Note: "fixed"}
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); err != nil || !applied {
		t.Fatalf("apply = %v, %v", applied, err)
	}
	b, err = OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.PendingAttemptFinishes(); !reflect.DeepEqual(got, []AttemptEvent{finish}) {
		t.Fatalf("pending finishes = %+v", got)
	}
	rows, err := b.PRFindings("o/r", 7)
	if err != nil || len(rows) != 2 || rows[0].Status != store.PRFindingResolved || rows[0].LastCheckedHead != key.Head || !reflect.DeepEqual(rows[0].Finding, before.Finding) || rows[1].Status != store.PRFindingOpen || rows[1].Finding.Severity != finding.SeverityError || rows[1].LastCheckedHead != draft.HeadSHA {
		t.Fatalf("findings = %+v, %v", rows, err)
	}
	if got, ok, err := b.LatestPostedDraft("o", "r", 7); err != nil || !ok || !reflect.DeepEqual(got, draft) {
		t.Fatalf("baseline = %+v, %v", got, err)
	}
	if got, ok := b.RecheckResult(k, key); !ok || got != result {
		t.Fatalf("result = %+v, %v", got, ok)
	}
	key.UpdatedAt = key.UpdatedAt.Add(time.Second)
	if _, ok := b.RecheckResult(k, key); ok {
		t.Fatal("returned result for different edit")
	}
	if _, ok := b.RecheckTarget(k, key); ok {
		t.Fatal("resolved finding eligible")
	}
}

func TestBookRecheckRejectsInvalidFinish(t *testing.T) {
	b, k, key := recheckBook(t)
	before, _ := b.RecheckTarget(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved}
	for name, invalidate := range map[string]func(*AttemptEvent){
		"event":   func(e *AttemptEvent) { e.Ev = EvStarted },
		"id":      func(e *AttemptEvent) { e.ID = "" },
		"time":    func(e *AttemptEvent) { e.At = time.Time{} },
		"outcome": func(e *AttemptEvent) { e.Outcome = OutcomeFailed },
		"pr":      func(e *AttemptEvent) { e.PR = NewPRKey("o", "r", 8).String() },
		"head":    func(e *AttemptEvent) { e.Head = "old" },
		"draft":   func(e *AttemptEvent) { e.DraftID = key.DraftID },
	} {
		t.Run(name, func(t *testing.T) {
			finish := recheckFinish(k, key)
			invalidate(&finish)
			if applied, err := b.ApplyRecheck(k, key, before, result, finish); applied || err == nil {
				t.Fatalf("apply = %v, %v", applied, err)
			}
			if got, ok := b.RecheckTarget(k, key); !ok || !reflect.DeepEqual(got, before) || len(b.PendingAttemptFinishes()) != 0 {
				t.Fatal("invalid finish changed recheck state")
			}
		})
	}
}

func TestBookRecheckStaleSnapshot(t *testing.T) {
	b, k, key := recheckBook(t)
	before, ok := b.RecheckTarget(k, key)
	if !ok {
		t.Fatal("missing target")
	}
	finish := recheckFinish(k, key)
	result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckUnclear, Note: "need details"}
	stale := before
	stale.LastReviewID++
	if applied, err := b.ApplyRecheck(k, key, stale, result, finish); applied || err != nil {
		t.Fatalf("changed review = %v, %v", applied, err)
	}
	before.Finding.Evidence[0].Note = "changed"
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); applied || err != nil {
		t.Fatalf("changed evidence = %v, %v", applied, err)
	}
	if got := b.PendingAttemptFinishes(); len(got) != 0 {
		t.Fatalf("stale snapshot staged finishes = %+v", got)
	}
	before, ok = b.RecheckTarget(k, key)
	if !ok || before.Finding.Evidence[0].Note != "original" {
		t.Fatal("snapshot leaked into book")
	}
	if applied, err := b.ApplyRecheck(k, key, before, result, finish); !applied || err != nil {
		t.Fatalf("apply = %v, %v", applied, err)
	}
	if _, ok := b.RecheckTarget(k, key); ok {
		t.Fatal("duplicate trigger eligible")
	}
	key.CommentID++
	staleFinish := finish
	staleFinish.ID = "stale"
	if applied, err := b.ApplyRecheck(k, key, before, result, staleFinish); applied || err != nil {
		t.Fatalf("stale apply = %v, %v", applied, err)
	}
	if got := b.PendingAttemptFinishes(); !reflect.DeepEqual(got, []AttemptEvent{finish}) {
		t.Fatalf("stale apply changed pending finishes = %+v", got)
	}
	if _, ok := b.RecheckTarget(k, key); !ok {
		t.Fatal("newer comment on unclear finding lost")
	}
}

func TestBookRecheckPushWatermark(t *testing.T) {
	b, k, key := recheckBook(t)
	before, _ := b.RecheckTarget(k, key)
	newer := key
	newer.UpdatedAt = newer.UpdatedAt.Add(time.Second)
	draft := bookTestDraft()
	draft.ID = "push"
	finish := AttemptEvent{Ev: EvFinished, ID: "attempt", At: newer.UpdatedAt, Outcome: OutcomeSucceeded}
	if err := b.SaveDraftWithAttemptFinish(&draft, finish, newer, key); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.RecheckTarget(k, newer); ok {
		t.Fatal("watermark regressed")
	}
	if _, ok := b.RecheckResult(k, newer); ok {
		t.Fatal("push manufactured result")
	}
	newer.CommentID++
	after, ok := b.RecheckTarget(k, newer)
	if !ok || !reflect.DeepEqual(before.PRFinding, after.PRFinding) || before.LastReviewID != after.LastReviewID || !before.UpdatedAt.Equal(after.UpdatedAt) {
		t.Fatalf("push changed finding: %+v", after)
	}
}

func TestBookCancelRecheckConsumesOrdinaryTrigger(t *testing.T) {
	b, k, key := recheckBook(t)
	if err := b.CancelRecheck(k, key); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b.RecheckTarget(k, key); ok {
		t.Fatal("canceled trigger still eligible")
	}
	key.CommentID++
	if _, ok := b.RecheckTarget(k, key); !ok {
		t.Fatal("new reply lost after cancellation")
	}
}

func TestBookRecheckHandoffNextPush(t *testing.T) {
	b, k, key := recheckBook(t)
	var unread []RecheckKey
	for i, id := range []string{"f1", "f2"} {
		key.FindingID, key.RootID, key.GroupID = id, int64(i+1), int64(i+10)
		members := []RecheckTrigger{{CommentID: 3, UpdatedAt: key.UpdatedAt}, {CommentID: 4, UpdatedAt: key.UpdatedAt}}
		first := key.WithTriggers(members[:1])
		row, _ := b.RecheckTarget(k, first)
		result := finding.Recheck{ID: id, Status: finding.RecheckResolved}
		if ok, err := b.ApplyRecheck(k, first, row, result, recheckFinish(k, first)); !ok || err != nil {
			t.Fatalf("close %s = %v, %v", id, ok, err)
		}
		unread = append(unread, key.WithTriggers(members))
	}
	push := func(head string, keys []RecheckKey) store.Draft {
		t.Helper()
		d := bookTestDraft()
		d.HeadSHA = head
		finish := recheckFinish(k, key)
		finish.ID, finish.Head = head, head
		if err := b.SaveDraftWithRecheckHandoff(&d, finish, nil, keys); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(d.PendingRechecks, []string{"f1", "f2"}) {
			t.Fatalf("%s pending = %v", head, d.PendingRechecks)
		}
		return d
	}
	h2 := push("H2", unread)
	before, _ := b.RecheckTarget(k, unread[0])
	h3 := push("H3", nil)
	b, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	result := finding.Recheck{ID: "f1", Status: finding.RecheckOpen}
	finish := recheckFinish(k, unread[0])
	finish.Head = "H2"
	if ok, err := b.ApplyRecheck(k, unread[0], before, result, finish); ok || err != nil {
		t.Fatalf("stale apply = %v, %v", ok, err)
	}
	expanded := unread[0].WithTriggers([]RecheckTrigger{{CommentID: 3, UpdatedAt: key.UpdatedAt}, {CommentID: 4, UpdatedAt: key.UpdatedAt}, {CommentID: 5, UpdatedAt: key.UpdatedAt}})
	row, _ := b.RecheckTarget(k, expanded)
	finish.Head = "H3"
	replies := []store.Draft{{Owner: k.Owner, Repo: k.Repo, Number: k.Number, HeadSHA: finish.Head, Rechecks: []finding.Recheck{result},
		Reply: &store.ReplyDraft{RequestID: expanded.GroupID, RootID: expanded.RootID, OriginID: expanded.DraftID, FindingID: result.ID}}}
	if ok, err := b.ApplyRecheckWithReplies(k, expanded, row, result, finish, replies); !ok || err != nil {
		t.Fatalf("expanded apply = %v, %v", ok, err)
	}
	stale, err := b.LoadDraft(h2.ID)
	if err != nil || stale.Status != store.DraftStale || len(stale.PendingRechecks) != 2 || len(stale.Rechecks) != 0 {
		t.Fatalf("stale draft = %+v, %v", stale, err)
	}
	current, err := b.LoadDraft(h3.ID)
	if err != nil || !reflect.DeepEqual(current.PendingRechecks, []string{"f2"}) || !reflect.DeepEqual(current.Rechecks, []finding.Recheck{result}) {
		t.Fatalf("current draft = %+v, %v", current, err)
	}
	if replies[0].ID != ReplyID(expanded.RootID, expanded.GroupID) || current.ReplyRequests[result.ID] != expanded.GroupID || !reflect.DeepEqual(current.ReplyDraftIDs, []string{replies[0].ID}) {
		t.Fatalf("missing handoff reply: %+v", current)
	}
}

func TestBookDraftRepliesAtomic(t *testing.T) {
	b, k, key := recheckBook(t)
	d := bookTestDraft()
	d.ID, d.HeadSHA = "", key.Head
	d.Rechecks = []finding.Recheck{{ID: key.FindingID, Status: finding.RecheckResolved}}
	r := store.Draft{Owner: k.Owner, Repo: k.Repo, Number: k.Number, HeadSHA: key.Head, Rechecks: d.Rechecks,
		Reply: &store.ReplyDraft{RequestID: key.CommentID, RootID: key.RootID, OriginID: key.DraftID, FindingID: key.FindingID}}
	replies := []store.Draft{r, {}}
	save := func() error {
		return b.SaveDraftWithReplies(&d, recheckFinish(k, key), []RecheckKey{key}, nil, replies)
	}
	if err := save(); err == nil || d.ID != "" || replies[0].ID != "" {
		t.Fatalf("partial save: %q, %q, %v", d.ID, replies[0].ID, err)
	}
	if _, ok := b.RecheckTarget(k, key); !ok {
		t.Fatal("failed save consumed key")
	}
	replies[1] = r
	if err := save(); err != nil {
		t.Fatal(err)
	}
	id := ReplyID(key.RootID, key.CommentID)
	if replies[0].ID != id || replies[1].ID != id || !reflect.DeepEqual(d.ReplyDraftIDs, []string{id}) || d.ReplyRequests[key.FindingID] != key.CommentID {
		t.Fatalf("reply links: %+v", d)
	}
	replies[0].Reply.Body = "updated evidence"
	replies = replies[:1]
	if err := save(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.LoadDraft(id)
	if err != nil || got.Reply.Body != "updated evidence" {
		t.Fatal(got, err)
	}
}

func TestBookRecheckHandoff(t *testing.T) {
	for _, mode := range []string{"apply", "cancel", "cancel restart", "draft decision", "other group", "open", "rejected"} {
		t.Run(mode, func(t *testing.T) {
			b, k, key := recheckBook(t)
			key.GroupID = 10
			members := []RecheckTrigger{{CommentID: 3, UpdatedAt: key.UpdatedAt}, {CommentID: 4, UpdatedAt: key.UpdatedAt}, {CommentID: 5, UpdatedAt: key.UpdatedAt}}
			first, second, third := key.WithTriggers(members[:1]), key.WithTriggers(members[:2]), key.WithTriggers(members)
			result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved}
			if mode == "open" {
				result.Status = finding.RecheckOpen
			}
			before, _ := b.RecheckTarget(k, first)
			if ok, err := b.ApplyRecheck(k, first, before, result, recheckFinish(k, first)); !ok || err != nil {
				t.Fatalf("first apply = %v, %v", ok, err)
			}
			d := bookTestDraft()
			d.HeadSHA = "H2"
			unread := second
			switch mode {
			case "draft decision":
				d.Rechecks = []finding.Recheck{result}
			case "other group":
				unread.GroupID++
			}
			finish := recheckFinish(k, second)
			finish.ID, finish.Head = "push", d.HeadSHA
			if err := b.SaveDraftWithRecheckHandoff(&d, finish, nil, []RecheckKey{unread}); err != nil {
				t.Fatal(err)
			}
			b, err := OpenBook(b.store, nil)
			if err != nil {
				t.Fatal(err)
			}
			row, ok := b.RecheckTarget(k, second)
			if !ok || row.LastCheckedHead != key.Head {
				t.Fatalf("unread target = %+v, %v", row, ok)
			}
			if mode == "rejected" {
				next := bookTestDraft()
				next.ID = ""
				next.HeadSHA = "H3"
				finish.ID = "next"
				finish.Head = next.HeadSHA
				if err := b.SaveDraftWithReplies(&next, finish, nil, nil, nil, second); err != nil {
					t.Fatal(err)
				}
				if len(next.PendingRechecks) != 0 || len(next.ReplyDraftIDs) != 0 {
					t.Fatal("invalid trigger held the new review")
				}
				if _, ok := b.RecheckTarget(k, second); !ok {
					t.Fatal("invalid trigger counted as reviewed")
				}
				return
			}
			if mode == "draft decision" || mode == "other group" || mode == "open" {
				if row.RecheckHead(unread) != key.Head {
					t.Fatal("ineligible handoff")
				}
				return
			}
			if row.RecheckHead(second) != "H2" || row.RecheckHead(third) != "H2" || row.RecheckHead(first) != key.Head {
				t.Fatal("wrong execution head after restart")
			}
			if mode == "cancel" || mode == "cancel restart" {
				if err := b.CancelRecheck(k, second); err != nil {
					t.Fatal(err)
				}
				finish.ID = "canceled"
				if applied, err := b.ApplyRecheck(k, second, row, result, finish); applied || err != nil {
					t.Fatalf("late completion = %v, %v", applied, err)
				}
				if mode == "cancel restart" {
					b, err = OpenBook(b.store, nil)
					if err != nil {
						t.Fatal(err)
					}
				}
				saved, err := b.LoadDraft(d.ID)
				if err != nil || !reflect.DeepEqual(saved.PendingRechecks, []string{key.FindingID}) || len(saved.Rechecks) != 0 {
					t.Fatalf("canceled draft = %+v, %v", saved, err)
				}
				if _, _, err := b.ClaimDraft(d.ID); !errors.Is(err, store.ErrRecheckPending) {
					t.Fatalf("claim after cancellation = %v", err)
				}
				row, ok = b.RecheckTarget(k, second)
				if !ok || row.RecheckHead(second) != d.HeadSHA || row.RecheckHead(third) != d.HeadSHA {
					t.Fatal("lost handoff after cancellation")
				}
				result.Note = "latest evidence"
			}
			finish = recheckFinish(k, second)
			finish.ID = "second"
			if ok, err := b.ApplyRecheck(k, second, row, result, finish); ok || err == nil {
				t.Fatal("accepted original head")
			}
			finish.Head = "H2"
			if ok, err := b.ApplyRecheck(k, second, row, result, finish); !ok || err != nil {
				t.Fatalf("second apply = %v, %v", ok, err)
			}
			b, err = OpenBook(b.store, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := b.LoadDraft(d.ID)
			if err != nil || len(saved.PendingRechecks) != 0 || !reflect.DeepEqual(saved.Rechecks, []finding.Recheck{result}) {
				t.Fatalf("completed draft = %+v, %v", saved, err)
			}
			got, token, err := b.ClaimDraft(d.ID)
			if err != nil || !reflect.DeepEqual(got.Rechecks, []finding.Recheck{result}) {
				t.Fatalf("claim after retry = %+v, %v", got, err)
			}
			defer func() { _ = b.ReleaseDraft(d.ID, token) }()
			if got, ok := b.RecheckResult(k, second); !ok || got != result {
				t.Fatalf("original key lookup = %+v, %v", got, ok)
			}
			row, ok = b.RecheckTarget(k, third)
			if !ok || !row.ClosedByRecheck() || row.LastCheckedHead != "H2" || row.RecheckHead(third) != "H2" || row.RecheckHead(second) != key.Head {
				t.Fatalf("third target = %+v, %v", row, ok)
			}
			pending := key.WithTriggers([]RecheckTrigger{{CommentID: 11, UpdatedAt: key.UpdatedAt.Add(RecheckMergeWindow)}})
			pending.GroupID, pending.PendingFrom = 11, second.GroupID
			if target, ok := b.RecheckTarget(k, pending); !ok || target.RecheckHead(pending) != "H2" {
				t.Fatalf("pending target = %+v, %v", target, ok)
			}
			third.GroupID++
			if _, ok := b.RecheckTarget(k, third); ok {
				t.Fatal("unrelated closed group eligible")
			}
		})
	}
}

func TestBookRecheckClaimRace(t *testing.T) {
	b, k, key := recheckBook(t)
	key.GroupID = 3
	members := []RecheckTrigger{{CommentID: 3, UpdatedAt: key.UpdatedAt}, {CommentID: 4, UpdatedAt: key.UpdatedAt}}
	first, expanded := key.WithTriggers(members[:1]), key.WithTriggers(members)
	row, _ := b.RecheckTarget(k, first)
	if ok, err := b.ApplyRecheck(k, first, row, finding.Recheck{ID: key.FindingID, Status: finding.RecheckRebutted}, recheckFinish(k, first)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	d := bookTestDraft()
	d.HeadSHA = "H2"
	finish := recheckFinish(k, expanded)
	finish.ID, finish.Head = "push", d.HeadSHA
	if err := b.SaveDraftWithRecheckHandoff(&d, finish, nil, []RecheckKey{expanded}); err != nil {
		t.Fatal(err)
	}
	b, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := b.RecheckTarget(k, expanded)
	if !ok {
		t.Fatal("missing handoff")
	}
	final := finding.Recheck{ID: key.FindingID, Status: finding.RecheckOpen, Note: "latest evidence"}
	finish.ID = "complete"
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			<-start
			got, token, err := b.ClaimDraft(d.ID)
			if errors.Is(err, store.ErrRecheckPending) || errors.Is(err, store.ErrDraftBusy) {
				return
			}
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = b.ReleaseDraft(d.ID, token) }()
			if got.HeadSHA != d.HeadSHA || len(got.PendingRechecks) != 0 || !reflect.DeepEqual(got.Rechecks, []finding.Recheck{final}) {
				t.Error("claim observed stale draft")
			}
		})
	}
	close(start)
	applied, err := b.ApplyRecheck(k, expanded, row, final, finish)
	wg.Wait()
	if err != nil || !applied {
		t.Fatal(applied, err)
	}
	reopened, err := OpenBook(b.store, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, token, err := reopened.ClaimDraft(d.ID)
	if err != nil || len(got.PendingRechecks) != 0 || !reflect.DeepEqual(got.Rechecks, []finding.Recheck{final}) {
		t.Fatal(got, err)
	}
	defer func() { _ = reopened.ReleaseDraft(d.ID, token) }()
	if _, err := reopened.BeginPublish(d.ID, token, store.PublishIntent{Rechecks: got.Rechecks}); err != nil {
		t.Fatal(err)
	}
}

func TestBookRecheckSiblingCoverage(t *testing.T) {
	for _, mode := range []string{"newer late", "both read"} {
		t.Run(mode, func(t *testing.T) {
			b, k, key := recheckBook(t)
			key.GroupID = key.CommentID
			key = key.WithTriggers([]RecheckTrigger{{CommentID: key.GroupID, UpdatedAt: key.UpdatedAt}})
			row, _ := b.RecheckTarget(k, key)
			result := finding.Recheck{ID: key.FindingID, Status: finding.RecheckResolved}
			if ok, err := b.ApplyRecheck(k, key, row, result, recheckFinish(k, key)); !ok || err != nil {
				t.Fatal(ok, err)
			}
			sibling := func(id int64, delta time.Duration) RecheckKey {
				q := key
				q.PendingFrom, q.GroupID = key.GroupID, id
				return q.WithTriggers([]RecheckTrigger{{CommentID: id, UpdatedAt: key.UpdatedAt.Add(delta)}})
			}
			a, z := sibling(28, 5*time.Minute), sibling(29, 11*time.Minute)
			d := bookTestDraft()
			d.HeadSHA = "H2"
			finish := recheckFinish(k, z)
			finish.ID, finish.Head = "push", d.HeadSHA
			consumed, unread := []RecheckKey{a}, []RecheckKey{z}
			if mode == "both read" {
				consumed, unread = []RecheckKey{z}, nil
				d.Rechecks = []finding.Recheck{result}
			}
			if err := b.SaveDraftWithRecheckHandoff(&d, finish, consumed, unread); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenBook(b.store, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := reopened.RecheckTarget(k, a); ok {
				t.Error("replayed 28")
			}
			target, ok := reopened.RecheckTarget(k, z)
			if ok != (mode == "newer late") || ok && !target.BoundRecheck(z) {
				t.Fatal("incorrect coverage of 29")
			}
		})
	}
}
