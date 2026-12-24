package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/repopath"
)

// MaxRuleFileBytes caps any single repository rule or checklist override file.
const MaxRuleFileBytes = 512 * 1024

// MaxChecklistRuleEntries caps the number of rules loaded from .margo/checklists.json.
const MaxChecklistRuleEntries = 128

// MaxChecklistExpandedBytes caps the combined byte length of all resolved rules
// in one .margo/checklists.json config.
const MaxChecklistExpandedBytes = 2 * 1024 * 1024

// MaxChecklistBraceExpansions caps the number of branches a single brace glob
// pattern may expand to.
const MaxChecklistBraceExpansions = 64

// ChecklistConfigPath is the optional repository-relative checklist override config.
const ChecklistConfigPath = ".margo/checklists.json"

// ErrRuleFileTooLarge indicates a rule or checklist file exceeded MaxRuleFileBytes.
var ErrRuleFileTooLarge = errors.New("rule file exceeds maximum size")

// ErrTooManyBraceExpansions indicates a glob pattern exceeded MaxChecklistBraceExpansions.
var ErrTooManyBraceExpansions = errors.New("glob pattern exceeds maximum brace expansions")

// ChecklistRule defines one path-scoped checklist override or merge entry.
// RuleFile explicitly references a repository-relative .md/.txt/.markdown file
// (supporting paths with spaces); Rule holds inline text (or a legacy
// single-token file path reference when RuleFile is empty).
type ChecklistRule struct {
	Path         string `json:"path"`
	Rule         string `json:"rule,omitempty"`
	RuleFile     string `json:"rule_file,omitempty"`
	MergeBuiltin bool   `json:"merge_builtin,omitempty"`
}

// ChecklistConfig configures optional repository-local checklist overrides.
type ChecklistConfig struct {
	DisableBuiltins bool            `json:"disable_builtins,omitempty"`
	Rules           []ChecklistRule `json:"rules,omitempty"`
}

var (
	allowedRuleDocExts = map[string]bool{
		".md":       true,
		".txt":      true,
		".markdown": true,
	}
	allowedLocalRuleExts = map[string]bool{
		".md":       true,
		".txt":      true,
		".markdown": true,
		".json":     true,
	}
)

// ReadLocalRuleFile reads a repository-local rule or checklist file safely inside
// rootDir using os.OpenInRoot, enforcing regular-file checks, sensitive-path
// exclusions, allowed extensions (.md/.txt/.markdown/.json), and MaxRuleFileBytes.
func ReadLocalRuleFile(rootDir, relPath string) ([]byte, error) {
	return readLocalRuleFile(rootDir, relPath, allowedLocalRuleExts)
}

func readLocalRuleFile(rootDir, relPath string, allowedExts map[string]bool) ([]byte, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("repository root is required")
	}
	clean, err := cleanRuleRelPath(relPath)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(pathpkg.Ext(clean))
	if !allowedExts[ext] {
		return nil, fmt.Errorf("unsupported rule file extension %q", ext)
	}
	f, err := os.OpenInRoot(rootDir, filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("rule path %q is not a regular file", clean)
	}
	if info.Size() > MaxRuleFileBytes {
		return nil, fmt.Errorf("%w (%d bytes, max %d)", ErrRuleFileTooLarge, info.Size(), MaxRuleFileBytes)
	}

	// Verify resolved symlink target (if any) stays within rootDir, matches the
	// opened file identity, is not a denied sensitive path, and keeps an allowed extension.
	if err := verifyResolvedRulePath(rootDir, clean, info, allowedExts); err != nil {
		return nil, err
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxRuleFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRuleFileBytes {
		return nil, fmt.Errorf("%w (max %d bytes)", ErrRuleFileTooLarge, MaxRuleFileBytes)
	}
	return data, nil
}

func verifyResolvedRulePath(rootDir, cleanRel string, openedInfo os.FileInfo, allowedExts map[string]bool) error {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return err
	}
	canonRoot, err := pathx.EvalLinks(absRoot)
	if err != nil {
		return err
	}
	canonTarget, err := pathx.EvalLinks(filepath.Join(absRoot, filepath.FromSlash(cleanRel)))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(canonRoot, canonTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("rule file %q escapes repository root", cleanRel)
	}
	slashed := filepath.ToSlash(rel)
	if repopath.Denied(slashed) {
		return fmt.Errorf("access to rule file %q is denied", cleanRel)
	}
	ext := strings.ToLower(pathpkg.Ext(slashed))
	if !allowedExts[ext] {
		return fmt.Errorf("resolved rule file extension %q is not allowed", ext)
	}
	if openedInfo != nil {
		targetInfo, err := os.Stat(canonTarget)
		if err != nil || !os.SameFile(openedInfo, targetInfo) {
			return fmt.Errorf("rule file %q changed during resolution", cleanRel)
		}
	}
	return nil
}

func cleanRuleRelPath(relPath string) (string, error) {
	if relPath == "" {
		return "", fmt.Errorf("rule path is required")
	}
	if strings.ContainsRune(relPath, 0) || strings.ContainsAny(relPath, "\r\n") {
		return "", fmt.Errorf("invalid characters in rule path")
	}
	slashed := strings.ReplaceAll(relPath, "\\", "/")
	if filepath.IsAbs(relPath) || pathpkg.IsAbs(slashed) || (len(slashed) > 1 && slashed[1] == ':') || strings.HasPrefix(slashed, "//") {
		return "", fmt.Errorf("rule path %q must be relative to repository root", relPath)
	}
	clean := pathpkg.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("rule path %q escapes repository root", relPath)
	}
	if repopath.Denied(clean) {
		return "", fmt.Errorf("access to rule path %q is denied", clean)
	}
	return clean, nil
}

// looksLikeRuleFileRef reports whether s is a single-token relative file path
// pointing to a .md/.txt/.markdown document rather than inline rule text.
func looksLikeRuleFileRef(s string) bool {
	if s == "" || strings.ContainsAny(s, "\r\n\t ") {
		return false
	}
	return allowedRuleDocExts[strings.ToLower(pathpkg.Ext(strings.ReplaceAll(s, "\\", "/")))]
}

// ValidateChecklistBracePattern checks that a glob pattern's brace expansion
// stays within MaxChecklistBraceExpansions.
func ValidateChecklistBracePattern(pattern string) error {
	_, err := countBraceExpansions(pattern, MaxChecklistBraceExpansions)
	return err
}

func countBraceExpansions(s string, limit int) (int, error) {
	total := 1
	i := 0
	for i < len(s) {
		if s[i] != '{' {
			i++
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
			i++
			continue
		}
		branchSum := 0
		for _, part := range parts {
			sub, err := countBraceExpansions(part, limit)
			if err != nil {
				return 0, err
			}
			branchSum += sub
			if branchSum > limit {
				return 0, fmt.Errorf("%w (max %d)", ErrTooManyBraceExpansions, limit)
			}
		}
		if total > limit/max(1, branchSum) || total*branchSum > limit {
			return 0, fmt.Errorf("%w (max %d)", ErrTooManyBraceExpansions, limit)
		}
		total *= branchSum
		i = end + 1
	}
	return total, nil
}

// LoadLocalChecklistConfig reads .margo/checklists.json and any referenced rule
// documents safely from rootDir using os.OpenInRoot and MaxRuleFileBytes.
// Returns (nil, nil) when .margo/checklists.json does not exist.
func LoadLocalChecklistConfig(rootDir string) (*ChecklistConfig, error) {
	data, err := readLocalRuleFile(rootDir, ChecklistConfigPath, map[string]bool{".json": true})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var cfg ChecklistConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", ChecklistConfigPath, err)
	}
	if len(cfg.Rules) > MaxChecklistRuleEntries {
		return nil, fmt.Errorf("%s has %d rules (max %d)", ChecklistConfigPath, len(cfg.Rules), MaxChecklistRuleEntries)
	}
	cache := make(map[string]string)
	expandedBytes := 0
	for i := range cfg.Rules {
		entry := &cfg.Rules[i]
		if err := ValidateChecklistBracePattern(entry.Path); err != nil {
			return nil, fmt.Errorf("invalid checklist pattern %q: %w", entry.Path, err)
		}
		ref := ""
		if strings.TrimSpace(entry.RuleFile) != "" {
			if strings.TrimSpace(entry.Rule) != "" {
				return nil, fmt.Errorf("checklist rule %q must not set both rule and rule_file", entry.Path)
			}
			ref = strings.TrimSpace(entry.RuleFile)
		} else if candidate := strings.TrimSpace(entry.Rule); looksLikeRuleFileRef(candidate) {
			ref = candidate
		}
		if ref != "" {
			clean, err := cleanRuleRelPath(ref)
			if err != nil {
				return nil, fmt.Errorf("read checklist rule %q: %w", ref, err)
			}
			text, ok := cache[clean]
			if !ok {
				doc, err := readLocalRuleFile(rootDir, clean, allowedRuleDocExts)
				if err != nil {
					return nil, fmt.Errorf("read checklist rule %q: %w", ref, err)
				}
				text = strings.TrimRight(string(doc), "\r\n")
				cache[clean] = text
			}
			entry.Rule = text
			entry.RuleFile = ""
		}
		expandedBytes += len(entry.Rule)
		if expandedBytes > MaxChecklistExpandedBytes {
			return nil, fmt.Errorf("expanded checklist rules exceed maximum size (%d bytes)", MaxChecklistExpandedBytes)
		}
	}
	return &cfg, nil
}

// loadChecklistConfig reads .margo/checklists.json and referenced rule files
// from the trusted base revision in git, rejecting symlinks, denied paths, and
// blobs larger than MaxRuleFileBytes. Non-fatal config errors are returned as
// observable warnings rather than aborting Prepare.
func loadChecklistConfig(ctx context.Context, dir, base string) (*ChecklistConfig, []string, error) {
	if base == "" || base == emptyTree {
		return nil, nil, nil
	}
	meta, err := lsTreeRegularBlobs(ctx, dir, base, []string{ChecklistConfigPath})
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, []string{fmt.Sprintf("could not inspect %s from base revision: %v (built-in checklists remain enabled)", ChecklistConfigPath, err)}, nil
	}
	cfgMeta, ok := meta[ChecklistConfigPath]
	if !ok {
		return nil, nil, nil
	}
	if cfgMeta.size > MaxRuleFileBytes {
		return nil, []string{fmt.Sprintf("ignored %s from base revision: exceeds %d byte limit (built-in checklists remain enabled)", ChecklistConfigPath, MaxRuleFileBytes)}, nil
	}
	blobs, _, err := batchReadBlobs(ctx, dir, base, []string{ChecklistConfigPath})
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, []string{fmt.Sprintf("could not read %s from base revision: %v (built-in checklists remain enabled)", ChecklistConfigPath, err)}, nil
	}
	if len(blobs) == 0 {
		return nil, nil, nil
	}

	var cfg ChecklistConfig
	if err := json.Unmarshal([]byte(blobs[0].Content), &cfg); err != nil {
		return nil, []string{fmt.Sprintf("ignored invalid %s from base revision: %v (built-in checklists remain enabled)", ChecklistConfigPath, err)}, nil
	}

	var warnings []string
	if len(cfg.Rules) > MaxChecklistRuleEntries {
		warnings = append(warnings, fmt.Sprintf("%s has %d rules; truncated to %d", ChecklistConfigPath, len(cfg.Rules), MaxChecklistRuleEntries))
		cfg.Rules = cfg.Rules[:MaxChecklistRuleEntries]
	}

	// Identify and deduplicate referenced rule files across entries.
	type parsedEntry struct {
		rule   ChecklistRule
		refKey string
		valid  bool
	}
	entries := make([]parsedEntry, len(cfg.Rules))
	seenRef := make(map[string]bool)
	var uniqueRefs []string
	for i, entry := range cfg.Rules {
		if err := ValidateChecklistBracePattern(entry.Path); err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped checklist rule with invalid pattern %q: %v", entry.Path, err))
			continue
		}
		ref := ""
		if strings.TrimSpace(entry.RuleFile) != "" {
			if strings.TrimSpace(entry.Rule) != "" {
				warnings = append(warnings, fmt.Sprintf("skipped checklist rule %q: sets both rule and rule_file", entry.Path))
				continue
			}
			ref = strings.TrimSpace(entry.RuleFile)
		} else if candidate := strings.TrimSpace(entry.Rule); looksLikeRuleFileRef(candidate) {
			ref = candidate
		}
		if ref == "" {
			entries[i] = parsedEntry{rule: entry, valid: true}
			continue
		}
		clean, err := cleanRuleRelPath(ref)
		if err != nil || !allowedRuleDocExts[strings.ToLower(pathpkg.Ext(clean))] {
			warnings = append(warnings, fmt.Sprintf("skipped checklist rule reference %q: invalid or disallowed path", ref))
			continue
		}
		entries[i] = parsedEntry{rule: entry, refKey: clean, valid: true}
		if !seenRef[clean] {
			seenRef[clean] = true
			uniqueRefs = append(uniqueRefs, clean)
		}
	}

	docCache := make(map[string]string, len(uniqueRefs))
	if len(uniqueRefs) > 0 {
		refMeta, err := lsTreeRegularBlobs(ctx, dir, base, uniqueRefs)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			warnings = append(warnings, fmt.Sprintf("could not inspect referenced checklist rule files from base revision: %v", err))
		} else {
			var readable []string
			for _, ref := range uniqueRefs {
				info, exists := refMeta[ref]
				if !exists {
					warnings = append(warnings, fmt.Sprintf("skipped missing or non-regular checklist rule file %q", ref))
					continue
				}
				if info.size > MaxRuleFileBytes {
					warnings = append(warnings, fmt.Sprintf("skipped checklist rule file %q: exceeds %d byte limit", ref, MaxRuleFileBytes))
					continue
				}
				readable = append(readable, ref)
			}
			if len(readable) > 0 {
				loaded, _, readErr := batchReadBlobs(ctx, dir, base, readable)
				if readErr != nil && ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				for _, rf := range loaded {
					docCache[rf.Path] = strings.TrimRight(rf.Content, "\r\n")
				}
				if readErr != nil {
					warnings = append(warnings, fmt.Sprintf("some checklist rule files could not be read from base revision: %v", readErr))
				}
			}
		}
	}

	resolved := make([]ChecklistRule, 0, len(entries))
	expandedBytes := 0
	for _, pe := range entries {
		if !pe.valid {
			continue
		}
		rule := pe.rule
		if pe.refKey != "" {
			text, ok := docCache[pe.refKey]
			if !ok {
				continue
			}
			rule.Rule = text
			rule.RuleFile = ""
		}
		if expandedBytes+len(rule.Rule) > MaxChecklistExpandedBytes {
			warnings = append(warnings, fmt.Sprintf("remaining checklist rules omitted: expanded size exceeds %d byte limit", MaxChecklistExpandedBytes))
			break
		}
		expandedBytes += len(rule.Rule)
		resolved = append(resolved, rule)
	}
	cfg.Rules = resolved
	return &cfg, warnings, nil
}

type gitBlobMeta struct {
	size int64
}

// lsTreeRegularBlobs inspects paths at rev using --literal-pathspecs and
// ls-tree -l -z --full-tree, returning only regular blobs (100644/100755) and
// their sizes without reading blob payloads.
func lsTreeRegularBlobs(ctx context.Context, dir, rev string, paths []string) (map[string]gitBlobMeta, error) {
	out := make(map[string]gitBlobMeta, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	const maxArgBytes = 16 * 1024
	start := 0
	for start < len(paths) {
		end := start
		argBytes := 0
		for end < len(paths) && (end == start || argBytes+len(paths[end])+1 <= maxArgBytes) {
			argBytes += len(paths[end]) + 1
			end++
		}
		args := append([]string{"--literal-pathspecs", "ls-tree", "-l", "-z", "--full-tree", rev, "--"}, paths[start:end]...)
		raw, err := gitRun(ctx, dir, args...)
		if err != nil {
			return nil, err
		}
		for _, entry := range strings.Split(raw, "\x00") {
			meta, p, ok := strings.Cut(entry, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) < 4 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
				continue
			}
			sz, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil || sz < 0 {
				continue
			}
			out[p] = gitBlobMeta{size: sz}
		}
		start = end
	}
	return out, nil
}
