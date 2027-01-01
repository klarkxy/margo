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
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/state/legacy"
	"github.com/klarkxy/margo/internal/store"
)

func runStateImport(args []string) int {
	return runStateImportIO(args, os.Stdout, os.Stderr)
}

func runStateImportIO(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("state-import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "", "legacy SQLite database to import (read-only)")
	outDir := fs.String("out", "", "destination state directory (must be empty or missing)")
	asJSON := fs.Bool("json", false, "write JSON")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo state-import --out DIR [--db PATH] [--json]")
		fs.PrintDefaults()
	}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, map[string]bool{"db": true, "out": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 || *outDir == "" {
		fs.Usage()
		return 2
	}
	stateDir, stateErr := store.StateDir()
	if stateErr != nil {
		fmt.Fprintln(stderr, stateErr)
		return 2
	}
	dbSpecified := false
	fs.Visit(func(f *flag.Flag) { dbSpecified = dbSpecified || f.Name == "db" })
	if !dbSpecified {
		*dbPath = filepath.Join(stateDir, "margo.db")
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

func checkStateImportOut(out, stateDir string) error {
	if rel, ok := pathx.RelWithin(stateDir, out); ok {
		if rel == "." {
			return fmt.Errorf("--out %s is the state directory", out)
		}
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
