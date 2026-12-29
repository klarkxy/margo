package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"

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
	plan, err := store.MigrateConfig(*apply, *rev)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *asJSON {
		if err := json.NewEncoder(stdout).Encode(plan); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	switch {
	case !plan.Present:
		fmt.Fprintln(stdout, "No configuration file. Nothing to migrate.")
	case plan.From == plan.To:
		fmt.Fprintf(stdout, "Already using config version %d. No change.\n", plan.To)
	default:
		fmt.Fprintf(stdout, "Legacy configuration -> version %d\nRevision %s\n", plan.To, plan.Revision)
		if plan.Model != "" {
			fmt.Fprintf(stdout, "Default model %q\n", plan.Model)
		}
		fmt.Fprintf(stdout, "Automatic posting enabled in any scope: %t\n", plan.AutoPost)
		fmt.Fprintf(stdout, "Effective rules: %d (including %d legacy fallbacks)\n", len(plan.Rules), plan.AddedRules)
		for i, rule := range plan.Rules {
			b, _ := json.Marshal(rule)
			fmt.Fprintf(stdout, "  %d. %s\n", i+1, b)
		}
		for _, repo := range plan.Excluded {
			fmt.Fprintf(stdout, "Excluded by legacy watch scope: %q\n", repo)
		}
		if plan.Applied {
			fmt.Fprintf(stdout, "Converted. Original file backed up at %s\n", plan.Backup)
		} else {
			fmt.Fprintf(stdout, "No file changed. Planned backup: %s\nApply with margo config migrate --apply --revision %s\n", plan.Backup, plan.Revision)
		}
	}
	return 0
}
