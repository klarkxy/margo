package tray

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/engine"
)

// Discovery belongs to the account, not to the receipt currently on screen.
// An active index contains only IDs and never replaces a confirmed selection.
type batchIndexState struct {
	account     string
	generation  uint64
	probedAt    time.Time
	unsupported bool
}

// A reconnect resets the page and all in-flight callbacks. Remember only
// the owner's receipt IDs, never a preview, selection or old PR details.
func (a *App) rememberBatchIDs() {
	b := a.prs.batch
	if !b.running() && len(b.others) == 0 {
		return
	}
	ids := make([]string, 0, 1+len(b.others))
	if b.running() && b.id != "" {
		ids = append(ids, b.id)
	}
	a.resumeBatches = engine.BatchIndex{Account: b.account(), IDs: append(ids, b.others...)}
}

// Local opt-outs belong to the account that dismissed the receipt.
type batchDismissals struct {
	account string
	// A lost POST may surface later. Retire an uncertain dismissal only
	// after a successful index has seen the ID become active then leave.
	ids map[string]bool
}

func (a *App) batchSession() *batchIndexState {
	if a.prs.batchIndex == nil {
		a.prs.batchIndex = &batchIndexState{account: a.identity()}
	}
	return a.prs.batchIndex
}

func (a *App) discoverBatches() {
	client, ok := a.client.(batchDiscovery)
	if !ok || !a.batchOnline() || a.isBusy("batch.index") {
		return
	}
	session, gen := a.batchSession(), a.snap.generation
	if session.generation == gen && (session.unsupported || time.Since(session.probedAt) < 30*time.Second) {
		return
	}
	session.generation, session.probedAt, session.unsupported = gen, time.Now(), false
	var index engine.BatchIndex
	a.query("batch.index", func(ctx context.Context) error {
		var err error
		index, err = client.ActiveBatchRetries(ctx)
		return err
	}, func(err error) {
		if a.prs.batchIndex != session || gen != a.snap.generation || !a.batchOnline() || !a.batchOwner(session.account) {
			return
		}
		session.unsupported = batchEndpointMissing(err)
		if err != nil || !strings.EqualFold(index.Account, session.account) {
			return
		}
		b := &a.prs.batch
		b.mergeActive(index.IDs, a.dismissedBatches.ids)
		if a.isBusy("batch") || !a.WindowVisible() || a.page != string(PagePRs) {
			return
		}
		switch {
		case b.notice == "batch.missing" && slices.Contains(index.IDs, b.id):
			// Admission may have raced the first 404. Verify by GET only.
			b.notice = "batch.unknown"
			a.retryBatch("refresh")
		case !b.open && !b.running() && len(b.others) > 0:
			a.nextBatch(false)
		}
	})
}

// Retain the user's rotation order, then append new receipts in service
// order. An omitted current ID does not prove that a pending POST failed.
func (b *batchView) mergeActive(ids []string, dismissed map[string]bool) {
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			active[id] = true
		}
	}
	for id, seen := range dismissed {
		if active[id] {
			dismissed[id] = true
			delete(active, id)
		} else if seen {
			delete(dismissed, id)
		}
	}
	delete(active, b.id)
	others := make([]string, 0, len(active))
	for _, order := range [][]string{b.others, ids} {
		for _, id := range order {
			if active[id] {
				others = append(others, id)
				delete(active, id)
			}
		}
	}
	b.others = others
}

func (b batchView) canForget() bool {
	return b.running() && (b.notice == "batch.unknown" || b.notice == "batch.missing" || b.notice == "batch.unavailable")
}

func (a *App) forgetBatch() {
	b := &a.prs.batch
	if a.isBusy("batch") || !a.batchOnline() || !b.canForget() || !a.batchOwner(b.account()) {
		return
	}
	d := &a.dismissedBatches
	if !strings.EqualFold(d.account, b.account()) {
		*d = batchDismissals{account: b.account(), ids: make(map[string]bool)}
	}
	// An in-flight index may predate admission. Its omission cannot
	// retire a dismissal made after that read started.
	d.ids[b.id] = b.progress.BatchID != "" && !a.isBusy("batch.index")
	a.nextBatch(false)
}
