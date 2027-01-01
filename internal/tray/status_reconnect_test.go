package tray

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
)

func TestStatusTimeoutReconnect(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	prev := a.snap
	client := &statusTimeoutClient{fakeClient: f, responses: []error{context.DeadlineExceeded, context.DeadlineExceeded, context.DeadlineExceeded}}
	a.client = client
	a.StartService = func() {}
	a.FinishServiceStart(errors.New("earlier attempt"), true)
	for range 2 {
		if events, err := a.Refresh(t.Context()); !errors.Is(err, context.DeadlineExceeded) || len(events) != 0 {
			t.Fatalf("timeout events=%v err=%v", events, err)
		}
		if err := a.runConnected(t.Context(), f.Pause); !errors.Is(err, context.DeadlineExceeded) || f.called("pause") {
			t.Fatal("stale menu allowed a write before the next frame")
		}
		a.drain()
		s := a.snap
		if s.Online || !s.accountPending || !s.PRsStale || s.accountEpoch == prev.accountEpoch ||
			s.AuthLoaded || s.ConfigLoaded || s.InventoryLoaded || s.LiveLoaded || s.MetricsLoaded ||
			len(s.Items)+len(s.Drafts)+len(s.PRs) != 0 {
			t.Fatal("disconnected snapshot retained account data or write access")
		}
		if s.lastStatusAt.IsZero() || s.lastStatusAt != prev.lastStatusAt {
			t.Fatal("timeout changed last successful status time")
		}
	}
	status, inbox := a.MenuStatus()
	if _, online := a.Paused(); online || status != a.T("service.reconnecting") || inbox != a.T("tray.inboxUnknown") || !strings.Contains(a.Tooltip(), status) {
		t.Fatalf("unexpected menu %q %q tooltip %q", status, inbox, a.Tooltip())
	}
	woke := false
	a.Wake = func() { woke = true }
	alerts := a.collectAlerts()
	if len(alerts) != 1 || alerts[0].action != a.T("common.retry") {
		t.Fatalf("alerts = %v", alerts)
	}
	alerts[0].run()
	if !woke {
		t.Fatal("retry did not wake poller")
	}
	tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText(a.T("pr.unavailable")) || !tt.HasText(a.T("alert.statusTimeout")) || tt.HasText(a.T("service.start")) {
		t.Fatalf("timeout UI = %q", tt.Texts())
	}
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	settleFrames(tt)
	if !a.snap.Online || a.snap.generation == prev.generation || !a.snap.AuthLoaded || len(a.snap.Items) == 0 || tt.HasText(a.T("pr.unavailable")) {
		t.Fatalf("did not recover: %q", tt.Texts())
	}
}

func TestFirstStatusTimeoutThenStopped(t *testing.T) {
	client := &statusTimeoutClient{fakeClient: sampleClient(), responses: []error{&api.Error{Status: 504}, api.ErrNotRunning}}
	a := NewApp(client)
	for _, reconnecting := range []bool{true, false} {
		_, err := a.Refresh(t.Context())
		a.drain()
		if err == nil || a.snap.reconnecting() != reconnecting || !a.snap.lastStatusAt.IsZero() {
			t.Fatalf("unexpected status after %v", err)
		}
		if alerts := a.collectAlerts(); len(alerts) != 1 || (alerts[0].action == a.T("service.start")) == reconnecting {
			t.Fatalf("unexpected actions after %v: %v", err, alerts)
		}
	}
}
