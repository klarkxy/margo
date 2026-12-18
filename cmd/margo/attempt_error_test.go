package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

const tooLargeError = "too_large: 13000 lines, over the 5000 line limit"

func TestAttemptErrorTextLocalizesTooLarge(t *testing.T) {
	tooLarge := engine.AttemptView{ErrorClass: policy.ErrClassTooLarge, Error: tooLargeError}
	for lang, want := range map[string]string{
		"zh": "13000 行，超过 5000 行上限",
		"en": "13000 lines, over the 5000 line limit",
		"ja": "13000 行、5000 行の上限を超過",
		"":   "13000 行，超过 5000 行上限",
		"xx": "13000 行，超过 5000 行上限",
	} {
		if got := attemptErrorText(tooLarge, lang); got != want {
			t.Errorf("lang %q = %q, want %q", lang, got, want)
		}
	}
	other := engine.AttemptView{ErrorClass: policy.ErrClassInternal, Error: "worker failure"}
	if got := attemptErrorText(other, "zh"); got != "worker failure" {
		t.Errorf("other class = %q", got)
	}
	unparsed := engine.AttemptView{ErrorClass: policy.ErrClassTooLarge, Error: "too_large"}
	if got := attemptErrorText(unparsed, "zh"); got != "too_large" {
		t.Errorf("unparsed too_large = %q", got)
	}
}

func TestPRShowsLocalizedTooLargeAndKeepsExitCode(t *testing.T) {
	svc := newPRStubService(t)
	svc.attempt = manualAttempt("0000000000001aaaaaaaa", state.OutcomeFailed, time.Now())
	svc.attempt.ErrorClass = policy.ErrClassTooLarge
	svc.attempt.Error = tooLargeError
	svc.attemptID = svc.attempt.ID
	var code int
	_, stderr := captureOutput(t, func() { code = runPR([]string{"o/r#7"}) })
	if code != 1 {
		t.Fatalf("exit=%d want 1", code)
	}
	if !strings.Contains(stderr, "13000 行，超过 5000 行上限") || strings.Contains(stderr, "too_large:") {
		t.Fatalf("stderr=%q", stderr)
	}
}

func TestJobsLocalizesTooLargeAndJSONKeepsReasonCode(t *testing.T) {
	attempt := engine.AttemptView{
		ID: "0000000000001aaaaaaaa", PR: "o/r#1", Head: "abc", Trigger: "watch",
		StartedAt: time.Now().Add(-time.Minute), FinishedAt: time.Now(), Outcome: state.OutcomeFailed,
		ErrorClass: policy.ErrClassTooLarge,
		Error:      tooLargeError,
	}
	seedJobFixture(t, attempt)
	var code int
	out, _ := captureOutput(t, func() { code = runJobs([]string{attempt.ID}) })
	if code != 0 || !strings.Contains(out, "13000 行，超过 5000 行上限") || strings.Contains(out, "too_large:") {
		t.Fatalf("detail exit=%d out=%q", code, out)
	}

	_, stderr := captureOutput(t, func() { code = runJobs([]string{"wait", attempt.ID}) })
	if code != 1 || !strings.Contains(stderr, "13000 行，超过 5000 行上限") || strings.Contains(stderr, "too_large:") {
		t.Fatalf("wait exit=%d stderr=%q", code, stderr)
	}

	out, _ = captureOutput(t, func() { code = runJobs([]string{attempt.ID, "--json"}) })
	var detail engine.AttemptView
	if err := json.Unmarshal([]byte(out), &detail); err != nil || detail.ErrorClass != policy.ErrClassTooLarge || detail.Error != tooLargeError {
		t.Fatalf("json exit=%d out=%q err=%v", code, out, err)
	}
}
