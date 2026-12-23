package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadLocalRuleFileSafeBoundaries(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	writeFile(t, root, ".margo/rules/go.md", "Check mutex copies.\n")
	writeFile(t, root, ".env", "SECRET=123\n")
	writeFile(t, root, "script.sh", "echo hi\n")
	writeFile(t, outside, "escape.md", "OUTSIDE_SECRET\n")

	data, err := ReadLocalRuleFile(root, ".margo/rules/go.md")
	if err != nil {
		t.Fatalf("valid rule read failed: %v", err)
	}
	if string(data) != "Check mutex copies.\n" {
		t.Fatalf("unexpected content: %q", string(data))
	}

	if _, err := ReadLocalRuleFile(root, "../escape.md"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, err := ReadLocalRuleFile(root, filepath.Join(outside, "escape.md")); err == nil {
		t.Fatal("expected absolute path to be rejected")
	}
	if _, err := ReadLocalRuleFile(root, "script.sh"); err == nil {
		t.Fatal("expected unsupported extension to be rejected")
	}

	// Out-of-root symlink must be rejected by os.OpenInRoot.
	escapeLink := filepath.Join(root, "escape-link.md")
	if err := os.Symlink(filepath.Join(outside, "escape.md"), escapeLink); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, err := ReadLocalRuleFile(root, "escape-link.md"); err == nil {
		t.Fatal("expected escaping symlink to be rejected by os.OpenInRoot")
	}

	// In-root symlink to a sensitive file must also be rejected.
	envLink := filepath.Join(root, "env-link.md")
	if err := os.Symlink(filepath.Join(root, ".env"), envLink); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, err := ReadLocalRuleFile(root, "env-link.md"); err == nil {
		t.Fatal("expected symlink to .env to be rejected")
	}
}

func TestReadLocalRuleFileEnforces512KBCap(t *testing.T) {
	root := t.TempDir()

	exact := strings.Repeat("a", MaxRuleFileBytes)
	writeFile(t, root, "exact.md", exact)
	got, err := ReadLocalRuleFile(root, "exact.md")
	if err != nil {
		t.Fatalf("file at exact 512 KB limit failed: %v", err)
	}
	if len(got) != MaxRuleFileBytes {
		t.Fatalf("len = %d, want %d", len(got), MaxRuleFileBytes)
	}

	oversized := strings.Repeat("b", MaxRuleFileBytes+1)
	writeFile(t, root, "oversized.md", oversized)
	_, err = ReadLocalRuleFile(root, "oversized.md")
	if !errors.Is(err, ErrRuleFileTooLarge) {
		t.Fatalf("expected ErrRuleFileTooLarge, got %v", err)
	}
}

func TestLoadLocalChecklistConfig(t *testing.T) {
	t.Run("missing config returns nil", func(t *testing.T) {
		cfg, err := LoadLocalChecklistConfig(t.TempDir())
		if err != nil || cfg != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", cfg, err)
		}
	})

	t.Run("resolves local rule file reference and inline rule", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".margo/rules/go.md", "Custom Go rule\n")
		writeFile(t, root, ".margo/checklists.json", `{
  "disable_builtins": false,
  "rules": [
    {"path": "**/*.go", "rule": ".margo/rules/go.md", "merge_builtin": true},
    {"path": "**/*.sql", "rule": "Always review migration locks."}
  ]
}`)
		cfg, err := LoadLocalChecklistConfig(root)
		if err != nil {
			t.Fatalf("LoadLocalChecklistConfig failed: %v", err)
		}
		if cfg == nil || len(cfg.Rules) != 2 {
			t.Fatalf("unexpected config: %+v", cfg)
		}
		if cfg.Rules[0].Rule != "Custom Go rule" || !cfg.Rules[0].MergeBuiltin {
			t.Fatalf("unexpected Go rule: %+v", cfg.Rules[0])
		}
		if cfg.Rules[1].Rule != "Always review migration locks." {
			t.Fatalf("unexpected SQL rule: %+v", cfg.Rules[1])
		}
	})

	t.Run("rejects escaping symlink referenced in checklists.json", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		writeFile(t, outside, "outside.md", "SECRET\n")
		link := filepath.Join(root, ".margo", "rules", "escape.md")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "outside.md"), link); err != nil {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		writeFile(t, root, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule":".margo/rules/escape.md"}]}`)
		if _, err := LoadLocalChecklistConfig(root); err == nil {
			t.Fatal("expected escaping rule symlink to be rejected")
		}
	})

	t.Run("rejects oversized rule file referenced in checklists.json", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".margo/rules/huge.md", strings.Repeat("x", MaxRuleFileBytes+1))
		writeFile(t, root, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule":".margo/rules/huge.md"}]}`)
		_, err := LoadLocalChecklistConfig(root)
		if !errors.Is(err, ErrRuleFileTooLarge) {
			t.Fatalf("expected ErrRuleFileTooLarge, got %v", err)
		}
	})
}

func TestParseBatchBlobsSkipsOversizedRules(t *testing.T) {
	paths := []string{"big/AGENTS.md", "AGENTS.md"}
	bigSize := MaxRuleFileBytes + 10
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob %d\n", bigSize)
	buf.Write(bytes.Repeat([]byte("x"), bigSize))
	buf.WriteByte('\n')
	buf.WriteString("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb blob 5\nhello\n")

	rules, consumed, err := parseBatchBlobs(&buf, paths)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if consumed != 2 {
		t.Fatalf("consumed = %d, want 2", consumed)
	}
	if len(rules) != 1 || rules[0].Path != "AGENTS.md" || rules[0].Content != "hello" {
		t.Fatalf("unexpected rules: %+v", rules)
	}
}

func TestLoadChecklistConfigUsesBaseRevisionAndSkipsSymlinks(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, ".margo/rules/go.md", "Base Go rule\n")
	writeFile(t, dir, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule":".margo/rules/go.md","merge_builtin":true}]}`)
	writeFile(t, dir, "main.go", "package main\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")

	// Modify checklists.json in working tree (untrusted head): must NOT be used.
	writeFile(t, dir, ".margo/checklists.json", `{"disable_builtins":true}`)
	writeFile(t, dir, "main.go", "package main\nfunc f() {}\n")

	input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.Checklists == nil || input.Checklists.DisableBuiltins || len(input.Checklists.Rules) != 1 {
		t.Fatalf("expected base checklists config, got %+v", input.Checklists)
	}
	if input.Checklists.Rules[0].Rule != "Base Go rule" {
		t.Fatalf("unexpected rule content: %+v", input.Checklists.Rules[0])
	}
}

func TestChecklistRuleFileWithSpacesDeduplicationAndValidation(t *testing.T) {
	t.Run("explicit rule_file supports spaces and deduplicates", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".margo/rules/go checks.md", "Space path Go rule\n")
		writeFile(t, root, ".margo/checklists.json", `{
  "rules": [
    {"path": "a/**/*.go", "rule_file": ".margo/rules/go checks.md"},
    {"path": "b/**/*.go", "rule_file": ".margo/rules/go checks.md"}
  ]
}`)
		cfg, err := LoadLocalChecklistConfig(root)
		if err != nil {
			t.Fatalf("LoadLocalChecklistConfig failed: %v", err)
		}
		if len(cfg.Rules) != 2 || cfg.Rules[0].Rule != "Space path Go rule" || cfg.Rules[1].Rule != "Space path Go rule" {
			t.Fatalf("unexpected rules: %+v", cfg.Rules)
		}
	})

	t.Run("rejects rule setting both inline rule and rule_file", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, ".margo/rules/go.md", "file rule\n")
		writeFile(t, root, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule":"inline","rule_file":".margo/rules/go.md"}]}`)
		if _, err := LoadLocalChecklistConfig(root); err == nil {
			t.Fatal("expected error when both rule and rule_file are set")
		}
	})

	t.Run("rejects excessive brace expansions", func(t *testing.T) {
		root := t.TempDir()
		// 2^7 = 128 > 64 expansions.
		pat := "{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}.go"
		writeFile(t, root, ".margo/checklists.json", fmt.Sprintf(`{"rules":[{"path":%q,"rule":"x"}]}`, pat))
		_, err := LoadLocalChecklistConfig(root)
		if !errors.Is(err, ErrTooManyBraceExpansions) {
			t.Fatalf("expected ErrTooManyBraceExpansions, got %v", err)
		}
	})
}

func TestLoadChecklistConfigHandlesCorruptJSONAndMagicFilenames(t *testing.T) {
	t.Run("corrupt base checklists.json surfaces warning", func(t *testing.T) {
		dir := initRepo(t)
		writeFile(t, dir, ".margo/checklists.json", `{not valid json`)
		writeFile(t, dir, "main.go", "package main\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "base")
		writeFile(t, dir, "main.go", "package main\nfunc x() {}\n")

		input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
		if err != nil {
			t.Fatalf("Prepare should not abort on corrupt checklists.json: %v", err)
		}
		defer cleanup()
		if input.Checklists != nil {
			t.Fatalf("expected nil Checklists on corrupt JSON, got %+v", input.Checklists)
		}
		if len(input.ChecklistWarnings) == 0 || !strings.Contains(input.ChecklistWarnings[0], "ignored invalid .margo/checklists.json") {
			t.Fatalf("expected explicit warning for corrupt checklists.json, got %+v", input.ChecklistWarnings)
		}
	})

	t.Run("magic pathspec filename in base rule_file loads literally", func(t *testing.T) {
		dir := initRepo(t)
		writeFile(t, dir, ".margo/rules/[go].md", "Literal bracket rule\n")
		writeFile(t, dir, ".margo/checklists.json", `{"rules":[{"path":"**/*.go","rule_file":".margo/rules/[go].md"}]}`)
		writeFile(t, dir, "main.go", "package main\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "base")
		writeFile(t, dir, "main.go", "package main\nfunc y() {}\n")

		input, cleanup, err := Prepare(context.Background(), Options{RepoDir: dir})
		if err != nil {
			t.Fatalf("Prepare failed with literal bracket filename: %v", err)
		}
		defer cleanup()
		if input.Checklists == nil || len(input.Checklists.Rules) != 1 || input.Checklists.Rules[0].Rule != "Literal bracket rule" {
			t.Fatalf("expected literal bracket rule to load, got %+v warnings=%+v", input.Checklists, input.ChecklistWarnings)
		}
	})
}
