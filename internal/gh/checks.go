package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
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

// GitHub reports a combined status of "pending" with an empty statuses array
// when no statuses exist, so state alone never decides.
func (c *Client) HeadChecks(ctx context.Context, owner, repo, sha string) (ChecksState, error) {
	runsPath := fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	var runsPayload struct {
		CheckRuns []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"check_runs"`
	}
	status, _, data, err := c.doRaw(ctx, http.MethodGet, runsPath, nil, nil)
	if err != nil {
		return ChecksNone, err
	}
	if status < 200 || status >= 300 {
		return ChecksNone, parseAPIError(http.MethodGet, runsPath, status, nil, data, c.currentToken())
	}
	if err := json.Unmarshal(data, &runsPayload); err != nil {
		return ChecksNone, fmt.Errorf("decode check runs: %w", err)
	}

	if runsPayload.CheckRuns == nil {
		return ChecksNone, fmt.Errorf("decode check runs: missing check_runs")
	}

	pending := false
	any := false
	for _, run := range runsPayload.CheckRuns {
		any = true
		if run.Status == "" || (run.Status == "completed" && run.Conclusion == "") {
			return ChecksNone, fmt.Errorf("decode check runs: incomplete run")
		}
		if run.Status != "completed" {
			pending = true
			continue
		}
		switch run.Conclusion {
		case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
			// A definite failure wins even if commit statuses are inaccessible.
			return ChecksFailed, nil
		}
	}

	statusPath := fmt.Sprintf("/repos/%s/%s/commits/%s/status", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	var statusPayload struct {
		Statuses []struct {
			State string `json:"state"`
		} `json:"statuses"`
	}
	status, _, data, err = c.doRaw(ctx, http.MethodGet, statusPath, nil, nil)
	if err != nil {
		return ChecksNone, err
	}
	if status < 200 || status >= 300 {
		return ChecksNone, parseAPIError(http.MethodGet, statusPath, status, nil, data, c.currentToken())
	}
	if err := json.Unmarshal(data, &statusPayload); err != nil {
		return ChecksNone, fmt.Errorf("decode commit status: %w", err)
	}

	if statusPayload.Statuses == nil {
		return ChecksNone, fmt.Errorf("decode commit status: missing statuses")
	}

	for _, st := range statusPayload.Statuses {
		any = true
		switch st.State {
		case "pending":
			pending = true
		case "failure", "error":
			return ChecksFailed, nil
		case "success":
		default:
			return ChecksNone, fmt.Errorf("decode commit status: missing or invalid state")
		}
	}
	if !any {
		return ChecksNone, nil
	}
	if pending {
		return ChecksPending, nil
	}
	return ChecksPassed, nil
}
