package tray

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestTrayRetryPreservesOriginalParametersExceptFresh(t *testing.T) {
	first := errorPRView("o/r", 7, "first")
	second := errorPRView("o/r", 8, "second")
	original := state.ReviewParams{
		Model: "provider/original", Effort: "high", Intensity: "heavy",
		Plan: "survey", Timeout: "30m", Full: true, Fresh: true,
	}
	another := state.ReviewParams{Model: "provider/other", Intensity: "light"}
	first.Last.Params = &original
	second.Last.Params = &another
	publishFailed := testPRView("o/r", 9)
	publishedAttempt := testAttempt("publish-failed", "o/r", 9, state.OutcomeSucceeded)
	publishedAttempt.Publish = &state.Publication{Status: "failed"}
	publishFailed.Last = &publishedAttempt
	client := &fakeClient{prs: []engine.PRView{first, second, publishFailed}}
	m := NewModel(client)

	if err := m.Retry(t.Context(), "o/r", 7, "old-attempt"); err == nil {
		t.Fatal("retry accepted a superseded attempt")
	}
	if got := len(client.reviewRequests); got != 0 {
		t.Fatalf("superseded retry sent %d requests", got)
	}
	if err := m.Retry(t.Context(), "o/r", 7, first.Last.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.RetryAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantFirst := original
	wantFirst.Fresh = false
	if got := m.batchSnapshot().Selected; len(got) != 2 || !got["first"] || !got["second"] {
		t.Fatalf("Retry All selection = %v", got)
	}
	want := []reviewRequest{{pr: "o/r#7", params: wantFirst, via: "tray"}}
	if got := client.reviewRequests; len(got) != len(want) {
		t.Fatalf("review requests = %+v, want %+v", got, want)
	}
	for i, got := range client.reviewRequests {
		if got != want[i] {
			t.Errorf("review request %d = %+v, want %+v", i, got, want[i])
		}
	}
	if !original.Fresh {
		t.Fatal("retry mutated the original request")
	}
	if err := m.Enqueue(t.Context(), "o/r", 7, ""); err != nil {
		t.Fatal(err)
	}
	if got := client.reviewRequests[len(want)].params; got != (state.ReviewParams{}) {
		t.Errorf("rerun with current config sent explicit params: %+v", got)
	}
}

func TestManualEnqueueFormShowsFailureAndRetainsDraftUntilSuccess(t *testing.T) {
	client := &fakeClient{reviewErr: errors.New("daemon refused the request")}
	m := NewModel(client)
	m.enqueueAdvOpen = true
	m.enqueueEffortIdx = 1
	cfg := store.DefaultConfig()
	cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: "o/r"})
	client.cfg, client.hasCfg = cfg, true
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(m.manualReview, 700, 600)
	clickTestFieldPlaceholder(t, view, m.Text("qPRPlaceholder"))
	view.Type("#7")
	if err := view.Click(m.Text("qEnqueueBtn")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool {
		view.Frame()
		return m.enqueueFormError != nil
	})
	if m.enqueueFormError == nil || !strings.Contains(m.enqueueFormError.Error(), "daemon refused the request") {
		t.Fatalf("inline error = %v", m.enqueueFormError)
	}
	foundError := false
	for _, element := range view.AccessAll() {
		foundError = foundError || strings.Contains(element.Name, "daemon refused the request")
	}
	if !foundError {
		t.Fatal("daemon error is not displayed in the form")
	}
	if m.enqueuePR != "#7" || m.enqueueEffortIdx != 1 || m.selectedEnqRepo != "o/r" {
		t.Fatalf("failed enqueue changed form: %+v", m.manualEnqueueForm())
	}
	client.mu.Lock()
	client.reviewErr = nil
	client.mu.Unlock()
	if err := view.Click(m.Text("qEnqueueBtn")); err != nil {
		t.Fatal(err)
	}
	waitPhaseB(t, func() bool {
		view.Frame()
		return m.enqueuePR == ""
	})
	if m.enqueuePR != "" || m.enqueueFormError != nil || m.manualInput != (manualInput{}) {
		t.Fatalf("successful enqueue did not consume its one-off options: %+v, err %v", m.manualEnqueueForm(), m.enqueueFormError)
	}
}

type gatedEnqueueClient struct {
	*fakeClient
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (f *gatedEnqueueClient) RequestReview(ctx context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	f.once.Do(func() { close(f.started) })
	select {
	case <-f.release:
		return f.fakeClient.RequestReview(ctx, pr, params, via)
	case <-ctx.Done():
		return state.PRKey{}, "", ctx.Err()
	}
}

func TestManualEnqueueLateSuccessCannotClearNewerEdit(t *testing.T) {
	client := &gatedEnqueueClient{
		fakeClient: &fakeClient{}, started: make(chan struct{}), release: make(chan struct{}),
	}
	m := NewModel(client)
	m.setManualReviewOpen(true)
	m.enqueuePR = "#7"
	m.selectedEnqRepo = "o/r"
	action := m.prepareManualEnqueue()
	if action == nil {
		t.Fatal("could not submit draft")
	}
	done := make(chan error, 1)
	go func() { done <- action(t.Context()) }()
	<-client.started
	if inFlight, _ := m.applyManualEnqueueResult(); !inFlight || m.enqueuePR != "#7" {
		t.Fatalf("pending submission cleared the draft: %+v", m.manualEnqueueForm())
	}
	if action := m.prepareManualEnqueue(); action != nil {
		t.Fatal("duplicate submission was allowed")
	}
	m.enqueuePR = "#8"
	m.manualEnqueueEdited()
	// The revision, not just an equality check, must identify a newer draft.
	m.enqueuePR = "#7"
	m.manualEnqueueEdited()
	close(client.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if action := m.prepareManualEnqueue(); action != nil {
		t.Fatal("a completed request was overwritten before the result was consumed")
	}
	if inFlight, err := m.applyManualEnqueueResult(); inFlight || err != nil || m.enqueuePR != "#7" {
		t.Fatalf("late enqueue cleared newer draft: %+v, busy=%v, err=%v", m.manualEnqueueForm(), inFlight, err)
	}
}
