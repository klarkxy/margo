package serve

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type serviceClaim struct {
	*flock.Flock
	config   store.Config
	revision string
}

// Keep opportunistic CLI and tray starts out of the gap between owners.
// The startup lock is held only until the normal lifetime lock is acquired.
// A failed candidate never asks a different instance to stop.
func claimService(ctx context.Context, dir, predecessor string) (*serviceClaim, error) {
	start := flock.New(filepath.Join(dir, "serve.start.lock"))
	locked, err := start.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, ErrAlreadyRunning
	}
	defer start.Unlock()
	owner := flock.New(filepath.Join(dir, "serve.lock"))
	locked, err = owner.TryLock()
	if err != nil {
		return nil, err
	}
	if locked {
		if predecessor != "" {
			_ = owner.Unlock()
			return nil, errors.New("service stopped before checkpoint handoff")
		}
		cfg, rev, err := store.LoadConfigRevision()
		if err != nil {
			_ = owner.Unlock()
			return nil, fmt.Errorf("load startup config: %w", err)
		}
		return &serviceClaim{owner, cfg, rev}, nil
	}
	if predecessor == "" {
		return nil, ErrAlreadyRunning
	}
	requestCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client, err := api.DiscoverContext(requestCtx)
	if err != nil {
		return nil, err
	}
	status, err := client.Status(requestCtx)
	if err != nil {
		return nil, err
	}
	id, err := api.HandoffTarget(status)
	if err != nil {
		return nil, err
	}
	if id != predecessor {
		return nil, errors.New("service changed before checkpoint handoff")
	}
	// Retain the last validated configuration across the gap, just as a
	// running daemon does on a transient reload failure.
	cfg, rev, err := store.InspectConfigRevision()
	if err != nil {
		return nil, fmt.Errorf("check replacement configuration: %w", err)
	}
	requestErr := client.RequestHandoff(requestCtx, id, rev)
	var apiErr *api.Error
	if errors.As(requestErr, &apiErr) {
		return nil, requestErr
	}
	if err := waitForOwner(ctx, owner, id, requestErr); err != nil {
		return nil, err
	}
	return &serviceClaim{owner, cfg, rev}, nil
}

// A disconnect is ambiguous. An accepted handoff can be draining for longer
// than the CLI waits. Keep the successor alive until the journal is closed.
// A legacy auto-start may not honor serve.start.lock, so also watch identity.
func waitForOwner(ctx context.Context, owner *flock.Flock, id string, requestErr error) error {
	nextCheck := time.Now().Add(500 * time.Millisecond)
	for {
		if err := ctx.Err(); err != nil {
			return errors.Join(requestErr, err)
		}
		locked, err := owner.TryLock()
		if err != nil || locked {
			return err
		}
		if time.Now().After(nextCheck) {
			if c, err := api.DiscoverContext(ctx); err == nil {
				if s, err := c.Status(ctx); err == nil {
					if s.HandoffID != id {
						return errors.New("another service acquired the journal during checkpoint handoff")
					}
					if requestErr != nil && s.Readiness != api.DaemonRestarting {
						return requestErr
					}
				}
			}
			nextCheck = time.Now().Add(time.Second)
		}
		select {
		case <-ctx.Done():
			return errors.Join(requestErr, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
