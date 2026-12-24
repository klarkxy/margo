package review

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// ManifestSchemaVersion identifies the machine-readable coverage manifest contract.
const ManifestSchemaVersion = "margo.coverage-manifest/v1"

const sensitivePathExclusionReason = diff.ExclusionReason("sensitive path")

// FileItem is one file entry in a coverage partition.
type FileItem struct {
	Path           string             `json:"path"`
	OldPath        string             `json:"old_path,omitempty"`
	Classification store.FailureClass `json:"classification,omitempty"`
	Reason         string             `json:"reason,omitempty"`
}

// DirectionItem is one planned direction entry in survey mode.
type DirectionItem struct {
	ID             string             `json:"id"`
	Label          string             `json:"label"`
	Classification store.FailureClass `json:"classification,omitempty"`
	Reason         string             `json:"reason,omitempty"`
}

// ExcludedItem is a non-sensitive changed file excluded prior to dispatch.
type ExcludedItem struct {
	Path   string               `json:"path"`
	Reason diff.ExclusionReason `json:"reason"`
}

// ManifestCoverage holds the sealed file denominator, its four disjoint terminal
// partitions (completed, reused, failed, skipped), non-sensitive pre-dispatch
// exclusions, and optional survey-mode direction partitions.
type ManifestCoverage struct {
	Selected            []FileItem      `json:"selected"`
	Completed           []FileItem      `json:"completed"`
	Reused              []FileItem      `json:"reused"`
	Failed              []FileItem      `json:"failed"`
	Skipped             []FileItem      `json:"skipped"`
	Excluded            []ExcludedItem  `json:"excluded"`
	Directions          []DirectionItem `json:"directions,omitempty"`
	CompletedDirections []DirectionItem `json:"completed_directions,omitempty"`
	ReusedDirections    []DirectionItem `json:"reused_directions,omitempty"`
	FailedDirections    []DirectionItem `json:"failed_directions,omitempty"`
}

// CoverageManifest is the immutable, finalized coverage record for one review run.
type CoverageManifest struct {
	SchemaVersion string               `json:"schema_version"`
	Mode          string               `json:"mode"`
	Status        store.CoverageStatus `json:"status"`
	Coverage      ManifestCoverage     `json:"coverage"`
	RunFailure    *store.RunFailure    `json:"run_failure,omitempty"`
	ElapsedMS     int64                `json:"elapsed_ms"`
}

type itemState string

const (
	itemPending   itemState = "pending"
	itemCompleted itemState = "completed"
	itemReused    itemState = "reused"
	itemFailed    itemState = "failed"
	itemSkipped   itemState = "skipped"
)

type builderFile struct {
	item  FileItem
	state itemState
}

type builderDirection struct {
	item  DirectionItem
	state itemState
}

type pendingFailureCause struct {
	Classification store.FailureClass
	Reason         string
}

var (
	errNilManifest           = errors.New("manifest: operation on nil builder")
	errManifestFrozen        = errors.New("manifest: builder already finalized")
	errManifestSealed        = errors.New("manifest: selected set already sealed")
	errManifestDirsSealed    = errors.New("manifest: direction set already sealed")
	errManifestEmptyPath     = errors.New("manifest: empty file path")
	errManifestEmptyDirID    = errors.New("manifest: empty direction id")
	errManifestSensitivePath = errors.New("manifest: sensitive path cannot be selected")
)

// ManifestBuilder accumulates per-file and per-direction coverage for one run
// and freezes it into an immutable CoverageManifest at Finalize.
//
// Lifecycle boundaries:
//   - SealSelected closes the selected file denominator before any parallel
//     reviewer or survey goroutine starts, so partial failures can never
//     silently shrink the denominator.
//   - SealDirections closes the planned direction denominator in survey mode
//     before dispatching parallel direction reviewers.
//   - Finalize sweeps any undecided items into failed using the recorded
//     run_failure or pending failure cause (or unknown), validates partition
//     invariants, computes the coverage status, and freezes the builder.
type ManifestBuilder struct {
	mu               sync.Mutex
	mode             string
	files            map[string]*builderFile
	excluded         map[string]ExcludedItem
	directions       map[string]*builderDirection
	sensitive        map[string]bool
	runFailure       *store.RunFailure
	pendingFailure   *pendingFailureCause
	sealed           bool
	directionsSealed bool
	frozen           bool
	result           *CoverageManifest
}

// NewManifestBuilder creates a coverage manifest builder for a review run.
func NewManifestBuilder(mode string) *ManifestBuilder {
	return &ManifestBuilder{
		mode:       strings.TrimSpace(mode),
		files:      make(map[string]*builderFile),
		excluded:   make(map[string]ExcludedItem),
		directions: make(map[string]*builderDirection),
		sensitive:  make(map[string]bool),
	}
}

// SetMode updates the recorded execution mode before Finalize (e.g. when survey
// mode falls back to groups mode).
func (b *ManifestBuilder) SetMode(mode string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.frozen && strings.TrimSpace(mode) != "" {
		b.mode = strings.TrimSpace(mode)
	}
}

// SetSensitivePaths registers additional repository paths known to be sensitive
// so they are never admitted into the selected set, excluded set, or summaries.
// Any already-registered matching file or exclusion is purged immediately.
// Calls after SealSelected or Finalize return an error.
func (b *ManifestBuilder) SetSensitivePaths(paths []string) error {
	if b == nil {
		return errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.sealed {
		return errManifestSealed
	}
	for _, p := range paths {
		if key := manifestSensitiveKey(p); key != "" {
			b.sensitive[key] = true
		}
	}
	for key, bf := range b.files {
		if b.isSensitiveLocked(key) || b.isSensitiveLocked(bf.item.OldPath) {
			delete(b.files, key)
		}
	}
	for key := range b.excluded {
		if b.isSensitiveLocked(key) {
			delete(b.excluded, key)
		}
	}
	return nil
}

func manifestSensitiveKey(p string) string {
	if p == "" {
		return ""
	}
	return strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
}

func (b *ManifestBuilder) isSensitiveLocked(p string) bool {
	if p == "" {
		return false
	}
	return repopath.Denied(p) || b.sensitive[manifestSensitiveKey(p)]
}

// HasSelected reports whether filePath is in the selected denominator.
func (b *ManifestBuilder) HasSelected(filePath string) bool {
	if b == nil {
		return false
	}
	key := manifestPathKey(filePath)
	if key == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.files[key]
	return ok
}

// RegisterSelected registers a reviewable file in the pre-dispatch denominator.
// Calls after SealSelected or Finalize return an error. Re-registering the same
// path is idempotent. Sensitive paths are rejected.
func (b *ManifestBuilder) RegisterSelected(filePath, oldPath string) error {
	if b == nil {
		return errNilManifest
	}
	key := manifestPathKey(filePath)
	if key == "" {
		return errManifestEmptyPath
	}
	oldKey := manifestPathKey(oldPath)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.sealed {
		return errManifestSealed
	}
	if b.isSensitiveLocked(key) || b.isSensitiveLocked(oldKey) {
		return errManifestSensitivePath
	}
	delete(b.excluded, key)
	if _, exists := b.files[key]; exists {
		return nil
	}
	b.files[key] = &builderFile{
		item: FileItem{
			Path:    key,
			OldPath: oldKey,
		},
		state: itemPending,
	}
	return nil
}

// RegisterExcluded records a pre-dispatch excluded file outside the denominator.
// Sensitive paths are silently omitted so they never leak into manifests or summaries.
func (b *ManifestBuilder) RegisterExcluded(filePath string, reason diff.ExclusionReason) error {
	if b == nil {
		return errNilManifest
	}
	key := manifestPathKey(filePath)
	if key == "" {
		return errManifestEmptyPath
	}
	if reason == "" {
		return fmt.Errorf("manifest: empty exclude reason for %s", key)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.sealed {
		return errManifestSealed
	}
	if reason == sensitivePathExclusionReason || b.isSensitiveLocked(key) {
		return nil
	}
	if _, selected := b.files[key]; selected {
		return fmt.Errorf("manifest: file %s is already selected, cannot exclude it", key)
	}
	if _, exists := b.excluded[key]; exists {
		return nil
	}
	b.excluded[key] = ExcludedItem{Path: key, Reason: reason}
	return nil
}

// SealSelected locks the selected file denominator. Subsequent RegisterSelected
// and RegisterExcluded calls fail.
func (b *ManifestBuilder) SealSelected() error {
	if b == nil {
		return errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	b.sealed = true
	return nil
}

// Sealed reports whether the selected file denominator has been sealed.
func (b *ManifestBuilder) Sealed() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sealed
}

// RegisterDirection registers a planned review direction in survey mode prior
// to dispatching parallel direction goroutines.
func (b *ManifestBuilder) RegisterDirection(id, label string) error {
	if b == nil {
		return errNilManifest
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errManifestEmptyDirID
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = id
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.directionsSealed {
		return errManifestDirsSealed
	}
	if _, exists := b.directions[id]; exists {
		return nil
	}
	b.directions[id] = &builderDirection{
		item:  DirectionItem{ID: id, Label: label},
		state: itemPending,
	}
	return nil
}

// SealDirections locks the planned direction denominator for survey mode.
func (b *ManifestBuilder) SealDirections() error {
	if b == nil {
		return errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	b.directionsSealed = true
	return nil
}

// ClearDirections discards tentative fallback directions when survey mode falls
// back to groups mode. The sealed file denominator remains untouched.
func (b *ManifestBuilder) ClearDirections() error {
	if b == nil {
		return errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	clear(b.directions)
	b.directionsSealed = false
	return nil
}

// SetRunFailure records a run-level stop cause (such as caller cancellation or
// a fatal invariant error). Its presence forces Status to CoverageFailed while
// leaving already-completed outcomes intact. First recorded cause wins.
func (b *ManifestBuilder) SetRunFailure(class store.FailureClass, reason string) error {
	if b == nil {
		return errNilManifest
	}
	if !class.Valid() {
		return fmt.Errorf("manifest: invalid run_failure class %q", class)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.runFailure != nil {
		if b.runFailure.Classification == class {
			return nil
		}
		return fmt.Errorf("manifest: run_failure already set to %q, cannot change to %q", b.runFailure.Classification, class)
	}
	b.runFailure = &store.RunFailure{
		Classification: class,
		Reason:         sanitizeManifestReason(reason),
	}
	return nil
}

// SetPendingFailureCause records a controlled coverage truncation cause (such
// as active time budget expiry, token budget, or turn limit). Finalize sweeps
// still-pending items to failed(class) without forcing a run_failure, so the
// overall status stays coverage-derived: partial when some work completed,
// failed only when nothing completed. First recorded cause wins.
func (b *ManifestBuilder) SetPendingFailureCause(class store.FailureClass, reason string) error {
	if b == nil {
		return errNilManifest
	}
	if !class.Valid() {
		return fmt.Errorf("manifest: invalid pending failure class %q", class)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	if b.pendingFailure != nil {
		if b.pendingFailure.Classification == class {
			return nil
		}
		return fmt.Errorf("manifest: pending failure cause already set to %q, cannot change to %q", b.pendingFailure.Classification, class)
	}
	b.pendingFailure = &pendingFailureCause{
		Classification: class,
		Reason:         sanitizeManifestReason(reason),
	}
	return nil
}

// OverridePendingFailureCause replaces any previously recorded non-runFailure
// pending failure cause (used when an active time budget expires after a
// non-timeout direction failure was already recorded).
func (b *ManifestBuilder) OverridePendingFailureCause(class store.FailureClass, reason string) error {
	if b == nil {
		return errNilManifest
	}
	if !class.Valid() {
		return fmt.Errorf("manifest: invalid pending failure class %q", class)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	b.pendingFailure = &pendingFailureCause{
		Classification: class,
		Reason:         sanitizeManifestReason(reason),
	}
	return nil
}

func (b *ManifestBuilder) transitionFile(filePath string, to itemState, class store.FailureClass, reason string) error {
	if b == nil {
		return errNilManifest
	}
	key := manifestPathKey(filePath)
	if key == "" {
		return errManifestEmptyPath
	}
	if to == itemFailed && !class.Valid() {
		return fmt.Errorf("manifest: invalid failure class %q for file %s", class, key)
	}
	sanitized := ""
	if to == itemFailed || to == itemSkipped {
		sanitized = sanitizeManifestReason(reason)
		if to == itemSkipped && strings.TrimSpace(sanitized) == "" {
			return fmt.Errorf("manifest: skipped file %s requires a non-empty reason", key)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	bf, ok := b.files[key]
	if !ok {
		return fmt.Errorf("manifest: transition on unknown file %s", key)
	}
	if bf.state != itemPending {
		if bf.state == to {
			if to == itemFailed && bf.item.Classification != class {
				return fmt.Errorf("manifest: file %s already failed as %s, cannot re-mark as %s", key, bf.item.Classification, class)
			}
			return nil
		}
		return fmt.Errorf("manifest: file %s already %s, cannot transition to %s", key, bf.state, to)
	}
	bf.state = to
	if to == itemFailed {
		bf.item.Classification = class
		bf.item.Reason = sanitized
	}
	if to == itemSkipped {
		bf.item.Reason = sanitized
	}
	return nil
}

// MarkCompleted marks a selected file as completely reviewed in this run.
// Callers must ONLY call this when the file's reviewer finished cleanly; never
// mark a file completed merely because an unfinished group emitted findings.
func (b *ManifestBuilder) MarkCompleted(filePath string) error {
	return b.transitionFile(filePath, itemCompleted, "", "")
}

// MarkReused marks a selected file as reused from a completed checkpoint.
func (b *ManifestBuilder) MarkReused(filePath string) error {
	return b.transitionFile(filePath, itemReused, "", "")
}

// MarkFailed marks a selected file as failed with a typed FailureClass.
func (b *ManifestBuilder) MarkFailed(filePath string, class store.FailureClass, reason string) error {
	return b.transitionFile(filePath, itemFailed, class, reason)
}

// MarkSkipped marks a selected file as explicitly skipped with a non-empty reason.
func (b *ManifestBuilder) MarkSkipped(filePath, reason string) error {
	return b.transitionFile(filePath, itemSkipped, "", reason)
}

func (b *ManifestBuilder) transitionDirection(id string, to itemState, class store.FailureClass, reason string) error {
	if b == nil {
		return errNilManifest
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errManifestEmptyDirID
	}
	if to == itemFailed && !class.Valid() {
		return fmt.Errorf("manifest: invalid failure class %q for direction %s", class, id)
	}
	sanitized := ""
	if to == itemFailed {
		sanitized = sanitizeManifestReason(reason)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	bd, ok := b.directions[id]
	if !ok {
		return fmt.Errorf("manifest: transition on unknown direction %s", id)
	}
	if bd.state != itemPending {
		if bd.state == to {
			if to == itemFailed && bd.item.Classification != class {
				return fmt.Errorf("manifest: direction %s already failed as %s, cannot re-mark as %s", id, bd.item.Classification, class)
			}
			return nil
		}
		return fmt.Errorf("manifest: direction %s already %s, cannot transition to %s", id, bd.state, to)
	}
	bd.state = to
	if to == itemFailed {
		bd.item.Classification = class
		bd.item.Reason = sanitized
	}
	return nil
}

// MarkDirectionCompleted marks a planned survey direction as completed.
func (b *ManifestBuilder) MarkDirectionCompleted(id string) error {
	return b.transitionDirection(id, itemCompleted, "", "")
}

// MarkDirectionReused marks a planned survey direction as reused from checkpoint.
func (b *ManifestBuilder) MarkDirectionReused(id string) error {
	return b.transitionDirection(id, itemReused, "", "")
}

// MarkDirectionFailed marks a planned survey direction as failed with a typed FailureClass.
func (b *ManifestBuilder) MarkDirectionFailed(id string, class store.FailureClass, reason string) error {
	return b.transitionDirection(id, itemFailed, class, reason)
}

// MarkAllPendingFilesCompleted marks every still-pending selected file as completed.
func (b *ManifestBuilder) MarkAllPendingFilesCompleted() error {
	return b.markAllPendingFiles(itemCompleted)
}

// MarkAllPendingFilesReused marks every still-pending selected file as reused.
func (b *ManifestBuilder) MarkAllPendingFilesReused() error {
	return b.markAllPendingFiles(itemReused)
}

func (b *ManifestBuilder) markAllPendingFiles(to itemState) error {
	if b == nil {
		return errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen {
		return errManifestFrozen
	}
	for _, bf := range b.files {
		if bf.state == itemPending {
			bf.state = to
		}
	}
	return nil
}

// Frozen reports whether Finalize has already succeeded.
func (b *ManifestBuilder) Frozen() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.frozen
}

// Finalize sweeps any undecided files/directions into failed, validates
// partition invariants, computes the coverage status, and freezes the builder.
// Calling Finalize again returns an independent clone of the frozen manifest.
func (b *ManifestBuilder) Finalize(elapsed time.Duration) (CoverageManifest, error) {
	if b == nil {
		return emptyCoverageManifest(), errNilManifest
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.frozen && b.result != nil {
		return b.result.cloned(), nil
	}

	sweepClass := store.FailureUnknown
	sweepReason := "no terminal outcome recorded"
	switch {
	case b.runFailure != nil:
		sweepClass = b.runFailure.Classification
		if b.runFailure.Reason != "" {
			sweepReason = b.runFailure.Reason
		}
	case b.pendingFailure != nil:
		sweepClass = b.pendingFailure.Classification
		if b.pendingFailure.Reason != "" {
			sweepReason = b.pendingFailure.Reason
		}
	}

	type sweptFile struct {
		ptr    *builderFile
		before builderFile
	}
	type sweptDir struct {
		ptr    *builderDirection
		before builderDirection
	}
	var sweptFiles []sweptFile
	for _, bf := range b.files {
		if bf.state == itemPending {
			sweptFiles = append(sweptFiles, sweptFile{ptr: bf, before: *bf})
			bf.state = itemFailed
			bf.item.Classification = sweepClass
			if bf.item.Reason == "" {
				bf.item.Reason = sweepReason
			}
		}
	}
	var sweptDirs []sweptDir
	for _, bd := range b.directions {
		if bd.state == itemPending {
			sweptDirs = append(sweptDirs, sweptDir{ptr: bd, before: *bd})
			bd.state = itemFailed
			bd.item.Classification = sweepClass
			if bd.item.Reason == "" {
				bd.item.Reason = sweepReason
			}
		}
	}

	cov := b.buildCoverageLocked()
	if err := b.validateLocked(cov); err != nil {
		for _, entry := range sweptFiles {
			*entry.ptr = entry.before
		}
		for _, entry := range sweptDirs {
			*entry.ptr = entry.before
		}
		return CoverageManifest{}, err
	}

	m := CoverageManifest{
		SchemaVersion: ManifestSchemaVersion,
		Mode:          b.mode,
		Status:        computeCoverageStatus(cov, b.runFailure, b.pendingFailure),
		Coverage:      cov,
		RunFailure:    b.runFailure,
		ElapsedMS:     elapsed.Milliseconds(),
	}
	b.frozen = true
	b.result = &m
	return b.result.cloned(), nil
}

func emptyCoverageManifest() CoverageManifest {
	return CoverageManifest{
		SchemaVersion: ManifestSchemaVersion,
		Status:        store.CoverageSkipped,
		Coverage: ManifestCoverage{
			Selected:  []FileItem{},
			Completed: []FileItem{},
			Reused:    []FileItem{},
			Failed:    []FileItem{},
			Skipped:   []FileItem{},
			Excluded:  []ExcludedItem{},
		},
	}
}

func (b *ManifestBuilder) validateLocked(cov ManifestCoverage) error {
	filePartition := len(cov.Completed) + len(cov.Reused) + len(cov.Failed) + len(cov.Skipped)
	if filePartition != len(cov.Selected) {
		return fmt.Errorf("manifest: file coverage partition mismatch: selected=%d terminal=%d", len(cov.Selected), filePartition)
	}
	for _, it := range cov.Failed {
		if !it.Classification.Valid() {
			return fmt.Errorf("manifest: failed file %s has invalid classification %q", it.Path, it.Classification)
		}
	}
	for _, it := range cov.Skipped {
		if strings.TrimSpace(it.Reason) == "" {
			return fmt.Errorf("manifest: skipped file %s missing reason", it.Path)
		}
	}
	if len(cov.Directions) > 0 {
		dirPartition := len(cov.CompletedDirections) + len(cov.ReusedDirections) + len(cov.FailedDirections)
		if dirPartition != len(cov.Directions) {
			return fmt.Errorf("manifest: direction coverage partition mismatch: selected=%d terminal=%d", len(cov.Directions), dirPartition)
		}
		for _, d := range cov.FailedDirections {
			if !d.Classification.Valid() {
				return fmt.Errorf("manifest: failed direction %s has invalid classification %q", d.ID, d.Classification)
			}
		}
	}
	if b.runFailure != nil && !b.runFailure.Classification.Valid() {
		return fmt.Errorf("manifest: invalid run_failure class %q", b.runFailure.Classification)
	}
	return nil
}

func (b *ManifestBuilder) buildCoverageLocked() ManifestCoverage {
	cov := ManifestCoverage{
		Selected:  []FileItem{},
		Completed: []FileItem{},
		Reused:    []FileItem{},
		Failed:    []FileItem{},
		Skipped:   []FileItem{},
		Excluded:  make([]ExcludedItem, 0, len(b.excluded)),
	}
	for _, ex := range b.excluded {
		if b.isSensitiveLocked(ex.Path) {
			continue
		}
		cov.Excluded = append(cov.Excluded, ex)
	}
	sort.SliceStable(cov.Excluded, func(i, j int) bool {
		return cov.Excluded[i].Path < cov.Excluded[j].Path
	})
	for _, bf := range b.files {
		if b.isSensitiveLocked(bf.item.Path) || b.isSensitiveLocked(bf.item.OldPath) {
			continue
		}
		sel := FileItem{Path: bf.item.Path, OldPath: bf.item.OldPath}
		cov.Selected = append(cov.Selected, sel)
		switch bf.state {
		case itemCompleted:
			cov.Completed = append(cov.Completed, sel)
		case itemReused:
			cov.Reused = append(cov.Reused, sel)
		case itemFailed:
			cov.Failed = append(cov.Failed, bf.item)
		case itemSkipped:
			cov.Skipped = append(cov.Skipped, bf.item)
		}
	}
	sortFileItems(cov.Selected)
	sortFileItems(cov.Completed)
	sortFileItems(cov.Reused)
	sortFileItems(cov.Failed)
	sortFileItems(cov.Skipped)

	if len(b.directions) > 0 {
		cov.Directions = make([]DirectionItem, 0, len(b.directions))
		cov.CompletedDirections = []DirectionItem{}
		cov.ReusedDirections = []DirectionItem{}
		cov.FailedDirections = []DirectionItem{}
		for _, bd := range b.directions {
			sel := DirectionItem{ID: bd.item.ID, Label: bd.item.Label}
			cov.Directions = append(cov.Directions, sel)
			switch bd.state {
			case itemCompleted:
				cov.CompletedDirections = append(cov.CompletedDirections, sel)
			case itemReused:
				cov.ReusedDirections = append(cov.ReusedDirections, sel)
			case itemFailed:
				cov.FailedDirections = append(cov.FailedDirections, bd.item)
			}
		}
		sortDirectionItems(cov.Directions)
		sortDirectionItems(cov.CompletedDirections)
		sortDirectionItems(cov.ReusedDirections)
		sortDirectionItems(cov.FailedDirections)
	}
	return cov
}

func computeCoverageStatus(cov ManifestCoverage, rf *store.RunFailure, pf *pendingFailureCause) store.CoverageStatus {
	if rf != nil {
		return store.CoverageFailed
	}
	if len(cov.Selected) == 0 {
		if pf != nil {
			return store.CoverageFailed
		}
		return store.CoverageSkipped
	}
	if len(cov.Directions) > 0 {
		dirDone := len(cov.CompletedDirections) + len(cov.ReusedDirections)
		dirFailed := len(cov.FailedDirections)
		switch {
		case dirDone == 0:
			return store.CoverageFailed
		case dirFailed > 0 || len(cov.Failed) > 0 || len(cov.Skipped) > 0:
			return store.CoveragePartial
		default:
			return store.CoverageComplete
		}
	}
	reviewed := len(cov.Completed) + len(cov.Reused)
	unreviewed := len(cov.Failed) + len(cov.Skipped)
	switch {
	case unreviewed == 0 && reviewed == len(cov.Selected):
		return store.CoverageComplete
	case reviewed == 0:
		return store.CoverageFailed
	default:
		return store.CoveragePartial
	}
}

func (m CoverageManifest) cloned() CoverageManifest {
	m.Coverage.Selected = cloneFileItems(m.Coverage.Selected)
	m.Coverage.Completed = cloneFileItems(m.Coverage.Completed)
	m.Coverage.Reused = cloneFileItems(m.Coverage.Reused)
	m.Coverage.Failed = cloneFileItems(m.Coverage.Failed)
	m.Coverage.Skipped = cloneFileItems(m.Coverage.Skipped)
	m.Coverage.Excluded = append([]ExcludedItem{}, m.Coverage.Excluded...)
	if m.Coverage.Directions != nil {
		m.Coverage.Directions = cloneDirectionItems(m.Coverage.Directions)
		m.Coverage.CompletedDirections = cloneDirectionItems(m.Coverage.CompletedDirections)
		m.Coverage.ReusedDirections = cloneDirectionItems(m.Coverage.ReusedDirections)
		m.Coverage.FailedDirections = cloneDirectionItems(m.Coverage.FailedDirections)
	}
	if m.RunFailure != nil {
		rf := *m.RunFailure
		m.RunFailure = &rf
	}
	return m
}

// Summary converts the finalized manifest into a compact store.CoverageSummary
// suitable for review.Result, persisted drafts, JSON, Markdown, and GitHub output.
func (m CoverageManifest) Summary() store.CoverageSummary {
	sum := store.CoverageSummary{
		Status:              m.Status,
		Mode:                m.Mode,
		SelectedFiles:       len(m.Coverage.Selected),
		CompletedFiles:      len(m.Coverage.Completed),
		ReusedFiles:         len(m.Coverage.Reused),
		FailedFiles:         len(m.Coverage.Failed),
		SkippedFiles:        len(m.Coverage.Skipped),
		SelectedDirections:  len(m.Coverage.Directions),
		CompletedDirections: len(m.Coverage.CompletedDirections),
		ReusedDirections:    len(m.Coverage.ReusedDirections),
		FailedDirections:    len(m.Coverage.FailedDirections),
	}
	for _, item := range m.Coverage.Failed {
		if item.Path == "" || repopath.Denied(item.Path) {
			continue
		}
		sum.UnreviewedFiles = append(sum.UnreviewedFiles, item.Path)
		sum.Failures = append(sum.Failures, store.CoverageFailure{
			Path:           item.Path,
			Classification: item.Classification,
			Reason:         item.Reason,
		})
	}
	for _, item := range m.Coverage.Skipped {
		if item.Path == "" || repopath.Denied(item.Path) {
			continue
		}
		sum.UnreviewedFiles = append(sum.UnreviewedFiles, item.Path)
		if item.Reason != "" {
			if sum.SkipReasons == nil {
				sum.SkipReasons = make(map[string]string)
			}
			sum.SkipReasons[item.Path] = item.Reason
		}
	}
	for _, dir := range m.Coverage.FailedDirections {
		sum.IncompleteDirections = append(sum.IncompleteDirections, dir.Label)
		sum.Failures = append(sum.Failures, store.CoverageFailure{
			Direction:      dir.Label,
			Classification: dir.Classification,
			Reason:         dir.Reason,
		})
	}
	if m.RunFailure != nil {
		rf := *m.RunFailure
		sum.RunFailure = &rf
	}
	return *sum.Sanitized()
}

func cloneFileItems(src []FileItem) []FileItem {
	out := make([]FileItem, len(src))
	copy(out, src)
	return out
}

func cloneDirectionItems(src []DirectionItem) []DirectionItem {
	out := make([]DirectionItem, len(src))
	copy(out, src)
	return out
}

func sortFileItems(items []FileItem) {
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].Path < items[j].Path
	})
}

func sortDirectionItems(items []DirectionItem) {
	sort.SliceStable(items, func(i, j int) bool {
		ni, oki := parseDirectionOrder(items[i].ID)
		nj, okj := parseDirectionOrder(items[j].ID)
		if oki && okj && ni != nj {
			return ni < nj
		}
		return items[i].ID < items[j].ID
	})
}

func parseDirectionOrder(id string) (int, bool) {
	rest, ok := strings.CutPrefix(id, "d:")
	if !ok || rest == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
		n = n*10 + int(rest[i]-'0')
	}
	return n, true
}

// manifestPathKey preserves exact repo-relative git path bytes without lossy
// trimming or slash/clean rewriting so distinct git paths never collide.
func manifestPathKey(p string) string {
	return p
}

const maxManifestReasonRunes = 500

var (
	manifestSecretAssignRe = regexp.MustCompile(`(?i)\b(authorization|api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|secret|password|passwd|token)\b(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s"']+)`)
	manifestANSICSIRe      = regexp.MustCompile(`(?:\x1b\[|\x9b|\x{009b})[0-?]*[ -/]*[@-~]`)
)

func stripManifestControlChars(s string) string {
	s = manifestANSICSIRe.ReplaceAllString(s, "")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t', r == '\n', r == '\r', r == '\v', r == '\f',
			r == 0x85, r == 0x2028, r == 0x2029:
			return ' '
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return -1
		default:
			return r
		}
	}, s)
}

func redactManifestText(s string) string {
	s = llm.SanitizeErrorText(s)
	return manifestSecretAssignRe.ReplaceAllString(s, "${1}${2}[REDACTED]")
}

// sanitizeManifestReason runs redaction both before and after stripping ANSI
// escape sequences and control characters so control bytes neither break word
// boundaries nor splice fragments of split credentials back together.
func sanitizeManifestReason(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = redactManifestText(s)
	s = stripManifestControlChars(s)
	s = redactManifestText(s)
	if utf8.RuneCountInString(s) > maxManifestReasonRunes {
		s = string([]rune(s)[:maxManifestReasonRunes]) + "..."
	}
	return s
}

// classifyFailure maps a reviewer/direction/run error onto a typed FailureClass.
func classifyFailure(err error) store.FailureClass {
	if err == nil {
		return store.FailureUnknown
	}
	var lfsErr *layerfs.Error
	if errors.As(err, &lfsErr) {
		return store.FailureInternal
	}
	msg := strings.ToLower(err.Error())
	var idleErr *llm.StreamIdleError
	if errors.Is(err, ErrReviewTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &idleErr) {
		return store.FailureTimeout
	}
	if errors.Is(err, context.Canceled) {
		return store.FailureCancelled
	}
	if errors.Is(err, llm.ErrMissingAPIKey) || missingModelEndpoint(err) {
		return store.FailureConfiguration
	}
	var httpErr *llm.HTTPError
	var transportErr *llm.TransportError
	var streamErr *llm.StreamClosedError
	if errors.As(err, &httpErr) || errors.As(err, &transportErr) || errors.As(err, &streamErr) || llm.IsFailoverEligibleError(err) {
		return store.FailureProvider
	}
	switch {
	case strings.Contains(msg, "reached turn limit"):
		return store.FailureTurnLimit
	case strings.Contains(msg, "reached token limit") || strings.Contains(msg, "budget"):
		return store.FailureBudget
	case strings.Contains(msg, "invalid findings json") ||
		strings.Contains(msg, "final reply unusable") ||
		strings.Contains(msg, "final reply was empty") ||
		strings.Contains(msg, "final reply was cut off"):
		return store.FailureFormat
	case strings.Contains(msg, "unknown plan"):
		return store.FailureConfiguration
	default:
		return store.FailureUnknown
	}
}

// seedManifest seals the pre-dispatch file denominator and non-sensitive exclusions.
// Exclusions are reconciled against excludedSet (anchor or diff) so no path can
// appear in both the selected set and pre-dispatch exclusions.
func seedManifest(mode string, input *source.ReviewInput, excludedSet *diff.Set) (*ManifestBuilder, error) {
	mb := NewManifestBuilder(mode)
	if input == nil {
		if err := mb.SealSelected(); err != nil {
			return mb, err
		}
		return mb, nil
	}
	if err := mb.SetSensitivePaths(input.SensitivePaths()); err != nil {
		return mb, err
	}
	if input.Diff != nil {
		for _, f := range input.Diff.Reviewed() {
			if f == nil {
				continue
			}
			if err := mb.RegisterSelected(f.Path, f.OldPath); err != nil {
				if errors.Is(err, errManifestSensitivePath) {
					continue
				}
				return mb, err
			}
		}
	}
	registerExclusions := func(set *diff.Set) error {
		if set == nil {
			return nil
		}
		for _, f := range set.Excluded() {
			if f == nil || mb.HasSelected(f.Path) {
				continue
			}
			if err := mb.RegisterExcluded(f.Path, f.ExcludedReason); err != nil {
				return err
			}
		}
		return nil
	}
	if err := registerExclusions(excludedSet); err != nil {
		return mb, err
	}
	if excludedSet != input.Diff {
		if err := registerExclusions(input.Diff); err != nil {
			return mb, err
		}
	}
	if err := mb.SealSelected(); err != nil {
		return mb, err
	}
	return mb, nil
}

type fileGroupAggregate struct {
	hasCompleted bool
	hasReused    bool
	hasDropped   bool
	hasFailed    bool
	failClass    store.FailureClass
	failReason   string
}

func isTruncatedStop(stats agent.Stats) bool {
	return stats.LimitReminderFired || stats.StopReason != agent.StopReasonNone
}

func classifyStopReason(stats agent.Stats) store.FailureClass {
	switch stats.StopReason {
	case agent.StopReasonTurns:
		return store.FailureTurnLimit
	case agent.StopReasonDeadline:
		return store.FailureTimeout
	case agent.StopReasonTokens, agent.StopReasonContextWindow:
		return store.FailureBudget
	default:
		return store.FailureBudget
	}
}

func truncationFailureReason(stats agent.Stats) string {
	if desc := stats.StopReason.Description(); desc != "" {
		return fmt.Sprintf("reviewer reached %s and wrapped up early", desc)
	}
	return "reviewer reached budget limit and wrapped up early"
}

// applyGroupOutcomes aggregates all kept group outcomes and dropped groups per
// file before recording each file's single terminal state.
// CRITICAL:
//   - A file split across multiple groups is marked completed/reused ONLY if
//     every group covering it succeeded without early limit truncation and none
//     was dropped.
//   - A file in a failed, unfinished, or limit-truncated group is NEVER marked
//     completed even if that group produced partial findings or another group
//     for the same file succeeded.
func applyGroupOutcomes(mb *ManifestBuilder, droppedGroups []plan.Group, outcomes []reviewerOutcome, budgetFired bool, timeout time.Duration) {
	if mb == nil {
		return
	}
	aggByPath := map[string]*fileGroupAggregate{}
	entry := func(p string) *fileGroupAggregate {
		a, ok := aggByPath[p]
		if !ok {
			a = &fileGroupAggregate{}
			aggByPath[p] = a
		}
		return a
	}
	for _, g := range droppedGroups {
		for _, p := range g.Paths() {
			entry(p).hasDropped = true
		}
	}
	for _, outcome := range outcomes {
		if outcome.err != nil {
			class := classifyFailure(outcome.err)
			reason := outcome.err.Error()
			if budgetFired && (errors.Is(outcome.err, context.Canceled) || errors.Is(outcome.err, ErrReviewTimeout)) {
				class = store.FailureTimeout
				reason = (&reviewTimeoutError{timeout: timeout}).Error()
			}
			for _, p := range outcome.files {
				a := entry(p)
				if !a.hasFailed {
					a.failClass = class
					a.failReason = reason
				}
				a.hasFailed = true
			}
			continue
		}
		if isTruncatedStop(outcome.stats) {
			class := classifyStopReason(outcome.stats)
			reason := truncationFailureReason(outcome.stats)
			for _, p := range outcome.files {
				a := entry(p)
				if !a.hasFailed {
					a.failClass = class
					a.failReason = reason
				}
				a.hasFailed = true
			}
			continue
		}
		for _, p := range outcome.files {
			a := entry(p)
			if outcome.reused {
				a.hasReused = true
			} else {
				a.hasCompleted = true
			}
		}
	}
	paths := make([]string, 0, len(aggByPath))
	for p := range aggByPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		a := aggByPath[p]
		switch {
		case a.hasFailed:
			_ = mb.MarkFailed(p, a.failClass, a.failReason)
		case a.hasDropped:
			_ = mb.MarkSkipped(p, string(diff.ExclusionGroupLimit))
		case a.hasCompleted:
			_ = mb.MarkCompleted(p)
		case a.hasReused:
			_ = mb.MarkReused(p)
		}
	}
}

// applyDirectionOutcomes records terminal direction outcomes for survey mode
// and reconciles the sealed file denominator against direction completeness.
// CRITICAL: files are marked completed/reused ONLY when every planned direction
// finished cleanly without early limit truncation; an incomplete or truncated
// direction leaves files uncompleted so partial survey runs never masquerade as
// complete file coverage. When budgetFired is true, FailureTimeout takes
// precedence for sweeping undecided files rather than letting an earlier
// non-timeout direction failure hijack the sweep cause.
func applyDirectionOutcomes(mb *ManifestBuilder, outcomes []reviewerOutcome, budgetFired bool, timeout time.Duration) {
	if mb == nil {
		return
	}
	total := len(outcomes)
	reusedCount := 0
	failedCount := 0
	var sharedClass store.FailureClass
	mixedClasses := false
	var sharedReason string
	var failedDirs []string
	recordFail := func(dirID, label string, class store.FailureClass, reason string) {
		failedCount++
		if sharedClass == "" {
			sharedClass = class
			sharedReason = reason
		} else if sharedClass != class {
			mixedClasses = true
		}
		if label != "" {
			failedDirs = append(failedDirs, label)
		}
		_ = mb.MarkDirectionFailed(dirID, class, reason)
	}
	for _, outcome := range outcomes {
		dirID := fmt.Sprintf("d:%d", outcome.group)
		if outcome.err != nil {
			class := classifyFailure(outcome.err)
			reason := outcome.err.Error()
			if budgetFired && (errors.Is(outcome.err, context.Canceled) || errors.Is(outcome.err, ErrReviewTimeout)) {
				class = store.FailureTimeout
				reason = (&reviewTimeoutError{timeout: timeout}).Error()
			}
			recordFail(dirID, outcome.direction, class, reason)
			continue
		}
		if isTruncatedStop(outcome.stats) {
			recordFail(dirID, outcome.direction, classifyStopReason(outcome.stats), truncationFailureReason(outcome.stats))
			continue
		}
		if outcome.reused {
			reusedCount++
			_ = mb.MarkDirectionReused(dirID)
		} else {
			_ = mb.MarkDirectionCompleted(dirID)
		}
	}
	if total == 0 {
		return
	}
	if failedCount == 0 {
		if reusedCount == total {
			_ = mb.MarkAllPendingFilesReused()
		} else {
			_ = mb.MarkAllPendingFilesCompleted()
		}
		return
	}
	if budgetFired {
		_ = mb.OverridePendingFailureCause(store.FailureTimeout, (&reviewTimeoutError{timeout: timeout}).Error())
		return
	}
	if !mixedClasses && sharedClass != "" {
		_ = mb.SetPendingFailureCause(sharedClass, sharedReason)
		return
	}
	reason := "incomplete review directions"
	if len(failedDirs) > 0 {
		reason = "incomplete review directions: " + strings.Join(failedDirs, ", ")
	}
	_ = mb.SetPendingFailureCause(store.FailureUnknown, reason)
}
