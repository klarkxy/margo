package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// A request can outlive a service instance. Only a positively matched
// connection may be used to read the draft or handle an explicit interrupt.
type reviewWait struct {
	client      *api.Client
	receipt     engine.ReviewReceipt
	interrupted string
}

var reviewReconnectTimeout = time.Minute

var errHandoff = errors.New("review is moving to the replacement service")

func (w *reviewWait) read(ctx context.Context, c *api.Client) (engine.ReviewProgress, error) {
	p, err := readReview(ctx, c, &w.receipt)
	if err != nil || w.receipt.RequestID == "" || p.Attempt == nil {
		return p, err
	}
	a := p.Attempt
	// The predecessor may report a terminal interruption. After replay, the
	// pending request may instead show that same interruption as a retry.
	if a.Outcome == state.OutcomeInterrupted && a.ErrorClass == "handoff" {
		confirmed := w.client == nil || w.interrupted == a.ID
		w.interrupted = a.ID
		// Only the live actor can supply a checked target for the pending
		// request. Once confirmed, queue time belongs to the user's wait.
		if confirmed && p.State == "retry" && p.RequestID == w.receipt.RequestID &&
			strings.EqualFold(p.Account, w.receipt.Account) {
			// Target controls cancellation only. A valid adopted retry may be
			// temporarily non-cancellable while its PR is publishing.
			return p, nil
		}
		return engine.ReviewProgress{}, errHandoff
	}
	if a.ID == w.interrupted {
		return engine.ReviewProgress{}, engine.ErrRequestGone
	}
	return p, nil
}

func reviewConnectionLost(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var failure *api.Error
	if errors.As(err, &failure) {
		// Draining restarts reject requests with DaemonRestarting while a
		// read on a stopped actor can still return engine.ErrStopped.
		// DaemonStopping is terminal and must not trigger reconnection.
		return failure.Status == http.StatusServiceUnavailable && (failure.Code == api.DaemonRestarting || failure.Code == "identity_pending") ||
			failure.Status == http.StatusInternalServerError && failure.Message == engine.ErrStopped.Error()
	}
	var network net.Error
	return errors.Is(err, errHandoff) || errors.Is(err, api.ErrNotRunning) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network)
}

func discoverReviewService(ctx context.Context) (*api.Client, error) {
	c, err := api.DiscoverContext(ctx)
	if err != nil {
		return nil, err
	}
	status, err := c.Status(ctx)
	if err != nil {
		return nil, err
	}
	switch status.Readiness {
	case api.DaemonStarting, api.DaemonRestarting:
		return nil, errHandoff
	case api.DaemonReady, "":
		return c, nil
	default:
		return nil, fmt.Errorf("%s %q", helpText{
			"Cannot resume the review in service state",
			"当前服务状态无法继续审查",
			"次のサービス状態ではレビューを再開できません",
		}[cliHelpLanguage()], status.Readiness)
	}
}

// Discovery and the first matching progress read share one deadline.
// A readable serve.json or healthy status alone never confirms the request.
// Never spawn a daemon, resubmit, or fall back to a PR's latest attempt.
func (w *reviewWait) reconnect(parent context.Context) (engine.ReviewProgress, error) {
	w.client = nil
	ctx, cancel := context.WithTimeout(parent, reviewReconnectTimeout)
	defer cancel()
	for ctx.Err() == nil {
		c, err := discoverReviewService(ctx)
		if err == nil {
			var p engine.ReviewProgress
			p, err = w.read(ctx, c)
			if err == nil && ctx.Err() == nil {
				if p.Account == "" {
					return engine.ReviewProgress{}, engine.ErrRequestGone
				}
				w.client = c
				return p, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
		if !reviewConnectionLost(err) {
			return engine.ReviewProgress{}, err
		}
		select {
		case <-ctx.Done():
		case <-time.After(prPollInterval):
		}
	}
	if err := parent.Err(); err != nil {
		return engine.ReviewProgress{}, err
	}
	return engine.ReviewProgress{}, fmt.Errorf("%s margo jobs wait %s", helpText{
		"Could not confirm the review after service interruption. Check with",
		"服务中断后未能确认审查状态。请运行",
		"サービス中断後にレビューの状態を確認できませんでした。次のコマンドで確認してください。",
	}[cliHelpLanguage()], w.receipt.RequestID)
}

// A handoff can also fall between the final receipt and the draft GET.
// Revalidate the exact successful attempt before fetching its draft again.
func (w *reviewWait) Draft(ctx context.Context, id string) (store.Draft, string, error) {
	d, preview, err := w.client.Draft(ctx, id)
	if w.receipt.RequestID == "" || ctx.Err() != nil || !reviewConnectionLost(err) {
		return d, preview, err
	}
	p, err := w.reconnect(ctx)
	if err != nil {
		return store.Draft{}, "", err
	}
	if p.State != "finished" || p.Attempt.ID != w.receipt.AttemptID || p.Attempt.Outcome != state.OutcomeSucceeded || p.Attempt.DraftID != id {
		return store.Draft{}, "", engine.ErrRequestGone
	}
	return w.client.Draft(ctx, id)
}
