package tray

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

type receiptClient struct {
	*api.Client
	previews int
	commits  []engine.BatchCommit
}

func (c *receiptClient) PreviewBatchRetry(ctx context.Context, f engine.BatchFilter) (engine.BatchPreview, error) {
	c.previews++
	return c.Client.PreviewBatchRetry(ctx, f)
}
func (c *receiptClient) CommitBatchRetry(ctx context.Context, b engine.BatchCommit) (engine.BatchProgress, error) {
	c.commits = append(c.commits, b)
	return c.Client.CommitBatchRetry(ctx, b)
}

func TestBatchRetrySelectionAndReceipt(t *testing.T) {
	ctx := t.Context()
	from := time.Date(2030, 1, 2, 19, 20, 0, 0, time.UTC)
	until := from.Add(11 * time.Minute)
	h := enginetest.New(t, enginetest.Options{Now: until.Add(time.Hour), NoAutoStart: true})
	poll := enginetest.PullResult("fiction/demo", "fiction", "demo")
	const count = 24
	var want []string
	for n := 1; n <= count+5; n++ {
		id := fmt.Sprintf("%016x", n)
		ev := state.AttemptEvent{Ev: state.EvPreflightFailed, ID: id, PR: fmt.Sprintf("fiction/demo#%d", n), Head: "abc", At: from.Add(time.Duration(n-1) * time.Second), Trigger: "manual", Retry: policy.MaxRetries, Stage: "prepare", Outcome: state.OutcomeFailed, ErrorClass: "github_transient", Params: &state.ReviewParams{Model: "fixture"}}
		// Newer history readers require an explicit owner for replayed events.
		if err := json.Unmarshal([]byte(`{"login":"me"}`), &ev); err != nil {
			t.Fatal(err)
		}
		switch n {
		case count + 1:
			ev.PR = "fiction/other#1"
		case count + 2:
			ev.At = from.Add(-time.Second)
		case count + 3:
			ev.At = until
		case count + 4:
			ev.Stage = "review"
		case count + 5:
			ev.ErrorClass = "provider_transient"
		default:
			want = append(want, id)
			poll.Repos[0].Pulls = append(poll.Repos[0].Pulls, enginetest.OpenPull(n, "me", "abc"))
		}
		if err := h.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	h.Watcher.Results = append(h.Watcher.Results, poll)
	h.Start()
	h.ReleasePoll()
	dir := t.TempDir()
	_, stop, err := api.ListenIn(ctx, api.NewServer(api.Backend{Engine: h.Engine}), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	local, err := api.DiscoverIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &receiptClient{Client: local}
	if err := c.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	m := NewModel(c)
	filter := engine.BatchFilter{Repo: "fiction/demo", From: from, Until: until, Stage: "prepare", ErrorType: "github_transient"}
	if err := m.previewBatch(ctx, filter); err != nil {
		t.Fatal(err)
	}
	check := func(label string, items []engine.BatchItem) {
		t.Helper()
		var got []string
		for _, item := range items {
			got = append(got, item.AttemptID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s IDs %v, want %v", label, got, want)
		}
	}
	p := m.batchSnapshot().Preview
	check("all", p.Items)
	if p.Hits != count || p.PRs != count || p.Retryable != count {
		t.Fatalf("preview %+v", p)
	}
	m.toggleBatch(want, false)
	m.toggleBatch(want, true)
	m.setBatchPage(1)
	omit := p.Items[batchPageSize].AttemptID
	m.toggleBatch([]string{omit}, false)
	want = slices.DeleteFunc(want, func(id string) bool { return id == omit })
	m.setBatchPage(0)
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	check("repreview", m.batchSnapshot().Preview.Items)
	if len(c.commits) != 0 {
		t.Fatal("selection change committed before confirmation")
	}
	if err := m.confirmBatch(ctx); err != nil {
		t.Fatal(err)
	}
	if len(c.commits) != 1 || c.previews != 2 {
		t.Fatalf("previews %d commits %d", c.previews, len(c.commits))
	}
	commit := c.commits[0]
	ids := slices.Clone(commit.AttemptIDs)
	slices.Sort(ids)
	if commit.All || !slices.Equal(ids, want) {
		t.Fatalf("commit %+v", commit)
	}
	receipt := m.batchSnapshot().Progress
	check("receipt", receipt.Items)
	for _, item := range receipt.Items {
		if item.Status != "deferred" || item.Reason != "paused" {
			t.Fatalf("expected paused: %+v", item)
		}
	}
	m.showBatch(false)
	m.showBatch(true)
	if err := m.refreshBatch(ctx); err != nil {
		t.Fatal(err)
	}
	check("reopened", m.batchSnapshot().Progress.Items)
	if err := m.stopBatch(ctx); err != nil {
		t.Fatal(err)
	}
	stopped := m.batchSnapshot().Progress
	if !stopped.Stopped || !stopped.Done || stopped.BatchID != receipt.BatchID {
		t.Fatalf("stop %+v", stopped)
	}
	check("stopped", stopped.Items)
	t.Logf("local HTTP: %d previews, %d commit, %d paused, stopped=%t", c.previews, len(c.commits), len(receipt.Items), stopped.Stopped)
}
