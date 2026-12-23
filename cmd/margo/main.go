package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		return runReview(args)
	}
	switch args[0] {
	case ptcworker.Entry:
		if len(args) != 1 || ptcworker.Main() != nil {
			return 1
		}
		return 0
	case "review":
		return runReview(args[1:])
	case "pr":
		return runPR(args[1:])
	case "serve":
		return runServe(args[1:])
	case "drafts":
		return runDrafts(args[1:])
	case "post":
		return runPost(args[1:])
	case "discard":
		return runDiscard(args[1:])
	case "jobs":
		return runJobs(args[1:])
	case "github":
		return runGitHub(args[1:])
	case "providers":
		return runProviders(args[1:])
	case "pools":
		return runPools(args[1:])
	case "models":
		return runModels(args[1:])
	case "repos":
		return runRepos(args[1:])
	case "doctor":
		return runDoctor(args[1:])
	case "config":
		return runConfig(args[1:])
	case "state-import":
		return runStateImport(args[1:])
	case "help", "--help", "-h":
		if len(args) != 1 {
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n", args[1])
			return 2
		}
		usage()
		return 0
	default:
		if strings.HasPrefix(args[0], "-") {
			return runReview(args)
		}
		fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  margo review [--snapshot-backend BACKEND] [--layerfs-project STORE/PROJECT [--layerfs-branch BRANCH] [--layerfs-root DIR]] [--base REV] [--head REV] [--json|--md] [-v] [--model ID] [--effort LEVEL] [--plan survey|groups] [--ptc=true|false] [--intensity light|medium|heavy] [--timeout DURATION] [--fresh]
  margo pr <owner/repo#N | PR URL> [--snapshot-backend BACKEND] [--queue] [--json] [-v] [--model ID] [--effort LEVEL] [--plan survey|groups] [--ptc=true|false] [--intensity light|medium|heavy] [--timeout DURATION] [--full] [--fresh]
  margo drafts [--all] [draft ID] [--json]
  margo drafts preview <draft ID> [--drop finding-id[,finding-id...]] [--json]
  margo post <draft ID> [--reconcile | [--drop finding-id[,finding-id...]] [--yes]] [--json]
  margo discard <draft ID>
  margo jobs [attempt ID] [--json]
  margo jobs wait <attempt ID> [--json] [--timeout DURATION]
  margo jobs retry <attempt ID> [--fresh] [--json]
  margo serve
  margo serve status
  margo github [status [--json] | login [--web | --token-stdin] [--json] | import [login] [--json] | use (<login> | --default) [--json] | logout [login] [--json] | accept <owner/repo> [--json]]
  margo providers [list [--json] | add [name] [--preset NAME] [--url URL] [--protocol PROTO] [--key-stdin | --key-env ENV] [--model ID] | remove <name> | set-key <name> --key-stdin | clear-key <name> | test [name] [--model ID]]
  margo pools [list [--json] | add <name> <model>... [--strategy failover|round_robin] [--overflow] [--set-default] | remove <name>]
  margo models [--filter SUBSTR] [--provider NAME] [--json] [--set ID | --model ID] [--repo owner/repo|path | --author LOGIN] [--protocol PROTO] [--effort LEVEL] [--max-concurrency N]
  margo repos [list [--json] | set <owner/repo|path> [--watch MODE] [--model ID] [--effort LEVEL] [--intensity LEVEL] [--plan MODE] [--timeout DUR] [--idle-timeout DUR] [--language LANG] [--tokens-per-day N|unlimited] [--max-lines N|unlimited] [--inline-min-severity LEVEL|default] [--auto-post true|false|default] | clear <owner/repo|path>]
  margo config path
  margo config validate [--json]
  margo config explain [--repo owner/repo | --path DIR] [--author LOGIN] [--role ROLE] [--model ID] [--effort LEVEL] [--timeout DURATION] [--intensity LEVEL] [--json]
  margo config limits [--per-hour N] [--per-day N] [--tokens-per-day N|0|unlimited] [--json]
  margo doctor [--quick] [model]

With no command, margo review is implied.
With --layerfs-project, margo review reads committed changes directly from LayerFS.
Without --layerfs-project or --head, margo review compares the working tree (staged, unstaged and untracked changes) against HEAD, or against merge-base(--base, HEAD) when --base is given. Pass --base REV --head REV to review committed changes only.
`)
}

func exitCode(err error) int {
	if errors.Is(err, context.Canceled) {
		return 3
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case 400:
			return 2
		case 409, 422:
			return 3
		}
		return 1
	}
	if errors.Is(err, runner.ErrUsage) || errors.Is(err, store.ErrInvalidDraftID) {
		return 2
	}
	if errors.Is(err, runner.ErrRefused) || errors.Is(err, store.ErrDraftPosted) || errors.Is(err, store.ErrDraftBusy) || errors.Is(err, store.ErrDraftNotOpen) || errors.Is(err, store.ErrPublishPending) {
		return 3
	}
	return 1
}

var ensureService = api.EnsureService

func serviceClient(ctx context.Context) (*api.Client, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return ensureService(ctx, exe, 20*time.Second)
}

func serviceStartError(err error) error {
	if dir, dirErr := store.StateDir(); dirErr == nil {
		return fmt.Errorf("margo serve is not running and could not be started: %w (see %s)", err, filepath.Join(dir, "serve.log"))
	}
	return fmt.Errorf("margo serve is not running and could not be started: %w", err)
}

func mustServiceClient(ctx context.Context, stderr io.Writer) (*api.Client, int) {
	client, err := serviceClient(ctx)
	if err != nil {
		fmt.Fprintln(stderr, serviceStartError(err))
		return nil, 1
	}
	return client, 0
}

func interspersedFlagArgs(args []string, valueFlags map[string]bool) []string {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			flags = append(flags, "--")
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			hasInlineValue := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
				hasInlineValue = true
			}
			if !hasInlineValue && valueFlags[name] {
				if i+1 == len(args) {
					return flags
				}
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

func flagExitCode(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}

func runDoctor(args []string) int {
	return runDoctorIO(args, os.Stdout, os.Stderr)
}

func doctorRepoAccess(ctx context.Context, cfg store.Config) ([]gh.RepoAccess, error) {
	watching := len(cfg.Watch.Owners) > 0
	for _, repo := range cfg.Repos {
		watching = watching || (strings.TrimSpace(repo.Name) != "" && repo.EffectivelyWatched(cfg.Watch))
	}
	if !watching {
		return nil, nil
	}
	statusCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if client, err := api.DiscoverContext(statusCtx); err == nil {
		status, statusErr := client.Status(statusCtx)
		snapshot, configErr := client.Config(statusCtx)
		if statusErr == nil && configErr == nil && !snapshot.RestartRequired &&
			strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), snapshot.ActiveGitHubUser) &&
			doctorAccessCovers(cfg, status) {
			cancel()
			return status.RepoAccess, nil
		}
	}
	cancel()
	github, err := newGitHubClient(ctx, cfg.GitHub.User)
	if err != nil {
		return nil, err
	}
	return watch.New(watch.Options{GitHub: github}).CheckRepoAccess(ctx, cfg), nil
}

func doctorAccessCovers(cfg store.Config, status api.Status) bool {
	if len(status.RepoAccess) == 0 || status.WatchedRepos == nil {
		return false
	}
	repos, owners := map[string]bool{}, map[string]bool{}
	for _, access := range status.RepoAccess {
		repo := strings.ToLower(access.Repo)
		repos[repo] = true
		if owner, _, ok := strings.Cut(repo, "/"); ok {
			owners[owner] = true
		}
	}
	for _, name := range status.WatchedRepos {
		if !repos[strings.ToLower(name)] {
			return false
		}
	}
	for _, repo := range cfg.Repos {
		if repo.EffectivelyWatched(cfg.Watch) && repo.Name != "" && !repos[strings.ToLower(repo.Name)] {
			return false
		}
	}
	for _, raw := range cfg.Watch.Owners {
		if owner := strings.ToLower(strings.TrimSpace(raw)); owner != "" && !owners[owner] {
			return false
		}
	}
	return true
}

func runDoctorIO(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	quick := fs.Bool("quick", false, "skip 260-line prompt cache double-probe for fast connectivity check")
	fs.Usage = func() { fmt.Fprintln(fs.Output(), "Usage: margo doctor [--quick] [model]") }
	if err := fs.Parse(interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx := context.Background()
	doctorLayerFS(ctx, stdout, cfg)
	accessCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	statuses, accessErr := doctorRepoAccess(accessCtx, cfg)
	cancel()
	if accessErr != nil {
		fmt.Fprintf(stderr, "GitHub repository access undetermined: %v\n", accessErr)
	}
	for _, status := range statuses {
		reviewer := ""
		if status.Reviewer != "" {
			reviewer = "reviewer: " + status.Reviewer + ", "
		}
		fmt.Fprintf(stdout, "GitHub %s (%schecked: %s): read pull requests: %s; submit review: %s\n",
			status.Repo, reviewer, status.CheckedAt.Local().Format(time.RFC3339), status.ReadPulls, status.WriteReview)
		if status.Blocked {
			fmt.Fprintln(stdout, "  Repository polling, scheduling and review publishing are paused.")
		}
		fmt.Fprintf(stdout, "  Collaborator settings: %s\n", status.SettingsURL)
		if status.InviteURL != "" {
			fmt.Fprintf(stdout, "  Accept invitation as the reviewer: %s\n", status.InviteURL)
		}
	}
	model := cfg.Model
	if fs.NArg() == 1 {
		model = fs.Arg(0)
	}
	if model == "" {
		fmt.Fprintln(stderr, "model probe skipped: no model configured; pass a model or run margo models")
		if accessErr != nil {
			return 1
		}
		return 0
	}
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	candidates, pool, poolKey, err := store.ExpandModelCandidates(cfg, model)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if pool != nil {
		fmt.Fprintf(stdout, "pool: @%s (strategy=%s, members=%d)\n", poolKey, pool.EffectiveStrategy(), len(candidates))
	}
	for idx, candidate := range candidates {
		if idx > 0 {
			fmt.Fprintln(stdout)
		}
		provider, modelID, err := llm.ResolveModel(candidate, providers)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		native := ""
		if provider.Name == "magpie" {
			models, err := llm.ListMagpieModels(ctx, provider)
			if err != nil {
				fmt.Fprintf(stderr, "warning: could not list magpie models: %v\n", err)
			} else {
				for _, item := range models {
					if item.ID == modelID {
						native = llm.NativeProtocol(modelID, item.NativeEndpoints)
						break
					}
				}
			}
		}
		modelSettings, _ := store.LookupModelSettings(cfg.Models, candidate, modelID)
		if modelSettings.Protocol != "" {
			provider.Protocol = modelSettings.Protocol
		}
		var results []store.DoctorResult
		var selected string
		if *quick {
			results, selected, err = llm.QuickProbe(ctx, provider, modelID)
		} else {
			results, selected, err = llm.Doctor(ctx, provider, modelID)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		effective, source := selected, "doctor probing"
		if native != "" {
			if resolved, failedNative, fellBack := llm.ResolveNativeProtocol(native, selected, results); fellBack {
				effective = resolved
				source = fmt.Sprintf("doctor fallback; magpie native_endpoints %s failed check: system=%v tools=%v", native, failedNative.SystemOK, failedNative.ToolsOK)
			} else {
				effective, source = native, "magpie native_endpoints"
			}
		}
		if provider.Protocol != "" {
			effective, source = provider.Protocol, "configured protocol"
		}
		fmt.Fprintf(stdout, "model: %s\nprovider: %s\nselected protocol: %s (%s)\n", modelID, provider.Name, effective, source)
		if effective != selected {
			fmt.Fprintf(stdout, "doctor probing would choose: %s\n", selected)
		}
		for _, r := range results {
			if *quick {
				fmt.Fprintf(stdout, "%s: system=%v tools=%v", r.Protocol, r.SystemOK, r.ToolsOK)
			} else {
				fmt.Fprintf(stdout, "%s: system=%v tools=%v cache=%v", r.Protocol, r.SystemOK, r.ToolsOK, r.CacheOK)
			}
			if r.Error != "" {
				fmt.Fprintf(stdout, " (%s)", r.Error)
			}
			fmt.Fprintln(stdout)
		}
	}
	if accessErr != nil {
		return 1
	}
	return 0
}
