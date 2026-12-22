package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	trayapp "github.com/klarkxy/margo/internal/tray"
	"github.com/klarkxy/margo/internal/watch"
)

// trayRepoInfo is the backend surface the local API reads outside the engine.
type trayRepoInfo struct{}

func (trayRepoInfo) RepoAccess() []gh.RepoAccess            { return nil }
func (trayRepoInfo) CanWriteReview(_, _ string) error       { return nil }
func (trayRepoInfo) WriteReviewAvailable(_, _ string) bool  { return true }
func (trayRepoInfo) WatchedRepoNames(store.Config) []string { return nil }
func (trayRepoInfo) Health() watch.Health                   { return watch.Health{} }

func trayPollResult(pull gh.Pull) watch.Result {
	return watch.Result{
		Me: "me",
		Repos: []watch.RepoPulls{{
			Repo: "o/r", Owner: "o", RepoName: "r", Pulls: []gh.Pull{pull},
		}},
		Outcome: &watch.PollOutcome{},
	}
}

// The production tray reads a pull request's own history through clientHolder
// and api.Client. This drives that whole path: a record that sits outside the
// newest global page must still appear in the detail.
func TestTrayDetailReachesARecordOutsideTheNewestPage(t *testing.T) {
	harness := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	base := time.Now().Add(-3 * time.Hour)
	seed := func(id, pr string, at time.Time, publish *state.Publication) {
		t.Helper()
		if err := harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: at, PR: pr, Head: "h", Trigger: "watch",
		}); err != nil {
			t.Fatal(err)
		}
		if err := harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: id, At: at.Add(30 * time.Second), Outcome: state.OutcomeSucceeded,
		}); err != nil {
			t.Fatal(err)
		}
		if publish != nil {
			if err := harness.Store.AppendAttempt(state.AttemptEvent{
				Ev: state.EvPublished, ID: id, At: at.Add(40 * time.Second), DraftID: "draft-" + id, Publish: publish,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The pull request's only record is older than the newest global page.
	seed("attempt-old-201", "o/r#1", base, &state.Publication{Status: "failed", Error: "old record outside the page"})
	for i := range 200 {
		seed(fmt.Sprintf("attempt-new-%03d", i), "o/r#2", base.Add(time.Duration(i+1)*time.Minute), nil)
	}
	harness.Watcher.Results = []watch.Result{trayPollResult(gh.Pull{
		State: "open", Number: 1, Author: "author", AuthorAssociation: "MEMBER",
		HeadSHA: "aaa111", Title: "pull", HTMLURL: "https://x",
	})}
	harness.Start()
	harness.ReleasePoll()

	handler := api.NewServer(api.Backend{
		Engine:  harness.Engine,
		Watcher: trayRepoInfo{},
		GitHub:  &gh.Client{User: "me"},
		Config:  func() (store.Config, error) { return harness.Cfg, nil },
	})
	stateDir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	_, stop, err := api.ListenIn(ctx, handler, "", stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	client, err := api.DiscoverIn(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	// The production client is api.Client behind clientHolder.
	holder := &clientHolder{}
	holder.set(client)
	m := trayapp.NewModel(holder)
	m.SetWindowVisible(true)
	refreshCtx, refreshCancel := context.WithTimeout(ctx, 5*time.Second)
	_, err = m.Refresh(refreshCtx)
	refreshCancel()
	if err != nil {
		t.Fatal(err)
	}
	// The finished publication leaves no draft, so the pull request lives in
	// the full list; the detail still has to reach its older record.
	m.JumpToPR("o/r", 1)

	// The newest page cannot hold the record; the detail has to fetch it.
	page, err := client.Attempts(ctx, 200, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range page {
		if attempt.ID == "attempt-old-201" {
			t.Fatal("the newest page unexpectedly holds the older record")
		}
	}
	v := ui.NewTester(m.View, 1180, 760)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v.Frame()
		if v.HasText("old record outside the page") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the detail never showed the record outside the page: %q", v.Texts())
}
