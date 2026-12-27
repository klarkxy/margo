package gh

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

var ErrReadHeld = errors.New("GitHub read waiting for permission")

// ReadBinding keeps a confirmed operation on the same client and credential
// from scheduling through its last GitHub read. It is never persisted.
type ReadBinding struct {
	client *Client
	life   context.Context // Retired when the client or its credential changes.
	login  string
}

type readBindingKey struct{}

func (c *Client) PinReads(login string) *ReadBinding {
	b := &ReadBinding{client: c, login: login}
	if c != nil {
		b.life = c.readLifetime(c.currentToken())
	}
	return b
}

func (b *ReadBinding) Bind(ctx context.Context, c *Client, login string) (context.Context, error) {
	if c == nil || b.client != c || !strings.EqualFold(b.login, login) ||
		c.User != "" && !strings.EqualFold(c.User, b.login) || b.life.Err() != nil {
		return ctx, ErrReadHeld
	}
	return context.WithValue(ctx, readBindingKey{}, b), nil
}

type readAdmissionKey struct{}
type readAdmission func(ctx context.Context, host, identity, repo, operation string) (record func(error), err error)

// WithReadAdmission runs fn after scheduling each read. An admitted read's
// recorder receives the classified error or nil once. Denied reads skip HTTP.
func WithReadAdmission(ctx context.Context, fn func(ctx context.Context, host, identity, repo, operation string) (record func(error), err error)) context.Context {
	return context.WithValue(ctx, readAdmissionKey{}, readAdmission(fn))
}

// ReadIdentity returns the scheduler host and opaque identity for preflight.
func (c *Client) ReadIdentity() (host, identity string) {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return "", ""
	}
	host = strings.ToLower(u.Host)
	return host, c.Scheduler.identity(host, c.User, c.currentToken())
}

// ReadBlockedUntil exposes known quota resets without joining a scheduler queue.
func (c *Client) ReadBlockedUntil(resource string) time.Time {
	s := c.Scheduler
	if s == nil {
		return time.Time{}
	}
	host, id := c.ReadIdentity()
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.groups[readKey{host, id}]; g != nil {
		return g.blockedUntil(resource)
	}
	return time.Time{}
}

func readRepo(path string, body []byte) string {
	path, _, _ = strings.Cut(path, "?")
	if path == "/graphql" {
		var payload struct{ Variables struct{ Owner, Name string } }
		if json.Unmarshal(body, &payload) == nil && payload.Variables.Owner != "" && payload.Variables.Name != "" {
			return strings.ToLower(payload.Variables.Owner + "/" + payload.Variables.Name)
		}
	}
	if rest, ok := strings.CutPrefix(path, "/repos/"); ok {
		owner, rest, _ := strings.Cut(rest, "/")
		name, _, _ := strings.Cut(rest, "/")
		if owner != "" && name != "" {
			return strings.ToLower(owner + "/" + name)
		}
	}
	return ""
}
