package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

func parseDropIDs(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(text, ",") {
		id := strings.TrimSpace(part)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func validateDropIDs(d store.Draft, drops []string) (map[string]bool, []string) {
	valid := map[string]bool{}
	for _, f := range d.Findings {
		valid[f.ID] = true
	}
	drop := map[string]bool{}
	var unknown []string
	for _, id := range drops {
		if !valid[id] {
			unknown = append(unknown, id)
			continue
		}
		drop[id] = true
	}
	return drop, unknown
}

func countPostableAfterDrops(d store.Draft, drop map[string]bool) int {
	count := 0
	for _, f := range d.Findings {
		if drop[f.ID] {
			continue
		}
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			count++
		}
	}
	return count
}

func stdinIsTerminal(stdin io.Reader) bool {
	file, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func postDraft(ctx context.Context, client *gh.Client, id string, drops []string, yes bool, stdin io.Reader, stdout, stderr io.Writer) int {
	draft, err := store.LoadDraft(id)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if draft.Posted != nil {
		if draft.Posted.HTMLURL != "" {
			fmt.Fprintf(stderr, "draft %s has already been posted: %s\n", id, draft.Posted.HTMLURL)
		} else {
			fmt.Fprintf(stderr, "draft %s has already been posted\n", id)
		}
		return 1
	}
	drop, unknown := validateDropIDs(draft, drops)
	if len(unknown) > 0 {
		fmt.Fprintf(stderr, "unknown drop ids: %s\n", strings.Join(unknown, ", "))
		return 2
	}
	if countPostableAfterDrops(draft, drop) == 0 {
		fmt.Fprintln(stderr, "nothing to post")
		return 1
	}
	pr, err := client.GetPR(ctx, draft.Owner, draft.Repo, draft.Number)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if pr.State != "open" {
		fmt.Fprintf(stderr, "PR %s/%s#%d is %s; only open PRs can be reviewed\n", draft.Owner, draft.Repo, draft.Number, pr.State)
		return 1
	}
	if !strings.EqualFold(pr.HeadSHA, draft.HeadSHA) {
		fmt.Fprintln(stderr, "draft is stale; run margo pr again")
		return 1
	}
	fmt.Fprint(stdout, sink.DraftPreview(draft, drop))
	if !yes {
		if !stdinIsTerminal(stdin) {
			fmt.Fprintln(stderr, "stdin is not a terminal; pass --yes to post")
			return 2
		}
		fmt.Fprintf(stdout, "Post this review to %s/%s#%d? [y/N] ", draft.Owner, draft.Repo, draft.Number)
		answer, readErr := bufio.NewReader(stdin).ReadString('\n')
		if readErr != nil && len(answer) == 0 {
			fmt.Fprintln(stdout, "Post aborted.")
			return 1
		}
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer != "y" && answer != "yes" {
			fmt.Fprintln(stdout, "Post aborted.")
			return 1
		}
	}
	body, comments, _, _ := sink.GitHubReview(draft, drop)
	result, err := client.CreateReview(ctx, draft.Owner, draft.Repo, draft.Number, gh.ReviewRequest{CommitID: draft.HeadSHA, Body: body, Comments: comments})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	draft.Posted = &store.PostRecord{
		ReviewID: result.ID,
		HTMLURL:  result.HTMLURL,
		PostedAt: time.Now(),
		Dropped:  append([]string(nil), drops...),
	}
	if err := store.SaveDraft(&draft); err != nil {
		fmt.Fprintf(stderr, "review was posted, but saving the draft record failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Posted review: %s\n", result.HTMLURL)
	return 0
}

func runPost(args []string) int {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dropFlag := fs.String("drop", "", "comma-separated finding ids to drop")
	yes := fs.Bool("yes", false, "post without interactive confirmation")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"drop": true})); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo post <draft ID> [--drop finding-id[,finding-id...]] [--yes]")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client, err := gh.NewClient(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return postDraft(ctx, client, fs.Arg(0), parseDropIDs(*dropFlag), *yes, os.Stdin, os.Stdout, os.Stderr)
}
