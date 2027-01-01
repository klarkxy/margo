package main

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state/legacy/legacytest"
	"github.com/klarkxy/margo/internal/store"
)

func stateImportFixtureDB(t *testing.T, stateDir string) string {
	t.Helper()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	dbPath := filepath.Join(stateDir, "margo.db")
	legacytest.CreateFixtureDB(t, dbPath)
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(5000)")
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	dsn := (&url.URL{Scheme: "file", Path: slash, RawQuery: query.Encode()}).String()
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	draft := store.Draft{ID: "r-1-aaaaaaa-1", Owner: "o", Repo: "r", Number: 1, Title: "t", Status: store.DraftOpen, CreatedAt: base, Findings: []finding.Finding{}, RetryDrops: []string{}}
	data, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO drafts(id, owner, repo, number, head_sha, status, posting, created_at, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		draft.ID, "o", "r", 1, "aaaaaaa1", store.DraftOpen, 0, base.UnixMilli(), string(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`INSERT INTO jobs(id, kind, repo, number, head_sha, status, created_at, started_at, finished_at) VALUES (1, ?, 'o/r', 1, 'aaaaaaa1', ?, ?, ?, ?)`,
		"watch", "done", base.UnixMilli(), base.Add(time.Minute).UnixMilli(), base.Add(2*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func TestStateImportRefusesOutInsideStateDir(t *testing.T) {
	stateDir := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	for _, out := range []string{stateDir, filepath.Join(stateDir, "sub"), filepath.Join(stateDir, "a", "b")} {
		if code := runStateImport([]string{"--out", out}); code != 2 {
			t.Errorf("--out %s exited %d, want 2", out, code)
		}
	}
	missingState := filepath.Join(t.TempDir(), "future-state")
	t.Cleanup(store.SetStateDirForTest(missingState))
	for _, out := range []string{missingState, filepath.Join(missingState, "sub")} {
		if code := runStateImport([]string{"--out", out}); code != 2 {
			t.Errorf("missing stateDir --out %s exited %d, want 2", out, code)
		}
	}
}

func TestStateImportRefusesCaseChangedOutInsideStateDir(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case-insensitive containment is windows-specific")
	}
	stateDir := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(stateDir))
	for _, out := range []string{
		strings.ToUpper(stateDir),
		filepath.Join(strings.ToUpper(stateDir), "sub"),
		filepath.Join(strings.ToUpper(stateDir), "nested", "dir"),
	} {
		if code := runStateImport([]string{"--out", out}); code != 2 {
			t.Errorf("case-changed --out %s inside the state dir exited %d, want 2", out, code)
		}
	}
}

func TestStateImportMissingDBLeavesOutUntouched(t *testing.T) {
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	missingDB := filepath.Join(t.TempDir(), "does-not-exist.db")

	newOut := filepath.Join(t.TempDir(), "new-out")
	if code := runStateImport([]string{"--db", missingDB, "--out", newOut}); code != 1 {
		t.Fatalf("missing --db exited %d, want 1", code)
	}
	if _, err := os.Stat(newOut); !os.IsNotExist(err) {
		t.Errorf("failed import created --out dir: %v", err)
	}

	emptyOut := t.TempDir()
	if code := runStateImport([]string{"--db", missingDB, "--out", emptyOut}); code != 1 {
		t.Fatalf("missing --db with existing empty --out exited %d, want 1", code)
	}
	if _, err := os.Stat(filepath.Join(emptyOut, "format.json")); !os.IsNotExist(err) {
		t.Errorf("failed import left stray format.json: %v", err)
	}
}

func TestStateImportRefusesNonEmptyOut(t *testing.T) {
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := runStateImport([]string{"--out", out}); code != 2 {
		t.Errorf("non-empty --out exited %d, want 2", code)
	}
}

func TestStateImportRequiresOut(t *testing.T) {
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))
	if code := runStateImport(nil); code != 2 {
		t.Errorf("missing --out exited %d, want 2", code)
	}
}

func TestStateImportHappyPath(t *testing.T) {
	fixtureState := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(fixtureState))
	dbPath := stateImportFixtureDB(t, fixtureState)
	out := filepath.Join(t.TempDir(), "imported")
	var code int
	stdout := captureStdout(t, func() {
		code = runStateImport([]string{"--db", dbPath, "--out", out})
	})
	if code != 0 {
		t.Fatalf("exited %d:\n%s", code, stdout)
	}
	for _, want := range []string{
		"rows: drafts=1 pr_findings=0 jobs=1",
		"jobs started: 1",
		"drafts imported: open=1",
		"attempts by outcome: succeeded=1",
		"PR docs written: 1",
		"drafts: ok (loaded 1, source 1)",
		"findings: ok (loaded 0, source 0)",
		"started events: ok (loaded 1, source 1)",
		"finished events: ok (loaded 1, source 1)",
		"skipped lines: ok (loaded 0, source 0)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "MISMATCH") {
		t.Errorf("output has a mismatch:\n%s", stdout)
	}
	for _, name := range []string{"format.json", "legacy-import.json", filepath.Join("prs", "o~r~1.json"), filepath.Join("attempts", "2024-01.jsonl")} {
		if _, err := os.Stat(filepath.Join(out, name)); err != nil {
			t.Errorf("%s missing: %v", name, err)
		}
	}
}

func TestStateImportHappyPathJSON(t *testing.T) {
	fixtureState := t.TempDir()
	t.Cleanup(store.SetStateDirForTest(fixtureState))
	dbPath := stateImportFixtureDB(t, fixtureState)
	out := filepath.Join(t.TempDir(), "imported")
	var code int
	stdout := captureStdout(t, func() {
		code = runStateImport([]string{"--db", dbPath, "--out", out, "--json"})
	})
	if code != 0 {
		t.Fatalf("exited %d:\n%s", code, stdout)
	}
	var report struct {
		Report struct {
			Rows map[string]int `json:"rows"`
		} `json:"report"`
		Checks []struct {
			Name string `json:"name"`
			OK   bool   `json:"ok"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, stdout)
	}
	if report.Report.Rows["drafts"] != 1 {
		t.Errorf("rows = %#v", report.Report.Rows)
	}
	for _, check := range report.Checks {
		if !check.OK {
			t.Errorf("check %s not ok", check.Name)
		}
	}
}

func makeStateImportDirLink(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s: %v: %s", link, target, err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("os.Symlink(%q, %q): %v", target, link, err)
	}
}

func TestCheckStateImportOutRejectsLinkedStateDir(t *testing.T) {
	stateDir := t.TempDir()
	linkedState := filepath.Join(t.TempDir(), "state-link")
	makeStateImportDirLink(t, stateDir, linkedState)

	if err := checkStateImportOut(linkedState, stateDir); err == nil || !strings.Contains(err.Error(), "is the state directory") {
		t.Fatalf("checkStateImportOut(linkedState) = %v, want exact state directory error", err)
	}
	nestedViaLink := filepath.Join(linkedState, "nested", "out")
	if err := checkStateImportOut(nestedViaLink, stateDir); err == nil || !strings.Contains(err.Error(), "is inside the state directory") {
		t.Fatalf("checkStateImportOut(nestedViaLink) = %v, want inside state directory error", err)
	}

	// Link to an outside empty directory is allowed.
	outside := t.TempDir()
	outsideLink := filepath.Join(t.TempDir(), "outside-link")
	makeStateImportDirLink(t, outside, outsideLink)
	if err := checkStateImportOut(filepath.Join(outsideLink, "new-out"), stateDir); err != nil {
		t.Fatalf("checkStateImportOut(outside link) = %v, want nil", err)
	}
}
