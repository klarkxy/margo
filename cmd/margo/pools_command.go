package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func runPools(args []string) int {
	return runPoolsIO(args, os.Stdout, os.Stderr)
}

func runPoolsIO(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runPoolsList(nil, stdout, stderr)
	}
	switch args[0] {
	case "list", "ls":
		return runPoolsList(args[1:], stdout, stderr)
	case "add", "set":
		return runPoolsAdd(args[1:], stdout, stderr)
	case "remove", "rm":
		return runPoolsRemove(args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") {
			return runPoolsList(args, stdout, stderr)
		}
		fmt.Fprintf(stderr, "unknown pools subcommand %q\nusage: margo pools [list|add|remove]\n", args[0])
		return 2
	}
}

type poolListEntry struct {
	Name        string   `json:"name"`
	Ref         string   `json:"ref"`
	Strategy    string   `json:"strategy"`
	Models      []string `json:"models"`
	Effort      string   `json:"effort,omitempty"`
	IdleTimeout string   `json:"idle_timeout,omitempty"`
	Overflow    bool     `json:"overflow,omitempty"`
	Default     bool     `json:"default,omitempty"`
}

func runPoolsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pools list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	names := make([]string, 0, len(cfg.Pools))
	for name := range cfg.Pools {
		names = append(names, name)
	}
	slices.Sort(names)
	entries := make([]poolListEntry, 0, len(names))
	for _, name := range names {
		p := cfg.Pools[name]
		ref := "@" + name
		entries = append(entries, poolListEntry{
			Name:        name,
			Ref:         ref,
			Strategy:    p.EffectiveStrategy(),
			Models:      slices.Clone(p.Models),
			Effort:      p.Effort,
			IdleTimeout: p.IdleTimeout,
			Overflow:    p.Overflow,
			Default:     strings.EqualFold(strings.TrimSpace(cfg.Model), ref),
		})
	}
	if *jsonOut {
		data, _ := json.MarshalIndent(map[string]any{"pools": entries}, "", "  ")
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "no model pools configured (run: margo pools add <name> <provider/model>... [--strategy failover|round_robin])")
		return 0
	}
	for _, e := range entries {
		mark := " "
		if e.Default {
			mark = "*"
		}
		extras := ""
		if e.Effort != "" {
			extras += "  effort=" + e.Effort
		}
		if e.IdleTimeout != "" {
			extras += "  idle=" + e.IdleTimeout
		}
		if e.Overflow {
			extras += "  overflow"
		}
		fmt.Fprintf(stdout, "%s %-14s  strategy=%-11s  models=%s%s\n", mark, e.Ref, e.Strategy, strings.Join(e.Models, " -> "), extras)
	}
	return 0
}

func runPoolsAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pools add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	strategy := fs.String("strategy", store.PoolStrategyFailover, "pool routing strategy: failover or round_robin")
	effort := fs.String("effort", "", "optional pool effort override: low, medium, or high")
	idleTimeout := fs.String("idle-timeout", "", "optional pool idle timeout (e.g. 2m)")
	overflow := fs.Bool("overflow", false, "let agents start on another member when the attempt's model is at its max_concurrency")
	setDefault := fs.Bool("set-default", false, "set global default model to @<name>")
	replace := fs.Bool("replace", false, "overwrite existing pool if it already exists")
	valueFlags := map[string]bool{"strategy": true, "effort": true, "idle-timeout": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() < 2 {
		fmt.Fprintln(stderr, "usage: margo pools add <name> <model>... [--strategy failover|round_robin] [--effort LEVEL] [--idle-timeout DUR] [--overflow] [--set-default] [--replace]")
		return 2
	}
	name := strings.TrimPrefix(strings.TrimSpace(fs.Arg(0)), "@")
	if !store.ValidPoolName(name) {
		fmt.Fprintf(stderr, "invalid pool name %q (use letters, digits, '.', '_', or '-')\n", name)
		return 2
	}
	members := make([]string, 0, fs.NArg()-1)
	for _, raw := range fs.Args()[1:] {
		m := strings.TrimSpace(raw)
		if m == "" {
			continue
		}
		members = append(members, m)
	}
	if len(members) == 0 {
		fmt.Fprintln(stderr, "pool requires at least one model")
		return 2
	}

	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, member := range members {
		if store.IsPoolSyntax(member) {
			fmt.Fprintf(stderr, "nested pool reference %q is not supported\n", member)
			return 2
		}
		if _, _, err := llm.ResolveModel(member, providers); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if cfg.Pools == nil {
		cfg.Pools = map[string]store.PoolConfig{}
	}
	_, existingKey, exists := store.LookupPool(cfg.Pools, name)
	if exists {
		if !*replace {
			fmt.Fprintf(stderr, "pool %q already exists (pass --replace to overwrite)\n", "@"+existingKey)
			return 2
		}
		name = existingKey
	}
	cfg.Pools[name] = store.PoolConfig{
		Strategy:    strings.TrimSpace(*strategy),
		Models:      members,
		Effort:      strings.TrimSpace(*effort),
		IdleTimeout: strings.TrimSpace(*idleTimeout),
		Overflow:    *overflow,
	}
	if *setDefault {
		cfg.Model = "@" + name
	}
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		fmt.Fprintln(stderr, err)
		if strings.Contains(err.Error(), store.ErrInvalidConfig.Error()) {
			return 2
		}
		return 1
	}
	fmt.Fprintf(stdout, "pool saved: @%s (%s: %s)\n", name, cfg.Pools[name].EffectiveStrategy(), strings.Join(members, " -> "))
	if *setDefault {
		fmt.Fprintf(stdout, "default model saved: @%s\n", name)
	}
	return 0
}

func runPoolsRemove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pools remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: margo pools remove <name>")
		return 2
	}
	name := strings.TrimPrefix(strings.TrimSpace(fs.Arg(0)), "@")
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	_, exactKey, found := store.LookupPool(cfg.Pools, name)
	if !found {
		fmt.Fprintf(stderr, "pool %q not found\n", "@"+name)
		return 2
	}
	ref := "@" + exactKey
	if strings.EqualFold(strings.TrimSpace(cfg.Model), ref) {
		fmt.Fprintf(stderr, "cannot remove pool %q while it is the global default model (change default model first)\n", ref)
		return 2
	}
	for _, r := range cfg.Routes {
		if strings.EqualFold(strings.TrimSpace(r.Model), ref) {
			fmt.Fprintf(stderr, "cannot remove pool %q while referenced by route %q\n", ref, r.Name)
			return 2
		}
	}
	delete(cfg.Pools, exactKey)
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "pool removed: %s\n", ref)
	return 0
}
