package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

const handoffPath = "/api/serve/handoff"
const stopPath = "/api/serve/stop"

type serviceHandoff struct {
	id    string
	begin func(context.Context, HandoffRequest) error
	stop  func(context.Context) error

	// A configuration save or manual post must finish before the successor
	// reopens state. Keep ordinary concurrent requests independent.
	writes   sync.RWMutex
	accepted atomic.Bool
	stopping bool
}

type HandoffRequest struct {
	ID       string      `json:"handoff_id"`
	Revision string      `json:"config_revision"`
	Identity gh.Identity `json:"identity"`
	Offer    string      `json:"offer"`
}

func (h *serviceHandoff) request(w http.ResponseWriter, r *http.Request) {
	var req HandoffRequest
	if !decode(w, r, &req) {
		return
	}
	if h.id == "" || req.ID != h.id {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "service instance changed"})
		return
	}
	busy := func() {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "waiting for a pending write", "code": "handoff_busy"})
	}
	if !h.writes.TryLock() {
		busy()
		return
	}
	defer h.writes.Unlock()
	stopping := r.URL.Path == stopPath
	if h.accepted.Load() && stopping != h.stopping {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "another service transition is already in progress"})
		return
	}
	if !h.accepted.Load() {
		if err := r.Context().Err(); err != nil {
			return
		}
		// Once submitted, keep the admission decision even if the client
		// disconnects while the engine actor is processing the request.
		ctx := context.WithoutCancel(r.Context())
		var err error
		if stopping {
			err = h.stop(ctx)
		} else {
			err = h.begin(ctx, req)
		}
		if errors.Is(err, engine.ErrHandoffBusy) {
			busy()
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		h.stopping = stopping
		h.accepted.Store(true)
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

// HandoffTarget returns an instance identifier, never a credential or an
// executable name. Only a matching, healthy daemon can be replaced.
func HandoffTarget(s Status) (string, error) {
	if s.HandoffID == "" {
		return "", errors.New("the running service does not support checkpoint restart; stop it once after its work finishes and start the updated service")
	}
	if s.APIVersion != APIVersion || s.FormatVersion != state.FormatVersion {
		return "", errors.New("checkpoint restart requires the same service API and state format")
	}
	if s.Readiness != DaemonReady {
		return "", fmt.Errorf("service is not ready for checkpoint restart (%s)", s.Readiness)
	}
	return s.HandoffID, nil
}

// RequestHandoff keeps using the original client, including across busy
// responses. It must never discover and stop a newer service.
func (c *Client) RequestHandoff(ctx context.Context, request HandoffRequest) error {
	return c.requestTransition(ctx, handoffPath, request)
}

func (c *Client) requestTransition(ctx context.Context, path string, request HandoffRequest) error {
	for {
		var ack struct {
			Accepted bool `json:"accepted"`
		}
		err := c.do(ctx, http.MethodPost, path, request, &ack)
		if err == nil {
			if !ack.Accepted {
				return errors.New("service did not acknowledge the request")
			}
			return nil
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Code != "handoff_busy" || apiErr.Status != http.StatusConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), apiErr)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (c *Client) StopService(ctx context.Context, status Status) error {
	if !status.CanStop || status.HandoffID == "" {
		return errors.New("this service cannot be stopped from the tray, use margo serve stop with an updated CLI")
	}
	if err := c.requestTransition(ctx, stopPath, HandoffRequest{ID: status.HandoffID}); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("stop accepted, still waiting for the service to exit: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
		current, err := c.Status(ctx)
		if isConnectionRefused(err) {
			return nil
		}
		if err != nil {
			continue
		}
		if current.HandoffID != status.HandoffID {
			return errors.New("service instance changed while waiting for shutdown")
		}
	}
}

// RestartService starts the replacement first. The detached process checks
// its own configuration and owns the rest of the handoff even if this CLI
// stops waiting. The running daemon never launches a client-supplied path.
func RestartService(ctx context.Context, exe string) (Status, error) {
	c, err := DiscoverContext(ctx)
	if err != nil {
		return Status{}, err
	}
	old, err := c.Status(ctx)
	if err != nil {
		return Status{}, err
	}
	target, err := HandoffTarget(old)
	if err != nil {
		return Status{}, err
	}
	cmd, err := startServiceProcess(exe, "--handoff="+target)
	if err != nil {
		return Status{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return waitReplacement(ctx, cmd.Process.Pid, target, done)
}

func waitReplacement(ctx context.Context, pid int, old string, done <-chan error) (Status, error) {
	for {
		if c, err := DiscoverContext(ctx); err == nil && c.pid == pid {
			s, err := c.Status(ctx)
			if err == nil && s.HandoffID != "" && s.HandoffID != old && s.Readiness != DaemonStarting {
				if _, err := HandoffTarget(s); err != nil {
					return Status{}, err
				}
				return s, nil
			}
		}
		select {
		case err := <-done:
			if err == nil {
				err = errors.New("replacement stopped before it became ready")
			}
			return Status{}, fmt.Errorf("checkpoint restart failed (%w); see serve.log", err)
		case <-ctx.Done():
			return Status{}, fmt.Errorf("stopped waiting for checkpoint restart (%w); check margo serve status", ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}
