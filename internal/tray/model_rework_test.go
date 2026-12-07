package tray

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestTerminalJobFirstSeenAfterBaselineNotifies(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.jobs = []store.Job{{ID: 9, Repo: "o/r", Number: 7, Status: store.JobStatusDone, DraftID: "d1"}}
	f.drafts = []store.Draft{draft("d1")}
	events, err := m.Refresh(context.Background())
	if err != nil || len(events) != 1 {
		t.Fatalf("done events %#v %v", events, err)
	}
	if _, ok := events[0].(EventDraftReady); !ok {
		t.Fatalf("event %#v", events[0])
	}

	m = NewModel(f)
	f.jobs = nil
	_, _ = m.Refresh(context.Background())
	f.jobs = []store.Job{{ID: 10, Repo: "o/r", Number: 7, Status: store.JobStatusError, Error: "boom"}}
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("error events %#v", events)
	}
	if _, ok := events[0].(EventJobError); !ok {
		t.Fatalf("event %#v", events[0])
	}
}

func TestRetryClearsNotificationDedupe(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}, jobs: []store.Job{{ID: 1, Repo: "o/r", Number: 7, Status: store.JobStatusRunning}}}
	m := NewModel(f)
	_, _ = m.Refresh(context.Background())
	f.jobs[0].Status = store.JobStatusError
	f.jobs[0].Error = "first"
	events, _ := m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("first error %#v", events)
	}
	f.jobs[0].Status = store.JobStatusQueued
	_, _ = m.Refresh(context.Background())
	f.jobs[0].Status = store.JobStatusDone
	f.jobs[0].DraftID = "d1"
	f.drafts = []store.Draft{draft("d1")}
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("ready after retry %#v", events)
	}
	if _, ok := events[0].(EventDraftReady); !ok {
		t.Fatalf("ready event %#v", events[0])
	}

	f.jobs[0].Status = store.JobStatusRunning
	_, _ = m.Refresh(context.Background())
	f.jobs[0].Status = store.JobStatusError
	f.jobs[0].Error = "second"
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("second error %#v", events)
	}
	if got := events[0].(EventJobError).Error; got != "second" {
		t.Fatalf("second error event %#v", events[0])
	}
}

func TestActionErrorSurvivesRefreshAndConfirmStaysOpen(t *testing.T) {
	d := draft("d1")
	f := &fakeClient{status: api.Status{Language: "zh"}, drafts: []store.Draft{d}, postErr: errors.New("stale")}
	m := NewModel(f)
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err == nil {
		t.Fatal("expected post error")
	}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.ActionError() == nil || m.ActionError().Error() != "stale" {
		t.Fatalf("action error %v", m.ActionError())
	}
	if confirm := m.publishState(); confirm == nil || confirm.draftID != "d1" {
		t.Fatalf("confirm state %+v", confirm)
	}
	f.postErr = nil
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err != nil {
		t.Fatal(err)
	}
	if m.ActionError() != nil {
		t.Fatalf("action error not cleared %v", m.ActionError())
	}
}

func TestOldErrorOutOfScopeAndQueuedBadge(t *testing.T) {
	old := time.Now().Add(-8 * 24 * time.Hour)
	f := &fakeClient{status: api.Status{Language: "zh"}, jobs: []store.Job{{ID: 1, Repo: "old/repo", Number: 1, Status: store.JobStatusError, FinishedAt: &old}}}
	m := NewModel(f)
	_, _ = m.Refresh(context.Background())
	if len(m.Groups()) != 0 || m.TrayState() == StateError {
		t.Fatalf("old error groups %#v state %v", m.Groups(), m.TrayState())
	}
	f.jobs = []store.Job{{ID: 2, Repo: "o/r", Number: 7, Status: store.JobStatusQueued}}
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	if m.TrayState() != StateBusy {
		t.Fatalf("queued state %v", m.TrayState())
	}
	groups := m.Groups()
	if len(groups) != 1 || groups[0].Items[0].Badge != BadgeQueued {
		t.Fatalf("queued groups %#v", groups)
	}
	if tip := m.Tooltip(); !bytes.Contains([]byte(tip), []byte("1 排队中")) {
		t.Fatalf("tooltip %q", tip)
	}
}

func TestIconLightDarkHatSameDot(t *testing.T) {
	light, err := png.Decode(bytes.NewReader(StatusIcon(StateError, false)))
	if err != nil {
		t.Fatal(err)
	}
	dark, err := png.Decode(bytes.NewReader(StatusIcon(StateError, true)))
	if err != nil {
		t.Fatal(err)
	}
	lr, lg, lb, _ := light.At(15, 10).RGBA()
	dr, dg, db, _ := dark.At(15, 10).RGBA()
	if lr == dr && lg == dg && lb == db {
		t.Fatal("hat color does not follow dark mode")
	}
	lr, lg, lb, _ = light.At(25, 25).RGBA()
	dr, dg, db, _ = dark.At(25, 25).RGBA()
	if lr != dr || lg != dg || lb != db {
		t.Fatal("status dot color changed")
	}
}

func TestPostWarningsBoundToPRAndClearedByNewPreview(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}, drafts: []store.Draft{draft("d1"), draft("d2")}}
	m := NewModel(f)
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err != nil {
		t.Fatal(err)
	}
	if got := m.WarningsForPR("o/r", 7); len(got) != 1 || got[0] != "warn" {
		t.Fatalf("warnings %#v", got)
	}
	if got := m.WarningsForPR("o/r", 8); len(got) != 0 {
		t.Fatalf("wrong PR warnings %#v", got)
	}
	if err := m.PreparePublish(context.Background(), "d2"); err != nil {
		t.Fatal(err)
	}
	if got := m.WarningsForPR("o/r", 7); len(got) != 0 {
		t.Fatalf("warnings not cleared %#v", got)
	}
}
