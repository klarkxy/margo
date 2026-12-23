package review

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/prompts"
)

// DefaultChecklistByteCap caps rendered checklists per group or task prompt.
const DefaultChecklistByteCap = 12 * 1024

const (
	sniffReadLimit         = 64 * 1024
	sniffGitTimeout        = 5 * time.Second
	maxBraceExpansions     = 64
	checklistTruncateNote  = "\n[checklist truncated due to size limit]"
	checklistOmittedNotice = "\n[additional checklists omitted due to size limit]"
)

type builtinRuleSpec struct {
	patterns []string
	doc      string
	sniffM   bool
}

var builtinRuleSpecs = []builtinRuleSpec{
	{
		patterns: []string{
			".github/workflows/**/*.{yml,yaml}",
			".github/actions/**/action.{yml,yaml}",
		},
		doc: "checklists/github_actions.md",
	},
	{
		patterns: []string{
			"**/go.mod",
			"**/package.json",
			"**/cargo.toml",
			"**/pyproject.toml",
			"**/requirements*.txt",
			"**/pom.xml",
			"**/build.gradle",
			"**/build.gradle.kts",
			"**/composer.json",
			"**/gemfile",
		},
		doc: "checklists/manifests.md",
	},
	{
		patterns: []string{
			"**/dockerfile",
			"**/dockerfile.*",
			"**/*.dockerfile",
		},
		doc: "checklists/docker_yaml.md",
	},
	{
		patterns: []string{"**/*.go"},
		doc:      "checklists/go.md",
	},
	{
		patterns: []string{"**/*.{ts,tsx,js,jsx,mjs,cjs,mts,cts}"},
		doc:      "checklists/ts_js.md",
	},
	{
		patterns: []string{"**/*.{py,pyi}"},
		doc:      "checklists/python.md",
	},
	{
		patterns: []string{"**/*.rs"},
		doc:      "checklists/rust.md",
	},
	{
		patterns: []string{"**/*.java"},
		doc:      "checklists/java.md",
	},
	{
		patterns: []string{"**/*.{c,h,cc,cpp,cxx,hh,hpp,hxx}"},
		doc:      "checklists/c_cpp.md",
	},
	{
		patterns: []string{"**/*.mm"},
		doc:      "checklists/objc.md",
	},
	{
		patterns: []string{"**/*.m"},
		doc:      "checklists/matlab.md",
		sniffM:   true,
	},
	{
		patterns: []string{"**/*.sql"},
		doc:      "checklists/sql.md",
	},
	{
		patterns: []string{"**/*.{tf,tofu,hcl,tfvars}"},
		doc:      "checklists/terraform.md",
	},
	{
		patterns: []string{"**/*.{proto,graphql,gql}"},
		doc:      "checklists/protobuf_graphql.md",
	},
	{
		patterns: []string{"**/*.{yml,yaml}"},
		doc:      "checklists/docker_yaml.md",
	},
}

type compiledBuiltinRule struct {
	patterns []string
	content  string
	sniffM   bool
}

type builtinChecklistSet struct {
	rules   []compiledBuiltinRule
	objcDoc string
}

var (
	builtinOnce sync.Once
	builtinSet  builtinChecklistSet
)

func loadBuiltinChecklists() builtinChecklistSet {
	builtinOnce.Do(func() {
		readDoc := func(name string) string {
			data, err := prompts.FS.ReadFile(name)
			if err != nil {
				panic(fmt.Errorf("missing embedded checklist %s: %w", name, err))
			}
			return strings.TrimSpace(string(data))
		}
		set := builtinChecklistSet{
			objcDoc: readDoc("checklists/objc.md"),
			rules:   make([]compiledBuiltinRule, 0, len(builtinRuleSpecs)),
		}
		for _, spec := range builtinRuleSpecs {
			set.rules = append(set.rules, compiledBuiltinRule{
				patterns: spec.patterns,
				content:  readDoc(spec.doc),
				sniffM:   spec.sniffM,
			})
		}
		builtinSet = set
	})
	return builtinSet
}

// ChecklistResolver resolves per-file checklists with deterministic matching,
// stateless .m content sniffing, and optional repository-local overrides.
type ChecklistResolver struct {
	builtins        builtinChecklistSet
	disableBuiltins bool
	overrides       []source.ChecklistRule
	peek            func(path string) string
}

func defaultChecklistResolver() *ChecklistResolver {
	return &ChecklistResolver{
		builtins: loadBuiltinChecklists(),
	}
}

// NewChecklistResolver constructs a stateless resolver backed by the embedded
// checklists, optional repo-local overrides, and a safe file peeker for .m files.
func NewChecklistResolver(input *source.ReviewInput, disableBuiltins bool) *ChecklistResolver {
	r := &ChecklistResolver{
		builtins:        loadBuiltinChecklists(),
		disableBuiltins: disableBuiltins,
	}
	if input != nil {
		if input.Checklists != nil {
			if input.Checklists.DisableBuiltins {
				r.disableBuiltins = true
			}
			r.overrides = input.Checklists.Rules
		}
		r.peek = newInputPeeker(input)
	}
	return r
}

// Resolve returns the effective checklist text for a single repository-relative
// path, or "" if no checklist applies. Repository-local overrides outrank the
// built-in layer (including .m content sniffing).
func (r *ChecklistResolver) Resolve(path string) string {
	norm := normalizeMatchPath(path)
	if norm == "" {
		return ""
	}
	for _, ov := range r.overrides {
		if matchGlob(ov.Path, norm) {
			repoRule := strings.TrimSpace(ov.Rule)
			if !ov.MergeBuiltin {
				return repoRule
			}
			builtin := r.resolveBuiltin(norm)
			return mergeChecklists(repoRule, builtin)
		}
	}
	return r.resolveBuiltin(norm)
}

func (r *ChecklistResolver) resolveBuiltin(normPath string) string {
	if r.disableBuiltins {
		return ""
	}
	for _, rule := range r.builtins.rules {
		for _, pat := range rule.patterns {
			if matchGlob(pat, normPath) {
				if rule.sniffM && r.sniffsAsObjC(normPath) {
					return r.builtins.objcDoc
				}
				return rule.content
			}
		}
	}
	return ""
}

func (r *ChecklistResolver) sniffsAsObjC(path string) bool {
	if !strings.HasSuffix(strings.ToLower(path), ".m") || r.peek == nil {
		return false
	}
	return looksLikeObjC(r.peek(path))
}

func mergeChecklists(repoRule, builtinRule string) string {
	if repoRule == "" {
		return builtinRule
	}
	if builtinRule == "" {
		return repoRule
	}
	return "### Repository checklist overrides (higher precedence)\n\n" +
		repoRule +
		"\n\n### Built-in checklist\n\n" +
		builtinRule
}

// ResolveForPaths resolves, deduplicates, and formats checklists for a set of
// paths deterministically within byteCap bytes. Single-checklist groups render
// bare text; multi-checklist groups wrap each unique checklist in
// <rules for="a.go, b.go">...</rules>.
func (r *ChecklistResolver) ResolveForPaths(paths []string, byteCap int) string {
	if len(paths) == 0 {
		return ""
	}
	if byteCap <= 0 {
		byteCap = DefaultChecklistByteCap
	}

	sorted := make([]string, 0, len(paths))
	for _, p := range paths {
		if norm := normalizeMatchPath(p); norm != "" {
			sorted = append(sorted, norm)
		}
	}
	if len(sorted) == 0 {
		return ""
	}
	sort.Strings(sorted)
	sorted = slices.Compact(sorted)

	type ruleBlock struct {
		rule  string
		paths []string
	}
	var blocks []ruleBlock
	index := make(map[string]int, len(sorted))
	for _, p := range sorted {
		rule := strings.TrimSpace(r.Resolve(p))
		if rule == "" {
			continue
		}
		if i, ok := index[rule]; ok {
			blocks[i].paths = append(blocks[i].paths, p)
			continue
		}
		index[rule] = len(blocks)
		blocks = append(blocks, ruleBlock{rule: rule, paths: []string{p}})
	}
	if len(blocks) == 0 {
		return ""
	}
	if len(blocks) == 1 {
		return truncateToBytes(blocks[0].rule, byteCap, checklistTruncateNote)
	}

	rendered := make([]string, len(blocks))
	for i, b := range blocks {
		rendered[i] = formatRuleBlock(b.paths, b.rule)
	}
	full := strings.Join(rendered, "\n")
	if len(full) <= byteCap {
		return full
	}

	// Keep whole <rules for="..."> blocks in deterministic order while reserving
	// room for the omission notice whenever at least one trailing block is dropped.
	var sb strings.Builder
	kept := 0
	for i, block := range rendered {
		sep := ""
		if kept > 0 {
			sep = "\n"
		}
		omission := ""
		if i < len(rendered)-1 {
			omission = checklistOmittedNotice
		}
		if sb.Len()+len(sep)+len(block)+len(omission) <= byteCap {
			sb.WriteString(sep)
			sb.WriteString(block)
			kept++
			continue
		}
		break
	}
	if kept > 0 {
		if kept < len(rendered) && sb.Len()+len(checklistOmittedNotice) <= byteCap {
			sb.WriteString(checklistOmittedNotice)
		}
		return sb.String()
	}

	// Even the first block exceeds byteCap: truncate its body inside its <rules>
	// wrapper so the path scope remains explicit and total length stays <= byteCap.
	first := blocks[0]
	openTag := "<rules for=\"" + escapeXMLAttr(strings.Join(first.paths, ", ")) + "\">\n"
	closeTag := "\n</rules>"
	overhead := len(openTag) + len(closeTag) + len(checklistOmittedNotice)
	if overhead < byteCap {
		bodyCap := byteCap - overhead
		return openTag + truncateToBytes(first.rule, bodyCap, checklistTruncateNote) + closeTag + checklistOmittedNotice
	}
	return truncateToBytes(rendered[0], byteCap, "")
}

func formatRuleBlock(paths []string, rule string) string {
	return "<rules for=\"" + escapeXMLAttr(strings.Join(paths, ", ")) + "\">\n" + rule + "\n</rules>"
}

func escapeXMLAttr(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"\"", "&quot;",
		"<", "&lt;",
		">", "&gt;",
	).Replace(s)
}

func (r *ChecklistResolver) RenderReviewSection(paths []string, byteCap int) string {
	body := r.ResolveForPaths(paths, byteCap)
	if body == "" {
		return ""
	}
	return "\n\n## Language and domain checklists\n\n" +
		"Use the checklist below as focused bug and security checks for the matching files. " +
		"Repository rules in the \"Repository rules\" section always take precedence over these checklists if they conflict. " +
		"Do not report style, formatting, naming, or test-coverage nits.\n\n" +
		body + "\n"
}

func (r *ChecklistResolver) RenderSurveySection(paths []string, byteCap int) string {
	body := r.ResolveForPaths(paths, byteCap)
	if body == "" {
		return ""
	}
	return "\n\n## Language and domain checklists\n\n" +
		"Use the checklist below only to notice risk-relevant facts and open questions for the matching files; do not judge or conclude defects during the survey. " +
		"Repository rules in the \"Repository rules\" section always take precedence over these checklists if they conflict.\n\n" +
		body + "\n"
}

func effectiveChecklistByteCap(capBytes int) int {
	if capBytes > 0 {
		return capBytes
	}
	return DefaultChecklistByteCap
}

func reviewedPaths(input *source.ReviewInput) []string {
	if input == nil || input.Diff == nil {
		return nil
	}
	files := input.Diff.Reviewed()
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	return paths
}

// directionChecklistPaths selects reviewed files explicitly referenced by a
// direction (by full path or unique basename with extension), falling back to
// all reviewed files when the direction is cross-cutting and names no files.
func directionChecklistPaths(d Direction, reviewed []*diff.File) []string {
	if len(reviewed) == 0 {
		return nil
	}
	var parts []string
	parts = append(parts, d.Name, d.Focus)
	parts = append(parts, d.Questions...)
	haystack := strings.Join(parts, "\n")

	baseCounts := make(map[string]int, len(reviewed))
	for _, f := range reviewed {
		base := pathpkg.Base(normalizeMatchPath(f.Path))
		baseCounts[base]++
	}

	var matched []string
	for _, f := range reviewed {
		norm := normalizeMatchPath(f.Path)
		if containsPathToken(haystack, norm, false) {
			matched = append(matched, norm)
			continue
		}
		base := pathpkg.Base(norm)
		if baseCounts[base] == 1 && strings.Contains(base, ".") && containsPathToken(haystack, base, true) {
			matched = append(matched, norm)
		}
	}
	if len(matched) > 0 {
		return matched
	}
	all := make([]string, 0, len(reviewed))
	for _, f := range reviewed {
		all = append(all, f.Path)
	}
	return all
}

func containsPathToken(haystack, needle string, rejectPrecedingSlash bool) bool {
	if needle == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || isPathTokenLeftBoundary(haystack[start-1], rejectPrecedingSlash)
		rightOK := end == len(haystack) || isPathTokenRightBoundary(haystack, end)
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isPathTokenLeftBoundary(b byte, rejectSlash bool) bool {
	if rejectSlash && (b == '/' || b == '\\') {
		return false
	}
	return !(isTokenIdentByte(b) || b == '.' || b == '-' || b == '/' || b == '\\')
}

func isPathTokenRightBoundary(haystack string, end int) bool {
	b := haystack[end]
	if b == '.' {
		return end+1 == len(haystack) || !isTokenIdentByte(haystack[end+1])
	}
	return !(isTokenIdentByte(b) || b == '/' || b == '\\' || b == '-')
}

func isTokenIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// objcDirectiveKeywords are first-line preprocessor and Objective-C keywords
// that require a non-identifier boundary after the keyword, so Octave comments
// like "#important" or "#if_note" or bare "# comment" are never misclassified.
var objcDirectiveKeywords = []string{
	"#import", "#include", "#pragma", "#ifdef", "#ifndef", "#if", "#define",
	"@import", "@interface", "@implementation", "@class", "@protocol",
}

// looksLikeObjC reports whether the first non-blank line of a ".m" file
// identifies it as Objective-C rather than MATLAB/Octave.
// Deliberately excludes bare "#" because Octave treats "#" as a comment.
func looksLikeObjC(firstLine string) bool {
	firstLine = strings.TrimSpace(strings.TrimPrefix(firstLine, "\ufeff"))
	if firstLine == "" {
		return false
	}
	if strings.HasPrefix(firstLine, "//") || strings.HasPrefix(firstLine, "/*") {
		return true
	}
	for _, kw := range objcDirectiveKeywords {
		if !strings.HasPrefix(firstLine, kw) {
			continue
		}
		if len(firstLine) == len(kw) {
			return true
		}
		next := firstLine[len(kw)]
		if !isTokenIdentByte(next) {
			return true
		}
	}
	return false
}

func firstNonBlankLine(content string) string {
	content = strings.TrimPrefix(content, "\ufeff")
	for _, line := range strings.Split(content, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonBlankLineFromReader(r io.Reader) string {
	br := bufio.NewReader(io.LimitReader(r, sniffReadLimit))
	first := true
	for {
		line, err := br.ReadString('\n')
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
		if err != nil {
			return ""
		}
	}
}

func newInputPeeker(input *source.ReviewInput) func(path string) string {
	if input == nil {
		return nil
	}
	sensitive := make(map[string]bool)
	for _, p := range input.SensitivePaths() {
		sensitive[strings.ToLower(normalizeMatchPath(p))] = true
	}
	diffByPath := make(map[string]*diff.File)
	if input.Diff != nil {
		for _, f := range input.Diff.Files {
			if f != nil {
				diffByPath[normalizeMatchPath(f.Path)] = f
			}
		}
	}

	return func(relPath string) string {
		clean := normalizeMatchPath(relPath)
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
			return ""
		}
		if repopath.Denied(clean) || sensitive[strings.ToLower(clean)] {
			return ""
		}

		// Prefer direct root-confined read when RepoDir holds the reviewed head
		// (worktree mode, detached head worktree, or direct local test fixture).
		useRepoDir := input.RepoDir != "" && (input.Mode == source.ModeWorktree || input.Head == "" || input.RepoDir != input.MainDir)
		if useRepoDir {
			if line, ok := peekFromRoot(input.RepoDir, clean); ok {
				return line
			}
		}
		// Committed head without a checked-out worktree (e.g. LayerFS backed by git).
		if input.Head != "" && input.MainDir != "" {
			if line, ok := peekFromGit(input.MainDir, input.Head, clean); ok {
				return line
			}
		}
		// Fallback to diff hunk lines when line 1 is present in the diff.
		if f := diffByPath[clean]; f != nil {
			return peekFromDiffFile(f)
		}
		return ""
	}
}

func peekFromRoot(rootDir, cleanRel string) (string, bool) {
	f, err := os.OpenInRoot(rootDir, filepath.FromSlash(cleanRel))
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	if absRoot, err := filepath.Abs(rootDir); err == nil {
		if canonRoot, err := pathx.EvalLinks(absRoot); err == nil {
			if canonTarget, err := pathx.EvalLinks(filepath.Join(absRoot, filepath.FromSlash(cleanRel))); err == nil {
				if rel, err := filepath.Rel(canonRoot, canonTarget); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || repopath.Denied(filepath.ToSlash(rel)) {
					return "", false
				}
			}
		}
	}
	return firstNonBlankLineFromReader(f), true
}

func peekFromGit(dir, ref, cleanRel string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), sniffGitTimeout)
	defer cancel()
	cmd, err := gitx.Command(ctx, dir, "show", "--end-of-options", ref+":"+cleanRel)
	if err != nil {
		return "", false
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false
	}
	if err := cmd.Start(); err != nil {
		return "", false
	}
	line := firstNonBlankLineFromReader(stdout)
	_ = stdout.Close()
	if line != "" {
		cancel()
		_ = cmd.Wait()
		return line, true
	}
	if err := cmd.Wait(); err != nil {
		return "", false
	}
	return "", true
}

func peekFromDiffFile(f *diff.File) string {
	if f == nil || f.Status == diff.StatusDeleted || f.ExcludedReason != "" || len(f.Hunks) == 0 {
		return ""
	}
	h := f.Hunks[0]
	if h == nil || h.HeadStart != 1 {
		return ""
	}
	first := true
	for _, l := range h.Lines {
		if l.Kind == diff.LineRemoved {
			continue
		}
		text := l.Text
		if first {
			text = strings.TrimPrefix(text, "\ufeff")
			first = false
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeMatchPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return ""
	}
	return pathpkg.Clean(p)
}

// matchGlob matches a slash-normalized path against a glob pattern supporting
// "**", "*", "?", character classes, and "{a,b}" brace expansion (case-insensitive).
func matchGlob(pattern, target string) bool {
	pat := strings.ToLower(normalizeMatchPath(pattern))
	tgt := strings.ToLower(normalizeMatchPath(target))
	if pat == "" || tgt == "" {
		return false
	}
	targetSegs := strings.Split(tgt, "/")
	for _, expanded := range expandBraces(pat) {
		if matchSegments(strings.Split(expanded, "/"), targetSegs) {
			return true
		}
	}
	return false
}

func expandBraces(pattern string) []string {
	out := []string{pattern}
	for {
		expandedAny := false
		var next []string
		for _, item := range out {
			openIdx := strings.IndexByte(item, '{')
			if openIdx < 0 {
				next = append(next, item)
				continue
			}
			closeRel := strings.IndexByte(item[openIdx:], '}')
			if closeRel < 0 {
				next = append(next, item)
				continue
			}
			closeIdx := openIdx + closeRel
			prefix := item[:openIdx]
			suffix := item[closeIdx+1:]
			opts := strings.Split(item[openIdx+1:closeIdx], ",")
			expandedAny = true
			for _, opt := range opts {
				if len(next) >= maxBraceExpansions {
					break
				}
				next = append(next, prefix+opt+suffix)
			}
		}
		out = next
		if !expandedAny || len(out) >= maxBraceExpansions {
			break
		}
	}
	return out
}

// matchSegments performs O(len(pat)*len(path)) DP matching where "**" matches
// zero or more path segments and other segments use path.Match.
func matchSegments(patSegs, pathSegs []string) bool {
	pLen, sLen := len(patSegs), len(pathSegs)
	dp := make([]bool, sLen+1)
	dp[sLen] = true

	for pi := pLen - 1; pi >= 0; pi-- {
		next := make([]bool, sLen+1)
		if patSegs[pi] == "**" {
			next[sLen] = dp[sLen]
			for si := sLen - 1; si >= 0; si-- {
				next[si] = dp[si] || next[si+1]
			}
		} else {
			for si := sLen - 1; si >= 0; si-- {
				if dp[si+1] {
					if ok, err := pathpkg.Match(patSegs[pi], pathSegs[si]); err == nil && ok {
						next[si] = true
					}
				}
			}
		}
		dp = next
	}
	return dp[0]
}

func truncateToBytes(s string, maxBytes int, marker string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if len(marker) >= maxBytes {
		return clipUTF8(s, maxBytes)
	}
	keep := maxBytes - len(marker)
	prefix := clipUTF8(s, keep)
	if nl := strings.LastIndexByte(prefix, '\n'); nl > 0 && nl >= keep/2 {
		prefix = prefix[:nl]
	}
	return strings.TrimRight(prefix, " \t\n") + marker
}

func clipUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func checklistConfigFingerprint(input *source.ReviewInput, disableBuiltins bool, byteCap int) string {
	h := sha256.New()
	write := func(val string) {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(val), val)
	}
	write(strconv.FormatBool(disableBuiltins))
	write(strconv.Itoa(effectiveChecklistByteCap(byteCap)))
	if input != nil && input.Checklists != nil {
		write(strconv.FormatBool(input.Checklists.DisableBuiltins))
		for _, rule := range input.Checklists.Rules {
			write(rule.Path)
			write(rule.Rule)
			write(strconv.FormatBool(rule.MergeBuiltin))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
