package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

func TestManifestBuilderSealAndTransitionInvariants(t *testing.T) {
	mb := NewManifestBuilder("groups")
	if err := mb.SetSensitivePaths([]string{"secrets/custom.txt"}); err != nil {
		t.Fatalf("SetSensitivePaths: %v", err)
	}

	if err := mb.RegisterSelected("a/b.go", ""); err != nil {
		t.Fatalf("RegisterSelected a/b.go: %v", err)
	}
	// Duplicate exact path is idempotent.
	if err := mb.RegisterSelected("a/b.go", ""); err != nil {
		t.Fatalf("duplicate RegisterSelected: %v", err)
	}
	// Distinct git paths must not collide under lossless keys (Finding #3).
	if err := mb.RegisterSelected("a\\b.go", ""); err != nil {
		t.Fatalf("RegisterSelected a\\b.go: %v", err)
	}
	if err := mb.RegisterSelected("tool.go ", ""); err != nil {
		t.Fatalf("RegisterSelected trailing-space path: %v", err)
	}
	if err := mb.RegisterSelected("c.go", ""); err != nil {
		t.Fatalf("RegisterSelected c.go: %v", err)
	}
	// Sensitive paths are rejected from selected denominator.
	if err := mb.RegisterSelected(".env", ""); !errors.Is(err, errManifestSensitivePath) {
		t.Fatalf("expected sensitive path error for .env, got %v", err)
	}
	if err := mb.RegisterSelected("secrets/custom.txt", ""); !errors.Is(err, errManifestSensitivePath) {
		t.Fatalf("expected sensitive path error for custom secret, got %v", err)
	}
	// Case-variant of sensitive path must also be rejected (open recheck b2c066b9d5b8).
	if err := mb.RegisterSelected("SECRETS/CUSTOM.TXT", ""); !errors.Is(err, errManifestSensitivePath) {
		t.Fatalf("expected case-insensitive sensitive path error for SECRETS/CUSTOM.TXT, got %v", err)
	}
	// SetSensitivePaths purges already-registered matching paths including case variants (Finding #11).
	if err := mb.RegisterSelected("LATE-SECRET.TXT", ""); err != nil {
		t.Fatalf("RegisterSelected LATE-SECRET.TXT: %v", err)
	}
	if err := mb.RegisterExcluded("Late-Secret-Ex.txt", "size limit"); err != nil {
		t.Fatalf("RegisterExcluded Late-Secret-Ex.txt: %v", err)
	}
	if err := mb.SetSensitivePaths([]string{"late-secret.txt", "late-secret-ex.txt"}); err != nil {
		t.Fatalf("SetSensitivePaths purge: %v", err)
	}
	if mb.HasSelected("LATE-SECRET.TXT") {
		t.Fatal("SetSensitivePaths did not purge already-registered case-variant selected file")
	}
	// Sensitive exclusions are silently omitted.
	if err := mb.RegisterExcluded(".env.local", "sensitive path"); err != nil {
		t.Fatalf("RegisterExcluded sensitive: %v", err)
	}
	if err := mb.RegisterExcluded("go.sum", "lockfile"); err != nil {
		t.Fatalf("RegisterExcluded lockfile: %v", err)
	}

	if err := mb.SealSelected(); err != nil {
		t.Fatalf("SealSelected: %v", err)
	}
	if !mb.Sealed() {
		t.Fatal("expected Sealed() == true")
	}
	// Denominator and sensitive paths cannot mutate after seal (Finding #11).
	if err := mb.SetSensitivePaths([]string{"c.go"}); !errors.Is(err, errManifestSealed) {
		t.Fatalf("expected errManifestSealed for SetSensitivePaths after seal, got %v", err)
	}
	if err := mb.RegisterSelected("late.go", ""); !errors.Is(err, errManifestSealed) {
		t.Fatalf("expected errManifestSealed after SealSelected, got %v", err)
	}
	if err := mb.RegisterExcluded("late.sum", "lockfile"); !errors.Is(err, errManifestSealed) {
		t.Fatalf("expected errManifestSealed for exclusion after SealSelected, got %v", err)
	}

	if err := mb.MarkCompleted("a/b.go"); err != nil {
		t.Fatalf("MarkCompleted: %v", err)
	}
	if err := mb.MarkCompleted("a\\b.go"); err != nil {
		t.Fatalf("MarkCompleted backslash path: %v", err)
	}
	if err := mb.MarkCompleted("tool.go "); err != nil {
		t.Fatalf("MarkCompleted trailing-space path: %v", err)
	}
	// Idempotent repeat.
	if err := mb.MarkCompleted("a/b.go"); err != nil {
		t.Fatalf("idempotent MarkCompleted: %v", err)
	}
	// Conflicting transition rejected.
	if err := mb.MarkFailed("a/b.go", store.FailureTimeout, "late timeout"); err == nil {
		t.Fatal("expected error transitioning completed file to failed")
	}
	// Skipped requires non-empty reason.
	if err := mb.MarkSkipped("c.go", "   "); err == nil {
		t.Fatal("expected error for skipped file with empty reason")
	}
	if err := mb.MarkSkipped("c.go", "group limit"); err != nil {
		t.Fatalf("MarkSkipped: %v", err)
	}
	// Unknown file rejected.
	if err := mb.MarkCompleted("unknown.go"); err == nil {
		t.Fatal("expected error marking unknown file")
	}

	m, err := mb.Finalize(250 * time.Millisecond)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if !mb.Frozen() {
		t.Fatal("expected Frozen() == true")
	}
	// Finding #2: skipped file in Selected yields partial and appears in UnreviewedFiles.
	if m.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want %q", m.Status, store.CoveragePartial)
	}
	if len(m.Coverage.Selected) != 4 || len(m.Coverage.Completed) != 3 || len(m.Coverage.Skipped) != 1 || len(m.Coverage.Failed) != 0 {
		t.Fatalf("unexpected coverage counts: %+v", m.Coverage)
	}
	if sum := m.Summary(); !slices.Equal(sum.UnreviewedFiles, []string{"c.go"}) {
		t.Fatalf("Summary.UnreviewedFiles = %v, want [c.go]", sum.UnreviewedFiles)
	}
	if len(m.Coverage.Excluded) != 1 || m.Coverage.Excluded[0].Path != "go.sum" {
		t.Fatalf("expected only non-sensitive lockfile in excluded, got %+v", m.Coverage.Excluded)
	}
	// Post-finalize mutations fail.
	if err := mb.MarkCompleted("c.go"); !errors.Is(err, errManifestFrozen) {
		t.Fatalf("expected errManifestFrozen after Finalize, got %v", err)
	}
	// Finalize is idempotent and returns independent clones.
	m.Coverage.Selected[0].Path = "mutated.go"
	m2, err := mb.Finalize(time.Second)
	if err != nil {
		t.Fatalf("second Finalize: %v", err)
	}
	if m2.Coverage.Selected[0].Path == "mutated.go" || m2.ElapsedMS != 250 {
		t.Fatalf("second Finalize did not return immutable clone: %+v", m2)
	}
}

func TestManifestPendingFailureCauseVsRunFailure(t *testing.T) {
	t.Run("pending failure cause with partial completion yields partial", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("a.go", "")
		_ = mb.RegisterSelected("b.go", "")
		_ = mb.SealSelected()
		_ = mb.MarkCompleted("a.go")
		if err := mb.SetPendingFailureCause(store.FailureBudget, "token budget exhausted"); err != nil {
			t.Fatalf("SetPendingFailureCause: %v", err)
		}
		// Different class rejected; same class idempotent.
		if err := mb.SetPendingFailureCause(store.FailureBudget, "ignored"); err != nil {
			t.Fatalf("idempotent SetPendingFailureCause: %v", err)
		}
		if err := mb.SetPendingFailureCause(store.FailureTimeout, "other"); err == nil {
			t.Fatal("expected error changing pending failure cause class")
		}

		m, err := mb.Finalize(time.Second)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want %q", m.Status, store.CoveragePartial)
		}
		if m.RunFailure != nil {
			t.Fatalf("expected nil RunFailure for controlled truncation, got %+v", m.RunFailure)
		}
		if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Path != "b.go" || m.Coverage.Failed[0].Classification != store.FailureBudget {
			t.Fatalf("unexpected failed items: %+v", m.Coverage.Failed)
		}
	})

	t.Run("pending failure cause with zero completions yields failed", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("a.go", "")
		_ = mb.RegisterSelected("b.go", "")
		_ = mb.SealSelected()
		_ = mb.SetPendingFailureCause(store.FailureTimeout, "active budget expired")

		m, err := mb.Finalize(time.Second)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoverageFailed {
			t.Fatalf("status = %q, want %q", m.Status, store.CoverageFailed)
		}
		if m.RunFailure != nil {
			t.Fatalf("expected nil RunFailure, got %+v", m.RunFailure)
		}
		if len(m.Coverage.Failed) != 2 {
			t.Fatalf("expected 2 failed files, got %+v", m.Coverage.Failed)
		}
	})

	t.Run("run failure forces failed while preserving completed files", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("a.go", "")
		_ = mb.RegisterSelected("b.go", "")
		_ = mb.SealSelected()
		_ = mb.MarkCompleted("a.go")
		_ = mb.SetPendingFailureCause(store.FailureBudget, "budget")
		if err := mb.SetRunFailure(store.FailureCancelled, "context canceled"); err != nil {
			t.Fatalf("SetRunFailure: %v", err)
		}

		m, err := mb.Finalize(time.Second)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoverageFailed {
			t.Fatalf("status = %q, want %q", m.Status, store.CoverageFailed)
		}
		if m.RunFailure == nil || m.RunFailure.Classification != store.FailureCancelled {
			t.Fatalf("unexpected run_failure: %+v", m.RunFailure)
		}
		if len(m.Coverage.Completed) != 1 || m.Coverage.Completed[0].Path != "a.go" {
			t.Fatalf("completed file should be preserved: %+v", m.Coverage.Completed)
		}
		if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Classification != store.FailureCancelled {
			t.Fatalf("run_failure should take sweep precedence over pending failure cause: %+v", m.Coverage.Failed)
		}
	})

	t.Run("zero selected files yields skipped", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.SealSelected()
		m, err := mb.Finalize(time.Millisecond)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoverageSkipped {
			t.Fatalf("status = %q, want %q", m.Status, store.CoverageSkipped)
		}
	})
}

func TestManifestReasonSanitizesControlCharsBeforeRedaction(t *testing.T) {
	mb := NewManifestBuilder("groups")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.SealSelected()
	raw := "auth failed: Bearer AAA\x00BBB\x1b[31m password=supersecret\nnext"
	if err := mb.MarkFailed("a.go", store.FailureProvider, raw); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	m, err := mb.Finalize(time.Millisecond)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	reason := m.Coverage.Failed[0].Reason
	if strings.Contains(reason, "AAABBB") || strings.Contains(reason, "BBB") || strings.Contains(reason, "supersecret") {
		t.Fatalf("secret leaked in manifest reason: %q", reason)
	}
	if strings.ContainsAny(reason, "\x00\x1b\n") {
		t.Fatalf("control chars remained in manifest reason: %q", reason)
	}
}

func TestUnfinishedGroupWithFindingIsNeverMarkedCompleted(t *testing.T) {
	mb := NewManifestBuilder("groups")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.RegisterSelected("b.go", "")
	_ = mb.SealSelected()

	// CRITICAL regression test for OCR's agent.go:815-828 bug:
	// Group 2 emitted >=1 candidate finding before failing/timing out.
	// Its files MUST stay failed and NEVER be marked completed.
	outcomes := []reviewerOutcome{
		{
			agentName: "reviewer-g1",
			group:     1,
			files:     []string{"a.go"},
		},
		{
			agentName: "reviewer-g2",
			group:     2,
			files:     []string{"b.go"},
			candidates: []finding.Candidate{{
				Kind:      finding.KindBug,
				Severity:  finding.SeverityError,
				Path:      "b.go",
				StartLine: 1,
				EndLine:   1,
				Title:     "partial finding before timeout",
				Scenario:  "group timed out before finishing rest of b.go",
			}},
			err: &reviewTimeoutError{timeout: 30 * time.Second},
		},
	}

	applyGroupOutcomes(mb, nil, outcomes, false, 0)
	m, err := mb.Finalize(time.Second)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if m.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want %q", m.Status, store.CoveragePartial)
	}
	if len(m.Coverage.Completed) != 1 || m.Coverage.Completed[0].Path != "a.go" {
		t.Fatalf("completed = %+v, want only a.go", m.Coverage.Completed)
	}
	if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Path != "b.go" || m.Coverage.Failed[0].Classification != store.FailureTimeout {
		t.Fatalf("failed = %+v, want b.go with timeout classification", m.Coverage.Failed)
	}
	sum := m.Summary()
	if !slices.Equal(sum.UnreviewedFiles, []string{"b.go"}) {
		t.Fatalf("unreviewed_files = %v, want [b.go]", sum.UnreviewedFiles)
	}
}

func TestRunGroupsCoverageCompletePartialSkippedAndCancelled(t *testing.T) {
	t.Run("all complete writes manifest.json", func(t *testing.T) {
		artifacts, err := NewArtifacts()
		if err != nil {
			t.Fatal(err)
		}
		defer artifacts.Close()
		streamer := &routeErrStreamer{handler: func(llm.Request) ([]llm.Event, error) {
			return terminalEvents("submit_findings", `{"findings":[]}`), nil
		}}
		result, err := Run(context.Background(), Options{
			Input:     timeoutTestInput(t),
			Client:    streamer,
			Model:     "fake",
			Plan:      "groups",
			Artifacts: artifacts,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil || result.Manifest == nil {
			t.Fatalf("expected non-nil Coverage and Manifest")
		}
		if result.Coverage.Status != store.CoverageComplete {
			t.Fatalf("status = %q, want complete", result.Coverage.Status)
		}
		if result.Coverage.SelectedFiles != 2 || result.Coverage.CompletedFiles != 2 || result.Coverage.FailedFiles != 0 {
			t.Fatalf("unexpected counts: %+v", result.Coverage)
		}
		if len(result.Coverage.UnreviewedFiles) != 0 {
			t.Fatalf("unexpected unreviewed files: %v", result.Coverage.UnreviewedFiles)
		}
		raw, err := os.ReadFile(filepath.Join(result.LogDir, "manifest.json"))
		if err != nil {
			t.Fatalf("expected manifest.json: %v", err)
		}
		var persisted CoverageManifest
		if err := json.Unmarshal(raw, &persisted); err != nil {
			t.Fatalf("unmarshal manifest.json: %v", err)
		}
		if persisted.SchemaVersion != ManifestSchemaVersion || persisted.Status != store.CoverageComplete {
			t.Fatalf("persisted manifest = %+v", persisted)
		}
	})

	t.Run("single group timeout yields partial with unreviewed files", func(t *testing.T) {
		artifacts, err := NewArtifacts()
		if err != nil {
			t.Fatal(err)
		}
		defer artifacts.Close()
		result, err := Run(context.Background(), Options{
			Input:     timeoutTestInput(t),
			Client:    &selectiveBlockStreamer{},
			Model:     "fake",
			Plan:      "groups",
			Timeout:   300 * time.Millisecond,
			Artifacts: artifacts,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil {
			t.Fatal("expected non-nil Coverage")
		}
		if result.Coverage.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want partial", result.Coverage.Status)
		}
		if result.Coverage.SelectedFiles != 2 || result.Coverage.CompletedFiles != 1 || result.Coverage.FailedFiles != 1 {
			t.Fatalf("unexpected counts: %+v", result.Coverage)
		}
		if !slices.Equal(result.Coverage.UnreviewedFiles, []string{"z/z.go"}) {
			t.Fatalf("unreviewed_files = %v, want [z/z.go]", result.Coverage.UnreviewedFiles)
		}
		if len(result.Coverage.Failures) != 1 || result.Coverage.Failures[0].Classification != store.FailureTimeout {
			t.Fatalf("failures = %+v, want timeout", result.Coverage.Failures)
		}
		if result.Coverage.RunFailure != nil {
			t.Fatalf("controlled timeout truncation must not set run_failure: %+v", result.Coverage.RunFailure)
		}
	})

	t.Run("max groups marks dropped group files as skipped and partial", func(t *testing.T) {
		dir := t.TempDir()
		makeLarge := func(p string) *diff.File {
			f := &diff.File{Path: p, Status: diff.StatusModified, Added: 2500}
			h := &diff.Hunk{HeadStart: 1, HeadCount: 2500}
			for i := 1; i <= 2500; i++ {
				h.Lines = append(h.Lines, diff.Line{Kind: diff.LineAdded, Text: "line of large test content for group cap", HeadLine: i})
			}
			f.Hunks = []*diff.Hunk{h}
			return f
		}
		largeInput := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			Base:    "base",
			Diff:    &diff.Set{Files: []*diff.File{makeLarge("a/a.go"), makeLarge("z/z.go")}},
		}
		streamer := &routeErrStreamer{handler: func(llm.Request) ([]llm.Event, error) {
			return terminalEvents("submit_findings", `{"findings":[]}`), nil
		}}
		result, err := Run(context.Background(), Options{
			Input:     largeInput,
			Client:    streamer,
			Model:     "fake",
			Plan:      "groups",
			MaxGroups: 1,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil {
			t.Fatal("expected non-nil Coverage")
		}
		if result.Coverage.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want partial", result.Coverage.Status)
		}
		if result.Coverage.SelectedFiles != 2 || result.Coverage.CompletedFiles != 1 || result.Coverage.SkippedFiles != 1 || result.Coverage.FailedFiles != 0 {
			t.Fatalf("unexpected counts: %+v", result.Coverage)
		}
		if len(result.Coverage.UnreviewedFiles) != 1 {
			t.Fatalf("expected 1 unreviewed skipped file, got %v", result.Coverage.UnreviewedFiles)
		}
	})

	t.Run("parent cancel records RunFailure cancelled and status failed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		result, err := Run(ctx, Options{
			Input:   timeoutTestInput(t),
			Client:  &blockAllStreamer{},
			Model:   "fake",
			Plan:    "groups",
			Timeout: time.Minute,
		})
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if result.Coverage == nil {
			t.Fatal("expected non-nil Coverage on cancellation")
		}
		if result.Coverage.Status != store.CoverageFailed {
			t.Fatalf("status = %q, want failed", result.Coverage.Status)
		}
		if result.Coverage.RunFailure == nil || result.Coverage.RunFailure.Classification != store.FailureCancelled {
			t.Fatalf("run_failure = %+v, want cancelled", result.Coverage.RunFailure)
		}
	})

	t.Run("zero reviewable files yields skipped without leaking sensitive path", func(t *testing.T) {
		dir := t.TempDir()
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			Base:    "base",
			Diff: &diff.Set{Files: []*diff.File{
				{Path: ".env", ExcludedReason: "sensitive path"},
				{Path: "go.sum", Lockfile: true, ExcludedReason: "lockfile"},
			}},
		}
		result, err := Run(context.Background(), Options{
			Input:  input,
			Client: &blockAllStreamer{},
			Model:  "fake",
			Plan:   "groups",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil || result.Manifest == nil {
			t.Fatal("expected non-nil Coverage and Manifest")
		}
		if result.Coverage.Status != store.CoverageSkipped || result.Coverage.SelectedFiles != 0 {
			t.Fatalf("coverage = %+v, want skipped with 0 selected files", result.Coverage)
		}
		raw, _ := json.Marshal(result.Manifest)
		if strings.Contains(string(raw), ".env") {
			t.Fatalf("sensitive path leaked into manifest JSON: %s", raw)
		}
	})
}

func TestRunSurveyCoverageCompleteAndPartialDirections(t *testing.T) {
	t.Run("all directions complete yields complete", func(t *testing.T) {
		streamer := &checkpointTestStreamer{failD2Turn2: false, protocol: llm.ProtocolAnthropic}
		result, err := Run(context.Background(), Options{
			Input:  surveyTestInput(t),
			Client: streamer,
			Model:  "fake",
			Plan:   "survey",
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil {
			t.Fatal("expected non-nil Coverage")
		}
		if result.Coverage.Status != store.CoverageComplete {
			t.Fatalf("status = %q, want complete", result.Coverage.Status)
		}
		if result.Coverage.Mode != "survey" {
			t.Fatalf("mode = %q, want survey", result.Coverage.Mode)
		}
		if result.Coverage.SelectedFiles != 4 || result.Coverage.CompletedFiles != 4 || result.Coverage.FailedFiles != 0 {
			t.Fatalf("file counts = %+v", result.Coverage)
		}
		if result.Coverage.SelectedDirections != 2 || result.Coverage.CompletedDirections != 2 || result.Coverage.FailedDirections != 0 {
			t.Fatalf("direction counts = %+v", result.Coverage)
		}
		if len(result.Coverage.IncompleteDirections) != 0 || len(result.Coverage.UnreviewedFiles) != 0 {
			t.Fatalf("unexpected incomplete coverage: %+v", result.Coverage)
		}
	})

	t.Run("partial incomplete directions yields partial without claiming files completed", func(t *testing.T) {
		result, err := Run(context.Background(), Options{
			Input:   surveyTestInput(t),
			Client:  &blockDirectionStreamer{},
			Model:   "fake",
			Plan:    "survey",
			Timeout: 300 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if result.Coverage == nil {
			t.Fatal("expected non-nil Coverage")
		}
		if result.Coverage.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want partial", result.Coverage.Status)
		}
		if result.Coverage.SelectedFiles != 4 || result.Coverage.CompletedFiles != 0 || result.Coverage.FailedFiles != 4 {
			t.Fatalf("survey partial must keep file denominator without marking files completed: %+v", result.Coverage)
		}
		if result.Coverage.SelectedDirections != 2 || result.Coverage.CompletedDirections != 1 || result.Coverage.FailedDirections != 1 {
			t.Fatalf("direction counts = %+v", result.Coverage)
		}
		if len(result.Coverage.IncompleteDirections) != 1 || !strings.HasPrefix(result.Coverage.IncompleteDirections[0], "2. ") {
			t.Fatalf("incomplete_directions = %v", result.Coverage.IncompleteDirections)
		}
		if result.Coverage.RunFailure != nil {
			t.Fatalf("controlled timeout truncation must not set run_failure: %+v", result.Coverage.RunFailure)
		}
	})
}

func TestRunCheckpointResumeMarksReusedFilesAndDirections(t *testing.T) {
	t.Run("groups mode resume marks reused group files", func(t *testing.T) {
		cpStore := NewCheckpointStore(t.TempDir())
		input := timeoutTestInput(t)

		var mu sync.Mutex
		failGroup2 := true
		streamer := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			taskText := ""
			if len(req.Messages) > 0 && len(req.Messages[0].Parts) > 0 {
				taskText = req.Messages[0].Parts[len(req.Messages[0].Parts)-1].Text
			}
			mu.Lock()
			shouldFail := failGroup2 && strings.Contains(taskText, "review group 2 of ")
			mu.Unlock()
			if shouldFail {
				return nil, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
			}
			return terminalEvents("submit_findings", `{"findings":[]}`), nil
		}}

		res1, err := Run(context.Background(), Options{
			Input:           input,
			Client:          streamer,
			Model:           "m1",
			EndpointModel:   "p1/m1",
			Plan:            "groups",
			Checkpoints:     cpStore,
			RetryIncomplete: true,
		})
		if err == nil {
			t.Fatal("expected run 1 to return retryable incomplete error")
		}
		if res1.Coverage == nil || res1.Coverage.Status != store.CoveragePartial {
			t.Fatalf("run 1 coverage = %+v, want partial", res1.Coverage)
		}
		if res1.Coverage.CompletedFiles != 1 || res1.Coverage.FailedFiles != 1 || !slices.Equal(res1.Coverage.UnreviewedFiles, []string{"z/z.go"}) {
			t.Fatalf("run 1 counts = %+v", res1.Coverage)
		}

		mu.Lock()
		failGroup2 = false
		mu.Unlock()

		res2, err := Run(context.Background(), Options{
			Input:           input,
			Client:          streamer,
			Model:           "m1",
			EndpointModel:   "p1/m1",
			Plan:            "groups",
			Checkpoints:     cpStore,
			RetryIncomplete: true,
		})
		if err != nil {
			t.Fatalf("run 2 failed: %v", err)
		}
		if res2.Coverage == nil || res2.Coverage.Status != store.CoverageComplete {
			t.Fatalf("run 2 coverage = %+v, want complete", res2.Coverage)
		}
		if res2.Coverage.SelectedFiles != 2 || res2.Coverage.ReusedFiles != 1 || res2.Coverage.CompletedFiles != 1 || res2.Coverage.FailedFiles != 0 {
			t.Fatalf("run 2 counts = %+v, want selected=2 reused=1 completed=1 failed=0", res2.Coverage)
		}
		if len(res2.Manifest.Coverage.Reused) != 1 || res2.Manifest.Coverage.Reused[0].Path != "a/a.go" {
			t.Fatalf("run 2 reused files = %+v, want [a/a.go]", res2.Manifest.Coverage.Reused)
		}
	})

	t.Run("survey mode resume marks reused directions", func(t *testing.T) {
		cpStore := NewCheckpointStore(t.TempDir())
		input := surveyTestInput(t)

		s1 := &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}
		res1, err := Run(context.Background(), Options{
			Input:           input,
			Client:          s1,
			Model:           "claude-sonnet-4-5",
			EndpointModel:   "anthropic/claude-sonnet-4-5",
			Plan:            "survey",
			Checkpoints:     cpStore,
			RetryIncomplete: true,
		})
		if err == nil {
			t.Fatal("expected run 1 partial error")
		}
		if res1.Coverage == nil || res1.Coverage.Status != store.CoveragePartial {
			t.Fatalf("run 1 coverage = %+v, want partial", res1.Coverage)
		}
		if res1.Coverage.CompletedDirections != 1 || res1.Coverage.FailedDirections != 1 {
			t.Fatalf("run 1 direction counts = %+v", res1.Coverage)
		}

		s2 := &checkpointTestStreamer{failD2Turn2: false, protocol: llm.ProtocolAnthropic}
		s2.d2Turns = 1
		res2, err := Run(context.Background(), Options{
			Input:           input,
			Client:          s2,
			Model:           "claude-sonnet-4-5",
			EndpointModel:   "anthropic/claude-sonnet-4-5",
			Plan:            "survey",
			Checkpoints:     cpStore,
			RetryIncomplete: true,
		})
		if err != nil {
			t.Fatalf("run 2 failed: %v", err)
		}
		if res2.Coverage == nil || res2.Coverage.Status != store.CoverageComplete {
			t.Fatalf("run 2 coverage = %+v, want complete", res2.Coverage)
		}
		if res2.Coverage.SelectedDirections != 2 || res2.Coverage.ReusedDirections != 1 || res2.Coverage.CompletedDirections != 1 || res2.Coverage.FailedDirections != 0 {
			t.Fatalf("run 2 direction counts = %+v, want selected=2 reused=1 completed=1 failed=0", res2.Coverage)
		}
		if res2.Coverage.SelectedFiles != 4 || res2.Coverage.CompletedFiles != 4 || res2.Coverage.FailedFiles != 0 {
			t.Fatalf("run 2 file counts = %+v", res2.Coverage)
		}
	})
}

func TestClassifyFailureTypedClasses(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want store.FailureClass
	}{
		{"review timeout", &reviewTimeoutError{timeout: time.Second}, store.FailureTimeout},
		{"deadline exceeded", context.DeadlineExceeded, store.FailureTimeout},
		{"stream idle", &llm.StreamIdleError{Idle: time.Second}, store.FailureTimeout},
		{"canceled", context.Canceled, store.FailureCancelled},
		{"missing api key", llm.ErrMissingAPIKey, store.FailureConfiguration},
		{"http 503", &llm.HTTPError{StatusCode: 503, Body: "down"}, store.FailureProvider},
		{"transport", &llm.TransportError{Err: errors.New("reset")}, store.FailureProvider},
		{"turn limit", errors.New("agent reached turn limit without a final reply"), store.FailureTurnLimit},
		{"token limit", errors.New("agent reached token limit without a final reply"), store.FailureBudget},
		{"invalid json", errors.New("reviewer group 1 submitted invalid findings JSON: bad"), store.FailureFormat},
		{"layerfs error", &layerfs.Error{Code: "Unavailable", Message: "daemon down"}, store.FailureInternal},
		{"wrapped layerfs error", fmt.Errorf("read head: %w", &layerfs.Error{Code: "Unavailable", Message: "daemon down"}), store.FailureInternal},
		{"unknown", errors.New("something unexpected"), store.FailureUnknown},
	}
	for _, tc := range cases {
		if got := classifyFailure(tc.err); got != tc.want {
			t.Errorf("%s: classifyFailure(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestApplyGroupOutcomesWithDroppedGroups(t *testing.T) {
	mb := NewManifestBuilder("groups")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.RegisterSelected("b.go", "")
	_ = mb.SealSelected()

	dropped := []plan.Group{{
		Index: 2,
		Items: []plan.Item{{File: &diff.File{Path: "b.go"}}},
	}}
	applyGroupOutcomes(mb, dropped, []reviewerOutcome{{group: 1, files: []string{"a.go"}}}, false, 0)
	m, err := mb.Finalize(time.Millisecond)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if m.Status != store.CoveragePartial || len(m.Coverage.Skipped) != 1 || m.Coverage.Skipped[0].Path != "b.go" {
		t.Fatalf("manifest = %+v", m)
	}
	sum := m.Summary()
	if !slices.Equal(sum.UnreviewedFiles, []string{"b.go"}) || sum.SkipReasons["b.go"] != string(diff.ExclusionGroupLimit) {
		t.Fatalf("summary = %+v, want unreviewed_files=[b.go] with skip_reasons[b.go]=group limit", sum)
	}
}

func TestSplitMultiHunkFileAggregatesAcrossGroupsAndDrops(t *testing.T) {
	t.Run("earlier succeeded group and later failed group marks file failed", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("big.go", "")
		_ = mb.RegisterSelected("ok.go", "")
		_ = mb.SealSelected()

		outcomes := []reviewerOutcome{
			{group: 1, files: []string{"big.go", "ok.go"}, reused: true},
			{group: 2, files: []string{"big.go"}, err: &reviewTimeoutError{timeout: 10 * time.Second}},
		}
		applyGroupOutcomes(mb, nil, outcomes, false, 0)
		m, err := mb.Finalize(time.Second)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want partial", m.Status)
		}
		if len(m.Coverage.Reused) != 1 || m.Coverage.Reused[0].Path != "ok.go" {
			t.Fatalf("reused = %+v, want only ok.go", m.Coverage.Reused)
		}
		if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Path != "big.go" || m.Coverage.Failed[0].Classification != store.FailureTimeout {
			t.Fatalf("failed = %+v, want big.go(timeout)", m.Coverage.Failed)
		}
	})

	t.Run("earlier succeeded group and dropped group marks file skipped not completed", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("big.go", "")
		_ = mb.RegisterSelected("ok.go", "")
		_ = mb.SealSelected()

		dropped := []plan.Group{{Index: 2, Items: []plan.Item{{File: &diff.File{Path: "big.go"}}}}}
		outcomes := []reviewerOutcome{{group: 1, files: []string{"big.go", "ok.go"}}}
		applyGroupOutcomes(mb, dropped, outcomes, false, 0)
		m, err := mb.Finalize(time.Second)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoveragePartial {
			t.Fatalf("status = %q, want partial", m.Status)
		}
		if len(m.Coverage.Completed) != 1 || m.Coverage.Completed[0].Path != "ok.go" {
			t.Fatalf("completed = %+v, want only ok.go", m.Coverage.Completed)
		}
		if len(m.Coverage.Skipped) != 1 || m.Coverage.Skipped[0].Path != "big.go" {
			t.Fatalf("skipped = %+v, want big.go", m.Coverage.Skipped)
		}
		if sum := m.Summary(); !slices.Equal(sum.UnreviewedFiles, []string{"big.go"}) {
			t.Fatalf("unreviewed_files = %v, want [big.go]", sum.UnreviewedFiles)
		}
	})

	t.Run("all selected files skipped yields failed not skipped", func(t *testing.T) {
		mb := NewManifestBuilder("groups")
		_ = mb.RegisterSelected("a.go", "")
		_ = mb.SealSelected()
		_ = mb.MarkSkipped("a.go", "group limit")
		m, err := mb.Finalize(time.Millisecond)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if m.Status != store.CoverageFailed {
			t.Fatalf("status = %q, want failed when all selected files were skipped", m.Status)
		}
	})
}

func TestSurveyBudgetTimeoutTakesPrecedenceOverEarlierDirectionFailure(t *testing.T) {
	mb := NewManifestBuilder("survey")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.RegisterSelected("b.go", "")
	_ = mb.SealSelected()
	_ = mb.RegisterDirection("d:1", "1. flow")
	_ = mb.RegisterDirection("d:2", "2. errors")
	_ = mb.RegisterDirection("d:3", "3. concurrency")
	_ = mb.SealDirections()

	outcomes := []reviewerOutcome{
		{group: 1, direction: "1. flow", err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
		{group: 2, direction: "2. errors"},
		{group: 3, direction: "3. concurrency", err: &reviewTimeoutError{timeout: 5 * time.Second}},
	}
	applyDirectionOutcomes(mb, outcomes, true, 5*time.Second)
	m, err := mb.Finalize(5 * time.Second)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if m.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want partial", m.Status)
	}
	for _, f := range m.Coverage.Failed {
		if f.Classification != store.FailureTimeout {
			t.Fatalf("budget-swept file %s got %q, want timeout", f.Path, f.Classification)
		}
	}
	if len(m.Coverage.FailedDirections) != 2 || m.Coverage.FailedDirections[0].Classification != store.FailureProvider || m.Coverage.FailedDirections[1].Classification != store.FailureTimeout {
		t.Fatalf("failed directions = %+v, want [provider, timeout]", m.Coverage.FailedDirections)
	}
}

func TestIncrementalAnchorExclusionDoesNotOverlapCompletedFile(t *testing.T) {
	dir := t.TempDir()
	reviewed := &diff.File{Path: "a.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}
	input := &source.ReviewInput{
		Mode:    source.ModeWorktree,
		RepoDir: dir,
		MainDir: dir,
		Base:    "base",
		Diff:    &diff.Set{Files: []*diff.File{reviewed}},
		Anchor: &diff.Set{Files: []*diff.File{
			{Path: "a.go", ExcludedReason: diff.ExclusionSizeLimit},
			{Path: "go.sum", Lockfile: true, ExcludedReason: "lockfile"},
		}},
	}
	streamer := &routeErrStreamer{handler: func(llm.Request) ([]llm.Event, error) {
		return terminalEvents("submit_findings", `{"findings":[]}`), nil
	}}
	res, err := Run(context.Background(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Coverage == nil || res.Coverage.Status != store.CoverageComplete || res.Coverage.CompletedFiles != 1 {
		t.Fatalf("coverage = %+v", res.Coverage)
	}
	if len(res.Excluded) != 1 || res.Excluded[0].Path != "go.sum" {
		t.Fatalf("result.Excluded = %+v, want only [go.sum] (no overlap with completed a.go)", res.Excluded)
	}
	if len(res.Manifest.Coverage.Excluded) != 1 || res.Manifest.Coverage.Excluded[0].Path != "go.sum" {
		t.Fatalf("manifest excluded = %+v, want only [go.sum]", res.Manifest.Coverage.Excluded)
	}
}

func TestRecheckOnlyBudgetTimeoutMarksCoverageFailedNotSkipped(t *testing.T) {
	result, err := Run(context.Background(), Options{
		Input:   recheckOnlyInput(t),
		Client:  &blockRecheckStreamer{},
		Model:   "fake",
		Plan:    "groups",
		Timeout: 200 * time.Millisecond,
	})
	if err == nil || !errors.Is(err, ErrReviewTimeout) {
		t.Fatalf("expected ErrReviewTimeout, got %v", err)
	}
	if result.Coverage == nil || result.Coverage.Status != store.CoverageFailed {
		t.Fatalf("coverage = %+v, want failed", result.Coverage)
	}
	if result.Coverage.RunFailure == nil || result.Coverage.RunFailure.Classification != store.FailureTimeout {
		t.Fatalf("run_failure = %+v, want timeout", result.Coverage.RunFailure)
	}
}

func TestAllReviewersFailPreservesPerOutcomeFailureClassesWithoutRunFailure(t *testing.T) {
	streamer := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		taskText := ""
		if len(req.Messages) > 0 && len(req.Messages[0].Parts) > 0 {
			taskText = req.Messages[0].Parts[len(req.Messages[0].Parts)-1].Text
		}
		if strings.Contains(taskText, "review group 2 of ") {
			return terminalEvents("submit_findings", "not valid json"), nil
		}
		return nil, &llm.HTTPError{StatusCode: 503, Body: "overloaded"}
	}}
	res, err := Run(context.Background(), Options{
		Input:  timeoutTestInput(t),
		Client: streamer,
		Model:  "fake",
		Plan:   "groups",
	})
	if err == nil || !errors.Is(err, errEveryReviewerFailed) {
		t.Fatalf("expected errEveryReviewerFailed, got %v", err)
	}
	if res.Coverage == nil || res.Coverage.Status != store.CoverageFailed {
		t.Fatalf("coverage = %+v, want failed", res.Coverage)
	}
	if res.Coverage.RunFailure != nil {
		t.Fatalf("expected nil RunFailure so per-group typed failures are not clobbered, got %+v", res.Coverage.RunFailure)
	}
	classes := map[string]store.FailureClass{}
	for _, f := range res.Coverage.Failures {
		classes[f.Path] = f.Classification
	}
	if classes["a/a.go"] != store.FailureProvider || classes["z/z.go"] != store.FailureFormat {
		t.Fatalf("per-file failure classes = %+v, want a/a.go=provider, z/z.go=format", classes)
	}
}

func TestCheckpointFingerprintDistinguishesSplitGroupHunks(t *testing.T) {
	file := &diff.File{
		Path: "big.go",
		Hunks: []*diff.Hunk{
			{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "a", HeadLine: 1}}},
			{HeadStart: 10, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "b", HeadLine: 10}}},
			{HeadStart: 20, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "c", HeadLine: 20}}},
		},
	}
	in := &source.ReviewInput{Mode: source.ModeWorktree, MainDir: t.TempDir(), Diff: &diff.Set{Files: []*diff.File{file}}}
	opts := Options{Input: in, Language: "en", Plan: "groups"}
	common := BuildCommon(in, "en")

	g1 := []plan.Group{
		{Index: 1, Items: []plan.Item{{File: file, Hunks: []int{0}}}},
		{Index: 2, Items: []plan.Item{{File: file, Hunks: []int{1, 2}}}},
	}
	g2 := []plan.Group{
		{Index: 1, Items: []plan.Item{{File: file, Hunks: []int{0, 1}}}},
		{Index: 2, Items: []plan.Item{{File: file, Hunks: []int{2}}}},
	}
	if ComputeInputFingerprint(common, opts, g1, false) == ComputeInputFingerprint(common, opts, g2, false) {
		t.Fatal("different split group hunk subsets produced identical checkpoint fingerprint")
	}
}

func TestEarlyValidationClearsStaleManifestAndKeepsLogDir(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	stalePath := filepath.Join(artifacts.Dir, "manifest.json")
	if err := os.WriteFile(stalePath, []byte(`{"status":"complete"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), Options{Plan: "bogus", Artifacts: artifacts})
	if err == nil {
		t.Fatal("expected unknown plan error")
	}
	if res.LogDir != artifacts.Dir || res.Coverage == nil || res.Coverage.Status != store.CoverageFailed {
		t.Fatalf("unexpected early fail result: %+v", res)
	}
	raw, err := os.ReadFile(stalePath)
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	if strings.Contains(string(raw), `"complete"`) || !strings.Contains(string(raw), `"failed"`) {
		t.Fatalf("stale manifest.json was not overwritten: %s", raw)
	}
}

func TestSnapshotFailureRecordedConsistentlyInResultAndManifest(t *testing.T) {
	artifacts, err := NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer artifacts.Close()
	snap := &layerfs.Snapshot{Client: unavailableLayer{}, Backend: "layerfs-strict"}
	snap.Fail(&layerfs.Error{Code: "Unavailable"})
	input := &source.ReviewInput{
		Mode: source.ModeLayerFS,
		Diff: &diff.Set{Files: []*diff.File{{Path: "a.go", Status: diff.StatusModified, Added: 1, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "x", HeadLine: 1}}}}}}},
		FS:   tools.NewLayerFSBackend(snap, nil, "", nil),
	}
	res, err := Run(context.Background(), Options{
		Input:     input,
		Client:    &blockAllStreamer{},
		Model:     "fake",
		Plan:      "groups",
		Artifacts: artifacts,
	})
	if !layerfs.IsCode(err, "Unavailable") {
		t.Fatalf("expected Unavailable snapshot error, got %v", err)
	}
	if res.LogDir != artifacts.Dir || res.Coverage == nil || res.Coverage.Status != store.CoverageFailed {
		t.Fatalf("expected failed coverage and preserved LogDir, got %+v", res)
	}
	if res.Coverage.RunFailure == nil || res.Coverage.RunFailure.Classification != store.FailureInternal {
		t.Fatalf("run_failure = %+v, want internal", res.Coverage.RunFailure)
	}
	raw, rerr := os.ReadFile(filepath.Join(artifacts.Dir, "manifest.json"))
	if rerr != nil {
		t.Fatalf("read manifest.json: %v", rerr)
	}
	if !strings.Contains(string(raw), `"status": "failed"`) || !strings.Contains(string(raw), `"classification": "internal"`) {
		t.Fatalf("manifest.json inconsistent with snapshot failure: %s", raw)
	}
}

func TestWarmCanceledUnderBudgetMapsToTimeoutAndOverridePendingCause(t *testing.T) {
	// P1 open recheck (a): synthetic context.Canceled under concurrent budgetFired maps to FailureTimeout.
	mb := NewManifestBuilder("groups")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.RegisterSelected("b.go", "")
	_ = mb.SealSelected()

	outcomes := []reviewerOutcome{
		{group: 1, files: []string{"a.go"}, reused: true},
		{group: 2, files: []string{"b.go"}, err: context.Canceled},
	}
	applyGroupOutcomes(mb, nil, outcomes, true, 15*time.Second)
	m, err := mb.Finalize(15 * time.Second)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if m.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want partial", m.Status)
	}
	if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Classification != store.FailureTimeout {
		t.Fatalf("failed = %+v, want b.go(timeout)", m.Coverage.Failed)
	}

	// Open recheck bc5448b0c6d1: later active budget expiry overrides earlier non-timeout pendingFailure.
	mb2 := NewManifestBuilder("survey")
	_ = mb2.RegisterSelected("a.go", "")
	_ = mb2.SealSelected()
	_ = mb2.RegisterDirection("d:1", "1. flow")
	_ = mb2.RegisterDirection("d:2", "2. errors")
	_ = mb2.SealDirections()

	applyDirectionOutcomes(mb2, []reviewerOutcome{
		{group: 1, direction: "1. flow"},
		{group: 2, direction: "2. errors", err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}},
	}, false, 0)
	if err := mb2.OverridePendingFailureCause(store.FailureTimeout, "timed out after 20s of active review time"); err != nil {
		t.Fatalf("OverridePendingFailureCause: %v", err)
	}
	m2, err := mb2.Finalize(20 * time.Second)
	if err != nil {
		t.Fatalf("Finalize mb2: %v", err)
	}
	if m2.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want partial", m2.Status)
	}
	if len(m2.Coverage.Failed) != 1 || m2.Coverage.Failed[0].Classification != store.FailureTimeout || !strings.Contains(m2.Coverage.Failed[0].Reason, "timed out after 20s") {
		t.Fatalf("overridden swept file = %+v, want timeout with updated reason", m2.Coverage.Failed)
	}
}

func TestTruncatedGraceRoundReviewerIsNotMarkedComplete(t *testing.T) {
	// P1 open recheck (b) + New Finding #1: hitting LimitReminderFired/StopReasonContextWindow
	// with err == nil must NOT yield CoverageComplete.
	res, err := Run(context.Background(), Options{
		Input:         truncationTestInput(t),
		Client:        &contextLimitStreamer{},
		Model:         "fake",
		Plan:          "groups",
		Language:      "en",
		ContextWindow: 1000,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Coverage == nil {
		t.Fatal("expected non-nil Coverage")
	}
	if res.Coverage.Status != store.CoverageFailed {
		t.Fatalf("single truncated group status = %q, want failed (not complete)", res.Coverage.Status)
	}
	if res.Coverage.CompletedFiles != 0 || res.Coverage.FailedFiles != 1 {
		t.Fatalf("counts = %+v, want completed=0 failed=1", res.Coverage)
	}
	if len(res.Coverage.Failures) != 1 || res.Coverage.Failures[0].Classification != store.FailureBudget {
		t.Fatalf("failures = %+v, want budget classification", res.Coverage.Failures)
	}

	// Partial case: 1 clean group + 1 turn-limited grace-round group -> partial.
	mb := NewManifestBuilder("groups")
	_ = mb.RegisterSelected("a.go", "")
	_ = mb.RegisterSelected("b.go", "")
	_ = mb.SealSelected()
	applyGroupOutcomes(mb, nil, []reviewerOutcome{
		{group: 1, files: []string{"a.go"}},
		{group: 2, files: []string{"b.go"}, stats: agent.Stats{LimitReminderFired: true, StopReason: agent.StopReasonTurns}},
	}, false, 0)
	m, err := mb.Finalize(time.Second)
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if m.Status != store.CoveragePartial {
		t.Fatalf("status = %q, want partial", m.Status)
	}
	if len(m.Coverage.Failed) != 1 || m.Coverage.Failed[0].Path != "b.go" || m.Coverage.Failed[0].Classification != store.FailureTurnLimit {
		t.Fatalf("failed = %+v, want b.go(turn_limit)", m.Coverage.Failed)
	}
}

func TestEveryReviewerFailedErrorDoesNotPolluteEndpointFailures(t *testing.T) {
	overflowErr := &EndpointError{Endpoint: "overflow/m2", Err: &llm.HTTPError{StatusCode: 503, Body: "overloaded"}}
	wrapped := &everyReviewerFailedError{cause: errors.Join(overflowErr)}
	if !errors.Is(wrapped, errEveryReviewerFailed) {
		t.Fatal("expected errors.Is(wrapped, errEveryReviewerFailed) == true")
	}
	failures := EndpointFailures(wrapped, "primary/m1")
	if len(failures) != 1 || failures["overflow/m2"] == nil || failures["primary/m1"] != nil {
		t.Fatalf("EndpointFailures = %+v, want only overflow/m2 (primary/m1 must not be polluted)", failures)
	}
}
