package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ReadFailureKind string

const (
	ReadServer     ReadFailureKind = "server"
	ReadRateLimit  ReadFailureKind = "rate_limit"
	ReadTransport  ReadFailureKind = "transport"
	ReadTimeout    ReadFailureKind = "timeout"
	ReadPermission ReadFailureKind = "permission"
	ReadCanceled   ReadFailureKind = "canceled"
	ReadOther      ReadFailureKind = "other"
)

// ReadFailure contains only safe scheduling metadata, never request or response text.
type ReadFailure struct {
	Operation string
	Kind      ReadFailureKind
	RetryAt   time.Time
}

type readError struct {
	failure ReadFailure
	cause   error
}

func (e *readError) Error() string {
	message := "GitHub " + e.failure.Operation + ": " + string(e.failure.Kind)
	var api *APIError
	if errors.As(e.cause, &api) {
		if e.failure.Kind == ReadCanceled {
			return fmt.Sprintf("%s (HTTP %d)", message, api.Status)
		}
		return api.Error()
	}
	return message
}

func (e *readError) Unwrap() error { return e.cause }

func ReadFailureOf(err error) (ReadFailure, bool) {
	var e *readError
	if errors.As(err, &e) {
		return e.failure, true
	}
	return ReadFailure{}, false
}

func readOperation(path string) string {
	if u, err := url.Parse(path); err == nil {
		path = u.EscapedPath()
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) >= 4 && parts[0] == "repos" && parts[3] == "pulls" {
		switch len(parts) {
		case 4:
			return "list_pulls"
		case 5:
			if parts[4] == "comments" {
				return "list_review_comments"
			}
			return "get_pr"
		}
	}
	switch path {
	case "/graphql":
		return "graphql"
	case "/user":
		return "current_user"
	case "/user/repos":
		return "list_repos"
	}
	return "get"
}

func classifyRead(parent context.Context, path string, err error) error {
	f := ReadFailure{Operation: readOperation(path), Kind: ReadOther}
	var api *APIError
	var network net.Error
	switch {
	case parent.Err() != nil || errors.Is(err, context.Canceled):
		f.Kind = ReadCanceled
		if cause := parent.Err(); cause != nil && !errors.Is(err, cause) {
			err = errors.Join(cause, err)
		}
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		f.Kind = ReadTimeout
	case errors.As(err, &api):
		if api.localReserve && api.retryAt.IsZero() {
			return err
		}
		f.RetryAt = api.RetryNotBefore(readTime(parent))
		switch {
		case api.RateLimited:
			f.Kind = ReadRateLimit
		case api.Status >= 500 && api.Status < 600:
			f.Kind = ReadServer
		case api.Status == http.StatusUnauthorized || api.Status == http.StatusForbidden:
			f.Kind = ReadPermission
		}
	case network != nil || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		f.Kind = ReadTransport
	default:
		return err
	}
	return &readError{failure: f, cause: err}
}

func retryDelay(text string, now time.Time) time.Duration {
	text = strings.TrimSpace(text)
	if seconds, err := strconv.ParseUint(text, 10, 64); err == nil && seconds <= math.MaxInt64/uint64(time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(text); err == nil && date.After(now) && date.Equal(now.Add(date.Sub(now))) {
		return date.Sub(now)
	}
	return 0
}

func quotaReset(text string) time.Time {
	seconds, err := strconv.ParseUint(strings.TrimSpace(text), 10, 64)
	if err != nil || seconds == 0 || seconds > 253402300799 { // Last Unix second in year 9999.
		return time.Time{}
	}
	return time.Unix(int64(seconds), 0)
}

// RetryNotBefore anchors Retry-After to the response time. Manually constructed
// errors have no response timestamp and use the caller's clock instead.
func (e *APIError) RetryNotBefore(now time.Time) time.Time {
	at := e.retryAt
	if at.IsZero() && e.RetryAfter > 0 {
		at = now.Add(e.RetryAfter)
	}
	if e.ResetAt.After(at) && e.ResetAt.Year() <= 9999 {
		at = e.ResetAt
	}
	if !at.After(now) {
		return time.Time{}
	}
	return at
}
