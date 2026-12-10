package providerurl

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
)

func IsLoopbackHost(host string) bool {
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

func Validate(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("base_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("invalid base_url")
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("invalid base_url: missing host")
	}
	if u.User != nil {
		return nil, errors.New("invalid base_url: embedded credentials are not allowed")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(trimmed, "?#") {
		return nil, errors.New("invalid base_url: query strings and fragments are not allowed")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u, nil
	case "http":
		if IsLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, errors.New("insecure base_url: non-loopback provider endpoints must use https")
	default:
		return nil, fmt.Errorf("unsupported base_url scheme %q: must be https (or http for loopback)", u.Scheme)
	}
}
