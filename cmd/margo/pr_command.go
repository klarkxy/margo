package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type remoteEntry struct {
	Name string
	URL  string
}

func gitRemoteEntries(ctx context.Context, dir string) ([]remoteEntry, error) {
	cmd, err := gitx.Command(ctx, dir, "config", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && len(bytes.TrimSpace(exitErr.Stderr)) == 0 {
			return nil, nil
		}
		message := err.Error()
		if exitErr != nil {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				message = stderr
			}
		}
		return nil, fmt.Errorf("git config remote urls: %s", message)
	}
	var remotes []remoteEntry
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".url")
		remotes = append(remotes, remoteEntry{Name: name, URL: value})
	}
	return remotes, nil
}

func matchingRemote(ctx context.Context, dir, owner, repo string) (string, error) {
	remotes, err := gitRemoteEntries(ctx, dir)
	if err != nil {
		return "", err
	}
	for _, remote := range remotes {
		if gh.MatchRemote(remote.URL, owner, repo) {
			return remote.Name, nil
		}
	}
	return "", fmt.Errorf("no git remote in %s points at github.com/%s/%s", dir, owner, repo)
}

func resolveRepoDir(ctx context.Context, cfg store.Config, owner, repo string) (string, error) {
	name := owner + "/" + repo
	if entry := findRepoEntryByName(cfg, owner, repo); entry != nil {
		if entry.Path == "" {
			return "", fmt.Errorf("config.json repos entry for %s has an empty path", name)
		}
		return entry.Path, nil
	}
	cwd, err := os.Getwd()
	if err == nil {
		if _, err := matchingRemote(ctx, cwd, owner, repo); err == nil {
			return cwd, nil
		}
	}
	return "", fmt.Errorf("no local clone for %s; add it to config.json repos or run margo pr from that clone", name)
}

func runPR(args []string) int {
	fs := flag.NewFlagSet("pr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	verbose := fs.Bool("v", false, "verbose output")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "whole review timeout")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true})); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo pr <owner/repo#N | PR URL> [--model ID] [--effort LEVEL] [--plan survey|groups] [--timeout DURATION] [-v]")
		return 2
	}
	owner, repo, number, err := gh.ParseRef(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	repoEntry := findRepoEntryByName(cfg, owner, repo)
	settings, err := store.ResolveRun(cfg, repoEntry, store.RunFlags{Model: *modelFlag, Effort: *effortFlag, Timeout: *timeoutFlag})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	reviewOpts := reviewOptions{Model: settings.Model, Effort: settings.Effort, Plan: resolvePlan(cfg.Plan, *planFlag), ModelSource: settings.ModelSource, IdleTimeout: settings.IdleTimeout, Timeout: settings.Timeout}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	repoDir, err := resolveRepoDir(ctx, cfg, owner, repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	remote, err := matchingRemote(ctx, repoDir, owner, repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ghClient, err := gh.NewClient(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pr, err := ghClient.GetPR(ctx, owner, repo, number)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if pr.State != "open" {
		fmt.Fprintf(os.Stderr, "PR %s/%s#%d is %s; only open PRs can be reviewed\n", owner, repo, number, pr.State)
		return 1
	}
	prRef := &source.PRRef{Owner: owner, Repo: repo, Number: number, Title: pr.Title, Body: pr.Body, Author: pr.Author}
	for _, issueNumber := range gh.IssueRefs(pr.Body, owner, repo, number) {
		issue, err := ghClient.GetIssue(ctx, owner, repo, issueNumber)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not fetch linked issue #%d: %v\n", issueNumber, err)
			continue
		}
		linked := source.LinkedIssue{Number: issue.Number, Title: issue.Title, State: issue.State, Author: issue.Author, Body: issue.Body}
		for _, comment := range issue.Comments {
			linked.Comments = append(linked.Comments, source.IssueComment{Author: comment.Author, Body: comment.Body})
		}
		prRef.Issues = append(prRef.Issues, linked)
	}
	input, cleanup, err := source.PreparePR(ctx, source.PROptions{RepoDir: repoDir, Remote: remote, PR: prRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cleanup()
	result, err := executeReview(ctx, cfg, reviewOpts, input)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if result.LogDir != "" {
			fmt.Fprintf(os.Stderr, "log artifacts: %s\n", result.LogDir)
		}
		return 1
	}
	excluded := make([]store.DraftExcluded, 0, len(result.Excluded))
	for _, item := range result.Excluded {
		excluded = append(excluded, store.DraftExcluded{Path: item.Path, Reason: item.Reason})
	}
	draft := store.Draft{
		Owner:                owner,
		Repo:                 repo,
		Number:               number,
		Title:                pr.Title,
		HTMLURL:              pr.HTMLURL,
		BaseSHA:              input.Base,
		HeadSHA:              input.Head,
		Model:                reviewOpts.Model,
		Effort:               reviewOpts.Effort,
		Plan:                 reviewOpts.Plan,
		Language:             cfg.Language,
		Findings:             result.Findings,
		Excluded:             excluded,
		LogDir:               result.LogDir,
		IncompleteDirections: result.IncompleteDirections,
	}
	if err := store.SaveDraft(&draft); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("Draft saved: %s\n\n", draft.ID)
	fmt.Print(sink.DraftPreview(draft, nil))
	fmt.Printf("\nPost with: margo post %s\n", draft.ID)
	printExcluded(result.Excluded)
	printIncompleteDirections(result.IncompleteDirections)
	printFailures(result)
	if *verbose {
		printVerboseReview(result)
	}
	return 0
}
