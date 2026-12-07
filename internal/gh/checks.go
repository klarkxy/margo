package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sync"
)

// ChecksState summarizes the CI status of one commit.
type ChecksState int

const (
	// ChecksNone means no check runs and no commit statuses exist (or they
	// cannot be read with the token in use).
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

var checksUnreadableLogged sync.Map

// HeadChecks combines the check runs and commit statuses of one commit.
// Failed takes precedence over Pending. GitHub reports a combined status of
// "pending" with an empty statuses array when no statuses exist, so state
// alone never decides. A 403 or 404 means the token cannot read checks for
// the repository; that is ChecksNone so missing scopes never block reviews.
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
	if status == http.StatusForbidden || status == http.StatusNotFound {
		key := owner + "/" + repo
		if _, loaded := checksUnreadableLogged.LoadOrStore(key, true); !loaded {
			log.Printf("cannot read checks for %s (HTTP %d); reviews will not wait for checks", key, status)
		}
		return ChecksNone, nil
	}
	if status < 200 || status >= 300 {
		return ChecksNone, parseAPIError(http.MethodGet, runsPath, status, nil, data, c.currentToken())
	}
	if err := json.Unmarshal(data, &runsPayload); err != nil {
		return ChecksNone, fmt.Errorf("decode check runs: %w", err)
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
	if status == http.StatusForbidden || status == http.StatusNotFound {
		key := owner + "/" + repo
		if _, loaded := checksUnreadableLogged.LoadOrStore(key, true); !loaded {
			log.Printf("cannot read checks for %s (HTTP %d); reviews will not wait for checks", key, status)
		}
		return ChecksNone, nil
	}
	if status < 200 || status >= 300 {
		return ChecksNone, parseAPIError(http.MethodGet, statusPath, status, nil, data, c.currentToken())
	}
	if err := json.Unmarshal(data, &statusPayload); err != nil {
		return ChecksNone, fmt.Errorf("decode commit status: %w", err)
	}

	pending := false
	failed := false
	any := false
	for _, run := range runsPayload.CheckRuns {
		any = true
		if run.Status != "completed" {
			pending = true
			continue
		}
		switch run.Conclusion {
		case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
			failed = true
		}
	}
	for _, st := range statusPayload.Statuses {
		any = true
		switch st.State {
		case "pending":
			pending = true
		case "failure", "error":
			failed = true
		}
	}
	if !any {
		return ChecksNone, nil
	}
	if failed {
		return ChecksFailed, nil
	}
	if pending {
		return ChecksPending, nil
	}
	return ChecksPassed, nil
}
