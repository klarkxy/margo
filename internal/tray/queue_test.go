package tray

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestQueueJobDetail(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	notBefore := now.Add(time.Minute)
	cutoff := now.Add(-2 * time.Minute)
	expired := cutoff.Add(-time.Millisecond)

	for _, tc := range []struct {
		name    string
		job     store.Job
		want    string
		unknown bool
	}{
		{
			name: "retry",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued, Attempts: 2, NotBefore: &notBefore},
			want: "Attempts: 2 · Not before: 2030-01-02 03:05:05",
		},
		{
			name: "debounced watch",
			job:  store.Job{Kind: store.JobKindWatch, Status: store.JobStatusQueued, NotBefore: &notBefore},
			want: "Attempts: 0 · Not before: 2030-01-02 03:05:05",
		},
		{
			name: "no persisted delay",
			job:  store.Job{Kind: store.JobKindQueued, Status: store.JobStatusQueued},
			want: "Attempts: 0",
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
