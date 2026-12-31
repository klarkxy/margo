package followup

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/gh"
)

var errRecheckAuthAborted = errors.New("recheck authorization lookup aborted")

type recheckAuthKey struct {
	baseRepo string
	authorID int64
	login    string
}

type recheckAuthCall struct {
	done    chan struct{}
	allowed bool
	err     error
}

// recheckAuthCache memoizes deterministic CanRecheck collaborator lookups for
// the lifetime of a single sync pass or verification call. Transient errors are
// never cached, and concurrent in-flight lookups for the same key share one
// GitHub request.
type recheckAuthCache struct {
	mu       sync.Mutex
	resolved map[recheckAuthKey]bool
	inflight map[recheckAuthKey]*recheckAuthCall
	onWait   func() // optional test hook called after attaching to an in-flight call
}

func (a *recheckAuthCache) canRecheck(ctx context.Context, c *gh.Client, pr gh.PR, reply gh.PullComment) (bool, error) {
	// Mirror local validation and PR-author short-circuit from gh.Client.CanRecheck
	// before consulting or populating the collaborator cache.
	login := reply.Author
	if reply.AuthorType != "User" || reply.AuthorID <= 0 || login == "" || strings.ContainsAny(login, " \t\r\n/\\.[]") {
		return false, nil
	}
	if reply.AuthorID == pr.AuthorID && strings.EqualFold(login, pr.Author) {
		return true, nil
	}
	owner, repo, ok := strings.Cut(pr.BaseRepo, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return false, nil
	}

	key := recheckAuthKey{
		baseRepo: strings.ToLower(pr.BaseRepo),
		authorID: reply.AuthorID,
		login:    strings.ToLower(login),
	}

	a.mu.Lock()
	if allowed, hit := a.resolved[key]; hit {
		a.mu.Unlock()
		return allowed, nil
	}
	if call, active := a.inflight[key]; active {
		onWait := a.onWait
		a.mu.Unlock()
		if onWait != nil {
			onWait()
		}
		select {
		case <-call.done:
			return call.allowed, call.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	call := &recheckAuthCall{done: make(chan struct{})}
	if a.inflight == nil {
		a.inflight = make(map[recheckAuthKey]*recheckAuthCall)
	}
	a.inflight[key] = call
	a.mu.Unlock()

	var (
		allowed   bool
		err       error
		completed bool
	)
	defer func() {
		a.mu.Lock()
		delete(a.inflight, key)
		if !completed {
			err = errRecheckAuthAborted
		} else if err == nil {
			if a.resolved == nil {
				a.resolved = make(map[recheckAuthKey]bool)
			}
			a.resolved[key] = allowed
		}
		call.allowed = allowed
		call.err = err
		close(call.done)
		a.mu.Unlock()
	}()

	allowed, err = c.CanRecheck(ctx, pr, reply)
	completed = true
	return allowed, err
}
