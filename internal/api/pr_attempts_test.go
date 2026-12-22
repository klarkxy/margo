package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/state"
)

// A pull request's detail keeps its own history even when its newest record
// falls outside the newest global page. The local API answers by scope.
func TestPRAttemptsEndpointFindsRecordBeyondTheNewestPage(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	base := time.Now().Add(-2 * time.Hour)
	seed := func(id, pr string, at time.Time) {
		t.Helper()
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: at, PR: pr, Head: "h", Trigger: "watch",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: id, At: at.Add(30 * time.Second), Outcome: state.OutcomeSucceeded, DraftID: "d-" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("attempt-old-one", "o/r#1", base)
	for i := range 200 {
		seed(fmt.Sprintf("attempt-new-%03d", i), "o/r#2", base.Add(time.Duration(i+1)*time.Minute))
	}
	f.harness.Start()
	f.harness.Barrier()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.Attempts(t.Context(), 200, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 200 {
		t.Fatalf("newest page holds %d attempts, want 200", len(page))
	}
	for _, a := range page {
		if a.ID == "attempt-old-one" {
			t.Fatal("the newest page unexpectedly holds the older record")
		}
	}
	got, err := client.PRAttempts(t.Context(), state.NewPRKey("o", "r", 1), 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "attempt-old-one" {
		t.Fatalf("per-PR history = %+v, want the older record", got)
	}

	raw := f.request(t, "GET", "/api/pulls/o/r/1/attempts?limit=5", "Bearer "+f.token, f.addr, "")
	if raw.Code != 200 || !strings.Contains(raw.Body.String(), "attempt-old-one") {
		t.Fatalf("per-PR history response %d: %s", raw.Code, raw.Body.String())
	}
	empty := f.request(t, "GET", "/api/pulls/o/r/9/attempts", "Bearer "+f.token, f.addr, "")
	if empty.Code != 200 || !strings.Contains(empty.Body.String(), "attempts") {
		t.Fatalf("unknown pull response %d: %s", empty.Code, empty.Body.String())
	}
	for _, path := range []string{"/api/pulls/o/r/1/attempts?limit=0", "/api/pulls/o/r/1/attempts?limit=bad"} {
		if bad := f.request(t, "GET", path, "Bearer "+f.token, f.addr, ""); bad.Code != 400 {
			t.Fatalf("%s status %d, want 400", path, bad.Code)
		}
	}
	if unauth := f.request(t, "GET", "/api/pulls/o/r/1/attempts", "", f.addr, ""); unauth.Code != 401 {
		t.Fatalf("unauthenticated per-PR history status %d, want 401", unauth.Code)
	}
}
