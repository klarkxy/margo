package tray

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestQueueJobDetail(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	notBefore := now.Add(time.Minute)
	_, localOffset := notBefore.Zone()
	notBefore = notBefore.In(time.FixedZone("non-local", localOffset+3600))
	cutoff := now.Add(-2 * time.Minute)
	expired := cutoff.Add(-time.Millisecond)

	for _, tc := range []struct {
		name    string
		job     store.Job
		want    string
		unknown bool
	}{
		{
			name: "first retry",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued, Attempts: 1, NotBefore: &notBefore},
			want: "Attempts: 1 · Not before: 2030-01-02 03:05:05",
		},
		{
			name: "retry",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued, Attempts: 2, NotBefore: &notBefore},
			want: "Attempts: 2 · Not before: 2030-01-02 03:05:05",
		},
		{
			name: "debounced watch",
			job:  store.Job{Kind: store.JobKindWatch, Status: store.JobStatusQueued, NotBefore: &notBefore},
			want: "Not before: 2030-01-02 03:05:05",
		},
		{
			name: "no persisted delay",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued},
		},
		{
			name: "running service job with old delay and heartbeat",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusRunning, NotBefore: &expired, HeartbeatAt: &expired},
		},
		{
			name: "direct at expiry cutoff",
			job:  store.Job{Kind: store.JobKindDirect, Status: store.JobStatusRunning, HeartbeatAt: &cutoff},
		},
		{
			name:    "expired direct heartbeat",
			job:     store.Job{Kind: store.JobKindDirect, Status: store.JobStatusRunning, HeartbeatAt: &expired},
			want:    "Direct job heartbeat expired; execution status unknown",
			unknown: true,
		},
		{
			name:    "missing direct heartbeat",
			job:     store.Job{Kind: store.JobKindDirect, Status: store.JobStatusRunning},
			want:    "Direct job heartbeat missing; execution status unknown",
			unknown: true,
		},
		{
			name: "terminal direct job",
			job:  store.Job{Kind: store.JobKindDirect, Status: store.JobStatusDone, HeartbeatAt: &expired},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, unknown := m.queueJobDetail(tc.job, now)
			if got != tc.want || unknown != tc.unknown {
				t.Errorf("queue detail = (%q, %v), want (%q, %v)", got, unknown, tc.want, tc.unknown)
			}
		})
	}
}

func TestJobRowDirectHeartbeat(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	fresh := time.Now()
	expired := fresh.Add(-3 * time.Minute)
	started := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	const expiredText = "Direct job heartbeat expired; execution status unknown"
	const missingText = "Direct job heartbeat missing; execution status unknown"
	for _, tc := range []struct {
		name      string
		heartbeat *time.Time
		warning   string
	}{
		{name: "expired", heartbeat: &expired, warning: expiredText},
		{name: "missing", warning: missingText},
		{name: "fresh", heartbeat: &fresh},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := store.Job{Kind: store.JobKindDirect, Status: store.JobStatusRunning, StartedAt: &started, HeartbeatAt: tc.heartbeat}
			view := ui.NewTester(func(c *ui.Context) { m.jobRow(c, job, true) }, 640, 120)
			_, spinner := view.AccessByRole(ui.RoleProgress, "")
			if want := tc.warning == ""; spinner != want {
				t.Errorf("spinner present = %v, want %v", spinner, want)
			}
			for _, text := range []string{expiredText, missingText} {
				if got, want := view.HasText(text), tc.warning == text; got != want {
					t.Errorf("%q present = %v, want %v", text, got, want)
				}
			}
			if !view.HasText("03:04:05") {
				t.Error("job row did not show its start time")
			}
		})
	}
}

func TestJobRowQueuedDetails(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	notBefore := time.Date(2030, 1, 2, 3, 4, 5, 0, time.Local)
	job := store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued, Attempts: 2, NotBefore: &notBefore}
	view := ui.NewTester(func(c *ui.Context) { m.jobRow(c, job, true) }, 640, 120)
	const want = "Attempts: 2 · Not before: 2030-01-02 03:04:05"
	if !view.HasText(want) {
		t.Errorf("job row did not show %q", want)
	}
}
