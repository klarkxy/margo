package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

func runConfigMigrate(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("config migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	apply := fs.Bool("apply", false, "back up the current file and write the new format")
	rev := fs.String("revision", "", "require the revision shown by a previous preview")
	asJSON := fs.Bool("json", false, "json output")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	revisionSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "revision" {
			revisionSet = true
		}
	})
	if revisionSet && strings.TrimSpace(*rev) == "" {
		fmt.Fprintln(stderr, "invalid --revision: must not be empty")
		return 2
	}
	plan, err := store.MigrateConfig(*apply, *rev)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(plan); err != nil {
			if plan.Applied {
				fmt.Fprintf(stderr, "failed to write output (migration was already applied; backup at %s): %v\n", plan.Backup, err)
			} else {
				fmt.Fprintln(stderr, err)
			}
			return 1
		}
		return 0
	}
	var buf bytes.Buffer
	switch {
	case !plan.Present:
		fmt.Fprintln(&buf, "No configuration file. Nothing to migrate.")
	case plan.From == plan.To:
		fmt.Fprintf(&buf, "Already using config version %d. No change.\n", plan.To)
	default:
		fmt.Fprintf(&buf, "Legacy configuration -> version %d\nRevision %s\n", plan.To, plan.Revision)
		if plan.Model != "" {
			fmt.Fprintf(&buf, "Default model %q\n", plan.Model)
		}
		for _, change := range plan.ModelChanges {
			fmt.Fprintf(&buf, "Model reference %s: %q -> %q\n", change.Scope, change.From, change.To)
		}
		fmt.Fprintf(&buf, "Automatic posting enabled in any scope: %t\n", plan.AutoPost)
		fmt.Fprintf(&buf, "Effective rules: %d (including %d legacy fallbacks)\n", len(plan.Rules), plan.AddedRules)
		for i, rule := range plan.Rules {
			b, _ := json.Marshal(rule)
			fmt.Fprintf(&buf, "  %d. %s\n", i+1, b)
		}
		for _, repo := range plan.Excluded {
			fmt.Fprintf(&buf, "Excluded by legacy watch scope: %q\n", repo)
		}
		if plan.Applied {
			fmt.Fprintf(&buf, "Converted. Original file backed up at %s\n", plan.Backup)
		} else {
			fmt.Fprintf(&buf, "No file changed. Planned backup: %s\nApply with margo config migrate --apply --revision %s\n", plan.Backup, plan.Revision)
		}
	}
	if _, err := io.WriteString(stdout, buf.String()); err != nil {
		if plan.Applied {
			fmt.Fprintf(stderr, "failed to write output (migration was already applied; backup at %s): %v\n", plan.Backup, err)
		} else {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	return 0
}
