package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

const FormatVersion = 1

var (
	ErrUnsupportedFormat = errors.New("unsupported state format")
	ErrUnknownLayout     = errors.New("state directory has no format.json but is not empty")
)

type PRKey struct {
	Owner  string
	Repo   string
	Number int
}

func NewPRKey(owner, repo string, number int) PRKey {
	return PRKey{Owner: strings.ToLower(owner), Repo: strings.ToLower(repo), Number: number}
}

func ValidatePRKey(k PRKey) error {
	if err := validatePRSegment("owner", k.Owner); err != nil {
		return err
	}
	if err := validatePRSegment("repo", k.Repo); err != nil {
		return err
	}
	if k.Number <= 0 {
		return fmt.Errorf("invalid PR key %s: number must be positive", k)
	}
	return nil
}

func validatePRSegment(field, s string) error {
	if s == "" {
		return fmt.Errorf("invalid PR key: %s is empty", field)
	}
	if s != strings.ToLower(s) {
		return fmt.Errorf("invalid PR key: %s %q is not lowercase", field, s)
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return fmt.Errorf("invalid PR key: %s %q contains invalid path segment", field, s)
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune(`~/\<>:"|?*`, r) {
			return fmt.Errorf("invalid PR key: %s %q contains invalid character %q", field, s, r)
		}
	}
	return nil
}

func ParsePRKey(s string) (PRKey, error) {
	owner, rest, ok := strings.Cut(s, "/")
	if !ok || owner == "" {
		return PRKey{}, fmt.Errorf("invalid PR key %q: want owner/repo#number", s)
	}
	repo, numberText, ok := strings.Cut(rest, "#")
	if !ok || repo == "" || strings.Contains(repo, "/") {
		return PRKey{}, fmt.Errorf("invalid PR key %q: want owner/repo#number", s)
	}
	number, err := strconv.Atoi(numberText)
	if err != nil || number <= 0 {
		return PRKey{}, fmt.Errorf("invalid PR key %q: bad number", s)
	}
	key := NewPRKey(owner, repo, number)
	if err := ValidatePRKey(key); err != nil {
		return PRKey{}, fmt.Errorf("invalid PR key %q: %w", s, err)
	}
	return key, nil
}

func (k PRKey) String() string {
	return k.Owner + "/" + k.Repo + "#" + strconv.Itoa(k.Number)
}

func (k PRKey) MarshalText() ([]byte, error) {
	return []byte(k.String()), nil
}

func (k *PRKey) UnmarshalText(text []byte) error {
	key, err := ParsePRKey(string(text))
	if err != nil {
		return err
	}
	*k = key
	return nil
}

func (k PRKey) FullName() string {
	return k.Owner + "/" + k.Repo
}

// GitHub owner and repo names never contain '~', and a flat file name avoids
// Windows reserved directory names.
func (k PRKey) fileName() string {
	return k.Owner + "~" + k.Repo + "~" + strconv.Itoa(k.Number) + ".json"
}

type ReviewParams struct {
	FollowAutoPost bool   `json:"follow_auto_post,omitempty"` // A queued CLI review may follow the normal watch publication policy.
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	Plan           string `json:"plan,omitempty"`
	Timeout        string `json:"timeout,omitempty"`
	Full           bool   `json:"full,omitempty"`
	Fresh          bool   `json:"fresh,omitempty"`
	Intensity      string `json:"intensity,omitempty"`
	FSBackend      string `json:"fs_backend,omitempty"`
}

type Request struct {
	Account         string       `json:"account,omitempty"` // CLI identity at admission or first discovery.
	AwaitingAccount bool         `json:"awaiting_account,omitempty"`
	RetryAttemptID  string       `json:"retry_attempt_id,omitempty"`
	RetryAccount    string       `json:"retry_account,omitempty"`
	BatchAccount    string       `json:"batch_account,omitempty"`
	BatchAttemptID  string       `json:"batch_attempt_id,omitempty"`
	Head            string       `json:"head,omitempty"`
	ID              string       `json:"id,omitempty"`
	Params          ReviewParams `json:"params"`
	RequestedAt     time.Time    `json:"requested_at"`
	Via             string       `json:"via"`
}

func (r *Request) ReviewAccount() string {
	if r.RetryAccount != "" {
		return r.RetryAccount
	}
	return r.Account
}

type FindingEntry struct {
	store.PRFinding
	UpdatedAt    time.Time     `json:"updated_at"`
	LastReviewID int64         `json:"last_review_id,omitempty"`
	Recheck      *recheckState `json:"recheck,omitempty"`
}

type PRDoc struct {
	CanceledHead           string                  `json:"canceled_head,omitempty"`
	CoveredHeads           []string                `json:"covered_heads,omitempty"`
	Key                    PRKey                   `json:"-"`
	Repo                   string                  `json:"repo"`
	Number                 int                     `json:"number"`
	Tracked                bool                    `json:"tracked,omitempty"`
	Request                *Request                `json:"request,omitempty"`
	Drafts                 []store.Draft           `json:"drafts"`
	Findings               []FindingEntry          `json:"findings"`
	PendingAttemptFinishes map[string]AttemptEvent `json:"pending_attempt_finishes,omitempty"`
}

type Usage struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
	Reasoning     int `json:"reasoning"`
}

func (u Usage) Total() int64 {
	return int64(u.UncachedInput) + int64(u.CacheRead) + int64(u.CacheWrite) + int64(u.Output)
}

type Perf struct {
	FS           *perf.Filesystem `json:"fs,omitempty"`
	Subprocs     int64            `json:"subprocs"`
	SubprocCPUMs int64            `json:"subproc_cpu_ms"`
	PeakSubprocs int64            `json:"peak_subprocs"`
	ToolCalls    int64            `json:"tool_calls"`
	ToolMs       int64            `json:"tool_ms"`
	Samples      int              `json:"samples"`
	SysCPUSum    float64          `json:"sys_cpu_sum"`
	SysCPUPeak   float64          `json:"sys_cpu_peak"`
	MargoCPUPeak float64          `json:"margo_cpu_peak"`
}

type Legacy struct {
	JobID           int64     `json:"job_id"`
	Kind            string    `json:"kind"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
	TimesUnreliable bool      `json:"times_unreliable,omitempty"`
	PublishStatus   string    `json:"publish_status,omitempty"`
	PublishError    string    `json:"publish_error,omitempty"`
	PublishWarnings []string  `json:"publish_warnings,omitempty"`
}

const (
	EvPreflightFailed = "preflight_failed"
	EvStarted         = "started"
	EvFinished        = "finished"
	EvPublished       = "published"
)

type Publication struct {
	RetryAt time.Time `json:"retry_at,omitzero"`
	Status  string    `json:"status"`
	// Reason carries the policy.Reason code (or an engine-side code) that
	// decided a deferred or skipped automatic publication.
	Reason   string   `json:"reason,omitempty"`
	ReviewID int64    `json:"review_id,omitempty"`
	HTMLURL  string   `json:"html_url,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Account is the GitHub login that produced the draft. A deferred
	// publication may only resume under the same account.
	Account string `json:"account,omitempty"`
	// Reconcile marks a failed publication whose write result is unknown and
	// whose publish intent is still on the draft.
	Reconcile bool `json:"reconcile,omitempty"`
}

const (
	OutcomeSucceeded   = "succeeded"
	OutcomeFailed      = "failed"
	OutcomeSuperseded  = "superseded"
	OutcomeStopped     = "stopped"
	OutcomeInterrupted = "interrupted"
	OutcomeTimedOut    = "timed_out"
)

type EndpointRetryDeadline struct {
	Model      string    `json:"model"`
	TargetHash string    `json:"target_hash,omitempty"`
	NotBefore  time.Time `json:"not_before,omitzero"`
	ErrorClass string    `json:"error_class,omitempty"`
}

// RetryScope attributes retry deadlines to specific model endpoints vs PR/shared
// constraints so switching a PR to a healthy model does not inherit another
// model's endpoint-specific cooldown while preserving shared/PR limits.
type RetryScope struct {
	Kind        string                  `json:"kind,omitempty"`
	PRNotBefore time.Time               `json:"pr_not_before,omitzero"`
	Endpoints   []EndpointRetryDeadline `json:"endpoints,omitempty"`
}

type AttemptEvent struct {
	Login          string           `json:"login,omitempty"`
	Ev             string           `json:"ev"`
	ID             string           `json:"id"`
	At             time.Time        `json:"at"`
	PR             string           `json:"pr,omitempty"`
	Head           string           `json:"head,omitempty"`
	Gen            uint64           `json:"gen,omitempty"`
	Trigger        string           `json:"trigger,omitempty"`
	Retry          int              `json:"retry,omitempty"`
	RetryNotBefore time.Time        `json:"retry_not_before,omitzero"`
	RetryScope     *RetryScope      `json:"retry_scope,omitempty"`
	JobTimeout     time.Duration    `json:"job_timeout_ns,omitempty"`
	RequestID      string           `json:"request_id,omitempty"`
	Params         *ReviewParams    `json:"params,omitempty"`
	Outcome        string           `json:"outcome,omitempty"`
	UserCanceled   bool             `json:"user_canceled,omitempty"`
	FreshPending   bool             `json:"fresh_pending,omitempty"`
	ErrorClass     string           `json:"error_class,omitempty"`
	Error          string           `json:"error,omitempty"`
	Stage          string           `json:"stage,omitempty"`
	Stages         map[string]int64 `json:"stages,omitempty"`
	Model          string           `json:"model,omitempty"`
	ModelSource    string           `json:"model_source,omitempty"`
	DraftID        string           `json:"draft,omitempty"`
	LogDir         string           `json:"log_dir,omitempty"`
	Usage          *Usage           `json:"usage,omitempty"`
	Perf           *Perf            `json:"perf,omitempty"`
	Legacy         *Legacy          `json:"legacy,omitempty"`
	Publish        *Publication     `json:"publish,omitempty"`
}

type Settings struct {
	Paused bool `json:"paused"`
}

type WatchCache struct {
	OwnerWatch map[string]store.OwnerWatchSnapshot `json:"owner_watch,omitempty"`
}

type LoadReport struct {
	Files    int
	Duration time.Duration
}

type SkippedLine struct {
	File   string
	Line   int
	Reason string
}

type ScanReport struct {
	Files    int
	Events   int
	Skipped  []SkippedLine
	Duration time.Duration
}

type Store struct {
	dir      string
	mu       sync.Mutex
	onSavePR func() // optional test hook invoked inside SavePR while holding mu
}

// ReadPRFacts reads tracked and posted top-level draft facts for one PR directly
// from disk without creating directories, mutating state, or deleting temp files.
func ReadPRFacts(dir string, key PRKey) (tracked, hasPostedDraft bool, err error) {
	if err := ValidatePRKey(key); err != nil {
		return false, false, err
	}
	name := key.fileName()
	data, err := os.ReadFile(filepath.Join(dir, "prs", name))
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	doc, err := decodePRDoc(data, name)
	if err != nil {
		return false, false, err
	}
	for i := range doc.Drafts {
		normalizeBookDraftStatus(&doc.Drafts[i])
		d := doc.Drafts[i]
		if d.Reply == nil && (d.Status == store.DraftPosted || d.Posted != nil) {
			hasPostedDraft = true
			break
		}
	}
	return doc.Tracked, hasPostedDraft, nil
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	formatPath := filepath.Join(dir, "format.json")
	data, err := os.ReadFile(formatPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		for _, sub := range []string{"prs", "attempts"} {
			if _, statErr := os.Stat(filepath.Join(dir, sub)); statErr == nil {
				return nil, fmt.Errorf("%w: %s exists without format.json", ErrUnknownLayout, filepath.Join(dir, sub))
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, statErr
			}
		}
		if err := s.writeFormat(); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		var format struct {
			Format int `json:"format"`
		}
		if err := json.Unmarshal(data, &format); err != nil {
			return nil, fmt.Errorf("parse %s: %w", formatPath, err)
		}
		if format.Format != FormatVersion {
			return nil, fmt.Errorf("%w: %s is format %d, want %d", ErrUnsupportedFormat, formatPath, format.Format, FormatVersion)
		}
	}
	s.removeTempFiles()
	return s, nil
}

func (s *Store) removeTempFiles() {
	for _, dir := range []string{s.dir, filepath.Join(s.dir, "prs")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".tmp") {
				continue
			}
			if info, err := entry.Info(); err != nil || !info.Mode().IsRegular() {
				continue
			}
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func (s *Store) writeFormat() error {
	data, err := json.MarshalIndent(map[string]int{"format": FormatVersion}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.dir, "format.json", append(data, '\n'))
}

func (s *Store) Dir() string {
	return s.dir
}

func validateStoreFileName(name string) error {
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) ||
		strings.Contains(name, "..") ||
		filepath.Base(name) != name {
		return fmt.Errorf("invalid state file name %q", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"|?*`, r) {
			return fmt.Errorf("invalid state file name %q", name)
		}
	}
	return nil
}

// ReadFile shares WriteFileAtomic's lock so a Windows reader cannot race a replacement.
func (s *Store) ReadFile(name string) ([]byte, error) {
	if err := validateStoreFileName(name); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return os.ReadFile(filepath.Join(s.dir, name))
}

func (s *Store) WriteFileAtomic(name string, data []byte) error {
	if err := validateStoreFileName(name); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeFileAtomic(s.dir, name, data)
}

func validatePRDoc(doc PRDoc) error {
	if err := ValidatePRKey(doc.Key); err != nil {
		return err
	}
	if doc.Repo != doc.Key.FullName() {
		return fmt.Errorf("PR doc repo %q does not match key %s", doc.Repo, doc.Key)
	}
	if doc.Number != doc.Key.Number {
		return fmt.Errorf("PR doc number %d does not match key %s", doc.Number, doc.Key)
	}
	return nil
}

func decodePRDoc(data []byte, name string) (PRDoc, error) {
	var doc PRDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return PRDoc{}, fmt.Errorf("parse %s: %w", name, err)
	}
	owner, repo, ok := strings.Cut(doc.Repo, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return PRDoc{}, fmt.Errorf("parse %s: invalid repo %q", name, doc.Repo)
	}
	if doc.Number <= 0 {
		return PRDoc{}, fmt.Errorf("parse %s: invalid number %d", name, doc.Number)
	}
	doc.Key = NewPRKey(owner, repo, doc.Number)
	if err := ValidatePRKey(doc.Key); err != nil {
		return PRDoc{}, fmt.Errorf("parse %s: %w", name, err)
	}
	if doc.Repo != doc.Key.FullName() {
		return PRDoc{}, fmt.Errorf("parse %s: repo %q does not match key %s", name, doc.Repo, doc.Key)
	}
	if fileName := doc.Key.fileName(); fileName != name {
		return PRDoc{}, fmt.Errorf("parse %s: content key %s belongs in %s", name, doc.Key, fileName)
	}
	return doc, nil
}

func (s *Store) SavePR(doc PRDoc) error {
	if err := validatePRDoc(doc); err != nil {
		return err
	}
	if doc.Drafts == nil {
		doc.Drafts = []store.Draft{}
	}
	if doc.Findings == nil {
		doc.Findings = []FindingEntry{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onSavePR != nil {
		s.onSavePR()
	}
	dir := filepath.Join(s.dir, "prs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(dir, doc.Key.fileName(), data)
}

func (s *Store) LoadPR(k PRKey) (PRDoc, bool, error) {
	if err := ValidatePRKey(k); err != nil {
		return PRDoc{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := k.fileName()
	data, err := os.ReadFile(filepath.Join(s.dir, "prs", name))
	if errors.Is(err, os.ErrNotExist) {
		return PRDoc{}, false, nil
	}
	if err != nil {
		return PRDoc{}, false, err
	}
	doc, err := decodePRDoc(data, name)
	if err != nil {
		return PRDoc{}, false, err
	}
	if doc.Key != k {
		return PRDoc{}, false, fmt.Errorf("parse %s: content key %s does not match %s", name, doc.Key, k)
	}
	return doc, true, nil
}

func (s *Store) LoadPRs() ([]PRDoc, LoadReport, error) {
	start := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var report LoadReport
	dir := filepath.Join(s.dir, "prs")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		report.Duration = time.Since(start)
		return nil, report, nil
	}
	if err != nil {
		return nil, report, err
	}
	var docs []PRDoc
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, report, err
		}
		doc, err := decodePRDoc(data, name)
		if err != nil {
			return nil, report, err
		}
		docs = append(docs, doc)
	}
	sort.Slice(docs, func(i, j int) bool {
		if docs[i].Repo != docs[j].Repo {
			return docs[i].Repo < docs[j].Repo
		}
		return docs[i].Number < docs[j].Number
	})
	report.Files = len(docs)
	report.Duration = time.Since(start)
	return docs, report, nil
}

func (s *Store) LoadSettings() (Settings, error) {
	var settings Settings
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(filepath.Join(s.dir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return settings, fmt.Errorf("parse settings.json: %w", err)
	}
	return settings, nil
}

func (s *Store) SaveSettings(settings Settings) error {
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return writeFileAtomic(s.dir, "settings.json", append(data, '\n'))
}

func (s *Store) LoadWatchCache() (WatchCache, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadWatchCacheLocked()
}

func (s *Store) loadWatchCacheLocked() (WatchCache, error) {
	var cache WatchCache
	path := filepath.Join(s.dir, "watch-cache.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cache, nil
	}
	if err != nil {
		return cache, err
	}
	if err := json.Unmarshal(data, &cache); err != nil {
		_ = os.Remove(path)
		return WatchCache{}, nil
	}
	return cache, nil
}

func (s *Store) SaveWatchCache(cache WatchCache) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveWatchCacheLocked(cache)
}

func (s *Store) saveWatchCacheLocked(cache WatchCache) error {
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.dir, "watch-cache.json", append(data, '\n'))
}
