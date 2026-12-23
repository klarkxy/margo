package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

func TestLayerFSCheckpointIdentity(t *testing.T) {
	snap := &layerfs.Snapshot{}
	input := &source.ReviewInput{Mode: source.ModeLayerFS, Diff: &diff.Set{}, FS: tools.NewLayerFSBackend(snap, nil, "", nil)}
	if change := BuildCommon(input, "en").Change; strings.Contains(change, source.LiveInputNotice) || !strings.Contains(change, "LayerFS") {
		t.Fatalf("unexpected external change prompt: %s", change)
	}
	seen := map[string]bool{}
	for _, v := range [][4]string{{"root", "s/p", "a", "b"}, {"other", "s/p", "a", "b"}, {"root", "s/q", "a", "b"}, {"root", "s/p", "x", "b"}, {"root", "s/p", "a", "x"}} {
		snap.Root, snap.Project, input.Base, input.Head = v[0], v[1], v[2], v[3]
		key := ComputeInputFingerprint(CommonPrompts{}, Options{Input: input}, nil, false)
		if seen[key] {
			t.Fatal(v)
		}
		seen[key] = true
	}

	// Non-external git-backed backends on the same repo/commit must keep stable
	// checkpoint identity across backend fallbacks.
	repo := t.TempDir()
	localIn := &source.ReviewInput{
		Mode: source.ModeRange, RepoDir: repo, MainDir: repo, Base: "a", Head: "b", Diff: &diff.Set{},
		FS: tools.NewLocalBackend(repo, repo, "a", false, nil),
	}
	gitTreeIn := &source.ReviewInput{
		Mode: source.ModeRange, RepoDir: repo, MainDir: repo, Base: "a", Head: "b", Diff: &diff.Set{},
		FS: tools.NewGitTreeBackend(repo, "a", "b", nil),
	}
	layerGitIn := &source.ReviewInput{
		Mode: source.ModeRange, RepoDir: repo, MainDir: repo, Base: "a", Head: "b", Diff: &diff.Set{},
		FS: tools.NewLayerFSBackend(&layerfs.Snapshot{GitDir: repo, Root: "/other", Project: "margo/repo_1", BaseSHA: "a", HeadSHA: "b", Backend: "layerfs"}, nil, repo, nil),
	}
	kLocal := ComputeInputFingerprint(CommonPrompts{}, Options{Input: localIn}, nil, false)
	kGitTree := ComputeInputFingerprint(CommonPrompts{}, Options{Input: gitTreeIn}, nil, false)
	kLayerGit := ComputeInputFingerprint(CommonPrompts{}, Options{Input: layerGitIn}, nil, false)
	if kLocal != kGitTree || kLocal != kLayerGit {
		t.Fatalf("non-external checkpoint keys diverged: local=%s git-tree=%s layerfs=%s", kLocal, kGitTree, kLayerGit)
	}
}

type unavailableLayer struct{}

func (unavailableLayer) Call(context.Context, []byte, any, ...string) error {
	return &layerfs.Error{Code: "Unavailable"}
}

func TestLayerFSRecheckAfterToolFailure(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s", args, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init")
	file := filepath.Join(dir, "caller.go")
	if err := os.WriteFile(file, []byte("if ok { call() }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "caller.go")
	git("-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
	sha := git("rev-parse", "HEAD")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"layerfs", "layerfs-strict"} {
		snap := &layerfs.Snapshot{Client: unavailableLayer{}, GitDir: dir, HeadSHA: sha, BaseSHA: sha, Backend: mode}
		var fallback codefs.Backend
		if mode == "layerfs" {
			fallback = tools.NewGitTreeBackend(dir, sha, sha, nil)
		}
		input := &source.ReviewInput{
			Mode:    source.ModeRange,
			RepoDir: dir,
			MainDir: dir,
			Base:    sha,
			Head:    sha,
			Diff:    &diff.Set{},
			FS:      tools.NewLayerFSBackend(snap, fallback, dir, nil),
			Prior:   []source.PriorFinding{{Finding: findingForTest("verified"), Replies: []source.ThreadReply{{Author: "alice", Body: "Guarded."}}}},
		}
		streamer := &sequenceStreamer{responses: [][]llm.Event{{
			{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_file"}},
			{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"caller.go"}`}},
			{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}}, {Kind: llm.EventDone, StopReason: "tool_use"},
		}, terminalEvents("submit_rechecks", `{"rechecks":[{"id":"verified","status":"rebutted","note":"Guarded.","evidence":{"path":"caller.go","line":1}}]}`)}}
		result, err := Run(t.Context(), Options{Input: input, Client: streamer, Model: "fake", Plan: "groups"})
		if mode == "layerfs-strict" {
			if !layerfs.IsCode(err, "Unavailable") {
				t.Fatal(err)
			}
			continue
		}
		if err != nil || len(result.Rechecks) != 1 || result.Rechecks[0].Status != finding.RecheckRebutted {
			t.Fatalf("%v %+v", err, result.Rechecks)
		}
	}
}
