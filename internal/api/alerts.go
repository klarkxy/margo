package api

import (
	"context"
	"time"
)

// Alert is a localizable problem on the same service snapshot as Status.
// Client-only conditions (offline, protocol mismatch) are added by the UI.
type Alert struct {
	Code  string     `json:"code"`
	Count int        `json:"count,omitempty"`
	Until *time.Time `json:"until,omitempty"`
}

func ServiceAlerts(st Status, now time.Time) []Alert {
	var alerts []Alert
	readiness := st.Readiness
	if st.Health != nil && st.Health.Readiness != "" {
		readiness = st.Health.Readiness
	}
	switch readiness {
	case DaemonRecoveryFailed:
		alerts = append(alerts, Alert{Code: "recovery_failed"})
	case DaemonStarting:
		alerts = append(alerts, Alert{Code: "starting"})
	}
	if st.Health != nil && st.Health.PollSummary != nil {
		ps := st.Health.PollSummary
		if ps.RateLimited {
			alerts = append(alerts, Alert{Code: "rate_limited", Until: ps.RateLimitResetAt})
		} else if n := ps.FailedOwners + ps.FailedRepos; n > 0 {
			alerts = append(alerts, Alert{Code: "scan_failed", Count: n})
		} else if ps.FailureKind != "" {
			// Identity and deadline failures can happen before any repository
			// has been enumerated. A zero failure count is then inconclusive.
			code := "poll_failed"
			switch ps.FailureKind {
			case "identity", "timeout":
				code = "poll_" + ps.FailureKind
			}
			alerts = append(alerts, Alert{Code: code})
		}
	}
	if st.BreakerOpenUntil != nil && st.BreakerOpenUntil.After(now) {
		alerts = append(alerts, Alert{Code: "breaker_open", Until: st.BreakerOpenUntil})
	}
	w := st.Watch
	switch {
	case w.DayTokenLimit > 0 && w.DayTokens >= w.DayTokenLimit:
		alerts = append(alerts, Alert{Code: "tokens"})
	case w.DayLimit > 0 && w.Day >= w.DayLimit:
		alerts = append(alerts, Alert{Code: "dayQuota"})
	case w.HourLimit > 0 && w.Hour >= w.HourLimit:
		alerts = append(alerts, Alert{Code: "hourQuota"})
	}
	return alerts
}

func (c *Client) Alerts(ctx context.Context) ([]Alert, error) {
	var res struct {
		Alerts []Alert `json:"alerts"`
	}
	err := c.do(ctx, "GET", "/api/alerts", nil, &res)
	return res.Alerts, err
}
