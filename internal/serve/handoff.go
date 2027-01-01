package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type serviceClaim struct {
	*flock.Flock
	config   store.Config
	revision string
	github   *gh.Client
	login    string
}

func Stop(ctx context.Context) error {
	client, err := api.DiscoverContext(ctx)
	if errors.Is(err, api.ErrNotRunning) {
		return nil
	}
	if err != nil {
		return err
	}
	status, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if status.CanStop {
		if err := client.StopService(ctx, status); err != nil {
			return err
		}
		dir, err := store.StateDir()
		if err != nil {
			return err
		}
		owner := flock.New(filepath.Join(dir, "serve.lock"))
		if err := waitForOwner(ctx, owner, status.HandoffID); err != nil {
			return err
		}
		return owner.Unlock()
	}
	target, err := api.HandoffTarget(status)
	if err != nil {
		return err
	}
	dir, err := store.StateDir()
	if err != nil {
		return err
	}
	claim, err := claimService(ctx, dir, target, gh.NewClientFor)
	if err != nil {
		return err
	}
	return claim.Unlock()
}

// Keep opportunistic CLI and tray starts out of the gap between owners.
// The startup lock is held only until the normal lifetime lock is acquired.
// A failed candidate never asks a different instance to stop.
func claimService(ctx context.Context, dir, predecessor string, newGitHub func(context.Context, string) (*gh.Client, error)) (*serviceClaim, error) {
	start := flock.New(filepath.Join(dir, "serve.start.lock"))
	locked, err := start.TryLock()
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, ErrAlreadyRunning
	}
	defer func() { _ = start.Unlock() }()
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
		return &serviceClaim{Flock: owner, config: cfg, revision: rev}, nil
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
	candidate, err := newGitHub(requestCtx, cfg.GitHub.User)
	if err != nil {
		if cfg.GitHub.User != "" {
			return nil, errors.New("cannot verify configured GitHub account for checkpoint restart")
		}
		candidate = nil
	}
	identity, err := handoffIdentity(requestCtx, candidate, cfg.GitHub.User)
	if err != nil {
		return nil, err
	}
	req := api.HandoffRequest{ID: id, Revision: rev, Identity: identity}
	if err := offerHandoff(requestCtx, dir, req, client.RequestHandoff); err != nil {
		return nil, err
	}
	if err := waitForOwner(ctx, owner, id); err != nil {
		return nil, err
	}
	return &serviceClaim{Flock: owner, config: cfg, revision: rev, github: candidate, login: identity.Login}, nil
}

func handoffIdentity(ctx context.Context, client *gh.Client, expected string) (gh.Identity, error) {
	if client == nil && expected == "" {
		return gh.Identity{}, nil
	}
	if client != nil {
		if id := client.ViewerID(expected); expected != "" && id > 0 {
			return gh.Identity{ID: id, Login: expected}, nil
		}
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if viewer, err := client.CurrentIdentity(check); err == nil && viewer.ID > 0 && viewer.Login != "" && (expected == "" || strings.EqualFold(viewer.Login, expected)) {
			return viewer, nil
		}
	}
	return gh.Identity{}, errors.New("cannot verify active GitHub account for checkpoint restart")
}

const offerPrefix = "serve-handoff-"

// An atomic rename and a withdrawal race on the same private offer. This
// leaves a local receipt even if the HTTP response and status endpoint both
// disappear. A delayed request cannot retire a service after withdrawal.
func offerHandoff(ctx context.Context, dir string, req api.HandoffRequest, send func(context.Context, api.HandoffRequest) error) error {
	file, err := os.CreateTemp(dir, offerPrefix+"*")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	defer os.Remove(path + ".accepted")
	if err := file.Close(); err != nil {
		return err
	}
	req.Offer = strings.TrimPrefix(filepath.Base(path), offerPrefix)
	sendErr := send(ctx, req)
	if err := os.Remove(path); err == nil {
		if sendErr != nil {
			return sendErr
		}
		return errors.New("service did not consume the handoff offer")
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.Join(sendErr, err)
	}
	if _, err := os.Stat(path + ".accepted"); err != nil {
		return errors.Join(sendErr, err)
	}
	return nil
}

func acceptHandoff(dir, offer string) error {
	if offer == "" || len(offer) > 20 || strings.Trim(offer, "0123456789") != "" {
		return errors.New("invalid handoff offer")
	}
	path := filepath.Join(dir, offerPrefix+offer)
	if err := os.Rename(path, path+".accepted"); err != nil {
		return errors.New("handoff offer no longer pending")
	}
	return nil
}

// An accepted handoff can be draining for longer than the CLI waits.
// Keep the successor alive until the journal is closed.
// A legacy auto-start may not honor serve.start.lock, so also watch identity.
func waitForOwner(ctx context.Context, owner *flock.Flock, id string) error {
	nextCheck := time.Now().Add(500 * time.Millisecond)
	for {
		if err := ctx.Err(); err != nil {
			return err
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
				}
			}
			nextCheck = time.Now().Add(time.Second)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
