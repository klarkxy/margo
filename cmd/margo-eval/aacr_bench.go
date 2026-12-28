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
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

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
	flat       bool
}

func (s *AACRSample) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	flat, err := isAACRRow(fields)
	if err != nil {
		return err
	}
	if flat {
		return s.decodeRow(data)
	}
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
	*s = AACRSample{}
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
	// Preserve whitespace on the last patch line, including in its digest.
	for _, patch := range []string{raw.Patch, raw.Diff, raw.UnifiedDiff} {
		if strings.TrimSpace(patch) != "" {
			s.Patch = patch
			break
		}
	}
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
	samples = groupAACRRows(samples)
	usedSanitized := map[string]int{}
	for i := range samples {
		if strings.TrimSpace(samples[i].ID) == "" {
			samples[i].ID = fmt.Sprintf("aacr-%d", i+1)
		}
		key := sanitize(samples[i].ID)
		if key == "" || !filepath.IsLocal(key) || strings.HasSuffix(key, ".") {
			key = fmt.Sprintf("aacr-%d", i+1)
			samples[i].ID = key
		}
		// Avoid overwriting case directories on case-insensitive filesystems.
		folded := strings.ToLower(key)
		if usedSanitized[folded] > 0 {
			n := usedSanitized[folded] + 1
			for {
				candidate := fmt.Sprintf("%s-%d", key, n)
				if usedSanitized[strings.ToLower(candidate)] == 0 {
					samples[i].ID = candidate
					usedSanitized[folded] = n
					usedSanitized[strings.ToLower(candidate)] = 1
					break
				}
				n++
			}
		} else {
			usedSanitized[folded] = 1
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
	if repo == "" && (strings.TrimSpace(s.LocalRepo) != "" || strings.TrimSpace(s.Repo) != "") {
		return Case{}, fmt.Errorf("AACR sample %q: invalid repository path or outside --repo-root", name)
	}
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

	// Generated IDs must not collide with explicit IDs later in the export.
	reserved := make(map[string]bool)
	for _, group := range [][]AACRComment{s.Comments, s.KnownFalse} {
		for _, cm := range group {
			reserved[strings.TrimSpace(cm.ID)] = true
		}
	}
	sequence := make(map[string]int)
	labelID := func(id, prefix string) string {
		sequence[prefix]++
		if strings.TrimSpace(id) != "" {
			return id
		}
		for {
			next := fmt.Sprintf("%s%d", prefix, sequence[prefix])
			if !reserved[next] {
				return next
			}
			sequence[prefix]++
		}
	}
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
			c.KnownFalse = append(c.KnownFalse, Expected{
				ID:        labelID(cm.ID, "FP"),
				Kind:      cm.Kind,
				Path:      commentPath,
				StartLine: cm.StartLine,
				EndLine:   endLine,
				Summary:   cm.Summary,
				Source:    "aacr-bench",
			})
			return nil
		}
		c.Expected = append(c.Expected, Expected{
			ID:        labelID(cm.ID, "A"),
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

// Only an absent .git permits trying another layout. Leave inaccessible
// entries and dangling links for snapshotSource to diagnose in place.
func missingCheckout(repo string) bool {
	_, err := os.Lstat(filepath.Join(repo, ".git"))
	return os.IsNotExist(err)
}

func resolveAACRRepoPath(s AACRSample, repoRoot string) string {
	if local := strings.TrimSpace(s.LocalRepo); local != "" {
		if repoRoot == "" {
			return local
		}
		root, err := filepath.Abs(repoRoot)
		if err != nil {
			return ""
		}
		cwdPath, err := filepath.Abs(local)
		if err != nil {
			return ""
		}
		// Prefer an existing legacy CWD-relative checkout inside the root.
		// An absolute checkout may use the physical path of a linked root.
		rel, err := filepath.Rel(root, cwdPath)
		if err == nil && filepath.IsLocal(rel) {
			if filepath.IsAbs(local) || !missingCheckout(cwdPath) {
				return filepath.Join(repoRoot, rel)
			}
		}
		if filepath.IsAbs(local) && !strings.HasPrefix(strings.ReplaceAll(local, "\\", "/"), "//") && checkSnapshotPath(root, cwdPath) == nil {
			return cwdPath
		}
		if !filepath.IsLocal(local) {
			return ""
		}
		return filepath.Join(repoRoot, local)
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
		if !filepath.IsLocal(slug) || slug == "." || strings.Contains(slug, "\\") || path.Clean(slug) != slug {
			return ""
		}
		candidate := filepath.Join(repoRoot, filepath.FromSlash(slug))
		if !missingCheckout(candidate) {
			return candidate
		}
		// The official snapshot tarballs use owner__repo as their top directory.
		return filepath.Join(repoRoot, strings.ReplaceAll(slug, "/", "__"))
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

// BuildOfflineInputFromAACR builds a pure-offline ReviewInput from an AACRSample
// carrying an inline unified diff/patch. It materializes an isolated temporary
// Git repository with base and head commits so read_file/grep/find_files never
// touch the caller's working directory or GitHub.
func BuildOfflineInputFromAACR(ctx context.Context, sample AACRSample) (*source.ReviewInput, func(), error) {
	if err := checkSnapshotEnv(); err != nil {
		return nil, nil, err
	}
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
// built from inline sample.Patch. Never clone or fetch an external dataset URL.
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

	var repoDir string
	var release func()
	var localErr error
	if evalCase.Repo != "" && evalCase.Base != "" && evalCase.Head != "" {
		repoDir, release, localErr = localSnapshot(ctx, evalCase.Repo, repoRoot, &evalCase)
	} else if repoRoot != "" && evalCase.Repo != "" {
		_, localErr = snapshotSource(ctx, evalCase.Repo, repoRoot)
	}
	if repoDir == "" && strings.TrimSpace(sample.Patch) != "" && (localErr == nil || errors.Is(localErr, errSnapshotUnavailable)) {
		var warning string
		if localErr != nil {
			warning = "inline patch fallback: " + localErr.Error()
		}
		input, cleanup, err := BuildOfflineInputFromAACR(ctx, sample)
		if err != nil {
			rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), err)
			rep.SnapshotWarning = warning
			writeFailureReportIfDir(outDir, rep)
			return rep, err
		}
		defer cleanup()
		evalCase = normalizeCasePathsAgainstDiff(evalCase, input.Diff)
		opts.Input = input
		opts.DebugLogs = logSettings.Debug
		report, reviewErr := measureReview(ctx, evalCase, model, opts, sample.Patch)
		report.SnapshotWarning = warning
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

	if localErr != nil {
		rep := buildFailureReport(evalCase, model, opts.Effort, opts.Plan, opts.Experiments, time.Since(started), localErr)
		writeFailureReportIfDir(outDir, rep)
		return rep, localErr
	}
	defer release()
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

func bindExperimentFlags(fs *flag.FlagSet) *review.Experiments {
	var exp review.Experiments
	fs.BoolVar(&exp.ConservativeFilter, "conservative-filter", false, "enable conservative secondary filter after dedupe in eval runs (default off for A/B baselines; default on in normal reviews)")
	fs.BoolVar(&exp.ReasoningFirst, "reasoning-first", false, "enable opt-in reasoning-before-decision task JSON schemas (default off)")
	fs.IntVar(&exp.SearchCheckpointRounds, "search-checkpoint", 0, "enable opt-in search-checkpoint user nudge after N read-only search rounds on multi-file reviews (0 = off)")
	return &exp
}

func runAACRCommand(args []string) int {
	if len(args) < 1 {
		fmt.Fprint(os.Stderr, "usage: margo-eval aacr <dataset.json|jsonl> [--sample ID] [--limit N] [--repo-root DIR] [--model M] [--effort E] [--plan survey|groups] [--timeout DURATION] [--out DIR] [--conservative-filter] [--reasoning-first] [--search-checkpoint N]\n")
		return 2
	}
	datasetPath := args[0]
	fs := flag.NewFlagSet("aacr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	sampleFlag := nonBlankFlag(fs, "sample", "run just this case ID, after grouping flat comments by PR and revisions")
	limitFlag := fs.Int("limit", 0, "maximum number of samples to run (0 = all)")
	repoRootFlag := nonBlankFlag(fs, "repo-root", "local directory root containing cloned repositories for offline AACR evaluation")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode")
	timeoutFlag := fs.String("timeout", "", "active review time limit")
	outFlag := fs.String("out", "", "output directory")
	expFlags := bindExperimentFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *limitFlag < 0 || expFlags.SearchCheckpointRounds < 0 {
		fs.Usage()
		return 2
	}
	samples, err := LoadAACRSamples(datasetPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	samples, err = selectAACRSample(samples, *sampleFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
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
			SurveyTurns:   cfg.SurveyTurns,
			ReviewerTurns: cfg.ReviewerTurns,
			Pool:          evalWorkerPool(cfg),
			ContextWindow: resolved.ContextWindow,
			IdleTimeout:   settings.IdleTimeout,
			Timeout:       settings.Timeout,
			Experiments:   *expFlags,
		}, logSettings)
		if rep.SnapshotWarning != "" {
			fmt.Fprintf(os.Stderr, "sample %s warning: %s\n", sample.ID, rep.SnapshotWarning)
		}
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
