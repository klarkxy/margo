package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

// EvalMetrics holds the unified precision, recall, F1, latency, and token cost
// schema shared between eval/cases and AACR-Bench runs.
type EvalMetrics struct {
	MatchedExpected int     `json:"matched_expected"`
	TotalExpected   int     `json:"total_expected"`
	TotalActual     int     `json:"total_actual"`
	KnownFalseHits  int     `json:"known_false_hits"`
	KnownFalseTotal int     `json:"known_false_total"`
	Precision       float64 `json:"precision"`
	Recall          float64 `json:"recall"`
	F1              float64 `json:"f1"`
	DurationMs      int64   `json:"duration_ms"`
	TotalTokens     int     `json:"total_tokens"`
	UncachedInput   int     `json:"uncached_input"`
	CacheRead       int     `json:"cache_read"`
	CacheWrite      int     `json:"cache_write"`
	OutputTokens    int     `json:"output_tokens"`
	ReasoningTokens int     `json:"reasoning_tokens"`
	CacheHitRate    float64 `json:"cache_hit_rate"`
}

func computeEvalMetrics(matched, totalExpected, totalActual, knownFalseHits, knownFalseTotal int, durationMs int64, usage llmUsage) EvalMetrics {
	m := EvalMetrics{
		MatchedExpected: matched,
		TotalExpected:   totalExpected,
		TotalActual:     totalActual,
		KnownFalseHits:  knownFalseHits,
		KnownFalseTotal: knownFalseTotal,
		DurationMs:      durationMs,
		UncachedInput:   usage.UncachedInput,
		CacheRead:       usage.CacheRead,
		CacheWrite:      usage.CacheWrite,
		OutputTokens:    usage.Output,
		ReasoningTokens: usage.Reasoning,
		TotalTokens:     usage.UncachedInput + usage.CacheRead + usage.CacheWrite + usage.Output,
	}
	if totalActual > 0 {
		m.Precision = float64(matched) / float64(totalActual)
	}
	if totalExpected > 0 {
		m.Recall = float64(matched) / float64(totalExpected)
	}
	if m.Precision+m.Recall > 0 {
		m.F1 = 2 * m.Precision * m.Recall / (m.Precision + m.Recall)
	}
	if totalInput := usage.UncachedInput + usage.CacheRead + usage.CacheWrite; totalInput > 0 {
		m.CacheHitRate = float64(usage.CacheRead) / float64(totalInput)
	}
	return m
}

// AACRComment represents a single ground-truth or negative review comment
// exported from Alibaba-Aone/aacr-bench.
type AACRComment struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	Summary       string `json:"summary"`
	Kind          string `json:"kind"`
	Severity      string `json:"severity,omitempty"`
	FalsePositive bool   `json:"is_false_positive,omitempty"`
}

func (c *AACRComment) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID                string `json:"id"`
		CommentID         string `json:"comment_id"`
		Path              string `json:"path"`
		FilePath          string `json:"file_path"`
		File              string `json:"file"`
		StartLine         int    `json:"start_line"`
		Line              int    `json:"line"`
		LineNumber        int    `json:"line_number"`
		NewLine           int    `json:"new_line"`
		EndLine           int    `json:"end_line"`
		Summary           string `json:"summary"`
		Comment           string `json:"comment"`
		Body              string `json:"body"`
		Content           string `json:"content"`
		Message           string `json:"message"`
		DefectDescription string `json:"defect_description"`
		Kind              string `json:"kind"`
		Category          string `json:"category"`
		DefectType        string `json:"defect_type"`
		Severity          string `json:"severity"`
		IsFalsePositive   bool   `json:"is_false_positive"`
		Valid             *bool  `json:"valid"`
		Label             string `json:"label"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.ID = firstNonEmpty(raw.ID, raw.CommentID)
	c.Path = cleanSlashPath(firstNonEmpty(raw.Path, raw.FilePath, raw.File))
	c.StartLine = firstPositive(raw.StartLine, raw.Line, raw.LineNumber, raw.NewLine)
	c.EndLine = raw.EndLine
	if c.EndLine < c.StartLine {
		c.EndLine = c.StartLine
	}
	c.Summary = firstNonEmpty(raw.Summary, raw.Comment, raw.Body, raw.Content, raw.Message, raw.DefectDescription)
	c.Kind = firstNonEmpty(raw.Kind, raw.Category, raw.DefectType, "bug")
	c.Severity = strings.TrimSpace(raw.Severity)
	c.FalsePositive = raw.IsFalsePositive
	if raw.Valid != nil && !*raw.Valid {
		c.FalsePositive = true
	}
	switch strings.ToLower(strings.TrimSpace(raw.Label)) {
	case "false_positive", "fp", "invalid", "rejected", "negative":
		c.FalsePositive = true
	}
	return nil
}

// AACRSample represents one locally exported Alibaba-Aone/aacr-bench sample.
type AACRSample struct {
	ID         string        `json:"id"`
	Repo       string        `json:"repo"`
	LocalRepo  string        `json:"local_repo,omitempty"`
	PRNumber   int           `json:"pr_number,omitempty"`
	PRTitle    string        `json:"pr_title,omitempty"`
	PRBody     string        `json:"pr_body,omitempty"`
	PRAuthor   string        `json:"pr_author,omitempty"`
	Language   string        `json:"language,omitempty"`
	Base       string        `json:"base"`
	Head       string        `json:"head"`
	Patch      string        `json:"patch,omitempty"`
	Comments   []AACRComment `json:"comments"`
	KnownFalse []AACRComment `json:"known_false,omitempty"`
}

func (s *AACRSample) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID             string        `json:"id"`
		SampleID       string        `json:"sample_id"`
		InstanceID     string        `json:"instance_id"`
		Name           string        `json:"name"`
		Repo           string        `json:"repo"`
		Repository     string        `json:"repository"`
		RepoURL        string        `json:"repo_url"`
		RepoName       string        `json:"repo_name"`
		LocalRepo      string        `json:"local_repo"`
		RepoDir        string        `json:"repo_dir"`
		PRNumber       int           `json:"pr_number"`
		PullNumber     int           `json:"pull_number"`
		PRTitle        string        `json:"pr_title"`
		Title          string        `json:"title"`
		PRBody         string        `json:"pr_body"`
		Description    string        `json:"description"`
		Body           string        `json:"body"`
		PRAuthor       string        `json:"pr_author"`
		Author         string        `json:"author"`
		Language       string        `json:"language"`
		Lang           string        `json:"lang"`
		Base           string        `json:"base"`
		BaseCommit     string        `json:"base_commit"`
		BaseSHA        string        `json:"base_sha"`
		Head           string        `json:"head"`
		HeadCommit     string        `json:"head_commit"`
		HeadSHA        string        `json:"head_sha"`
		Patch          string        `json:"patch"`
		Diff           string        `json:"diff"`
		UnifiedDiff    string        `json:"unified_diff"`
		Comments       []AACRComment `json:"comments"`
		GroundTruth    []AACRComment `json:"ground_truth"`
		Expected       []AACRComment `json:"expected"`
		Defects        []AACRComment `json:"defects"`
		Issues         []AACRComment `json:"issues"`
		ReviewComments []AACRComment `json:"review_comments"`
		KnownFalse     []AACRComment `json:"known_false"`
		FalsePositives []AACRComment `json:"false_positives"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	s.Repo = firstNonEmpty(raw.Repo, raw.Repository, raw.RepoURL, raw.RepoName)
	s.LocalRepo = firstNonEmpty(raw.LocalRepo, raw.RepoDir)
	s.PRNumber = firstPositive(raw.PRNumber, raw.PullNumber)
	s.ID = firstNonEmpty(raw.ID, raw.SampleID, raw.InstanceID, raw.Name)
	if s.ID == "" && s.Repo != "" {
		if s.PRNumber > 0 {
			s.ID = fmt.Sprintf("%s#%d", s.Repo, s.PRNumber)
		} else {
			s.ID = s.Repo
		}
	}
	s.PRTitle = firstNonEmpty(raw.PRTitle, raw.Title)
	s.PRBody = firstNonEmpty(raw.PRBody, raw.Description, raw.Body)
	s.PRAuthor = firstNonEmpty(raw.PRAuthor, raw.Author)
	s.Language = firstNonEmpty(raw.Language, raw.Lang)
	s.Base = firstNonEmpty(raw.Base, raw.BaseCommit, raw.BaseSHA)
	s.Head = firstNonEmpty(raw.Head, raw.HeadCommit, raw.HeadSHA)
	s.Patch = firstNonEmpty(raw.Patch, raw.Diff, raw.UnifiedDiff)
	for _, list := range [][]AACRComment{raw.GroundTruth, raw.Expected, raw.Defects, raw.Issues, raw.Comments, raw.ReviewComments} {
		if len(list) > 0 {
			s.Comments = append([]AACRComment(nil), list...)
			break
		}
	}
	for _, list := range [][]AACRComment{raw.KnownFalse, raw.FalsePositives} {
		if len(list) > 0 {
			s.KnownFalse = append([]AACRComment(nil), list...)
			break
		}
	}
	return nil
}

// LoadAACRSamples loads locally exported Alibaba-Aone/aacr-bench samples from a
// JSON array, wrapped JSON object (samples/data/records), single JSON object,
// or newline-delimited JSONL file.
func LoadAACRSamples(datasetPath string) ([]AACRSample, error) {
	data, err := os.ReadFile(datasetPath)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%s: empty dataset", datasetPath)
	}
	if trimmed[0] == '[' {
		var samples []AACRSample
		if err := json.Unmarshal(trimmed, &samples); err != nil {
			return nil, fmt.Errorf("%s: parse JSON array: %w", datasetPath, err)
		}
		return finalizeAACRSamples(datasetPath, samples)
	}
	// Try wrapped or single JSON object before falling back to JSONL.
	if json.Valid(trimmed) {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			for _, key := range []string{"samples", "data", "records"} {
				if rawArr, ok := obj[key]; ok {
					var wrapped []AACRSample
					if err := json.Unmarshal(rawArr, &wrapped); err != nil {
						return nil, fmt.Errorf("%s: parse %q array: %w", datasetPath, key, err)
					}
					return finalizeAACRSamples(datasetPath, wrapped)
				}
			}
		}
		var single AACRSample
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("%s: parse JSON object: %w", datasetPath, err)
		}
		return finalizeAACRSamples(datasetPath, []AACRSample{single})
	}

	// JSONL: one JSON object per non-empty line.
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	var samples []AACRSample
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var sample AACRSample
		if err := json.Unmarshal(line, &sample); err != nil {
			return nil, fmt.Errorf("%s:%d: parse JSONL record: %w", datasetPath, lineNo, err)
		}
		samples = append(samples, sample)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s: scan JSONL: %w", datasetPath, err)
	}
	return finalizeAACRSamples(datasetPath, samples)
}

func finalizeAACRSamples(datasetPath string, samples []AACRSample) ([]AACRSample, error) {
	if len(samples) == 0 {
		return nil, fmt.Errorf("%s: no AACR-Bench samples found", datasetPath)
	}
	usedSanitized := map[string]int{}
	for i := range samples {
		if strings.TrimSpace(samples[i].ID) == "" {
			samples[i].ID = fmt.Sprintf("aacr-%d", i+1)
		}
		key := sanitize(samples[i].ID)
		if key == "" {
			key = fmt.Sprintf("aacr-%d", i+1)
			samples[i].ID = key
		}
		if usedSanitized[key] > 0 {
			n := usedSanitized[key] + 1
			for {
				candidate := fmt.Sprintf("%s-%d", key, n)
				if usedSanitized[candidate] == 0 {
					samples[i].ID = candidate
					usedSanitized[key] = n
					usedSanitized[candidate] = 1
					break
				}
				n++
			}
		} else {
			usedSanitized[key] = 1
		}
	}
	return samples, nil
}

// ToCase converts an AACRSample into margo-eval's unified Case schema.
func (s AACRSample) ToCase(repoRoot string) (Case, error) {
	name := strings.TrimSpace(s.ID)
	if name == "" {
		return Case{}, errors.New("AACR sample missing id")
	}
	repo := resolveAACRRepoPath(s, repoRoot)
	if repo == "" && strings.TrimSpace(s.Patch) == "" {
		return Case{}, fmt.Errorf("AACR sample %q requires either repo/local_repo or inline patch", name)
	}
	if strings.TrimSpace(s.Patch) == "" && (strings.TrimSpace(s.Base) == "" || strings.TrimSpace(s.Head) == "") {
		return Case{}, fmt.Errorf("AACR sample %q without inline patch requires base and head revisions", name)
	}

	c := Case{
		Name:        sanitize(name),
		Description: s.PRTitle,
		Repo:        repo,
		Base:        strings.TrimSpace(s.Base),
		Head:        strings.TrimSpace(s.Head),
	}
	if s.PRTitle != "" || s.PRBody != "" || s.PRAuthor != "" {
		c.PR = &CasePR{Title: s.PRTitle, Body: s.PRBody, Author: s.PRAuthor}
	}

	patchPaths := map[string]bool{}
	if strings.TrimSpace(s.Patch) != "" {
		parsed, err := diff.Parse([]byte(s.Patch))
		if err != nil {
			return Case{}, fmt.Errorf("AACR sample %q parse patch: %w", name, err)
		}
		if len(parsed.Files) == 0 {
			return Case{}, fmt.Errorf("AACR sample %q inline patch parsed 0 files (missing diff --git headers)", name)
		}
		for _, f := range parsed.Files {
			if f != nil && f.Path != "" {
				patchPaths[f.Path] = true
			}
		}
	}

	expSeq := 0
	fpSeq := 0
	addExpected := func(cm AACRComment) error {
		commentPath := normalizeAACRCommentPath(cm.Path, patchPaths)
		if commentPath == "" {
			return fmt.Errorf("AACR sample %q has comment with empty path", name)
		}
		if cm.StartLine < 1 {
			return fmt.Errorf("AACR sample %q comment on %q has invalid start_line %d", name, commentPath, cm.StartLine)
		}
		endLine := cm.EndLine
		if endLine < cm.StartLine {
			endLine = cm.StartLine
		}
		if cm.FalsePositive {
			fpSeq++
			id := cm.ID
			if id == "" {
				id = fmt.Sprintf("FP%d", fpSeq)
			}
			c.KnownFalse = append(c.KnownFalse, Expected{
				ID:        id,
				Kind:      cm.Kind,
				Path:      commentPath,
				StartLine: cm.StartLine,
				EndLine:   endLine,
				Summary:   cm.Summary,
				Source:    "aacr-bench",
			})
			return nil
		}
		expSeq++
		id := cm.ID
		if id == "" {
			id = fmt.Sprintf("A%d", expSeq)
		}
		c.Expected = append(c.Expected, Expected{
			ID:        id,
			Kind:      cm.Kind,
			Path:      commentPath,
			StartLine: cm.StartLine,
			EndLine:   endLine,
			Summary:   cm.Summary,
			Source:    "aacr-bench",
		})
		return nil
	}

	for _, cm := range s.Comments {
		if err := addExpected(cm); err != nil {
			return Case{}, err
		}
	}
	for _, cm := range s.KnownFalse {
		cm.FalsePositive = true
		if err := addExpected(cm); err != nil {
			return Case{}, err
		}
	}
	return c, nil
}

func resolveAACRRepoPath(s AACRSample, repoRoot string) string {
	if strings.TrimSpace(s.LocalRepo) != "" {
		return strings.TrimSpace(s.LocalRepo)
	}
	repo := strings.TrimSpace(s.Repo)
	if repo == "" {
		return ""
	}
	if repoRoot != "" {
		slug := strings.TrimSuffix(repo, ".git")
		slug = strings.TrimPrefix(slug, "https://github.com/")
		slug = strings.TrimPrefix(slug, "http://github.com/")
		slug = strings.TrimPrefix(slug, "git@github.com:")
		slug = strings.Trim(slug, "/")
		if slug != "" {
			candidate := filepath.Join(repoRoot, filepath.FromSlash(slug))
			if info, err := os.Stat(candidate); err == nil && info.IsDir() {
				return candidate
			}
		}
	}
	return repo
}

func diffPathSet(set *diff.Set) map[string]bool {
	paths := map[string]bool{}
	if set == nil {
		return paths
	}
	for _, f := range set.Files {
		if f != nil && f.Path != "" {
			paths[f.Path] = true
		}
	}
	return paths
}

func normalizeCasePathsAgainstDiff(evalCase Case, set *diff.Set) Case {
	paths := diffPathSet(set)
	if len(paths) == 0 {
		return evalCase
	}
	if len(evalCase.Expected) > 0 {
		out := make([]Expected, len(evalCase.Expected))
		for i, e := range evalCase.Expected {
			e.Path = normalizeAACRCommentPath(e.Path, paths)
			out[i] = e
		}
		evalCase.Expected = out
	}
	if len(evalCase.KnownFalse) > 0 {
		out := make([]Expected, len(evalCase.KnownFalse))
		for i, k := range evalCase.KnownFalse {
			k.Path = normalizeAACRCommentPath(k.Path, paths)
			out[i] = k
		}
		evalCase.KnownFalse = out
	}
	return evalCase
}

const maxSynthesizedPatchLines = 200000

func synthesizePatchFile(f *diff.File, headSide bool) (string, bool, error) {
	if f == nil || f.Binary {
		return "", false, nil
	}
	if headSide && f.Status == diff.StatusDeleted {
		return "", false, nil
	}
	if !headSide && f.Status == diff.StatusAdded {
		return "", false, nil
	}
	maxLine := 0
	linesByNum := map[int]string{}
	for _, h := range f.Hunks {
		if h == nil {
			continue
		}
		for _, l := range h.Lines {
			if headSide {
				if l.Kind != diff.LineContext && l.Kind != diff.LineAdded {
					continue
				}
				if l.HeadLine > maxSynthesizedPatchLines {
					return "", false, fmt.Errorf("patch file %q head line %d exceeds synthesis limit (%d)", f.Path, l.HeadLine, maxSynthesizedPatchLines)
				}
				if l.HeadLine >= 1 {
					linesByNum[l.HeadLine] = l.Text
					if l.HeadLine > maxLine {
						maxLine = l.HeadLine
					}
				}
			} else {
				if l.Kind != diff.LineContext && l.Kind != diff.LineRemoved {
					continue
				}
				if l.BaseLine > maxSynthesizedPatchLines {
					return "", false, fmt.Errorf("patch file %q base line %d exceeds synthesis limit (%d)", f.Path, l.BaseLine, maxSynthesizedPatchLines)
				}
				if l.BaseLine >= 1 {
					linesByNum[l.BaseLine] = l.Text
					if l.BaseLine > maxLine {
						maxLine = l.BaseLine
					}
				}
			}
		}
	}
	if maxLine == 0 {
		return "", true, nil
	}
	var b strings.Builder
	for i := 1; i <= maxLine; i++ {
		b.WriteString(linesByNum[i])
		b.WriteByte('\n')
	}
	return b.String(), true, nil
}

func safeRelativePatchPath(p string) (string, bool) {
	clean := cleanSlashPath(p)
	if clean == "" || clean == ".." || strings.HasPrefix(clean, "../") ||
		path.IsAbs(clean) || (len(clean) > 1 && clean[1] == ':') ||
		clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return "", false
	}
	return clean, true
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := gitx.Command(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// BuildOfflineInputFromAACR builds a pure-offline ReviewInput from an AACRSample
// carrying an inline unified diff/patch. It materializes an isolated temporary
// Git repository with base and head commits so read_file/grep/find_files never
// touch the caller's working directory or GitHub.
func BuildOfflineInputFromAACR(ctx context.Context, sample AACRSample) (*source.ReviewInput, func(), error) {
	if strings.TrimSpace(sample.Patch) == "" {
		return nil, nil, fmt.Errorf("AACR sample %q has no inline patch for offline mode", sample.ID)
	}
	set, err := diff.Parse([]byte(sample.Patch))
	if err != nil {
		return nil, nil, fmt.Errorf("AACR sample %q parse patch: %w", sample.ID, err)
	}
	if len(set.Files) == 0 {
		return nil, nil, fmt.Errorf("AACR sample %q inline patch parsed 0 files (missing diff --git headers)", sample.ID)
	}
	// Apply source-consistent sensitive-path stripping and binary/generated/lockfile/size exclusions.
	source.ExcludeDiffSet(set)
	tmpDir, err := os.MkdirTemp("", "margo-aacr-patch-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	fail := func(err error) (*source.ReviewInput, func(), error) {
		cleanup()
		return nil, nil, err
	}
	if err := git(ctx, tmpDir, "init", "--quiet", "--template="); err != nil {
		return fail(err)
	}
	writeFiles := func(headSide bool) error {
		for _, f := range set.Files {
			if f == nil || f.ExcludedReason == "sensitive path" || repopath.DeniedAny(f.Path, f.OldPath) {
				continue
			}
			if headSide && f.Status == diff.StatusRenamed && f.OldPath != "" && f.OldPath != f.Path {
				if oldSafe, ok := safeRelativePatchPath(f.OldPath); ok {
					_ = os.Remove(filepath.Join(tmpDir, filepath.FromSlash(oldSafe)))
				}
			}
			relPath := f.Path
			if !headSide && f.OldPath != "" {
				relPath = f.OldPath
			}
			safeRel, ok := safeRelativePatchPath(relPath)
			if !ok {
				continue
			}
			full := filepath.Join(tmpDir, filepath.FromSlash(safeRel))
			content, keep, err := synthesizePatchFile(f, headSide)
			if err != nil {
				return err
			}
			if !keep {
				_ = os.Remove(full)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	if err := writeFiles(false); err != nil {
		return fail(err)
	}
	if err := git(ctx, tmpDir, "add", "-A"); err != nil {
		return fail(err)
	}
	if err := git(ctx, tmpDir, "-c", "commit.gpgsign=false", "-c", "user.name=AACR Offline", "-c", "user.email=aacr@offline.invalid", "commit", "--quiet", "--allow-empty", "-m", "aacr base"); err != nil {
		return fail(err)
	}
	baseSHA, err := gitOutput(ctx, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return fail(err)
	}
	if err := writeFiles(true); err != nil {
		return fail(err)
	}
	if err := git(ctx, tmpDir, "add", "-A"); err != nil {
		return fail(err)
	}
	if err := git(ctx, tmpDir, "-c", "commit.gpgsign=false", "-c", "user.name=AACR Offline", "-c", "user.email=aacr@offline.invalid", "commit", "--quiet", "--allow-empty", "-m", "aacr head"); err != nil {
		return fail(err)
	}
	headSHA, err := gitOutput(ctx, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return fail(err)
	}

	input := &source.ReviewInput{
		Mode:    source.ModeRange,
		RepoDir: tmpDir,
		MainDir: tmpDir,
		Base:    baseSHA,
		Head:    headSHA,
		Diff:    set,
	}
	if sample.PRTitle != "" || sample.PRBody != "" || sample.PRAuthor != "" {
		input.PR = &source.PRRef{
			Number: sample.PRNumber,
			Title:  sample.PRTitle,
			Body:   sample.PRBody,
			Author: sample.PRAuthor,
		}
	}
	return input, cleanup, nil
}

func hasGitCommits(ctx context.Context, dir string, shas ...string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	for _, sha := range shas {
		if strings.TrimSpace(sha) == "" {
			return false
		}
		cmd, err := gitx.Command(ctx, dir, "cat-file", "-e", sha+"^{commit}")
		if err != nil || cmd.Run() != nil {
			return false
		}
	}
	return true
}

func buildFailureReport(evalCase Case, model, effort, plan string, exp review.Experiments, duration time.Duration, err error) Report {
	rep := buildReport(evalCase, model, effort, plan, duration, review.Result{})
	rep.Experiments = exp
	if err != nil {
		rep.Error = err.Error()
	}
	return rep
}

func writeFailureReportIfDir(outDir string, rep Report) {
	if outDir == "" {
		return
	}
	if err := os.MkdirAll(outDir, 0o755); err == nil {
		_ = writeReports(outDir, rep)
	}
}

// runAACRSample executes one AACR sample using a local repo when both Base and
// Head commits exist locally, falling back cleanly to an isolated temp Git repo
// built from inline sample.Patch (or prepareRepo when Patch is absent).
func runAACRSample(ctx context.Context, sample AACRSample, repoRoot, model, outDir string, opts review.Options, logSettings store.LogSettings) (Report, error) {
	started := time.Now()
	evalCase, err := sample.ToCase(repoRoot)
	if err != nil {
		rep := Report{
			Case:        sanitize(sample.ID),
			Model:       model,
			Effort:      opts.Effort,
			Plan:        opts.Plan,
			Experiments: opts.Experiments,
			Duration:    time.Since(started).String(),
			DurationMs:  time.Since(started).Milliseconds(),
			Error:       err.Error(),
		}
		writeFailureReportIfDir(outDir, rep)
		return rep, err
	}

	hasLocalCommits := hasGitCommits(ctx, evalCase.Repo, evalCase.Base, evalCase.Head)
	if strings.TrimSpace(sample.Patch) != "" && !hasLocalCommits {
		input, cleanup, err := BuildOfflineInputFromAACR(ctx, sample)
		if err != nil {
			rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), err)
			writeFailureReportIfDir(outDir, rep)
			return rep, err
		}
		defer cleanup()
		evalCase = normalizeCasePathsAgainstDiff(evalCase, input.Diff)
		opts.Input = input
		opts.DebugLogs = logSettings.Debug
		result, reviewErr := review.Run(ctx, opts)
		duration := time.Since(started)
		report := buildReport(evalCase, model, opts.Effort, opts.Plan, duration, result)
		report.Experiments = opts.Experiments
		if reviewErr != nil {
			report.Error = reviewErr.Error()
		}
		if outDir != "" {
			if err := os.MkdirAll(outDir, 0o755); err != nil {
				return report, err
			}
			if err := writeReports(outDir, report); err != nil {
				return report, err
			}
		}
		return report, reviewErr
	}

	repoDir := evalCase.Repo
	if !hasLocalCommits {
		repoDir, err = prepareRepo(ctx, evalCase)
		if err != nil {
			rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), err)
			writeFailureReportIfDir(outDir, rep)
			return rep, err
		}
	}
	writtenDir, _, reviewErr := runCaseWithNormalization(ctx, evalCase, repoDir, model, outDir, opts, logSettings, true)
	if writtenDir == "" {
		rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), reviewErr)
		writeFailureReportIfDir(outDir, rep)
		return rep, reviewErr
	}
	data, readErr := os.ReadFile(filepath.Join(writtenDir, "report.json"))
	if readErr != nil {
		rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), readErr)
		return rep, readErr
	}
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return Report{}, err
	}
	return report, reviewErr
}

// SuiteReport aggregates metrics across multiple eval/cases or AACR-Bench samples.
type SuiteReport struct {
	Dataset     string             `json:"dataset"`
	Source      string             `json:"source,omitempty"`
	Model       string             `json:"model"`
	Effort      string             `json:"effort"`
	Plan        string             `json:"plan"`
	Experiments review.Experiments `json:"experiments"`
	ErrorCases  int                `json:"error_cases,omitempty"`
	Metrics     EvalMetrics        `json:"metrics"`
	Cases       []Report           `json:"cases"`
}

func AggregateSuite(dataset, src, model, effort, plan string, exp review.Experiments, reports []Report) SuiteReport {
	var (
		matched, totalExp, totalAct, knownHits, knownTot, errorCases int
		durationMs                                                   int64
		usage                                                        llmUsage
	)
	for _, r := range reports {
		if r.Error != "" {
			errorCases++
		}
		matched += r.MatchedExpected
		totalExp += r.TotalExpected
		totalAct += r.TotalActual
		knownHits += distinctKnownFalseHits(r.KnownFalseHits)
		knownTot += r.KnownFalseTotal
		durationMs += metricsFromReport(r).DurationMs
		usage.UncachedInput += r.Usage.UncachedInput
		usage.CacheRead += r.Usage.CacheRead
		usage.CacheWrite += r.Usage.CacheWrite
		usage.Output += r.Usage.Output
		usage.Reasoning += r.Usage.Reasoning
	}
	return SuiteReport{
		Dataset:     dataset,
		Source:      src,
		Model:       model,
		Effort:      effort,
		Plan:        plan,
		Experiments: exp,
		ErrorCases:  errorCases,
		Metrics:     computeEvalMetrics(matched, totalExp, totalAct, knownHits, knownTot, durationMs, usage),
		Cases:       reports,
	}
}

func WriteSuiteReports(dir string, suite SuiteReport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(suite, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, "suite.json"), data, 0o600); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Eval suite report: %s\n\n", suite.Dataset)
	fmt.Fprintf(&b, "- model: `%s`\n- effort: `%s`\n- plan: `%s`\n- cases: %d\n", suite.Model, suite.Effort, suite.Plan, len(suite.Cases))
	fmt.Fprintf(&b, "- experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n",
		suite.Experiments.ConservativeFilter, suite.Experiments.ReasoningFirst, suite.Experiments.SearchCheckpointRounds)
	fmt.Fprintf(&b, "- precision: %.1f%% (%d/%d)\n- recall: %.1f%% (%d/%d)\n- F1: %.1f%%\n- known false positives hit: %d/%d\n- total latency: %d ms\n- total tokens: %d (cache hit rate: %.1f%%)\n\n",
		suite.Metrics.Precision*100, suite.Metrics.MatchedExpected, suite.Metrics.TotalActual,
		suite.Metrics.Recall*100, suite.Metrics.MatchedExpected, suite.Metrics.TotalExpected,
		suite.Metrics.F1*100,
		suite.Metrics.KnownFalseHits, suite.Metrics.KnownFalseTotal,
		suite.Metrics.DurationMs,
		suite.Metrics.TotalTokens, suite.Metrics.CacheHitRate*100)
	b.WriteString("## Per-case summary\n\n")
	b.WriteString("| case | precision | recall | F1 | actual | known FP | latency (ms) | tokens | error |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range suite.Cases {
		fmt.Fprintf(&b, "| %s | %.1f%% | %.1f%% | %.1f%% | %d | %d/%d | %d | %d | %s |\n",
			escapeCell(r.Case), r.Precision*100, r.Recall*100, r.F1*100, r.TotalActual,
			distinctKnownFalseHits(r.KnownFalseHits), r.KnownFalseTotal, r.DurationMs, r.TotalTokens, escapeCell(r.Error))
	}
	return os.WriteFile(filepath.Join(dir, "suite.md"), []byte(b.String()), 0o600)
}

// MetricsDelta captures treatment minus baseline differences for paired A/B evaluation.
type MetricsDelta struct {
	Precision      float64 `json:"delta_precision"`
	Recall         float64 `json:"delta_recall"`
	F1             float64 `json:"delta_f1"`
	KnownFalseHits int     `json:"delta_known_false_hits"`
	DurationMs     int64   `json:"delta_duration_ms"`
	TotalTokens    int     `json:"delta_total_tokens"`
	CacheHitRate   float64 `json:"delta_cache_hit_rate"`
}

// CaseComparison pairs a single case's baseline and treatment metrics.
type CaseComparison struct {
	Case      string       `json:"case"`
	Baseline  EvalMetrics  `json:"baseline"`
	Treatment EvalMetrics  `json:"treatment"`
	Delta     MetricsDelta `json:"delta"`
}

// ComparisonReport is the machine-readable paired A/B comparison output.
type ComparisonReport struct {
	LabelA           string             `json:"label_a"`
	LabelB           string             `json:"label_b"`
	ExperimentsA     review.Experiments `json:"experiments_a"`
	ExperimentsB     review.Experiments `json:"experiments_b"`
	PairedCases      int                `json:"paired_cases"`
	ErrorCasesA      int                `json:"error_cases_a,omitempty"`
	ErrorCasesB      int                `json:"error_cases_b,omitempty"`
	Baseline         EvalMetrics        `json:"baseline"`
	Treatment        EvalMetrics        `json:"treatment"`
	Delta            MetricsDelta       `json:"delta"`
	Cases            []CaseComparison   `json:"cases"`
	UnmatchedInAOnly []string           `json:"unmatched_in_a_only,omitempty"`
	UnmatchedInBOnly []string           `json:"unmatched_in_b_only,omitempty"`
	DuplicateInA     []string           `json:"duplicate_in_a,omitempty"`
	DuplicateInB     []string           `json:"duplicate_in_b,omitempty"`
}

func metricsFromReport(r Report) EvalMetrics {
	durMs := r.DurationMs
	if durMs == 0 && r.Duration != "" {
		if d, err := time.ParseDuration(r.Duration); err == nil {
			durMs = d.Milliseconds()
		}
	}
	return computeEvalMetrics(
		r.MatchedExpected,
		r.TotalExpected,
		r.TotalActual,
		distinctKnownFalseHits(r.KnownFalseHits),
		r.KnownFalseTotal,
		durMs,
		r.Usage,
	)
}

func diffMetrics(base, treat EvalMetrics) MetricsDelta {
	return MetricsDelta{
		Precision:      treat.Precision - base.Precision,
		Recall:         treat.Recall - base.Recall,
		F1:             treat.F1 - base.F1,
		KnownFalseHits: treat.KnownFalseHits - base.KnownFalseHits,
		DurationMs:     treat.DurationMs - base.DurationMs,
		TotalTokens:    treat.TotalTokens - base.TotalTokens,
		CacheHitRate:   treat.CacheHitRate - base.CacheHitRate,
	}
}

// CompareSuites pairs cases present in both baseline and treatment suites and
// computes aggregate and per-case deltas.
func CompareSuites(labelA, labelB string, a, b SuiteReport) ComparisonReport {
	if labelA == "" {
		labelA = "baseline"
	}
	if labelB == "" {
		labelB = "treatment"
	}
	byA := make(map[string]Report, len(a.Cases))
	var dupA []string
	for _, r := range a.Cases {
		if _, exists := byA[r.Case]; exists {
			dupA = append(dupA, r.Case)
			continue
		}
		byA[r.Case] = r
	}
	byB := make(map[string]Report, len(b.Cases))
	var dupB []string
	for _, r := range b.Cases {
		if _, exists := byB[r.Case]; exists {
			dupB = append(dupB, r.Case)
			continue
		}
		byB[r.Case] = r
	}
	sort.Strings(dupA)
	sort.Strings(dupB)
	var pairedNames []string
	var onlyA, onlyB []string
	for name := range byA {
		if _, ok := byB[name]; ok {
			pairedNames = append(pairedNames, name)
		} else {
			onlyA = append(onlyA, name)
		}
	}
	for name := range byB {
		if _, ok := byA[name]; !ok {
			onlyB = append(onlyB, name)
		}
	}
	sort.Strings(pairedNames)
	sort.Strings(onlyA)
	sort.Strings(onlyB)

	var pairedA, pairedB []Report
	cases := make([]CaseComparison, 0, len(pairedNames))
	errA, errB := 0, 0
	for _, name := range pairedNames {
		ra, rb := byA[name], byB[name]
		if ra.Error != "" {
			errA++
		}
		if rb.Error != "" {
			errB++
		}
		pairedA = append(pairedA, ra)
		pairedB = append(pairedB, rb)
		ma, mb := metricsFromReport(ra), metricsFromReport(rb)
		cases = append(cases, CaseComparison{
			Case:      name,
			Baseline:  ma,
			Treatment: mb,
			Delta:     diffMetrics(ma, mb),
		})
	}
	aggA := AggregateSuite(a.Dataset, a.Source, a.Model, a.Effort, a.Plan, a.Experiments, pairedA).Metrics
	aggB := AggregateSuite(b.Dataset, b.Source, b.Model, b.Effort, b.Plan, b.Experiments, pairedB).Metrics
	return ComparisonReport{
		LabelA:           labelA,
		LabelB:           labelB,
		ExperimentsA:     a.Experiments,
		ExperimentsB:     b.Experiments,
		PairedCases:      len(pairedNames),
		ErrorCasesA:      errA,
		ErrorCasesB:      errB,
		Baseline:         aggA,
		Treatment:        aggB,
		Delta:            diffMetrics(aggA, aggB),
		Cases:            cases,
		UnmatchedInAOnly: onlyA,
		UnmatchedInBOnly: onlyB,
		DuplicateInA:     dupA,
		DuplicateInB:     dupB,
	}
}

func RenderComparisonMarkdown(c ComparisonReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Paired A/B Eval Comparison: %s vs %s\n\n", c.LabelA, c.LabelB)
	fmt.Fprintf(&b, "- paired cases: %d\n", c.PairedCases)
	if c.ErrorCasesA > 0 || c.ErrorCasesB > 0 {
		fmt.Fprintf(&b, "- error cases: %s=%d, %s=%d\n", c.LabelA, c.ErrorCasesA, c.LabelB, c.ErrorCasesB)
	}
	if len(c.DuplicateInA) > 0 || len(c.DuplicateInB) > 0 {
		fmt.Fprintf(&b, "- duplicate case names ignored: %s=%d, %s=%d\n", c.LabelA, len(c.DuplicateInA), c.LabelB, len(c.DuplicateInB))
	}
	fmt.Fprintf(&b, "- %s experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n",
		c.LabelA, c.ExperimentsA.ConservativeFilter, c.ExperimentsA.ReasoningFirst, c.ExperimentsA.SearchCheckpointRounds)
	fmt.Fprintf(&b, "- %s experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n\n",
		c.LabelB, c.ExperimentsB.ConservativeFilter, c.ExperimentsB.ReasoningFirst, c.ExperimentsB.SearchCheckpointRounds)

	b.WriteString("## Aggregate metrics\n\n")
	fmt.Fprintf(&b, "| metric | %s | %s | delta (%s - %s) |\n|---|---|---|---|\n", c.LabelA, c.LabelB, c.LabelB, c.LabelA)
	fmt.Fprintf(&b, "| Precision | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.Precision*100, c.Treatment.Precision*100, c.Delta.Precision*100)
	fmt.Fprintf(&b, "| Recall | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.Recall*100, c.Treatment.Recall*100, c.Delta.Recall*100)
	fmt.Fprintf(&b, "| F1 | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.F1*100, c.Treatment.F1*100, c.Delta.F1*100)
	fmt.Fprintf(&b, "| Known FP hits | %d/%d | %d/%d | %+d |\n", c.Baseline.KnownFalseHits, c.Baseline.KnownFalseTotal, c.Treatment.KnownFalseHits, c.Treatment.KnownFalseTotal, c.Delta.KnownFalseHits)
	fmt.Fprintf(&b, "| Latency (ms) | %d | %d | %+d |\n", c.Baseline.DurationMs, c.Treatment.DurationMs, c.Delta.DurationMs)
	fmt.Fprintf(&b, "| Total tokens | %d | %d | %+d |\n", c.Baseline.TotalTokens, c.Treatment.TotalTokens, c.Delta.TotalTokens)
	fmt.Fprintf(&b, "| Cache hit rate | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.CacheHitRate*100, c.Treatment.CacheHitRate*100, c.Delta.CacheHitRate*100)

	b.WriteString("\n## Per-case paired breakdown\n\n")
	fmt.Fprintf(&b, "| case | %s F1 | %s F1 | delta F1 | delta P | delta R | delta tokens | delta latency (ms) |\n|---|---|---|---|---|---|---|---|\n", c.LabelA, c.LabelB)
	for _, row := range c.Cases {
		fmt.Fprintf(&b, "| %s | %.1f%% | %.1f%% | %+.1f%% | %+.1f%% | %+.1f%% | %+d | %+d |\n",
			escapeCell(row.Case), row.Baseline.F1*100, row.Treatment.F1*100,
			row.Delta.F1*100, row.Delta.Precision*100, row.Delta.Recall*100,
			row.Delta.TotalTokens, row.Delta.DurationMs)
	}
	return b.String()
}

func WriteComparisonReports(dir string, c ComparisonReport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, "comparison.json"), data, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "comparison.md"), []byte(RenderComparisonMarkdown(c)), 0o600)
}

func loadSuiteOrReport(target string) (SuiteReport, error) {
	info, err := os.Stat(target)
	if err != nil {
		return SuiteReport{}, err
	}
	if info.IsDir() {
		suiteFile := filepath.Join(target, "suite.json")
		if _, err := os.Stat(suiteFile); err == nil {
			target = suiteFile
		} else {
			target = filepath.Join(target, "report.json")
		}
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return SuiteReport{}, err
	}
	var probe struct {
		Dataset string            `json:"dataset"`
		Cases   []json.RawMessage `json:"cases"`
	}
	if err := json.Unmarshal(data, &probe); err == nil && (probe.Cases != nil || probe.Dataset != "") {
		var suite SuiteReport
		if err := json.Unmarshal(data, &suite); err != nil {
			return SuiteReport{}, err
		}
		return suite, nil
	}
	var single Report
	if err := json.Unmarshal(data, &single); err != nil {
		return SuiteReport{}, err
	}
	if single.Case == "" {
		return SuiteReport{}, fmt.Errorf("%s: unrecognized eval report JSON", target)
	}
	return AggregateSuite("single", target, single.Model, single.Effort, single.Plan, single.Experiments, []Report{single}), nil
}

func bindExperimentFlags(fs *flag.FlagSet) *review.Experiments {
	var exp review.Experiments
	fs.BoolVar(&exp.ConservativeFilter, "conservative-filter", false, "enable opt-in conservative secondary filter after dedupe (default off)")
	fs.BoolVar(&exp.ReasoningFirst, "reasoning-first", false, "enable opt-in reasoning-before-decision task JSON schemas (default off)")
	fs.IntVar(&exp.SearchCheckpointRounds, "search-checkpoint", 0, "enable opt-in search-checkpoint user nudge after N read-only search rounds on multi-file reviews (0 = off)")
	return &exp
}

func runAACRCommand(args []string) int {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, "usage: margo-eval aacr <dataset.json|jsonl> [--limit N] [--repo-root DIR] [--model M] [--effort E] [--plan survey|groups] [--timeout DURATION] [--out DIR] [--conservative-filter] [--reasoning-first] [--search-checkpoint N]\n")
		return 2
	}
	datasetPath := args[0]
	fs := flag.NewFlagSet("aacr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	limitFlag := fs.Int("limit", 0, "maximum number of samples to run (0 = all)")
	repoRootFlag := fs.String("repo-root", "", "local directory root containing cloned repositories for offline AACR evaluation")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode")
	timeoutFlag := fs.String("timeout", "", "active review time limit")
	outFlag := fs.String("out", "", "output directory")
	expFlags := bindExperimentFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	samples, err := LoadAACRSamples(datasetPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *limitFlag > 0 && *limitFlag < len(samples) {
		samples = samples[:*limitFlag]
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	settings, err := store.ResolveRun(cfg, nil, nil, store.RunFlags{Model: *modelFlag, Effort: *effortFlag, Timeout: *timeoutFlag})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	planMode := cfg.Plan
	if *planFlag != "" {
		planMode = *planFlag
	}
	if planMode == "" {
		planMode = "survey"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	resolved, err := llm.ClientForModel(ctx, cfg, settings.Model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	outDir := *outFlag
	if outDir == "" {
		cache, cacheErr := store.CacheDir()
		if cacheErr != nil {
			fmt.Fprintln(os.Stderr, cacheErr)
			return 1
		}
		outDir = filepath.Join(cache, "eval", "aacr", fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), sanitize(settings.Model)))
	}
	reports := make([]Report, 0, len(samples))
	hadErr := false
	for _, sample := range samples {
		sampleOut := filepath.Join(outDir, "cases", sanitize(sample.ID))
		rep, runErr := runAACRSample(ctx, sample, *repoRootFlag, settings.Model, sampleOut, review.Options{
			Client:        resolved.Client,
			Model:         resolved.Model,
			EndpointModel: settings.Model,
			Effort:        settings.Effort,
			Language:      cfg.Language,
			Plan:          planMode,
			Pool:          evalWorkerPool(cfg),
			MaxGroups:     store.IntensityMaxGroups(store.ResolveIntensity(cfg.Intensity, "")),
			ContextWindow: resolved.ContextWindow,
			IdleTimeout:   settings.IdleTimeout,
			Timeout:       settings.Timeout,
			Experiments:   *expFlags,
		}, logSettings)
		if runErr != nil {
			hadErr = true
			fmt.Fprintf(os.Stderr, "sample %s error: %v\n", sample.ID, runErr)
		}
		reports = append(reports, rep)
	}
	suite := AggregateSuite("aacr-bench", datasetPath, settings.Model, settings.Effort, planMode, *expFlags, reports)
	if err := WriteSuiteReports(outDir, suite); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("suite report: %s\n", outDir)
	if hadErr {
		return 1
	}
	return 0
}

func runCompareCommand(args []string) int {
	if len(args) < 2 {
		fmt.Fprint(os.Stderr, "usage: margo-eval compare <baseline-report-or-dir> <treatment-report-or-dir> [--label-a baseline] [--label-b treatment] [--out DIR]\n")
		return 2
	}
	pathA, pathB := args[0], args[1]
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	labelA := fs.String("label-a", "baseline", "label for baseline run")
	labelB := fs.String("label-b", "treatment", "label for treatment run")
	outFlag := fs.String("out", "", "optional output directory for comparison.json and comparison.md")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	suiteA, err := loadSuiteOrReport(pathA)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	suiteB, err := loadSuiteOrReport(pathB)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	comparison := CompareSuites(*labelA, *labelB, suiteA, suiteB)
	if *outFlag != "" {
		if err := WriteComparisonReports(*outFlag, comparison); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("comparison report: %s\n", *outFlag)
		return 0
	}
	fmt.Print(RenderComparisonMarkdown(comparison))
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func cleanSlashPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	slashed = strings.TrimPrefix(slashed, "./")
	clean := path.Clean(slashed)
	if clean == "." {
		return ""
	}
	return clean
}

// normalizeAACRCommentPath preserves legitimate repository paths like "a/b/foo.go",
// stripping a single git diff prefix ("a/" or "b/") only when the stripped path
// matches a file in the sample's inline patch while the unstripped path does not.
func normalizeAACRCommentPath(p string, patchPaths map[string]bool) string {
	clean := cleanSlashPath(p)
	if clean == "" || len(patchPaths) == 0 || patchPaths[clean] {
		return clean
	}
	for _, prefix := range []string{"a/", "b/"} {
		if strings.HasPrefix(clean, prefix) {
			if stripped := strings.TrimPrefix(clean, prefix); patchPaths[stripped] {
				return stripped
			}
		}
	}
	return clean
}
