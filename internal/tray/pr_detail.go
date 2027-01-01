package tray

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func (a *App) disclosureSignal(open *bool) *ui.Signal[bool] {
	sig := bindSignal(a, open)
	ui.Watch(sig.Get, func(v, prev bool) {
		if v != prev && *open != v {
			*open = v
		}
	})
	return sig
}

func (a *App) collapsible(key, label string, open *bool, content func()) ui.Element {
	return ui.Collapsible(label, a.disclosureSignal(open), content).Key(key).Style(fillW)
}

func (a *App) loadTimeline(d *prDetails, key state.PRKey, before string) {
	if d.loading {
		return
	}
	d.loading = true
	d.timelineErr = nil
	if before == "" {
		d.cache.entries = nil
		d.cache.summaryRev++
		d.cache.attemptRev++
	}
	var page api.Timeline
	legacy := !a.snap.Status.Workbench
	a.query("", func(ctx context.Context) error {
		var err error
		if !legacy {
			page, err = a.client.Timeline(ctx, key, before)
		}
		var apiErr *api.Error
		if before == "" && (legacy || errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound) {
			records, legacyErr := a.client.PRAttempts(ctx, key, 200)
			page = api.BuildTimeline(nil, records, 0)
			return legacyErr
		}
		return err
	}, func(err error) {
		if a.prs.detail != d {
			return
		}
		d.loading = false
		d.timelineErr = err
		if err == nil {
			page = a.snap.reviewScope().timeline(key.FullName(), page)
			if before == "" {
				d.timeline = page
			} else {
				d.timeline.Events = append(d.timeline.Events, page.Events...)
				d.timeline.Before = page.Before
			}
		}
		d.timelineRev++
	})
}

func (a *App) loadDraft(d *prDetails) {
	if d.draftID == "" || d.fetching {
		return
	}
	d.fetching = true
	d.draftErr = nil
	id := d.draftID
	var draft store.Draft
	a.query("", func(ctx context.Context) error {
		var err error
		draft, _, err = a.client.DraftPreview(ctx, id, nil)
		return err
	}, func(err error) {
		if a.prs.detail != d {
			return
		}
		d.fetching = false
		if err == nil && (draft.Reply != nil || draft.ID != id || prKey(draft.Owner+"/"+draft.Repo, draft.Number) != d.key) {
			err = fmt.Errorf("%s", a.T("pr.changed"))
		}
		d.draftErr = err
		if err == nil {
			d.draft = draft
			edits := a.prs.exclusions[id]
			d.dropped = map[string]bool{}
			for _, k := range draft.RetryDrops {
				d.dropped[k] = true
			}
			maps.Copy(d.dropped, edits)
			for key := range d.dropped {
				if !d.selectableFinding(key) {
					delete(d.dropped, key)
					delete(edits, key)
				}
			}
		}
		d.draftRev++
	})
}

func (d *prDetails) selectableFinding(id string) bool {
	return !slices.Contains(d.draft.PreviouslyPosted, id) && slices.ContainsFunc(d.draft.Findings, func(f finding.Finding) bool {
		return f.ID == id && postableFinding(f)
	})
}

func (a *App) details(it PRItem) *prDetails {
	id, sig := "", string(it.Kind)+":"+it.Reason
	if it.Historical && it.View.Last != nil {
		sig += ":history:" + it.View.Last.ID
	}
	if it.Draft != nil {
		id = it.Draft.ID
		sig += fmt.Sprint(it.Draft.Status, it.Draft.Posting, it.Draft.PublishIntentID, it.Draft.RetryDrops,
			it.Draft.HeadSHA, it.Draft.PublishStatus, it.Draft.PendingRecheckCount, it.Draft.Incomplete, it.Draft.CoverageStatus, it.View.AttemptsRevision,
			it.Draft.PostedPartial, a.snap.Config.Revision)
	} else if last := it.View.Last; last != nil && last.Head == it.View.Head && api.IsReviewDraft(last.DraftID, last.DraftKind) && it.Kind == kindDone {
		id = last.DraftID
	}
	if cur := it.View.Current; cur != nil {
		sig += cur.NextAt.String()
	}
	var dispatchRevision uint64
	if dv := it.View.Dispatch; dv != nil {
		dispatchRevision = dv.Version
	}
	p := a.prs.detail
	if p == nil || p.key != it.Key || p.head != it.View.Head || p.draftID != id || p.account != a.identity() || p.signature != sig || !p.cache.matches(a.snap) {
		p = &prDetails{key: it.Key, head: it.View.Head, draftID: id, account: a.identity(), signature: sig, revision: it.View.AttemptsRevision, opened: map[string]*bool{}}
		p.cache = prCacheState{key: it.View.Key, epoch: a.snap.accountEpoch, generation: a.snap.generation}
		a.prs.detail = p
		p.dispatchRevision = dispatchRevision
		a.loadTimeline(p, it.View.Key, "")
		a.loadDraft(p)
	} else if !p.loading && (it.View.AttemptsRevision != p.revision || dispatchRevision != p.dispatchRevision) {
		p.revision, p.dispatchRevision = it.View.AttemptsRevision, dispatchRevision
		a.loadTimeline(p, it.View.Key, "")
	}
	a.loadDispatchCandidates(p, it.View)
	return p
}

// Idle rows omit candidates. Their health and capacity can change without a
// dispatch revision, so refresh once per poll, never once per UI frame.
func (a *App) loadDispatchCandidates(d *prDetails, view engine.PRView) {
	dv := view.Dispatch
	if dv == nil || len(dv.Candidates) != 0 || dv.Selection == "" || dv.Error != "" || !a.snap.Online || a.snap.accountPending {
		d.dispatchInput, d.fullDispatch = nil, nil
		return
	}
	if d.dispatchLoading || d.dispatchReadAt.Equal(a.snap.FetchedAt) && d.dispatchInput.Equal(dv) {
		return
	}
	d.dispatchInput, d.dispatchReadAt, d.dispatchLoading = dv, a.snap.FetchedAt, true
	var full engine.PRView
	a.query("", func(ctx context.Context) error {
		var err error
		full, err = a.client.PR(ctx, view.Key)
		return err
	}, func(err error) {
		d.dispatchLoading = false
		if a.prs.detail != d || !d.cache.matches(a.snap) || !a.currentAccount(d.cache.epoch) || d.dispatchInput != dv {
			return
		}
		d.fullDispatch = nil
		if err == nil && full.Key == view.Key && full.Head == d.head && full.Dispatch.Compact().Equal(dv) {
			d.fullDispatch = full.Dispatch
		}
	})
}

type prDetailState struct {
	ok      bool
	removed bool
	it      PRItem
	detail  *prDetails
}

type prHeaderKey struct {
	ok               bool
	removed          bool
	removedAt        int64
	detail           *prDetails
	title            string
	author           string
	head             string
	url              string
	hasOpenURL       bool
	kind             prKind
	attention        attnReason
	reason           string
	historical       bool
	publishing       bool
	hasRequest       bool
	requestID        string
	model            string
	runningID        string
	runningTokens    int64
	lastID           string
	retryText        string
	failureID        string
	statusLabel      string
	statusTone       tone
	statusText       string
	pubStatus        string
	pubReason        string
	pubRetryAt       int64
	pubRecon         bool
	manualOnly       bool
	draftID          string
	draftStatus      string
	draftHead        string
	draftPost        bool
	draftIntent      string
	draftHasInt      bool
	draftPart        bool
	draftRecheck     int
	draftTakeOver    bool
	draftTakeSup     bool
	draftPostedID    int64
	draftPostedURL   string
	draftPubErr      string
	draftPubWarn     string
	draftRev         uint64
	timelineRev      uint64
	timelineErr      bool
	loading          bool
	cacheSummaryRev  uint64
	cacheUnsupported bool
	online           bool
	workbench        bool
	workbenchCur     bool
	accountPend      bool
	identity         string
	rulePreviews     bool
	cfgLoaded        bool
	cfgReady         bool
	repeatCount      int
	repeatTimeout    bool
	modelFail        bool
	isTimeout        bool
	receiptOK        bool
	receiptID        string
	receiptHead      string
	receiptIdent     string
	receiptRevID     int64
	receiptURL       string
	receiptErr       string
	receiptWarn      string
	dispatchVer      uint64
	dispatchSig      string
}

type prLiveKey struct {
	detail    *prDetails
	running   bool
	recent    bool
	attemptID string
	liveRow   string
	digest    uint64
}

type prConclusionKey struct {
	detail           *prDetails
	draftID          string
	fetching         bool
	hasErr           bool
	head             string
	draftRev         uint64
	hasSummary       bool
	summaryID        string
	summaryStatus    string
	summaryPosting   bool
	summaryHasIntent bool
	summaryCanTake   bool
	summaryTakeSup   bool
	publishing       bool
	deferred         bool
}

type prTimelineKey struct {
	detail          *prDetails
	loading         bool
	hasErr          bool
	timelineRev     uint64
	dispatchCount   int
	attemptCacheRev uint64
	draftID         string
	hasOpenPath     bool
	online          bool
	waitReason      string
	localDay        int
}

func localDayKey(t time.Time) int {
	y, m, d := t.Local().Date()
	return y*10000 + int(m)*100 + d
}

func (a *App) headerKey(st prDetailState) prHeaderKey {
	if !st.ok {
		return prHeaderKey{}
	}
	it, d := st.it, st.detail
	k := prHeaderKey{
		ok:         true,
		removed:    st.removed,
		detail:     d,
		title:      it.Title,
		author:     it.Author,
		head:       it.View.Head,
		url:        it.URL,
		hasOpenURL: a.OpenURL != nil,
		kind:       it.Kind,
		attention:  it.Attention,
		reason:     it.Reason,
		historical: it.Historical,
		publishing: it.View.Publishing,
	}
	if st.removed {
		if mark, ok := a.snap.removed[it.Key]; ok && !mark.At.IsZero() {
			k.removedAt = mark.At.UnixNano()
		}
		if it.Kind != "" {
			k.statusLabel, k.statusText = a.rowStatus(it)
			_, k.statusTone = a.itemStatusChip(it)
		}
		return k
	}
	if it.View.Request != nil {
		k.hasRequest = true
		k.requestID = it.View.Request.ID
	}
	if it.View.Running != nil {
		k.runningID = it.View.Running.ID
		if it.View.Running.Usage != nil {
			k.runningTokens = it.View.Running.Usage.Total()
		}
	}
	if it.View.Last != nil {
		k.lastID = it.View.Last.ID
	}
	if fail := it.failureAttempt(); fail != nil {
		k.failureID = fail.ID
		k.modelFail = modelFailure(fail)
	}
	k.model = a.detailModel(it)
	k.isTimeout = isTimeout(it)
	k.statusLabel, k.statusTone = a.itemStatusChip(it)
	if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
		k.statusLabel = a.postedLabel(it.Draft)
		if it.Draft.PostedPartial {
			k.statusTone = toneWarning
		}
	}
	k.retryText = a.retrySummary(it)
	k.statusText = a.reason(it)
	pub := draftPublication(it, d)
	k.pubStatus = pub.Status
	k.pubReason = pub.Reason
	if !pub.RetryAt.IsZero() {
		k.pubRetryAt = pub.RetryAt.UnixNano()
	}
	k.pubRecon = pub.Reconcile
	k.manualOnly = manualDraftOnly(it, d)
	if ds := it.Draft; ds != nil {
		k.draftID = ds.ID
		k.draftStatus = ds.Status
		k.draftHead = ds.HeadSHA
		k.draftPost = ds.Posting
		k.draftIntent = ds.PublishIntentID
		k.draftHasInt = ds.HasPublishIntent
		k.draftPart = ds.PostedPartial
		k.draftRecheck = ds.PendingRecheckCount
		k.draftTakeOver = ds.CanTakeOver
		k.draftTakeSup = ds.TakeoverSupported
		k.draftPostedID = ds.PostedReviewID
		k.draftPostedURL = ds.PostedHTMLURL
		k.draftPubErr = ds.PublishError
		if len(ds.PublishWarnings) > 0 {
			k.draftPubWarn = strings.Join(ds.PublishWarnings, "\x00")
		}
	}
	if d != nil {
		k.draftRev = d.draftRev
		k.timelineRev = d.timelineRev
		k.timelineErr = d.timelineErr != nil
		k.loading = d.loading
		k.cacheSummaryRev = d.cache.summaryRev
		k.cacheUnsupported = d.cache.unsupported
		k.repeatCount, k.repeatTimeout = a.repeatedReview(it, d)
	}
	k.online = a.snap.Online
	k.workbench = a.snap.Status.Workbench
	k.workbenchCur = a.snap.workbenchCurrent()
	k.accountPend = a.snap.accountPending
	k.identity = a.identity()
	k.rulePreviews = a.snap.Status.RulePreviews
	k.cfgLoaded = a.cfg.loaded
	k.cfgReady = a.configReady()
	if r, ok := a.prs.receipts[it.Key]; ok {
		k.receiptOK = true
		k.receiptID = r.id
		k.receiptHead = r.head
		k.receiptIdent = r.identity
		k.receiptRevID = r.result.ReviewID
		k.receiptURL = r.result.HTMLURL
		if r.err != nil {
			k.receiptErr = errText(r.err)
		}
		if len(r.result.Warnings) > 0 {
			k.receiptWarn = strings.Join(r.result.Warnings, "\x00")
		}
	}
	if dv := it.View.Dispatch; dv != nil {
		k.dispatchVer = dv.Version
		var sb strings.Builder
		if len(dv.Candidates) == 0 && d != nil && d.dispatchLoading {
			sb.WriteByte('+')
		}
		sb.WriteString(a.globalCapacityText())
		sb.WriteString(dv.Selection)
		sb.WriteByte('|')
		fmt.Fprintf(&sb, "%q|%q|%q|%q|%q|%d|%q|", dv.Source, dv.SourceLabel, dv.RuleName, dv.PoolStrategy, dv.ExtraReasons, dv.RecheckAt.Unix(), dv.PendingContext)
		if dv.RuleIndex != nil {
			fmt.Fprintf(&sb, "#%d|", *dv.RuleIndex)
		}
		if last := it.View.Last; last != nil {
			sb.WriteString(last.Model)
		}
		sb.WriteByte('|')
		sb.WriteString(dv.PreferredModel)
		sb.WriteByte('|')
		sb.WriteString(dv.ActiveModel)
		sb.WriteByte('|')
		sb.WriteString(dv.WaitReason)
		sb.WriteByte('|')
		sb.WriteString(dv.Error)
		for _, c := range dv.Candidates {
			fmt.Fprintf(&sb, "|%q:%q:%q:%d/%d:%d/%d:%d:%d", c.Model, c.Health, c.Cause, c.PRInUse, c.PRLimit, c.WorkerInUse, c.WorkerLimit, c.WorkerReserved, c.Until.Unix())
		}
		k.dispatchSig = sb.String()
	}
	return k
}

type fnvHash uint64

func newFNV() fnvHash { return 14695981039346656037 }

func (h *fnvHash) writeByte(b byte) {
	*h ^= fnvHash(b)
	*h *= 1099511628211
}

func (h *fnvHash) writeUint64(v uint64) {
	for range 8 {
		h.writeByte(byte(v))
		v >>= 8
	}
}

func (h *fnvHash) writeString(str string) {
	h.writeUint64(uint64(len(str)))
	for i := range len(str) {
		h.writeByte(str[i])
	}
}

func (h *fnvHash) writeBool(v bool) {
	if v {
		h.writeByte(1)
	} else {
		h.writeByte(0)
	}
}

func (a *App) liveKey(st prDetailState) prLiveKey {
	if !st.ok || st.removed || st.detail == nil {
		return prLiveKey{}
	}
	it, d := st.it, st.detail
	var (
		running   bool
		recent    bool
		attemptID string
		plan      []review.LiveDirection
		workers   []review.LiveWorker
		at        *engine.AttemptView
	)
	now := a.nowTime()
	if it.Kind == kindRunning {
		running = true
		at = it.View.Running
		if at != nil {
			attemptID = at.ID
			workers = a.attemptWorkers(it.Key, at.ID)
			plan = a.attemptPlan(it.Key, at.ID)
		}
	} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && now.Sub(last.FinishedAt) <= 90*time.Second {
		workers = a.attemptWorkers(it.Key, last.ID)
		if len(workers) > 0 {
			recent = true
			attemptID = last.ID
		}
	}
	if !running && !recent {
		return prLiveKey{}
	}
	h := newFNV()
	h.writeBool(a.snap.Online)
	h.writeBool(a.snap.LiveLoaded)
	h.writeBool(a.snap.LiveErr != nil)
	h.writeBool(a.snap.accountPending)
	for _, group := range []string{"stream.queued-", "stream.finished-", "stream.earlier-"} {
		if open := d.opened[group+attemptID]; open != nil {
			h.writeBool(*open)
		} else {
			h.writeBool(false)
		}
	}
	if at != nil {
		h.writeString(at.Stage)
		h.writeString(at.Model)
		if !at.StartedAt.IsZero() && !at.StartedAt.After(now) {
			h.writeUint64(uint64(now.Sub(at.StartedAt) / time.Second))
			if at.StageAt.After(at.StartedAt) && !at.StageAt.After(now) {
				h.writeUint64(uint64(now.Sub(at.StageAt) / time.Second))
			}
		}
		if at.Usage != nil {
			h.writeUint64(uint64(at.Usage.Total()))
		}
	}
	h.writeUint64(uint64(len(plan)))
	for _, dir := range plan {
		h.writeString(dir.WorkerName)
		h.writeUint64(dir.PassID)
		h.writeString(dir.Label)
		h.writeString(dir.State)
		h.writeString(dir.Focus)
		h.writeUint64(uint64(len(dir.Questions)))
		for _, q := range dir.Questions {
			h.writeString(q)
		}
		h.writeUint64(uint64(len(dir.Files)))
		for _, f := range dir.Files {
			h.writeString(f)
		}
	}
	h.writeUint64(uint64(len(workers)))
	for _, w := range workers {
		h.writeString(w.ID)
		h.writeString(w.AttemptID)
		h.writeUint64(w.PassID)
		h.writeString(w.Kind)
		h.writeString(w.Name)
		h.writeString(w.Label)
		h.writeString(string(w.State))
		h.writeUint64(uint64(w.Turn))
		h.writeString(w.Model)
		h.writeString(w.HomeModel)
		h.writeString(w.Handoff)
		h.writeString(w.Error)
		h.writeString(w.LastActivity)
		h.writeUint64(uint64(len(w.ActiveTools)))
		for _, tool := range w.ActiveTools {
			h.writeString(tool)
		}
		if !w.StartedAt.IsZero() {
			h.writeUint64(uint64(w.StartedAt.UnixNano()))
		}
		if !w.UpdatedAt.IsZero() {
			h.writeUint64(uint64(w.UpdatedAt.UnixNano()))
			if d.liveRow != "" {
				h.writeString(a.relTime(w.UpdatedAt))
				h.writeString(a.fmtClock(w.UpdatedAt))
			}
		}
		if w.Usage != nil {
			h.writeUint64(uint64(w.Usage.UncachedInput))
			h.writeUint64(uint64(w.Usage.CacheRead))
			h.writeUint64(uint64(w.Usage.CacheWrite))
			h.writeUint64(uint64(w.Usage.Output))
			h.writeUint64(uint64(w.Usage.Reasoning))
		}
	}
	return prLiveKey{
		detail:    d,
		running:   running,
		recent:    recent,
		attemptID: attemptID,
		liveRow:   d.liveRow,
		digest:    uint64(h),
	}
}

func (a *App) conclusionKey(st prDetailState) prConclusionKey {
	if !st.ok || st.removed || st.detail == nil || st.detail.draftID == "" {
		return prConclusionKey{}
	}
	it, d := st.it, st.detail
	k := prConclusionKey{
		detail:     d,
		draftID:    d.draftID,
		fetching:   d.fetching,
		hasErr:     d.draftErr != nil,
		head:       it.View.Head,
		draftRev:   d.draftRev,
		publishing: it.View.Publishing,
		deferred:   draftPublication(it, d).Status == engine.PublicationDeferred,
	}
	if ds := it.Draft; ds != nil {
		k.hasSummary = true
		k.summaryID = ds.ID
		k.summaryStatus = ds.Status
		k.summaryPosting = ds.Posting
		k.summaryHasIntent = ds.HasPublishIntent
		k.summaryCanTake = ds.CanTakeOver
		k.summaryTakeSup = ds.TakeoverSupported
	}
	return k
}

func (a *App) timelineKey(st prDetailState) prTimelineKey {
	if !st.ok || st.removed || st.detail == nil {
		return prTimelineKey{}
	}
	it, d := st.it, st.detail
	var waitReason string
	for _, ev := range d.timeline.Events {
		if ev.Attempt == nil && ev.Publication == nil && ev.Kind == "wait" {
			waitReason = a.reason(it)
			break
		}
	}
	var localDay int
	if len(d.timeline.Events) > 0 || len(d.timeline.Dispatch) > 0 {
		localDay = localDayKey(a.nowTime())
	}
	return prTimelineKey{
		detail:          d,
		loading:         d.loading,
		hasErr:          d.timelineErr != nil,
		timelineRev:     d.timelineRev,
		dispatchCount:   len(d.timeline.Dispatch),
		attemptCacheRev: d.cache.attemptRev,
		draftID:         d.draftID,
		hasOpenPath:     a.OpenPath != nil,
		online:          a.snap.Online,
		waitReason:      waitReason,
		localDay:        localDay,
	}
}

func (a *App) prDetail(key string) {
	size := ui.Current().Size()
	ui.Effect(func() {
		a.watch()
		needLive := false
		if it, ok := a.selectedPR(); ok && it.Key == key && !a.snap.isRemoved(it) {
			if it.Kind == kindRunning && it.View.Running != nil && it.View.Running.ID != "" {
				needLive = true
			} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && a.nowTime().Sub(last.FinishedAt) <= 90*time.Second {
				needLive = true
			}
		}
		a.setHint(func(h *fetchHints) { h.live = needLive })
	})

	stateMemo := ui.NewMemoFunc(func() prDetailState {
		a.watch()
		it, ok := a.selectedPR()
		if !ok || it.Key != key {
			return prDetailState{}
		}
		if a.snap.isRemoved(it) {
			a.prs.detail = nil
			return prDetailState{ok: true, removed: true, it: it}
		}
		detail := a.details(it)
		if full := detail.fullDispatch; full != nil && full.Compact().Equal(it.View.Dispatch) {
			it.View.Dispatch = full
		}
		return prDetailState{ok: true, it: it, detail: detail}
	}, func(_, _ prDetailState) bool { return false })

	layout.ScrollArea(func() {
		ui.Column().Style(fillW, s.Gap(sp2), s.Dynamic(func() s.Attr {
			w := size.Get().Width
			pad := float32(sp5)
			if w-navWidth(w)-a.prs.split < 480 {
				pad = sp3
			}
			return s.Padding(sp5, pad)
		})).Children(func() {
			// Keep an open menu across asynchronous draft and history updates.
			menu := ui.NewSignal(false)
			ui.Watch(func() *prDetails { return stateMemo.Get().detail }, func(d, prev *prDetails) {
				if d != prev {
					menu.Set(false)
				}
			})
			header := ui.NewMemoFunc(func() prHeaderKey {
				return a.headerKey(stateMemo.Get())
			}, func(x, y prHeaderKey) bool { return x == y })
			ui.DynamicOn(header.Get, func(k prHeaderKey) {
				if !k.ok {
					return
				}
				st := stateMemo.Peek()
				if !st.ok {
					return
				}
				it, d := st.it, st.detail
				title := it.Title
				if title == "" {
					title = prID(it.View.Key)
				}
				ui.Text(title).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), fillW, s.TextColor(s.Palette.Text)).Selectable()
				ref := prID(it.View.Key)
				if it.Author != "" {
					ref += " · @" + it.Author
				}
				if it.View.Head != "" {
					ref += " · " + shortHead(it.View.Head)
				}
				if k.model != "" {
					ref += " · " + k.model
				}
				muted(ref).Style(fillW).Selectable()
				if st.removed {
					a.removedDetail(it)
					return
				}
				ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Margin(sp2, 0, sp1, 0)).Children(func() {
					label, statusTone := a.itemStatusChip(it)
					if it.Kind == kindDone && it.Draft != nil && it.Draft.Status == store.DraftPosted {
						label = a.postedLabel(it.Draft)
						if it.Draft.PostedPartial {
							statusTone = toneWarning
						}
					}
					chip(label, statusTone).Style(s.NoShrink(true))
					a.reviewStatusText(it, d, label)
				})
				if k.retryText != "" {
					muted(k.retryText).Style(fillW).Selectable()
				}
				a.publicationStatus(it, d)
				a.reviewGuidance(it, d)
				if dv := it.View.Dispatch; dv != nil && (dv.Error != "" || dv.WaitReason == engine.WaitReasonModelResolveError) && !strings.Contains(k.statusText, a.T("why.model_resolve_error")) {
					ui.Text(a.T("why.model_resolve_error")).Style(fillW, s.TextColor(colDangerInk))
				}
				a.prActions(it, d, menu)
				a.showReceipt(it)
			})

			ui.DynamicOn(func() prLiveKey {
				return a.liveKey(stateMemo.Get())
			}, func(k prLiveKey) {
				if !k.running && !k.recent {
					return
				}
				st := stateMemo.Peek()
				if !st.ok || st.removed || st.detail == nil {
					return
				}
				it, d := st.it, st.detail
				if it.Kind == kindRunning {
					a.liveReview(it, d)
				} else if last := it.View.Last; last != nil && last.ID != "" && !last.FinishedAt.IsZero() && a.nowTime().Sub(last.FinishedAt) <= 90*time.Second {
					if workers := a.attemptWorkers(it.Key, last.ID); len(workers) > 0 {
						a.collapsible("recent", a.T("stream.recent"), d.expanded("recent"), func() {
							a.directionRows(d, last.ID, nil, workers, false)
						})
					}
				}
			})

			ui.DynamicOn(func() prConclusionKey {
				return a.conclusionKey(stateMemo.Get())
			}, func(k prConclusionKey) {
				if k.draftID == "" {
					return
				}
				st := stateMemo.Peek()
				if !st.ok || st.removed || st.detail == nil || st.detail.draftID == "" {
					return
				}
				a.conclusion(st.detail, st.it)
			})

			ui.DynamicOn(header.Get, func(k prHeaderKey) {
				if !k.ok || k.removed || k.detail == nil {
					return
				}
				it, d := stateMemo.Peek().it, k.detail
				if it.View.Dispatch != nil {
					a.collapsible("dispatch", a.T("pr.dispatch"), d.expanded("dispatch"), func() {
						a.prDispatchSummary(it)
					})
				}
				a.prCacheSummary(it, d)
			})

			ui.DynamicOn(func() prTimelineKey {
				return a.timelineKey(stateMemo.Get())
			}, func(k prTimelineKey) {
				if k.detail == nil {
					return
				}
				st := stateMemo.Peek()
				if !st.ok || st.removed || st.detail == nil {
					return
				}
				d := st.detail
				if d.timelineErr != nil {
					ui.Text(firstLine(errText(d.timelineErr))).Style(fillW, s.TextColor(colDangerInk))
				}
				a.collapsible("timeline", a.T("pr.timeline"), d.expanded("timeline"), func() {
					a.timeline(d, st.it)
				})
			})
		})
	}).Key("detail-" + key).Style(fillStyle)
}

func (a *App) liveReview(it PRItem, d *prDetails) {
	at := it.View.Running
	if at == nil {
		return
	}
	workers := a.attemptWorkers(it.Key, at.ID)
	plan := a.attemptPlan(it.Key, at.ID)
	active, waiting := 0, 0
	for _, w := range workers {
		switch {
		case w.State == review.WorkerQueued || w.State == review.WorkerRetrying:
			waiting++
		case !w.State.Terminal():
			active++
		}
	}
	now := a.nowTime()
	ui.Row().Style(fillW, s.Wrap(true), s.Align(s.Center), s.Gap(sp3), s.Margin(sp3, 0, sp1, 0)).Children(func() {
		ui.Text(a.T("pr.live")).Style(s.FontSize(fsSection), s.FontWeight(s.Semibold))
		switch {
		case active > 0 && waiting > 0:
			muted(a.Tf("pr.progress", active, waiting))
		case active > 0:
			muted(a.Tf("pr.activeCount", active))
		case waiting > 0:
			muted(a.Tf("pr.waitingCount", waiting))
		}
		if !at.StartedAt.IsZero() && !at.StartedAt.After(now) {
			elapsed := muted(fmtDuration(now.Sub(at.StartedAt)))
			if at.StageAt.After(at.StartedAt) && !at.StageAt.After(now) {
				stage := a.Tf("pr.stageElapsed", fmtDuration(now.Sub(at.StageAt)))
				if a.snap.LiveErr != nil {
					muted(stage)
				} else {
					elapsed.Tooltip(stage)
				}
			}
		}
	})
	a.directionProgress(at.Stage)
	// A handoff belongs to a worker, not the whole review. Report each
	// observed outcome once, without treating a retry or model switch as proof.
	for _, outcome := range []string{"restarted", "compacted", "resumed"} {
		if slices.ContainsFunc(workers, func(w review.LiveWorker) bool { return w.Handoff == outcome }) {
			ui.Text(a.T("pr.handoff." + outcome)).Style(fillW)
		}
	}
	if a.snap.LiveErr != nil {
		muted(a.T("pr.liveUnavailable")).Style(fillW, s.TextColor(s.Palette.Warning))
		return
	}
	if len(plan)+len(workers) == 0 {
		if d.liveReplay != "" {
			if d.liveRow == d.liveReplay {
				d.liveRow = ""
			}
			d.liveReplay = ""
			d.liveReplayStarted = time.Time{}
		}
		muted(a.T("stream.planning")).Style(fillW)
		return
	}
	key := "directions-" + at.ID
	a.collapsible(key, a.T("pr.directionDetails"), d.expanded(key), func() {
		a.directionRows(d, at.ID, plan, workers, true)
	})
}

func (a *App) conclusion(d *prDetails, it PRItem) {
	sectionTitle(a.T("pr.conclusion"), nil)
	if d.fetching {
		muted(a.T("common.loading"))
		return
	}
	if d.draftErr != nil {
		banner(toneWarning, firstLine(errText(d.draftErr)), a.T("common.retry"), func() {
			a.loadDraft(d)
			a.bump()
		})
		return
	}
	draft := &d.draft
	a.coverageDetails(*draft)
	partial := draft.Posted != nil && draft.Posted.Partial
	if partial {
		a.partialPublication(draft.Posted.Verdict)
	} else if draft.Posted != nil && draft.Posted.Verdict != "" {
		ui.Text(a.Tf("delivery.publishedVerdict", a.stage(draft.Posted.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	} else if draft.PublishIntent != nil && draft.PublishIntent.Verdict != "" {
		ui.Text(a.Tf("delivery.plannedVerdict", a.stage(draft.PublishIntent.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	} else if draft.Assessment != nil && draft.Assessment.Verdict != "" {
		ui.Text(a.Tf("delivery.assessment", a.stage(draft.Assessment.Verdict))).Style(fillW, s.FontWeight(s.Semibold))
	}
	if draft.Assessment != nil && draft.Assessment.Summary != "" {
		a.renderDetailMD(draft.Assessment.Summary)
	}
	if len(draft.ReviewDirections) > 0 {
		dirs := slices.Clone(draft.ReviewDirections)
		a.collapsible("review-directions", a.Tf("stream.planned", len(dirs)), d.expanded("review-directions"), func() {
			for _, direction := range dirs {
				ui.Text(direction).Style(fillW).Selectable()
			}
		})
	}
	if draft.Assessment != nil {
		if direction := sink.SanitizeAssessmentDirectionText(draft.Assessment.Direction); direction != "" {
			dirText := direction
			a.collapsible("assessment", a.T("stream.assessment"), d.expanded("assessment"), func() {
				ui.Text(dirText).Style(fillW, s.LineHeight(1.45)).Selectable()
			})
		}
	}
	for _, warning := range draft.Warnings {
		ui.Text(warning).Style(fillW, s.TextColor(s.Palette.Warning)).Selectable()
	}
	if draft.HeadSHA != "" && it.View.Head != "" && !strings.EqualFold(draft.HeadSHA, it.View.Head) {
		chip(a.T("pr.older")+" "+shortHead(draft.HeadSHA), toneWarning)
	}
	rechecks := draft.ReviewRechecks()
	a.recheckDetails(rechecks, draft.PendingRechecks, partial)
	if len(draft.Findings) == 0 {
		if len(rechecks) == 0 && len(draft.PendingRechecks) == 0 && !coverageIncomplete(*draft) {
			muted(a.T("pr.clear"))
		}
		return
	}
	groups := map[string][]finding.Finding{}
	for _, f := range draft.Findings {
		k := string(f.Severity.Canonical())
		if _, ok := catalog["severity."+k]; !ok {
			k = "other"
		}
		groups[k] = append(groups[k], f)
	}
	for _, sev := range []string{"critical", "error", "warning", "info", "other"} {
		findings := groups[sev]
		if len(findings) == 0 {
			continue
		}
		k := sev
		group := findings
		// Findings are the reason to open a draft. Only the minor ones start folded.
		open := k != "info" && k != "other"
		a.collapsible(k, fmt.Sprintf("%s   %d", a.T("severity."+k), len(group)), d.disclosure("severity-"+k, open), func() {
			for _, item := range group {
				f := item
				ui.Column().Key(f.ID).Style(fillW, s.Padding(sp2, 0, sp3, 0), s.Gap(sp2)).Children(func() {
					ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
						dot(severityTone(k))
						ui.Text(f.Title).Style(grow1, s.FontWeight(s.Semibold)).Selectable()
					})
					muted(fmt.Sprintf("%s:%d", f.Path, f.StartLine)).Style(fillW).Selectable()
					for _, body := range []string{f.Scenario, f.Example, f.Fix} {
						if body != "" {
							a.renderDetailMD(body)
						}
					}
					ui.Row().Style(fillW, s.Align(s.Center), s.Wrap(true), s.Gap(sp2)).Children(func() {
						a.findingChoice(it, d, f)
					})
				})
			}
		})
	}
}

func severityTone(severity string) tone {
	switch severity {
	case "critical", "error":
		return toneDanger
	case "warning":
		return toneWarning
	case "info":
		return toneInfo
	}
	return toneNeutral
}

func (a *App) renderDetailMD(text string) {
	if a.prs.onRenderMD != nil {
		a.prs.onRenderMD(text)
	}
	renderMD(text)
}

func renderMD(text string) {
	// GitHub text remains inert; external navigation has its own explicit button.
	markdown.View(text, &markdown.Options{OnLink: func(string) bool { return true }}).Style(fillW)
}

func (a *App) timeline(d *prDetails, it PRItem) {
	ui.Row().Style(fillW).Children(func() {
		ui.Spacer()
		actionButton(a.T("common.refresh"), func() {
			// Re-probe the cache endpoint on explicit refresh in case a
			// transient identity-check 404 marked it unsupported.
			d.cache.unsupported = false
			d.cache.summaryRev++
			// Invalidate the compact read even if this callback captured an
			// enriched row. The next frame uses the current workbench row.
			d.dispatchInput = nil
			a.loadTimeline(d, it.View.Key, "")
			a.loadDraft(d)
			a.bump()
		}).Disabled(func() bool {
			a.watch()
			return d.loading || !a.snap.Online
		})
	})
	if len(d.timeline.Events) == 0 && len(d.timeline.Dispatch) == 0 && !d.loading && d.timelineErr == nil {
		muted(a.T("pr.noEvents"))
	}
	var previous string
	for i := len(d.timeline.Dispatch) - 1; i >= 0; i-- {
		dev := d.timeline.Dispatch[i]
		reasonText := dev.WaitReason
		if reasonText == "" {
			reasonText = dev.Reason
		}
		line := a.T("dispatch.event")
		for _, r := range append([]string{reasonText}, dev.ExtraReasons...) {
			if r != "" && !(r == engine.WaitReasonReady && dev.ActiveModel != "") {
				line += " · " + a.dispatchReason(r)
			}
		}
		if dev.Selection != "" && dev.Selection != fallback(dev.ActiveModel, dev.PreferredModel) {
			line += " · " + a.Tf("dispatch.target", dev.Selection)
		}
		if dev.ActiveModel != "" {
			line += " · " + a.Tf("dispatch.active", dev.ActiveModel)
		} else if dev.PreferredModel != "" {
			line += " · " + a.Tf("dispatch.preferred", dev.PreferredModel)
		}
		if !dev.RecheckAt.IsZero() {
			line += " · " + a.Tf("dispatch.recheck", breakerTime(dev.RecheckAt))
		}
		if line == previous {
			continue
		}
		previous = line
		muted(a.fmtClock(dev.At)+"  "+line).Style(fillW, s.Padding(sp1, 0)).Selectable()
	}
	for i, ev := range d.timeline.Events {
		e := ev
		ui.Column().Key(i).Style(fillW, s.Padding(sp2, 0), s.Gap(sp1),
			s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
			switch {
			case e.Attempt != nil:
				a.attemptRow(d, e.Attempt)
			case e.Publication != nil:
				pub := e.Publication
				ui.Text(a.fmtClock(e.At) + "    " + a.T("pr.publish") + " · " + a.stage(pub.Status)).Style(s.FontWeight(s.Semibold))
				if plan := a.publicationPlan(*pub); plan != "" {
					muted(plan).Style(fillW).Selectable()
				}
				if pub.Error != "" {
					ui.Text(pub.Error).Style(s.TextColor(colDangerInk)).Selectable()
				}
				for _, warning := range pub.Warnings {
					muted(warning)
				}
			case e.Kind == "wait":
				muted(a.fmtClock(e.At) + "  " + a.T("pr.next") + " · " + a.reason(it))
			case e.Kind == "request":
				muted(a.fmtClock(e.At) + "  " + a.T("pr.manual"))
			}
		})
	}
	if d.loading {
		muted(a.T("common.loading"))
	} else if d.timeline.Before != "" {
		before := d.timeline.Before
		actionButton(a.T("pr.history"), func() {
			a.loadTimeline(d, it.View.Key, before)
			a.bump()
		})
	}
}

func (a *App) attemptRow(d *prDetails, at *engine.AttemptView) {
	outcome := at.Outcome
	if at.Canceled() {
		outcome = "canceled"
	}
	if outcome == "" {
		outcome = "running"
	}
	t := toneNeutral
	switch outcome {
	case state.OutcomeSucceeded:
		t = toneSuccess
	case state.OutcomeFailed, state.OutcomeTimedOut:
		t = toneDanger
	case "running":
		t = toneInfo
	}
	usage := d.attemptCache(at)
	label := strings.Join([]string{a.fmtClock(at.StartedAt), a.stage(outcome), a.cacheHit(usage)}, " · ")
	var values []string
	if at.Model != "" {
		values = append(values, at.Model)
	}
	if !at.FinishedAt.IsZero() && !at.StartedAt.IsZero() {
		values = append(values, fmtDuration(at.FinishedAt.Sub(at.StartedAt)))
	}
	if at.Usage != nil {
		values = append(values, fmtTokens(at.Usage.Total())+" Token")
	}
	attempt := at
	ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Start)).Children(func() {
		dot(t).Style(s.Margin(sp2, 0, 0, 0))
		a.cacheDisclosure(attempt.ID, label, strings.Join(values, " · "), d.expanded("attempt-"+attempt.ID), func() {
			ui.Column().Style(s.Gap(sp2), fillW).Children(func() {
				// Keep async cache loading/stage changes inside a stable
				// container so sibling action buttons preserve focus paths.
				ui.Column().Style(s.Gap(sp2), fillW).Children(func() {
					a.attemptCacheDetails(d, attempt)
					if p := attempt.Perf; p != nil && p.FS != nil {
						f := p.FS
						label := a.fsBackendSummary(f.Effective)
						if f.Fallback != "" {
							reason := f.Fallback
							if _, ok := catalog["pr.fsFallback."+reason]; ok {
								reason = a.T("pr.fsFallback." + reason)
							}
							label = a.fsBackendSummary(f.Requested) + " → " + label + " (" + reason + ")"
						}
						if f.Reused {
							label += " · " + a.T("pr.fsReused")
						}
						muted(a.Tf("pr.fsSummary", label, f.PrepareMS, f.Reads, f.Searches, f.Hits, f.Hits+f.Misses)).Style(fillW).Selectable()
					}
				})
				muted(strings.Join([]string{a.stage(string(attempt.Trigger)), shortHead(attempt.Head), attempt.ID}, "  ")).Style(fillW).Selectable()
				if reason := a.failureText(attempt); reason != "" && reason != firstLine(attempt.Error) {
					muted(reason).Style(fillW)
				}
				if attempt.Error != "" {
					a.attemptDiagnostic(attempt)
				}
				if attempt.Stage != "" {
					muted(a.stage(attempt.Stage))
				}
				if attempt.LogDir != "" && a.OpenPath != nil && filepath.IsAbs(attempt.LogDir) {
					logDir := attempt.LogDir
					actionButton(a.T("pr.logs"), func() {
						a.toastErr(a.OpenPath(logDir))
					})
				}
				if attempt.DraftID != d.draftID && api.IsReviewDraft(attempt.DraftID, attempt.DraftKind) {
					draftID := attempt.DraftID
					prKey := d.key
					actionButton(a.T("pr.older"), func() {
						a.openHistorical(draftID, prKey)
					})
				}
			})
		}).Style(grow1)
	})
}

func (d *prDetails) drops() []string {
	ids := []string{}
	for id, off := range d.dropped {
		if off {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (a *App) dispatchHealthTone(health string) tone {
	switch health {
	case "healthy":
		return toneSuccess
	case "degraded", "half_open", "probing":
		return toneWarning
	case "open":
		return toneDanger
	default:
		return toneNeutral
	}
}

func (a *App) dispatchHealthLabel(health string) string {
	k := "dispatch.health." + health
	if catalog[k] != (msg{}) {
		return a.T(k)
	}
	return a.T("common.unknown")
}

func (a *App) detailModel(it PRItem) string {
	short := func(key, route string) string {
		return a.Tf(key, fallback(route[strings.LastIndexByte(route, '/')+1:], route))
	}
	dv := it.View.Dispatch
	if dv != nil && dv.ActiveModel != "" {
		return short("dispatch.active", dv.ActiveModel)
	}
	if at := it.View.Running; at != nil && at.Model != "" {
		if strings.HasPrefix(at.Model, "@") {
			return short("dispatch.target", at.Model)
		}
		return short("dispatch.active", at.Model)
	}
	if it.Kind == kindQueued && dv != nil && dv.PreferredModel != "" {
		return short("dispatch.preferred", dv.PreferredModel)
	}
	if last := it.View.Last; last != nil && last.Model != "" {
		return short("dispatch.historyModel", last.Model)
	}
	if dv != nil && dv.Selection != "" {
		return short("dispatch.target", dv.Selection)
	}
	return ""
}

func (a *App) dispatchSummaryText(it PRItem) string {
	dv := it.View.Dispatch
	var parts []string
	if dv == nil {
		parts = append(parts, a.Tf("dispatch.target", a.T("common.unknown")))
	} else {
		src := a.T("common.unknown")
		if key := "dispatch.source." + dv.Source; catalog[key] != (msg{}) {
			src = a.T(key)
		}
		if dv.RuleIndex != nil {
			src = a.Tf("dispatch.rule", *dv.RuleIndex+1)
		}
		if dv.RuleName != "" {
			src += " · " + dv.RuleName
		} else if label, ok := strings.CutPrefix(dv.SourceLabel, dv.Source+" "); ok && label != "" && dv.Source != "manual" {
			src += " · " + label
		}
		if key := "model." + dv.PoolStrategy; dv.PoolStrategy != "" && catalog[key] != (msg{}) {
			src += " · " + a.T(key)
		}
		parts = append(parts, a.Tf("dispatch.targetWithSource", fallback(dv.Selection, a.T("common.unknown")), src))
		if dv.PreferredModel != "" {
			parts = append(parts, a.Tf("dispatch.preferred", dv.PreferredModel))
		}
		if dv.ActiveModel != "" {
			parts = append(parts, a.Tf("dispatch.active", dv.ActiveModel))
		} else {
			parts = append(parts, a.T("dispatch.unbound"))
		}
	}
	if last := it.View.Last; last != nil && last.Model != "" {
		parts = append(parts, a.Tf("dispatch.historyModel", last.Model))
	}
	return strings.Join(parts, " · ")
}

func (a *App) prDispatchSummary(it PRItem) {
	dv := it.View.Dispatch
	if dv == nil {
		return
	}
	ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp2), s.Radius(radius),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider)).Children(func() {
		ui.Text(a.dispatchSummaryText(it)).Style(fillW).Selectable()
		var reasons []string
		for _, reason := range append([]string{dv.WaitReason}, dv.ExtraReasons...) {
			if reason != "" && reason != engine.WaitReasonReady {
				reasons = append(reasons, a.dispatchReason(reason))
			}
		}
		if !dv.RecheckAt.IsZero() {
			reasons = append(reasons, a.Tf("dispatch.recheck", breakerTime(dv.RecheckAt)))
		}
		if len(reasons) > 0 {
			ui.Text(strings.Join(reasons, " · ")).Style(fillW).Selectable()
		}
		if len(dv.Candidates) > 0 {
			muted(a.globalCapacityText()).Style(fillW).Selectable()
		} else if dv.Selection != "" && dv.Error == "" && a.prs.detail != nil && !a.prs.detail.dispatchLoading {
			muted(a.T("dispatch.candidatesUnknown")).Style(fillW)
		}
		for i, c := range dv.Candidates {
			ui.Column().Key("cand-"+strconv.Itoa(i)).Style(fillW, s.Gap(sp1)).Children(func() {
				a.modelHealthRow(c.Model, c.Health, c.Cause, c.Until)
				muted(a.capacityText(c.PRInUse, c.PRLimit, c.WorkerInUse, c.WorkerLimit, c.WorkerReserved)).Style(fillW).Selectable()
			})
		}
	})
}

func (a *App) dispatchReason(reason string) string {
	if key := "why." + reason; catalog[key] != (msg{}) {
		return a.T(key)
	}
	return a.T("common.unknown")
}

func init() {
	register(map[string]msg{
		"dispatch.target":           {"目标模型：%s", "Target: %s", "対象モデル: %s"},
		"dispatch.targetWithSource": {"目标模型：%s（%s）", "Target: %s (%s)", "対象モデル: %s（%s）"},
		"dispatch.active":           {"执行中：%s", "Active: %s", "実行中: %s"},
		"dispatch.unbound":          {"执行模型：未绑定", "Active: unbound", "実行モデル: 未確定"},
		"dispatch.preferred":        {"首选：%s", "Preferred: %s", "優先候補: %s"},
		"dispatch.historyModel":     {"上次历史：%s", "Last run: %s", "前回履歴: %s"},
		"dispatch.event":            {"调度", "Dispatch", "ディスパッチ"},
		"dispatch.health.healthy":   {"健康", "Healthy", "正常"},
		"dispatch.health.degraded":  {"降级", "Degraded", "縮退中"},
		"dispatch.health.open":      {"熔断", "Cooling down", "冷却中"},
		"dispatch.health.half_open": {"待探测", "Half-open", "プローブ待ち"},
		"dispatch.health.probing":   {"探测中", "Probing", "プローブ中"},
		"manual.followRules":        {"沿用规则（不覆盖）", "Follow rules (no override)", "ルールに従う（上書きなし）"},
		"manual.followRuleModel":    {"沿用规则（%s）", "Follow rules (%s)", "ルールに従う（%s）"},
	})
}

func init() {
	register(map[string]msg{
		"pr.dispatch":          {"模型调度与并发", "Model routing and capacity", "モデルの割り当てと同時実行数"},
		"pr.usage":             {"用量与缓存", "Usage and cache", "使用量とキャッシュ"},
		"pr.directionDetails":  {"审查方向详情", "Review direction details", "レビュー観点の詳細"},
		"pr.handoff.resumed":   {"换模型后，任务从断点继续。", "A task resumed from a checkpoint after switching models.", "モデル切り替え後、タスクを中断地点から再開しました。"},
		"pr.handoff.compacted": {"换模型后，任务仅恢复了部分上下文。", "A task restored only part of its context after switching models.", "モデル切り替え後、タスクのコンテキストを一部だけ復元しました。"},
		"pr.handoff.restarted": {"新模型不兼容，任务从当前步骤重新开始。", "The new model was incompatible. A task restarted its current step.", "新しいモデルに互換性がないため、タスクの現在のステップをやり直しています。"},
		"pr.timeline":          {"时间线", "Timeline", "タイムライン"},
		"pr.noEvents":          {"暂无审查记录", "No review history", "レビュー履歴なし"},
		"pr.next":              {"下次检查", "Next check", "次回確認"},
		"pr.conclusion":        {"审查结论", "Review", "レビュー結果"},
		"pr.older":             {"查看历史版本", "View previous revision", "過去の版を表示"},
		"pr.partial":           {"审查覆盖不完整", "Incomplete review coverage", "レビュー範囲が不完全です"},
		"pr.clear":             {"没有审查意见", "No findings", "指摘なし"},
		"pr.include":           {"发布这条意见", "Include in review", "この指摘を含める"},
		"pr.logs":              {"打开日志目录", "Open log folder", "ログフォルダーを開く"},
		"pr.live":              {"实时进度", "Live progress", "進捗"},
		"pr.progress":          {"执行中 %d，等待中 %d", "%d active, %d waiting", "実行中 %d、待機中 %d"},

		"pr.activeCount":     {"执行中 %d", "%d active", "実行中 %d"},
		"pr.waitingCount":    {"等待中 %d", "%d waiting", "待機中 %d"},
		"pr.liveTokens":      {"%s Token", "%s tokens", "%s トークン"},
		"pr.stageElapsed":    {"当前阶段已用 %s", "Time in current stage: %s", "現在の段階の経過時間 %s"},
		"pr.liveUnavailable": {"实时数据暂不可用，任务可能仍在运行。", "Live data unavailable. The review may still be running.", "進捗を取得できません。レビューが続いている可能性があります。"},
		"pr.liveUsage":       {"实时用量可能只包含当前和最近的任务。", "Live usage may only include active and recent tasks.", "使用量は実行中と最近のタスクに限られる場合があります。"},
		"pr.workerTurn":      {"第 %d 轮  %s", "Turn %d  %s", "%d ターン目  %s"},
		"pr.updated":         {"上次活动 %s", "Last activity %s", "最終動作 %s"},
		"pr.changed":         {"PR、草稿或账号已变化，请重新确认", "PR, draft or account changed. Check again.", "PR、下書きまたはアカウントが変更されました。再確認してください。"},
	})
}

func init() {
	register(map[string]msg{
		"severity.critical": {"严重", "Critical", "重大"},
		"severity.error":    {"错误", "Error", "エラー"},
		"severity.warning":  {"警告", "Warning", "警告"},
		"severity.info":     {"提示", "Info", "情報"},
		"severity.other":    {"其他", "Other", "その他"},
	})
}

func init() {
	register(map[string]msg{
		"stage.queued":            {"排队", "Queued", "待機中"},
		"stage.thinking":          {"思考中", "Thinking", "思考中"},
		"stage.streaming":         {"生成中", "Generating", "生成中"},
		"stage.tool":              {"调用工具", "Using tools", "ツール使用中"},
		"stage.done":              {"已完成", "Finished", "完了"},
		"stage.approved":          {"通过", "Approved", "承認"},
		"stage.changes_requested": {"需要修改", "Changes requested", "変更を要求"},
		"stage.needs_decision":    {"需要决策", "Decision needed", "判断が必要"},
	})
}
