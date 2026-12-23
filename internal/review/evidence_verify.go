package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

// EvidenceIssueReason describes why a deterministic evidence citation check failed.
type EvidenceIssueReason string

const (
	EvidenceInvalidPath    EvidenceIssueReason = "invalid_path"
	EvidenceDeniedPath     EvidenceIssueReason = "denied_path"
	EvidenceInvalidRange   EvidenceIssueReason = "invalid_range"
	EvidenceFileDeleted    EvidenceIssueReason = "file_deleted"
	EvidenceFileMissing    EvidenceIssueReason = "file_missing"
	EvidenceBinaryFile     EvidenceIssueReason = "binary_file"
	EvidenceLineOutOfRange EvidenceIssueReason = "line_out_of_range"
	EvidenceCheckError     EvidenceIssueReason = "check_error"
)

// EvidenceRefCheck captures the deterministic verification outcome for a single
// finding evidence citation against the reviewed snapshot.
type EvidenceRefCheck struct {
	Ref            finding.Ref         `json:"ref"`
	NormalizedPath string              `json:"normalized_path,omitempty"`
	Verified       bool                `json:"verified"`
	Reason         EvidenceIssueReason `json:"reason,omitempty"`
	MaxLine        int                 `json:"max_line,omitempty"`
	DiffOnlyBound  bool                `json:"diff_only_bound,omitempty"`
	InDiff         bool                `json:"in_diff,omitempty"`
	InDiffHunk     bool                `json:"in_diff_hunk,omitempty"`
}

// FindingEvidenceCheck summarizes deterministic citation verification for one finding.
type FindingEvidenceCheck struct {
	FindingID      string             `json:"finding_id"`
	Path           string             `json:"path"`
	StartLine      int                `json:"start_line"`
	EndLine        int                `json:"end_line"`
	TotalRefs      int                `json:"total_refs"`
	VerifiedRefs   int                `json:"verified_refs"`
	UnverifiedRefs int                `json:"unverified_refs"`
	AllVerified    bool               `json:"all_verified"`
	Refs           []EvidenceRefCheck `json:"refs,omitempty"`
}

// EvidenceVerificationReport aggregates zero-LLM citation verification across a review.
type EvidenceVerificationReport struct {
	TotalFindings      int                    `json:"total_findings"`
	FindingsWithIssues int                    `json:"findings_with_issues"`
	TotalRefs          int                    `json:"total_refs"`
	VerifiedRefs       int                    `json:"verified_refs"`
	UnverifiedRefs     int                    `json:"unverified_refs"`
	Findings           []FindingEvidenceCheck `json:"findings,omitempty"`
}

// normalizeEvidencePath validates and normalizes a repository-relative path.
// Shared between recheck rebuttal evidence and deterministic finding evidence checks.
func normalizeEvidencePath(raw string) string {
	if strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	normalized := pathpkg.Clean(strings.ReplaceAll(raw, "\\", "/"))
	if normalized == "." || normalized == ".." || strings.HasPrefix(normalized, "../") ||
		pathpkg.IsAbs(normalized) || (len(normalized) > 1 && normalized[1] == ':') {
		return ""
	}
	return normalized
}

func validEvidenceLineFloat(line float64) bool {
	return line >= 1 && line <= maxRebuttalEvidenceLine && math.Trunc(line) == line
}

func validEvidenceLine(line int) bool {
	return line >= 1 && line <= maxRebuttalEvidenceLine
}

type snapshotFileMeta struct {
	exists   bool
	binary   bool
	lines    int
	checkErr bool
}

type diffEvidenceIndex struct {
	deleted  map[string]bool
	binary   map[string]bool
	inDiff   map[string]bool
	hunkLine map[string]map[int]bool
	maxHead  map[string]int
}

func buildDiffEvidenceIndex(input *source.ReviewInput) diffEvidenceIndex {
	idx := diffEvidenceIndex{
		deleted:  map[string]bool{},
		binary:   map[string]bool{},
		inDiff:   map[string]bool{},
		hunkLine: map[string]map[int]bool{},
		maxHead:  map[string]int{},
	}
	if input == nil {
		return idx
	}
	for _, set := range []*diff.Set{input.Diff, input.Anchor} {
		if set == nil {
			continue
		}
		for _, f := range set.Files {
			if f == nil {
				continue
			}
			norm := normalizeEvidencePath(f.Path)
			if norm == "" {
				continue
			}
			idx.inDiff[norm] = true
			if f.Binary {
				idx.binary[norm] = true
			}
			if f.Status == diff.StatusDeleted {
				idx.deleted[norm] = true
				continue
			}
			if idx.hunkLine[norm] == nil {
				idx.hunkLine[norm] = map[int]bool{}
			}
			for _, h := range f.Hunks {
				if h == nil {
					continue
				}
				if end := h.HeadStart + max(0, h.HeadCount-1); end > idx.maxHead[norm] {
					idx.maxHead[norm] = end
				}
				for _, line := range h.Lines {
					if line.Kind != diff.LineContext && line.Kind != diff.LineAdded {
						continue
					}
					idx.hunkLine[norm][line.HeadLine] = true
					if line.HeadLine > idx.maxHead[norm] {
						idx.maxHead[norm] = line.HeadLine
					}
				}
			}
		}
	}
	return idx
}

func (idx diffEvidenceIndex) overlapsHunk(path string, start, end int) bool {
	lines := idx.hunkLine[path]
	if len(lines) == 0 {
		return false
	}
	for ln := range lines {
		if ln >= start && ln <= end {
			return true
		}
	}
	return false
}

func findFileStatsTool(input *source.ReviewInput, existing []agent.Tool) agent.Tool {
	if input == nil || (input.Snapshot == nil && input.RepoDir == "") {
		return nil
	}
	for _, t := range existing {
		if t.Name() == "file_stats" {
			return t
		}
	}
	env := tools.Env{
		Snapshot:       input.Snapshot,
		RepoDir:        input.RepoDir,
		MainDir:        input.MainDir,
		Base:           input.Base,
		Worktree:       input.Mode == source.ModeWorktree,
		SensitivePaths: input.SensitivePaths(),
		Diff:           input.Diff,
	}.WithReadCache()
	for _, t := range tools.All(env) {
		if t.Name() == "file_stats" {
			return t
		}
	}
	return nil
}

var (
	fileStatsLinesSuffixRe  = regexp.MustCompile(`:\s+(\d+)\s+lines?,\s+\d+\s+characters?,\s+\d+\s+bytes\b`)
	fileStatsBinarySuffixRe = regexp.MustCompile(`:\s+binary file,\s+\d+\s+bytes\b`)
)

func isToolNoteLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "[dependency fallback:") ||
		strings.HasPrefix(trimmed, "[adjusted:") ||
		strings.HasPrefix(trimmed, "[note:") ||
		strings.HasPrefix(trimmed, "[path ") ||
		trimmed == "[output truncated]"
}

func parseFileStatsOutput(output string) (snapshotFileMeta, bool) {
	if strings.Contains(output, "[dependency fallback:") {
		return snapshotFileMeta{exists: false}, true
	}
	for line := range strings.Lines(output) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isToolNoteLine(trimmed) {
			continue
		}
		if fileStatsBinarySuffixRe.MatchString(trimmed) {
			return snapshotFileMeta{exists: true, binary: true}, true
		}
		if m := fileStatsLinesSuffixRe.FindStringSubmatch(trimmed); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
				return snapshotFileMeta{exists: true, lines: n}, true
			}
		}
	}
	return snapshotFileMeta{}, false
}

func isFileNotFoundToolError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "cannot find the file") ||
		strings.Contains(msg, "cannot find the path") ||
		strings.Contains(msg, "does not exist") ||
		strings.Contains(msg, "not found") ||
		strings.Contains(msg, "notfound")
}

// VerifyFindingsEvidence performs deterministic zero-LLM existence and line-bound
// checks on every evidence citation across findings against the reviewed snapshot.
// It is non-destructive and never mutates the input findings slice.
func VerifyFindingsEvidence(ctx context.Context, findings []finding.Finding, input *source.ReviewInput, toolset ...agent.Tool) EvidenceVerificationReport {
	report := EvidenceVerificationReport{
		TotalFindings: len(findings),
		Findings:      make([]FindingEvidenceCheck, 0, len(findings)),
	}
	diffIdx := buildDiffEvidenceIndex(input)
	sensitive := map[string]bool{}
	if input != nil {
		for _, p := range input.SensitivePaths() {
			sensitive[strings.ToLower(normalizeEvidencePath(p))] = true
		}
	}
	statsTool := findFileStatsTool(input, toolset)
	cache := map[string]snapshotFileMeta{}
	inspectHead := func(norm string) snapshotFileMeta {
		if meta, ok := cache[norm]; ok {
			return meta
		}
		if statsTool == nil {
			return snapshotFileMeta{}
		}
		rawArgs, err := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: norm})
		if err != nil {
			cache[norm] = snapshotFileMeta{}
			return snapshotFileMeta{}
		}
		out, err := statsTool.Call(ctx, rawArgs)
		if err != nil {
			if isFileNotFoundToolError(err) {
				cache[norm] = snapshotFileMeta{exists: false}
				return snapshotFileMeta{exists: false}
			}
			// Do not cache transient/context/tool errors as file_missing.
			return snapshotFileMeta{checkErr: true}
		}
		meta, ok := parseFileStatsOutput(out)
		if !ok {
			return snapshotFileMeta{checkErr: true}
		}
		if meta.exists && !meta.binary && (diffIdx.binary[norm] || (input != nil && input.Snapshot == nil && isBinaryInRoot(input.RepoDir, norm))) {
			meta.binary = true
		}
		cache[norm] = meta
		return meta
	}

	for _, f := range findings {
		fc := FindingEvidenceCheck{
			FindingID:   f.ID,
			Path:        f.Path,
			StartLine:   f.StartLine,
			EndLine:     f.EndLine,
			TotalRefs:   len(f.Evidence),
			AllVerified: true,
			Refs:        make([]EvidenceRefCheck, 0, len(f.Evidence)),
		}
		for _, ref := range f.Evidence {
			rc := EvidenceRefCheck{Ref: ref}
			norm := normalizeEvidencePath(ref.Path)
			rc.NormalizedPath = norm
			switch {
			case norm == "":
				rc.Reason = EvidenceInvalidPath
			case repopath.Denied(norm) || sensitive[strings.ToLower(norm)]:
				rc.Reason = EvidenceDeniedPath
			case !validEvidenceLine(ref.StartLine) || !validEvidenceLine(ref.EndLine) || ref.EndLine < ref.StartLine:
				rc.Reason = EvidenceInvalidRange
			default:
				rc.InDiff = diffIdx.inDiff[norm]
				rc.InDiffHunk = diffIdx.overlapsHunk(norm, ref.StartLine, ref.EndLine)
				if statsTool != nil {
					meta := inspectHead(norm)
					switch {
					case meta.checkErr:
						rc.Reason = EvidenceCheckError
					case !meta.exists && diffIdx.deleted[norm]:
						rc.Reason = EvidenceFileDeleted
					case !meta.exists:
						rc.Reason = EvidenceFileMissing
					case meta.binary:
						rc.Reason = EvidenceBinaryFile
					case ref.EndLine > meta.lines:
						rc.Reason = EvidenceLineOutOfRange
						rc.MaxLine = meta.lines
					default:
						rc.Verified = true
						rc.MaxLine = meta.lines
					}
				} else {
					// Diff-only fallback when no snapshot or repository checkout is attached.
					rc.DiffOnlyBound = true
					switch {
					case diffIdx.deleted[norm]:
						rc.Reason = EvidenceFileDeleted
					case diffIdx.binary[norm]:
						rc.Reason = EvidenceBinaryFile
					case !diffIdx.inDiff[norm]:
						rc.Reason = EvidenceFileMissing
					case diffIdx.maxHead[norm] == 0:
						rc.Reason = EvidenceFileMissing
					case ref.EndLine > diffIdx.maxHead[norm]:
						rc.Reason = EvidenceLineOutOfRange
						rc.MaxLine = diffIdx.maxHead[norm]
					default:
						rc.Verified = true
						rc.MaxLine = diffIdx.maxHead[norm]
					}
				}
			}
			if rc.Verified {
				fc.VerifiedRefs++
				report.VerifiedRefs++
			} else {
				fc.UnverifiedRefs++
				fc.AllVerified = false
				report.UnverifiedRefs++
			}
			report.TotalRefs++
			fc.Refs = append(fc.Refs, rc)
		}
		if !fc.AllVerified {
			report.FindingsWithIssues++
		}
		report.Findings = append(report.Findings, fc)
	}
	return report
}

// FormatUnverifiedEvidenceSummary renders a compact deterministic summary of
// unverified citations for downstream inspection or filter context.
func FormatUnverifiedEvidenceSummary(report *EvidenceVerificationReport) string {
	if report == nil || report.UnverifiedRefs == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Deterministic evidence citation check (unverified refs):\n")
	for _, fc := range report.Findings {
		if fc.AllVerified {
			continue
		}
		for _, rc := range fc.Refs {
			if rc.Verified {
				continue
			}
			fmt.Fprintf(&b, "- finding %s: ref %s:%d-%d -> %s", fc.FindingID, rc.Ref.Path, rc.Ref.StartLine, rc.Ref.EndLine, rc.Reason)
			if rc.MaxLine > 0 {
				if rc.DiffOnlyBound {
					fmt.Fprintf(&b, " (max visible diff line is %d)", rc.MaxLine)
				} else {
					fmt.Fprintf(&b, " (file has %d lines)", rc.MaxLine)
				}
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

func isBinaryInRoot(rootDir, rel string) bool {
	if rootDir == "" || rel == "" {
		return false
	}
	f, err := os.OpenInRoot(rootDir, rel)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [8000]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return false
	}
	return bytes.IndexByte(buf[:n], 0) >= 0
}
