package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

func parsePolicy(flagName, raw string) (*bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "default", "inherit":
		return nil, nil
	case "":
		if flagName == "auto-post" {
			return nil, nil
		} // Preserve repos set --auto-post=.
	case "true", "on":
		v := true
		return &v, nil
	case "false", "off":
		v := false
		return &v, nil
	}
	return nil, fmt.Errorf("invalid --%s %q (must be true, false, on, off, default, or inherit)", flagName, raw)
}

// Edit only explicit settings. EffectiveRepo would pin inherited values.
func ownerFields(o store.OwnerConfig) store.RepoConfig {
	return store.RepoConfig{Name: o.Name, Model: o.Model, Effort: o.Effort, Intensity: o.Intensity,
		Plan: o.Plan, Timeout: o.Timeout, IdleTimeout: o.IdleTimeout, Language: o.Language,
		MaxLines: o.MaxLines, InlineMinSeverity: o.InlineMinSeverity, TokensPerDay: o.TokensPerDay,
		AutoPost: o.AutoPost, AutoReview: o.AutoReview, GeneratedGlobs: o.GeneratedGlobs}
}

func setOwnerFields(o *store.OwnerConfig, r store.RepoConfig) {
	o.Model, o.Effort, o.Intensity = r.Model, r.Effort, r.Intensity
	o.Plan, o.Timeout, o.IdleTimeout, o.Language = r.Plan, r.Timeout, r.IdleTimeout, r.Language
	o.MaxLines, o.InlineMinSeverity, o.TokensPerDay = r.MaxLines, r.InlineMinSeverity, r.TokensPerDay
	o.AutoPost, o.AutoReview = r.AutoPost, r.AutoReview
}

func runOwnersIO(args []string, stdout, stderr io.Writer) int {
	action := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	switch action {
	case "ls":
		action = "list"
	case "list", "clear":
	case "set":
		return runScopedSet("owners", args, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown owners subcommand %q\nusage: margo owners [list|set|clear]\n", action)
		return 2
	}
	fs := flag.NewFlagSet("owners "+action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var asJSON bool
	if action == "list" {
		fs.BoolVar(&asJSON, "json", false, "write JSON")
	}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if action == "list" && fs.NArg() != 0 || action == "clear" && (fs.NArg() != 1 || !store.ValidOwner(strings.TrimSpace(fs.Arg(0)))) {
		fmt.Fprintf(stderr, "usage: margo %s %s\n", fs.Name(), helpPages[fs.Name()].args)
		return 2
	}
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if action == "clear" {
		name := strings.TrimSpace(fs.Arg(0))
		owner := store.FindOwner(cfg, name)
		if owner == nil {
			fmt.Fprintf(stderr, "owner %q is not configured or is ambiguous\n", name)
			return 2
		}
		cfg.Owners = slices.DeleteFunc(cfg.Owners, func(o store.OwnerConfig) bool { return strings.EqualFold(o.Name, name) })
		if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
			fmt.Fprintln(stderr, err)
			if errors.Is(err, store.ErrInvalidConfig) {
				return 2
			}
			return 1
		}
		fmt.Fprintf(stdout, "owner overrides cleared: %s\n", name)
		return 0
	}
	if asJSON {
		if cfg.Owners == nil {
			cfg.Owners = []store.OwnerConfig{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"owners": cfg.Owners}); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if len(cfg.Owners) == 0 {
		fmt.Fprintln(stdout, "no owner overrides configured")
	}
	for _, o := range cfg.Owners {
		var parts []string
		if o.IncludeForks != nil {
			parts = append(parts, fmt.Sprintf("include_forks=%t", *o.IncludeForks))
		}
		writeScopeRow(stdout, o.Name, ownerFields(o), parts)
	}
	return 0
}
