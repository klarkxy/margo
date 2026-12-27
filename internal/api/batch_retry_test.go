package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/state"
)

func TestBatchRetryPreviewCommitAndDedup(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	h := f.harness
	base := h.Clock.Now().Add(-time.Hour)
	for i := range 327 {
		id := fmt.Sprintf("%016x", i+1)
		at := base.Add(time.Duration(i) * time.Second)
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, ID: id, At: at, PR: fmt.Sprintf("o/r#%d", 1+i%3), Head: "h", Trigger: "manual", Params: &state.ReviewParams{Model: "m"}},
			{Ev: state.EvFinished, ID: id, At: at.Add(time.Millisecond), Outcome: state.OutcomeFailed, Stage: "review", ErrorClass: "transient", Error: "timeout"},
		} {
			if err := h.Store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.Watcher.Results = append(h.Watcher.Results, enginetest.PullResult("o/r", "o", "r", enginetest.OpenPull(1, "me", "h"), enginetest.OpenPull(2, "me", "h"), enginetest.OpenPull(3, "me", "h")))
	h.Start()
	h.ReleasePoll()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, action := range []string{"preview", "commit", "progress", "active", "stop"} {
		method := "POST"
		if action == "progress" || action == "active" {
			method = "GET"
		}
		if got := f.request(t, method, batchRetryPath+action, "", f.addr, "{}").Code; got != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s: %d", action, got)
		}
	}
	preview, err := client.PreviewBatchRetry(ctx, engine.BatchFilter{Repo: "o/r", Stage: "review", From: base.Add(-time.Second), Until: h.Clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Account != "me" || preview.ID == "" || preview.Hits != 327 || preview.PRs != 3 || preview.Retryable != 3 || len(preview.Items) != 3 {
		t.Fatalf("preview: %+v", preview)
	}
	seen := map[int]bool{}
	for _, item := range preview.Items {
		n := item.Key.Number
		if n < 1 || n > 3 || seen[n] || item.Hits != 109 || item.AttemptID != fmt.Sprintf("%016x", 324+n) {
			t.Fatalf("deduplicated item: %+v", item)
		}
		seen[n] = true
	}
	selected := preview.Items[0]
	commit := engine.BatchCommit{PreviewID: preview.ID, Account: preview.Account, BatchID: "0123456789abcdef", AttemptIDs: []string{selected.AttemptID}}
	checkStatus := func(err error, want int) {
		t.Helper()
		var failure *Error
		if !errors.As(err, &failure) || failure.Status != want {
			t.Fatalf("want HTTP %d, got %v", want, err)
		}
	}
	wrong := commit
	wrong.Account = "other"
	_, err = client.CommitBatchRetry(ctx, wrong)
	checkStatus(err, http.StatusConflict)
	body, err := json.Marshal(commit)
	if err != nil {
		t.Fatal(err)
	}
	// Lose the first response body. Recovery has only the original batch ID.
	if got := f.request(t, "POST", batchRetryPath+"commit", "Bearer "+f.token, f.addr, string(body)).Code; got != http.StatusOK {
		t.Fatalf("first commit: %d", got)
	}
	index, err := client.ActiveBatchRetries(ctx)
	if err != nil || index.Account != commit.Account || len(index.IDs) != 1 || index.IDs[0] != commit.BatchID {
		t.Fatalf("discovery after lost response: %+v, %v", index, err)
	}
	progress, err := client.BatchRetryProgress(ctx, commit.BatchID)
	if err != nil || progress.BatchID != commit.BatchID || len(progress.Items) != 1 || progress.Items[0].AttemptID != selected.AttemptID || progress.Items[0].RequestID == "" {
		t.Fatalf("selection: %+v, %v", progress, err)
	}
	requestID := progress.Items[0].RequestID
	results := make(chan error, 2)
	for range 2 {
		go func() {
			replay, err := client.CommitBatchRetry(ctx, commit)
			if err == nil && (replay.BatchID != commit.BatchID || len(replay.Items) != 1 || replay.Items[0].RequestID != requestID) {
				err = fmt.Errorf("replay: %+v", replay)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	wrong = commit
	wrong.AttemptIDs = []string{preview.Items[1].AttemptID}
	_, err = client.CommitBatchRetry(ctx, wrong)
	checkStatus(err, http.StatusConflict)
	stopped, err := client.StopBatchRetry(ctx, commit.BatchID)
	if err != nil || !stopped.Stopped {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	progress, err = client.BatchRetryProgress(ctx, commit.BatchID)
	if err != nil || !progress.Stopped || len(progress.Items) != 1 || progress.Items[0].RequestID != requestID {
		t.Fatalf("after stop: %+v, %v", progress, err)
	}
	_, err = client.BatchRetryProgress(ctx, "fedcba9876543210")
	checkStatus(err, http.StatusNotFound)
}
