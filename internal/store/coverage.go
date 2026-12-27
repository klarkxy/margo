package store

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/repopath"
)

// CoverageStatus is the coverage-derived terminal outcome of a review run.
type CoverageStatus string

const (
	CoverageComplete CoverageStatus = "complete"
	CoveragePartial  CoverageStatus = "partial"
	CoverageFailed   CoverageStatus = "failed"
	CoverageSkipped  CoverageStatus = "skipped"
)

// Valid reports whether s is a defined CoverageStatus.
func (s CoverageStatus) Valid() bool {
	switch s {
	case CoverageComplete, CoveragePartial, CoverageFailed, CoverageSkipped:
		return true
	default:
		return false
	}
}

// FailureClass is the typed classification for a failed file, direction, or run.
type FailureClass string

const (
	FailureProvider      FailureClass = "provider"
	FailureTimeout       FailureClass = "timeout"
	FailureCancelled     FailureClass = "cancelled"
	FailureConfiguration FailureClass = "configuration"
	FailureInput         FailureClass = "input"
	FailureBudget        FailureClass = "budget"
	FailureTurnLimit     FailureClass = "turn_limit"
	FailureFormat        FailureClass = "format"
	FailureInternal      FailureClass = "internal"
	FailureUnknown       FailureClass = "unknown"
)

// Valid reports whether c is a defined FailureClass.
func (c FailureClass) Valid() bool {
	switch c {
	case FailureProvider, FailureTimeout, FailureCancelled, FailureConfiguration,
		FailureInput, FailureBudget, FailureTurnLimit, FailureFormat,
		FailureInternal, FailureUnknown:
		return true
	default:
		return false
	}
}

// CoverageFailure records a typed failure for one file or review direction.
type CoverageFailure struct {
	Path           string       `json:"path,omitempty"`
	Direction      string       `json:"direction,omitempty"`
	Classification FailureClass `json:"classification"`
	Reason         string       `json:"reason,omitempty"`
}

// RunFailure records why the entire review run stopped. Its presence forces the
// coverage status to failed while keeping completed outcomes intact.
type RunFailure struct {
	// RecheckOnly identifies a recheck failure that a bound target can repair.
	// Older records and unrelated run stops must remain blocking.
	RecheckOnly    bool         `json:"recheck_only,omitempty"`
	Classification FailureClass `json:"classification"`
	Reason         string       `json:"reason,omitempty"`
}

// CoverageSummary is the structured coverage snapshot persisted on drafts and
// emitted in JSON, Markdown, and GitHub review outputs.
type CoverageSummary struct {
	Status               CoverageStatus    `json:"status"`
	Mode                 string            `json:"mode,omitempty"`
	SelectedFiles        int               `json:"selected_files"`
	CompletedFiles       int               `json:"completed_files"`
	ReusedFiles          int               `json:"reused_files,omitempty"`
	FailedFiles          int               `json:"failed_files,omitempty"`
	SkippedFiles         int               `json:"skipped_files,omitempty"`
	SelectedDirections   int               `json:"selected_directions,omitempty"`
	CompletedDirections  int               `json:"completed_directions,omitempty"`
	ReusedDirections     int               `json:"reused_directions,omitempty"`
	FailedDirections     int               `json:"failed_directions,omitempty"`
	UnreviewedFiles      []string          `json:"unreviewed_files,omitempty"`
	SkipReasons          map[string]string `json:"skip_reasons,omitempty"`
	IncompleteDirections []string          `json:"incomplete_directions,omitempty"`
	Failures             []CoverageFailure `json:"failures,omitempty"`
	RunFailure           *RunFailure       `json:"run_failure,omitempty"`
}

// ReviewedFiles returns the count of selected files covered by either a fresh
// review or checkpoint reuse.
func (c *CoverageSummary) ReviewedFiles() int {
	if c == nil {
		return 0
	}
	return c.CompletedFiles + c.ReusedFiles
}

// ReviewedDirections returns the count of planned directions covered by either
// a fresh review or checkpoint reuse.
func (c *CoverageSummary) ReviewedDirections() int {
	if c == nil {
		return 0
	}
	return c.CompletedDirections + c.ReusedDirections
}

// IsIncomplete reports whether the coverage status indicates partial or failed coverage.
func (c *CoverageSummary) IsIncomplete() bool {
	if c == nil {
		return false
	}
	return c.Status == CoveragePartial || c.Status == CoverageFailed
}

// ReportAssessment applies the final coverage to a planner's assessment.
// Copy only when withholding approval so retries can reuse the original plan.
// Explicit exclusions outside the selected scope do not imply failed coverage.
func (c *CoverageSummary) ReportAssessment(a *finding.Assessment) *finding.Assessment {
	return reportAssessment(a, c.IsIncomplete())
}

func reportAssessment(a *finding.Assessment, incomplete bool) *finding.Assessment {
	if a == nil || !incomplete || !strings.EqualFold(strings.TrimSpace(a.Verdict), finding.AssessmentApproved) {
		return a
	}
	out := *a
	out.Verdict = finding.AssessmentNeedsDecision
	return &out
}

// HasFailures reports whether the run had failed files, failed directions, or
// a run-level failure (as distinct from scope-only skipped files such as group limit).
func (c *CoverageSummary) HasFailures() bool {
	if c == nil {
		return false
	}
	return c.RunFailure != nil ||
		c.FailedFiles > 0 ||
		c.FailedDirections > 0 ||
		len(c.IncompleteDirections) > 0 ||
		len(c.Failures) > 0 ||
		c.Status == CoverageFailed
}

// CloneCoverageSummary returns a deep copy of src with sensitive paths filtered out.
func CloneCoverageSummary(src *CoverageSummary) *CoverageSummary {
	if src == nil {
		return nil
	}
	return src.Sanitized()
}

// MarshalJSON always serializes the sanitized copy so sensitive paths can never
// leak through Metadata, Draft, DraftSummary, or any other JSON consumer.
func (c CoverageSummary) MarshalJSON() ([]byte, error) {
	type coverageSummaryAlias CoverageSummary
	return json.Marshal(coverageSummaryAlias(*c.Sanitized()))
}

// Sanitized returns a deep copy of c with sensitive paths stripped from
// UnreviewedFiles and Failures.
func (c *CoverageSummary) Sanitized() *CoverageSummary {
	if c == nil {
		return nil
	}
	out := *c
	out.UnreviewedFiles = nil
	if len(c.UnreviewedFiles) > 0 {
		seen := make(map[string]bool, len(c.UnreviewedFiles))
		for _, p := range c.UnreviewedFiles {
			if p == "" || seen[p] || repopath.Denied(p) {
				continue
			}
			seen[p] = true
			out.UnreviewedFiles = append(out.UnreviewedFiles, p)
		}
		sort.Strings(out.UnreviewedFiles)
	}
	out.SkipReasons = nil
	if len(c.SkipReasons) > 0 {
		reasons := make(map[string]string, len(c.SkipReasons))
		for p, r := range c.SkipReasons {
			if p == "" || r == "" || repopath.Denied(p) {
				continue
			}
			reasons[p] = r
		}
		if len(reasons) > 0 {
			out.SkipReasons = reasons
		}
	}
	out.IncompleteDirections = slices.Clone(c.IncompleteDirections)
	out.Failures = nil
	if len(c.Failures) > 0 {
		for _, f := range c.Failures {
			if f.Path != "" && repopath.Denied(f.Path) {
				continue
			}
			out.Failures = append(out.Failures, f)
		}
	}
	if c.RunFailure != nil {
		rf := *c.RunFailure
		out.RunFailure = &rf
	}
	return &out
}
