package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/providerurl"
)

const (
	ProtocolOpenAIChat      = "openai-chat"
	ProtocolOpenAIResponses = "openai-responses"
	ProtocolAnthropic       = "anthropic"
)

type ProviderConfig struct {
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env"`
}

func (p ProviderConfig) Validate() error {
	if strings.TrimSpace(p.Name) != p.Name || strings.Contains(p.Name, "/") {
		return fmt.Errorf("invalid provider name %q: use a name without slashes or surrounding whitespace", p.Name)
	}
	switch p.Protocol {
	case "", ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic:
	default:
		return fmt.Errorf("provider %q: unsupported protocol %q (use %s, %s, %s, or leave it empty for discovery)", p.Name, p.Protocol, ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic)
	}
	if _, err := providerurl.Validate(p.BaseURL); err != nil {
		return fmt.Errorf("provider %q: %w", p.Name, err)
	}
	return nil
}

func ValidateProviders(providers []ProviderConfig) error {
	names := make(map[string]bool, len(providers))
	for i, provider := range providers {
		if err := provider.Validate(); err != nil {
			return err
		}
		if i > 0 && provider.Name == "" {
			return fmt.Errorf("providers[%d].name is required for non-default providers", i)
		}
		if names[provider.Name] {
			return fmt.Errorf("duplicate provider name %q", provider.Name)
		}
		names[provider.Name] = true
	}
	return nil
}

const (
	RepoWatchInclude = "include"
	RepoWatchExclude = "exclude"
)

type RepoConfig struct {
	ownerMerged       bool     // EffectiveRepo already combined owner and repository globs.
	Name              string   `json:"name"`
	Watch             bool     `json:"watch"`
	WatchMode         string   `json:"watch_mode,omitempty"`
	Model             string   `json:"model,omitempty"`
	Effort            string   `json:"effort,omitempty"`
	Intensity         string   `json:"intensity,omitempty"`
	Plan              string   `json:"plan,omitempty"`
	Timeout           string   `json:"timeout,omitempty"`
	IdleTimeout       string   `json:"idle_timeout,omitempty"`
	MaxLines          int      `json:"max_lines,omitempty"`
	InlineMinSeverity string   `json:"inline_min_severity,omitempty"`
	Language          string   `json:"language,omitempty"`
	TokensPerDay      int64    `json:"tokens_per_day,omitempty"`
	AutoReview        *bool    `json:"auto_review,omitempty"`
	AutoPost          *bool    `json:"auto_post,omitempty"`
	GeneratedGlobs    []string `json:"generated_globs,omitempty"`
}

func (r RepoConfig) HasReviewOverrides() bool {
	return r.Model != "" ||
		r.Effort != "" ||
		r.Intensity != "" ||
		r.Plan != "" ||
		r.Timeout != "" ||
		r.IdleTimeout != "" ||
		r.MaxLines > 0 ||
		r.InlineMinSeverity != "" ||
		r.Language != "" ||
		r.TokensPerDay > 0 ||
		r.AutoReview != nil ||
		r.AutoPost != nil ||
		len(r.GeneratedGlobs) > 0
}

func CloneRepoConfig(r RepoConfig) RepoConfig {
	r.AutoReview = cloneScopeBool(r.AutoReview)
	if r.AutoPost != nil {
		v := *r.AutoPost
		r.AutoPost = &v
	}
	if r.GeneratedGlobs != nil {
		r.GeneratedGlobs = slices.Clone(r.GeneratedGlobs)
	}
	return r
}

func CloneRepos(repos []RepoConfig) []RepoConfig {
	if repos == nil {
		return nil
	}
	out := make([]RepoConfig, len(repos))
	for i, r := range repos {
		out[i] = CloneRepoConfig(r)
	}
	return out
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func EqualRepoConfig(a, b RepoConfig) bool {
	return a.Name == b.Name &&
		a.Watch == b.Watch &&
		a.WatchMode == b.WatchMode &&
		a.Model == b.Model &&
		a.Effort == b.Effort &&
		a.Intensity == b.Intensity &&
		a.Plan == b.Plan &&
		a.Timeout == b.Timeout &&
		a.IdleTimeout == b.IdleTimeout &&
		a.MaxLines == b.MaxLines &&
		a.InlineMinSeverity == b.InlineMinSeverity &&
		a.Language == b.Language &&
		a.TokensPerDay == b.TokensPerDay &&
		equalBoolPtr(a.AutoReview, b.AutoReview) &&
		equalBoolPtr(a.AutoPost, b.AutoPost) &&
		slices.Equal(a.GeneratedGlobs, b.GeneratedGlobs)
}

// EffectiveWatchMode returns RepoWatchInclude for explicitly polled repos
// (watch_mode="include" or watch=true), RepoWatchExclude for explicitly
// excluded repos, or "" for override-only entries that follow watch.owners
// auto-discovery (matching legacy implicit inherit semantics without pinning
// forks or surviving removal from watch.owners).
func (r RepoConfig) EffectiveWatchMode() string {
	switch strings.ToLower(strings.TrimSpace(r.WatchMode)) {
	case RepoWatchInclude:
		return RepoWatchInclude
	case RepoWatchExclude:
		return RepoWatchExclude
	}
	if r.Watch {
		return RepoWatchInclude
	}
	return ""
}

func (r *RepoConfig) SetWatchMode(mode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case RepoWatchInclude:
		r.Watch = true
		r.WatchMode = RepoWatchInclude
	case RepoWatchExclude:
		r.Watch = false
		r.WatchMode = RepoWatchExclude
	default:
		r.Watch = false
		r.WatchMode = ""
	}
}

func (r RepoConfig) EffectivelyWatched(watch WatchConfig) bool {
	switch r.EffectiveWatchMode() {
	case RepoWatchInclude:
		return true
	case RepoWatchExclude:
		return false
	default:
		owner, _, ok := strings.Cut(strings.TrimSpace(r.Name), "/")
		return ok && watch.HasOwner(owner)
	}
}

type PersonConfig struct {
	Login  string `json:"login"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

func FindPerson(cfg Config, login string) *PersonConfig {
	for i := range cfg.People {
		if strings.EqualFold(cfg.People[i].Login, login) {
			return &cfg.People[i]
		}
	}
	return nil
}

type WatchLimitsConfig struct {
	PerHour      int   `json:"per_hour"`
	PerDay       int   `json:"per_day"`
	TokensPerDay int64 `json:"tokens_per_day,omitempty"`
}

type WatchConfig struct {
	Interval      string            `json:"interval"`
	Who           string            `json:"who,omitempty"`
	Authors       []string          `json:"authors,omitempty"`
	Debounce      string            `json:"debounce"`
	MaxJobs       int               `json:"max_jobs"`
	JobTimeout    string            `json:"job_timeout"`
	MaxRetries    *int              `json:"max_retries,omitempty"`
	AutoPost      bool              `json:"auto_post"`
	WaitForChecks *bool             `json:"wait_for_checks,omitempty"`
	FollowUp      *bool             `json:"followup,omitempty"`
	IncludeForks  bool              `json:"include_forks,omitempty"`
	Owners        []string          `json:"owners,omitempty"`
	Limits        WatchLimitsConfig `json:"limits"`
}

func (w WatchConfig) MarshalJSON() ([]byte, error) {
	type watchConfigAlias struct {
		Interval      string            `json:"interval"`
		Who           string            `json:"who,omitempty"`
		Authors       *[]string         `json:"authors,omitempty"`
		Debounce      string            `json:"debounce"`
		MaxJobs       int               `json:"max_jobs"`
		JobTimeout    string            `json:"job_timeout"`
		MaxRetries    *int              `json:"max_retries,omitempty"`
		AutoPost      bool              `json:"auto_post"`
		WaitForChecks *bool             `json:"wait_for_checks,omitempty"`
		FollowUp      *bool             `json:"followup,omitempty"`
		IncludeForks  bool              `json:"include_forks,omitempty"`
		Owners        []string          `json:"owners,omitempty"`
		Limits        WatchLimitsConfig `json:"limits"`
	}
	out := watchConfigAlias{
		Interval:      w.Interval,
		Who:           w.Who,
		Debounce:      w.Debounce,
		MaxJobs:       w.MaxJobs,
		JobTimeout:    w.JobTimeout,
		MaxRetries:    w.MaxRetries,
		AutoPost:      w.AutoPost,
		WaitForChecks: w.WaitForChecks,
		FollowUp:      w.FollowUp, IncludeForks: w.IncludeForks,
		Owners: w.Owners,
		Limits: w.Limits,
	}
	if w.Authors != nil {
		authors := w.Authors
		out.Authors = &authors
	}
	return json.Marshal(out)
}

type LogsConfig struct {
	KeepDays     int  `json:"keep_days"`
	Debug        bool `json:"debug,omitempty"`
	MaxDebugRuns int  `json:"max_debug_runs,omitempty"`
}

func (w WatchConfig) HasOwner(owner string) bool {
	for _, configured := range w.Owners {
		if strings.EqualFold(strings.TrimSpace(configured), owner) {
			return true
		}
	}
	return false
}

type GitHubConfig struct {
	User     string   `json:"user,omitempty"`
	Accounts []string `json:"accounts,omitempty"`
}

func AddGitHubAccount(accounts []string, login string) []string {
	login = strings.TrimSpace(login)
	var out []string
	seen := map[string]bool{}
	replaced := false
	for _, raw := range accounts {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		if login != "" && strings.EqualFold(item, login) {
			out = append(out, login)
			replaced = true
			continue
		}
		out = append(out, item)
	}
	if login != "" && !replaced {
		out = append(out, login)
	}
	return out
}

func RemoveGitHubAccount(accounts []string, login string) []string {
	login = strings.TrimSpace(login)
	var out []string
	seen := map[string]bool{}
	for _, raw := range accounts {
		item := strings.TrimSpace(raw)
		if item == "" || (login != "" && strings.EqualFold(item, login)) {
			continue
		}
		key := strings.ToLower(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

func ManagedGitHubAccounts(cfg GitHubConfig) []string {
	out := AddGitHubAccount(cfg.Accounts, "")
	if user := strings.TrimSpace(cfg.User); user != "" {
		out = AddGitHubAccount(out, user)
	}
	return out
}

type LabelsConfig struct {
	Approved         string `json:"approved,omitempty"`
	ChangesRequested string `json:"changes_requested,omitempty"`
	NeedsDecision    string `json:"needs_decision,omitempty"`
	ReReview         string `json:"re_review,omitempty"`
	Reviewer         string `json:"reviewer,omitempty"`
}

type ModelSettings struct {
	Protocol         string `json:"protocol,omitempty"`
	Effort           string `json:"effort,omitempty"`
	IdleTimeout      string `json:"idle_timeout,omitempty"`
	MaxPRConcurrency int    `json:"max_pr_concurrency,omitempty"`
	MaxConcurrency   int    `json:"max_concurrency,omitempty"`
	ContextWindow    int    `json:"context_window,omitempty"`
	MaxOutput        int    `json:"max_output,omitempty"`
}

const DefaultWorkerConcurrency = 8

func EffectiveWorkerConcurrency(cfg Config) int {
	if cfg.WorkerConcurrency > 0 {
		return cfg.WorkerConcurrency
	}
	return DefaultWorkerConcurrency
}

type FSConfig struct {
	Backend string         `json:"backend,omitempty"`
	LayerFS layerfs.Config `json:"layerfs,omitzero"`
}

type Config struct {
	FS                 FSConfig                 `json:"fs,omitzero"`
	Model              string                   `json:"model"`
	Effort             string                   `json:"effort"`
	Language           string                   `json:"language"`
	Concurrency        int                      `json:"concurrency"`
	WorkerConcurrency  int                      `json:"worker_concurrency,omitempty"`
	Plan               string                   `json:"plan"`
	ProcessPriority    string                   `json:"process_priority,omitempty"`
	Intensity          string                   `json:"intensity,omitempty"`
	SurveyTurns        TurnLimits               `json:"survey_turns,omitzero"`
	ReviewerTurns      ReviewerTurns            `json:"reviewer_turns,omitzero"`
	IdleTimeout        string                   `json:"idle_timeout,omitempty"`
	Timeout            string                   `json:"timeout,omitempty"`
	MaxLines           int                      `json:"max_lines,omitempty"`
	InlineMinSeverity  string                   `json:"inline_min_severity,omitempty"`
	ConservativeFilter *bool                    `json:"conservative_filter,omitempty"`
	GeneratedGlobs     []string                 `json:"generated_globs,omitempty"`
	Models             map[string]ModelSettings `json:"models,omitempty"`
	Pools              map[string]PoolConfig    `json:"pools,omitempty"`
	Providers          []ProviderConfig         `json:"providers,omitempty"`
	Routes             []RouteConfig            `json:"routes,omitempty"`
	Owners             []OwnerConfig            `json:"owners,omitempty"`
	Repos              []RepoConfig             `json:"repos,omitempty"`
	People             []PersonConfig           `json:"people,omitempty"`
	Watch              WatchConfig              `json:"watch,omitempty"`
	Logs               LogsConfig               `json:"logs,omitempty"`
	Labels             LabelsConfig             `json:"labels,omitempty"`
	GitHub             GitHubConfig             `json:"github,omitempty"`
}

func (c Config) FollowUpEnabled() bool {
	return c.Watch.FollowUp == nil || *c.Watch.FollowUp
}

// ConservativeFilterEnabled reports whether the post-dedupe conservative
// secondary filter is active. It defaults to true unless explicitly set to false.
func (c Config) ConservativeFilterEnabled() bool {
	return c.ConservativeFilter == nil || *c.ConservativeFilter
}

func GeneratedGlobsFor(cfg Config, repo *RepoConfig) []string {
	var out []string
	for _, g := range cfg.GeneratedGlobs {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if repo != nil {
		if o, _ := ownerForRepo(cfg, repo.Name); o != nil && !repo.ownerMerged {
			for _, g := range o.GeneratedGlobs {
				if trimmed := strings.TrimSpace(g); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		for _, g := range repo.GeneratedGlobs {
			if trimmed := strings.TrimSpace(g); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func (c Config) EffectiveAutoPost(repoName string) bool {
	enabled, _ := c.repoAutoPost(repoName)
	return enabled
}

// EffectiveAutoPostFor resolves auto-post with precedence:
// rule auto_post > repo auto_post > owner auto_post > global watch.auto_post.
// Only rules up to and including the deciding action rule apply so a lower-priority
// fallback rule never leaks auto_post into PRs matched by an earlier rule.
func (c Config) EffectiveAutoPostFor(ctx RouteContext) (bool, string) {
	routes := EffectiveRoutesFor(c, ctx.RepoName)
	decision := EvaluateReviewRules(routes, ctx)
	limit := len(routes)
	if decision.State == RuleEvalMatched && decision.Index >= 0 {
		limit = decision.Index + 1
	}
	for i := 0; i < limit; i++ {
		r := routes[i]
		if r.AutoPost == nil {
			continue
		}
		if matchRouteRepos(r.Repos, ctx.RepoName, ctx.RepoPath) &&
			matchRouteAuthors(r.Authors, ctx.Author, ctx.AuthorAssociation) &&
			matchRouteWhoState(r.Who, ctx) == whoMatched {
			return *r.AutoPost, RouteExplainLabel(i, r) + ".auto_post"
		}
	}
	return c.repoAutoPost(ctx.RepoName)
}

func (c Config) repoAutoPost(name string) (bool, string) {
	if ids := RepoIndices(c, name); len(ids) == 1 && ValidRepoName(name) && c.Repos[ids[0]].AutoPost != nil {
		return *c.Repos[ids[0]].AutoPost, fmt.Sprintf("repos[%d].auto_post", ids[0])
	}
	if o, i := ownerForRepo(c, name); o != nil && o.AutoPost != nil {
		return *o.AutoPost, fmt.Sprintf("owners[%d].auto_post", i)
	}
	if c.Watch.AutoPost {
		return true, "watch.auto_post"
	}
	return false, "default"
}

func (c Config) HasAnyRouteAutoPostEnabled() bool {
	for _, r := range c.Routes {
		if r.AutoPost != nil && *r.AutoPost {
			return true
		}
	}
	return false
}

func (c Config) AnyAutoPostEnabled() bool {
	for _, o := range c.Owners {
		if o.AutoPost != nil && *o.AutoPost && ValidOwner(o.Name) {
			return true
		}
	}
	if c.Watch.AutoPost {
		return true
	}
	for _, r := range c.Repos {
		if r.AutoPost != nil && *r.AutoPost && ValidRepoName(r.Name) {
			return true
		}
	}
	if c.HasAnyRouteAutoPostEnabled() {
		return true
	}
	return false
}

func (c *Config) DisableAllAutoPost() bool {
	changed := false
	if c.Watch.AutoPost {
		c.Watch.AutoPost = false
		changed = true
	}
	clonedOwners := false
	for i, o := range c.Owners {
		if o.AutoPost != nil && *o.AutoPost {
			if !clonedOwners {
				c.Owners = CloneOwners(c.Owners)
				clonedOwners = true
			}
			c.Owners[i].AutoPost = nil
			changed = true
		}
	}
	clonedRepos := false
	for i := range c.Repos {
		if c.Repos[i].AutoPost != nil && *c.Repos[i].AutoPost {
			if !clonedRepos {
				c.Repos = CloneRepos(c.Repos)
				clonedRepos = true
			}
			c.Repos[i].AutoPost = nil
			changed = true
		}
	}
	clonedRoutes := false
	for i := range c.Routes {
		if c.Routes[i].AutoPost != nil && *c.Routes[i].AutoPost {
			if !clonedRoutes {
				c.Routes = CloneRoutes(c.Routes)
				clonedRoutes = true
			}
			c.Routes[i].AutoPost = nil
			changed = true
		}
	}
	return changed
}

func IsolateUserDirsForTest(t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "HOME", "USERPROFILE"} {
		t.Setenv(key, dir)
	}
	t.Cleanup(runTestCacheCleanups)
}

func testUserDirGuard(kind, dir string) {
	if !testing.Testing() {
		return
	}
	if pathx.IsWithin(os.TempDir(), dir) {
		return
	}
	panic(fmt.Sprintf("test resolved the real user %s dir %s; isolate it with a test override or store.IsolateUserDirsForTest", kind, dir))
}

func ConfigDir() (string, error) {
	testConfigDir.RLock()
	override := testConfigDir.dir
	testConfigDir.RUnlock()
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "margo")
	testUserDirGuard("config", dir)
	return dir, nil
}

var testConfigDir struct {
	sync.RWMutex
	dir string
}

func SetConfigDirForTest(dir string) func() {
	testConfigDir.Lock()
	previous := testConfigDir.dir
	testConfigDir.dir = dir
	testConfigDir.Unlock()
	return func() {
		testConfigDir.Lock()
		testConfigDir.dir = previous
		testConfigDir.Unlock()
	}
}

var testCacheDir struct {
	sync.RWMutex
	dir string
}

var testCacheCleanups struct {
	sync.Mutex
	fns []func()
}

func RegisterCacheCleanupForTest(fn func()) {
	if fn == nil {
		return
	}
	testCacheCleanups.Lock()
	testCacheCleanups.fns = append(testCacheCleanups.fns, fn)
	testCacheCleanups.Unlock()
}

func runTestCacheCleanups() {
	testCacheCleanups.Lock()
	fns := append([]func(){}, testCacheCleanups.fns...)
	testCacheCleanups.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func SetCacheDirForTest(dir string) func() {
	testCacheDir.Lock()
	previous := testCacheDir.dir
	testCacheDir.dir = dir
	testCacheDir.Unlock()
	return func() {
		runTestCacheCleanups()
		testCacheDir.Lock()
		testCacheDir.dir = previous
		testCacheDir.Unlock()
	}
}

func CacheDir() (string, error) {
	testCacheDir.RLock()
	override := testCacheDir.dir
	testCacheDir.RUnlock()
	if override != "" {
		return override, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir = filepath.Join(dir, "margo")
	testUserDirGuard("cache", dir)
	return dir, nil
}

func ConfigPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// ReadConfigFile returns the on-disk bytes without parsing or migrating them.
// Raw consumers keep their own missing-file semantics.
func ReadConfigFile() ([]byte, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	return readConfigBytes(path)
}

func DefaultConfig() Config {
	return Config{Effort: "", Language: "zh", Concurrency: 2, Plan: "survey", Routes: DefaultRoutes()}
}

func LoadConfig() (Config, error) {
	cfg, _, err := LoadConfigRevision()
	return cfg, err
}

const MissingConfigRevision = "missing"

func LoadConfigRevision() (Config, string, error) {
	return readConfigRevision(nil)
}

// InspectConfigRevision validates a candidate's startup configuration while
// another service owns the state. Do not persist any migrations during this read.
func InspectConfigRevision() (Config, string, error) {
	return LoadConfigRevision()
}

func LoadConfigRevisionWithFallback(lastGood Config) (Config, string, error) {
	return readConfigRevision(&lastGood)
}

type configOnDisk struct {
	*Config
	Version                     int      `json:"config_version,omitempty"`
	ModelSelectionsMigrated     bool     `json:"model_selections_migrated"`
	RulesMigrated               bool     `json:"rules_migrated"`
	RulesMigrationExcludedRepos []string `json:"rules_migration_excluded_repos,omitempty"`
}

// Legacy conversions are a read projection. Only an explicit write can
// change the file, and the returned revision always identifies its bytes.
func readConfigRevision(lastGood *Config) (Config, string, error) {
	cfg := DefaultConfig()
	path, err := ConfigPath()
	if err != nil {
		return cfg, "", err
	}
	data, revision, err := readConfigData(path)
	if err != nil {
		return cfg, "", err
	}
	if revision == MissingConfigRevision {
		return cfg, revision, nil
	}
	invalid := func(err error) (Config, string, error) {
		if lastGood != nil {
			return *lastGood, revision, err
		}
		return Config{}, "", err
	}
	// Disk config is authoritative for routes (even when empty after migration).
	cfg.Routes = nil
	version, err := ConfigFileVersion(data)
	if err != nil {
		return invalid(fmt.Errorf("%w: parse %s: %w", ErrInvalidConfig, path, err))
	}
	parsed := &configOnDisk{Config: &cfg}
	if err := unmarshalConfigJSON(data, &parsed); err != nil {
		return invalid(fmt.Errorf("%w: parse %s: %w", ErrInvalidConfig, path, err))
	}
	if parsed == nil {
		return invalid(fmt.Errorf("%w: parse %s: config must be a JSON object", ErrInvalidConfig, path))
	}
	currentData := data
	if version == 0 && !parsed.ModelSelectionsMigrated {
		var m []byte
		m, err = migrateLegacyModelSelectionsWithPrevious(currentData, cfg.Providers, lastGood)
		if err == nil && m != nil {
			currentData = m
			cfg = DefaultConfig()
			cfg.Routes = nil
			parsed = &configOnDisk{Config: &cfg}
			err = unmarshalConfigJSON(currentData, parsed)
		}
		if err != nil {
			return invalid(fmt.Errorf("%w: migrate %s: %w", ErrInvalidConfig, path, err))
		}
	}
	if version == 0 && !parsed.RulesMigrated {
		var m []byte
		m, _, err = migrateLegacyRules(currentData)
		if err == nil && m != nil {
			currentData = m
			cfg = DefaultConfig()
			cfg.Routes = nil
			parsed = &configOnDisk{Config: &cfg}
			err = unmarshalConfigJSON(currentData, parsed)
		}
		if err != nil {
			return invalid(fmt.Errorf("%w: migrate rules %s: %w", ErrInvalidConfig, path, err))
		}
	}
	if version != 0 && (cfg.Watch.Who != "" || cfg.Watch.Authors != nil || cfg.Watch.MaxJobs != 0) {
		return invalid(fmt.Errorf("%w: use routes and concurrency instead of legacy watch.who, watch.authors or watch.max_jobs", ErrInvalidConfig))
	}
	cfg.Providers = normalizeLegacyDeepSeekProviders(cfg.Providers)
	cfg.InlineMinSeverity = normalizeLegacyInlineMinSeverity(cfg.InlineMinSeverity)
	repos := cfg.Repos[:0]
	for _, repo := range cfg.Repos {
		if strings.TrimSpace(repo.Name) != "" {
			if version != 0 && repo.Watch {
				return invalid(fmt.Errorf("%w: use repos[].watch_mode instead of repos[].watch", ErrInvalidConfig))
			}
			if repo.WatchMode == RepoWatchInclude {
				repo.Watch = true
			}
			repo.InlineMinSeverity = normalizeLegacyInlineMinSeverity(repo.InlineMinSeverity)
			repos = append(repos, repo)
		}
	}
	cfg.Repos = repos
	if err := validateConfig(cfg); err != nil {
		return invalid(fmt.Errorf("%w: validate %s: %w", ErrInvalidConfig, path, err))
	}
	if cfg.Language == "" {
		cfg.Language = "zh"
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = 2
	}
	if cfg.Plan == "" {
		cfg.Plan = "survey"
	}
	return cfg, revision, nil
}

func normalizeLegacyDeepSeekProviders(providers []ProviderConfig) []ProviderConfig {
	copied := false
	for i, provider := range providers {
		if provider.Protocol != "openai-completions" {
			continue
		}
		u, err := providerurl.Validate(provider.BaseURL)
		if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "api.deepseek.com") ||
			(u.Port() != "" && u.Port() != "443") ||
			strings.TrimRight(u.EscapedPath(), "/") != "/v1" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
			continue
		}
		if !copied {
			providers = slices.Clone(providers)
			copied = true
		}
		providers[i].Protocol = ProtocolOpenAIChat
	}
	return providers
}

func resolveLegacyModelSelection(model string, providers []ProviderConfig) (string, bool) {
	if IsPoolSyntax(model) {
		return model, false
	}
	prefix, id, qualified := strings.Cut(model, "/")
	if !qualified || prefix == "" || id == "" {
		return model, false
	}
	for _, provider := range providers {
		if prefix == provider.Name {
			return model, true
		}
	}
	return "//" + model, true
}

func migrateLegacyModelSelections(data []byte, providers []ProviderConfig) ([]byte, error) {
	return migrateLegacyModelSelectionsWithPrevious(data, providers, nil)
}

func migrateLegacyModelSelectionsWithPrevious(data []byte, providers []ProviderConfig, previous *Config) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var file map[string]any
	if err := decoder.Decode(&file); err != nil {
		return nil, err
	}
	found := false
	migrateSelection := func(slot, model, prevModel string) (string, error) {
		next, qualified := resolveLegacyModelSelection(model, providers)
		if !qualified {
			return model, nil
		}
		found = true
		if previous != nil && prevModel != "" {
			prev, _ := resolveLegacyModelSelection(model, previous.Providers)
			if prev == prevModel && prev != next {
				return "", fmt.Errorf("ambiguous legacy model %q at %s after provider change (was %q, now resolves to %q); save config or update the model reference explicitly", model, slot, prev, next)
			}
		}
		return next, nil
	}
	lookupString := func(entry map[string]any, name string) string {
		for key, value := range entry {
			if strings.EqualFold(key, name) {
				if s, ok := value.(string); ok {
					return s
				}
			}
		}
		return ""
	}
	prevRepoModel := func(i int, entry map[string]any) string {
		if previous == nil {
			return ""
		}
		name := lookupString(entry, "name")
		if key := RepoKey(name); key != "" {
			for _, old := range previous.Repos {
				if RepoKey(old.Name) == key {
					return old.Model
				}
			}
			return ""
		}
		if i < len(previous.Repos) && RepoKey(previous.Repos[i].Name) == "" {
			return previous.Repos[i].Model
		}
		return ""
	}
	prevPersonModel := func(i int, entry map[string]any) string {
		if previous == nil {
			return ""
		}
		login := strings.TrimSpace(lookupString(entry, "login"))
		if login != "" {
			for _, old := range previous.People {
				if strings.EqualFold(strings.TrimSpace(old.Login), login) {
					return old.Model
				}
			}
			return ""
		}
		if i < len(previous.People) && strings.TrimSpace(previous.People[i].Login) == "" {
			return previous.People[i].Model
		}
		return ""
	}
	prevRouteModel := func(i int, entry map[string]any) string {
		if previous == nil {
			return ""
		}
		name := strings.TrimSpace(lookupString(entry, "name"))
		if name != "" {
			for _, old := range previous.Routes {
				if strings.EqualFold(strings.TrimSpace(old.Name), name) {
					return old.Model
				}
			}
			return ""
		}
		if i < len(previous.Routes) && strings.TrimSpace(previous.Routes[i].Name) == "" {
			return previous.Routes[i].Model
		}
		return ""
	}
	migrate := func(entry map[string]any, slot, prevModel string) error {
		for key, value := range entry {
			if model, ok := value.(string); ok && strings.EqualFold(key, "model") {
				next, err := migrateSelection(slot, model, prevModel)
				if err != nil {
					return err
				}
				entry[key] = next
			}
		}
		return nil
	}
	topPrevModel := ""
	if previous != nil {
		topPrevModel = previous.Model
	}
	if err := migrate(file, "model", topPrevModel); err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(file))
	for key := range file {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		value := file[key]
		switch strings.ToLower(key) {
		case "owners":
			entries, _ := value.([]any)
			for i, entry := range entries {
				object, _ := entry.(map[string]any)
				before := ""
				if previous != nil {
					if o := FindOwner(*previous, lookupString(object, "name")); o != nil {
						before = o.Model
					}
				}
				if err := migrate(object, fmt.Sprintf("owners[%d].model", i), before); err != nil {
					return nil, err
				}
			}
		case "repos":
			entries, _ := value.([]any)
			for i, entry := range entries {
				object, _ := entry.(map[string]any)
				if err := migrate(object, fmt.Sprintf("repos[%d].model", i), prevRepoModel(i, object)); err != nil {
					return nil, err
				}
			}
		case "people":
			entries, _ := value.([]any)
			for i, entry := range entries {
				object, _ := entry.(map[string]any)
				if err := migrate(object, fmt.Sprintf("people[%d].model", i), prevPersonModel(i, object)); err != nil {
					return nil, err
				}
			}
		case "routes":
			entries, _ := value.([]any)
			for i, entry := range entries {
				object, _ := entry.(map[string]any)
				if err := migrate(object, fmt.Sprintf("routes[%d].model", i), prevRouteModel(i, object)); err != nil {
					return nil, err
				}
			}
		case "models":
			models, _ := value.(map[string]any)
			oldIDs := make([]string, 0, len(models))
			for oldID := range models {
				oldIDs = append(oldIDs, oldID)
			}
			slices.Sort(oldIDs)
			for _, oldID := range oldIDs {
				previousVal := models[oldID]
				prevKey := ""
				if previous != nil {
					if prev, ok := resolveLegacyModelSelection(oldID, previous.Providers); ok {
						if _, existed := previous.Models[prev]; existed {
							prevKey = prev
						}
					}
				}
				newID, err := migrateSelection(fmt.Sprintf("models[%q]", oldID), oldID, prevKey)
				if err != nil {
					return nil, err
				}
				if newID == oldID {
					continue
				}
				current, _ := models[newID].(map[string]any)
				if current == nil {
					models[newID] = previousVal
				} else {
					legacy, _ := previousVal.(map[string]any)
					for key, value := range legacy {
						if ck, cval, ok := foldedMapKey(current, key); ok {
							if cval == nil || cval == "" {
								current[ck] = value
							}
						} else {
							current[key] = value
						}
					}
				}
				delete(models, oldID)
			}
		}
	}
	if !found {
		return nil, nil
	}
	normalizedProviders := normalizeLegacyDeepSeekProviders(providers)
	for key, value := range file {
		if !strings.EqualFold(key, "providers") {
			continue
		}
		entries, _ := value.([]any)
		for i, entry := range entries {
			if i >= len(normalizedProviders) || normalizedProviders[i].Protocol == providers[i].Protocol {
				continue
			}
			object, _ := entry.(map[string]any)
			for field := range object {
				if strings.EqualFold(field, "protocol") {
					object[field] = normalizedProviders[i].Protocol
				}
			}
		}
	}
	setFoldedMapKey(file, "model_selections_migrated", true)
	return encodeConfigData(file)
}

// IsAutoPostStop matches only the result of stopping all posting on a loaded
// config. Compare the API representation so omitted empty collections survive
// a client round trip, while explicit denials and watch.authors stay distinct.
func IsAutoPostStop(previous, next Config) bool {
	if next.AnyAutoPostEnabled() {
		return false
	}
	prevBytes, err := json.Marshal(previous)
	if err != nil {
		return false
	}
	var cloned Config
	if err := json.Unmarshal(prevBytes, &cloned); err != nil || !cloned.DisableAllAutoPost() {
		return false
	}
	want, err := json.Marshal(cloned)
	if err != nil {
		return false
	}
	got, err := json.Marshal(next)
	return err == nil && bytes.Equal(got, want)
}

func SaveConfig(cfg Config) error {
	_, err := saveConfig(cfg, "", nil, nil, false, false)
	return err
}

var (
	ErrConfigConflict = errors.New("config changed; reload before saving")
	ErrInvalidConfig  = errors.New("invalid config")
)

func SaveConfigAtRevision(cfg Config, revision string) (string, error) {
	return saveConfigAtRevision(cfg, revision, nil)
}

func saveConfigAtRevision(cfg Config, revision string, cleanup *ProviderKeyCleanup) (string, error) {
	if revision == "" {
		return "", ErrConfigConflict
	}
	previous, current, err := LoadConfigRevision()
	if current != "" && revision != current {
		return "", ErrConfigConflict
	}
	if err != nil {
		if !errors.Is(err, ErrInvalidConfig) {
			return "", err
		}
		// Structurally invalid files can be repaired with their exact revision.
		path, pathErr := ConfigPath()
		if pathErr != nil {
			return "", pathErr
		}
		raw, rawRevision, readErr := readConfigData(path)
		if readErr != nil {
			return "", readErr
		}
		if rawRevision != revision {
			return "", ErrConfigConflict
		}
		previous = Config{}
		if err := json.Unmarshal(raw, &previous); err != nil {
			// Partial decoding must not invent a provider to delete during repair.
			cleanup = nil
		}
	}
	if err := ValidateModelTransition(previous, cfg); err != nil {
		return "", err
	}
	if cleanup != nil {
		cleanup.names = RemovedProviderNames(previous, cfg)
		cleanup.check = ProviderNamesToCheck(previous, cfg)
	}
	// A partial decode during repair is never a trusted baseline for a stop.
	stopOnly := err == nil && IsAutoPostStop(previous, cfg)
	preserveRulesMigrated := false
	if stopOnly {
		if path, pathErr := ConfigPath(); pathErr == nil {
			if raw, rawRev, readErr := readConfigData(path); readErr == nil && rawRev == revision {
				var disk configOnDisk
				if json.Unmarshal(raw, &disk) == nil {
					preserveRulesMigrated = disk.RulesMigrated
				}
			}
		}
	}
	return saveConfig(cfg, revision, previous.Watch.Authors, cleanup, stopOnly, preserveRulesMigrated)
}

func readConfigData(path string) ([]byte, string, error) {
	data, err := readConfigBytes(path)
	return configReadResult(path, data, err)
}

func configReadResult(path string, data []byte, err error) ([]byte, string, error) {
	if errors.Is(err, os.ErrNotExist) {
		if info, statErr := os.Lstat(path); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			return nil, MissingConfigRevision, nil
		}
	}
	if err != nil {
		return nil, "", err
	}
	return data, configRevision(data), nil
}

func configRevision(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func saveConfig(cfg Config, revision string, previousAuthors []string, keys *ProviderKeyCleanup, stopOnly, preserveRulesMigrated bool) (string, error) {
	if issues := ConfigIssues(cfg); len(issues) > 0 && !stopOnly {
		details := make([]string, 0, len(issues))
		for _, issue := range issues {
			details = append(details, issue.Field+": "+issue.Message)
		}
		return "", fmt.Errorf("%w: %s", ErrInvalidConfig, strings.Join(details, "; "))
	}
	// Keep validated, untouched role literals on revisioned saves. New or
	// edited roles are still canonicalized, as are all roles at runtime.
	if cfg.Watch.Authors != nil && !slices.Equal(cfg.Watch.Authors, previousAuthors) {
		authors := make([]string, len(cfg.Watch.Authors))
		for i, a := range cfg.Watch.Authors {
			authors[i] = strings.ToUpper(a)
		}
		cfg.Watch.Authors = authors
	}

	cfg.Providers = normalizeLegacyDeepSeekProviders(cfg.Providers)
	if err := validateConfig(cfg); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	path, err := ConfigPath()
	if err != nil {
		return "", err
	}
	var data []byte
	if stopOnly && len(ConfigIssues(cfg)) > 0 && (cfg.Watch.Who != "" || cfg.Watch.Authors != nil) {
		// An emergency auto-post stop can preserve malformed legacy selectors
		// for repair without turning them into versioned rules as a side effect.
		rulesMigrated := (cfg.Watch.Who == "" && cfg.Watch.Authors == nil) || preserveRulesMigrated
		data, err = encodeConfigData(configOnDisk{Config: &cfg, ModelSelectionsMigrated: true, RulesMigrated: rulesMigrated})
	} else {
		data, err = encodeConfigFile(cfg)
	}
	if err != nil {
		return "", err
	}
	return writeConfigData(path, data, revision, true, keys)
}

func encodeConfigData(cfg any) ([]byte, error) {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func writeConfigData(path string, data []byte, revision string, typedOverwrite bool, keys *ProviderKeyCleanup) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		return "", err
	}
	defer lock.Unlock()
	target, info, err := configDestination(path)
	if err != nil {
		return "", err
	}
	if typedOverwrite {
		raw, current, err := readConfigData(path)
		if err != nil {
			return "", err
		}
		if revision != "" && revision != current {
			return "", ErrConfigConflict
		}
		if current != MissingConfigRevision {
			// Typed writes cannot round-trip fields from a newer or custom config.
			// Leave those bytes untouched instead of silently dropping them.
			unknown, err := UnknownConfigKeys(raw)
			if errors.Is(err, errDuplicateConfigKey) {
				return "", fmt.Errorf("%w: %w; correct config.json before saving", ErrInvalidConfig, err)
			}
			if err == nil && len(unknown) != 0 {
				const maxPaths = 5
				paths := make([]string, 0, min(len(unknown), maxPaths))
				for _, key := range unknown[:min(len(unknown), maxPaths)] {
					paths = append(paths, strconv.Quote(key.Path))
				}
				more := ""
				if len(unknown) > maxPaths {
					more = fmt.Sprintf(" (+%d more)", len(unknown)-maxPaths)
				}
				return "", fmt.Errorf("%w: refusing to overwrite unrecognized config fields %s%s; run margo config validate and correct the file, or use a version that supports these fields", ErrInvalidConfig, strings.Join(paths, ", "), more)
			}
			if err := backupLegacyConfig(path, target, raw, current); err != nil {
				return "", err
			}
			if err := verifyConfigReplacement(path, target, current); err != nil {
				return "", err
			}
		}
		// Also protect unconditional typed writes from an external edit after validation.
		revision = current
	}
	var perm *os.FileMode
	if info != nil {
		mode := configReplacementMode(info.Mode().Perm(), runtime.GOOS)
		perm = &mode
	}
	checkRevision := func() error {
		return verifyConfigReplacement(path, target, revision)
	}
	if err := WriteFileAtomic(filepath.Dir(target), "config-*.tmp", data, perm, func(tmpName string) error {
		return replaceConfigFile(tmpName, target, checkRevision)
	}); err != nil {
		return "", err
	}
	saved := configRevision(data)
	// Keep the config writer lock across cleanup so a concurrent re-add
	// cannot install a new key between the rename and the deletion.
	if keys != nil && len(keys.names) > 0 {
		keys.afterSave(path, saved)
	}
	return saved, nil
}

// CloneConfig returns a deep copy of cfg via JSON round-trip.
func CloneConfig(cfg Config) Config {
	data, err := json.Marshal(cfg)
	if err != nil {
		return cfg
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		return cfg
	}
	return out
}

// WriteFileAtomic writes data to a temp file in dir, syncs and closes it, and
// invokes replace(tmpName) to atomically move it into place. If perm != nil,
// the temp file mode is updated to *perm before syncing.
func WriteFileAtomic(dir, pattern string, data []byte, perm *os.FileMode, replace func(tmpName string) error) error {
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if perm != nil {
		if err := tmp.Chmod(*perm); err != nil {
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replace(tmpName); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// The destination can change during preparation or retry backoff, even to
// a file with the same content revision. The caller already excludes local
// readers on Windows, so do not take another lock for the revision read.
func verifyConfigReplacement(path, target, revision string) error {
	currentTarget, _, err := configDestination(path)
	if err != nil {
		return err
	}
	if currentTarget != target {
		return ErrConfigConflict
	}
	if revision == "" {
		return nil
	}
	raw, readErr := os.ReadFile(target)
	_, current, err := configReadResult(path, raw, readErr)
	if err != nil {
		return err
	}
	if revision != current {
		return ErrConfigConflict
	}
	return nil
}

func configDestination(path string) (string, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return path, info, err
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil, err
	}
	info, err = os.Stat(target)
	return target, info, err
}

func configReplacementMode(mode os.FileMode, goos string) os.FileMode {
	if goos == "windows" {
		mode |= 0o200
	}
	return mode
}

func ValidFSBackend(s string) bool {
	return s == "local" || s == "git-tree" || s == "layerfs"
}

func ValidCLIFSBackend(s string) bool {
	return ValidFSBackend(s) || s == "layerfs-strict"
}

func validateConfig(cfg Config) error {
	if err := cfg.SurveyTurns.Validate(); err != nil {
		return fmt.Errorf("survey_turns: %w", err)
	}
	if err := cfg.ReviewerTurns.Validate(); err != nil {
		return fmt.Errorf("reviewer_turns: %w", err)
	}
	if cfg.FS.Backend != "" && !ValidFSBackend(cfg.FS.Backend) {
		return fmt.Errorf("invalid fs.backend %q (must be local, git-tree, or layerfs)", cfg.FS.Backend)
	}
	for _, field := range []struct{ name, value string }{
		{"sync_timeout", cfg.FS.LayerFS.SyncTimeout},
		{"call_timeout", cfg.FS.LayerFS.CallTimeout},
	} {
		if field.value != "" {
			if d, err := time.ParseDuration(field.value); err != nil || d <= 0 {
				return fmt.Errorf("fs.layerfs.%s must be a positive duration, got %q", field.name, field.value)
			}
		}
	}
	for _, field := range []struct{ name, value string }{
		{"command", cfg.FS.LayerFS.Command},
		{"root", cfg.FS.LayerFS.Root},
		{"wsl_distro", cfg.FS.LayerFS.WSLDistro},
	} {
		if field.value != "" && (strings.TrimSpace(field.value) == "" || strings.ContainsAny(field.value, "\x00\r\n")) {
			return fmt.Errorf("invalid fs.layerfs.%s", field.name)
		}
	}
	if len(cfg.FS.LayerFS.Args) > 0 && strings.TrimSpace(cfg.FS.LayerFS.Command) == "" {
		return fmt.Errorf("fs.layerfs.args requires fs.layerfs.command")
	}
	for i, arg := range cfg.FS.LayerFS.Args {
		if strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("invalid fs.layerfs.args[%d]", i)
		}
	}
	if cfg.Language != "" && cfg.Language != "zh" && cfg.Language != "en" && cfg.Language != "ja" {
		return fmt.Errorf("invalid language %q (must be zh, ja, or en)", cfg.Language)
	}
	if cfg.Concurrency < 0 {
		return fmt.Errorf("invalid concurrency %d", cfg.Concurrency)
	}
	if cfg.WorkerConcurrency < 0 {
		return fmt.Errorf("invalid worker_concurrency %d", cfg.WorkerConcurrency)
	}
	if cfg.ProcessPriority != "" && cfg.ProcessPriority != "low" && cfg.ProcessPriority != "normal" {
		return fmt.Errorf("invalid process_priority %q (must be low or normal)", cfg.ProcessPriority)
	}
	if cfg.Effort != "" && cfg.Effort != "low" && cfg.Effort != "medium" && cfg.Effort != "high" {
		return fmt.Errorf("invalid effort %q (must be low, medium, or high)", cfg.Effort)
	}
	if cfg.Plan != "" && cfg.Plan != "survey" && cfg.Plan != "groups" {
		return fmt.Errorf("invalid plan %q (must be survey or groups)", cfg.Plan)
	}
	if !ValidIntensity(cfg.Intensity) {
		return fmt.Errorf("invalid intensity %q (must be light, medium, or heavy)", cfg.Intensity)
	}
	seenOwners := make(map[string]bool)
	for i, o := range cfg.Owners {
		if !ValidOwner(o.Name) {
			return fmt.Errorf("owners[%d].name: invalid GitHub owner %q", i, o.Name)
		}
		key := RepoKey(o.Name)
		if seenOwners[key] {
			return fmt.Errorf("owners[%d].name: duplicate owner %q", i, o.Name)
		}
		seenOwners[key] = true
		if err := validateReviewFields(o.review(), fmt.Sprintf("owners[%d]", i)); err != nil {
			return err
		}
	}
	for i, repo := range cfg.Repos {
		name := strings.TrimSpace(repo.Name)
		rawMode := strings.ToLower(strings.TrimSpace(repo.WatchMode))
		if rawMode != "" && rawMode != RepoWatchInclude && rawMode != RepoWatchExclude {
			return fmt.Errorf("repo %q has invalid watch_mode %q (must be include or exclude)", repo.Name, repo.WatchMode)
		}
		if repo.Watch && rawMode == RepoWatchExclude {
			return fmt.Errorf("repo %q cannot set watch=true with watch_mode=%q", repo.Name, rawMode)
		}
		if rawMode == RepoWatchInclude || rawMode == RepoWatchExclude || repo.Watch {
			owner, rname, ok := strings.Cut(name, "/")
			if !ok || owner == "" || rname == "" || strings.Contains(rname, "/") {
				return fmt.Errorf("watched repo %q must use owner/repo format", repo.Name)
			}
		}
		if err := validateReviewFields(repo, fmt.Sprintf("repos[%d]", i)); err != nil {
			return err
		}
		if name == "" && (repo.TokensPerDay > 0 || repo.AutoPost != nil) {
			return fmt.Errorf("repos[%d]: tokens_per_day and auto_post require a GitHub owner/repo name", i)
		}
		if repo.AutoReview != nil && !ValidRepoName(name) {
			return fmt.Errorf("repos[%d].auto_review requires a GitHub owner/repo name", i)
		}
	}
	if err := validateGeneratedGlobs(cfg.GeneratedGlobs, "generated_globs"); err != nil {
		return err
	}
	if cfg.IdleTimeout != "" {
		if d, err := time.ParseDuration(cfg.IdleTimeout); err != nil || d < 0 {
			return fmt.Errorf("invalid idle_timeout %q", cfg.IdleTimeout)
		}
	}
	for model, settings := range cfg.Models {
		switch settings.Protocol {
		case "", ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic:
		default:
			return fmt.Errorf("models[%q]: unsupported protocol %q (use %s, %s, or %s)", model, settings.Protocol, ProtocolOpenAIChat, ProtocolOpenAIResponses, ProtocolAnthropic)
		}
		if settings.Effort != "" && settings.Effort != "low" && settings.Effort != "medium" && settings.Effort != "high" {
			return fmt.Errorf("models[%q]: invalid effort %q (must be low, medium, or high)", model, settings.Effort)
		}
		if _, err := parseRunDuration(settings.IdleTimeout, fmt.Sprintf("models[%q].idle_timeout", model)); err != nil {
			return err
		}
		if settings.MaxPRConcurrency < 0 {
			return fmt.Errorf("models[%q]: max_pr_concurrency must not be negative", model)
		}
		if settings.MaxConcurrency < 0 {
			return fmt.Errorf("models[%q]: max_concurrency must not be negative", model)
		}
		if settings.ContextWindow < 0 {
			return fmt.Errorf("models[%q]: context_window must not be negative", model)
		}
		if settings.MaxOutput < 0 {
			return fmt.Errorf("models[%q]: max_output must not be negative", model)
		}
		if IsPoolSyntax(model) && (settings.Protocol != "" || settings.MaxPRConcurrency != 0 || settings.MaxConcurrency != 0 || settings.ContextWindow != 0 || settings.MaxOutput != 0) {
			return fmt.Errorf("models[%q]: protocol, max_pr_concurrency, max_concurrency, context_window, and max_output apply to concrete models, not @pool references", model)
		}
	}
	if cfg.Timeout != "" {
		if d, err := time.ParseDuration(cfg.Timeout); err != nil || d < 0 {
			return fmt.Errorf("invalid timeout %q", cfg.Timeout)
		}
	}
	if cfg.MaxLines < 0 {
		return fmt.Errorf("invalid max_lines %d", cfg.MaxLines)
	}
	if err := validateInlineMinSeverity(cfg.InlineMinSeverity, "inline_min_severity"); err != nil {
		return err
	}
	if err := ValidatePools(cfg.Pools); err != nil {
		return err
	}
	if err := validatePoolMemberUniqueness(cfg); err != nil {
		return err
	}
	if err := ValidateRoutes(cfg.Routes, cfg.Pools); err != nil {
		return err
	}
	if _, err := ResolveWatch(cfg); err != nil {
		return err
	}
	return ValidateProviders(cfg.Providers)
}

func validateGeneratedGlobs(globs []string, field string) error {
	for i, raw := range globs {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			return fmt.Errorf("%s[%d]: glob pattern must not be empty", field, i)
		}
		norm := strings.TrimPrefix(pathpkg.Clean(filepath.ToSlash(pat)), "./")
		norm = strings.TrimPrefix(norm, "/")
		for _, seg := range strings.Split(norm, "/") {
			if seg == "**" {
				continue
			}
			if _, err := pathpkg.Match(seg, ""); err != nil {
				return fmt.Errorf("%s[%d]: invalid glob pattern %q: %w", field, i, raw, err)
			}
		}
	}
	return nil
}

type DoctorResult struct {
	Provider  string    `json:"provider"`
	Model     string    `json:"model"`
	Protocol  string    `json:"protocol"`
	SystemOK  bool      `json:"system_ok"`
	ToolsOK   bool      `json:"tools_ok"`
	CacheOK   bool      `json:"cache_ok"`
	Error     string    `json:"error,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

type DoctorState struct {
	Results []DoctorResult `json:"results"`
}

func doctorPath() (string, error) {
	state, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "doctor.json"), nil
}

func LoadDoctorState() (DoctorState, error) {
	var st DoctorState
	path, err := doctorPath()
	if err != nil {
		return st, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return DoctorState{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return st, nil
}

func SaveDoctorState(st DoctorState) error {
	path, err := doctorPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o600)
}

func FindDoctorResult(st DoctorState, provider, model, protocol string, maxAge time.Duration) (DoctorResult, bool) {
	for i := len(st.Results) - 1; i >= 0; i-- {
		r := st.Results[i]
		if r.Provider == provider && r.Model == model && r.Protocol == protocol && time.Since(r.CheckedAt) <= maxAge {
			return r, true
		}
	}
	return DoctorResult{}, false
}

func UpsertDoctorResult(st *DoctorState, r DoctorResult) {
	for i := range st.Results {
		if st.Results[i].Provider == r.Provider && st.Results[i].Model == r.Model && st.Results[i].Protocol == r.Protocol {
			st.Results[i] = r
			return
		}
	}
	st.Results = append(st.Results, r)
}
