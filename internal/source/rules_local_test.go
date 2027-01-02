package source

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/repopath"
)

func numberedDiffFile(f *diff.File) string {
	var b strings.Builder
	diff.AppendNumberedFile(&b, f, nil)
	return b.String()
}

func numberedDiffFiles(files []*diff.File) string {
	var b strings.Builder
	for i, f := range files {
		if i != 0 {
			b.WriteByte('\n')
		}
		diff.AppendNumberedFile(&b, f, nil)
	}
	return b.String()
}

var allowedLocalRuleExts = map[string]bool{
	".md":       true,
	".txt":      true,
	".markdown": true,
	".json":     true,
}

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
