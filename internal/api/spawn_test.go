package api

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestStartServiceRefusesTestBinary(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"margo.test", "margo.test.exe", "MARGO.TEST.EXE", "api.Test"} {
		exe := filepath.Join(dir, "missing", name)
		err := StartService(exe)
		if err == nil || !strings.Contains(err.Error(), "test binary") {
			t.Fatalf("StartService(%q) = %v, want test binary refusal", exe, err)
		}
	}
}

func TestIsTestBinary(t *testing.T) {
	for exe, want := range map[string]bool{
		`C:\bin\margo.exe`:               false,
		"/usr/local/bin/margo":           false,
		"margo-test.exe":                 false,
		`C:\tmp\go-build\margo.test.exe`: true,
		"/tmp/go-build/margo.test":       true,
		"./margo.test/":                  true,
	} {
		if got := isTestBinary(exe); got != want {
			t.Errorf("isTestBinary(%q) = %v, want %v", exe, got, want)
		}
	}
}
