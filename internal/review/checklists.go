package review

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/layerfs"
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
	maxBraceExpansions     = source.MaxChecklistBraceExpansions
	emptyTreeSHA           = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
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
	// Placed after source-language rules so dockerfile.py / dockerfile.go /
	// dockerfile.rs match their language checklists while Dockerfile.prod
	// still matches the container checklist.
	{
		patterns: []string{"**/dockerfile.*"},
		doc:      "checklists/docker_yaml.md",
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
// cached .m content sniffing, and optional repository-local overrides.
type ChecklistResolver struct {
	builtins        builtinChecklistSet
	disableBuiltins bool
	overrides       []source.ChecklistRule
	peek            func(ctx context.Context, path string) string

	sniffMu    sync.Mutex
	sniffCache map[string]bool
}

func defaultChecklistResolver() *ChecklistResolver {
	return &ChecklistResolver{
		builtins: loadBuiltinChecklists(),
	}
}

// NewChecklistResolver constructs a resolver backed by the embedded checklists,
// optional repo-local overrides, and a safe file peeker for .m files.
func NewChecklistResolver(input *source.ReviewInput, disableBuiltins bool) *ChecklistResolver {
	return NewChecklistResolverWithContext(context.Background(), input, disableBuiltins)
}

// NewChecklistResolverWithContext constructs a resolver whose .m content
// sniffing respects ctx cancellation and caches results per path.
func NewChecklistResolverWithContext(ctx context.Context, input *source.ReviewInput, disableBuiltins bool) *ChecklistResolver {
	if ctx == nil {
		ctx = context.Background()
	}
	r := &ChecklistResolver{
		builtins:        loadBuiltinChecklists(),
		disableBuiltins: disableBuiltins,
		sniffCache:      make(map[string]bool),
	}
	if input != nil {
		if input.Checklists != nil {
			if input.Checklists.DisableBuiltins {
				r.disableBuiltins = true
			}
			r.overrides = input.Checklists.Rules
		}
		peeker := newInputPeeker(input)
		if peeker != nil {
			r.peek = func(callCtx context.Context, path string) string {
				if callCtx == nil {
					callCtx = ctx
				}
				return peeker(callCtx, path)
			}
		}
	}
	return r
}

// Resolve returns the effective checklist text for a single repository-relative
// path, or "" if no checklist applies. Repository-local overrides outrank the
// built-in layer (including .m content sniffing).
func (r *ChecklistResolver) Resolve(path string) string {
	return r.resolveWithContext(context.Background(), path, false)
}

// resolveForTask resolves the L3 built-in checklist for path when L1
// "Repository rules" already carries base .margo/checklists.json repo rules.
// Overrides with MergeBuiltin=false suppress the built-in checklist in L3 so L1
// acts as the sole repository-provided rule; MergeBuiltin=true retains the
// built-in checklist in L3 alongside the L1 repo rule.
func (r *ChecklistResolver) resolveForTask(ctx context.Context, path string) string {
	return r.resolveWithContext(ctx, path, true)
}

func (r *ChecklistResolver) resolveWithContext(ctx context.Context, path string, l3BuiltinsOnly bool) string {
	if path == "" {
		return ""
	}
	for _, ov := range r.overrides {
		if matchGlob(ov.Path, path) {
			if l3BuiltinsOnly {
				if !ov.MergeBuiltin {
					return ""
				}
				return r.resolveBuiltin(ctx, path)
			}
			repoRule := strings.TrimSpace(ov.Rule)
			if !ov.MergeBuiltin {
				return repoRule
			}
			builtin := r.resolveBuiltin(ctx, path)
			return mergeChecklists(repoRule, builtin)
		}
	}
	return r.resolveBuiltin(ctx, path)
}

func (r *ChecklistResolver) resolveBuiltin(ctx context.Context, path string) string {
	if r.disableBuiltins {
		return ""
	}
	for _, rule := range r.builtins.rules {
		for _, pat := range rule.patterns {
			if matchGlob(pat, path) {
				if rule.sniffM && r.sniffsAsObjC(ctx, path) {
					return r.builtins.objcDoc
				}
				return rule.content
			}
		}
	}
	return ""
}

func (r *ChecklistResolver) sniffsAsObjC(ctx context.Context, path string) bool {
	if !strings.HasSuffix(strings.ToLower(path), ".m") || r.peek == nil {
		return false
	}
	r.sniffMu.Lock()
	if cached, ok := r.sniffCache[path]; ok {
		r.sniffMu.Unlock()
		return cached
	}
	r.sniffMu.Unlock()

	res := looksLikeObjC(r.peek(ctx, path))

	r.sniffMu.Lock()
	if r.sniffCache == nil {
		r.sniffCache = make(map[string]bool)
	}
	r.sniffCache[path] = res
	r.sniffMu.Unlock()
	return res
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

// checklistSnapshot freezes per-path resolved checklists once per review so
// retries, overflow endpoints, group sizing, and checkpoint keys all observe
// one immutable view without re-sniffing .m files.
type checklistSnapshot struct {
	resolver      *ChecklistResolver
	byteCap       int
	byPath        map[string]string
	canonicalHash string
}

func newChecklistSnapshot(ctx context.Context, input *source.ReviewInput, disableBuiltins bool, byteCap int) *checklistSnapshot {
	byteCap = effectiveChecklistByteCap(byteCap)
	resolver := NewChecklistResolverWithContext(ctx, input, disableBuiltins)
	paths := reviewedPaths(input)
	sort.Strings(paths)
	paths = slices.Compact(paths)

	byPath := make(map[string]string, len(paths))
	for _, p := range paths {
		byPath[p] = strings.TrimSpace(resolver.resolveForTask(ctx, p))
	}
	return &checklistSnapshot{
		resolver:      resolver,
		byteCap:       byteCap,
		byPath:        byPath,
		canonicalHash: computeChecklistSnapshotHash(input, disableBuiltins, byteCap, paths, byPath),
	}
}

func computeChecklistSnapshotHash(input *source.ReviewInput, disableBuiltins bool, byteCap int, sortedPaths []string, byPath map[string]string) string {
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
			write(rule.RuleFile)
			write(strconv.FormatBool(rule.MergeBuiltin))
		}
	}
	write(strconv.Itoa(len(sortedPaths)))
	for _, p := range sortedPaths {
		write(p)
		write(byPath[p])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *checklistSnapshot) lookup(path string) string {
	if s == nil {
		return ""
	}
	if text, ok := s.byPath[path]; ok {
		return text
	}
	if s.resolver == nil {
		return ""
	}
	return strings.TrimSpace(s.resolver.resolveForTask(context.Background(), path))
}

func (s *checklistSnapshot) RenderReviewSection(paths []string) string {
	if s == nil {
		return ""
	}
	return formatReviewChecklistSection(renderChecklistsWithLookup(paths, s.lookup, s.byteCap, nil))
}

func (s *checklistSnapshot) RenderDirectionSection(d Direction, reviewed []*diff.File) string {
	if s == nil {
		return ""
	}
	paths, priority := directionChecklistPlan(d, reviewed)
	return formatReviewChecklistSection(renderChecklistsWithLookup(paths, s.lookup, s.byteCap, priority))
}

func (s *checklistSnapshot) RenderSurveySection(paths []string) string {
	if s == nil {
		return ""
	}
	return formatSurveyChecklistSection(renderChecklistsWithLookup(paths, s.lookup, s.byteCap, nil))
}

// ResolveForPaths resolves, deduplicates, and formats checklists for a set of
// paths deterministically within byteCap bytes. Single-checklist groups render
// bare text; multi-checklist groups wrap each unique checklist in
// <rules for="a.go, b.go">...</rules>.
func (r *ChecklistResolver) ResolveForPaths(paths []string, byteCap int) string {
	return renderChecklistsWithLookup(paths, func(p string) string {
		return strings.TrimSpace(r.Resolve(p))
	}, byteCap, nil)
}

func renderChecklistsWithLookup(paths []string, lookup func(string) string, byteCap int, priority func(path, rule string) int) string {
	if len(paths) == 0 {
		return ""
	}
	if byteCap <= 0 {
		byteCap = DefaultChecklistByteCap
	}

	sorted := make([]string, 0, len(paths))
	for _, p := range paths {
		if p != "" {
			sorted = append(sorted, p)
		}
	}
	if len(sorted) == 0 {
		return ""
	}
	sort.Strings(sorted)
	sorted = slices.Compact(sorted)

	type ruleBlock struct {
		rule     string
		paths    []string
		priority int
	}
	var blocks []ruleBlock
	index := make(map[string]int, len(sorted))
	for _, p := range sorted {
		rule := strings.TrimSpace(lookup(p))
		if rule == "" {
			continue
		}
		prio := 0
		if priority != nil {
			prio = priority(p, rule)
		}
		if i, ok := index[rule]; ok {
			blocks[i].paths = append(blocks[i].paths, p)
			if prio > blocks[i].priority {
				blocks[i].priority = prio
			}
			continue
		}
		index[rule] = len(blocks)
		blocks = append(blocks, ruleBlock{rule: rule, paths: []string{p}, priority: prio})
	}
	if len(blocks) == 0 {
		return ""
	}
	if len(blocks) == 1 {
		return truncateToBytes(blocks[0].rule, byteCap, checklistTruncateNote)
	}
	if priority != nil {
		sort.SliceStable(blocks, func(i, j int) bool {
			return blocks[i].priority > blocks[j].priority
		})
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

	// Even the first block exceeds byteCap: keep tags strictly well-formed and
	// closed, summarizing long path lists if needed. Never emit raw mid-tag slices.
	first := blocks[0]
	openTag, closeTag := boundedRuleTags(first.paths, byteCap-len(checklistOmittedNotice))
	overhead := len(openTag) + len(closeTag) + len(checklistOmittedNotice)
	if openTag != "" && overhead < byteCap {
		bodyCap := byteCap - overhead
		return openTag + truncateToBytes(first.rule, bodyCap, checklistTruncateNote) + closeTag + checklistOmittedNotice
	}
	plainNotice := strings.TrimPrefix(checklistOmittedNotice, "\n")
	return truncateToBytes(plainNotice, byteCap, "")
}

func boundedRuleTags(paths []string, maxBytes int) (string, string) {
	const closeTag = "\n</rules>"
	if maxBytes <= len(closeTag) {
		return "", ""
	}
	makeOpen := func(attr string) string {
		return "<rules for=\"" + attr + "\">\n"
	}
	open := makeOpen(formatForAttr(paths))
	if len(open)+len(closeTag) < maxBytes {
		return open, closeTag
	}
	if len(paths) > 1 {
		summary := fmt.Sprintf("%s (+%d more)", formatForAttr(paths[:1]), len(paths)-1)
		open = makeOpen(summary)
		if len(open)+len(closeTag) < maxBytes {
			return open, closeTag
		}
	}
	fallback := makeOpen(fmt.Sprintf("%d files", len(paths)))
	if len(fallback)+len(closeTag) < maxBytes {
		return fallback, closeTag
	}
	return "", ""
}

func formatRuleBlock(paths []string, rule string) string {
	return "<rules for=\"" + formatForAttr(paths) + "\">\n" + rule + "\n</rules>"
}

// formatForAttr encodes paths for the XML <rules for="..."> attribute. Ordinary
// paths render as a readable comma-separated list; paths containing commas or
// control/whitespace chars (CR/LF/tab) render as an XML-escaped JSON array so
// tags remain strictly single-line and unambiguous.
func formatForAttr(paths []string) string {
	needsStructured := false
	for _, p := range paths {
		for i := 0; i < len(p); i++ {
			b := p[i]
			if b == ',' || b < 0x20 || b == 0x7f {
				needsStructured = true
				break
			}
		}
		if needsStructured {
			break
		}
	}
	if needsStructured {
		raw, err := json.Marshal(paths)
		if err == nil {
			return escapeXMLAttr(string(raw))
		}
	}
	return escapeXMLAttr(strings.Join(paths, ", "))
}

func escapeXMLAttr(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"\"", "&quot;",
		"<", "&lt;",
		">", "&gt;",
		"\r", "&#13;",
		"\n", "&#10;",
		"\t", "&#9;",
	).Replace(s)
}

func formatReviewChecklistSection(body string) string {
	if body == "" {
		return ""
	}
	return "\n\n## Language and domain checklists\n\n" +
		"Use the checklist below as focused bug and security checks for the matching files. " +
		"Repository rules in the \"Repository rules\" section always take precedence over these checklists if they conflict. " +
		"Do not report style, formatting, naming, or test-coverage nits.\n\n" +
		body + "\n"
}

func formatSurveyChecklistSection(body string) string {
	if body == "" {
		return ""
	}
	return "\n\n## Language and domain checklists\n\n" +
		"Use the checklist below only to notice risk-relevant facts and open questions for the matching files; do not judge or conclude defects during the survey. " +
		"Repository rules in the \"Repository rules\" section always take precedence over these checklists if they conflict.\n\n" +
		body + "\n"
}

func (r *ChecklistResolver) RenderReviewSection(paths []string, byteCap int) string {
	body := renderChecklistsWithLookup(paths, func(p string) string {
		return strings.TrimSpace(r.resolveForTask(context.Background(), p))
	}, byteCap, nil)
	return formatReviewChecklistSection(body)
}

func (r *ChecklistResolver) RenderSurveySection(paths []string, byteCap int) string {
	body := renderChecklistsWithLookup(paths, func(p string) string {
		return strings.TrimSpace(r.resolveForTask(context.Background(), p))
	}, byteCap, nil)
	return formatSurveyChecklistSection(body)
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
// direction (by Direction.Files, full path, OldPath rename alias, or unique
// basename with extension), falling back to all reviewed files when the
// direction is cross-cutting and names no files.
func directionChecklistPaths(d Direction, reviewed []*diff.File) []string {
	paths, _ := directionChecklistPlan(d, reviewed)
	return paths
}

func directionChecklistPlan(d Direction, reviewed []*diff.File) ([]string, func(path, rule string) int) {
	if len(reviewed) == 0 {
		return nil, nil
	}
	var parts []string
	parts = append(parts, d.Name, d.Focus)
	parts = append(parts, d.Questions...)
	haystack := strings.Join(parts, "\n")

	tokens := extractCandidatePathTokens(haystack)
	for _, raw := range d.Files {
		if norm := normalizeCandidateToken(raw); norm != "" {
			tokens[norm] = true
		}
	}

	baseCounts := make(map[string]int, len(reviewed))
	for _, f := range reviewed {
		baseCounts[pathpkg.Base(f.Path)]++
		if f.OldPath != "" && f.OldPath != f.Path {
			if oldBase := pathpkg.Base(f.OldPath); oldBase != pathpkg.Base(f.Path) {
				baseCounts[oldBase]++
			}
		}
	}

	var matched []string
	for _, f := range reviewed {
		if matchesDirectionFile(f, tokens, baseCounts) {
			matched = append(matched, f.Path)
		}
	}
	if len(matched) > 0 {
		return matched, nil
	}

	all := make([]string, 0, len(reviewed))
	for _, f := range reviewed {
		all = append(all, f.Path)
	}
	lowerText := strings.ToLower(haystack)
	priority := func(path, rule string) int {
		return directionDomainRelevance(lowerText, rule)
	}
	return all, priority
}

func matchesDirectionFile(f *diff.File, tokens map[string]bool, baseCounts map[string]int) bool {
	if tokens[f.Path] {
		return true
	}
	if f.OldPath != "" && tokens[f.OldPath] {
		return true
	}
	for _, candidate := range []string{f.Path, f.OldPath} {
		if candidate == "" {
			continue
		}
		base := pathpkg.Base(candidate)
		if baseCounts[base] == 1 && strings.Contains(base, ".") && tokens[base] {
			return true
		}
	}
	return false
}

func extractCandidatePathTokens(text string) map[string]bool {
	tokens := make(map[string]bool)
	fields := strings.FieldsFunc(text, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '`', '"', '\'', '(', ')', '[', ']', '{', '}', '<', '>', ',', ';':
			return true
		}
		return false
	})
	for _, field := range fields {
		// Handle path:line citations like "api/auth.go:42" cleanly.
		if colon := strings.IndexByte(field, ':'); colon > 0 {
			rest := field[colon+1:]
			if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
				field = field[:colon]
			}
		}
		field = strings.TrimRight(field, ".:?!")
		if norm := normalizeCandidateToken(field); norm != "" {
			tokens[norm] = true
		}
	}
	return tokens
}

func normalizeCandidateToken(tok string) string {
	tok = strings.ReplaceAll(strings.TrimSpace(tok), "\\", "/")
	for strings.HasPrefix(tok, "./") {
		tok = strings.TrimPrefix(tok, "./")
	}
	tok = strings.TrimPrefix(tok, "/")
	if tok == "" || tok == "." {
		return ""
	}
	return pathpkg.Clean(tok)
}

type domainSignal struct {
	checklistHeading string
	keywords         []string
}

var directionDomainSignals = []domainSignal{
	{"# SQL and migration", []string{"sql", "migration", "ddl", "index", "schema", "query", "database", "lock"}},
	{"# GitHub Actions", []string{"github actions", "workflow", "pull_request_target", "workflow_run", "ci"}},
	{"# Terraform and IaC", []string{"terraform", "tofu", "hcl", "iac", "iam", "state", "infra"}},
	{"# Protobuf and GraphQL", []string{"protobuf", "proto", "grpc", "graphql", "wire"}},
	{"# Container and YAML", []string{"dockerfile", "docker", "container", "compose", "yaml"}},
	{"# Package and dependency manifest", []string{"dependency", "manifest", "package.json", "go.mod", "cargo.toml", "supply chain"}},
	{"# Go review checklist", []string{"golang", "goroutine", "channel", "mutex", "defer", "go "}},
	{"# TypeScript and JavaScript", []string{"typescript", "javascript", "react", "promise", "dom", "xss", "prototype"}},
	{"# Python review checklist", []string{"python", "asyncio", "pickle", "subprocess", "pytest"}},
	{"# Rust review checklist", []string{"rust", "unsafe", "borrow", "tokio", "ffi", "cargo"}},
	{"# Java review checklist", []string{"java", "jvm", "jdbc", "spring", "threadlocal", "mybatis"}},
	{"# C and C++", []string{"c++", "cpp", "malloc", "buffer", "pointer", "memory safety", "snprintf"}},
	{"# Objective-C", []string{"objective-c", "objc", "arc", "nsarray", "uikit", "dispatch_sync"}},
	{"# MATLAB and Octave", []string{"matlab", "octave", "matrix", "transpose"}},
}

func directionDomainRelevance(lowerText, rule string) int {
	score := 0
	for _, sig := range directionDomainSignals {
		if !strings.HasPrefix(rule, sig.checklistHeading) {
			continue
		}
		for _, kw := range sig.keywords {
			if strings.Contains(lowerText, kw) {
				score++
			}
		}
	}
	return score
}

// objcDirectiveKeywords are first-line preprocessor and Objective-C keywords
// that require a non-identifier Unicode boundary after the keyword, so Octave
// comments like "#important", "#if_note", "#if测试", or bare "# comment" are
// never misclassified.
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
		next, _ := utf8.DecodeRuneInString(firstLine[len(kw):])
		if !isUnicodeIdentRune(next) {
			return true
		}
	}
	return false
}

func isUnicodeIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_'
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

func newInputPeeker(input *source.ReviewInput) func(ctx context.Context, path string) string {
	if input == nil {
		return nil
	}
	sensitive := make(map[string]bool)
	for _, p := range input.SensitivePaths() {
		sensitive[strings.ToLower(p)] = true
	}
	diffByPath := make(map[string]*diff.File)
	if input.Diff != nil {
		for _, f := range input.Diff.Files {
			if f != nil {
				diffByPath[f.Path] = f
			}
		}
	}

	return func(ctx context.Context, relPath string) string {
		if relPath == "" || strings.ContainsRune(relPath, 0) || strings.ContainsAny(relPath, "\r\n") {
			return ""
		}
		clean := pathpkg.Clean(relPath)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || pathpkg.IsAbs(relPath) {
			return ""
		}
		if repopath.Denied(clean) || sensitive[strings.ToLower(clean)] {
			return ""
		}

		df := diffByPath[relPath]
		if df == nil {
			df = diffByPath[clean]
		}
		isDeleted := df != nil && df.Status == diff.StatusDeleted

		if isDeleted {
			baseRef := input.Base
			if baseRef == "" {
				baseRef = input.MergeBase
			}
			if input.Snapshot != nil && input.Snapshot.Client != nil {
				if line, ok := peekFromLayerFS(ctx, input.Snapshot, clean, true); ok {
					return line
				}
			}
			gitDir := input.MainDir
			if gitDir == "" {
				gitDir = input.RepoDir
			}
			if baseRef != "" && baseRef != emptyTreeSHA && gitDir != "" {
				if line, ok := peekFromGit(ctx, gitDir, baseRef, clean); ok {
					return line
				}
			}
			return peekFromDiffFile(df)
		}

		// External LayerFS snapshot: read head page directly via Snapshot.Client.
		if input.Snapshot != nil && input.Snapshot.Client != nil && input.Mode == source.ModeLayerFS {
			if line, ok := peekFromLayerFS(ctx, input.Snapshot, clean, false); ok {
				return line
			}
			return peekFromDiffFile(df)
		}

		// Prefer direct root-confined read when RepoDir holds the reviewed head
		// (worktree mode, detached head worktree, or direct local test fixture).
		useRepoDir := input.RepoDir != "" && (input.Mode == source.ModeWorktree || input.Head == "" || input.RepoDir != input.MainDir)
		if useRepoDir {
			if line, ok := peekFromRoot(input.RepoDir, clean, sensitive); ok {
				return line
			}
		}
		// Committed head without a checked-out worktree (e.g. LayerFS backed by git).
		if input.Head != "" && input.MainDir != "" {
			if line, ok := peekFromGit(ctx, input.MainDir, input.Head, clean); ok {
				return line
			}
		}
		// Fallback to diff hunk lines only when hunk starts at line 1.
		return peekFromDiffFile(df)
	}
}

func peekFromRoot(rootDir, cleanRel string, sensitive map[string]bool) (string, bool) {
	f, err := os.OpenInRoot(rootDir, filepath.FromSlash(cleanRel))
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	// Fail closed on canonicalization errors, escaping paths, denied/sensitive
	// symlink targets, or TOCTOU identity mismatch.
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", false
	}
	canonRoot, err := pathx.EvalLinks(absRoot)
	if err != nil {
		return "", false
	}
	canonTarget, err := pathx.EvalLinks(filepath.Join(absRoot, filepath.FromSlash(cleanRel)))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(canonRoot, canonTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	slashed := filepath.ToSlash(rel)
	if repopath.Denied(slashed) || sensitive[strings.ToLower(slashed)] {
		return "", false
	}
	targetInfo, err := os.Stat(canonTarget)
	if err != nil || !os.SameFile(info, targetInfo) {
		return "", false
	}
	return firstNonBlankLineFromReader(f), true
}

func peekFromLayerFS(ctx context.Context, snap *layerfs.Snapshot, cleanRel string, base bool) (string, bool) {
	if snap == nil || snap.Client == nil {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, sniffGitTimeout)
	defer cancel()

	branch, at := snap.Head, snap.HeadSHA
	if base {
		branch, at = snap.Base, snap.BaseSHA
	}
	if branch == "" {
		return "", false
	}
	args := []string{"file", "read", snap.Project, branch}
	arg := "/" + cleanRel
	if strings.HasPrefix(arg, "-") {
		args = append(args, "--")
	}
	args = append(args, arg)
	if snap.GitDir == "" && at != "" {
		args = append(args, "--at", at)
	}
	args = append(args, "--start-line", "1", "--max-lines", "32")

	var page struct {
		Text   *string
		Binary bool
	}
	if err := snap.Client.Call(callCtx, nil, &page, args...); err != nil || page.Binary || page.Text == nil {
		return "", false
	}
	return firstNonBlankLine(*page.Text), true
}

// peekFromGit reads the first non-blank line of ref:cleanRel via
// `git cat-file --batch`, which works across all Git versions without
// `--end-of-options` and passes the spec on stdin instead of CLI flags.
func peekFromGit(ctx context.Context, dir, ref, cleanRel string) (string, bool) {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\r\n\x00") {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, sniffGitTimeout)
	defer cancel()

	cmd, err := gitx.Command(callCtx, dir, "cat-file", "--batch")
	if err != nil {
		return "", false
	}
	cmd.Stdin = bytes.NewBufferString(ref + ":" + cleanRel + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false
	}
	if err := cmd.Start(); err != nil {
		return "", false
	}
	br := bufio.NewReader(stdout)
	header, err := br.ReadString('\n')
	if err != nil {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	header = strings.TrimRight(header, "\r\n")
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	readCap := min(size, int64(sniffReadLimit))
	line := firstNonBlankLineFromReader(io.LimitReader(br, readCap))
	_ = stdout.Close()
	if line != "" || size > int64(sniffReadLimit) {
		cancel()
		_ = cmd.Wait()
		return line, true
	}
	if err := cmd.Wait(); err != nil {
		return "", false
	}
	return line, true
}

func peekFromDiffFile(f *diff.File) string {
	if f == nil || f.ExcludedReason != "" || len(f.Hunks) == 0 {
		return ""
	}
	h := f.Hunks[0]
	if h == nil {
		return ""
	}
	if f.Status == diff.StatusDeleted {
		if h.BaseStart != 1 {
			return ""
		}
		first := true
		for _, l := range h.Lines {
			if l.Kind == diff.LineAdded {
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
	if h.HeadStart != 1 {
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

func normalizePatternPath(p string) string {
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

// matchGlob matches a literal repository-relative target path against a glob
// pattern supporting "**", "*", "?", character classes, and nested "{a,b}"
// brace expansion (case-insensitive). Separators and whitespace are normalized
// only on the pattern side so literal Git target filenames are preserved.
func matchGlob(pattern, target string) bool {
	pat := strings.ToLower(normalizePatternPath(pattern))
	tgt := strings.ToLower(target)
	if pat == "" || tgt == "" {
		return false
	}
	expanded, err := expandBraces(pat)
	if err != nil {
		return false
	}
	targetSegs := strings.Split(tgt, "/")
	for _, branch := range expanded {
		normBranch := normalizePatternPath(branch)
		if normBranch == "" {
			continue
		}
		if matchSegments(strings.Split(normBranch, "/"), targetSegs) {
			return true
		}
	}
	return false
}

// expandBraces performs depth-aware recursive brace expansion (handling nested
// braces and empty alternatives) and returns ErrTooManyBraceExpansions if the
// pattern would exceed maxBraceExpansions.
func expandBraces(pattern string) ([]string, error) {
	if err := source.ValidateChecklistBracePattern(pattern); err != nil {
		return nil, err
	}
	return expandBracesRecursive(pattern)
}

func expandBracesRecursive(s string) ([]string, error) {
	for i := 0; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		depth := 0
		end := -1
		var parts []string
		partStart := i + 1
		for j := i; j < len(s); j++ {
			switch s[j] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					parts = append(parts, s[partStart:j])
					end = j
				}
			case ',':
				if depth == 1 {
					parts = append(parts, s[partStart:j])
					partStart = j + 1
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			continue
		}
		prefix := s[:i]
		suffixList, err := expandBracesRecursive(s[end+1:])
		if err != nil {
			return nil, err
		}
		var results []string
		for _, part := range parts {
			midList, err := expandBracesRecursive(part)
			if err != nil {
				return nil, err
			}
			for _, mid := range midList {
				for _, suf := range suffixList {
					results = append(results, prefix+mid+suf)
					if len(results) > maxBraceExpansions {
						return nil, fmt.Errorf("%w (max %d)", source.ErrTooManyBraceExpansions, maxBraceExpansions)
					}
				}
			}
		}
		return results, nil
	}
	return []string{s}, nil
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
