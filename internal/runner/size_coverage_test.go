package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Start with a PR-added file that could not be reviewed. Publish each new
// draft and reopen the ledger, so only persisted coverage can affect the next push.
func TestSizeCoverageAcrossPostedPushes(t *testing.T) {
	dir, base, _ := setupReviewPRRepo(t)
	remote := repoCloneURL("o", "r")
	git := func(args ...string) string { return runRunnerGit(t, dir, args...) }
	git("fetch", remote, "refs/heads/main")
	git("checkout", "--detach", base)
	commit := func(name, body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("-c", "user.name=test", "-c", "user.email=test@example.test", "commit", "-m", name)
		return git("rev-parse", "HEAD")
	}
	var content strings.Builder
	content.WriteString("package feature\n")
	for i := range 2999 {
		fmt.Fprintf(&content, "var v%d = %d\n", i, i)
	}
	fits := content.String()
	large := fits + "// excess\n"
	start := commit("feature.go", large)
	small := commit("feature.go", large+"// a small follow-up\n")
	restored := commit("feature.go", fits)
	after := commit("next.go", "package next\n")
	git("checkout", "--detach", start)
	git("mv", "feature.go", "renamed.go")
	renamed := commit("renamed.go", fits)
	git("checkout", "--detach", small)
	git("mv", "feature.go", "renamed.go")
	stillLarge := commit("renamed.go", large+"// still oversized\n")
	renamedFits := commit("renamed.go", fits)
	git("checkout", "--detach", start)
	git("mv", "feature.go", "hidden.go")
	generated := commit(".gitattributes", "hidden.go linguist-generated=true\n")
	git("rm", ".gitattributes")
	visible := commit("hidden.go", fits)
	runRunnerGit(t, remote, "fetch", dir, after+":refs/heads/linear", renamed+":refs/heads/moved", renamedFits+":refs/heads/moved-twice", visible+":refs/heads/hidden")

	oldExec := executeReview
	t.Cleanup(func() { executeReview = oldExec })
	var captured *source.ReviewInput
	executeReview = func(ctx context.Context, _ store.Config, _ ReviewOptions, in *source.ReviewInput) (review.Result, error) {
		captured = in
		if in.Anchor == nil {
			return review.Result{}, nil
		}
		stream := &runnerRouteStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			switch {
			case strings.Contains(task, "# Your task: survey"):
				return runnerTerminalEvents("Survey complete.")
			case strings.Contains(task, "# Next task: plan"):
				return runnerTerminalEvents(`{"directions":[{"name":"code","focus":"new lines","questions":["Safe?"]}]}`)
			default:
				return runnerTerminalEvents(`{"findings":[]}`)
			}
		}}
		return review.Run(ctx, review.Options{Input: in, Client: stream, Model: "fake", Language: "en"})
	}

	type push struct {
		head, path string
		full       bool
	}
	for _, tc := range []struct {
		name   string
		legacy bool
		pushes []push
	}{
		{"partial then fits then incremental", false, []push{{small, "feature.go", false}, {restored, "feature.go", true}, {after, "next.go", false}}},
		{"rename and shrink", false, []push{{renamed, "renamed.go", true}}},
		{"rename while generated then eligible", false, []push{{generated, ".gitattributes", false}, {visible, "hidden.go", true}}},
		{"legacy incremental without anchor history", true, []push{{restored, "feature.go", true}, {after, "next.go", false}}},
		{"rename while oversized", false, []push{{small, "feature.go", false}, {stillLarge, "renamed.go", false}, {renamedFits, "renamed.go", true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			open := func() *state.Book { return openSizeCoverageBook(t, root) }
			post := func(book *state.Book, draft store.Draft, id int64) {
				t.Helper()
				if err := book.SaveDraft(&draft); err != nil {
					t.Fatal(err)
				}
				if err := book.MarkDraftPosted(draft.ID, store.PostRecord{ReviewID: id, PostedAt: time.Unix(1700000000+id, 0)}); err != nil {
					t.Fatal(err)
				}
			}
			baseline := store.Draft{Owner: "o", Repo: "r", Number: 7, BaseSHA: base, HeadSHA: start, Model: "fake",
				Excluded: []store.DraftExcluded{{Path: "feature.go", Reason: diff.ExclusionSizeLimit}}}
			if tc.legacy {
				// Before anchor coverage was stored, the last incremental draft
				// reported its selected file without its full-patch exclusion.
				baseline.Since, baseline.HeadSHA, baseline.Excluded = start, small, nil
			}
			post(open(), baseline, 1)
			for i, p := range tc.pushes {
				runRunnerGit(t, remote, "update-ref", "refs/pull/7/head", p.head)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/repos/o/r/pulls/7" {
						http.NotFound(w, r)
						return
					}
					fmt.Fprintf(w, `{"number":7,"state":"open","title":"Feature","html_url":"https://example.test/o/r/pull/7","head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, p.head, base)
				}))
				book := open()
				deps := Deps{Config: store.Config{Model: "fake", Language: "en", Repos: []store.RepoConfig{{Name: "o/r"}}}, Ledger: book, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
				captured = nil
				out, err := PreparePRReview(t.Context(), deps, PRRequest{Owner: "o", Repo: "r", Number: 7, SkipNoOp: true})
				server.Close()
				if err != nil || out.SkippedNoOp || captured == nil {
					t.Fatalf("push %d skipped=%v err=%v", i, out.SkippedNoOp, err)
				}
				files := captured.Diff.Reviewed()
				if len(files) != 1 || files[0].Path != p.path {
					t.Fatalf("push %d files=%v", i, files)
				}
				if p.full {
					if captured.Anchor != nil || captured.Base != base || captured.Since != "" || files[0].Added != 3000 {
						t.Fatalf("push %d lost the full PR patch: since=%q added=%d", i, captured.Since, files[0].Added)
					}
				} else if p.head == generated {
					pending := postedSizeExclusions(out.Draft)
					if captured.Anchor == nil || !pending.Pending("hidden.go") || pending["hidden.go"] {
						t.Fatalf("lost pending patch during generated rename: %+v", out.Draft.AnchorSizeExcluded)
					}
					for _, item := range out.Draft.Excluded {
						if item.Path == "hidden.go" && item.Reason != diff.ExclusionGenerated {
							t.Fatalf("pending coverage changed public exclusion: %+v", item)
						}
					}
				} else if captured.Anchor == nil || captured.Since == "" || files[0].Added > 2 || len(out.Draft.Excluded) != 0 ||
					out.Review.Manifest == nil || len(out.Review.Manifest.Coverage.Excluded) != 0 {
					t.Fatalf("push %d incremental work lost or also excluded: since=%q excluded=%v", i, captured.Since, out.Draft.Excluded)
				}
				post(book, out.Draft, int64(i+2))
			}
		})
	}
}

func TestPostedSizeScopeDistinguishesKnownEmptyAndHiddenPaths(t *testing.T) {
	if known := postedSizeExclusions(store.Draft{}); known == nil || len(known) != 0 {
		t.Fatalf("empty baseline: %v", known)
	}
	anchor := &diff.Set{Files: []*diff.File{
		{Path: "partial.go", ExcludedReason: diff.ExclusionSizeLimit},
		{Path: "ignored.go", ExcludedReason: diff.ExclusionGenerated},
		{Path: "in-scope.go"},
	}}
	draft := store.Draft{AnchorSizeExcluded: draftSizeExclusions(&source.ReviewInput{Anchor: anchor}, nil), Excluded: []store.DraftExcluded{
		{Path: "other.go", Reason: diff.ExclusionSizeLimit}, {Path: "omitted.go", Reason: diff.ExclusionGenerated},
	}}
	if got := postedSizeExclusions(draft); len(got) != 2 || !got["partial.go"] || !got["other.go"] {
		t.Fatalf("wrong posted exclusions: %v", got)
	}
}

func TestSizeCoverageEmptyAnchorSurvivesJSON(t *testing.T) {
	d := store.Draft{Since: "old", AnchorSizeExcluded: draftSizeExclusions(&source.ReviewInput{Anchor: &diff.Set{}}, nil)}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var restored store.Draft
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.AnchorSizeExcluded == nil || postedSizeExclusions(restored) == nil {
		t.Fatal("an explicitly empty anchor became unknown after saving the draft")
	}
	if postedSizeExclusions(store.Draft{Since: "old"}) != nil {
		t.Fatal("legacy incremental coverage must not be assumed complete")
	}
}

func TestPostedSizeScopeRoundTripsGitPathBytes(t *testing.T) {
	const invalid = "bad\xff.go"
	const replacement = "bad\ufffd.go"
	excluded := []store.DraftExcluded{{Path: invalid, Reason: diff.ExclusionSizeLimit}}
	for _, input := range []*source.ReviewInput{
		{},
		{Anchor: &diff.Set{Files: []*diff.File{{Path: invalid, ExcludedReason: diff.ExclusionSizeLimit}}}},
		{DeferredSizePaths: []string{invalid}},
	} {
		draft := store.Draft{Excluded: excluded, AnchorSizeExcluded: draftSizeExclusions(input, excluded)}
		if input.Anchor != nil {
			draft.Since, draft.Excluded = "prior", nil
		}
		if input.DeferredSizePaths != nil {
			draft.Excluded = nil
		}
		raw, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		var saved store.Draft
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		for _, d := range []store.Draft{draft, saved} {
			if got := postedSizeExclusions(d); len(got) != 1 || !got[invalid] || got[replacement] {
				t.Fatalf("wrong size scope: %v", got)
			}
		}
	}
}

func TestPostedSizeScopeDoesNotTrustLossyGitPaths(t *testing.T) {
	const path = "bad\xff.go"
	for _, draft := range []store.Draft{
		{Excluded: []store.DraftExcluded{{Path: path, Reason: diff.ExclusionSizeLimit}}},
		{Since: "prior", AnchorSizeExcluded: []string{path}},
	} {
		raw, err := json.Marshal(draft)
		if err != nil {
			t.Fatal(err)
		}
		var saved store.Draft
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		if paths := postedSizeExclusions(saved); paths != nil && !paths[path] {
			t.Fatalf("lossy path was trusted as complete coverage: %v", paths)
		}
	}
}

func openSizeCoverageBook(t *testing.T, root string) *state.Book {
	t.Helper()
	st, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return book
}

func TestSizeCoverageKeepsDistinctGitPathsAcrossLedgerReload(t *testing.T) {
	root := t.TempDir()
	open := func() *state.Book { return openSizeCoverageBook(t, root) }
	paths := []string{"bad\xff.go", "bad\x80.go", "bad\ufffd.go", "bad\xff\xfe.go", "normal.go"}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "abcdef123", Since: "prior"}
	for _, name := range paths {
		draft.Excluded = append(draft.Excluded, store.DraftExcluded{Path: name, Reason: diff.ExclusionSizeLimit})
	}
	draft.AnchorSizeExcluded = draftSizeExclusions(&source.ReviewInput{Anchor: &diff.Set{}}, draft.Excluded)
	book := open()
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	if err := book.MarkDraftPosted(draft.ID, store.PostRecord{ReviewID: 1, PostedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	saved, ok, err := open().LatestPostedDraft("o", "r", 7)
	if err != nil || !ok {
		t.Fatalf("reload: ok=%t err=%v", ok, err)
	}
	got := postedSizeExclusions(saved)
	if len(got) != len(paths) {
		t.Fatalf("coverage collapsed paths after JSON replacement: %#v", got)
	}
	for _, name := range paths {
		if !got[name] {
			t.Errorf("missing %q after ledger reload", name)
		}
	}
}

func TestLossyPublicExclusionsKeepDeferredOriginals(t *testing.T) {
	const a, b = "bad\xff.go", "bad\ufffd.go"
	input := &source.ReviewInput{
		Anchor:            &diff.Set{Files: []*diff.File{{Path: a, ExcludedReason: diff.ExclusionSizeLimit}}},
		DeferredSizePaths: []string{b},
	}
	draft := store.Draft{Since: "prior", Excluded: []store.DraftExcluded{
		{Path: a, Reason: diff.ExclusionSizeLimit}, {Path: b, Reason: diff.ExclusionGenerated},
	}}
	draft.AnchorSizeExcluded = draftSizeExclusions(input, draft.Excluded)
	data, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	var saved store.Draft
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	paths := postedSizeExclusions(saved)
	if len(paths) != 2 || !paths.Pending(a) || !paths.Pending(b) || paths[a] || paths[b] {
		t.Fatalf("ambiguous public names cannot certify either size blocker: %#v", paths)
	}
}
