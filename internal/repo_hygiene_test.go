package internal_test

import (
	"bytes"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Dir(wd)
}

func TestMyGoImportBoundary(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "cmd/margo-tray/") || strings.HasPrefix(rel, "internal/tray/") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", rel, err)
			return nil
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if p == "github.com/egoist/mygo" || strings.HasPrefix(p, "github.com/egoist/mygo/") {
				t.Errorf("%s imports %q; MyGo may only be imported from cmd/margo-tray and internal/tray", rel, p)
			}
			if p == "github.com/ELY-Open-Source/CrychicUI" || strings.HasPrefix(p, "github.com/ELY-Open-Source/CrychicUI/") {
				t.Errorf("%s imports %q; CrychicUI may only be imported from cmd/margo-tray and internal/tray", rel, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func TestCrychicUIDiagramExcluded(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", rel, err)
			return nil
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if p == "github.com/ELY-Open-Source/CrychicUI/diagram" || strings.HasPrefix(p, "github.com/ELY-Open-Source/CrychicUI/diagram/") {
				t.Errorf("%s imports %q; CrychicUI/diagram is excluded to avoid linking pele-go", rel, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func goModHasModule(data []byte, target string) bool {
	var inBlock string
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := rawLine
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inBlock != "" {
			if line == ")" {
				inBlock = ""
				continue
			}
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.Trim(fields[0], `"`) == target {
				return true
			}
			if inBlock == "replace" {
				for i, f := range fields {
					if f == "=>" && i+1 < len(fields) && strings.Trim(fields[i+1], `"`) == target {
						return true
					}
				}
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kw := fields[0]
		if kw != "require" && kw != "replace" && kw != "tool" {
			continue
		}
		if fields[1] == "(" {
			inBlock = kw
			continue
		}
		if strings.Trim(fields[1], `"`) == target {
			return true
		}
		if kw == "replace" {
			for i, f := range fields {
				if f == "=>" && i+1 < len(fields) && strings.Trim(fields[i+1], `"`) == target {
					return true
				}
			}
		}
	}
	return false
}

func TestGoModExcludesWinres(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	if goModHasModule(data, "github.com/tc-hib/go-winres") {
		t.Fatalf("go.mod must not depend on github.com/tc-hib/go-winres; run it via `go run github.com/tc-hib/go-winres@...`")
	}
	if goModHasModule([]byte("module example.com/x\n// not go-winres; use go run github.com/tc-hib/go-winres@v0.3.3\n"), "github.com/tc-hib/go-winres") {
		t.Fatal("comment mentioning go-winres should not fail")
	}
	if !goModHasModule([]byte("require (\n\tgithub.com/tc-hib/go-winres v0.3.3\n)\n"), "github.com/tc-hib/go-winres") {
		t.Fatal("require of go-winres should be detected")
	}
}

func TestLFLineEndings(t *testing.T) {
	root := repoRoot(t)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(d.Name())
		if ext != ".go" && ext != ".md" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.IndexByte(data, '\r') >= 0 {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s contains CR (0x0D); expected LF line endings", filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}

func TestDependabotConfig(t *testing.T) {
	path := filepath.Join(repoRoot(t), ".github", "dependabot.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read .github/dependabot.yml: %v", err)
	}
	if bytes.IndexByte(data, '\r') >= 0 {
		t.Fatal(".github/dependabot.yml contains CR (0x0D); expected LF line endings")
	}
	text := string(data)
	for _, want := range []string{
		"version: 2",
		`package-ecosystem: "gomod"`,
		`directory: "/"`,
		`interval: "daily"`,
		"cooldown:",
		"default-days: 7",
		`dependency-name: "charm.land/fantasy"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf(".github/dependabot.yml missing %q:\n%s", want, text)
		}
	}
}
