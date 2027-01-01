package tray

import (
	"time"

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
	scope            queueScope
	wait             waitBucket
	query, selected  string
	target           string
	receipts         map[string]postReceipt
	scrollToSelected bool
	row              int
	split            float32
	history          historyPage
	detail           *prDetails
	manual           manualForm
	batch            batchView
	batchIndex       *batchIndexState
	dialog           reviewDialog
	removal          removalDialog
	onRenderMD       func(string)
}

type prDetails struct {
	cache prCacheState

	key, head, draftID, account, signature string
	revision, dispatchRevision             uint64
	dispatchInput, fullDispatch            *engine.DispatchView
	dispatchReadAt                         time.Time
	dispatchLoading                        bool
	draftRev, timelineRev                  uint64
	timeline                               api.Timeline
	timelineErr, draftErr                  error
	loading, fetching                      bool
	draft                                  store.Draft
	dropped                                map[string]bool
	opened                                 map[string]*bool
	liveRow, liveReplay                    string
	liveReplayStarted                      time.Time
	liveGroup                              string
}

func (d *prDetails) expanded(key string) *bool { return d.disclosure(key, false) }

// disclosure returns the remembered state of a collapsible, which starts at
// open until the reader changes it.
func (d *prDetails) disclosure(key string, open bool) *bool {
	if d.opened[key] == nil {
		d.opened[key] = &open
	}
	return d.opened[key]
}

type manualForm struct {
	retryID, lastAttemptID, head, account string
	open, advanced                        bool
	repo, number                          string
	params                                state.ReviewParams
}

func (m manualForm) hasAdvancedParams() bool {
	return m.params.Plan != "" || m.params.Intensity != "" || m.params.FSBackend != ""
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
