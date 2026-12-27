package tray

import (
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	prFilterAttention = iota
	prFilterActive
	prFilterAll
)

type prsPage struct {
	exclusions       map[string]map[string]bool
	filter           int
	filterChosen     bool
	query, selected  string
	target           string
	receipts         map[string]postReceipt
	scrollToSelected bool
	list             ui.ListState
	row              int
	split            float32
	history          historyPage
	detail           *prDetails
	manual           manualForm
	batch            batchView
	dialog           reviewDialog
}

type prDetails struct {
	key, head, draftID, account, signature string
	revision                               uint64
	timeline                               api.Timeline
	timelineErr, draftErr                  error
	loading, fetching                      bool
	draft                                  store.Draft
	dropped                                map[string]bool
	opened                                 map[string]*bool
}

func (d *prDetails) expanded(key string) *bool {
	if d.opened[key] == nil {
		d.opened[key] = new(bool)
	}
	return d.opened[key]
}

type manualForm struct {
	retryID, head, account string
	open                   bool
	repo, number           string
	params                 state.ReviewParams
}

type batchView struct {
	revision string
	excluded map[string]bool
	open     bool
	preview  engine.BatchPreview
	progress engine.BatchProgress
	id       string
}

func (b batchView) running() bool {
	return b.progress.BatchID != "" && !b.progress.Done && !b.progress.Stopped
}

type reviewDialog struct {
	draftHead, findingID                              string
	detail                                            *prDetails
	exclude                                           bool
	requestID, attemptID                              string
	open                                              bool
	action, key, id, intent, head, identity, revision string
	drops                                             []string
	preview                                           api.DraftReview
}
