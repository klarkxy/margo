package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/state/legacy"
	"github.com/klarkxy/margo/internal/store"
)

// runStateImport is the hidden one-shot importer dry-run command. It is not
// listed in the usage text; the runtime still reads the SQLite store.
func runStateImport(args []string) int {
	return runStateImportIO(args, os.Stdout, os.Stderr)
}

func runStateImportIO(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("state-import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir, stateErr := store.StateDir()
	defaultDB := ""
	if stateErr == nil {
		defaultDB = filepath.Join(stateDir, "margo.db")
	}
	dbPath := fs.String("db", defaultDB, "legacy SQLite database to import (read-only)")
	outDir := fs.String("out", "", "destination state directory (must be empty or missing)")
	asJSON := fs.Bool("json", false, "write JSON")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo state-import --out DIR [--db PATH] [--json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"db": true, "out": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 || *outDir == "" {
		fs.Usage()
		return 2
	}
	if stateErr != nil {
		fmt.Fprintln(stderr, stateErr)
		return 2
	}
	if err := checkStateImportOut(*outDir, stateDir); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if err := checkStateImportDB(*dbPath); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	dst, err := state.Open(*outDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	report, err := legacy.Import(context.Background(), *dbPath, dst, time.Now())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	reopened, err := state.Open(*outDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	verify, err := verifyStateImport(reopened, report)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(verify); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		printStateImport(stdout, verify)
	}
	if verify.OK() {
		return 0
	}
	return 1
}

// checkStateImportDB verifies the source database exists and is readable
// before creating the destination directory or writing format.json.
func checkStateImportDB(dbPath string) error {
	if dbPath == "" {
		return errors.New("missing --db path")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("--db %s is a directory", dbPath)
	}
	f, err := os.Open(dbPath)
	if err != nil {
		return err
	}
	return f.Close()
}

// checkStateImportOut refuses destinations inside the state directory and
// non-empty directories.
func checkStateImportOut(out, stateDir string) error {
	resolvedOut := normalizeStateImportPath(out)
	resolvedState := normalizeStateImportPath(stateDir)
	if resolvedOut == resolvedState {
		return fmt.Errorf("--out %s is the state directory", out)
	}
	if rel, err := filepath.Rel(resolvedState, resolvedOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("--out %s is inside the state directory %s", out, stateDir)
	}
	entries, err := os.ReadDir(out)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("--out %s exists and is not empty", out)
	}
	return nil
}

func normalizeStateImportPath(p string) string {
	resolved := filepath.Clean(resolveStateImportPath(p))
	if runtime.GOOS == "windows" {
		return strings.ToLower(resolved)
	}
	return resolved
}

func resolveStateImportPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	// Walk up to the deepest existing ancestor so symlinks, Windows 8.3 short
	// paths (such as RUNNER~1 -> runneradmin), and on-disk casing resolve
	// consistently even when the target path does not exist yet.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

type stateImportCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Loaded int    `json:"loaded"`
	Source int    `json:"source"`
}

type stateImportVerify struct {
	Report       legacy.Report      `json:"report"`
	LoadFiles    int                `json:"load_files"`
	LoadDuration string             `json:"load_duration"`
	ScanFiles    int                `json:"scan_files"`
	ScanEvents   int                `json:"scan_events"`
	ScanSkipped  int                `json:"scan_skipped"`
	ScanDuration string             `json:"scan_duration"`
	Checks       []stateImportCheck `json:"checks"`
}

func (v stateImportVerify) OK() bool {
	for _, check := range v.Checks {
		if !check.OK {
			return false
		}
	}
	return true
}

func verifyStateImport(dst *state.Store, report legacy.Report) (stateImportVerify, error) {
	verify := stateImportVerify{Report: report}
	docs, loadReport, err := dst.LoadPRs()
	if err != nil {
		return verify, err
	}
	verify.LoadFiles = loadReport.Files
	verify.LoadDuration = loadReport.Duration.Round(time.Microsecond).String()
	var started, finished int
	scanReport, err := dst.ScanAttempts(func(ev state.AttemptEvent) error {
		switch ev.Ev {
		case state.EvStarted:
			started++
		case state.EvFinished:
			finished++
		}
		return nil
	})
	if err != nil {
		return verify, err
	}
	verify.ScanFiles = scanReport.Files
	verify.ScanEvents = scanReport.Events
	verify.ScanSkipped = len(scanReport.Skipped)
	verify.ScanDuration = scanReport.Duration.Round(time.Microsecond).String()
	drafts, findings := 0, 0
	for _, doc := range docs {
		drafts += len(doc.Drafts)
		findings += len(doc.Findings)
	}
	verify.Checks = []stateImportCheck{
		{Name: "drafts", Loaded: drafts, Source: report.Rows["drafts"], OK: drafts == report.Rows["drafts"]},
		{Name: "findings", Loaded: findings, Source: report.Rows["pr_findings"], OK: findings == report.Rows["pr_findings"]},
		{Name: "started events", Loaded: started, Source: report.JobsStarted, OK: started == report.JobsStarted},
		{Name: "finished events", Loaded: finished, Source: started, OK: finished == started},
		{Name: "skipped lines", Loaded: verify.ScanSkipped, Source: 0, OK: verify.ScanSkipped == 0},
	}
	return verify, nil
}

func printStateImport(w io.Writer, verify stateImportVerify) {
	report := verify.Report
	fmt.Fprintf(w, "rows: %s\n", formatStateImportCounts(report.Rows, []string{"drafts", "pr_findings", "jobs", "service_state", "pulls", "etags", "watch_attempts"}))
	fmt.Fprintf(w, "jobs started: %d\n", report.JobsStarted)
	fmt.Fprintf(w, "drafts imported: %s\n", formatStateImportMap(report.DraftsImported))
	fmt.Fprintf(w, "findings imported: %s\n", formatStateImportMap(report.FindingsImported))
	fmt.Fprintf(w, "attempts by outcome: %s\n", formatStateImportMap(report.AttemptsByOutcome))
	fmt.Fprintf(w, "attempts by legacy status: %s\n", formatStateImportMap(report.AttemptsByLegacyStatus))
	fmt.Fprintf(w, "requests imported: %d\n", report.RequestsImported)
	fmt.Fprintf(w, "dropped: pulls=%d etags=%d watch_attempts=%d queued_watch=%d never_started_canceled=%d not_started_skipped=%d posting_claims=%d\n",
		report.PullsDropped, report.EtagsDropped, report.WatchAttemptsDropped, report.QueuedWatchDropped, report.NeverStartedCanceled, report.NotStartedSkipped, report.PostingClaimsDropped)
	fmt.Fprintf(w, "PR docs written: %d\n", report.PRDocsWritten)
	for _, warning := range report.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
	fmt.Fprintf(w, "verify: loaded %d PR docs in %s; scanned %d attempt files (%d events, %d skipped) in %s\n",
		verify.LoadFiles, verify.LoadDuration, verify.ScanFiles, verify.ScanEvents, verify.ScanSkipped, verify.ScanDuration)
	for _, check := range verify.Checks {
		status := "ok"
		if !check.OK {
			status = "MISMATCH"
		}
		fmt.Fprintf(w, "%s: %s (loaded %d, source %d)\n", check.Name, status, check.Loaded, check.Source)
	}
}

func formatStateImportCounts(counts map[string]int, keys []string) string {
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return strings.Join(parts, " ")
}

func formatStateImportMap(counts map[string]int) string {
	if len(counts) == 0 {
		return "(none)"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return strings.Join(parts, " ")
}
