package tray

import (
	"context"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryIssuesDistinguishPendingScans(t *testing.T) {
	code := "timeout"
	pending := []api.WatchRepo{
		{Name: "o/first", InScope: true, Scan: "not_attempted", AutoHoldReason: "scan_unverified"},
		{Name: "o/paused", InScope: true, Scan: "not_attempted", Stale: true, AutoHoldReason: "scan_unverified"},
		{Name: "o/rescan", InScope: true, Scan: "not_attempted", Stale: true},
	}
	issues := []api.WatchRepo{
		{InScope: true, Scan: "not_attempted", ErrorCode: &code, AutoHoldReason: "scan_unverified"},
		{InScope: true, Scan: "not_attempted", WriteReview: "no_access"},
		{InScope: true, Scan: "not_attempted", ReadPulls: "pending_invitation"},
		{InScope: true, Scan: "not_attempted", AutoHoldReason: "access_blocked"},
		{InScope: true, Scan: "success", Stale: true},
		{InScope: true, Scan: "failed", AutoHoldReason: "scan_unverified"},
		{InScope: true, Scan: "rate_limited"},
		{InScope: true, Scan: "blocked"},
		{ScopeReason: "config_conflict"},
		{Sources: []string{"invitation"}},
	}
	got := selectInventory(append(pending, issues...), inventoryIssues, "")
	if got.issues != len(issues) || len(got.rows) != len(issues) {
		t.Fatalf("pending scans distorted issue filter: %+v", got)
	}
	for _, r := range got.rows {
		if r.Name != "" {
			t.Fatalf("pending scan reported as error: %+v", r)
		}
	}
}

func TestManualNumberRecoversSameAutoTargetAfterOutage(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
	f := &fakeClient{hasCfg: true, cfg: cfg, inventory: &api.WatchInventory{
		State: "complete", Login: "one", Repos: []api.WatchRepo{{Name: "o/r", InScope: true, Scan: "success"}},
	}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.enqueueAdvOpen, m.enqueuePR = true, "#7"
	v := ui.NewTester(m.manualReview, 880, 700)
	frame := func(want bool) {
		t.Helper()
		if _, err := m.Refresh(t.Context()); err != nil && f.statusErr == nil {
			t.Fatal(err)
		}
		v.Frame()
		if v.HasText("o/r#7") != want || m.autoRepo != want || m.requireRepoChoice {
			t.Fatalf("want automatic selection %t: %+v, %q", want, m.manualInput, v.Texts())
		}
		if !want && (m.selectedEnqRepo != "" || m.prepareManualEnqueue() != nil) {
			t.Fatal("submitted unresolved number")
		}
	}
	frame(true)
	f.watchErr = &api.Error{Status: 503, Message: "unavailable"}
	frame(false)
	f.watchErr = context.DeadlineExceeded
	frame(false)
	f.statusErr = api.ErrNotRunning
	frame(false)
	f.statusErr, f.watchErr = nil, nil
	inv := f.inventory
	f.inventory = &api.WatchInventory{State: "loading"}
	frame(false)
	f.inventory = inv
	f.inventory.Login = ""
	frame(false)
	f.inventory.Login = "One"
	frame(true)
	if len(f.reviewRequests) != 0 || f.postCalls != 0 || f.saveCalls != 0 {
		t.Fatal("frames performed writes")
	}
}

func TestManualNumberNeverRetargetAfterOutage(t *testing.T) {
	initial := api.WatchRepo{Name: "o/r", InScope: true, Scan: "success"}
	other := api.WatchRepo{Name: "o/other", InScope: true, Scan: "success"}
	for _, tc := range []struct {
		name, login string
		repos       []api.WatchRepo
		denied      int
	}{
		{"replacement", "one", []api.WatchRepo{other}, 0},
		{"removed", "one", nil, 0},
		{"ambiguous", "one", []api.WatchRepo{initial, other}, 0},
		{"excluded", "one", []api.WatchRepo{{Name: "o/r", InScope: false}}, 0},
		{"account change", "two", []api.WatchRepo{initial}, 0},
		{"unauthorized", "one", []api.WatchRepo{initial}, 401},
		{"forbidden", "one", []api.WatchRepo{initial}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(&fakeClient{})
			m.enqueuePR = "#7"
			read := func(login string, rows []api.WatchRepo, err error) {
				m.discovery = discoveryRead{inventory: api.WatchInventory{State: "complete", Login: login, Repos: rows}, err: err}
				m.manualRepoChoices(store.Config{}, m.enqueuePR, false)
			}
			read("one", []api.WatchRepo{initial}, nil)
			if !m.autoRepo || m.selectedEnqRepo != initial.Name {
				t.Fatal("no default")
			}
			read("", nil, api.ErrNotRunning)
			if tc.denied != 0 {
				read("", nil, &api.Error{Status: tc.denied})
			}
			read(tc.login, tc.repos, nil)
			if m.selectedEnqRepo != "" || !m.requireRepoChoice || m.prepareManualEnqueue() != nil {
				t.Fatalf("lost choice guard: %+v", m.manualInput)
			}
			read(tc.login, []api.WatchRepo{other}, nil)
			if m.selectedEnqRepo != "" || !m.requireRepoChoice {
				t.Fatal("retargeted on next frame")
			}
		})
	}
}

func TestDiscoveryVerificationSkipsOnlyUnverifiedFailureNotification(t *testing.T) {
	f := &fakeClient{attempts: []engine.AttemptView{testRunningAttempt("a1", "o/r", 7)}}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	pending := testAttempt("a1", "o/r", 7, state.OutcomeFailed)
	pending.ErrorClass = policy.ErrClassUnverified
	realFailure := testAttempt("a2", "o/r", 8, state.OutcomeTimedOut)
	realFailure.ErrorClass = policy.ErrClassTimeout
	f.attempts = []engine.AttemptView{pending, realFailure}
	events, err := m.Refresh(t.Context())
	if err != nil || len(events) != 1 {
		t.Fatalf("events: %+v, err %v", events, err)
	}
	if alert, ok := events[0].(EventReviewError); !ok || alert.AttemptID != "a2" || alert.Publish {
		t.Fatal(events)
	}
}
