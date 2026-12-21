package state

import (
	"cmp"
	"fmt"
	"reflect"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

type RecheckKey struct {
	FindingID string    `json:"finding_id"`
	DraftID   string    `json:"draft_id"`
	Head      string    `json:"head"`
	RootID    int64     `json:"root_id"`
	CommentID int64     `json:"comment_id"`
	UpdatedAt time.Time `json:"updated_at"`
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
	Consumed RecheckKey      `json:"consumed"`
	Applied  RecheckKey      `json:"applied,omitzero"`
	Result   finding.Recheck `json:"result,omitzero"`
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
		if row.Status != store.PRFindingOpen && row.Status != store.PRFindingUnclear {
			return -1
		}
		if row.Recheck != nil {
			last := row.Recheck.Consumed
			if last.RootID == key.RootID && last.DraftID == key.DraftID && key.CompareVersion(last) <= 0 {
				return -1
			}
		}
		return i
	}
	return -1
}

func (b *Book) RecheckTarget(k PRKey, key RecheckKey) (FindingEntry, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	doc := b.docs[k]
	i := doc.recheckIndex(key)
	if i < 0 {
		return FindingEntry{}, false
	}
	row := doc.Findings[i]
	row.PRFinding = clonePRFinding(row.PRFinding)
	if row.Recheck != nil {
		copy := *row.Recheck
		row.Recheck = &copy
	}
	return row, true
}

func (b *Book) ApplyRecheck(k PRKey, key RecheckKey, before FindingEntry, result finding.Recheck, finish AttemptEvent) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	doc := b.docs[k]
	i := doc.recheckIndex(key)
	if i < 0 || !reflect.DeepEqual(doc.Findings[i], before) {
		return false, nil
	}
	if result.ID != key.FindingID {
		return false, fmt.Errorf("recheck %q does not match finding %q", result.ID, key.FindingID)
	}
	switch result.Status {
	case finding.RecheckOpen, finding.RecheckUnclear, finding.RecheckResolved, finding.RecheckRebutted:
	default:
		return false, fmt.Errorf("invalid recheck status %q", result.Status)
	}
	if !finish.isSuccessfulFinish() || finish.PR != k.String() || finish.Head != key.Head || finish.DraftID != "" {
		return false, fmt.Errorf("invalid recheck completion event")
	}
	tx := b.tx()
	doc = tx.doc(k)
	row := &doc.Findings[i]
	row.Status = result.Status
	row.LastCheckedHead = key.Head
	if now := b.now().UTC(); now.After(row.UpdatedAt) {
		row.UpdatedAt = now
	}
	row.Recheck = &recheckState{Consumed: key, Applied: key, Result: result}
	doc.stageAttemptFinish(finish)
	tx.dirty[k] = true
	err := tx.commit()
	return err == nil, err
}

func (b *Book) RecheckResult(k PRKey, key RecheckKey) (finding.Recheck, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key.UpdatedAt = key.UpdatedAt.UTC()
	if doc := b.docs[k]; doc != nil {
		for _, row := range doc.Findings {
			if row.Finding.ID == key.FindingID && row.Recheck != nil && row.Recheck.Result.ID != "" {
				applied := row.Recheck.Applied
				applied.UpdatedAt = applied.UpdatedAt.UTC()
				if applied == key {
					return row.Recheck.Result, true
				}
			}
		}
	}
	return finding.Recheck{}, false
}

func (b *Book) CancelRecheck(k PRKey, key RecheckKey) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.docs[k].recheckIndex(key) < 0 {
		return nil
	}
	tx := b.tx()
	tx.doc(k).consumeRechecks([]RecheckKey{key})
	tx.dirty[k] = true
	return tx.commit()
}

func (doc *PRDoc) consumeRechecks(keys []RecheckKey) {
	for _, key := range keys {
		i := doc.recheckIndex(key)
		if i < 0 {
			continue
		}
		row := &doc.Findings[i]
		if row.Recheck == nil {
			row.Recheck = &recheckState{}
		}
		row.Recheck.Consumed = key
	}
}
