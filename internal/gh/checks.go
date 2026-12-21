package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type ChecksState int

const (
	ChecksNone ChecksState = iota
	ChecksPending
	ChecksFailed
	ChecksPassed
)

func (s ChecksState) String() string {
	switch s {
	case ChecksPending:
		return "pending"
	case ChecksFailed:
		return "failed"
	case ChecksPassed:
		return "passed"
	}
	return "none"
}

type checksBudgetKey struct{}

type checksBudget struct {
	timeout time.Duration
	started func()
	ctx     context.Context
	cancel  context.CancelFunc
}

// WithChecksBudget starts a single deadline for all pages after the first
// scheduler and policy admission. Each HeadChecks call owns its own timer.
func WithChecksBudget(ctx context.Context, timeout time.Duration, started func()) context.Context {
	return context.WithValue(ctx, checksBudgetKey{}, checksBudget{timeout: timeout, started: started})
}

// GitHub reports a combined status of "pending" with an empty statuses array
// when no statuses exist, so state alone never decides.
func (c *Client) HeadChecks(ctx context.Context, owner, repo, sha string) (ChecksState, error) {
	base := fmt.Sprintf("/repos/%s/%s/commits/%s/", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	budget, ok := ctx.Value(checksBudgetKey{}).(checksBudget)
	if ok {
		ctx = context.WithValue(ctx, checksBudgetKey{}, &budget)
		defer func() {
			if budget.cancel != nil {
				budget.cancel()
			}
		}()
	}
	state := ChecksNone
	for _, endpoint := range []string{"check-runs", "status"} {
		received, expected := 0, 0
		for page := 1; ; page++ {
			if page > 20 {
				return ChecksNone, fmt.Errorf("too many %s pages", endpoint)
			}
			path := base + endpoint + "?per_page=100"
			if page > 1 {
				path += "&page=" + strconv.Itoa(page)
			}
			if budget.ctx != nil {
				ctx = budget.ctx
			}
			status, header, data, err := c.doRaw(ctx, http.MethodGet, path, nil, nil)
			if err != nil {
				return ChecksNone, err
			}
			if status != http.StatusOK {
				return ChecksNone, parseAPIError(http.MethodGet, path, status, header, data, c.currentToken())
			}
			var payload checksPage
			if err := json.Unmarshal(data, &payload); err != nil {
				return ChecksNone, fmt.Errorf("decode %s: %w", endpoint, err)
			}
			count, result, err := payload.evaluate(endpoint)
			if err != nil {
				return ChecksNone, err
			}
			// An explicit failure wins even if later pages are unavailable.
			if result == ChecksFailed {
				return ChecksFailed, nil
			}
			if result == ChecksPending || state == ChecksNone {
				state = result
			}
			received += count
			if payload.TotalCount != nil {
				if *payload.TotalCount < 0 {
					return ChecksNone, fmt.Errorf("invalid %s total_count", endpoint)
				}
				expected = max(expected, *payload.TotalCount)
			}
			next := linkNext(header)
			if next == "" {
				if received < expected {
					return ChecksNone, fmt.Errorf("incomplete %s result", endpoint)
				}
				break
			}
			// Reconstruct the next page on the original endpoint. Do not forward
			// credentials to an arbitrary URL from a Link header.
			u, err := url.Parse(next)
			if err != nil || u.Query().Get("page") != strconv.Itoa(page+1) || count == 0 {
				return ChecksNone, fmt.Errorf("invalid %s next page", endpoint)
			}
		}
	}
	return state, nil
}

type checksPage struct {
	TotalCount *int `json:"total_count"`
	CheckRuns  []struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	} `json:"check_runs"`
	Statuses []struct {
		State string `json:"state"`
	} `json:"statuses"`
}

func (p *checksPage) evaluate(endpoint string) (int, ChecksState, error) {
	result := ChecksPassed
	if endpoint == "check-runs" {
		if p.CheckRuns == nil {
			return 0, ChecksNone, fmt.Errorf("decode check runs: missing check_runs")
		}
		if len(p.CheckRuns) == 0 {
			return 0, ChecksNone, nil
		}
		for _, run := range p.CheckRuns {
			switch run.Status {
			case "queued", "requested", "waiting", "pending", "in_progress":
				result = ChecksPending
			case "completed":
				switch run.Conclusion {
				case "success", "skipped", "neutral":
				case "failure", "timed_out", "cancelled", "action_required", "startup_failure", "stale":
					return 0, ChecksFailed, nil
				default:
					return 0, ChecksNone, fmt.Errorf("decode check runs: missing or invalid conclusion")
				}
			default:
				return 0, ChecksNone, fmt.Errorf("decode check runs: missing or invalid status")
			}
		}
		return len(p.CheckRuns), result, nil
	}
	if p.Statuses == nil {
		return 0, ChecksNone, fmt.Errorf("decode commit status: missing statuses")
	}
	if len(p.Statuses) == 0 {
		return 0, ChecksNone, nil
	}
	for _, st := range p.Statuses {
		switch st.State {
		case "pending":
			result = ChecksPending
		case "failure", "error":
			return 0, ChecksFailed, nil
		case "success":
		default:
			return 0, ChecksNone, fmt.Errorf("decode commit status: missing or invalid state")
		}
	}
	return len(p.Statuses), result, nil
}
