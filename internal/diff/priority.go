package diff

import (
	"path"
	"strings"
)

var secondaryDirs = map[string]bool{
	"test": true, "tests": true, "testdata": true, "__tests__": true,
	"__snapshots__": true, "fixture": true, "fixtures": true,
	"mock": true, "mocks": true, "doc": true, "docs": true,
	"example": true, "examples": true, "bench": true, "benchmarks": true,
}

var secondaryExts = map[string]bool{
	".snap": true, ".golden": true, ".json": true, ".jsonl": true,
	".yaml": true, ".yml": true, ".toml": true, ".xml": true,
	".csv": true, ".tsv": true, ".svg": true, ".md": true,
	".mdx": true, ".rst": true, ".txt": true, ".sql": true,
	".lock": true, ".map": true,
}

// IsSecondaryPath identifies docs, data, tests and similar files that yield
// space to implementation code when the review or prompt budget is tight.
func IsSecondaryPath(p string) bool {
	lower := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	for _, seg := range strings.Split(path.Dir(lower), "/") {
		if secondaryDirs[seg] {
			return true
		}
	}
	base := path.Base(lower)
	if strings.HasSuffix(base, ".pb.go") || strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") {
		return true
	}
	if strings.HasPrefix(base, "test_") || strings.HasPrefix(base, "tests_") || strings.HasPrefix(base, "spec_") || strings.HasPrefix(base, "mock_") {
		return true
	}
	if strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.Contains(base, "_spec.") || strings.Contains(base, "_mock.") {
		return true
	}
	return secondaryExts[path.Ext(base)]
}
