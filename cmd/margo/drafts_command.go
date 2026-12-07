package main

import (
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
	Posting       bool   `json:"posting"`
	DisplayStatus string `json:"display_status"`
}

func draftDisplayStatus(draft store.Draft) string {
	if draft.Posting {
		return "posting"
	}
	if draft.PublishIntent != nil {
		return "reconciliation pending"
	}
	return draft.Status
}

func draftJSONOutput(draft store.Draft) draftCommandJSON {
	return draftCommandJSON{Draft: draft, Posting: draft.Posting, DisplayStatus: draftDisplayStatus(draft)}
}

func runDrafts(args []string) int {
	if len(args) > 0 && args[0] == "preview" {
		return runDraftsPreview(args[1:], os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet("drafts", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	all := fs.Bool("all", false, "list every draft instead of the latest 200")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "usage: margo drafts [draft ID] [--json]")
		return 2
	}
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	if fs.NArg() == 1 {
		draft, err := db.LoadDraft(fs.Arg(0))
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
		if draft.Posting {
			fmt.Println("Publication is in progress (posting lease active).")
		} else if draft.PublishIntent != nil {
			fmt.Printf("Publication needs reconciliation: run margo post %s --reconcile\n", draft.ID)
		}
		preview, err := runner.PreviewDraft(db, draft, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		fmt.Print(preview)
		return 0
	}
	limit := 200
	if *all {
		limit = 0
	}
	drafts, err := db.ListDraftsLimit(limit)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		output := make([]draftCommandJSON, 0, len(drafts))
		for _, draft := range drafts {
			output = append(output, draftJSONOutput(draft))
		}
		if err := writeJSON(output); err != nil {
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
		if d.Posted != nil && d.Posted.HTMLURL != "" {
			posted = d.Posted.HTMLURL
		}
		fmt.Fprintf(w, "%s\t%s/%s#%d\t%s\t%d/%d\t%s\t%s\t%s\n",
			d.ID, d.Owner, d.Repo, d.Number, shortDraftSHA(d.HeadSHA), len(d.Findings), postableFindings(d), draftDisplayStatus(d), d.CreatedAt.Format("2006-01-02 15:04"), posted)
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
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	draft, err := db.LoadDraft(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	var drop map[string]bool
	var unknown []string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "drop" {
			drop, unknown = runner.ValidateDropIDs(draft, runner.ParseDropIDs(*dropFlag))
		}
	})
	if len(unknown) > 0 {
		fmt.Fprintf(stderr, "unknown drop ids: %s\n", strings.Join(unknown, ", "))
		return 2
	}
	review, err := runner.PreviewDraftReview(db, draft, drop)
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
		}{draft.Owner, draft.Repo, draft.Number, review.CommitID, review.Body, review.Comments}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stdout, "Target: %s/%s#%d (head %s)\n", draft.Owner, draft.Repo, draft.Number, review.CommitID)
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
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	if err := db.DiscardDraft(fs.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	fmt.Printf("Discarded draft: %s\n", fs.Arg(0))
	return 0
}
