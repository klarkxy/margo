package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func checksServer(t *testing.T, runs, status string, statusCode int) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if statusCode != 0 {
			w.WriteHeader(statusCode)
			fmt.Fprint(w, `{"message":"forbidden"}`)
			return
		}
		switch r.URL.Path {
		case "/repos/o/r/commits/sha1/check-runs":
			fmt.Fprint(w, runs)
		case "/repos/o/r/commits/sha1/status":
			fmt.Fprint(w, status)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return &Client{BaseURL: server.URL, Token: "t", HTTP: server.Client()}
}

func TestHeadChecksAdmissionBudget(t *testing.T) {
	c := checksServer(t, `{"check_runs":[]}`, `{"statuses":[]}`, 0)
	var started time.Time
	var admissions int
	ctx := WithReadAdmission(context.Background(), func(ctx context.Context, _, _, _, _ string) (func(error), error) {
		admissions++
		deadline, ok := ctx.Deadline()
		if admissions == 1 {
			if ok || !started.IsZero() {
				t.Fatal("budget started before admission")
			}
		} else if !ok || started.IsZero() || deadline.After(started.Add(time.Minute)) || !deadline.After(started) {
			t.Fatalf("second read deadline %v, started %v", deadline, started)
		}
		return nil, nil
	})
	ctx = WithChecksBudget(ctx, time.Minute, func() {
		if !started.IsZero() {
			t.Fatal("budget restarted")
		}
		started = time.Now()
	})
	if _, err := c.HeadChecks(ctx, "o", "r", "sha1"); err != nil || admissions != 2 {
		t.Fatalf("admissions=%d err=%v", admissions, err)
	}
}

func TestHeadChecksStateMapping(t *testing.T) {
	empty := `{"total_count":0,"check_runs":[]}`
	cases := []struct {
		name         string
		runs, status string
		want         ChecksState
	}{
		{"none", empty, `{"state":"pending","statuses":[]}`, ChecksNone},
		{"run pending", `{"total_count":1,"check_runs":[{"status":"in_progress","conclusion":null}]}`, `{"state":"success","statuses":[]}`, ChecksPending},
		{"status pending", empty, `{"state":"pending","statuses":[{"state":"pending"}]}`, ChecksPending},
		{"run failed beats pending", `{"total_count":2,"check_runs":[{"status":"completed","conclusion":"failure"},{"status":"queued","conclusion":null}]}`, `{"state":"pending","statuses":[{"state":"pending"}]}`, ChecksFailed},
		{"status error failed", empty, `{"state":"error","statuses":[{"state":"error"}]}`, ChecksFailed},
		{"cancelled failed", `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"cancelled"}]}`, `{"state":"success","statuses":[]}`, ChecksFailed},
		{"timed out failed", `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"timed_out"}]}`, `{"state":"success","statuses":[]}`, ChecksFailed},
		{"passed", `{"total_count":2,"check_runs":[{"status":"completed","conclusion":"success"},{"status":"completed","conclusion":"skipped"}]}`, `{"state":"success","statuses":[{"state":"success"}]}`, ChecksPassed},
		{"neutral passed", `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"neutral"}]}`, `{"state":"success","statuses":[]}`, ChecksPassed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := checksServer(t, tc.runs, tc.status, 0)
			got, err := client.HeadChecks(context.Background(), "o", "r", "sha1")
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestHeadChecksUnreadableIsNotAnEmptyResult(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		client := checksServer(t, "", "", code)
		got, err := client.HeadChecks(context.Background(), "o", "r", "sha1")
		if err == nil || got != ChecksNone {
			t.Fatalf("HTTP %d: got %v err %v", code, got, err)
		}
	}
}

func TestHeadChecksBudgetExpiresBetweenReads(t *testing.T) {
	c := checksServer(t, `{"check_runs":[]}`, `{"statuses":[]}`, 0)
	now := time.Now()
	c.Scheduler = NewReadSchedulerWithClock(func() time.Time { return now }, func(time.Duration) <-chan time.Time { return nil })
	defer c.Scheduler.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	admissions := 0
	ctx = WithReadAdmission(ctx, func(context.Context, string, string, string, string) (func(error), error) {
		admissions++
		return nil, nil
	})
	_, err := c.HeadChecks(WithChecksBudget(ctx, 200*time.Millisecond, nil), "o", "r", "sha1")
	if admissions != 1 || !errors.Is(err, ErrReadHeld) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admissions=%d err=%v", admissions, err)
	}
}
