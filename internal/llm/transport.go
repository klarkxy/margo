package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// ValidateBaseURL enforces HTTPS for non-loopback provider endpoints and
// rejects unsupported schemes, missing hosts, or embedded credentials.
func ValidateBaseURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("base_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid base_url %q: %w", rawURL, err)
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid base_url %q: missing host", rawURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("invalid base_url %q: embedded credentials are not allowed", rawURL)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return u, nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, fmt.Errorf("insecure base_url %q: non-loopback provider endpoints must use https", rawURL)
	default:
		return nil, fmt.Errorf("unsupported base_url scheme %q: must be https (or http for loopback)", u.Scheme)
	}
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

func checkRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	origin := via[0].URL
	if req.URL == nil || req.URL.Scheme == "" || req.URL.Hostname() == "" {
		return errors.New("blocked redirect to invalid target URL")
	}
	if strings.EqualFold(origin.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("blocked protocol downgrade redirect from %s to %s", origin.Scheme, req.URL.Scheme)
	}
	if !strings.EqualFold(req.URL.Scheme, "https") && !isLoopbackHost(req.URL.Hostname()) {
		return fmt.Errorf("blocked insecure redirect to non-loopback host %s", req.URL.Host)
	}
	if !sameOrigin(origin, req.URL) {
		return fmt.Errorf("blocked cross-origin redirect from %s://%s to %s://%s", origin.Scheme, origin.Host, req.URL.Scheme, req.URL.Host)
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
