package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/klarkxy/margo/internal/finding"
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

func runDrafts(args []string) int {
	fs := flag.NewFlagSet("drafts", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{})); err != nil {
		return 2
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
			if err := writeJSON(draft); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		var drop map[string]bool
		if draft.PublishIntent != nil {
			fmt.Printf("Publication needs reconciliation: run margo post %s --yes\n", draft.ID)
			drop = map[string]bool{}
			for _, id := range draft.PublishIntent.Dropped {
				drop[id] = true
			}
		} else if draft.Posted != nil && len(draft.Posted.Dropped) > 0 {
			drop = map[string]bool{}
			for _, id := range draft.Posted.Dropped {
				drop[id] = true
			}
		}
		fmt.Print(runner.PreviewDraft(db, draft, drop))
		return 0
	}
	drafts, err := db.ListDrafts()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		if drafts == nil {
			drafts = []store.Draft{}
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
		if d.Posted != nil && d.Posted.HTMLURL != "" {
			posted = d.Posted.HTMLURL
		}
		status := d.Status
		if d.PublishIntent != nil {
			status = "reconciliation pending"
		}
		fmt.Fprintf(w, "%s\t%s/%s#%d\t%s\t%d/%d\t%s\t%s\t%s\n",
			d.ID, d.Owner, d.Repo, d.Number, shortDraftSHA(d.HeadSHA), len(d.Findings), postableFindings(d), status, d.CreatedAt.Format("2006-01-02 15:04"), posted)
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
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
	if err := fs.Parse(args); err != nil {
		return 2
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
