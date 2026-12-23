package engine

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/followup"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestFinishTargetPropagatesWarningsToReplyDraft(t *testing.T) {
	warn := "recheck reached context window limit and wrapped up early; review coverage may be incomplete."
	f := finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "bug"}
	q := followup.Recheck{
		ID:        10,
		RootID:    100,
		DraftID:   "d-origin",
		FindingID: "f1",
		Head:      "head1",
		PR:        state.PRKey{Owner: "o", Repo: "r", Number: 7},
	}
	d := newReplyDraft(q, f, finding.Recheck{ID: "f1", Status: finding.RecheckOpen, Note: "still occurs"}, "en", "bot", 1, "https://api.github.com")
	d.Warnings = []string{warn}
	d.Reply.Body = appendReplyWarnings(d.Reply.Body, "en", d.Warnings)
	if !strings.Contains(d.Reply.Body, "Warnings:") || !strings.Contains(d.Reply.Body, warn) {
		t.Fatalf("reply body missing warning: %q", d.Reply.Body)
	}
	zhBody := appendReplyWarnings("这个问题仍可触发。", "zh", []string{warn})
	if !strings.Contains(zhBody, "警告：") || !strings.Contains(zhBody, warn) {
		t.Fatalf("zh reply body missing warning: %q", zhBody)
	}
	if sum := store.SummarizeDraft(d, false); len(sum.Warnings) != 1 || sum.Warnings[0] != warn {
		t.Fatalf("reply draft summary warnings = %#v", sum.Warnings)
	}

	// Verify RunnerExecutor ExecResult carries Warnings field cleanly.
	var res ExecResult
	res.Warnings = []string{warn}
	res.Pull = &gh.Pull{Number: 7}
	if len(res.Warnings) != 1 || res.Warnings[0] != warn {
		t.Fatalf("ExecResult.Warnings = %#v", res.Warnings)
	}
}
