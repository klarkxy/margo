package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

func TestMeasuredGitAndPatchInputs(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	ctx := t.Context()
	repo := t.TempDir()
	local := func(args ...string) string {
		t.Helper()
		out, err := gitOutput(ctx, repo, append([]string{"-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	local("init", "--quiet", "--template=")
	commit := func(v string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\nconst N = "+v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		local("add", "x.go")
		local("commit", "--quiet", "-m", "version "+v)
		return local("rev-parse", "HEAD")
	}
	ancestor := commit("0")
	base := local("commit-tree", local("rev-parse", "HEAD^{tree}"), "-p", ancestor, "-m", "diverged base")
	first := commit("1")
	opts := review.Options{Client: fixtureModel{text: `{"findings":[]}`}, Model: "fake", Plan: "survey"}
	// Ordinary run uses the original names; report the actual resolved IDs.
	runHead := func() SuiteReport {
		t.Helper()
		out := t.TempDir()
		_, _, err := runCase(ctx, Case{Name: "same", Base: base, Head: "HEAD"}, repo, "fake", out, opts, store.LogSettings{})
		if err != nil {
			t.Fatal(err)
		}
		s, err := loadSuiteOrReport(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := validatePair(s, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := runHead()
	second := commit("2")
	b := runHead()
	if r := a.Cases[0]; r.Base != base || r.Head != first || r.MergeBase != ancestor || r.InputKind != "git" || b.Cases[0].Head != second {
		t.Fatal("failed to record the actual Git range")
	}
	if err := validatePair(a, b); err == nil {
		t.Fatal("paired different commits behind HEAD")
	}

	patch := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,2 +1,2 @@\n package x\n-const N = 0\n+const N = 7\n"
	sample := AACRSample{ID: "same", LocalRepo: repo, Base: base, Head: second, Patch: patch}
	runSample := func() SuiteReport {
		t.Helper()
		out := t.TempDir()
		_, err := runAACRSample(ctx, sample, "", "fake", out, opts, store.LogSettings{})
		if err != nil {
			t.Fatal(err)
		}
		s, err := loadSuiteOrReport(out)
		if err != nil {
			t.Fatal(err)
		}
		if err := validatePair(s, s); err != nil {
			t.Fatal(err)
		}
		if warning := s.Cases[0].SnapshotWarning; warning != "" {
			if err := WriteSuiteReports(out, s); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"report.md", "suite.md"} {
				data, err := os.ReadFile(filepath.Join(out, name))
				if err != nil || !strings.Contains(string(data), escapeCell(warning)) {
					t.Fatalf("%s lost snapshot warning: %v", name, err)
				}
			}
		}
		return s
	}
	gitSuite := runSample()
	if err := validatePair(b, gitSuite); err != nil {
		t.Fatalf("same Git range: %v", err)
	}
	if gitSuite.Cases[0].SnapshotWarning != "" {
		t.Fatal("unexpected warning on successful checkout")
	}
	t.Setenv("LC_ALL", "C")
	sample.Base = "unavailable-branch"
	missing := runSample()
	if warning := missing.Cases[0].SnapshotWarning; !strings.Contains(warning, "unavailable-branch") || !strings.Contains(warning, "unresolved") {
		t.Fatalf("lost revision or Git diagnostic: %q", warning)
	}
	sample.Base = base
	sample.LocalRepo = t.TempDir()
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z")
	fallback := runSample()
	r := fallback.Cases[0]
	if !strings.Contains(r.SnapshotWarning, "offline snapshot unavailable") || fallback.ErrorCases != 0 {
		t.Fatalf("expected explicit fallback warning on a completed patch run: %q", r.SnapshotWarning)
	}
	if r.InputKind != "inline_patch" || r.PatchSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(patch))) || r.Base != "" || r.Head != "" || r.MergeBase != "" {
		t.Fatalf("bad patch identity: %s %s %s %s", r.InputKind, r.PatchSHA256, r.Base, r.Head)
	}
	if validatePair(gitSuite, fallback) == nil {
		t.Fatal("paired real Git range and inline fallback")
	}
	t.Setenv("GIT_COMMITTER_DATE", "2021-01-01T00:00:00Z")
	sample.Base, sample.Head = "", ""
	inline := runSample()
	if inline.Cases[0].SnapshotWarning != "" {
		t.Fatal("pure inline inputs have no failed snapshot to diagnose")
	}
	if err := validatePair(fallback, inline); err != nil {
		t.Fatalf("identical patch with different synthetic commit time: %v", err)
	}
	opts.Experiments.ConservativeFilter = true
	zero := runSample()
	if r := zero.Cases[0]; r.TotalActual != 0 || r.FilterReport == nil || !r.FilterReport.Enabled || r.FilterReport.EvaluatedCount != 0 {
		t.Fatal("expected a completed review with no filter candidates")
	}
	if err := validatePair(inline, zero); err != nil {
		t.Fatalf("zero filter candidates after a real review: %v", err)
	}
	// Missing filter counters must not decode as measured zeroes.
	raw, err := json.Marshal(zero.Cases[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"evaluated_count", "kept_count"} {
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		delete(row["filter_report"].(map[string]any), key)
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var incomplete Report
		if err := json.Unmarshal(data, &incomplete); err != nil {
			t.Fatal(err)
		}
		s := zero
		s.Cases = []Report{incomplete}
		if err := validatePair(inline, s); err == nil {
			t.Fatalf("accepted missing %s", key)
		}
	}
	opts.Experiments.ConservativeFilter = false
	sample.Patch = strings.Replace(patch, "N = 7", "N = 8", 1)
	if validatePair(fallback, runSample()) == nil {
		t.Fatal("paired different patch bytes")
	}
}

func TestNoReviewableFilesDoNotInventPlannerAgreement(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "no-config"))
	s := AACRSample{ID: "excluded", Patch: "diff --git a/.env b/.env\n--- a/.env\n+++ b/.env\n@@ -1 +1 @@\n-old\n+new\n"}
	run := func(exp review.Experiments) SuiteReport {
		t.Helper()
		out := t.TempDir()
		r, err := runAACRSample(t.Context(), s, "", "fake", out, review.Options{
			Client: fixtureModel{err: errors.New("unexpected model call")}, Model: "fake", Plan: "survey", Experiments: exp,
		}, store.LogSettings{})
		if err != nil || r.Verdict != "" || r.Coverage != store.CoverageSkipped || len(r.Agents) != 0 || r.TotalTokens != 0 {
			t.Fatalf("expected deterministic assessment: %v %+v", err, r)
		}
		got, err := loadSuiteOrReport(out)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	a, b := run(review.Experiments{}), run(review.Experiments{ConservativeFilter: true})
	if err := validatePair(b, b); err == nil || !strings.Contains(err.Error(), "coverage: skipped") {
		t.Fatalf("skipped filter runs must fail on coverage: %v", err)
	}
	if a.ErrorCases != 1 || b.ErrorCases != 1 || b.Cases[0].FilterReport != nil {
		t.Fatal("skipped reviews should be diagnosed without inventing filter activity")
	}
	c := CompareSuites("base", "filter", a, b)
	if c.ComparableVerdicts != 0 || c.MatchingVerdicts != 0 {
		t.Fatal("counted deterministic assessment as a planner verdict")
	}
}

func TestStrictInputIdentityAndDiagnosticFallback(t *testing.T) {
	r := comparisonFixture("same", "approved", false)
	for _, change := range []func(*Report){
		func(v *Report) { v.MergeBase = strings.Repeat("c", 40) },
		func(v *Report) { v.InputKind = "" },
		func(v *Report) { v.Head = "HEAD" },
		func(v *Report) { v.ReviewedFiles = 0 },
		func(v *Report) { v.PatchSHA256 = strings.Repeat("d", 64) },
		func(v *Report) {
			v.Base = ""
			v.Head = ""
			v.MergeBase = ""
			v.InputKind = patchInput
			v.PatchSHA256 = "short"
		},
	} {
		v := r
		change(&v)
		if validatePair(comparisonSuite(r), comparisonSuite(v)) == nil {
			t.Fatal("accepted invalid or different input")
		}
	}
	a, b, out := t.TempDir(), t.TempDir(), t.TempDir()
	if err := writeReports(a, r); err != nil {
		t.Fatal(err)
	}
	r.InputKind = ""
	if err := writeReports(b, r); err != nil {
		t.Fatal(err)
	}
	if run([]string{"compare", a, b, "--strict", "--out", out}) == 0 {
		t.Fatal("legacy report accepted by strict mode")
	}
	if _, err := os.Stat(filepath.Join(out, "comparison.json")); !os.IsNotExist(err) {
		t.Fatal("invalid comparison written")
	}
	if run([]string{"compare", a, b, "--out", out}) != 0 {
		t.Fatal("legacy diagnostic failed")
	}
	var diag ComparisonReport
	data, err := os.ReadFile(filepath.Join(out, "comparison.json"))
	if err != nil || json.Unmarshal(data, &diag) != nil || diag.Diagnostic == "" {
		t.Fatal("missing diagnostic warning")
	}
}

func TestPatchDigestUsesUntrimmedPatch(t *testing.T) {
	raw := "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-old\n+new  \n"
	for _, key := range []string{"patch", "diff", "unified_diff"} {
		b, _ := json.Marshal(map[string]string{key: raw})
		var s AACRSample
		if err := json.Unmarshal(b, &s); err != nil || s.Patch != raw {
			t.Errorf("%s: patch bytes changed: %q %v", key, s.Patch, err)
		}
	}
}
