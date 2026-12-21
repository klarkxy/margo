package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

func TestLayerFSCheckpointIdentity(t *testing.T) {
	input := &source.ReviewInput{Mode: source.ModeLayerFS, Diff: &diff.Set{}, Snapshot: &layerfs.Snapshot{}}
	if change := BuildCommon(input, "en").Change; strings.Contains(change, source.LiveInputNotice) || !strings.Contains(change, "LayerFS") {
		t.Fatalf("unexpected external change prompt: %s", change)
	}
	seen := map[string]bool{}
	for _, v := range [][4]string{{"root", "s/p", "a", "b"}, {"other", "s/p", "a", "b"}, {"root", "s/q", "a", "b"}, {"root", "s/p", "x", "b"}, {"root", "s/p", "a", "x"}} {
		input.Snapshot.Root, input.Snapshot.Project, input.Base, input.Head = v[0], v[1], v[2], v[3]
		key := ComputeInputFingerprint(CommonPrompts{}, Options{Input: input}, nil, false)
		if seen[key] {
			t.Fatal(v)
		}
		seen[key] = true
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
	for _, mode := range []string{"auto", "layerfs-strict"} {
		input := &source.ReviewInput{Mode: source.ModeRange, RepoDir: dir, MainDir: dir, Base: sha, Head: sha, Diff: &diff.Set{}, Snapshot: &layerfs.Snapshot{Client: unavailableLayer{}, GitDir: dir, HeadSHA: sha, BaseSHA: sha, Backend: mode}, Prior: []source.PriorFinding{{Finding: findingForTest("verified"), Replies: []source.ThreadReply{{Author: "alice", Body: "Guarded."}}}}}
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
