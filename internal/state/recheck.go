package state

import (
	"cmp"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

const RecheckMergeWindow = 5 * time.Minute

type RecheckTrigger = store.ReplyTrigger

type RecheckKey struct {
	PendingFrom int64     `json:"pending_from,omitempty"`
	GroupID     int64     `json:"group_id,omitempty"`
	Members     string    `json:"members,omitempty"`
	FindingID   string    `json:"finding_id"`
	DraftID     string    `json:"draft_id"`
	Head        string    `json:"head"`
	RootID      int64     `json:"root_id"`
	CommentID   int64     `json:"comment_id"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// WithTriggers keeps exact evidence comparable across inbox and book reloads.
func (k RecheckKey) WithTriggers(triggers []RecheckTrigger) RecheckKey {
	members := slices.Clone(triggers)
	slices.SortFunc(members, func(a, b RecheckTrigger) int { return cmp.Compare(a.CommentID, b.CommentID) })
	for i := range members {
		t := &members[i]
		t.UpdatedAt = t.UpdatedAt.UTC()
		v := RecheckKey{CommentID: t.CommentID, UpdatedAt: t.UpdatedAt}
		if i == 0 || v.CompareVersion(k) > 0 {
			k.CommentID, k.UpdatedAt = v.CommentID, v.UpdatedAt
		}
	}
	data, err := json.Marshal(members)
	if err != nil {
		return RecheckKey{}
	}
	k.Members = string(data)
	return k
}

func (k RecheckKey) expands(last RecheckKey) bool {
	if k.GroupID <= 0 || k.GroupID != last.GroupID || k.PendingFrom != last.PendingFrom || k.Head != last.Head ||
		k.DraftID != last.DraftID || k.RootID != last.RootID || k.FindingID != last.FindingID || k.Members == last.Members {
		return false
	}
	var old, next []RecheckTrigger
	if json.Unmarshal([]byte(last.Members), &old) != nil || json.Unmarshal([]byte(k.Members), &next) != nil || len(old) == 0 || len(next) <= len(old) {
		return false
	}
	j := 0
	for i, t := range next {
		if t.CommentID <= 0 || (i > 0 && t.CommentID <= next[i-1].CommentID) || k.UpdatedAt.Sub(t.UpdatedAt) >= RecheckMergeWindow || t.UpdatedAt.After(k.UpdatedAt) {
			return false
		}
		if j < len(old) && t == old[j] {
			j++
		}
	}
	return j == len(old)
}

func (k RecheckKey) pendingAfter(last RecheckKey) bool {
	if k.PendingFrom <= 0 || k.PendingFrom != last.GroupID || k.GroupID <= 0 || k.GroupID == last.GroupID ||
		k.Head != last.Head || k.DraftID != last.DraftID || k.RootID != last.RootID ||
		k.FindingID != last.FindingID || k.CompareVersion(last) <= 0 {
		return false
	}
	var old, next []RecheckTrigger
	if json.Unmarshal([]byte(last.Members), &old) != nil || json.Unmarshal([]byte(k.Members), &next) != nil ||
		len(old) == 0 || len(next) == 0 || k.WithTriggers(next) != k {
		return false
	}
	earliest := last.UpdatedAt
	seen := make(map[int64]bool, len(old)+len(next))
	for _, t := range old {
		seen[t.CommentID] = true
		if t.UpdatedAt.Before(earliest) {
			earliest = t.UpdatedAt
		}
	}
	if seen[k.GroupID] {
		return false
	}
	for _, t := range next {
		if t.CommentID <= 0 || seen[t.CommentID] || t.UpdatedAt.Sub(earliest) < RecheckMergeWindow || k.UpdatedAt.Sub(t.UpdatedAt) >= RecheckMergeWindow {
			return false
		}
		seen[t.CommentID] = true
	}
	return seen[k.GroupID]
}

func (row FindingEntry) ClosedByRecheck() bool {
	r := row.Recheck
	return (row.Status == store.PRFindingResolved || row.Status == store.PRFindingRebutted) &&
		r != nil && r.Result.Status == row.Status && r.Applied.Members != "" &&
		cmp.Or(r.AppliedHead, r.Applied.Head) == row.LastCheckedHead && r.Applied.DraftID == row.PostedDraftID && r.Applied == r.Consumed
}

// CompareVersion orders replies independently of authorization and polling order.
func (k RecheckKey) CompareVersion(other RecheckKey) int {
	if n := k.UpdatedAt.Compare(other.UpdatedAt); n != 0 {
		return n
	}
	return cmp.Compare(k.CommentID, other.CommentID)
}

// A push can consume a newer trigger without producing a standalone result.
type recheckState struct {
	Covered     RecheckKey      `json:"covered,omitzero"`
	AlsoApplied RecheckKey      `json:"also_applied,omitzero"`
	Handoff     recheckHandoff  `json:"handoff,omitzero"`
	AppliedHead string          `json:"applied_head,omitempty"`
	Consumed    RecheckKey      `json:"consumed"`
	Applied     RecheckKey      `json:"applied,omitzero"`
	Result      finding.Recheck `json:"result,omitzero"`
}

type recheckHandoff struct {
	Key        RecheckKey `json:"key"`
	Head       string     `json:"head"`
	DraftID    string     `json:"draft_id,omitempty"`
	Generation uint64     `json:"generation,omitempty"`
}

func (h recheckHandoff) matches(key RecheckKey) bool {
	return h.Head != "" && (key == h.Key || key.expands(h.Key))
}

// RecheckHead keeps the inbox key stable when a push advances execution.
func (row FindingEntry) RecheckHead(key RecheckKey) string {
	if r := row.Recheck; r != nil {
		if h := r.Handoff; h.matches(key) {
			return h.Head
		}
		if r.AppliedHead != "" && r.Applied == r.Consumed && (key.expands(r.Applied) || (row.ClosedByRecheck() && key.pendingAfter(r.Applied))) {
			return r.AppliedHead
		}
	}
	return key.Head
}

func (row FindingEntry) HasRecheckHandoff() bool {
	return row.Recheck != nil && row.Recheck.Handoff.DraftID != ""
}

func (row FindingEntry) BoundRecheck(key RecheckKey) bool {
	return row.HasRecheckHandoff() && row.Recheck.Handoff.matches(key)
}

func (doc *PRDoc) handoffRechecks(d *store.Draft, unread, rejected []RecheckKey) {
	if d.Status != store.DraftOpen || d.HeadSHA == "" {
		return
	}
	unread = slices.Clip(unread)
	// A later push may have started with the unread group already in flight.
	for _, row := range doc.Findings {
		if row.Recheck != nil && row.Recheck.Handoff.Head != "" {
			// An invalid input is neither consumed nor a reason to hold this push.
			if !slices.ContainsFunc(rejected, row.Recheck.Handoff.matches) {
				unread = append(unread, row.Recheck.Handoff.Key)
			}
		}
	}
	for _, key := range unread {
		i := doc.recheckIndex(key)
		if i < 0 {
			continue
		}
		row := &doc.Findings[i]
		j := slices.IndexFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ID == key.FindingID })
		if j >= 0 {
			if !d.Rechecks[j].ExecutionFailed {
				continue
			}
		} else if (row.Recheck == nil || row.Recheck.Handoff.Head == "") && (!row.ClosedByRecheck() || d.HeadSHA == key.Head) {
			continue
		}
		if row.Recheck == nil {
			row.Recheck = &recheckState{}
		}
		r := row.Recheck
		if r.Handoff.Head != "" && !r.Handoff.matches(key) {
			continue
		}
		r.Handoff = recheckHandoff{Key: key, Head: d.HeadSHA, DraftID: d.ID}
		if !slices.Contains(d.PendingRechecks, key.FindingID) {
			d.PendingRechecks = append(d.PendingRechecks, key.FindingID)
		}
	}
}

func (doc *PRDoc) recheckIndex(key RecheckKey) int {
	if doc == nil || key.FindingID == "" || key.DraftID == "" || key.RootID <= 0 || key.CommentID <= 0 || key.UpdatedAt.IsZero() || key.Head == "" {
		return -1
	}
	for i, row := range doc.Findings {
		if row.Finding.ID != key.FindingID || row.PostedDraftID != key.DraftID || (row.CommentID != 0 && row.CommentID != key.RootID) {
			continue
		}
		if row.CommentID == 0 {
			// C01 can identify a thread from its posted receipt before row repair.
			matched := false
			for _, d := range doc.Drafts {
				if d.ID == key.DraftID && d.Posted != nil && d.Posted.RootCommentIDs[key.FindingID] == key.RootID {
					matched = true
					break
				}
			}
			if !matched {
				return -1
			}
		}
		if row.Recheck != nil && row.Recheck.Covered == key {
			return -1
		}
		// A pending reply can advance the maximum version or leave it unchanged.
		// A pre-closure pending command outside the merge window keeps its own identity.
		if row.ClosedByRecheck() {
			if key.expands(row.Recheck.Applied) || key.pendingAfter(row.Recheck.Applied) {
				return i
			}
			return -1
		}
		if row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear {
			return -1
		}
		if row.Recheck != nil {
			last := row.Recheck.Consumed
			if last.RootID == key.RootID && last.DraftID == key.DraftID {
				if order := key.CompareVersion(last); order < 0 || order == 0 && !key.expands(last) {
					return -1
				}
			}
		}
		return i
	}
	return -1
}

func (b *Book) RecheckTarget(k PRKey, key RecheckKey) (FindingEntry, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	doc := b.docs[k]
	i := doc.recheckIndex(key)
	if i < 0 {
		return FindingEntry{}, false
	}
	return cloneFindingEntry(doc.Findings[i]), true
}

func (b *Book) ApplyRecheck(k PRKey, key RecheckKey, before FindingEntry, result finding.Recheck, finish AttemptEvent, included ...RecheckKey) (bool, error) {
	return b.ApplyRecheckWithReplies(k, key, before, result, finish, nil, included...)
}

func (b *Book) ApplyRecheckWithReplies(k PRKey, key RecheckKey, before FindingEntry, result finding.Recheck, finish AttemptEvent, replies []store.Draft, included ...RecheckKey) (bool, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	doc := b.docs[k]
	i := doc.recheckIndex(key)
	if i < 0 || !reflect.DeepEqual(doc.Findings[i], before) {
		return false, nil
	}
	var also RecheckKey
	// A newer independent group may advance the watermark only if the same
	// execution verified the outstanding draft evidence too.
	if before.HasRecheckHandoff() && !before.BoundRecheck(key) {
		if len(included) != 1 || !before.BoundRecheck(included[0]) || doc.recheckIndex(included[0]) != i ||
			before.RecheckHead(included[0]) != finish.Head || key.CompareVersion(included[0]) <= 0 {
			return false, nil
		}
		also = included[0]
	}
	if result.ExecutionFailed {
		return false, fmt.Errorf("cannot apply failed recheck for %q", key.FindingID)
	}
	if result.ID != key.FindingID {
		return false, fmt.Errorf("recheck %q does not match finding %q", result.ID, key.FindingID)
	}
	switch result.Status {
	case finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted:
	default:
		return false, fmt.Errorf("invalid recheck status %q", result.Status)
	}
	if !finish.isSuccessfulFinish() || finish.PR != k.String() || finish.Head != before.RecheckHead(key) || finish.DraftID != "" {
		return false, fmt.Errorf("invalid recheck completion event")
	}
	tx := b.tx()
	doc = tx.doc(k)
	var staged []store.Draft
	if len(replies) > 0 {
		staged = make([]store.Draft, len(replies))
		for j := range replies {
			staged[j] = cloneDraft(replies[j])
		}
	}
	if err := b.stageReplies(doc, finish.Head, staged, []RecheckKey{key, also}); err != nil {
		return false, err
	}
	if len(staged) > 0 {
		finish.DraftID = staged[0].ID
	}
	row := &doc.Findings[i]
	row.Status = result.Status
	row.LastCheckedHead = finish.Head
	if now := b.now().UTC(); now.After(row.UpdatedAt) {
		row.UpdatedAt = now
	}
	if row.Recheck != nil {
		h := row.Recheck.Handoff
		if h.DraftID != "" && h.Head == finish.Head && (h.matches(key) || also.GroupID != 0) {
			doc.completeDraftRecheck(h, result, staged)
		}
	}
	next := &recheckState{Consumed: key, Applied: key, AlsoApplied: also, Result: result}
	if r := row.Recheck; r != nil && r.Covered.CompareVersion(key) > 0 {
		next.Covered = r.Covered
	}
	row.Recheck = next
	if finish.Head != key.Head {
		row.Recheck.AppliedHead = finish.Head
	}
	doc.stageAttemptFinish(finish)
	tx.dirty[k] = true
	if err := tx.commitWith(func() {
		for _, r := range staged {
			b.ids[r.ID] = k
		}
	}); err != nil {
		return false, err
	}
	copy(replies, staged)
	return true, nil
}

func (doc *PRDoc) completeDraftRecheck(h recheckHandoff, result finding.Recheck, replies []store.Draft) {
	for i := range doc.Drafts {
		d := &doc.Drafts[i]
		if d.ID != h.DraftID || d.HeadSHA != h.Head || d.Status != store.DraftOpen || d.PublishIntent != nil || d.Posted != nil {
			continue
		}
		pending := slices.Index(d.PendingRechecks, result.ID)
		if pending < 0 {
			return
		}
		d.PendingRechecks = slices.Delete(d.PendingRechecks, pending, pending+1)
		doc.linkReplies(d, replies)
		if j := slices.IndexFunc(d.Rechecks, func(r finding.Recheck) bool { return r.ID == result.ID }); j >= 0 {
			wasFailed := d.Rechecks[j].ExecutionFailed
			d.Rechecks[j] = result
			if wasFailed && !result.ExecutionFailed {
				d.ClearRecheckFailure()
			}
		} else {
			d.Rechecks = append(d.Rechecks, result)
		}
		return
	}
}

// A merged request keeps its first comment ID even if later evidence arrives.
func ReplyID(root, request int64) string { return fmt.Sprintf("reply-%d-%d", root, request) }

func (b *Book) stageReplies(doc *PRDoc, head string, replies []store.Draft, keys []RecheckKey) error {
	for i := range replies {
		d := &replies[i]
		r := d.Reply
		if r == nil || r.RequestID <= 0 || r.RootID <= 0 || r.OriginID == "" || r.FindingID == "" || d.HeadSHA != head || NewPRKey(d.Owner, d.Repo, d.Number) != doc.Key ||
			len(d.Rechecks) != 1 || d.Rechecks[0].ID != r.FindingID || len(keys) > 0 && !slices.ContainsFunc(keys, func(key RecheckKey) bool {
			return key.RootID == r.RootID && key.DraftID == r.OriginID && key.FindingID == r.FindingID && cmp.Or(key.GroupID, key.CommentID) == r.RequestID
		}) {
			return fmt.Errorf("invalid recheck reply for %s", doc.Key)
		}
		d.ID = ReplyID(r.RootID, r.RequestID)
		if j := slices.IndexFunc(doc.Drafts, func(old store.Draft) bool { return old.ID == d.ID }); j >= 0 {
			old := doc.Drafts[j].Reply
			if old == nil || old.RootID != r.RootID || old.RequestID != r.RequestID || old.FindingID != r.FindingID || old.OriginID != r.OriginID {
				return fmt.Errorf("conflicting reply %s", d.ID)
			}
			existing := doc.Drafts[j]
			if existing.Status == store.DraftOpen && existing.PublishIntent == nil && !b.claimActive(d.ID, b.now().UnixMilli()) && old.ViewerID == r.ViewerID && old.BaseURL == r.BaseURL {
				d.CreatedAt = existing.CreatedAt
				normalizeBookDraftStatus(d)
				doc.Drafts[j] = cloneDraft(*d)
			} else {
				*d = cloneDraft(existing)
			}
			continue
		}
		if _, exists := b.ids[d.ID]; exists {
			return fmt.Errorf("reply %s belongs to another PR", d.ID)
		}
		d.CreatedAt = b.now().UTC()
		normalizeBookDraftStatus(d)
		doc.Drafts = append(doc.Drafts, cloneDraft(*d))
	}
	if len(replies) > 0 {
		sortDocDrafts(doc)
	}
	return nil
}

func (doc *PRDoc) linkReplies(d *store.Draft, replies []store.Draft) {
	for _, reply := range replies {
		for i := range doc.Drafts {
			child := &doc.Drafts[i]
			if child.ID == reply.ID && child.Reply != nil && child.Status == store.DraftOpen && child.PublishIntent == nil && !child.Reply.AutoPending {
				child.Reply.ParentID = d.ID
				reply.Reply.ParentID = d.ID
			}
		}
		if d.ReplyRequests == nil {
			d.ReplyRequests = make(map[string]int64)
		}
		d.ReplyRequests[reply.Reply.FindingID] = reply.Reply.RequestID
		if !slices.Contains(d.ReplyDraftIDs, reply.ID) {
			d.ReplyDraftIDs = append(d.ReplyDraftIDs, reply.ID)
		}
	}
}

func (b *Book) RecheckResult(k PRKey, key RecheckKey) (finding.Recheck, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	key.UpdatedAt = key.UpdatedAt.UTC()
	if doc := b.docs[k]; doc != nil {
		for _, row := range doc.Findings {
			if row.Finding.ID == key.FindingID && row.Recheck != nil && row.Recheck.Result.ID != "" {
				applied := row.Recheck.Applied
				applied.UpdatedAt = applied.UpdatedAt.UTC()
				if applied == key || (row.Recheck.AlsoApplied.GroupID != 0 && row.Recheck.AlsoApplied == key) {
					return row.Recheck.Result, true
				}
			}
		}
	}
	return finding.Recheck{}, false
}

func (b *Book) CancelRecheck(k PRKey, key RecheckKey) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	i := b.docs[k].recheckIndex(key)
	if i < 0 {
		return nil
	}
	tx := b.tx()
	doc := tx.docFindings(k)
	if r := doc.Findings[i].Recheck; r != nil && r.Handoff.DraftID != "" {
		// Invalidate the canceled attempt's snapshot while the draft waits for a retry.
		r.Handoff.Generation++
	} else {
		doc.consumeRechecks([]RecheckKey{key})
	}
	tx.dirty[k] = true
	return tx.commit()
}

func (doc *PRDoc) consumeRechecks(keys []RecheckKey, unread ...RecheckKey) {
	for _, key := range keys {
		i := doc.recheckIndex(key)
		if i < 0 {
			continue
		}
		row := &doc.Findings[i]
		if row.Recheck == nil {
			row.Recheck = &recheckState{}
		}
		// Keep the closing snapshot eligible for handoff until the unread sibling runs.
		if j := slices.IndexFunc(unread, func(q RecheckKey) bool { return q.FindingID == key.FindingID && doc.recheckIndex(q) == i }); j >= 0 {
			pending := unread[j]
			if key.PendingFrom != 0 && pending.PendingFrom == key.PendingFrom && pending.GroupID != key.GroupID {
				row.Recheck.Covered = key
			}
			continue
		}
		row.Recheck.Consumed = key
		row.Recheck.Handoff = recheckHandoff{}
	}
}
