package review

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
)

func TestTargetOnly(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init")
	commit := func(body string) string {
		if err := os.WriteFile(filepath.Join(dir, "caller.go"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "caller.go")
		git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "test")
		return git("rev-parse", "HEAD")
	}
	first := commit("unsafe()\npackage caller\n")
	after := commit("package caller\n")
	opts := Options{OriginalHead: first, Input: &source.ReviewInput{Head: after, RepoDir: dir}}
	zero, zeroErr := targetLineChanged(t.Context(), opts, "caller.go", 0)
	one, oneErr := targetLineChanged(t.Context(), opts, "caller.go", 1)
	if zeroErr != nil || oneErr != nil || zero || !one {
		t.Fatal("first-line deletion must cite the surviving first line, never line zero")
	}
	beforeDeletion := commit("package caller\nunsafe()\nif ok { call() }\n")
	old := commit("package caller\ncall()\n")
	head := commit("package caller\nif ok { call() }\n")
	input := &source.ReviewInput{
		RepoDir: dir, MainDir: dir, Head: head, Mode: source.ModePR,
		PR:    &source.PRRef{Body: "unrelated-description"},
		Diff:  &diff.Set{Files: []*diff.File{{Path: "unrelated-file.go"}}},
		Prior: []source.PriorFinding{{Finding: findingForTest("target"), Replies: []source.ThreadReply{{Body: "Check caller guard"}}}},
	}
	input.Prior[0].Finding.Evidence = []finding.Ref{{Path: "original.go", StartLine: 3, EndLine: 7, Note: "original call"}}
	for _, tc := range []struct {
		name, original, status, note, want string
		line                               int
	}{
		{"deletion", beforeDeletion, "resolved", "Removed unchecked call", "resolved", 2},
		{"fix", old, "resolved", "Added guard", "resolved", 2},
		{"missing object", strings.Repeat("f", 40), "resolved", "Added guard", "incomplete", 2},
		{"same head", head, "resolved", "Added guard", "unclear", 2},
		{"unchanged line", old, "resolved", "Added guard", "unclear", 1},
		{"claim only", old, "resolved", "Author says fixed", "unclear", 0},
		{"rebuttal", head, "rebutted", "The guard prevents the call", "rebutted", 2},
		{"fix citation only", old, "resolved", "caller.go:2", "unclear", 2},
		{"unread rebuttal", head, "rebutted", "The guard prevents the call", "unclear", 3},
		{"citation only", head, "rebutted", "caller.go:2", "unclear", 2},
		{"partial fix", old, "open", "A second path is unguarded", "open", 0},
	} {
		check := func(t *testing.T, lang, wantReason string) {
			client := &sequenceStreamer{}
			evidence := ""
			if tc.line > 0 {
				client.responses = append(client.responses, []llm.Event{
					{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "read", Name: "read_file"}},
					{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"path":"caller.go","start_line":1,"end_line":2}`}},
					{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
					{Kind: llm.EventDone, StopReason: "tool_use"},
				})
				evidence = fmt.Sprintf(`,"evidence":{"path":"caller.go","line":%d}`, tc.line)
			}
			client.responses = append(client.responses, terminalEvents("submit_rechecks", fmt.Sprintf(`{"rechecks":[{"id":"target","status":%q,"note":%q%s}]}`, tc.status, tc.note, evidence)))
			result, err := Run(t.Context(), Options{Language: lang, TargetOnly: true, OriginalHead: tc.original, Input: input, Client: client, Model: "fake", Artifacts: &Artifacts{Dir: t.TempDir()}})
			if tc.want == "incomplete" {
				if err == nil || len(result.Rechecks) != 0 || result.Usage.Output != 2 {
					t.Fatalf("missing evidence: err=%v decisions=%+v usage=%+v", err, result.Rechecks, result.Usage)
				}
				return
			}
			if err != nil || len(result.Rechecks) != 1 || result.Rechecks[0].Status != tc.want {
				t.Fatalf("rechecks = %+v, err = %v", result.Rechecks, err)
			}
			if wantReason != "" {
				reply := sink.RecheckReply(lang, head, input.Prior[0].Finding, result.Rechecks[0])
				if !strings.Contains(reply, wantReason) || strings.Contains(reply, tc.note) || strings.Contains(reply, "caller.go:") {
					t.Fatalf("expected %q and no unverified claim or citation in %q", wantReason, reply)
				}
			}
			if len(result.Agents) != 1 || result.Agents[0].Name != "recheck" || len(result.UsageByAgent) != 1 || result.UsageByAgent["recheck"].Output != 2 || result.Usage.UncachedInput != 10 || len(client.requests) != len(client.responses) {
				t.Fatalf("unexpected agents or usage: %+v", result)
			}
			raw, err := json.Marshal(client.requests[0].Messages)
			if err != nil || strings.Contains(string(raw), "unrelated-") || !strings.Contains(string(raw), "Check caller guard") || !strings.Contains(string(raw), "original.go:3-7 original call") {
				t.Fatalf("unexpected target context: %s (%v)", raw, err)
			}
		}
		var reasons []string
		switch tc.name {
		case "same head", "unchanged line":
			reasons = []string{"line changed since", "改动的代码行", "変更された行"}
		case "claim only":
			reasons = []string{"file and line for the fix", "修复所在的文件和行号", "修正箇所のファイルと行番号"}
		case "fix citation only":
			reasons = []string{"how the change fixes", "改动如何修复", "変更で問題が解決する理由"}
		case "unread rebuttal":
			reasons = []string{"supporting the rebuttal", "支持反证的文件和行号", "反証を裏付けるファイルと行番号"}
		case "citation only":
			reasons = []string{"contradicts the original finding", "推翻原判断", "元の指摘を覆す理由"}
		default:
			t.Run(tc.name, func(t *testing.T) { check(t, "zh", "") })
			continue
		}
		for i, lang := range []string{"en", "zh", "ja"} {
			t.Run(tc.name+"/"+lang, func(t *testing.T) { check(t, lang, reasons[i]) })
		}
	}
}

func TestTargetOnlyRequiresOnePrior(t *testing.T) {
	for _, prior := range [][]source.PriorFinding{nil, {{Finding: findingForTest("a")}, {Finding: findingForTest("b")}}} {
		if _, err := Run(t.Context(), Options{TargetOnly: true, Input: &source.ReviewInput{Prior: prior}, Artifacts: &Artifacts{Dir: t.TempDir()}}); err == nil {
			t.Fatalf("accepted %d priors", len(prior))
		}
	}
}

func TestRecheckFreshPrior(t *testing.T) {
	prior := source.PriorFinding{Finding: findingForTest("target")}
	input := &source.ReviewInput{Mode: source.ModePR, Diff: &diff.Set{}}
	client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("submit_rechecks", `{"rechecks":[{"id":"target","status":"open","note":"checked"}]}`)}}
	res, err := Run(t.Context(), Options{Input: input, Client: client, Model: "fake", Artifacts: &Artifacts{Dir: t.TempDir()}, RefreshPrior: func(context.Context) ([]source.PriorFinding, error) {
		prior.Replies = []source.ThreadReply{{Body: "late evidence in caller.go:42"}}
		return []source.PriorFinding{prior}, nil
	}})
	if err != nil || len(client.requests) != 1 || len(res.Rechecks) != 1 || res.Usage.Output != 2 {
		t.Fatal(err, res)
	}
	raw, _ := json.Marshal(client.requests[0].Messages)
	if !strings.Contains(string(raw), "late evidence in caller.go:42") {
		t.Fatal("recheck missed late evidence")
	}
}

func TestTargetPTCCatalog(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		input := &source.ReviewInput{Mode: source.ModePR, Diff: &diff.Set{}, Prior: []source.PriorFinding{{Finding: findingForTest("target")}}}
		common := BuildCommon(&source.ReviewInput{Mode: input.Mode, Diff: &diff.Set{}}, "zh")
		common.Change = "Recheck only the supplied finding at the current head."
		client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", `{"rechecks":[{"id":"target","status":"open"}]}`)}}
		res, err := Run(t.Context(), Options{TargetOnly: true, Input: input, Client: client, Model: "fake", Artifacts: &Artifacts{Dir: t.TempDir()}, PTC: enabled, PTCSession: &PTCSession{executor: &fakeExecutor{}}})
		if err != nil || len(client.requests) != 1 || res.PTC.Enabled != enabled || len(res.Rechecks) != 1 {
			t.Fatal(err, res.PTC)
		}
		checkCatalog(t, client.requests[0], common, enabled)
	}
}
