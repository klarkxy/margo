package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func postableFindings(d store.Draft) int {
	count := 0
	for _, f := range d.Findings {
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			count++
		}
	}
	return count
}

func writeJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

type draftCommandJSON struct {
	store.Draft
	DisplayStatus string `json:"display_status"`
}

func draftDisplayStatus(draft store.Draft) string {
	if draft.PublishIntent != nil {
		return "reconciliation pending"
	}
	return draft.Status
}

func summaryDisplayStatus(d store.DraftSummary) string {
	if d.HasPublishIntent {
		return "reconciliation pending"
	}
	return d.Status
}

func draftJSONOutput(draft store.Draft) draftCommandJSON {
	return draftCommandJSON{Draft: draft, DisplayStatus: draftDisplayStatus(draft)}
}

func runDrafts(args []string) int {
	if len(args) > 0 && args[0] == "preview" {
		return runDraftsPreview(args[1:], os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet("drafts", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	all := fs.Bool("all", false, "page through all drafts")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "usage: margo drafts [draft ID] [--json] [--all]")
		return 2
	}
	ctx := context.Background()
	client, code := mustServiceClient(ctx, os.Stderr)
	if client == nil {
		return code
	}
	if fs.NArg() == 1 {
		draft, _, err := client.Draft(ctx, fs.Arg(0))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		if *asJSON {
			if err := writeJSON(draftJSONOutput(draft)); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		if draft.PublishIntent != nil {
			fmt.Printf("Publication needs reconciliation: run margo post %s --reconcile\n", draft.ID)
		}
		_, preview, err := client.DraftPreview(ctx, fs.Arg(0), nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		fmt.Print(preview)
		return 0
	}
	drafts, err := client.DraftsPaged(ctx, 200, "")
	if err == nil && *all && len(drafts) == 200 {
		for len(drafts) > 0 {
			last := drafts[len(drafts)-1]
			before := fmt.Sprintf("%d:%s", last.CreatedAt.UnixMilli(), last.ID)
			page, pageErr := client.DraftsPaged(ctx, 200, before)
			if pageErr != nil {
				err = pageErr
				break
			}
			if len(page) == 0 {
				break
			}
			drafts = append(drafts, page...)
			if len(page) < 200 {
				break
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		if drafts == nil {
			drafts = []store.DraftSummary{}
		}
		if err := writeJSON(drafts); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(drafts) == 0 {
		fmt.Println("No drafts.")
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPR\tHEAD\tFINDINGS\tSTATUS\tCREATED\tPOSTED")
	for _, d := range drafts {
		posted := "-"
		if d.PostedHTMLURL != "" {
			posted = d.PostedHTMLURL
		}
		findings := 0
		for _, n := range d.FindingCounts {
			findings += n
		}
		fmt.Fprintf(w, "%s\t%s/%s#%d\t%s\t%d\t%s\t%s\t%s\n",
			d.ID, d.Owner, d.Repo, d.Number, shortDraftSHA(d.HeadSHA), findings, summaryDisplayStatus(d), d.CreatedAt.Local().Format("2006-01-02 15:04"), posted)
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runDraftsPreview(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("drafts preview", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dropFlag := fs.String("drop", "", "comma-separated finding ids to drop")
	asJSON := fs.Bool("json", false, "write JSON")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: margo drafts preview <draft ID> [--drop finding-id[,finding-id...]] [--json]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"drop": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	ctx := context.Background()
	client, code := mustServiceClient(ctx, stderr)
	if client == nil {
		return code
	}
	id := fs.Arg(0)
	draft, _, err := client.Draft(ctx, id)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	var drop []string
	var unknown []string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "drop" {
			drop = []string{}
			var dropSet map[string]bool
			dropSet, unknown = runner.ValidateDropIDs(draft, runner.ParseDropIDs(*dropFlag))
			for id := range dropSet {
				drop = append(drop, id)
			}
		}
	})
	if len(unknown) > 0 {
		fmt.Fprintf(stderr, "unknown drop ids: %s\n", strings.Join(unknown, ", "))
		return 2
	}
	review, err := client.DraftReview(ctx, id, drop)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	if *asJSON {
		out := struct {
			Owner    string             `json:"owner"`
			Repo     string             `json:"repo"`
			Number   int                `json:"number"`
			HeadSHA  string             `json:"head_sha"`
			Body     string             `json:"body"`
			Comments []gh.ReviewComment `json:"comments"`
		}{review.Owner, review.Repo, review.Number, review.HeadSHA, review.Body, review.Comments}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "Target: %s/%s#%d (head %s)\n", review.Owner, review.Repo, review.Number, review.HeadSHA)
	if draft.HTMLURL != "" {
		fmt.Fprintf(stdout, "URL: %s\n", draft.HTMLURL)
	}
	fmt.Fprintf(stdout, "\nReview body:\n\n%s\nInline comments:\n", review.Body)
	if len(review.Comments) == 0 {
		fmt.Fprintln(stdout, "\n(none)")
	}
	for _, comment := range review.Comments {
		start := comment.StartLine
		if start == 0 {
			start = comment.Line
		}
		fmt.Fprintf(stdout, "\n%s:%d-%d\n%s\n", comment.Path, start, comment.Line, comment.Body)
	}
	return 0
}

func shortDraftSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func runDiscard(args []string) int {
	fs := flag.NewFlagSet("discard", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo discard <draft ID>")
		return 2
	}
	ctx := context.Background()
	client, code := mustServiceClient(ctx, os.Stderr)
	if client == nil {
		return code
	}
	if err := client.DiscardDraft(ctx, fs.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	fmt.Printf("Discarded draft: %s\n", fs.Arg(0))
	return 0
}
