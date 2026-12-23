package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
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

func normalizeEvidencePathForInput(raw string, input *source.ReviewInput) string {
	if norm := normalizeEvidencePath(raw); norm != "" {
		return norm
	}
	if input == nil || strings.TrimSpace(input.RepoDir) == "" || strings.TrimSpace(raw) == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	slashed := strings.ReplaceAll(raw, "\\", "/")
	isAbs := filepath.IsAbs(raw) || pathpkg.IsAbs(slashed) || (len(slashed) > 1 && slashed[1] == ':')
	if !isAbs {
		return ""
	}
	rootAbs, err := filepath.Abs(input.RepoDir)
	if err != nil {
		return ""
	}
	targetAbs, err := filepath.Abs(filepath.FromSlash(slashed))
	if err != nil {
		return ""
	}
	if resolvedRoot, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = resolvedRoot
	}
	if resolvedTarget, err := filepath.EvalSymlinks(targetAbs); err == nil {
		targetAbs = resolvedTarget
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return ""
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "." || relSlash == ".." || strings.HasPrefix(relSlash, "../") || filepath.IsAbs(rel) {
		return ""
	}
	return normalizeEvidencePath(relSlash)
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

type headInterval struct {
	start int
	end   int
}

type diffEvidenceIndex struct {
	deleted       map[string]bool
	binary        map[string]bool
	inDiff        map[string]bool
	headIntervals map[string][]headInterval
	maxHead       map[string]int
}

func mergeHeadIntervals(intervals []headInterval) []headInterval {
	if len(intervals) <= 1 {
		return intervals
	}
	sort.Slice(intervals, func(i, j int) bool {
		if intervals[i].start != intervals[j].start {
			return intervals[i].start < intervals[j].start
		}
		return intervals[i].end < intervals[j].end
	})
	merged := intervals[:0]
	for _, iv := range intervals {
		if len(merged) == 0 || iv.start > merged[len(merged)-1].end+1 {
			merged = append(merged, iv)
		} else if iv.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = iv.end
		}
	}
	return merged
}

func buildDiffEvidenceIndex(input *source.ReviewInput) diffEvidenceIndex {
	idx := diffEvidenceIndex{
		deleted:       map[string]bool{},
		binary:        map[string]bool{},
		inDiff:        map[string]bool{},
		headIntervals: map[string][]headInterval{},
		maxHead:       map[string]int{},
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
			for _, h := range f.Hunks {
				if h == nil || h.HeadCount <= 0 {
					continue
				}
				minLine, maxLine := 0, 0
				for _, line := range h.Lines {
					if line.Kind != diff.LineContext && line.Kind != diff.LineAdded {
						continue
					}
					if line.HeadLine < 1 {
						continue
					}
					if minLine == 0 || line.HeadLine < minLine {
						minLine = line.HeadLine
					}
					if line.HeadLine > maxLine {
						maxLine = line.HeadLine
					}
				}
				if minLine == 0 && h.HeadStart >= 1 {
					minLine = h.HeadStart
					maxLine = h.HeadStart + h.HeadCount - 1
				}
				if minLine >= 1 && maxLine >= minLine {
					idx.headIntervals[norm] = append(idx.headIntervals[norm], headInterval{start: minLine, end: maxLine})
					if maxLine > idx.maxHead[norm] {
						idx.maxHead[norm] = maxLine
					}
				}
			}
		}
	}
	for p, ivs := range idx.headIntervals {
		idx.headIntervals[p] = mergeHeadIntervals(ivs)
	}
	return idx
}

func (idx diffEvidenceIndex) overlapsHunk(path string, start, end int) bool {
	for _, iv := range idx.headIntervals[path] {
		if start <= iv.end && iv.start <= end {
			return true
		}
	}
	return false
}

func (idx diffEvidenceIndex) coversRange(path string, start, end int) bool {
	for _, iv := range idx.headIntervals[path] {
		if iv.start <= start && end <= iv.end {
			return true
		}
	}
	return false
}

func cloneIsolatedSnapshot(s *layerfs.Snapshot) *layerfs.Snapshot {
	if s == nil {
		return nil
	}
	// Copy only exported config fields (fresh mutex, nil failure, nil cancel) so
	// strict backend errors during post-review evidence checks never poison the
	// review's shared Snapshot.Err().
	return &layerfs.Snapshot{
		Client:  s.Client,
		Project: s.Project,
		Base:    s.Base,
		Head:    s.Head,
		GitDir:  s.GitDir,
		BaseSHA: s.BaseSHA,
		HeadSHA: s.HeadSHA,
		Root:    s.Root,
		Backend: s.Backend,
	}
}

func findFileStatsTool(input *source.ReviewInput, existing []agent.Tool) agent.Tool {
	if input == nil || (input.Snapshot == nil && input.RepoDir == "") {
		return nil
	}
	// Never reuse a shared tool backed by input.Snapshot when Snapshot != nil;
	// use an isolated Snapshot copy so strict backend errors stay local.
	if input.Snapshot == nil {
		for _, t := range existing {
			if t.Name() == "file_stats" {
				return t
			}
		}
	}
	env := tools.Env{
		Snapshot:       cloneIsolatedSnapshot(input.Snapshot),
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
	fileStatsLinesSuffixRe  = regexp.MustCompile(`:\s+(\d+)\s+lines?,\s+\d+\s+characters?,\s+\d+\s+bytes,\s+longest line\s+\d+\s+chars$`)
	fileStatsBinarySuffixRe = regexp.MustCompile(`:\s+binary file,\s+\d+\s+bytes$`)
)

func isToolNoteLine(trimmed string) bool {
	return strings.HasPrefix(trimmed, "[dependency fallback:") ||
		strings.HasPrefix(trimmed, "[adjusted:") ||
		strings.HasPrefix(trimmed, "[note:") ||
		strings.HasPrefix(trimmed, "[path ") ||
		trimmed == "[output truncated]"
}

func parseFileStatsOutputForPath(output, expectedRel string) (snapshotFileMeta, bool) {
	if strings.Contains(output, "[dependency fallback:") {
		return snapshotFileMeta{exists: false}, true
	}
	matchLine := func(trimmed string) (snapshotFileMeta, bool) {
		if expectedRel != "" && strings.HasPrefix(trimmed, expectedRel+": ") {
			rest := trimmed[len(expectedRel):]
			if fileStatsBinarySuffixRe.MatchString(rest) {
				return snapshotFileMeta{exists: true, binary: true}, true
			}
			if m := fileStatsLinesSuffixRe.FindStringSubmatch(rest); len(m) == 2 {
				if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
					return snapshotFileMeta{exists: true, lines: n}, true
				}
			}
		}
		if fileStatsBinarySuffixRe.MatchString(trimmed) {
			return snapshotFileMeta{exists: true, binary: true}, true
		}
		if m := fileStatsLinesSuffixRe.FindStringSubmatch(trimmed); len(m) == 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
				return snapshotFileMeta{exists: true, lines: n}, true
			}
		}
		return snapshotFileMeta{}, false
	}
	for line := range strings.Lines(output) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isToolNoteLine(trimmed) {
			continue
		}
		if meta, ok := matchLine(trimmed); ok {
			return meta, true
		}
	}
	return snapshotFileMeta{}, false
}

func isFileNotFoundToolError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, fs.ErrNotExist) || layerfs.IsCode(err, "NotFound") {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file or directory") ||
		strings.Contains(msg, "the system cannot find the file specified") ||
		strings.Contains(msg, "the system cannot find the path specified") ||
		strings.Contains(msg, "file does not exist")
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
		meta, ok := parseFileStatsOutputForPath(out, norm)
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
			norm := normalizeEvidencePathForInput(ref.Path, input)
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
					case len(diffIdx.headIntervals[norm]) == 0:
						rc.Reason = EvidenceFileMissing
					case !diffIdx.coversRange(norm, ref.StartLine, ref.EndLine):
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
