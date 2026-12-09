package llm

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/klarkxy/margo/internal/providerurl"
)

// ValidateBaseURL enforces HTTPS for non-loopback provider endpoints and
// rejects unsupported schemes, missing hosts, or embedded credentials.
func ValidateBaseURL(rawURL string) (*url.URL, error) {
	return providerurl.Validate(rawURL)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

var errRedirectBlocked = errors.New("redirect blocked")

type redirectPolicyError struct{ msg string }

func (e *redirectPolicyError) Error() string { return e.msg }
func (e *redirectPolicyError) Unwrap() error { return errRedirectBlocked }

func isTransientTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, errRedirectBlocked) {
		return false
	}
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	if errors.As(err, &unknownAuth) || errors.As(err, &certInvalid) || errors.As(err, &hostErr) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func checkRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= 10 {
		return &redirectPolicyError{msg: "stopped after 10 redirects"}
	}
	origin := via[0].URL
	if req.URL == nil || req.URL.Scheme == "" || req.URL.Hostname() == "" {
		return &redirectPolicyError{msg: "blocked redirect to invalid target URL"}
	}
	if strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return &redirectPolicyError{msg: fmt.Sprintf("blocked protocol downgrade redirect from %s to %s", origin.Scheme, req.URL.Scheme)}
	}
	if !strings.EqualFold(req.URL.Scheme, "https") && !providerurl.IsLoopbackHost(req.URL.Hostname()) {
		return &redirectPolicyError{msg: fmt.Sprintf("blocked insecure redirect to non-loopback host %s", req.URL.Host)}
	}
	if !sameOrigin(origin, req.URL) {
		return &redirectPolicyError{msg: fmt.Sprintf("blocked cross-origin redirect from %s://%s to %s://%s", origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host)}
	}
	return nil
}

func allowLocalMagpieEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MARGO_ALLOW_LOCAL_MAGPIE"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
