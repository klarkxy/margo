package tray

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/providerurl"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

type configForm struct {
	// Deleting text is an unfinished edit, not a request to restore defaults.
	emptyLimits map[string]bool

	Model                  string
	EffortIdx              int
	LangIdx                int
	PlanIdx                int
	IntensityIdx           int
	InlineMinSeverityIdx   int
	Concurrency            string
	WorkerConcurrency      string
	IdleTimeout            string
	Timeout                string
	MaxLines               string
	WatchInterval          string
	WatchWhoIdx            int
	WatchAuthors           string
	UseDefaultAuthors      bool // explicit mode choice, independent of reversible chip edits
	ConfirmRoleRepair      bool
	ConfirmOwnerRepair     bool
	WatchOwners            string
	WatchDebounce          string
	WatchTimeout           string
	WatchMaxRetries        string
	WatchAutoPost          bool
	WatchWaitForChecks     bool
	LimitPerHour           string
	LimitPerDay            string
	LimitTokensPerDay      string
	LogsKeepDays           string
	LabelApproved          string
	LabelChanges           string
	LabelDecision          string
	LabelReReview          string
	LabelReviewer          string
	Repos                  []store.RepoConfig
	RepoTokenInputs        map[string]string
	RepoMaxLinesInputs     map[string]string
	Providers              []store.ProviderConfig
	People                 []store.PersonConfig
	Models                 map[string]store.ModelSettings
	ModelConcurrencyInputs map[string]string
	Pools                  map[string]store.PoolConfig
	Routes                 []store.RouteConfig
	routeOriginalNames     []string // follows each row through moves and deletions
	NewRepoName            string
	NewRepoMode            int
	NewProvName            string
	NewProvProto           string
	NewProvURL             string
	NewProvKeyEnv          string
	NewPersonLogin         string
	NewPersonModel         string
	NewPoolName            string
	NewPoolStrategy        string
	NewPoolOverflow        bool
	NewPoolMember          string
	NewPoolMembers         []string
	NewRouteName           string
	NewRouteRepos          string
	NewRouteAuthors        string
	NewRouteWho            []string
	NewRouteAction         string
	NewRouteAutoPost       *bool
	NewRouteModel          string
	NewRouteIntensity      string
	NewRouteEffort         string
}

var (
	effortValues         = []string{"", "low", "medium", "high"}
	langValues           = []string{"zh", "ja", "en"}
	planValues           = []string{"survey", "groups"}
	intensityValues      = []string{store.IntensityLight, store.IntensityMedium, store.IntensityHeavy}
	intensityChoices     = []string{"", store.IntensityLight, store.IntensityMedium, store.IntensityHeavy}
	inlineSeverityValues = []string{"", store.InlineMinSeverityCritical, store.InlineMinSeverityError, store.InlineMinSeverityWarning, store.InlineMinSeverityInfo}
	whoValues            = []string{"mine", "requested", "all"}
	knownRoles           = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "NONE"}
)

func intensityChoice(idx int) string {
	return intensityChoices[max(0, min(idx, len(intensityChoices)-1))]
}

func (m *Model) intensityChoiceLabels() []string {
	return []string{m.Text("intensityDefault"), m.Text("intensityLight"), m.Text("intensityMedium"), m.Text("intensityHeavy")}
}

func (m *Model) inlineMinSeverityChoiceLabels() []string {
	return []string{m.Text("inlineMinSeverityDefault"), m.Text("severityCritical"), m.Text("severityError"), m.Text("severityWarning"), m.Text("severityInfo")}
}

func (m *Model) inlineMinSeverityLabel(value string) string {
	if value == "" {
		return m.Text("followDefault")
	}
	return m.severityText(finding.Severity(value))
}

func indexOfStr(list []string, val string) int {
	for i, s := range list {
		if s == val {
			return i
		}
	}
	return 0
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func toggleCSVRole(raw, role string) string {
	list := splitCSV(raw)
	target := strings.ToUpper(strings.TrimSpace(role))
	var next []string
	found := false
	for _, item := range list {
		if strings.EqualFold(item, target) {
			found = true
			continue
		}
		next = append(next, strings.ToUpper(item))
	}
	if !found {
		next = append(next, target)
	}
	return strings.Join(next, ", ")
}

func hasCSVRole(raw, role string) bool {
	for _, item := range splitCSV(raw) {
		if strings.EqualFold(item, role) {
			return true
		}
	}
	return false
}

// Add-item editors are not part of Apply until the user stages an item.
func (f *configForm) keepPendingAdditions(prev configForm) {
	f.NewRepoName = prev.NewRepoName
	f.NewRepoMode = prev.NewRepoMode
	f.NewProvName = prev.NewProvName
	f.NewProvProto = prev.NewProvProto
	f.NewProvURL = prev.NewProvURL
	f.NewProvKeyEnv = prev.NewProvKeyEnv
	f.NewPersonLogin = prev.NewPersonLogin
	f.NewPersonModel = prev.NewPersonModel
	f.NewPoolName = prev.NewPoolName
	f.NewPoolStrategy = prev.NewPoolStrategy
	f.NewPoolOverflow = prev.NewPoolOverflow
	f.NewPoolMember = prev.NewPoolMember
	f.NewPoolMembers = append([]string(nil), prev.NewPoolMembers...)
	f.NewRouteName = prev.NewRouteName
	f.NewRouteRepos = prev.NewRouteRepos
	f.NewRouteAuthors = prev.NewRouteAuthors
	f.NewRouteWho = slices.Clone(prev.NewRouteWho)
	f.NewRouteAction = prev.NewRouteAction
	f.NewRouteAutoPost = cloneBoolPtr(prev.NewRouteAutoPost)
	f.NewRouteModel = prev.NewRouteModel
	f.NewRouteIntensity = prev.NewRouteIntensity
	f.NewRouteEffort = prev.NewRouteEffort
}

func newConfigForm(cfg store.Config) configForm {
	authors := cfg.Watch.Authors
	if authors == nil {
		authors = store.DefaultWatchAuthors()
	}
	f := configForm{
		Model:                cfg.Model,
		EffortIdx:            indexOfStr(effortValues, cfg.Effort),
		LangIdx:              indexOfStr(langValues, cfg.Language),
		PlanIdx:              indexOfStr(planValues, cfg.Plan),
		IntensityIdx:         indexOfStr(intensityValues, cfg.Intensity),
		InlineMinSeverityIdx: indexOfStr(inlineSeverityValues, cfg.InlineMinSeverity),
		Concurrency:          intToStr(cfg.Concurrency),
		WorkerConcurrency:    intToStr(cfg.WorkerConcurrency),
		IdleTimeout:          cfg.IdleTimeout,
		Timeout:              cfg.Timeout,
		MaxLines:             intToStr(cfg.MaxLines),
		WatchInterval:        cfg.Watch.Interval,
		WatchWhoIdx:          indexOfStr(whoValues, cfg.Watch.Who),
		WatchAuthors:         strings.Join(authors, ", "),
		UseDefaultAuthors:    cfg.Watch.Authors == nil,
		WatchOwners:          strings.Join(cfg.Watch.Owners, ", "),
		WatchDebounce:        cfg.Watch.Debounce,
		WatchTimeout:         cfg.Watch.JobTimeout,
		WatchMaxRetries:      optIntPtrToStr(cfg.Watch.MaxRetries),
		WatchAutoPost:        cfg.Watch.AutoPost,
		WatchWaitForChecks:   cfg.Watch.WaitForChecks == nil || *cfg.Watch.WaitForChecks,
		LimitPerHour:         intToStr(cfg.Watch.Limits.PerHour),
		LimitPerDay:          intToStr(cfg.Watch.Limits.PerDay),
		LimitTokensPerDay:    formatEditableTokenBudget(cfg.Watch.Limits.TokensPerDay),
		LogsKeepDays:         intToStr(cfg.Logs.KeepDays),
		LabelApproved:        cfg.Labels.Approved,
		LabelChanges:         cfg.Labels.ChangesRequested,
		LabelDecision:        cfg.Labels.NeedsDecision,
		LabelReReview:        cfg.Labels.ReReview,
		LabelReviewer:        cfg.Labels.Reviewer,
		Repos:                store.CloneRepos(cfg.Repos),
		Providers:            slices.Clone(cfg.Providers),
		People:               slices.Clone(cfg.People),
		Models:               maps.Clone(cfg.Models),
		Pools:                clonePoolsMap(cfg.Pools),
		Routes:               cloneRoutesSlice(cfg.Routes),

		NewProvProto:    "openai-responses",
		NewPoolStrategy: store.PoolStrategyFailover,
		NewRouteAction:  store.RouteActionReview,
	}
	for _, route := range cfg.Routes {
		f.routeOriginalNames = append(f.routeOriginalNames, route.Name)
	}
	return f
}

func intToStr(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func optIntPtrToStr(p *int) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(*p)
}

func formatEditableTokenBudget(n int64) string {
	if n <= 0 {
		return ""
	}
	formatted := store.FormatTokenCount(n)
	if parsed, err := store.ParseTokenCount(formatted); err == nil && parsed == n {
		return formatted
	}
	return strconv.FormatInt(n, 10)
}

func parseOptTokenBudget(s, field string) (int64, error) {
	n, err := store.ParseTokenCount(s)
	if err != nil {
		return 0, fieldConfigError(field, fmt.Errorf("invalid %s %q: %w", field, strings.TrimSpace(s), err))
	}
	return n, nil
}

type configFieldError struct {
	field string
	err   error
}

func (e *configFieldError) Error() string { return e.err.Error() }
func (e *configFieldError) Unwrap() error { return e.err }

func fieldConfigError(field string, err error) error {
	return &configFieldError{field: field, err: err}
}

func parseOptInt(s, field string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fieldConfigError(field, fmt.Errorf("invalid %s %q: expected a non-negative integer", field, s))
	}
	return n, nil
}

func (f configForm) reviewDraft(base store.Config) store.Config {
	// Start from the confirmed snapshot, not the display defaults. Keep this
	// projection shared by preview, staged changes and the full Apply request.
	cfg := base
	cfg.Model = draftText(base.Model, f.Model)
	cfg.Effort = draftChoice(base.Effort, effortValues, f.EffortIdx)
	cfg.Language = draftChoice(base.Language, langValues, f.LangIdx)
	cfg.Plan = draftChoice(base.Plan, planValues, f.PlanIdx)
	cfg.Intensity = draftChoice(base.Intensity, intensityValues, f.IntensityIdx)
	cfg.InlineMinSeverity = draftChoice(base.InlineMinSeverity, inlineSeverityValues, f.InlineMinSeverityIdx)
	cfg.IdleTimeout = draftText(base.IdleTimeout, f.IdleTimeout)
	cfg.Timeout = draftText(base.Timeout, f.Timeout)
	cfg.Models = maps.Clone(f.Models)
	cfg.Pools = clonePoolsMap(f.Pools)
	cfg.Routes = cloneRoutesSlice(f.Routes)
	for i := range cfg.Routes {
		original := ""
		if i < len(f.routeOriginalNames) {
			original = f.routeOriginalNames[i]
		}
		cfg.Routes[i].Name = draftText(original, cfg.Routes[i].Name)
	}
	cfg.Providers = slices.Clone(f.Providers)
	cfg.Repos = draftRepos(base.Repos, f.Repos)
	cfg.People = slices.Clone(f.People)
	return cfg
}

func (f configForm) toConfig(base store.Config) (store.Config, error) {
	if len(f.emptyLimits) > 0 {
		key := slices.Min(slices.Collect(maps.Keys(f.emptyLimits)))
		return store.Config{}, fieldConfigError(key, fmt.Errorf("invalid %s: enter a value or restore the default", key))
	}
	concurrency, err := parseOptInt(f.Concurrency, "concurrency")
	if err != nil {
		return store.Config{}, err
	}
	workerConcurrency, err := parseOptInt(f.WorkerConcurrency, "worker_concurrency")
	if err != nil {
		return store.Config{}, err
	}
	perHour, err := parseOptInt(f.LimitPerHour, "watch.limits.per_hour")
	if err != nil {
		return store.Config{}, err
	}
	perDay, err := parseOptInt(f.LimitPerDay, "watch.limits.per_day")
	if err != nil {
		return store.Config{}, err
	}
	tokensPerDay, err := parseOptTokenBudget(f.LimitTokensPerDay, "watch.limits.tokens_per_day")
	if err != nil {
		return store.Config{}, err
	}
	maxLines, err := parseOptInt(f.MaxLines, "max_lines")
	if err != nil {
		return store.Config{}, err
	}
	keepDays, err := parseOptInt(f.LogsKeepDays, "logs.keep_days")
	if err != nil {
		return store.Config{}, err
	}
	// CleanupLogs converts days to a time.Duration. Never let a new value
	// wrap that multiplication into a future cutoff and purge recent logs.
	const maxDays = int((1<<63 - 1) / (24 * time.Hour))
	if keepDays != base.Logs.KeepDays && keepDays > maxDays {
		return store.Config{}, fieldConfigError("logs.keep_days", fmt.Errorf("invalid logs.keep_days: maximum %d", maxDays))
	}
	authors, owners, err := f.watchInputs(base)
	if err != nil {
		return store.Config{}, err
	}

	cfg := f.reviewDraft(base)
	cfg.Concurrency = concurrency
	cfg.WorkerConcurrency = workerConcurrency
	cfg.MaxLines = maxLines
	if len(f.ModelConcurrencyInputs) > 0 {
		for _, key := range slices.Sorted(maps.Keys(f.ModelConcurrencyInputs)) {
			n, err := parseOptInt(f.ModelConcurrencyInputs[key], "models."+key+".max_concurrency")
			if err != nil {
				return store.Config{}, err
			}
			if cfg.Models == nil && n > 0 {
				cfg.Models = map[string]store.ModelSettings{}
			}
			ms := cfg.Models[key]
			ms.MaxConcurrency = n
			if ms == (store.ModelSettings{}) {
				delete(cfg.Models, key)
			} else {
				cfg.Models[key] = ms
			}
		}
		if len(cfg.Models) == 0 {
			cfg.Models = nil
		}
	}
	if len(f.RepoTokenInputs) > 0 {
		for _, key := range slices.Sorted(maps.Keys(f.RepoTokenInputs)) {
			ids := store.RepoIndices(store.Config{Repos: cfg.Repos}, key)
			if len(ids) == 0 {
				continue
			}
			n, err := parseOptTokenBudget(f.RepoTokenInputs[key], "repos."+key+".tokens_per_day")
			if err != nil {
				return store.Config{}, err
			}
			if len(ids) == 1 {
				cfg.Repos[ids[0]].TokensPerDay = n
			}
		}
	}
	if len(f.RepoMaxLinesInputs) > 0 {
		for _, key := range slices.Sorted(maps.Keys(f.RepoMaxLinesInputs)) {
			ids := store.RepoIndices(store.Config{Repos: cfg.Repos}, key)
			if len(ids) == 0 {
				continue
			}
			n, err := parseOptInt(f.RepoMaxLinesInputs[key], "repos."+key+".max_lines")
			if err != nil {
				return store.Config{}, err
			}
			if len(ids) == 1 {
				cfg.Repos[ids[0]].MaxLines = n
			}
		}
	}
	cfg.Watch.Interval = draftText(base.Watch.Interval, f.WatchInterval)
	cfg.Watch.Who = draftChoice(base.Watch.Who, whoValues, f.WatchWhoIdx)
	cfg.Watch.Authors = authors
	cfg.Watch.Owners = owners
	cfg.Watch.Debounce = draftText(base.Watch.Debounce, f.WatchDebounce)
	cfg.Watch.JobTimeout = draftText(base.Watch.JobTimeout, f.WatchTimeout)
	if rawRetries := strings.TrimSpace(f.WatchMaxRetries); rawRetries != "" {
		retries, err := parseOptInt(rawRetries, "watch.max_retries")
		if err != nil {
			return store.Config{}, err
		}
		cfg.Watch.MaxRetries = &retries
	} else {
		cfg.Watch.MaxRetries = nil
	}
	cfg.Watch.AutoPost = f.WatchAutoPost
	if base.Watch.WaitForChecks != nil || !f.WatchWaitForChecks {
		wait := f.WatchWaitForChecks
		cfg.Watch.WaitForChecks = &wait
	}
	cfg.Watch.FollowUp = cloneBoolPtr(base.Watch.FollowUp)
	cfg.Watch.Limits.PerHour = perHour
	cfg.Watch.Limits.PerDay = perDay
	cfg.Watch.Limits.TokensPerDay = tokensPerDay
	cfg.Logs.KeepDays = keepDays
	cfg.Labels = store.LabelsConfig{
		Approved:         draftText(base.Labels.Approved, f.LabelApproved),
		ChangesRequested: draftText(base.Labels.ChangesRequested, f.LabelChanges),
		NeedsDecision:    draftText(base.Labels.NeedsDecision, f.LabelDecision),
		ReReview:         draftText(base.Labels.ReReview, f.LabelReReview),
		Reviewer:         draftText(base.Labels.Reviewer, f.LabelReviewer),
	}
	if issues := store.ConfigIssues(cfg); len(issues) > 0 {
		issue := issues[0]
		return store.Config{}, fieldConfigError(issue.Field, fmt.Errorf("%s: %s", issue.Field, issue.Message))
	}
	return cfg, nil
}

func (m *Model) ConfigAndMetrics() (api.ConfigSnapshot, api.Metrics) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configSnap, m.metrics
}

type usageViewSnapshot struct {
	selectedRange string
	loadedRange   string
	metrics       api.Metrics
	freshness     panelFreshness
	loading       bool
	unsupported   bool
}

func normalizeUsageRange(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case api.MetricsRangeToday:
		return api.MetricsRangeToday
	case api.MetricsRange24h:
		return api.MetricsRange24h
	case api.MetricsRangeWeek:
		return api.MetricsRangeWeek
	case api.MetricsRange7d:
		return api.MetricsRange7d
	case api.MetricsRangeMonth:
		return api.MetricsRangeMonth
	case api.MetricsRange30d:
		return api.MetricsRange30d
	default:
		return api.MetricsRangeAll
	}
}

func (m *Model) fetchMetrics(ctx context.Context, rng string) (api.Metrics, error) {
	rng = normalizeUsageRange(rng)
	if rng == api.MetricsRangeAll {
		return m.client.Metrics(ctx)
	}
	return m.client.MetricsRange(ctx, rng)
}

func (m *Model) applyMetricsReadLocked(reqRange string, got api.Metrics, err error) {
	m.metricsRangeLoading = false
	m.refresh.metrics.record(err)
	if err != nil {
		return
	}
	if reqRange != api.MetricsRangeAll && got.Range == "" {
		m.usageRangeUnsupported = true
		m.metricsLoadedRange = api.MetricsRangeAll
	} else {
		m.usageRangeUnsupported = false
		if got.Range != "" {
			m.metricsLoadedRange = normalizeUsageRange(got.Range)
		} else {
			m.metricsLoadedRange = reqRange
		}
	}
	m.metrics = got
}

func (m *Model) UsageRange() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return normalizeUsageRange(m.usageRange)
}

func (m *Model) SetUsageRange(rng string) {
	next := normalizeUsageRange(rng)
	m.mu.Lock()
	if normalizeUsageRange(m.usageRange) == next {
		m.mu.Unlock()
		return
	}
	m.usageRange = next
	m.metricsReqSeq++
	seq := m.metricsReqSeq
	m.metricsRangeLoading = true
	m.usageRangeUnsupported = false
	m.mu.Unlock()
	m.refreshMetricsRangeAsync(next, seq)
}

func (m *Model) refreshMetricsRangeAsync(reqRange string, seq uint64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
		defer cancel()
		got, err := m.fetchMetrics(ctx, reqRange)
		m.mu.Lock()
		if m.metricsReqSeq == seq && normalizeUsageRange(m.usageRange) == reqRange {
			m.applyMetricsReadLocked(reqRange, got, err)
		}
		redraw := m.Redraw
		m.mu.Unlock()
		if redraw != nil {
			redraw()
		}
	}()
}

func (m *Model) usageMetricsSnapshot() usageViewSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	loaded := m.metricsLoadedRange
	if loaded == "" && !m.refresh.metrics.lastSuccess.IsZero() {
		loaded = api.MetricsRangeAll
	}
	return usageViewSnapshot{
		selectedRange: normalizeUsageRange(m.usageRange),
		loadedRange:   loaded,
		metrics:       m.metrics,
		freshness:     m.refresh.metrics.withConnectionError(m.lastErr),
		loading:       m.metricsRangeLoading,
		unsupported:   m.usageRangeUnsupported,
	}
}

func (m *Model) metricsSnapshot() (api.Metrics, panelFreshness) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.metrics, m.refresh.metrics.withConnectionError(m.lastErr)
}

func (m *Model) perfSnapshot() (perf.Snapshot, panelFreshness) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.perf, m.refresh.perf.withConnectionError(m.lastErr)
}

func (m *Model) configLoadError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refresh.config.err
}

func (m *Model) configLoadState() (panelFreshness, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	freshness := m.refresh.config
	freshness.err = m.configLoadErrorLocked()
	return freshness, m.configSnap.Path
}

func (m *Model) configLoadErrorLocked() error {
	return m.refresh.config.withConnectionError(m.configConnectionErr).withConnectionError(m.lastErr).err
}

func (m *Model) canRepairConfigLocked(revision string) bool {
	return m.configRepair && m.lastErr == nil && m.configConnectionErr == nil && revision == m.configSnap.Revision
}

func (m *Model) canRepairConfigForm() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfgRecovery && m.canRepairConfigLocked(m.cfgRevision)
}

func (m *Model) ActivePage() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activePage
}

func (m *Model) SetActivePage(page int) {
	m.mu.Lock()
	m.activePage = max(PageWorkbench, min(PageConfig, page))
	m.mu.Unlock()
}

func (m *Model) ConfigSubPage() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfgSubPage
}

func (m *Model) SetConfigSubPage(sub int) {
	m.mu.Lock()
	m.cfgSubPage = max(ConfigSubModel, min(ConfigSubUI, sub))
	m.mu.Unlock()
}

func (m *Model) ThemeMode() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.themeMode
}

func (m *Model) SetThemeMode(mode int) {
	mode = max(0, min(2, mode))
	m.mu.Lock()
	if m.themeMode == mode {
		m.mu.Unlock()
		return
	}
	m.themeMode = mode
	onChange := m.OnThemeChange
	m.mu.Unlock()
	if onChange != nil {
		onChange(mode)
	}
}

func (m *Model) NotificationsEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.notificationsSet {
		return defaultNotificationsEnabled()
	}
	return m.notificationsEnabled
}

func (m *Model) SetNotificationsEnabled(enabled bool) {
	m.mu.Lock()
	current := defaultNotificationsEnabled()
	if m.notificationsSet {
		current = m.notificationsEnabled
	}
	if current == enabled {
		m.notificationsSet = true
		m.notificationsEnabled = enabled
		m.mu.Unlock()
		return
	}
	m.notificationsSet = true
	m.notificationsEnabled = enabled
	onChange := m.OnNotificationsChange
	m.mu.Unlock()
	if onChange != nil {
		onChange(enabled)
	}
}

func (m *Model) WBMode() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wbMode
}

func (m *Model) SetWBMode(mode int) {
	m.mu.Lock()
	m.wbMode = max(0, min(wbModePRs, mode))
	m.mu.Unlock()
}

// JumpToPR is a view action; OS notifications use OpenNotification instead.
func (m *Model) JumpToPR(repo string, number int) {
	m.Select(repo, number)
	m.mu.Lock()
	m.activePage = PageRuns
	m.runsTab = runsQueue
	m.queueFilter = queueFilterAll
	m.selectedAttempt = engine.AttemptView{}
	m.runsPRTarget = &notificationDetail{repo: strings.ToLower(repo), number: number}
	m.compactDetail = true
	m.setManualReviewOpen(false)
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToLimits() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubPolling
	m.lastSettingsSub = ConfigSubPolling
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToLiveRuns() {
	m.mu.Lock()
	m.activePage = PageRuns
	m.runsTab = runsLive
	m.enqueueAdvOpen = false
	m.compactDetail = false
	m.notification = nil
	m.batch.Open = false
	m.mu.Unlock()
	m.refreshLiveAsync()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToModelSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	if m.cfgSubPage != ConfigSubModel {
		m.lastSettingsSub = m.clampSettingsSubLocked(m.cfgSubPage)
	}
	m.cfgSubPage = ConfigSubModel
	m.modelTab = modelsProviders
	m.modelEditorGen++
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToModelConcurrency() {
	sel := strings.TrimSpace(m.cfgForm.Model)
	targetTab := modelsDefault
	expandPool := ""
	focusKey := ""
	if store.IsPoolSyntax(sel) {
		targetTab = modelsPools
		if name, ok := store.ParsePoolRef(sel); ok {
			if pool, exact, found := store.LookupPool(m.cfgForm.Pools, name); found {
				expandPool = "pool:" + exact
				if len(pool.Models) > 0 {
					if key, _ := m.getModelConcurrencyInput(pool.Models[0], ""); key != "" {
						focusKey = poolMemberConcurrencyFocusKey(exact, key)
					}
				}
			}
		}
	} else if sel != "" {
		if key, _ := m.getModelConcurrencyInput(sel, ""); key != "" {
			focusKey = "models." + key + ".max_concurrency"
		}
	}
	m.mu.Lock()
	m.activePage = PageConfig
	if m.cfgSubPage != ConfigSubModel {
		m.lastSettingsSub = m.clampSettingsSubLocked(m.cfgSubPage)
	}
	m.cfgSubPage = ConfigSubModel
	m.modelTab = targetTab
	m.modelEditorGen++
	m.mu.Unlock()
	if expandPool != "" {
		m.SetExpanded(expandPool, true)
	}
	m.focusConfigKey = focusKey
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToReviewSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubReview
	m.lastSettingsSub = ConfigSubReview
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) JumpToPublishSettings() {
	m.mu.Lock()
	m.activePage = PageConfig
	m.cfgSubPage = ConfigSubPublish
	m.lastSettingsSub = ConfigSubPublish
	m.mu.Unlock()
	if m.Redraw != nil {
		m.Redraw()
	}
}

func (m *Model) configReadySnapshot() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configReady
}

func (m *Model) configSaveInFlight() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configSaveInFlightLocked()
}

func (m *Model) configSaveInFlightLocked() bool {
	// Do not let Apply replace a provider save between the response and
	// the next UI sync. The key write can finish on either side of that sync.
	return m.cfgSaveInFlight > 0 || m.autoPostStopPendingLocked() || m.providerAddingName != "" ||
		m.providerAddLastName != "" && m.pendingCfg != nil && (m.pendingCfg.saved || m.pendingCfg.matchesSave)
}

func (m *Model) syncConfigFormUI() (ready bool, savedKey string) {
	m.mu.Lock()
	ready = m.configReady
	pending := m.pendingCfg
	if pending != nil && pending.disabledAutoPost {
		// Rebase the live form, including unfinished text and edits made during
		// the request. Neither rebuild it nor acknowledge an ordinary Apply.
		m.pendingCfg = nil
		m.cfgFormGen++
		m.mu.Unlock()
		m.cfgBase, m.cfgRevision = pending.Config, pending.Revision
		m.cfgForm.WatchAutoPost = false
		for i := range m.cfgForm.Repos {
			if m.cfgForm.Repos[i].AutoPost != nil && *m.cfgForm.Repos[i].AutoPost {
				m.cfgForm.Repos[i].AutoPost = nil
			}
		}
		for i := range m.cfgForm.Routes {
			if m.cfgForm.Routes[i].AutoPost != nil && *m.cfgForm.Routes[i].AutoPost {
				m.cfgForm.Routes[i].AutoPost = nil
			}
		}
		m.cfgEditRev++
		m.cfgSavedKey = ""
		m.reconcileConfigDirty()
		return ready, ""
	}
	confirmation := m.confirmAutoPost
	enabling := confirmation != nil && confirmation.enabling
	if (enabling || m.stopAutoPostBusy) && pending != nil && !pending.explicit {
		pending = nil
	} else {
		m.pendingCfg = nil
	}
	confirmed := pending != nil && pending.saved && pending.Config.AnyAutoPostEnabled() &&
		confirmation != nil && (enabling || confirmation.enableDone && confirmation.enableErr == nil)
	if confirmed {
		confirmation.applied = true
	}
	enabled := confirmed && pending.Config.Watch.AutoPost
	// A healthy read clears the load error, but is not consent to discard a
	// draft. Keep the original revision with it so stale saves still conflict.
	apply := pending != nil && (pending.explicit && pending.editRev == m.cfgEditRev ||
		!pending.explicit && (!m.cfgFormInit || !m.cfgDirty))
	if apply {
		m.cfgFormGen++
		// Healthy config reads also bump cfgFormGen; only explicit discards,
		// reloads, saved responses or recovery replace the draft under them.
		if pending.explicit || pending.recovered || !m.cfgFormInit {
			m.modelEditorGen++
			m.customAuthorSelection = false
		}
		m.cfgApplyErr = nil
	}
	m.mu.Unlock()

	if pending != nil && (pending.explicit || pending.recovered) {
		m.cfgSavedKey = ""
	}
	if apply || (pending != nil && (pending.saved || pending.matchesSave)) {
		if !apply {
			// A provider can be added by a standalone save while the user
			// starts a new draft. Do not remove that provider on the next Apply.
			m.cfgForm.adoptAddedProviders(m.cfgBase.Providers, pending.Config.Providers)
		}
		m.cfgBase = pending.Config
		m.cfgRevision = pending.Revision
		if apply || pending.saved {
			m.cfgRecovery = pending.recovery
		}
	}
	if apply {
		prev := m.cfgForm
		hadInit := m.cfgFormInit
		m.cfgForm = newConfigForm(pending.Config)
		m.repoChoices = nil
		m.repoResolutions = nil
		if hadInit && (!pending.explicit || pending.saved) {
			m.cfgForm.keepPendingAdditions(prev)
		}
		m.cfgFormInit = true
		clear(m.cfgActiveFields)
		if pending.explicit || pending.recovered {
			m.cfgDirty = false
		}
		if pending.explicit && !pending.saved {
			m.mu.Lock()
			maps.DeleteFunc(m.expanded, func(key string, _ bool) bool { return strings.HasPrefix(key, "repo-advanced:") })
			m.mu.Unlock()
			m.customProvOpen = false
			m.resetProviderAddError()
			m.poolAddOpen = false
			m.routeAddOpen = false
			m.providerAddKey = ""
			clear(m.providerKeyEditing)
			clear(m.providerKeyInputs)
			clear(m.routeEditing)
		}
		if pending.saved {
			m.cfgSavedKey = "configSaved"
		}
	} else if pending != nil && (pending.saved || pending.matchesSave) {
		if enabled {
			m.cfgForm.WatchAutoPost = true
		}
		m.reconcileConfigDirty()
	}
	return ready, m.cfgSavedKey
}

func (m *Model) configApplyError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfgApplyErrRev != m.cfgDraftRev {
		return nil
	}
	return m.cfgApplyErr
}

func (m *Model) recordConfigApplyError(err error, draftRev uint64) {
	m.mu.Lock()
	m.cfgApplyErr = err
	m.cfgApplyErrRev = draftRev
	m.mu.Unlock()
}

func (m *Model) prepareConfigSave(cfg store.Config, revision string) func(context.Context) error {
	return m.prepareConfigSaveWithFeedback(cfg, revision, false)
}

func (m *Model) prepareConfigSaveWithFeedback(cfg store.Config, revision string, apply bool) func(context.Context) error {
	return m.prepareConfigSaveChecked(cfg, revision, apply, nil)
}
func (m *Model) prepareConfigSaveChecked(cfg store.Config, revision string, apply bool, guard func(context.Context, string) error) func(context.Context) error {
	return m.prepareConfigWrite(cfg, revision, configWrite{apply: apply, guard: guard})
}

type configWrite struct {
	apply        bool
	stopAutoPost bool
	guard        func(context.Context, string) error
}

func (m *Model) prepareConfigWrite(cfg store.Config, revision string, write configWrite) func(context.Context) error {
	editRev, draftRev := m.cfgEditRev, m.cfgDraftRev
	m.mu.Lock()
	if m.autoPostStopPendingLocked() {
		m.mu.Unlock()
		return func(context.Context) error { return store.ErrConfigConflict }
	}
	if write.stopAutoPost {
		m.stopAutoPostBusy = true
		m.stopAutoPostErr = nil
	} else {
		m.cfgApplyErr = nil
	}
	m.cfgSavedKey = ""
	m.cfgSaveSeq++
	m.cfgSaveInFlight++
	seq := m.cfgSaveSeq
	formGen := m.cfgFormGen
	if m.pendingCfg != nil && m.pendingCfg.saved {
		m.pendingCfg = nil
	}
	m.mu.Unlock()
	return func(ctx context.Context) error {
		return m.saveConfig(ctx, cfg, revision, seq, formGen, editRev, draftRev, write)
	}
}

func (m *Model) saveConfig(ctx context.Context, cfg store.Config, revision string, seq, formGen, editRev, draftRev uint64, write configWrite) (saveErr error) {
	defer func() {
		m.mu.Lock()
		if write.stopAutoPost {
			m.stopAutoPostBusy = false
			m.stopAutoPostErr = saveErr
		}
		if write.apply && saveErr != nil && seq == m.cfgSaveSeq && formGen == m.cfgFormGen {
			m.cfgApplyErr, m.cfgApplyErrRev = saveErr, draftRev
		}
		if m.cfgSaveInFlight > 0 {
			m.cfgSaveInFlight--
		}
		m.mu.Unlock()
	}()
	m.cfgOpMu.Lock()
	defer m.cfgOpMu.Unlock()
	m.mu.Lock()
	if write.stopAutoPost {
		if err := m.stopAutoPostBlockerLocked(revision); err != nil {
			m.mu.Unlock()
			return err
		}
		if seq != m.cfgSaveSeq || formGen != m.cfgFormGen {
			m.mu.Unlock()
			return store.ErrConfigConflict
		}
	}
	if seq != m.cfgSaveSeq {
		m.mu.Unlock()
		return nil
	}
	expected := revision
	if !write.stopAutoPost && m.cfgSaveTip != "" && m.cfgSaveFormGen == formGen {
		expected = m.cfgSaveTip
	}
	m.actionErr = nil
	loadErr := m.configLoadErrorLocked()
	repair := m.canRepairConfigLocked(expected)
	m.mu.Unlock()
	if loadErr != nil && !repair {
		return loadErr
	}
	if write.guard != nil {
		if err := write.guard(ctx, expected); err != nil {
			return err
		}
		m.mu.Lock()
		stale := draftRev != m.cfgDraftRev || formGen != m.cfgFormGen || seq != m.cfgSaveSeq
		m.mu.Unlock()
		if stale {
			return errors.New(m.Text("discoveryChanged"))
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	snap, err := m.client.SaveConfig(ctx, cfg, expected)
	if err != nil {
		return err
	}
	if write.stopAutoPost && !confirmsAutoPostStop(snap, cfg) {
		return store.ErrConfigConflict
	}
	m.mu.Lock()
	previousProviders := m.configSnap.Config.Providers
	m.cfgGen++
	m.configSnap = snap
	m.configReady = true
	m.stopAutoPostErr = nil
	m.configRepair = false
	m.configConnectionErr = nil
	m.refresh.config.record(nil)
	m.cfgSaveFormGen = formGen
	m.cfgSaveTip = snap.Revision
	if seq == m.cfgSaveSeq && formGen == m.cfgFormGen {
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, explicit: true, saved: true, editRev: editRev, disabledAutoPost: write.stopAutoPost}
	}
	if previousProviders != nil || snap.Config.Providers != nil {
		changedProviderRuntime(previousProviders, snap.Config.Providers, func(name string) {
			m.clearProviderRuntimeCacheLocked(name)
			m.providerStatusGen++
			m.providerStatusLoading = false
			m.providerStatusLoaded = false
		})
	}
	m.mu.Unlock()
	return nil
}

func (m *Model) prepareConfigReload() func(context.Context) error {
	editRev := m.cfgEditRev
	// Reserve the reload before dispatch: a stop queued behind it would
	// otherwise see its own save sequence invalidated by this reload.
	m.mu.Lock()
	m.cfgReloads++
	m.mu.Unlock()
	return func(ctx context.Context) error {
		defer func() {
			m.mu.Lock()
			m.cfgReloads--
			m.mu.Unlock()
		}()
		return m.reloadConfig(ctx, editRev)
	}
}

func (m *Model) requestConfigReload() func(context.Context) error {
	if m.confirmAutoPost != nil || m.confirmReload {
		return nil
	}
	f := m.cfgForm
	if m.cfgDirty || f.NewRepoName != "" || (m.cfgFormInit && f.NewRepoMode != 0) ||
		f.NewProvName != "" || f.NewProvURL != "" || f.NewProvKeyEnv != "" || (m.cfgFormInit && f.NewProvProto != "" && f.NewProvProto != "openai-responses") ||
		f.NewPersonLogin != "" || f.NewPersonModel != "" {
		m.confirmReload = true
		return nil
	}
	return m.prepareConfigReload()
}

func (m *Model) autoPostState() autoPostConfirmation {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.confirmAutoPost == nil {
		return autoPostConfirmation{}
	}
	return *m.confirmAutoPost
}

func (m *Model) reloadConfig(ctx context.Context, editRev uint64) error {
	m.cfgOpMu.Lock()
	defer m.cfgOpMu.Unlock()
	m.mu.Lock()
	stopping := m.autoPostStopPendingLocked()
	m.mu.Unlock()
	if stopping {
		return store.ErrConfigConflict
	}
	m.beginAction()
	snap, err := m.client.Config(ctx)
	m.mu.Lock()
	m.cfgGen++
	if !m.applyConfigReadLocked(snap, err, &editRev) {
		m.mu.Unlock()
		return m.record(err)
	}
	m.cfgSaveSeq++
	m.cfgSaveTip = ""
	m.cfgApplyErr = nil
	m.stopAutoPostErr = nil
	m.mu.Unlock()
	return m.record(err)
}

func isServiceConnectionError(err error) bool {
	var netErr net.Error
	return errors.Is(err, api.ErrNotRunning) || errors.Is(err, context.Canceled) ||
		errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func (m *Model) applyConfigReadLocked(snap api.ConfigSnapshot, err error, reloadRev *uint64) bool {
	if reloadRev == nil && m.stopAutoPostBusy {
		// Ignore intermediate reads; the save response (or subsequent refresh)
		// is authoritative. Never replace a dirty form mid-transaction.
		return false
	}
	if isServiceConnectionError(err) {
		m.configConnectionErr = err
		return false
	}
	repair := err != nil && snap.Revision != ""
	recovered := err == nil && !m.configRepair && m.refresh.config.err != nil
	m.configRepair = repair
	m.configConnectionErr = nil
	m.refresh.config.record(err)
	if err != nil && snap.Revision == "" {
		if snap.Path != "" {
			m.configSnap.Path = snap.Path
		}
		return false
	}
	m.configSnap = snap
	m.configReady = true
	if reloadRev != nil {
		matchesSave := err == nil && m.cfgSaveTip != "" && snap.Revision == m.cfgSaveTip && m.cfgSaveFormGen == m.cfgFormGen
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, recovery: repair, explicit: true, matchesSave: matchesSave, editRev: *reloadRev}
	} else if pending := m.pendingCfg; pending == nil || !pending.explicit && (!pending.recovered || err == nil) {
		m.pendingCfg = &pendingConfig{ConfigSnapshot: snap, recovery: repair, recovered: recovered || pending != nil && pending.recovered}
	}
	return true
}

func isPositiveDigits(s string) bool {
	if s == "" {
		return false
	}
	allZero := true
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if s[i] != '0' {
			allZero = false
		}
	}
	return !allZero
}

func normalizePRRef(raw, defaultRepo string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if idx := strings.Index(lower, "github.com/"); idx >= 0 {
		rest := s[idx+len("github.com/"):]
		parts := strings.Split(rest, "/")
		if len(parts) >= 4 && strings.EqualFold(parts[2], "pull") {
			numPart := parts[3]
			if q := strings.IndexAny(numPart, "?#"); q >= 0 {
				numPart = numPart[:q]
			}
			if isPositiveDigits(numPart) {
				return parts[0] + "/" + parts[1] + "#" + numPart
			}
		}
	}
	numCandidate := strings.TrimPrefix(s, "#")
	if isPositiveDigits(numCandidate) && strings.TrimSpace(defaultRepo) != "" {
		return strings.TrimSpace(defaultRepo) + "#" + numCandidate
	}
	return s
}

func (m *Model) SetAllDroppedExceptBugs(draftID string, findings []finding.Finding, bugsOnly bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[string]bool{}
	if bugsOnly {
		for _, f := range findings {
			if f.Kind != finding.KindBug && f.Kind != finding.KindSecurity {
				next[f.ID] = true
			}
		}
	}
	m.drops[draftID] = next
}

func isPostableKind(k finding.Kind) bool {
	return k == finding.KindBug || k == finding.KindSecurity
}

func findingPostableCount(findings []finding.Finding) int {
	total := 0
	for _, f := range findings {
		if isPostableKind(f.Kind) {
			total++
		}
	}
	return total
}

func findingApprovalConflictCount(findings []finding.Finding) int {
	total := 0
	for _, f := range findings {
		if sink.PostableFindingBlocksApproval(f) {
			total++
		}
	}
	return total
}

func (f configForm) repoWatchConfig() store.WatchConfig {
	owners, _, _ := parseWatchOwners(f.WatchOwners)
	return store.WatchConfig{Owners: owners}
}

func (m *Model) markConfigEdited() {
	m.cfgEditRev++
	m.cfgDirty = true
	m.cfgSavedKey = ""
	m.mu.Lock()
	m.cfgDraftRev++
	m.cfgApplyErr = nil
	m.mu.Unlock()
}

// Stage edits without writing configuration, including on Enter, blur, and navigation.
func (m *Model) stageConfigEdit() {
	m.markConfigEdited()
	m.reconcileConfigDirty()
}

func normalizedFormForDirtyCheck(f configForm, base store.Config) configForm {
	if len(f.Models) == 0 {
		f.Models = nil
	}
	if len(f.ModelConcurrencyInputs) > 0 {
		kept := make(map[string]string, len(f.ModelConcurrencyInputs))
		for k, raw := range f.ModelConcurrencyInputs {
			n, err := parseOptInt(raw, "models."+k+".max_concurrency")
			if err != nil || n != base.Models[k].MaxConcurrency {
				kept[k] = raw
			}
		}
		if len(kept) == 0 {
			f.ModelConcurrencyInputs = nil
		} else {
			f.ModelConcurrencyInputs = kept
		}
	} else {
		f.ModelConcurrencyInputs = nil
	}
	return f
}

func (m *Model) reconcileConfigDirty() {
	if m.cfgFormInit && !m.cfgRecovery && !m.configSaveInFlight() {
		fields, err := m.cfgForm.changedFields(m.cfgBase)
		if err != nil {
			// Legacy inputs may fail strict validation even when untouched.
			// A literal undo is clean but never bypasses the Apply gate.
			original := newConfigForm(m.cfgBase)
			original.keepPendingAdditions(m.cfgForm)
			m.cfgDirty = !reflect.DeepEqual(
				normalizedFormForDirtyCheck(m.cfgForm, m.cfgBase),
				normalizedFormForDirtyCheck(original, m.cfgBase),
			)
			return
		}
		m.cfgDirty = len(fields) != 0
	}
}

func (m *Model) beginCfgFieldsFrame() {
	m.cfgDiscardPressed = false
	for _, entry := range m.cfgActiveFields {
		entry.seen = false
	}
}

func (m *Model) canCommitCfgField() bool {
	return !m.cfgDiscardPressed && !m.confirmReload && m.confirmAutoPost == nil
}

func (m *Model) finishCfgFieldEdit(entry *cfgFieldEdit, value string) {
	if m.canCommitCfgField() && value != entry.start {
		entry.commit()
		m.reconcileConfigDirty()
		return
	}
	// Only clear dirtiness for this field's own reverted edit. An unchanged
	// field losing focus must not undo another control's edit in the same frame.
	if m.cfgFormInit && value == entry.start && entry.lastEditRev != 0 {
		m.reconcileConfigDirty()
		return
	}
	if value == entry.start && !entry.dirtyBefore && entry.lastEditRev != 0 &&
		entry.lastEditRev == m.cfgEditRev && !m.cfgRecovery && !m.configSaveInFlight() {
		m.cfgDirty = false
		m.mu.Lock()
		m.cfgApplyErr = nil
		m.mu.Unlock()
	}
}

func (m *Model) flushUnmountedCfgFields() {
	for key, entry := range m.cfgActiveFields {
		if entry.seen {
			continue
		}
		delete(m.cfgActiveFields, key)
		if entry.value != nil {
			m.finishCfgFieldEdit(entry, *entry.value)
		}
	}
}

func validateConfigDraft(cfg store.Config) error {
	for _, entry := range []struct {
		field, value string
		positive     bool
	}{
		{"timeout", cfg.Timeout, false},
		{"idle_timeout", cfg.IdleTimeout, false},
		{"watch.interval", cfg.Watch.Interval, true},
		{"watch.debounce", cfg.Watch.Debounce, false},
		{"watch.job_timeout", cfg.Watch.JobTimeout, true},
	} {
		if entry.value == "" {
			continue
		}
		if d, err := time.ParseDuration(entry.value); err != nil || d < 0 || entry.positive && d == 0 {
			return fieldConfigError(entry.field, fmt.Errorf("invalid %s duration %q", entry.field, entry.value))
		}
	}
	for _, repo := range cfg.Repos {
		repoKey := store.RepoKey(repo.Name)
		if repoKey == "" {
			continue
		}
		if repo.Timeout != "" {
			if d, err := time.ParseDuration(repo.Timeout); err != nil || d < 0 {
				return fieldConfigError("repos."+repoKey+".timeout", fmt.Errorf("invalid repos.%s.timeout duration %q", repoKey, repo.Timeout))
			}
		}
		if repo.IdleTimeout != "" {
			if d, err := time.ParseDuration(repo.IdleTimeout); err != nil || d < 0 {
				return fieldConfigError("repos."+repoKey+".idle_timeout", fmt.Errorf("invalid repos.%s.idle_timeout duration %q", repoKey, repo.IdleTimeout))
			}
		}
		if repo.TokensPerDay < 0 {
			return fieldConfigError("repos."+repoKey+".tokens_per_day", fmt.Errorf("invalid repos.%s.tokens_per_day %d", repoKey, repo.TokensPerDay))
		}
	}
	for _, provider := range cfg.Providers {
		if _, err := providerurl.Validate(provider.BaseURL); err != nil {
			return fieldConfigError("provider.url."+provider.Name, fmt.Errorf("provider %q: %w", provider.Name, err))
		}
	}
	return nil
}

func (m *Model) saveForm() {
	if m.configSaveInFlight() {
		return
	}
	if m.confirmAutoPost != nil {
		return
	}
	m.cfgDirty = true
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err == nil {
		err = validateConfigDraft(cfg)
	}
	if err != nil {
		m.recordConfigApplyError(err, m.cfgDraftRev)
		var field *configFieldError
		if errors.As(err, &field) && (strings.HasPrefix(field.field, "repos.") || strings.HasPrefix(field.field, "repos[")) {
			m.jumpToConfigField(field.field)
		}
		return
	}
	if watchMayExpand(m.cfgBase, cfg) {
		if action := m.prepareWatchConfirmation(cfg, true); action != nil {
			m.Run(action)
		}
		return
	}
	m.Run(m.prepareConfigSaveWithFeedback(cfg, m.cfgRevision, true))
}

func allDisplayRoles(raw string) []string {
	out := make([]string, 0, len(knownRoles)+2)
	seen := map[string]bool{}
	for _, r := range knownRoles {
		up := strings.ToUpper(r)
		seen[up] = true
		out = append(out, up)
	}
	for _, tok := range splitCSV(raw) {
		up := strings.ToUpper(tok)
		if !seen[up] {
			seen[up] = true
			out = append(out, up)
		}
	}
	return out
}

func (m *Model) postableCounts(draft store.Draft) (kept, total int) {
	return postableCounts(draft.Findings, dropSet(m.draftDropList(draft)))
}

func dropSet(ids []string) map[string]bool {
	dropped := make(map[string]bool, len(ids))
	for _, id := range ids {
		dropped[id] = true
	}
	return dropped
}

func postableCounts(findings []finding.Finding, dropped map[string]bool) (kept, total int) {
	for _, f := range findings {
		if !isPostableKind(f.Kind) {
			continue
		}
		total++
		if !dropped[f.ID] {
			kept++
		}
	}
	return kept, total
}

func (m *Model) SetWindowVisible(visible bool) {
	m.mu.Lock()
	m.windowVisible = visible
	if !visible {
		m.stopWorkerStreamLocked()
		m.stream.workerID = ""
		m.stream.worker = nil
		m.stream.entries = nil
		m.stream.loading = false
		m.stream.connected = false
		m.stream.eof = false
		m.stream.err = nil
	}
	m.mu.Unlock()
}

func (m *Model) WindowVisible() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.windowVisible
}

func (m *Model) EffectiveFallback(key, literal string) (value, source string) {
	m.mu.Lock()
	setting, ok := m.effectiveSettings[key]
	err := m.effectiveErr
	m.mu.Unlock()
	if !ok || err != nil {
		return literal, ""
	}
	return setting.Value, setting.Source
}

func (m *Model) UnknownConfigKeys() []store.UnknownKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.UnknownKey(nil), m.unknownConfigKeys...)
}

func (m *Model) ConfigNotices() []store.ConfigNotice {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.ConfigNotice(nil), m.configNotices...)
}
