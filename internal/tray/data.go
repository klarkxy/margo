package tray

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

const (
	refreshTimeout    = 15 * time.Second
	inventoryMaxAge   = 30 * time.Second
	authMaxAge        = 60 * time.Second
	providersMaxAge   = 30 * time.Second
	metricsMaxAge     = 15 * time.Second
	metricsIdleMaxAge = 2 * time.Minute
)

// Snapshot is one immutable read of the service. Views never mutate it.
type Snapshot struct {
	generation     uint64 // advances on reconnect, including between hidden frames
	accountEpoch   uint64 // invalidates overlapping reads and queued UI work
	authSequence   uint64 // explicit results supersede older reads even for the same login
	accountPending bool
	Online         bool
	Err            error // why the service is unreachable, when offline
	FetchedAt      time.Time
	lastStatusAt   time.Time // last successful status read, never advanced on timeout
	removalSeq     uint64

	Status api.Status

	PRs      []api.WorkbenchPull
	PRsErr   error
	PRsStale bool // the list belongs to an older discovery generation
	Drafts   []store.DraftSummary
	DraftErr error
	Items    []PRItem // classified pull requests, newest activity first
	removed  map[string]removedPR

	Config       api.ConfigSnapshot
	ConfigErr    error
	ConfigLoaded bool
	Effective    api.EffectiveConfig

	Inventory       api.WatchInventory
	InventoryErr    error
	InventoryLoaded bool
	inventoryAt     time.Time

	Auth       api.GitHubAuthStatus
	AuthErr    error
	AuthLoaded bool
	authAt     time.Time

	Providers       []api.ProviderStatus
	ProvidersErr    error
	ProvidersLoaded bool
	providersAt     time.Time

	Metrics            api.Metrics
	MetricsRange       string
	MetricsErr         error
	MetricsLoaded      bool
	metricsAt          time.Time
	metricsTried       time.Time
	metricsRequest     string
	metricsUnsupported bool

	Perf       perf.Snapshot
	PerfErr    error
	PerfLoaded bool

	Live       api.LiveSnapshot
	LiveLoaded bool
	LiveErr    error
}

// fetchHints tells the poller what the visible page needs.
type fetchHints struct {
	page         Page
	metricsRange string
	perf         bool
	live         bool
	githubGH     bool
}

// reloadFlags force a read on the next refresh, after an action changed it.
type reloadFlags struct {
	config, inventory, auth, providers, metrics bool
}

func statusTimeout(err error) bool {
	var transport net.Error
	var response *api.Error
	return errors.As(err, &transport) && transport.Timeout() ||
		errors.As(err, &response) && (response.Status == http.StatusRequestTimeout || response.Status == http.StatusGatewayTimeout)
}

func (s *Snapshot) reconnecting() bool {
	return !s.Online && statusTimeout(s.Err)
}

type traySummary struct {
	online        bool
	reconnecting  bool
	paused        bool
	state         State
	running       int
	waiting       int
	waitingCounts map[waitBucket]int
	attention     int
	queueUnknown  bool
	degraded      bool
	readiness     string
}

// requestReload marks data to read again and wakes the poller.
func (a *App) requestReload(apply func(*reloadFlags)) {
	a.mu.Lock()
	apply(&a.reload)
	a.mu.Unlock()
	a.wake()
}

// publishHints runs once at the end of a frame. A concurrent poll sees
// either complete frame, never a reset followed by individual widgets.
func (a *App) publishHints() {
	h := a.frameHints
	h.page = Page(a.page)
	h.metricsRange = metricWindows[a.usage.rangeIdx]
	a.mu.Lock()
	prev := a.hints
	a.hints = h
	a.mu.Unlock()
	if h.live && !prev.live || h.metricsRange != prev.metricsRange || h.perf != prev.perf ||
		h.page == PageUsage && prev.page != PageUsage {
		a.wake()
	}
}

// Refresh reads the service once and publishes a new snapshot. It returns
// the notification events found since the previous refresh.
func (a *App) Refresh(ctx context.Context) ([]Event, error) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()

	a.mu.Lock()
	visible := a.visible
	hints := a.hints
	reload := a.reload
	a.reload = reloadFlags{}
	removalSeq := a.removalSeq
	prev := a.last
	a.mu.Unlock()

	if prev == nil {
		prev = &Snapshot{}
	}
	next := *prev
	now := time.Now()
	next.FetchedAt = now
	next.removalSeq = removalSeq

	statusCtx, cancelStatus := context.WithTimeout(ctx, refreshTimeout)
	status, err := a.client.Status(statusCtx)
	// Retry a transient transport timeout once inside the original refresh budget.
	if prev.Online && statusTimeout(err) && statusCtx.Err() == nil {
		status, err = a.client.Status(statusCtx)
	}
	cancelStatus()
	if err != nil || status.Draining() {
		if statusTimeout(err) {
			// The daemon's identity is unknown. Keep only the reconciliation
			// counters and last contact time, never account or repository data.
			next = Snapshot{generation: prev.generation, accountEpoch: prev.accountEpoch, authSequence: prev.authSequence,
				FetchedAt: now, removalSeq: removalSeq, lastStatusAt: prev.lastStatusAt}
		} else {
			next.lastStatusAt = time.Time{}
		}
		next.Online, next.Err = err == nil, err
		if err == nil {
			next.Status = status
		}
		next.forgetAuth()
		next.Config, next.ConfigLoaded = api.ConfigSnapshot{}, false
		next.forgetInventory()
		next.forgetPulls()
		next.accountPending = true
		next.LiveErr = err
		return a.publish(&next), err
	}
	// A fast handoff can replace the daemon between two successful polls.
	replaced := status.HandoffID != prev.Status.HandoffID
	if prev.Online && (replaced || prev.Status.Draining()) {
		prev = &Snapshot{generation: prev.generation, accountEpoch: prev.accountEpoch, authSequence: prev.authSequence, accountPending: true}
		next = *prev
		next.FetchedAt = now
		next.removalSeq = removalSeq
	}
	next.Online, next.Err = true, nil
	next.lastStatusAt = time.Now()
	if !prev.Online {
		next.generation++
		reload = reloadFlags{config: true, inventory: true, auth: true, providers: true, metrics: true}
	}
	next.Status = status

	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()

	var (
		wg           sync.WaitGroup
		prs          []api.WorkbenchPull
		pullsVersion string
		prsErr       error
		drafts       []store.DraftSummary
		draftsErr    error
	)
	wg.Go(func() { prs, pullsVersion, prsErr = a.client.Workbench(ctx) })
	wg.Go(func() { drafts, draftsErr = a.client.Drafts(ctx) })

	// Refresh account evidence across reconnects and discovery changes,
	// even if a hidden window will coalesce several polls into one frame.
	newInventory := status.InventoryVersion != "" && status.InventoryVersion != prev.Status.InventoryVersion
	readAccount := visible || !prev.Online || prev.accountPending || newInventory || reload.auth || reload.inventory
	if readAccount || !prev.ConfigLoaded || reload.config {
		wg.Go(func() {
			cfg, err := a.client.Config(ctx)
			next.ConfigErr = err
			if err == nil {
				changed := !prev.ConfigLoaded || cfg.Revision != prev.Config.Revision || cfg.ActiveRevision != prev.Config.ActiveRevision
				next.Config, next.ConfigLoaded = cfg, true
				if changed || reload.config {
					if eff, err := a.client.ConfigEffective(ctx); err == nil {
						next.Effective = eff
					}
				}
			}
		})
	}
	readInventory := readAccount && (reload.inventory || prev.accountPending || !prev.InventoryLoaded || now.Sub(prev.inventoryAt) > inventoryMaxAge ||
		status.InventoryVersion != "" && status.InventoryVersion != prev.Inventory.InventoryVersion)
	if readInventory {
		wg.Go(func() {
			inv, err := a.client.WatchRepos(ctx)
			next.InventoryErr = err
			next.inventoryAt = now
			if err == nil {
				next.Inventory, next.InventoryLoaded = inv, true
			}
		})
	}
	readAuth := readAccount && (reload.auth || !prev.AuthLoaded || prev.Auth.WebLogin.InProgress() ||
		now.Sub(prev.authAt) > authMaxAge || prev.accountPending || newInventory)
	if readAuth {
		wg.Go(func() {
			auth, err := a.client.GitHubAuth(ctx, false, hints.githubGH)
			next.AuthErr = err
			next.authAt = now
			if err == nil {
				next.Auth, next.AuthLoaded = auth, true
			}
		})
	}
	if visible && (reload.providers || !prev.ProvidersLoaded || now.Sub(prev.providersAt) > providersMaxAge) {
		wg.Go(func() {
			providers, err := a.client.Providers(ctx)
			next.ProvidersErr = err
			next.providersAt = now
			if err == nil {
				next.Providers, next.ProvidersLoaded = providers, true
			}
		})
	}
	metricsAge := metricsIdleMaxAge
	if hints.page == PageUsage {
		metricsAge = metricsMaxAge
	}
	if visible && (reload.metrics || prev.metricsRequest != hints.metricsRange || prev.metricsTried.IsZero() ||
		now.Sub(prev.metricsTried) > metricsAge || hints.metricsRange == api.MetricsRangeToday && !sameMetricsDay(prev.metricsTried, now)) {
		wg.Go(func() { next.readMetrics(ctx, a.client, hints.metricsRange) })
	}
	if visible && hints.perf {
		wg.Go(func() {
			p, err := a.client.Perf(ctx)
			next.PerfErr = err
			if err == nil {
				next.Perf, next.PerfLoaded = p, true
			}
		})
	}
	if visible && hints.live {
		wg.Go(func() {
			live, err := a.client.Live(ctx)
			next.LiveErr = err
			if err != nil {
				next.Live, next.LiveLoaded = api.LiveSnapshot{}, false
				return
			}
			next.Live, next.LiveLoaded = live, true
		})
	} else {
		next.Live, next.LiveLoaded, next.LiveErr = api.LiveSnapshot{}, false, nil
	}
	wg.Wait()

	next.PRsErr, next.DraftErr = prsErr, draftsErr
	if prsErr == nil {
		next.PRs = prs
		next.PRsStale = pullsVersion != "" && status.InventoryVersion != "" && pullsVersion != status.InventoryVersion
	}
	if draftsErr == nil {
		next.Drafts = drafts
	}
	next.reconcileAccount(prev, readAuth && next.AuthErr == nil, readInventory, pullsVersion)
	next.scopeReviews()
	next.Items = inbox(next.PRs, next.Drafts)
	return a.publish(&next), nil
}

func sameMetricsDay(t, now time.Time) bool {
	t = t.In(now.Location())
	return t.Year() == now.Year() && t.YearDay() == now.YearDay()
}

func (s *Snapshot) unsupportedMetrics(window string) bool {
	return s.metricsRequest == window && s.metricsUnsupported
}

func (s *Snapshot) showMetrics(window string, now time.Time) bool {
	return s.MetricsLoaded && s.MetricsRange == window && !s.unsupportedMetrics(window) &&
		(window != api.MetricsRangeToday || sameMetricsDay(s.metricsAt, now))
}

// The server fixes the range before it reads the data. Retry a previous
// day's reply once within the same deadline, without re-dating the cache
// or bypassing normal failure throttling on the following poll.
func (s *Snapshot) readMetrics(ctx context.Context, client Client, window string) {
	for range 2 {
		started := time.Now()
		var m api.Metrics
		var err error
		if window == "" {
			m, err = client.Metrics(ctx)
		} else {
			m, err = client.MetricsRange(ctx, window)
		}
		s.metricsTried, s.metricsRequest, s.MetricsErr = time.Now(), window, err
		s.metricsUnsupported = false
		if err != nil {
			return
		}
		// Services predating range support return an unlabelled all-time set.
		got := m.Range
		if got == "" {
			got = api.MetricsRangeAll
		}
		if window != "" && window != got {
			s.metricsUnsupported = true
			return
		}
		at := started
		if m.RangeUntil != nil {
			at = *m.RangeUntil
		}
		if got == api.MetricsRangeToday && (!sameMetricsDay(at, s.metricsTried) ||
			m.RangeSince != nil && !sameMetricsDay(*m.RangeSince, s.metricsTried)) {
			continue
		}
		s.Metrics, s.MetricsRange, s.MetricsLoaded, s.metricsAt = m, got, true, at
		return
	}
	s.metricsUnsupported = true
}

// publish stores the snapshot for the next refresh and hands it to the UI.
func (a *App) publish(s *Snapshot) []Event {
	a.mu.Lock()
	if prev := a.last; prev != nil {
		if prev.accountEpoch != s.accountEpoch {
			a.mu.Unlock()
			return nil
		}
		if s.Online && s.authSequence < prev.authSequence {
			// Reconciliation ran against an obsolete login response. An
			// explicit action also requests a fresh poll. Never publish a
			// contradictory transition or roll back a device code.
			if accountChanged(prev, s) || s.accountPending != prev.accountPending {
				a.mu.Unlock()
				return nil
			}
			s = s.withAuth(prev)
		}
		changed := accountChanged(prev, s)
		if changed || s.accountPending && !prev.accountPending {
			copy := *s
			copy.accountEpoch++
			s = &copy
			if changed {
				a.notify = notifyTracker{}
			}
		}
	}
	s = s.withRemoved(a.removed)
	a.last = s
	var events []Event
	if s.workbenchCurrent() {
		events = a.notify.observe(s.activeItems(), s.activeDrafts())
	}
	a.summary = summarize(s)
	if s.Online {
		a.lang = normalizeLanguage(fallback(a.uiLang, s.Status.Language))
	}
	apply := func() {
		if s.accountEpoch < a.snap.accountEpoch {
			return
		}
		// A GET started before a completed save must not roll it back.
		next := s
		if s.accountEpoch == a.snap.accountEpoch && s.authSequence < a.snap.authSequence {
			next = s.withAuth(a.snap)
		}
		if s.accountEpoch == a.snap.accountEpoch && a.cfg.staleRead(s.FetchedAt) {
			copy := *next
			copy.Config = a.snap.Config
			copy.ConfigLoaded = a.snap.ConfigLoaded
			next = &copy
		}
		previous := a.snap
		if previous.generation != next.generation && previous.accountEpoch == next.accountEpoch {
			a.invalidateTargets()
		}
		if next.generation != a.snap.generation || next.Config.Revision != a.snap.Config.Revision {
			a.models.catalog = nil
			a.models.provider.results = nil
			a.models.provider.selected = ""
			a.models.provider.testedModel = ""
		}
		a.mu.Lock()
		next = next.withRemoved(a.removed)
		a.mu.Unlock()
		a.snap = next
		a.clearReplacedRemovals()
		hadPendingSave := a.cfg.pendingSave != nil
		if a.cfg.pendingSave == nil || a.currentAccount(next.accountEpoch) {
			a.cfg.sync(next)
		}
		a.recoverModelList()
		if previous.accountEpoch != next.accountEpoch {
			if !next.Online || next.Status.Draining() || previous.generation != next.generation {
				a.rememberBatchIDs()
			}
			a.resetAccountUI(next.login())
		} else {
			if previous.generation == 0 {
				a.prs.history.account = next.login()
			}
			if hadPendingSave && a.cfg.pendingSave == nil && a.cfg.queued != nil && a.cfg.queued.epoch == next.accountEpoch {
				a.flushConfigEdits()
			}
		}
		if a.cfg.queued != nil && !a.isBusy("config.save") && !a.isBusy("config.preview") && a.cfg.pendingSave == nil {
			a.flushConfigEdits()
		}
		a.syncBatch()
	}
	// A hidden window may not draw a frame for days. Keep the most recent
	// snapshot, preserving the order of any queued actions and navigation.
	if a.lastWasSnapshot {
		a.pending[len(a.pending)-1] = apply
	} else {
		a.pending = append(a.pending, apply)
	}
	a.lastWasSnapshot = true
	a.mu.Unlock()
	a.requestRedraw()
	return events
}

func pollFailed(st api.Status) bool {
	if st.Health == nil || st.Health.PollSummary == nil {
		return false
	}
	ps := st.Health.PollSummary
	return ps.RateLimited || ps.FailureKind != "" || ps.FailedOwners+ps.FailedRepos > 0
}

func summarize(s *Snapshot) traySummary {
	sum := traySummary{online: s.Online, paused: s.Status.Paused, running: s.Status.Running}
	if !s.Online {
		sum.state = StateOffline
		sum.reconnecting = s.reconnecting()
		return sum
	}
	sum.readiness = s.Status.Readiness
	if h := s.Status.Health; h != nil && h.Readiness != "" {
		sum.readiness = h.Readiness
	}
	queue := s.queueStats()
	sum.waiting, sum.waitingCounts, sum.attention = queue.counts[queueWaiting], queue.waitingCounts, queue.attention
	sum.queueUnknown = queue.counts == nil
	sum.degraded = sum.queueUnknown || s.ConfigErr != nil || pollFailed(s.Status)
	switch {
	case sum.readiness == api.DaemonRecoveryFailed:
		sum.state = StateError
	case sum.readiness != "" && sum.readiness != api.DaemonReady:
		sum.state = StateOffline
	case sum.attention > 0:
		sum.state = StatePending
	case sum.running > 0 || s.Status.Ready > 0 || queue.activeWait:
		sum.state = StateBusy
	default:
		sum.state = StateIdle
	}
	return sum
}

func normalizeLanguage(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	switch {
	case strings.HasPrefix(lang, "en"):
		return "en"
	case strings.HasPrefix(lang, "ja"):
		return "ja"
	default:
		return "zh"
	}
}

// TrayState is the state the tray icon shows. Safe from any goroutine.
func (a *App) TrayState() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.summary.state
}

const maxTrayTooltipUTF16 = 127

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func trimUTF16(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		w := utf16.RuneLen(r)
		if w < 0 {
			w = 1
		}
		if n+w > max {
			break
		}
		b.WriteRune(r)
		n += w
	}
	return b.String()
}

// Tooltip is the tray icon's tooltip. Safe from any goroutine.
func (a *App) Tooltip() string {
	a.mu.Lock()
	sum, lang := a.summary, a.lang
	starting, failed := a.starting, a.startErr
	a.mu.Unlock()
	if !sum.online {
		switch {
		case starting:
			return "Margo: " + tr(lang, "service.starting")
		case sum.reconnecting:
			return "Margo: " + tr(lang, "service.reconnecting")
		case failed:
			return "Margo: " + tr(lang, "service.startFailed")
		}
		return "Margo: " + tr(lang, "service.offline")
	}
	title := "Margo"
	header := title
	if sum.paused {
		header += " · " + tr(lang, "service.paused")
	}
	var counts string
	if sum.queueUnknown {
		counts = trf(lang, "tray.unknownCounts", sum.running)
	} else {
		counts = trf(lang, "tray.counts", sum.running, sum.waiting, sum.attention)
	}
	var alerts []string
	if sum.readiness == api.DaemonRecoveryFailed {
		alerts = append(alerts, tr(lang, "service.recoveryFailed"))
	}
	if sum.degraded {
		alerts = append(alerts, tr(lang, "service.degraded"))
	}

	// Windows truncates NOTIFYICONDATAW.szTip at 127 UTF-16 code units.
	// Reserve room for title, primary counts, and alerts ahead of the waiting
	// breakdown so alerts are never clipped at the end.
	assemble := func(hdr, cnt, detail string) string {
		lines := []string{hdr}
		if cnt != "" {
			lines = append(lines, cnt)
		}
		if detail != "" {
			lines = append(lines, detail)
		}
		lines = append(lines, alerts...)
		return strings.Join(lines, "\n")
	}

	if !sum.queueUnknown {
		if full := formatWaitingBreakdown(lang, sum.waitingCounts); full != "" {
			details := []string{full}
			compact := trf(lang, "queue.wait.sidebar", sum.waiting, sum.waitingCounts[waitReady])
			if compact != full {
				details = append(details, compact)
			}
			if ready := sum.waitingCounts[waitReady]; ready > 0 {
				readyOnly := fmt.Sprintf("%s %d", tr(lang, string(waitReady)), ready)
				if readyOnly != full && readyOnly != compact {
					details = append(details, readyOnly)
				}
			}
			for _, detail := range details {
				if tip := assemble(header, counts, detail); utf16Len(tip) <= maxTrayTooltipUTF16 {
					return tip
				}
			}
		}
	}
	if tip := assemble(header, counts, ""); utf16Len(tip) <= maxTrayTooltipUTF16 {
		return tip
	}
	// If paused + counts + both alerts still exceed 127 UTF-16 code units
	// (e.g. English), drop paused from the header before dropping counts or alerts.
	if tip := assemble(title, counts, ""); utf16Len(tip) <= maxTrayTooltipUTF16 {
		return tip
	}
	if tip := assemble(header, "", ""); utf16Len(tip) <= maxTrayTooltipUTF16 {
		return tip
	}
	if tip := assemble(title, "", ""); utf16Len(tip) <= maxTrayTooltipUTF16 {
		return tip
	}
	return trimUTF16(assemble(title, "", ""), maxTrayTooltipUTF16)
}
