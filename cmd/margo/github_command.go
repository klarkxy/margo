package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

var (
	githubVerifyBaseURL    = ""
	githubVerifyHTTPClient *http.Client
	githubWebLoginRunner   = gh.DefaultWebLoginRunner
)

func runGitHub(args []string) int {
	return runGitHubIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runGitHubIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runGitHubStatus(args, stdout, stderr)
	}
	switch args[0] {
	case "status":
		return runGitHubStatus(args[1:], stdout, stderr)
	case "login":
		return runGitHubLogin(args[1:], stdin, stdout, stderr)
	case "import":
		return runGitHubImport(args[1:], stdout, stderr)
	case "use":
		return runGitHubUse(args[1:], stdout, stderr)
	case "logout", "remove", "rm":
		return runGitHubLogout(args[1:], stdout, stderr)
	case "accept":
		return runGitHubAccept(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown github subcommand %q\nusage: margo github [status|login|import|use|logout|accept]\n", args[0])
		return 2
	}
}

func discoverRunningService(ctx context.Context) *api.Client {
	dctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	client, err := api.DiscoverContext(dctx)
	if err != nil {
		return nil
	}
	return client
}

func offlineGitHubAuthStatus(ctx context.Context) (api.GitHubAuthStatus, error) {
	cfg, err := store.LoadConfig()
	if err != nil {
		return api.GitHubAuthStatus{}, err
	}
	configured := strings.TrimSpace(cfg.GitHub.User)
	mode := "default"
	if configured != "" {
		mode = "dedicated"
	}
	var token, source, verified, identityErr string
	if configured != "" {
		token, source, err = gh.ResolveTokenForUser(ctx, configured)
	} else {
		token, source, err = gh.ResolveDefaultToken(ctx)
	}
	if err != nil {
		source = "none"
		identityErr = llm.SanitizeErrorText(err.Error())
	} else if token != "" {
		login, verr := gh.VerifyTokenIdentity(ctx, githubVerifyBaseURL, githubVerifyHTTPClient, token)
		if verr != nil {
			identityErr = llm.SanitizeErrorText(verr.Error())
		} else if configured != "" && !strings.EqualFold(login, configured) {
			identityErr = fmt.Sprintf("GitHub identity is %q, but github.user is %q", login, configured)
		} else {
			verified = login
		}
	}

	names := store.ManagedGitHubAccounts(cfg.GitHub)
	accounts := make([]api.GitHubManagedAccount, 0, len(names))
	for _, name := range names {
		stored, storeErr := gh.InspectStoredAccount(name)
		accSrc := "missing"
		if stored {
			accSrc = "keyring"
		} else if _, src, rerr := gh.ResolveTokenForUser(ctx, name); rerr == nil && src != "" {
			accSrc = src
		}
		accounts = append(accounts, api.GitHubManagedAccount{
			Login:         name,
			Source:        accSrc,
			Active:        configured != "" && strings.EqualFold(configured, name),
			KeyStoreError: llm.SanitizeErrorText(storeErr),
		})
	}

	defaultGH, derr := gh.DefaultGHAccounts(ctx, githubVerifyBaseURL, githubVerifyHTTPClient)
	defaultErrText := ""
	if derr != nil {
		defaultErrText = llm.SanitizeErrorText(derr.Error())
	}
	if defaultGH == nil {
		defaultGH = []gh.DefaultGHAccount{}
	}

	return api.GitHubAuthStatus{
		Mode:           mode,
		ConfiguredUser: configured,
		ActiveUser:     configured,
		VerifiedLogin:  verified,
		Source:         source,
		IdentityError:  identityErr,
		GHAvailable:    gh.GHAvailable() || len(defaultGH) > 0,
		Accounts:       accounts,
		DefaultGH:      defaultGH,
		DefaultGHError: defaultErrText,
		WebLogin:       gh.WebLoginSnapshot{State: gh.WebLoginIdle},
	}, nil
}

func writeGitHubStatusOutput(st api.GitHubAuthStatus, jsonOut bool, stdout io.Writer) int {
	if jsonOut {
		data, _ := json.MarshalIndent(st, "", "  ")
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if st.Mode == "dedicated" {
		fmt.Fprintf(stdout, "mode: dedicated (@%s, source: %s)\n", st.ConfiguredUser, st.Source)
	} else {
		fmt.Fprintf(stdout, "mode: default (source: %s)\n", st.Source)
	}
	if st.VerifiedLogin != "" {
		fmt.Fprintf(stdout, "verified: @%s\n", st.VerifiedLogin)
	}
	if st.IdentityError != "" {
		fmt.Fprintf(stdout, "error: %s\n", st.IdentityError)
	}
	if len(st.Accounts) > 0 {
		fmt.Fprintln(stdout, "dedicated accounts:")
		for _, acc := range st.Accounts {
			mark := " "
			if acc.Active {
				mark = "*"
			}
			fmt.Fprintf(stdout, " %s @%s (%s)\n", mark, acc.Login, acc.Source)
		}
	}
	if len(st.DefaultGH) > 0 {
		fmt.Fprintln(stdout, "default gh accounts:")
		for _, acc := range st.DefaultGH {
			tag := ""
			if acc.Active {
				tag = " [default active]"
			}
			fmt.Fprintf(stdout, " - @%s%s\n", acc.Login, tag)
		}
	}
	return 0
}

func isLegacyService404(err error) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func formatServiceAuthError(err error, redactToken string) string {
	if isLegacyService404(err) {
		return "running margo serve does not support in-app GitHub auth; restart margo serve and retry"
	}
	msg := err.Error()
	if redactToken != "" {
		msg = strings.ReplaceAll(msg, redactToken, "[redacted]")
	}
	return msg
}

func saveOfflineDedicatedAccount(login, token string, writeSecret bool) error {
	cfg, rev, err := store.LoadConfigRevision()
	if err != nil {
		return err
	}
	var hadPrev bool
	var prevTok string
	if writeSecret {
		if existing, gerr := secret.GetGitHub(login); gerr == nil {
			hadPrev = true
			prevTok = existing
		}
		if err := secret.SetGitHub(login, token); err != nil {
			return err
		}
	}
	switching := !strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), login)
	cfg.GitHub.User = login
	cfg.GitHub.Accounts = store.AddGitHubAccount(cfg.GitHub.Accounts, login)
	if switching && cfg.AnyAutoPostEnabled() {
		cfg.DisableAllAutoPost()
	}
	if _, err = store.SaveConfigAtRevision(cfg, rev); err != nil {
		if writeSecret {
			if hadPrev {
				_ = secret.SetGitHub(login, prevTok)
			} else {
				_ = secret.DeleteGitHub(login)
			}
		}
		return err
	}
	return nil
}

func runGitHubStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if client := discoverRunningService(ctx); client != nil {
		if st, err := client.GitHubAuth(ctx, true, true); err == nil {
			return writeGitHubStatusOutput(st, *jsonOut, stdout)
		}
	}
	offlineCtx, offlineCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer offlineCancel()
	st, err := offlineGitHubAuthStatus(offlineCtx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeGitHubStatusOutput(st, *jsonOut, stdout)
}

func runGitHubImport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: margo github import [login] [--json]")
		return 2
	}
	target := ""
	if fs.NArg() == 1 {
		target = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(fs.Arg(0)), "@"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if client := discoverRunningService(ctx); client != nil {
		st, err := client.ImportDefaultGitHub(ctx, target)
		if err != nil {
			fmt.Fprintln(stderr, formatServiceAuthError(err, ""))
			return exitCode(err)
		}
		return writeGitHubStatusOutput(st, *jsonOut, stdout)
	}

	token, err := gh.DefaultGHToken(ctx, target)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	verified, err := gh.VerifyTokenIdentity(ctx, githubVerifyBaseURL, githubVerifyHTTPClient, token)
	if err != nil {
		fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), token, "[redacted]"))
		return 1
	}
	if target != "" && !strings.EqualFold(verified, target) {
		fmt.Fprintf(stderr, "default gh returned identity %q instead of %q\n", verified, target)
		return 1
	}
	if err := saveOfflineDedicatedAccount(verified, token, true); err != nil {
		fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), token, "[redacted]"))
		return 1
	}
	st, err := offlineGitHubAuthStatus(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeGitHubStatusOutput(st, *jsonOut, stdout)
}

func runGitHubLogin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	web := fs.Bool("web", false, "authenticate in web browser using isolated ephemeral gh flow")
	tokenStdin := fs.Bool("token-stdin", false, "read Personal Access Token from standard input")
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *web && *tokenStdin {
		fmt.Fprintln(stderr, "specify only one of --web or --token-stdin")
		return 2
	}

	var token string
	if *tokenStdin {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "read token from stdin: %v\n", err)
			return 1
		}
		token = strings.TrimSpace(string(raw))
		if token == "" {
			fmt.Fprintln(stderr, "token from stdin must not be empty")
			return 2
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		var err error
		token, err = githubWebLoginRunner(ctx, func(code, uri string) {
			if uri == "" {
				uri = "https://github.com/login/device"
			}
			fmt.Fprintf(stderr, "One-time code: %s\nOpen %s in your browser to authorize Margo.\n", code, uri)
		})
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if client := discoverRunningService(ctx); client != nil {
		st, err := client.LoginGitHubToken(ctx, token)
		if err != nil {
			fmt.Fprintln(stderr, formatServiceAuthError(err, token))
			return exitCode(err)
		}
		return writeGitHubStatusOutput(st, *jsonOut, stdout)
	}

	verified, err := gh.VerifyTokenIdentity(ctx, githubVerifyBaseURL, githubVerifyHTTPClient, token)
	if err != nil {
		fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), token, "[redacted]"))
		return 1
	}
	if err := saveOfflineDedicatedAccount(verified, token, true); err != nil {
		fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), token, "[redacted]"))
		return 1
	}
	st, err := offlineGitHubAuthStatus(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeGitHubStatusOutput(st, *jsonOut, stdout)
}

func runGitHubUse(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github use", flag.ContinueOnError)
	fs.SetOutput(stderr)
	useDefault := fs.Bool("default", false, "switch back to default GitHub credentials")
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if (*useDefault && fs.NArg() != 0) || (!*useDefault && fs.NArg() != 1) {
		fmt.Fprintln(stderr, "usage: margo github use (<login> | --default) [--json]")
		return 2
	}
	target := ""
	if !*useDefault {
		target = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(fs.Arg(0)), "@"))
		if target == "" {
			fmt.Fprintln(stderr, "GitHub login must not be empty")
			return 2
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if client := discoverRunningService(ctx); client != nil {
		st, err := client.SelectGitHubAccount(ctx, target)
		if err != nil {
			fmt.Fprintln(stderr, formatServiceAuthError(err, ""))
			return exitCode(err)
		}
		return writeGitHubStatusOutput(st, *jsonOut, stdout)
	}

	if target != "" {
		tok, _, err := gh.ResolveTokenForUser(ctx, target)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		verified, err := gh.VerifyTokenIdentity(ctx, githubVerifyBaseURL, githubVerifyHTTPClient, tok)
		if err != nil {
			fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), tok, "[redacted]"))
			return 1
		}
		if !strings.EqualFold(verified, target) {
			fmt.Fprintf(stderr, "GitHub identity is %q, expected %q\n", verified, target)
			return 1
		}
		if err := saveOfflineDedicatedAccount(verified, "", false); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		cfg, rev, err := store.LoadConfigRevision()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if strings.TrimSpace(cfg.GitHub.User) != "" && cfg.AnyAutoPostEnabled() {
			cfg.DisableAllAutoPost()
		}
		cfg.GitHub.User = ""
		if _, err := store.SaveConfigAtRevision(cfg, rev); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	st, err := offlineGitHubAuthStatus(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeGitHubStatusOutput(st, *jsonOut, stdout)
}

func runGitHubLogout(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github logout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: margo github logout [login] [--json]")
		return 2
	}
	target := ""
	if fs.NArg() == 1 {
		target = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(fs.Arg(0)), "@"))
		if target == "" {
			fmt.Fprintln(stderr, "GitHub login must not be empty")
			return 2
		}
	} else {
		cfg, err := store.LoadConfig()
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		target = strings.TrimSpace(cfg.GitHub.User)
		if target == "" {
			fmt.Fprintln(stderr, "no active dedicated GitHub account; pass a login to remove")
			return 2
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if client := discoverRunningService(ctx); client != nil {
		st, err := client.DeleteGitHubAccount(ctx, target)
		if err != nil {
			fmt.Fprintln(stderr, formatServiceAuthError(err, ""))
			return exitCode(err)
		}
		return writeGitHubStatusOutput(st, *jsonOut, stdout)
	}

	cfg, rev, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var hadPrev bool
	var prevTok string
	if existing, gerr := secret.GetGitHub(target); gerr == nil {
		hadPrev = true
		prevTok = existing
	}
	if err := secret.DeleteGitHub(target); err != nil && !errors.Is(err, secret.ErrNotFound) {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cfg.GitHub.Accounts = store.RemoveGitHubAccount(cfg.GitHub.Accounts, target)
	if target != "" && strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), target) {
		cfg.GitHub.User = ""
		if cfg.AnyAutoPostEnabled() {
			cfg.DisableAllAutoPost()
		}
	}
	if _, err := store.SaveConfigAtRevision(cfg, rev); err != nil {
		if hadPrev {
			_ = secret.SetGitHub(target, prevTok)
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	st, err := offlineGitHubAuthStatus(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeGitHubStatusOutput(st, *jsonOut, stdout)
}

func runGitHubAccept(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("github accept", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: margo github accept <owner/repo> [--json]")
		return 2
	}
	repo := strings.TrimSpace(fs.Arg(0))
	if !store.ValidRepoName(repo) {
		fmt.Fprintf(stderr, "invalid repository %q: expected owner/repo\n", repo)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if client := discoverRunningService(ctx); client != nil {
		res, err := client.AcceptRepoInvitation(ctx, repo)
		if err != nil {
			var apiErr *api.Error
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound && apiErr.Code == "" {
				fmt.Fprintln(stderr, "running margo serve does not support `github accept`; restart the service with an updated build")
				return 1
			}
			fmt.Fprintln(stderr, llm.SanitizeErrorText(err.Error()))
			return exitCode(err)
		}
		if *jsonOut {
			data, err := json.MarshalIndent(res, "", "  ")
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			fmt.Fprintln(stdout, string(data))
			return 0
		}
		if res.Refresh != nil {
			fmt.Fprintf(stdout, "Accepted repository invitation for %s (watch refresh queued).\n", res.Repo)
		} else {
			fmt.Fprintf(stdout, "Accepted repository invitation for %s.\n", res.Repo)
		}
		return 0
	}

	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ghClient, err := gh.NewClientFor(ctx, strings.TrimSpace(cfg.GitHub.User))
	if err != nil {
		fmt.Fprintln(stderr, llm.SanitizeErrorText(err.Error()))
		return 1
	}
	if githubVerifyBaseURL != "" {
		ghClient.BaseURL = githubVerifyBaseURL
	}
	if githubVerifyHTTPClient != nil {
		ghClient.HTTP = githubVerifyHTTPClient
	}
	accepted, err := ghClient.AcceptRepositoryInvitation(ctx, repo)
	if err != nil {
		fmt.Fprintln(stderr, llm.SanitizeErrorText(err.Error()))
		return 1
	}
	res := api.AcceptInvitationResult{Repo: accepted}
	if *jsonOut {
		data, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	fmt.Fprintf(stdout, "Accepted repository invitation for %s.\n", accepted)
	return 0
}
