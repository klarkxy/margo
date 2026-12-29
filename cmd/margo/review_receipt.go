package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

const missingReceipt = "Review submitted, but this service returned no request or attempt ID. Upgrade margo serve to track queued reviews safely."

func printReceipt(r engine.ReviewReceipt, action string, asJSON bool) int {
	if r.RequestID == "" && r.AttemptID == "" {
		fmt.Fprintln(os.Stderr, missingReceipt)
	}
	if asJSON {
		return writeJobJSON(r, 0)
	}
	fmt.Printf("%s %s", action, r.PR)
	if r.AttemptID != "" {
		fmt.Printf(" (attempt %s)", r.AttemptID)
	}
	if r.Reused {
		fmt.Print(" (existing request)")
	}
	fmt.Println()
	if r.RequestID != "" {
		fmt.Printf("Track with margo jobs wait %s\n", r.RequestID)
	}
	return 0
}

func describeRequest(p engine.ReviewProgress) string {
	s := p.State
	if p.State == "queued" && !p.RequestedAt.IsZero() {
		s += " since " + p.RequestedAt.Local().Format(time.RFC3339)
	}
	if p.Reason != "" && p.State != "running" {
		s += " (" + string(p.Reason) + ")"
	}
	if !p.NextAt.IsZero() {
		s += " until " + p.NextAt.Local().Format(time.RFC3339)
	}
	return s
}

// A request may span multiple attempts. Bind an ID-only lookup to its first
// observed PR and account, including identity discovered after admission.
func readReview(ctx context.Context, client *api.Client, r *engine.ReviewReceipt) (engine.ReviewProgress, error) {
	if r.RequestID == "" {
		// Older services can only identify one exact attempt.
		a, err := client.Attempt(ctx, r.AttemptID)
		if err != nil {
			return engine.ReviewProgress{}, err
		}
		if a.ID != r.AttemptID || a.PR != r.PR.String() || a.Trigger != "manual" {
			return engine.ReviewProgress{}, engine.ErrRequestGone
		}
		p := engine.ReviewProgress{Attempt: &a, State: "running"}
		if !a.FinishedAt.IsZero() {
			p.State = "finished"
		}
		return p, nil
	}
	p, err := client.ReviewRequest(ctx, r.RequestID)
	if err != nil {
		return engine.ReviewProgress{}, err
	}
	if r.PR != (state.PRKey{}) && p.PR != r.PR || r.Account != "" && !strings.EqualFold(p.Account, r.Account) {
		return engine.ReviewProgress{}, engine.ErrRequestGone
	}
	r.PR, r.Account = p.PR, p.Account
	return p, nil
}

func (w *reviewWait) wait(ctx context.Context, progress func(string)) (engine.AttemptView, error) {
	var lastStage, lastID string
	failures := 0
	for {
		if err := ctx.Err(); err != nil {
			return engine.AttemptView{}, err
		}
		p, err := w.read(ctx, w.client)
		if ctx.Err() == nil && w.receipt.RequestID != "" && reviewConnectionLost(err) {
			progress(helpText{
				"Service interrupted. Reconnecting to the same review request.",
				"服务中断，正在重新连接以跟踪原审查请求。",
				"サービスが中断しました。同じレビューリクエストを追跡するため再接続しています。",
			}[cliHelpLanguage()])
			p, err = w.reconnect(ctx)
			if err != nil {
				return engine.AttemptView{}, err
			}
		}
		if ctx.Err() != nil {
			return engine.AttemptView{}, ctx.Err()
		}
		if err != nil {
			failures++
			if errors.Is(err, engine.ErrRequestGone) || isFatalPollError(err) || failures >= maxPRPollErrors {
				return engine.AttemptView{}, err
			}
		} else {
			failures = 0
			a := p.Attempt
			if p.State == "finished" {
				if _, ok := attemptTerminalExit(a.Outcome); !ok {
					return engine.AttemptView{}, fmt.Errorf("unknown review outcome %q", a.Outcome)
				}
				w.receipt.AttemptID = a.ID
				return *a, nil
			}
			stage := describeRequest(p)
			if a != nil {
				if a.ID != lastID {
					lastID, lastStage = a.ID, ""
				}
				if p.State == "retry" {
					stage = fmt.Sprintf("Attempt %s ended (%s), waiting for the next attempt. %s", a.ID, a.Outcome, stage)
				} else if a.Stage != "" {
					stage = a.Stage
				}
			}
			if stage != lastStage {
				progress(stage)
				lastStage = stage
			}
		}
		select {
		case <-ctx.Done():
			return engine.AttemptView{}, ctx.Err()
		case <-time.After(prPollInterval):
		}
	}
}

// A duplicate submission attaches as an observer. Never cancel an existing
// request or fall back to the unconditional PR endpoint.
func stopReview(client *api.Client, r engine.ReviewReceipt) {
	if client == nil || r.RequestID == "" || r.Reused {
		fmt.Fprintln(os.Stderr, "Stopped waiting. No cancellation sent.")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := readReview(ctx, client, &r)
	if err != nil || p.Target == nil {
		fmt.Fprintln(os.Stderr, "Stopped waiting. No matching cancellation target.")
		return
	}
	if err := client.CancelReviewTarget(ctx, r.PR.String(), *p.Target); err != nil {
		fmt.Fprintln(os.Stderr, "Cancellation unconfirmed:", err)
		return
	}
	fmt.Fprintln(os.Stderr, "Canceled review request.")
}
