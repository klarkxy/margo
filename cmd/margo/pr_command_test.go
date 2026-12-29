package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func runGitCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func TestRemoteEntriesAndMatchingRemote(t *testing.T) {
	dir := t.TempDir()
	runGitCommand(t, dir, "init")
	runGitCommand(t, dir, "remote", "add", "upstream", "https://github.com/other/project.git")
	runGitCommand(t, dir, "remote", "add", "origin", "git@github.com:Owner/Repo.git")
	entries, err := runner.GitRemoteEntries(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("remote entries: %#v", entries)
	}
	remote, err := runner.MatchingRemote(context.Background(), dir, "owner", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if remote != "origin" {
		t.Fatalf("matched remote %q", remote)
	}
	if _, err := runner.MatchingRemote(context.Background(), dir, "owner", "missing"); err == nil {
		t.Fatal("expected no matching remote")
	}
}

func TestInterspersedFlagArgs(t *testing.T) {
	got := interspersedFlagArgs([]string{"owner/repo#1", "--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m"}, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true})
	want := []string{"--model", "x", "-v", "--effort=high", "--plan", "survey", "--timeout", "30m", "owner/repo#1"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q want %q", got, want)
		}
	}
}

func TestPRDraftOnlyRequiresQueue(t *testing.T) {
	svc := newPRStubService(t)
	var code int
	_, stderr := captureOutput(t, func() { code = runPR([]string{"owner/repo#1", "--draft-only"}) })
	if code != 2 || !strings.Contains(stderr, "--draft-only requires --queue") || svc.reviewCalls.Load() != 0 {
		t.Fatalf("exit=%d stderr=%q reviews=%d", code, stderr, svc.reviewCalls.Load())
	}
}

func TestPRQueueWithoutService(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	defer cleanup()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	defer restoreConfig()
	if code := run([]string{"pr", "owner/repo#1", "--queue", "--model", "m"}); code != 1 {
		t.Fatalf("exit = %d", code)
	}
}

type fakePRDraftClient struct {
	draft   store.Draft
	preview string
}

func (f fakePRDraftClient) Draft(context.Context, string) (store.Draft, string, error) {
	return f.draft, f.preview, nil
}

func TestPrintPRResultOmitsInternalUnreviewedFilesFromPreview(t *testing.T) {
	d := store.Draft{
		ID:       "d1",
		Owner:    "o",
		Repo:     "r",
		Number:   7,
		HeadSHA:  "abcdef1234567",
		Model:    "gpt-5",
		Language: "en",
		Coverage: &store.CoverageSummary{
			Status:          store.CoveragePartial,
			Mode:            "groups",
			SelectedFiles:   2,
			CompletedFiles:  1,
			FailedFiles:     1,
			UnreviewedFiles: []string{"slow.go"},
			Failures:        []store.CoverageFailure{{Path: "slow.go", Classification: store.FailureTimeout}},
		},
	}
	preview := sink.DraftPreview(d, nil, nil)
	out := captureStdout(t, func() {
		if code := printPRResult(context.Background(), fakePRDraftClient{draft: d, preview: preview}, engine.AttemptView{ID: "a1", DraftID: "d1", Model: "gpt-5"}, false, false); code != 0 {
			t.Fatalf("exit = %d", code)
		}
	})
	if strings.Contains(out, "slow.go") || strings.Contains(out, "Coverage:") {
		t.Fatalf("expected public PR preview to hide internal unreviewed/coverage info:\n%s", out)
	}
}

func TestPRStrictReadsTrackedPostedFactsWithoutMutatingState(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetStateDirForTest(t.TempDir()))

	cfg := store.DefaultConfig()
	cfg.Model = "m"
	cfg.Routes = []store.RouteConfig{
		{Name: "req", Who: []string{store.RouteWhoRequested}, Action: store.RouteActionReview, Model: "m-req"},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	stateDir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	// PR #1: Tracked + posted top-level draft -> HasPostedDraft must be true.
	k1 := state.NewPRKey("o", "r", 1)
	d1 := &store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: "h1"}
	if err := book.SaveDraft(d1); err != nil {
		t.Fatal(err)
	}
	if err := book.SetTracked(k1); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d1.ID, store.PostRecord{ReviewID: 1}); err != nil {
		t.Fatal(err)
	}
	// PR #2: Untracked manual posted draft -> HasPostedDraft must be false.
	d2 := &store.Draft{Owner: "o", Repo: "r", Number: 2, HeadSHA: "h2"}
	if err := book.SaveDraft(d2); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(d2.ID, store.PostRecord{ReviewID: 2}); err != nil {
		t.Fatal(err)
	}

	var captured []runner.PRRequest
	origPrepare := prepareLocalPR
	prepareLocalPR = func(_ context.Context, _ runner.Deps, req runner.PRRequest) (runner.PRResult, error) {
		captured = append(captured, req)
		return runner.PRResult{Model: "m"}, nil
	}
	t.Cleanup(func() { prepareLocalPR = origPrepare })

	if code := runPRContext(t.Context(), []string{"o/r#1", "--fs", "layerfs-strict"}); code != 0 {
		t.Fatalf("strict PR #1 exit = %d", code)
	}
	if code := runPRContext(t.Context(), []string{"o/r#2", "--fs", "layerfs-strict"}); code != 0 {
		t.Fatalf("strict PR #2 exit = %d", code)
	}
	if len(captured) != 2 {
		t.Fatalf("captured = %d, want 2", len(captured))
	}
	if !captured[0].HasPostedDraft || !captured[0].HasPostedDraftKnown {
		t.Fatalf("tracked posted PR #1 req = %+v, want HasPostedDraft=true Known=true", captured[0])
	}
	if captured[1].HasPostedDraft || !captured[1].HasPostedDraftKnown {
		t.Fatalf("untracked posted PR #2 req = %+v, want HasPostedDraft=false Known=true", captured[1])
	}

	// PR #3: Legacy PRDoc where Posted!=nil but Status was empty must still be recognized.
	legacyJSON := `{"repo":"o/r","number":3,"tracked":true,"drafts":[{"id":"legacy-3","owner":"o","repo":"r","number":3,"head_sha":"h3","posted":{"review_id":99}}]}`
	if err := os.WriteFile(filepath.Join(stateDir, "prs", "o~r~3.json"), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if tracked, posted, err := state.ReadPRFacts(stateDir, state.NewPRKey("o", "r", 3)); err != nil || !tracked || !posted {
		t.Fatalf("legacy posted draft ReadPRFacts = (%v,%v,%v), want (true,true,nil)", tracked, posted, err)
	}
}

func TestPRResultReportUsesDraftLanguage(t *testing.T) {
	draft := store.Draft{
		ID: "d1", Owner: "o", Repo: "r", Number: 7, HeadSHA: "abcdef1234567",
		Rechecks: []finding.Recheck{{ID: "recheck-1", Status: finding.RecheckResolved, Title: "model title", Note: "model note"}},
	}
	output := func(language string, asJSON bool) string {
		draft.Language = language
		client := fakePRDraftClient{draft: draft, preview: sink.DraftPreview(draft, nil, nil)}
		attempt := engine.AttemptView{ID: "a1", DraftID: draft.ID, Model: "fake/model"}
		return captureStdout(t, func() {
			if code := printPRResult(t.Context(), client, attempt, asJSON, false); code != 0 {
				t.Fatalf("printPRResult exit = %d", code)
			}
		})
	}
	englishJSON := output("en", true)
	for _, want := range []string{`"draft_id": "d1"`, `"attempt_id": "a1"`, `"status": "resolved"`} {
		if !strings.Contains(englishJSON, want) {
			t.Errorf("JSON missing %q:\n%s", want, englishJSON)
		}
	}
	for _, tc := range []struct{ lang, saved, heading, status, command string }{
		{"zh", "草稿已保存", "复核结果", "已解决", "发布命令"},
		{"ja", "下書きを保存しました", "再確認の結果", "解決済み", "投稿コマンド"},
		{"", "Draft saved", "Rechecks", "resolved", "Post with"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			out := output(tc.lang, false)
			for _, want := range []string{tc.saved + ": d1", tc.heading + ":", tc.status + " recheck-1: model title model note", tc.command + ": margo post d1"} {
				if !strings.Contains(out, want) {
					t.Errorf("report missing %q:\n%s", want, out)
				}
			}
			if got := output(tc.lang, true); got != englishJSON {
				t.Errorf("locale changed JSON:\n%s\nwant:\n%s", got, englishJSON)
			}
		})
	}
}

func TestPRAndDraftJSONGuardLegacyAssessment(t *testing.T) {
	for _, status := range []store.CoverageStatus{store.CoverageFailed, store.CoveragePartial, ""} {
		d := store.Draft{ID: "d1", Language: "en", Assessment: &finding.Assessment{Verdict: finding.AssessmentApproved, Summary: "Summary."},
			Coverage: &store.CoverageSummary{Status: status}, Findings: []finding.Finding{}}
		if status == "" {
			d.Coverage = nil
			d.Rechecks = []finding.Recheck{{ID: "failed", ExecutionFailed: true}}
		}
		client := fakePRDraftClient{draft: d, preview: sink.DraftPreview(d, nil, nil)}
		out := captureStdout(t, func() {
			if code := printPRResult(t.Context(), client, engine.AttemptView{ID: "a1", DraftID: d.ID}, true, false); code != 0 {
				t.Fatalf("exit=%d", code)
			}
		})
		var result struct {
			DraftID   string `json:"draft_id"`
			AttemptID string `json:"attempt_id"`
			Metadata  sink.Metadata
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil || result.DraftID != "d1" || result.AttemptID != "a1" ||
			result.Metadata.Assessment == nil || result.Metadata.Assessment.Verdict != finding.AssessmentNeedsDecision ||
			!reflect.DeepEqual(result.Metadata.Coverage, d.Coverage) {
			t.Errorf("pr --json: %s, err=%v", out, err)
		}
		raw, err := json.Marshal(draftJSONOutput(d))
		if err != nil || !strings.Contains(string(raw), `"verdict":"needs-decision"`) || !strings.Contains(string(raw), `"display_status"`) {
			t.Errorf("drafts --json: %s, err=%v", raw, err)
		}
		if d.Assessment.Verdict != finding.AssessmentApproved || !strings.Contains(client.preview, "Review: needs-decision") {
			t.Errorf("changed input or inconsistent preview: %+v %s", d.Assessment, client.preview)
		}
	}
}
