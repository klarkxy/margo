package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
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

var newGitHubClient = gh.NewClientFor

func postAccessGuard(ctx context.Context, github *gh.Client, configuredUser string) func(string, string) error {
	var local *gh.RepoAccess
	return func(owner, repo string) error {
		fullName := owner + "/" + repo
		if local == nil {
			var check *gh.AccessCheck
			statusCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			daemon, err := api.DiscoverContext(statusCtx)
			if err == nil {
				var status api.Status
				status, err = daemon.Status(statusCtx)
				snapshot, configErr := daemon.Config(statusCtx)
				if err == nil && configErr == nil && !snapshot.RestartRequired &&
					strings.EqualFold(strings.TrimSpace(configuredUser), snapshot.ActiveGitHubUser) {
					cancel()
					for _, access := range status.RepoAccess {
						if !strings.EqualFold(access.Repo, fullName) {
							continue
						}
						identityCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
						check = github.NewAccessCheck(identityCtx)
						cancel()
						if login := check.Reviewer(); login != "" && strings.EqualFold(access.Reviewer, login) {
							if access.Blocked {
								return blockedPostError(access)
							}
							return nil
						}
						break
					}
				}
			}
			cancel()
			probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if check == nil {
				check = github.NewAccessCheck(probeCtx)
			}
			access := check.Repo(probeCtx, owner, repo, time.Now(), true)
			cancel()
			local = &access
		}
		if local.Blocked {
			return blockedPostError(*local)
		}
		return nil
	}
}

func blockedPostError(access gh.RepoAccess) error {
	return fmt.Errorf("%w: review access for %s is blocked; check %s", runner.ErrRefused, access.Repo, access.SettingsURL)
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
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"drop": true})); err != nil {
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
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	draftID := fs.Arg(0)
	var intentID string
	if *reconcile {
		draft, err := db.LoadDraft(draftID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitCode(err)
		}
		if draft.PublishIntent == nil {
			if draft.Posted != nil {
				fmt.Fprintf(stderr, "No publish intent to reconcile; review %d is already recorded. %s\n", draft.Posted.ReviewID, draft.Posted.HTMLURL)
			} else {
				fmt.Fprintln(stderr, "No publish intent to reconcile.")
			}
			return exitCode(runner.ErrRefused)
		}
		intentID = draft.PublishIntent.ID
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := newGitHubClient(ctx, cfg.GitHub.User)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	aborted := false
	confirm := func(draft store.Draft, preview string) bool {
		if draft.RetryDrops != nil && *yes && drops == nil {
			fmt.Fprintln(stderr, "A rejected publish was cleared. Run margo post "+draftID+" to preview and confirm with the saved exclusions, or specify --drop explicitly with --yes for a fresh publish.")
			aborted = true
			return false
		}
		if !*asJSON {
			fmt.Fprint(stdout, preview)
		}
		if *yes {
			return true
		}
		fmt.Fprintf(stdout, "Post this review to %s/%s#%d? [y/N] ", draft.Owner, draft.Repo, draft.Number)
		answer, readErr := bufio.NewReader(stdin).ReadString('\n')
		if readErr != nil && len(answer) == 0 {
			fmt.Fprintln(stdout, "Post aborted.")
			aborted = true
			return false
		}
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "Post aborted.")
			aborted = true
			return false
		}
		return true
	}
	deps := runner.Deps{Config: cfg, Ledger: db, GitHub: client, Stderr: stderr}
	var result runner.PostResult
	if *reconcile {
		deps.RetryForbiddenPublishWrites = true
		result, err = runner.Reconcile(ctx, deps, draftID, intentID)
	} else {
		deps.CanWriteReview = postAccessGuard(ctx, client, cfg.GitHub.User)
		result, err = runner.Post(ctx, deps, draftID, drops, confirm)
	}
	code := 0
	if err != nil {
		if !(aborted && errors.Is(err, runner.ErrRefused)) {
			fmt.Fprintln(stderr, err)
		}
		code = exitCode(err)
		if result.ReviewID == 0 {
			return code
		}
	} else if result.ReviewID == 0 && !*reconcile {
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
	if result.ReviewID != 0 {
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
