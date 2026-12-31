package state

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

const bookPostingLease = 5 * time.Minute

type bookClaim struct {
	token string
	at    int64
}

type Book struct {
	writeMu    sync.Mutex
	mu         sync.RWMutex
	store      *Store
	now        func() time.Time
	docs       map[PRKey]*PRDoc
	ids        map[string]PRKey
	claims     map[string]bookClaim
	version    int64
	draftIndex draftIndex
}

func OpenBook(s *Store, now func() time.Time) (*Book, error) {
	if now == nil {
		now = time.Now
	}
	docs, _, err := s.LoadPRs()
	if err != nil {
		return nil, err
	}
	b := &Book{
		store:  s,
		now:    now,
		docs:   map[PRKey]*PRDoc{},
		ids:    map[string]PRKey{},
		claims: map[string]bookClaim{},
	}
	for i := range docs {
		doc := docs[i]
		for j := range doc.Drafts {
			normalizeBookDraftStatus(&doc.Drafts[j])
			d := doc.Drafts[j]
			if prev, dup := b.ids[d.ID]; dup {
				return nil, fmt.Errorf("draft %s appears in both %s and %s", d.ID, prev, doc.Key)
			}
			b.ids[d.ID] = doc.Key
		}
		copy := doc
		b.docs[doc.Key] = &copy
	}
	b.rebuildDraftIndex()
	return b, nil
}

func cloneFinding(f finding.Finding) finding.Finding {
	return finding.CloneFinding(f)
}

func clonePRFinding(p store.PRFinding) store.PRFinding {
	p.Finding = cloneFinding(p.Finding)
	return p
}

func cloneFindingEntry(e FindingEntry) FindingEntry {
	e.PRFinding = clonePRFinding(e.PRFinding)
	if e.Recheck != nil {
		rc := *e.Recheck
		e.Recheck = &rc
	}
	return e
}

func clonePostRecord(r store.PostRecord) store.PostRecord {
	r.ReplyIDs = maps.Clone(r.ReplyIDs)
	r.RootCommentIDs = maps.Clone(r.RootCommentIDs)
	r.ReviewIDs = slices.Clone(r.ReviewIDs)
	r.PendingReviewIDs = slices.Clone(r.PendingReviewIDs)
	r.Quarantined = slices.Clone(r.Quarantined)
	r.Dropped = slices.Clone(r.Dropped)
	r.Rechecks = slices.Clone(r.Rechecks)
	r.RecheckCommentIDs = maps.Clone(r.RecheckCommentIDs)
	return r
}

func clonePublishIntent(p store.PublishIntent) store.PublishIntent {
	p.PartReviewIDs = slices.Clone(p.PartReviewIDs)
	p.PendingReviewIDs = slices.Clone(p.PendingReviewIDs)
	p.Dropped = slices.Clone(p.Dropped)
	p.Rechecks = slices.Clone(p.Rechecks)
	p.RecheckCommentIDs = maps.Clone(p.RecheckCommentIDs)
	p.ResolutionCommentIDs = maps.Clone(p.ResolutionCommentIDs)
	return p
}

func cloneReplyDraft(r *store.ReplyDraft) *store.ReplyDraft {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Triggers = slices.Clone(r.Triggers)
	return &cp
}

func cloneDraft(d store.Draft) store.Draft {
	d.ReplyDraftIDs = slices.Clone(d.ReplyDraftIDs)
	d.Reply = cloneReplyDraft(d.Reply)
	d.ReplyRequests = maps.Clone(d.ReplyRequests)
	d.Assessment = finding.CloneAssessment(d.Assessment)
	if d.Findings != nil {
		findings := make([]finding.Finding, len(d.Findings))
		for i := range d.Findings {
			findings[i] = cloneFinding(d.Findings[i])
		}
		d.Findings = findings
	}
	d.Excluded = slices.Clone(d.Excluded)
	d.AnchorSizeExcluded = slices.Clone(d.AnchorSizeExcluded)
	d.ReviewDirections = slices.Clone(d.ReviewDirections)
	d.IncompleteDirections = slices.Clone(d.IncompleteDirections)
	d.Coverage = store.CloneCoverageSummary(d.Coverage)
	d.Warnings = slices.Clone(d.Warnings)
	if d.Posted != nil {
		posted := clonePostRecord(*d.Posted)
		d.Posted = &posted
	}
	if d.PublishIntent != nil {
		intent := clonePublishIntent(*d.PublishIntent)
		d.PublishIntent = &intent
	}
	d.RetryDrops = slices.Clone(d.RetryDrops)
	d.Rechecks = slices.Clone(d.Rechecks)
	d.PendingRechecks = slices.Clone(d.PendingRechecks)
	d.Posting = false
	d.InlineMinSeverity = ""
	return d
}

func cloneAttemptEvent(ev AttemptEvent) AttemptEvent {
	if ev.Params != nil {
		p := *ev.Params
		ev.Params = &p
	}
	ev.Stages = maps.Clone(ev.Stages)
	if ev.Usage != nil {
		u := *ev.Usage
		ev.Usage = &u
	}
	if ev.Perf != nil {
		p := *ev.Perf
		ev.Perf = &p
	}
	if ev.Legacy != nil {
		l := *ev.Legacy
		l.PublishWarnings = slices.Clone(l.PublishWarnings)
		ev.Legacy = &l
	}
	if ev.Publish != nil {
		p := *ev.Publish
		p.Warnings = slices.Clone(p.Warnings)
		ev.Publish = &p
	}
	return ev
}

func cloneDrafts(src []store.Draft) []store.Draft {
	if src == nil {
		return nil
	}
	out := make([]store.Draft, len(src))
	for i := range src {
		out[i] = cloneDraft(src[i])
	}
	return out
}

func cloneFindingEntries(src []FindingEntry) []FindingEntry {
	if src == nil {
		return nil
	}
	out := make([]FindingEntry, len(src))
	for i := range src {
		out[i] = cloneFindingEntry(src[i])
	}
	return out
}

func clonePRDocMeta(doc *PRDoc) *PRDoc {
	out := *doc
	out.CoveredHeads = slices.Clone(doc.CoveredHeads)
	if doc.Request != nil {
		req := *doc.Request
		out.Request = &req
	}
	if doc.PendingAttemptFinishes != nil {
		out.PendingAttemptFinishes = make(map[string]AttemptEvent, len(doc.PendingAttemptFinishes))
		for k, v := range doc.PendingAttemptFinishes {
			out.PendingAttemptFinishes[k] = cloneAttemptEvent(v)
		}
	}
	return &out
}

func clonePRDoc(doc *PRDoc) *PRDoc {
	out := clonePRDocMeta(doc)
	out.Drafts = cloneDrafts(doc.Drafts)
	out.Findings = cloneFindingEntries(doc.Findings)
	return out
}

func splitRepo(repo string) (owner, name string) {
	owner, name, _ = strings.Cut(repo, "/")
	return owner, name
}

func validBookDraftID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("%w %q", store.ErrInvalidDraftID, id)
	}
	return nil
}

func newBookToken() (string, error) {
	var token [store.PublishIDLength / 2]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

type bookTx struct {
	book           *Book
	docs           map[PRKey]*PRDoc
	dirty          map[PRKey]bool
	clonedDrafts   map[PRKey]bool
	clonedFindings map[PRKey]bool
}

func (b *Book) tx() *bookTx {
	return &bookTx{book: b, docs: map[PRKey]*PRDoc{}, dirty: map[PRKey]bool{}}
}

// docMeta returns a mutable copy of PRDoc metadata while sharing unchanged
// immutable Drafts and Findings slice headers. Callers must not mutate
// Drafts or Findings through the returned pointer.
func (t *bookTx) docMeta(key PRKey) *PRDoc {
	if doc, ok := t.docs[key]; ok {
		return doc
	}
	var doc *PRDoc
	if orig, ok := t.book.docs[key]; ok {
		doc = clonePRDocMeta(orig)
	} else {
		doc = &PRDoc{Key: key, Repo: key.FullName(), Number: key.Number, Drafts: []store.Draft{}, Findings: []FindingEntry{}}
		if t.clonedDrafts == nil {
			t.clonedDrafts = map[PRKey]bool{}
		}
		if t.clonedFindings == nil {
			t.clonedFindings = map[PRKey]bool{}
		}
		t.clonedDrafts[key] = true
		t.clonedFindings[key] = true
	}
	t.docs[key] = doc
	return doc
}

func (t *bookTx) docDrafts(key PRKey) *PRDoc {
	doc := t.docMeta(key)
	if !t.clonedDrafts[key] {
		doc.Drafts = cloneDrafts(doc.Drafts)
		if t.clonedDrafts == nil {
			t.clonedDrafts = map[PRKey]bool{}
		}
		t.clonedDrafts[key] = true
	}
	return doc
}

func (t *bookTx) docFindings(key PRKey) *PRDoc {
	doc := t.docMeta(key)
	if !t.clonedFindings[key] {
		doc.Findings = cloneFindingEntries(doc.Findings)
		if t.clonedFindings == nil {
			t.clonedFindings = map[PRKey]bool{}
		}
		t.clonedFindings[key] = true
	}
	return doc
}

func (t *bookTx) doc(key PRKey) *PRDoc {
	t.docDrafts(key)
	return t.docFindings(key)
}

func (t *bookTx) commit() error {
	return t.commitWith(nil)
}

// commitWith persists all dirty PR documents while holding only b.writeMu,
// then acquires b.mu.Lock() once to publish all saved documents and run apply
// atomically. If a multi-PR batch fails mid-way, any PRs already persisted to
// disk are still published to keep memory consistent with disk, apply is
// skipped, and the save error is returned.
func (t *bookTx) commitWith(apply func()) error {
	keys := make([]PRKey, 0, len(t.docs))
	for key := range t.docs {
		if t.dirty[key] {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].FullName() != keys[j].FullName() {
			return keys[i].FullName() < keys[j].FullName()
		}
		return keys[i].Number < keys[j].Number
	})
	if len(keys) == 0 {
		if apply != nil {
			t.book.mu.Lock()
			apply()
			t.book.mu.Unlock()
		}
		return nil
	}
	nSaved := 0
	var saveErr error
	for _, key := range keys {
		if err := t.book.store.SavePR(*t.docs[key]); err != nil {
			saveErr = err
			break
		}
		nSaved++
	}
	if nSaved > 0 {
		t.book.mu.Lock()
		for _, key := range keys[:nSaved] {
			doc := t.docs[key]
			t.book.draftIndex.replaceDocument(t.book.docs[key], doc)
			t.book.docs[key] = doc
			t.book.version++
		}
		if saveErr == nil && apply != nil {
			apply()
		}
		t.book.mu.Unlock()
	}
	return saveErr
}

func sortDocDrafts(doc *PRDoc) {
	sort.SliceStable(doc.Drafts, func(i, j int) bool {
		a, c := doc.Drafts[i], doc.Drafts[j]
		if !a.CreatedAt.Equal(c.CreatedAt) {
			return a.CreatedAt.Before(c.CreatedAt)
		}
		return a.ID < c.ID
	})
}

func sortDocFindings(doc *PRDoc) {
	sort.Slice(doc.Findings, func(i, j int) bool { return doc.Findings[i].Finding.ID < doc.Findings[j].Finding.ID })
}

func normalizeBookDraftStatus(d *store.Draft) {
	if d.Status != "" {
		return
	}
	if d.Posted != nil {
		d.Status = store.DraftPosted
	} else {
		d.Status = store.DraftOpen
	}
}

func (b *Book) claimActive(id string, nowMs int64) bool {
	c, ok := b.claims[id]
	return ok && c.at >= nowMs-bookPostingLease.Milliseconds()
}

func (b *Book) findDraft(id string) (PRKey, *PRDoc, int) {
	key, ok := b.ids[id]
	if !ok {
		return PRKey{}, nil, -1
	}
	doc := b.docs[key]
	for i := range doc.Drafts {
		if doc.Drafts[i].ID == id {
			return key, doc, i
		}
	}
	return PRKey{}, nil, -1
}

func findingKey(repo string, number int) PRKey {
	owner, name := splitRepo(strings.ToLower(repo))
	return NewPRKey(owner, name, number)
}

func (b *Book) LoadDraft(id string) (store.Draft, error) {
	if err := validBookDraftID(id); err != nil {
		return store.Draft{}, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	_, doc, idx := b.findDraft(id)
	if doc == nil {
		return store.Draft{}, fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	out := cloneDraft(doc.Drafts[idx])
	out.Posting = b.claimActive(id, b.now().UnixMilli())
	return out, nil
}

func (b *Book) PRFindings(repo string, number int) ([]store.PRFinding, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := []store.PRFinding{}
	doc, ok := b.docs[findingKey(repo, number)]
	if !ok {
		return out, nil
	}
	for _, entry := range doc.Findings {
		out = append(out, clonePRFinding(entry.PRFinding))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Finding.ID < out[j].Finding.ID })
	return out, nil
}

// HasTrackedPostedDraft reports whether the PR is tracked and has at least one
// posted top-level review draft (excluding reply drafts).
func (b *Book) HasTrackedPostedDraft(owner, repo string, number int) bool {
	tracked, posted, _ := b.Facts(NewPRKey(owner, repo, number))
	return tracked && posted
}

func (b *Book) LatestPostedDraft(owner, repo string, number int) (store.Draft, bool, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	doc, ok := b.docs[NewPRKey(owner, repo, number)]
	if !ok {
		return store.Draft{}, false, nil
	}
	var best store.Draft
	found := false
	for _, d := range doc.Drafts {
		if d.Reply != nil || d.Status != store.DraftPosted || d.Posted == nil {
			continue
		}
		if !found || d.Posted.PostedAt.After(best.Posted.PostedAt) ||
			(d.Posted.PostedAt.Equal(best.Posted.PostedAt) && d.Posted.ReviewID > best.Posted.ReviewID) {
			best = d
			found = true
		}
	}
	if !found {
		return store.Draft{}, false, nil
	}
	return cloneDraft(best), true, nil
}

func (b *Book) SaveDraft(d *store.Draft) error {
	return b.saveDraftWithFinish(d, nil, nil, nil, nil)
}

func (e AttemptEvent) isSuccessfulFinish() bool {
	return e.Ev == EvFinished && e.ID != "" && !e.At.IsZero() && e.Outcome == OutcomeSucceeded
}

// SaveDraftWithAttemptFinish commits a successful draft and its journal handoff
// in the same PR document. Recovery can replay an unacknowledged handoff.
func (b *Book) SaveDraftWithAttemptFinish(d *store.Draft, finish AttemptEvent, consumed ...RecheckKey) error {
	return b.SaveDraftWithRecheckHandoff(d, finish, consumed, nil)
}

// SaveDraftWithRecheckHandoff records unread closed-group expansions alongside the draft.
func (b *Book) SaveDraftWithRecheckHandoff(d *store.Draft, finish AttemptEvent, consumed, unread []RecheckKey) error {
	return b.SaveDraftWithReplies(d, finish, consumed, unread, nil)
}

func (b *Book) SaveDraftWithReplies(d *store.Draft, finish AttemptEvent, consumed, unread []RecheckKey, replies []store.Draft, rejected ...RecheckKey) error {
	if !finish.isSuccessfulFinish() {
		return fmt.Errorf("invalid draft completion event")
	}
	return b.saveDraftWithFinish(d, &finish, consumed, unread, replies, rejected...)
}

func (b *Book) saveDraftWithFinish(d *store.Draft, finish *AttemptEvent, consumed, unread []RecheckKey, replies []store.Draft, rejected ...RecheckKey) error {
	if d == nil {
		return fmt.Errorf("draft is nil")
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	saved := cloneDraft(*d)
	var staged []store.Draft
	if len(replies) > 0 {
		staged = make([]store.Draft, len(replies))
		for i := range replies {
			staged[i] = cloneDraft(replies[i])
		}
	}
	var finishCopy *AttemptEvent
	if finish != nil {
		fc := cloneAttemptEvent(*finish)
		finishCopy = &fc
	}
	if err := b.saveDraft(&saved, finishCopy, consumed, unread, staged, rejected); err != nil {
		return err
	}
	copy(replies, staged)
	*d = saved
	return nil
}

func (b *Book) saveDraft(d *store.Draft, finish *AttemptEvent, consumed, unread []RecheckKey, replies []store.Draft, rejected []RecheckKey) error {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = b.now()
	}
	normalizeBookDraftStatus(d)
	if d.ID != "" {
		if err := validBookDraftID(d.ID); err != nil {
			return err
		}
	}
	key := NewPRKey(d.Owner, d.Repo, d.Number)
	if err := ValidatePRKey(key); err != nil {
		return err
	}
	var existingKey PRKey
	var existingDoc *PRDoc
	existingIdx := -1
	isNew := true
	if d.ID != "" {
		existingKey, existingDoc, existingIdx = b.findDraft(d.ID)
		isNew = existingDoc == nil
	}
	if d.ID == "" {
		head := d.HeadSHA
		if len(head) > 7 {
			head = head[:7]
		}
		base := fmt.Sprintf("%s-%d-%s", strings.ToLower(d.Repo), d.Number, head)
		for k := 1; ; k++ {
			id := fmt.Sprintf("%s-%d", base, k)
			if _, used := b.ids[id]; !used {
				d.ID = id
				break
			}
		}
	}
	tx := b.tx()
	doc := tx.doc(key)
	if !isNew {
		if existingKey != key {
			return fmt.Errorf("draft %s belongs to %s, not %s", d.ID, existingKey, key)
		}
		existing := existingDoc.Drafts[existingIdx]
		d.Status = existing.Status
		if existing.Posted != nil {
			posted := clonePostRecord(*existing.Posted)
			d.Posted = &posted
		} else {
			d.Posted = nil
		}
		if existing.PublishIntent != nil {
			return fmt.Errorf("%w: %s", store.ErrPublishPending, d.ID)
		}
	}
	if isNew && d.Status == store.DraftOpen && d.Reply == nil {
		for i := range doc.Drafts {
			other := &doc.Drafts[i]
			if other.Reply == nil && other.ID != d.ID && other.Status == store.DraftOpen && other.PublishIntent == nil {
				other.Status = store.DraftStale
			}
		}
	}
	if finish != nil {
		doc.consumeRechecks(consumed, unread...)
		doc.handoffRechecks(d, unread, rejected)
		if !d.CanWaitForRechecks() {
			finish.Publish = nil
		}
	}
	if err := b.stageReplies(doc, d.HeadSHA, replies, nil); err != nil {
		return err
	}
	for _, reply := range replies {
		if reply.ID == d.ID {
			return fmt.Errorf("reply conflicts with review %s", d.ID)
		}
	}
	doc.linkReplies(d, replies)
	replaced := false
	for i := range doc.Drafts {
		if doc.Drafts[i].ID == d.ID {
			doc.Drafts[i] = cloneDraft(*d)
			replaced = true
			break
		}
	}
	if !replaced {
		doc.Drafts = append(doc.Drafts, cloneDraft(*d))
	}
	sortDocDrafts(doc)
	if finish != nil {
		finish.PR = key.String()
		finish.DraftID = d.ID
		doc.stageAttemptFinish(*finish)
	}
	tx.dirty[key] = true
	return tx.commitWith(func() {
		b.ids[d.ID] = key
		for _, r := range replies {
			b.ids[r.ID] = key
		}
	})
}

func (doc *PRDoc) stageAttemptFinish(finish AttemptEvent) {
	if doc.PendingAttemptFinishes == nil {
		doc.PendingAttemptFinishes = make(map[string]AttemptEvent)
	}
	doc.PendingAttemptFinishes[finish.ID] = cloneAttemptEvent(finish)
}

// PendingAttemptFinishes returns draft and recheck completions awaiting journal acknowledgment.
func (b *Book) PendingAttemptFinishes() []AttemptEvent {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var events []AttemptEvent
	for _, doc := range b.docs {
		for _, event := range doc.PendingAttemptFinishes {
			events = append(events, cloneAttemptEvent(event))
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if !events[i].At.Equal(events[j].At) {
			return events[i].At.Before(events[j].At)
		}
		return events[i].ID < events[j].ID
	})
	return events
}

func (b *Book) AcknowledgeAttemptFinish(key PRKey, id string) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	doc := b.docs[key]
	if doc == nil {
		return nil
	}
	if _, ok := doc.PendingAttemptFinishes[id]; !ok {
		return nil
	}
	tx := b.tx()
	delete(tx.docMeta(key).PendingAttemptFinishes, id)
	tx.dirty[key] = true
	return tx.commit()
}

func (b *Book) ClaimDraft(id string) (store.Draft, string, error) {
	if err := validBookDraftID(id); err != nil {
		return store.Draft{}, "", err
	}
	token, err := newBookToken()
	if err != nil {
		return store.Draft{}, "", err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	nowMs := b.now().UnixMilli()
	reclaimBefore := nowMs - bookPostingLease.Milliseconds()
	_, doc, idx := b.findDraft(id)
	if doc != nil {
		draft := doc.Drafts[idx]
		// Existing intents must remain available for receipt reconciliation.
		if draft.Status == store.DraftOpen && draft.PublishIntent == nil && len(draft.PendingRechecks) > 0 {
			return store.Draft{}, "", fmt.Errorf("%w: %s", store.ErrRecheckPending, id)
		}
		c, claimed := b.claims[id]
		active := claimed && c.at >= reclaimBefore
		if (draft.Status == store.DraftOpen || draft.PublishIntent != nil) && !active {
			b.mu.Lock()
			b.claims[id] = bookClaim{token: token, at: nowMs}
			b.version++
			b.mu.Unlock()
			out := cloneDraft(draft)
			out.Posting = true
			return out, token, nil
		}
	}
	if doc == nil {
		return store.Draft{}, "", fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	draft := doc.Drafts[idx]
	if draft.PublishIntent != nil {
		return store.Draft{}, "", fmt.Errorf("%w: %s", store.ErrDraftBusy, id)
	}
	if draft.Status == store.DraftPosted || draft.Posted != nil {
		return store.Draft{}, "", fmt.Errorf("%w: %s", store.ErrDraftPosted, id)
	}
	if draft.Status != store.DraftOpen {
		return store.Draft{}, "", fmt.Errorf("%w: %s is %s", store.ErrDraftNotOpen, id, draft.Status)
	}
	return store.Draft{}, "", fmt.Errorf("%w: %s", store.ErrDraftBusy, id)
}

func (b *Book) RenewClaim(id, token string) error {
	if err := validBookDraftID(id); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if c, ok := b.claims[id]; ok && c.token == token {
		b.mu.Lock()
		b.claims[id] = bookClaim{token: token, at: b.now().UnixMilli()}
		b.version++
		b.mu.Unlock()
		return nil
	}
	if _, doc, _ := b.findDraft(id); doc == nil {
		return fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	return fmt.Errorf("draft claim is not held: %s", id)
}

func (b *Book) ReleaseDraft(id, token string) error {
	if err := validBookDraftID(id); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if c, ok := b.claims[id]; ok && c.token == token {
		b.mu.Lock()
		delete(b.claims, id)
		b.version++
		b.mu.Unlock()
	}
	return nil
}

func (b *Book) MarkDraftStale(id string) error {
	if err := validBookDraftID(id); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, doc, idx := b.findDraft(id)
	if doc == nil {
		return fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	draft := doc.Drafts[idx]
	if draft.Status != store.DraftOpen || draft.PublishIntent != nil {
		return nil
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			clone.Drafts[i].Status = store.DraftStale
		}
	}
	tx.dirty[key] = true
	return tx.commit()
}

func (b *Book) MarkPRDraftsStale(owner, repo string, number int) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key := NewPRKey(owner, repo, number)
	doc, ok := b.docs[key]
	if !ok {
		return nil
	}
	any := false
	for _, d := range doc.Drafts {
		if d.Status == store.DraftOpen && d.PublishIntent == nil {
			any = true
		}
	}
	if !any {
		return nil
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].Status == store.DraftOpen && clone.Drafts[i].PublishIntent == nil {
			clone.Drafts[i].Status = store.DraftStale
		}
	}
	tx.dirty[key] = true
	return tx.commit()
}

func (b *Book) MarkDraftPosted(id string, record store.PostRecord) error {
	if err := validBookDraftID(id); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, doc, _ := b.findDraft(id)
	if doc == nil {
		return fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			rec := clonePostRecord(record)
			clone.Drafts[i].Posted = &rec
			clone.Drafts[i].Status = store.DraftPosted
		}
	}
	tx.dirty[key] = true
	return tx.commitWith(func() {
		delete(b.claims, id)
	})
}

func (b *Book) DiscardDraft(id string) error {
	if err := validBookDraftID(id); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	nowMs := b.now().UnixMilli()
	key, doc, idx := b.findDraft(id)
	if doc != nil {
		draft := doc.Drafts[idx]
		claimActive := b.claimActive(id, nowMs)
		if (draft.Status == store.DraftOpen || draft.Status == store.DraftStale) && !claimActive && draft.PublishIntent == nil {
			tx := b.tx()
			clone := tx.docDrafts(key)
			for i := range clone.Drafts {
				if clone.Drafts[i].ID == id {
					clone.Drafts[i].Status = store.DraftDiscarded
				}
			}
			tx.dirty[key] = true
			return tx.commitWith(func() {
				delete(b.claims, id)
			})
		}
	}
	if doc == nil {
		return fmt.Errorf("%w: %s", store.ErrDraftNotFound, id)
	}
	draft := doc.Drafts[idx]
	if b.claimActive(id, nowMs) {
		return fmt.Errorf("%w: %s", store.ErrDraftBusy, id)
	}
	if draft.PublishIntent != nil {
		return fmt.Errorf("%w: %s; run margo post %s --reconcile", store.ErrPublishPending, id, id)
	}
	if draft.Status == store.DraftPosted {
		return fmt.Errorf("%w: %s", store.ErrDraftPosted, id)
	}
	if draft.Status != store.DraftOpen && draft.Status != store.DraftStale {
		return fmt.Errorf("%w: %s is %s", store.ErrDraftNotOpen, id, draft.Status)
	}
	return fmt.Errorf("%w: %s", store.ErrDraftBusy, id)
}

func (b *Book) claimedBookDraft(id, token string) (PRKey, store.Draft, error) {
	c, ok := b.claims[id]
	key, doc, idx := b.findDraft(id)
	if !ok || doc == nil || c.token != token {
		return PRKey{}, store.Draft{}, fmt.Errorf("%w: draft claim is not held: %s", store.ErrDraftBusy, id)
	}
	return key, doc.Drafts[idx], nil
}

func (b *Book) BeginPublish(id, token string, intent store.PublishIntent) (store.PublishIntent, error) {
	intentID, err := newBookToken()
	if err != nil {
		return store.PublishIntent{}, err
	}
	intent.ID = intentID
	if intent.StartedAt.IsZero() {
		intent.StartedAt = b.now().UTC()
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, draft, err := b.claimedBookDraft(id, token)
	if err != nil {
		return store.PublishIntent{}, err
	}
	if draft.PublishIntent != nil {
		return store.PublishIntent{}, &store.PublishPendingError{DraftID: id}
	}
	if draft.Status != store.DraftOpen || draft.Posted != nil {
		return store.PublishIntent{}, store.ErrDraftNotOpen
	}
	if len(draft.PendingRechecks) > 0 {
		return store.PublishIntent{}, fmt.Errorf("%w: %s", store.ErrRecheckPending, id)
	}
	doc := b.docs[key]
	pendingID := ""
	for _, other := range doc.Drafts {
		if draft.Reply == nil && other.Reply == nil && other.ID != id && other.PublishIntent != nil && strings.EqualFold(other.HeadSHA, draft.HeadSHA) {
			pendingID = other.ID
			break
		}
	}
	if pendingID != "" {
		return store.PublishIntent{}, &store.PublishPendingError{DraftID: pendingID, Cause: errors.New("reconcile before publishing this head again")}
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			intentCopy := clonePublishIntent(intent)
			clone.Drafts[i].PublishIntent = &intentCopy
		}
	}
	tx.dirty[key] = true
	if err := tx.commit(); err != nil {
		return store.PublishIntent{}, err
	}
	return clonePublishIntent(intent), nil
}

func (b *Book) updateUnconfirmedPublish(id, token, publishID string, fn func(draft *store.Draft)) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, doc, idx := b.findDraft(id)
	mismatch := true
	if doc != nil {
		if c, ok := b.claims[id]; ok && c.token == token {
			draft := doc.Drafts[idx]
			mismatch = draft.PublishIntent == nil || draft.PublishIntent.ID != publishID || draft.Posted != nil
		}
	}
	if mismatch {
		return fmt.Errorf("unconfirmed publish intent is not held: %s", id)
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			fn(&clone.Drafts[i])
		}
	}
	tx.dirty[key] = true
	return tx.commit()
}

// SaveUnconfirmedReviews preserves partial publish evidence under the same
// claim and intent checks as the verdict of a resumed submission.
func (b *Book) SaveUnconfirmedReviews(id, token, publishID string, parts, pending []int64) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		draft.PublishIntent.PartReviewIDs = slices.Clone(parts)
		draft.PublishIntent.PendingReviewIDs = slices.Clone(pending)
	})
}

// SetUnconfirmedVerdict pins the verdict for a resumed primary submission.
// The active claim and intent must still match and no receipt may exist.
func (b *Book) SetUnconfirmedVerdict(id, token, publishID, verdict string) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		draft.PublishIntent.Verdict = verdict
		draft.PublishIntent.LabelsSynced = false
	})
}

func (b *Book) MarkPublishRejected422(id, token, publishID string) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		draft.PublishIntent.Rejected422 = true
	})
}

func (b *Book) MarkPublishRejectedWithoutReview(id, token, publishID string) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		draft.PublishIntent.RejectedWithoutReview = true
	})
}

func (b *Book) MarkPublishRateLimited(id, token, publishID string) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		draft.PublishIntent.RateLimited = true
	})
}

func (b *Book) CancelPublish(id, token, publishID string) error {
	return b.updateUnconfirmedPublish(id, token, publishID, func(draft *store.Draft) {
		intent := draft.PublishIntent
		if intent.Rejected422 || intent.RejectedWithoutReview || intent.RateLimited {
			if intent.Dropped == nil {
				draft.RetryDrops = []string{}
			} else {
				draft.RetryDrops = append([]string(nil), intent.Dropped...)
			}
		}
		draft.PublishIntent = nil
	})
}

func tupleLessEqual(aU, aR, bU, bR int64) bool {
	return aU < bU || (aU == bU && aR <= bR)
}

func upsertFindingEntry(doc *PRDoc, entry store.PRFinding, updatedAtMs, reviewID int64) {
	entry = clonePRFinding(entry)
	entry.Repo = strings.ToLower(entry.Repo)
	for i := range doc.Findings {
		row := &doc.Findings[i]
		if row.Finding.ID != entry.Finding.ID {
			continue
		}
		oldUpdated := row.UpdatedAt.UnixMilli()
		oldReview := row.LastReviewID
		if reviewID != 0 && !tupleLessEqual(oldUpdated, oldReview, updatedAtMs, reviewID) {
			return
		}
		row.Finding = entry.Finding
		row.Status = entry.Status
		// A body-only mention of an existing thread keeps the original
		// publishing draft as its recheck owner.
		sameRoot := entry.CommentID > 0 && row.CommentID == entry.CommentID && row.PostedDraftID != ""
		row.CommentID = entry.CommentID
		if !sameRoot {
			row.PostedDraftID = entry.PostedDraftID
		}
		row.LastCheckedHead = entry.LastCheckedHead
		if updatedAtMs > oldUpdated {
			row.UpdatedAt = time.UnixMilli(updatedAtMs).UTC()
		}
		if reviewID == 0 && updatedAtMs <= oldUpdated {
		} else {
			row.LastReviewID = reviewID
		}
		return
	}
	doc.Findings = append(doc.Findings, FindingEntry{
		PRFinding:    entry,
		UpdatedAt:    time.UnixMilli(updatedAtMs).UTC(),
		LastReviewID: reviewID,
	})
}

func setFindingStatus(doc *PRDoc, findingID, status, head string, updatedAtMs, reviewID int64) {
	for i := range doc.Findings {
		row := &doc.Findings[i]
		if row.Finding.ID != findingID {
			continue
		}
		oldUpdated := row.UpdatedAt.UnixMilli()
		oldReview := row.LastReviewID
		if reviewID != 0 && !tupleLessEqual(oldUpdated, oldReview, updatedAtMs, reviewID) {
			return
		}
		row.Status = status
		row.LastCheckedHead = head
		if updatedAtMs > oldUpdated {
			row.UpdatedAt = time.UnixMilli(updatedAtMs).UTC()
		}
		if reviewID == 0 && updatedAtMs <= oldUpdated {
		} else {
			row.LastReviewID = reviewID
		}
		return
	}
}

func (b *Book) FinishPublish(id, token string, record store.PostRecord, entries []store.PRFinding, keepIntent bool) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, draft, err := b.claimedBookDraft(id, token)
	if err != nil {
		return err
	}
	if draft.PublishIntent == nil || draft.PublishIntent.ID != record.PublishID {
		return fmt.Errorf("publish intent does not match receipt: %s", id)
	}
	for _, entry := range entries {
		if findingKey(entry.Repo, entry.Number) != key {
			return fmt.Errorf("finding entry %s#%d does not belong to draft %s", strings.ToLower(entry.Repo), entry.Number, id)
		}
	}
	tx := b.tx()
	clone := tx.doc(key)
	publishedAt := record.PostedAt.UnixMilli()
	cidx := -1
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			cidx = i
		}
	}
	work := &clone.Drafts[cidx]
	if work.Posted == nil {
		for _, entry := range entries {
			upsertFindingEntry(clone, entry, publishedAt, record.ReviewID)
		}
		if work.Reply == nil && !record.Partial {
			for _, recheck := range work.Rechecks {
				// Manual publication can include placeholders. They are not
				// observations of the finding on this head.
				if recheck.ExecutionFailed {
					continue
				}
				setFindingStatus(clone, recheck.ID, recheck.Status, work.HeadSHA, publishedAt, record.ReviewID)
			}
		}
		rec := clonePostRecord(record)
		work.Posted = &rec
		if work.Reply != nil {
			work.Reply.AutoPending = false
			work.Reply.RetryAt = time.Time{}
			work.Reply.LocalReason = ""
		} else if !record.Partial && work.PublishIntent.AutoReplies && record.ReviewID > 0 {
			// The receipt and the authorization to resume its replies must survive together.
			for i := range clone.Drafts {
				child := &clone.Drafts[i]
				r := child.Reply
				if r != nil && r.ParentID == id && child.HeadSHA == work.HeadSHA && child.Status == store.DraftOpen && child.PublishIntent == nil && r.LocalReason == "" && slices.Contains(work.ReplyDraftIDs, child.ID) {
					r.AutoPending = true
				}
			}
		}
	} else if work.Posted.ReviewID != record.ReviewID {
		return fmt.Errorf("cannot repair findings for review %d", record.ReviewID)
	} else {
		// A verified legacy receipt can gain its intent and author even if
		// the review has no inline comments. Never replace known evidence.
		if work.Posted.PublishID != "" && work.Posted.PublishID != record.PublishID {
			return fmt.Errorf("saved receipt belongs to another publish intent: %s", id)
		}
		if record.PublisherID > 0 {
			if work.Posted.PublisherID > 0 && work.Posted.PublisherID != record.PublisherID {
				return fmt.Errorf("saved receipt belongs to another publisher: %s", id)
			}
			work.Posted.PublisherID = record.PublisherID
		}
		work.Posted.PublishID = record.PublishID
		if len(record.RootCommentIDs) > 0 {
			work.Posted.RootCommentIDs = maps.Clone(record.RootCommentIDs)
		}
		work.Posted.PendingReviewIDs = slices.Clone(record.PendingReviewIDs)
		if len(record.ReviewIDs) > 0 {
			work.Posted.ReviewIDs = slices.Clone(record.ReviewIDs)
		}
		if len(record.Quarantined) > 0 {
			work.Posted.Quarantined = slices.Clone(record.Quarantined)
		}
	}
	for _, entry := range entries {
		if entry.CommentID == 0 {
			continue
		}
		if err := repairBookComment(clone, id, entry); err != nil {
			return err
		}
	}
	work.Status = store.DraftPosted
	work.RetryDrops = nil
	if !keepIntent {
		work.PublishIntent = nil
	} else {
		// From here the receipt is the sole source of cleanup obligations.
		work.PublishIntent.PartReviewIDs = nil
		work.PublishIntent.PendingReviewIDs = nil
	}
	sortDocFindings(clone)
	tx.dirty[key] = true
	return tx.commit()
}

func repairBookComment(doc *PRDoc, draftID string, entry store.PRFinding) error {
	updated := false
	hasThread := false
	for i := range doc.Findings {
		row := &doc.Findings[i]
		if row.Finding.ID != entry.Finding.ID {
			continue
		}
		if row.PostedDraftID == draftID || row.CommentID == 0 {
			row.CommentID = entry.CommentID
			updated = true
		}
		if row.CommentID > 0 {
			hasThread = true
		}
	}
	if updated {
		return nil
	}
	if !hasThread {
		return fmt.Errorf("cannot save comment %d for finding %s", entry.CommentID, entry.Finding.ID)
	}
	return nil
}

func (b *Book) SavePublishEffects(id, token, publishID string, labelsSynced bool, pendingReplies map[string]int64, replies map[int64]int64, complete bool) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key, draft, err := b.claimedBookDraft(id, token)
	if err != nil {
		return err
	}
	if draft.Posted == nil || draft.PublishIntent == nil || draft.PublishIntent.ID != publishID ||
		draft.Posted.PublishID != "" && draft.Posted.PublishID != publishID {
		return fmt.Errorf("publish intent does not match saved receipt: %s", id)
	}
	tx := b.tx()
	clone := tx.docDrafts(key)
	for i := range clone.Drafts {
		if clone.Drafts[i].ID == id {
			work := &clone.Drafts[i]
			if len(replies) > 0 {
				work.Posted.ReplyIDs = maps.Clone(replies)
			}
			if complete {
				work.PublishIntent = nil
			} else {
				work.PublishIntent.LabelsSynced = labelsSynced
				work.PublishIntent.ResolutionCommentIDs = maps.Clone(pendingReplies)
			}
		}
	}
	tx.dirty[key] = true
	return tx.commit()
}

func (b *Book) UpsertPRFindings(entries []store.PRFinding) error {
	keys := make([]PRKey, len(entries))
	for i, entry := range entries {
		owner, name, ok := strings.Cut(strings.ToLower(entry.Repo), "/")
		if !ok || strings.Contains(name, "/") {
			return fmt.Errorf("invalid finding repo %q", entry.Repo)
		}
		key := NewPRKey(owner, name, entry.Number)
		if err := ValidatePRKey(key); err != nil {
			return err
		}
		keys[i] = key
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	updatedAtMs := b.now().UnixMilli()
	tx := b.tx()
	for i, entry := range entries {
		key := keys[i]
		doc := tx.docFindings(key)
		upsertFindingEntry(doc, entry, updatedAtMs, 0)
		tx.dirty[key] = true
	}
	for key := range tx.dirty {
		sortDocFindings(tx.docs[key])
	}
	return tx.commit()
}

func (b *Book) SetPRFindingStatus(repo string, number int, findingID, status, head string) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	key := findingKey(repo, number)
	doc, ok := b.docs[key]
	if !ok {
		return nil
	}
	found := false
	for _, entry := range doc.Findings {
		if entry.Finding.ID == findingID {
			found = true
		}
	}
	if !found {
		return nil
	}
	tx := b.tx()
	clone := tx.docFindings(key)
	setFindingStatus(clone, findingID, status, head, b.now().UnixMilli(), 0)
	tx.dirty[key] = true
	return tx.commit()
}

func (b *Book) ListDraftSummaries(limit int, beforeCreatedAt int64, beforeID string) ([]store.DraftSummary, error) {
	rows, _, _ := b.draftPage(limit, beforeCreatedAt, beforeID, false)
	return summarizeDraftPage(rows), nil
}

// ListPendingDraftSummaries counts matching items before the cursor and page
// limit are applied. The total is a point-in-time count of all pending drafts.
func (b *Book) ListPendingDraftSummaries(limit int, beforeCreatedAt int64, beforeID string) ([]store.DraftSummary, int, string) {
	rows, total, more := b.draftPage(limit, beforeCreatedAt, beforeID, true)
	out := summarizeDraftPage(rows)
	var next string
	if more {
		last := out[len(out)-1]
		next = fmt.Sprintf("%d:%s", last.CreatedAt.UnixMilli(), last.ID)
	}
	return out, total, next
}

func summarizeDraftPage(rows []draftPageRow) []store.DraftSummary {
	if len(rows) == 0 {
		return nil
	}
	// The saved documents are immutable, so summaries can be built without
	// holding the Book mutex after the page and transient claims are selected.
	out := make([]store.DraftSummary, 0, len(rows))
	for _, row := range rows {
		sum := store.SummarizeDraft(*row.draft, row.posting)
		if sum.RetryDrops != nil {
			drops := make([]string, len(sum.RetryDrops))
			copy(drops, sum.RetryDrops)
			sum.RetryDrops = drops
		}
		out = append(out, sum)
	}
	return out
}

func (b *Book) DraftsVersion() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	nowMs := b.now().UnixMilli()
	activeCount := 0
	for id := range b.claims {
		if b.claimActive(id, nowMs) {
			activeCount++
		}
	}
	return fmt.Sprintf("%d-%d", b.version, activeCount)
}

func (b *Book) Request(k PRKey) *Request {
	b.mu.RLock()
	defer b.mu.RUnlock()
	doc, ok := b.docs[k]
	if !ok || doc.Request == nil {
		return nil
	}
	r := *doc.Request
	return &r
}

func (b *Book) SetRequest(k PRKey, r Request) error {
	if err := ValidatePRKey(k); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	t := b.tx()
	doc := t.docMeta(k)
	req := r
	doc.Request = &req
	doc.CanceledHead = ""
	t.dirty[k] = true
	return t.commit()
}

func (b *Book) CanceledHead(k PRKey) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if doc, ok := b.docs[k]; ok {
		return doc.CanceledHead
	}
	return ""
}

func (b *Book) CancelRequest(k PRKey, head string) error {
	if head == "" {
		return b.ClearRequest(k)
	}
	if err := ValidatePRKey(k); err != nil {
		return err
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	t := b.tx()
	doc := t.docMeta(k)
	doc.Request = nil
	doc.CanceledHead = head
	t.dirty[k] = true
	return t.commit()
}

func (b *Book) ClearRequest(k PRKey) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	existing, ok := b.docs[k]
	if !ok || existing.Request == nil {
		return nil
	}
	t := b.tx()
	doc := t.docMeta(k)
	doc.Request = nil
	t.dirty[k] = true
	return t.commit()
}

func (b *Book) SetTracked(k PRKey) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	existing, ok := b.docs[k]
	if !ok || existing.Tracked {
		return nil
	}
	t := b.tx()
	doc := t.docMeta(k)
	doc.Tracked = true
	t.dirty[k] = true
	return t.commit()
}

const maxCoveredHeads = 64

func (b *Book) RecordCoveredHead(k PRKey, head string) error {
	head = strings.ToLower(strings.TrimSpace(head))
	if head == "" {
		return nil
	}
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	if existing, ok := b.docs[k]; ok && existing.Tracked && slices.Contains(existing.CoveredHeads, head) {
		return nil
	}
	t := b.tx()
	doc := t.docMeta(k)
	doc.Tracked = true
	if !slices.Contains(doc.CoveredHeads, head) {
		doc.CoveredHeads = append(doc.CoveredHeads, head)
		if len(doc.CoveredHeads) > maxCoveredHeads {
			doc.CoveredHeads = doc.CoveredHeads[len(doc.CoveredHeads)-maxCoveredHeads:]
		}
	}
	t.dirty[k] = true
	return t.commit()
}

func (b *Book) CoveredHeads(k PRKey) map[string]bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	covered := map[string]bool{}
	doc, ok := b.docs[k]
	if !ok {
		return covered
	}
	for _, h := range doc.CoveredHeads {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			covered[h] = true
		}
	}
	return covered
}

func (b *Book) Facts(k PRKey) (tracked, hasPostedDraft bool, reviewedHeads map[string]bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	reviewedHeads = map[string]bool{}
	doc, ok := b.docs[k]
	if !ok {
		return false, false, reviewedHeads
	}
	tracked = doc.Tracked
	for _, d := range doc.Drafts {
		if d.Reply != nil {
			continue
		}
		if d.Status == store.DraftPosted {
			hasPostedDraft = true
		}
		if d.Status == store.DraftOpen || d.Status == store.DraftPosted {
			reviewedHeads[strings.ToLower(d.HeadSHA)] = true
		}
	}
	return tracked, hasPostedDraft, reviewedHeads
}

func (b *Book) Keys() []PRKey {
	b.mu.RLock()
	defer b.mu.RUnlock()
	keys := make([]PRKey, 0, len(b.docs))
	for k := range b.docs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].FullName() != keys[j].FullName() {
			return keys[i].FullName() < keys[j].FullName()
		}
		return keys[i].Number < keys[j].Number
	})
	return keys
}

func (b *Book) PendingIntents() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var ids []string
	for _, doc := range b.docs {
		for _, d := range doc.Drafts {
			if d.PublishIntent != nil {
				ids = append(ids, d.ID)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func (b *Book) HasOpenDraft(k PRKey) bool {
	return b.hasMatchingDraft(k, func(d *store.Draft) bool { return d.Status == store.DraftOpen })
}

// HasPendingDraft retains the same receipts as the pending-drafts index for
// PR visibility and close verification. A posted review with an unresolved
// intent needs reconciliation, but does not make the repository active.
func (b *Book) HasPendingDraft(k PRKey) bool {
	return b.hasMatchingDraft(k, draftNeedsAttention)
}

func (b *Book) hasMatchingDraft(k PRKey, matches func(*store.Draft) bool) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	doc, ok := b.docs[k]
	if !ok {
		return false
	}
	for i := range doc.Drafts {
		if matches(&doc.Drafts[i]) {
			return true
		}
	}
	return false
}

// PendingAutoReplies omits uncertain writes: only intent reconciliation owns those.
func (b *Book) PendingAutoReplies(parent string) []store.Draft {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var out []store.Draft
	collect := func(doc *PRDoc) {
		for _, d := range doc.Drafts {
			if d.Reply != nil && d.Reply.AutoPending && (parent == "" || d.Reply.ParentID == parent) && d.Status == store.DraftOpen && d.PublishIntent == nil {
				out = append(out, cloneDraft(d))
			}
		}
	}
	if parent != "" {
		_, doc, i := b.findDraft(parent)
		if doc != nil && doc.Drafts[i].Posted != nil && len(doc.Drafts[i].ReplyDraftIDs) > 0 {
			collect(doc)
		}
	} else {
		for _, doc := range b.docs {
			collect(doc)
		}
	}
	return out
}

func (b *Book) RecordAutoReply(id string, p Publication) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	k, doc, i := b.findDraft(id)
	if doc == nil {
		return store.ErrDraftNotFound
	}
	d := doc.Drafts[i]
	if d.Reply == nil || !d.Reply.AutoPending || d.Posted != nil || d.PublishIntent != nil {
		return nil
	}
	tx := b.tx()
	r := tx.docDrafts(k).Drafts[i].Reply
	r.AutoPending = p.Status == "deferred"
	r.RetryAt = p.RetryAt
	r.LocalReason = p.Reason
	if r.LocalReason == "" {
		r.LocalReason = p.Error
	}
	if r.LocalReason == "" {
		r.LocalReason = p.Status
	}
	tx.dirty[k] = true
	return tx.commit()
}
