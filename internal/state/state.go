// Package state is the file-based durable store of the margo runtime. It
// keeps only what cannot be re-derived: one JSON document per pull request,
// an append-only attempt log sharded by month, small settings and a
// discardable watch cache.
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

	"github.com/klarkxy/margo/internal/store"
)

const FormatVersion = 1

var (
	ErrUnsupportedFormat = errors.New("unsupported state format")
	ErrUnknownLayout     = errors.New("state directory has no format.json but is not empty")
)

// PRKey identifies one pull request; owner and repo are always lowercase.
type PRKey struct {
	Owner  string
	Repo   string
	Number int
}

func NewPRKey(owner, repo string, number int) PRKey {
	return PRKey{Owner: strings.ToLower(owner), Repo: strings.ToLower(repo), Number: number}
}

// ValidatePRKey checks that k has non-empty lowercase Owner and Repo, a
// positive Number, and no path-separator, delimiter, control, whitespace, or
// Windows-illegal characters.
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

// MarshalText encodes PR keys in their canonical owner/repo#number form for
// API JSON. Persistent PR documents do not encode Key directly.
func (k PRKey) MarshalText() ([]byte, error) {
	return []byte(k.String()), nil
}

// UnmarshalText accepts the canonical owner/repo#number form.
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

// fileName is the flat, lowercase, collision-free file name of the PR
// document inside prs/. GitHub owner and repo names never contain '~', and
// the flat name sidesteps Windows reserved directory names.
func (k PRKey) fileName() string {
	return k.Owner + "~" + k.Repo + "~" + strconv.Itoa(k.Number) + ".json"
}

// ReviewParams mirrors the legacy jobs.request JSON exactly.
type ReviewParams struct {
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Plan      string `json:"plan,omitempty"`
	Timeout   string `json:"timeout,omitempty"`
	Full      bool   `json:"full,omitempty"`
	Intensity string `json:"intensity,omitempty"`
}

type Request struct {
	ID          string       `json:"id,omitempty"`
	Params      ReviewParams `json:"params"`
	RequestedAt time.Time    `json:"requested_at"`
	Via         string       `json:"via"` // api|cli|tray|legacy
}

// FindingEntry carries the two pr_findings columns store.PRFinding lacks.
type FindingEntry struct {
	store.PRFinding
	UpdatedAt    time.Time `json:"updated_at"`
	LastReviewID int64     `json:"last_review_id,omitempty"`
}

type PRDoc struct {
	Key      PRKey          `json:"-"`
	Repo     string         `json:"repo"` // Key.FullName()
	Number   int            `json:"number"`
	Tracked  bool           `json:"tracked,omitempty"`
	Request  *Request       `json:"request,omitempty"`
	Drafts   []store.Draft  `json:"drafts"`   // sorted by CreatedAt asc, then ID
	Findings []FindingEntry `json:"findings"` // sorted by Finding.ID
}

// Usage is the durable token/accounting footprint of one attempt.
type Usage struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
	Reasoning     int `json:"reasoning"`
}

// Perf is the durable local-resource footprint of one attempt.
type Perf struct {
	Subprocs     int64   `json:"subprocs"`
	SubprocCPUMs int64   `json:"subproc_cpu_ms"`
	PeakSubprocs int64   `json:"peak_subprocs"`
	ToolCalls    int64   `json:"tool_calls"`
	ToolMs       int64   `json:"tool_ms"`
	Samples      int     `json:"samples"`
	SysCPUSum    float64 `json:"sys_cpu_sum"`
	SysCPUPeak   float64 `json:"sys_cpu_peak"`
	MargoCPUPeak float64 `json:"margo_cpu_peak"`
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
	EvStarted   = "started"
	EvFinished  = "finished"
	EvPublished = "published"
)

// Publication is the outcome of one publish attempt of a draft.
type Publication struct {
	Status   string   `json:"status"` // posted|failed|skipped
	ReviewID int64    `json:"review_id,omitempty"`
	HTMLURL  string   `json:"html_url,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

const (
	OutcomeSucceeded   = "succeeded"
	OutcomeFailed      = "failed"
	OutcomeSuperseded  = "superseded"
	OutcomeStopped     = "stopped"
	OutcomeInterrupted = "interrupted"
	OutcomeTimedOut    = "timed_out"
)

type AttemptEvent struct {
	Ev string    `json:"ev"`
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// started
	PR        string        `json:"pr,omitempty"`
	Head      string        `json:"head,omitempty"`
	Gen       uint64        `json:"gen,omitempty"`
	Trigger   string        `json:"trigger,omitempty"` // watch|manual|retry
	Retry     int           `json:"retry,omitempty"`
	RequestID string        `json:"request_id,omitempty"`
	Params    *ReviewParams `json:"params,omitempty"`
	// finished
	Outcome      string           `json:"outcome,omitempty"`
	UserCanceled bool             `json:"user_canceled,omitempty"`
	ErrorClass   string           `json:"error_class,omitempty"`
	Error        string           `json:"error,omitempty"`
	Stage        string           `json:"stage,omitempty"`
	Stages       map[string]int64 `json:"stages,omitempty"`
	Model        string           `json:"model,omitempty"`
	ModelSource  string           `json:"model_source,omitempty"`
	DraftID      string           `json:"draft,omitempty"`
	LogDir       string           `json:"log_dir,omitempty"`
	Usage        *Usage           `json:"usage,omitempty"`
	Perf         *Perf            `json:"perf,omitempty"`
	Legacy       *Legacy          `json:"legacy,omitempty"`
	// published
	Publish *Publication `json:"publish,omitempty"`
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

// Store is a durable state directory. All methods are goroutine-safe.
type Store struct {
	dir string
	mu  sync.Mutex
}

// Open creates or validates the state directory layout. An empty directory
// is initialized with format.json; a directory with prs/ or attempts/ but no
// format.json is rejected as an unknown layout.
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

// removeTempFiles deletes regular files left behind by interrupted atomic
// writes: entries in the state directory and in prs/ whose names start with
// "." and end with ".tmp", matching the writeFileAtomic temp pattern.
// Removal errors are ignored.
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

// WriteFileAtomic writes data as the named file inside the state directory
// atomically. It exists for one-off provenance files such as
// legacy-import.json.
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

// SavePR atomically writes one PR document. The document key must be
// lowercase and agree with the repo and number fields.
func (s *Store) SavePR(doc PRDoc) error {
	if err := validatePRDoc(doc); err != nil {
		return err
	}
	// Never write null slices; doc is a copy, so the caller is not mutated.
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
	dir := filepath.Join(s.dir, "prs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(dir, doc.Key.fileName(), data)
}

// LoadPR reads one PR document; the second return value is false when no
// document exists for the key.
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

// LoadPRs reads every PR document. Any unparsable or misnamed file is a
// hard error: durable data corruption must be loud.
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

// LoadSettings reads settings.json; a missing file yields the zero value.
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

// LoadWatchCache reads watch-cache.json; a missing file yields the zero
// value.
func (s *Store) LoadWatchCache() (WatchCache, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadWatchCacheLocked()
}

// loadWatchCacheLocked reads watch-cache.json; the caller holds s.mu.
// Because watch-cache.json is a discardable cache, corrupt JSON is removed
// and treated as an empty cache so callers recover cleanly.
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

// saveWatchCacheLocked writes watch-cache.json atomically; the caller holds
// s.mu.
func (s *Store) saveWatchCacheLocked(cache WatchCache) error {
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.dir, "watch-cache.json", append(data, '\n'))
}
