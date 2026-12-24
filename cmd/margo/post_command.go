package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
)

func parseDropIDs(text string) []string {
	return runner.ParseDropIDs(text)
}

func stdinIsTerminal(stdin io.Reader) bool {
	file, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func runPost(args []string) int {
	return runPostIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runPostIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dropFlag := fs.String("drop", "", "comma-separated finding ids to drop")
	yes := fs.Bool("yes", false, "post without interactive confirmation")
	reconcile := fs.Bool("reconcile", false, "reconcile an existing publish intent without posting")
	asJSON := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, map[string]bool{"drop": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: margo post <draft ID> [--reconcile | [--drop finding-id[,finding-id...]] [--yes]] [--json]")
		return 2
	}
	var drops []string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "drop" {
			drops = append([]string{}, parseDropIDs(*dropFlag)...)
		}
	})
	if *reconcile && (*yes || drops != nil) {
		fmt.Fprintln(stderr, "--reconcile cannot be combined with --yes or --drop")
		return 2
	}
	if *asJSON && !*yes && !*reconcile {
		fmt.Fprintln(stderr, "--json requires --yes or --reconcile")
		return 2
	}
	if !*yes && !*reconcile && !stdinIsTerminal(stdin) {
		fmt.Fprintln(stderr, "stdin is not a terminal; pass --yes to post")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, code := mustServiceClient(ctx, stderr)
	if client == nil {
		return code
	}
	draftID := fs.Arg(0)
	draft, _, err := client.Draft(ctx, draftID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	var intentID string
	if *reconcile {
		if draft.PublishIntent == nil {
			if draft.Posted != nil {
				fmt.Fprintf(stderr, "No publish intent to reconcile; review %d is already recorded. %s\n", draft.Posted.ReviewID, draft.Posted.HTMLURL)
			} else {
				fmt.Fprintln(stderr, "No publish intent to reconcile.")
			}
			return exitCode(runner.ErrRefused)
		}
		intentID = draft.PublishIntent.ID
	} else {
		if len(draft.RetryDrops) > 0 && *yes && drops == nil {
			fmt.Fprintln(stderr, "A rejected publish was cleared. Run margo post "+draftID+" to preview and confirm with the saved exclusions, or specify --drop explicitly with --yes for a fresh publish.")
			return exitCode(runner.ErrRefused)
		}
		_, preview, err := client.DraftPreview(ctx, draftID, drops)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitCode(err)
		}
		if !*asJSON {
			fmt.Fprint(stdout, preview)
		}
		if !*yes {
			if draft.Reply != nil {
				fmt.Fprintf(stdout, "\nReply to comment %d on %s/%s#%d? [y/N] ", draft.Reply.RootID, draft.Owner, draft.Repo, draft.Number)
			} else {
				fmt.Fprintf(stdout, "Post this review to %s/%s#%d? [y/N] ", draft.Owner, draft.Repo, draft.Number)
			}
			answer, readErr := bufio.NewReader(stdin).ReadString('\n')
			if readErr != nil && len(answer) == 0 {
				fmt.Fprintln(stdout, "Post aborted.")
				return exitCode(runner.ErrRefused)
			}
			answer = strings.ToLower(strings.TrimSpace(answer))
			if answer != "y" && answer != "yes" {
				fmt.Fprintln(stdout, "Post aborted.")
				return exitCode(runner.ErrRefused)
			}
		}
	}
	var result runner.PostResult
	if *reconcile {
		result, err = client.ReconcileDraft(ctx, draftID, intentID)
	} else {
		result, err = client.PostDraft(ctx, draftID, drops)
	}
	code = 0
	if err != nil {
		fmt.Fprintln(stderr, err)
		code = exitCode(err)
		if result.ReviewID == 0 {
			return code
		}
	} else if result.ReviewID == 0 && result.HTMLURL == "" && !*reconcile {
		code = exitCode(runner.ErrRefused)
	}
	for _, warning := range result.Warnings {
		fmt.Fprintln(stderr, "warning: "+warning)
	}
	if *asJSON {
		out := map[string]any{"review_id": result.ReviewID, "html_url": result.HTMLURL, "warnings": result.Warnings}
		if *reconcile || result.Reconciled {
			out["reconciled"] = result.Reconciled
		}
		data, err := json.Marshal(out)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return code
	}
	if draft.Reply != nil && result.HTMLURL != "" {
		fmt.Fprintln(stdout, "Reply:", result.HTMLURL)
	} else if result.ReviewID != 0 {
		if err != nil {
			fmt.Fprintf(stdout, "GitHub review %d: %s\n", result.ReviewID, result.HTMLURL)
		} else if result.Reconciled {
			fmt.Fprintf(stdout, "Reconciled review: %s\n", result.HTMLURL)
		} else {
			fmt.Fprintf(stdout, "Posted review: %s\n", result.HTMLURL)
		}
	} else if *reconcile {
		fmt.Fprintln(stdout, "Reconciliation finished; no review was sent.")
	}
	return code
}

var newGitHubClient = gh.NewClientFor
