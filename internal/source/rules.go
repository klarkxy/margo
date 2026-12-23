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
	"strings"

	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/repopath"
)

// MaxRuleFileBytes caps any single repository rule or checklist override file.
const MaxRuleFileBytes = 512 * 1024

// ChecklistConfigPath is the optional repository-relative checklist override config.
const ChecklistConfigPath = ".margo/checklists.json"

// ErrRuleFileTooLarge indicates a rule or checklist file exceeded MaxRuleFileBytes.
var ErrRuleFileTooLarge = errors.New("rule file exceeds maximum size")

// ChecklistRule defines one path-scoped checklist override or merge entry.
type ChecklistRule struct {
	Path         string `json:"path"`
	Rule         string `json:"rule"`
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

	// Verify resolved symlink target (if any) stays within rootDir, is not a
	// denied sensitive path, and keeps an allowed extension.
	if err := verifyResolvedRulePath(rootDir, clean, allowedExts); err != nil {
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

func verifyResolvedRulePath(rootDir, cleanRel string, allowedExts map[string]bool) error {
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

// looksLikeRuleFileRef reports whether s is a single-line relative file path
// pointing to a .md/.txt/.markdown document rather than inline rule text.
func looksLikeRuleFileRef(s string) bool {
	if s == "" || strings.ContainsAny(s, "\r\n\t ") {
		return false
	}
	return allowedRuleDocExts[strings.ToLower(pathpkg.Ext(strings.ReplaceAll(s, "\\", "/")))]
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
	for i := range cfg.Rules {
		ref := strings.TrimSpace(cfg.Rules[i].Rule)
		if !looksLikeRuleFileRef(ref) {
			continue
		}
		doc, err := readLocalRuleFile(rootDir, ref, allowedRuleDocExts)
		if err != nil {
			return nil, fmt.Errorf("read checklist rule %q: %w", ref, err)
		}
		cfg.Rules[i].Rule = strings.TrimRight(string(doc), "\r\n")
	}
	return &cfg, nil
}

// loadChecklistConfig reads .margo/checklists.json and referenced rule files
// from the trusted base revision in git, rejecting symlinks, denied paths, and
// blobs larger than MaxRuleFileBytes.
func loadChecklistConfig(ctx context.Context, dir, base string) (*ChecklistConfig, error) {
	if base == "" || base == emptyTree {
		return nil, nil
	}
	content, ok, err := readRegularBaseBlob(ctx, dir, base, ChecklistConfigPath)
	if err != nil || !ok {
		return nil, err
	}
	var cfg ChecklistConfig
	if err := json.Unmarshal([]byte(content), &cfg); err != nil {
		return nil, nil
	}
	var resolved []ChecklistRule
	for _, entry := range cfg.Rules {
		ref := strings.TrimSpace(entry.Rule)
		if looksLikeRuleFileRef(ref) {
			clean, cleanErr := cleanRuleRelPath(ref)
			if cleanErr != nil {
				continue
			}
			doc, docOK, docErr := readRegularBaseBlob(ctx, dir, base, clean)
			if docErr != nil {
				return nil, docErr
			}
			if !docOK {
				continue
			}
			entry.Rule = strings.TrimRight(doc, "\r\n")
		}
		resolved = append(resolved, entry)
	}
	cfg.Rules = resolved
	return &cfg, nil
}

func readRegularBaseBlob(ctx context.Context, dir, base, relPath string) (string, bool, error) {
	clean, err := cleanRuleRelPath(relPath)
	if err != nil {
		return "", false, nil
	}
	out, err := gitRun(ctx, dir, "ls-tree", "-z", base, "--", clean)
	if err != nil {
		return "", false, err
	}
	foundRegular := false
	for _, entry := range strings.Split(out, "\x00") {
		metadata, p, ok := strings.Cut(entry, "\t")
		mode, _, _ := strings.Cut(metadata, " ")
		if ok && p == clean && (mode == "100644" || mode == "100755") {
			foundRegular = true
			break
		}
	}
	if !foundRegular {
		return "", false, nil
	}
	rules, _, err := batchReadBlobs(ctx, dir, base, []string{clean})
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, nil
	}
	if len(rules) == 0 {
		return "", false, nil
	}
	return rules[0].Content, true, nil
}
