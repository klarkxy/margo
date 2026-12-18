package policy

import (
	"fmt"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

func TestTooLargeIsItsOwnClassAndNotTransient(t *testing.T) {
	err := fmt.Errorf("%w: 13000 lines, over the 5000 line limit", runner.ErrTooLarge)
	if got := ClassifyError(err); got != ErrClassTooLarge {
		t.Fatalf("class = %q, want %q", got, ErrClassTooLarge)
	}
	if Transient(ErrClassTooLarge) {
		t.Fatal("too_large must not be transient")
	}
	if ErrClassTooLarge == ErrClassInternal {
		t.Fatal("too_large must not be internal")
	}
	if lines, limit, ok := ParseTooLarge(err.Error()); !ok || lines != 13000 || limit != 5000 {
		t.Fatalf("parsed lines=%d limit=%d ok=%v", lines, limit, ok)
	}
	if _, _, ok := ParseTooLarge("refused: PR o/r#1 is closed"); ok {
		t.Fatal("unrelated text parsed as too_large")
	}
}

func TestDecideTooLargeIsTerminalPerHead(t *testing.T) {
	tooLarge := AttemptSummary{
		Trigger: TriggerWatch, Head: "abc123", Outcome: state.OutcomeFailed,
		ErrorClass: ErrClassTooLarge,
		StartedAt:  testNow.Add(-10 * time.Minute), FinishedAt: testNow.Add(-9 * time.Minute),
	}

	d := decideCase(t, func(in *Input) { in.Attempts = []AttemptSummary{tooLarge} })
	if d.Action != ActionIdle || d.Reason != ReasonFailed {
		t.Fatalf("the same head must not be dispatched again: %#v", d)
	}

	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{tooLarge}
		in.Pull.HeadSHA = "def456"
	})
	if d.Action != ActionRun || d.Trigger != TriggerWatch || d.Head != "def456" {
		t.Fatalf("a new head must be judged again: %#v", d)
	}

	d = decideCase(t, func(in *Input) {
		in.Attempts = []AttemptSummary{tooLarge}
		in.Request = &state.Request{RequestedAt: testNow.Add(-time.Minute)}
	})
	if d.Action != ActionRun || d.Trigger != TriggerManual {
		t.Fatalf("a manual request must ignore the limit: %#v", d)
	}
}
