package main

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func captureCLIHelp(t *testing.T, args ...string) string {
	t.Helper()
	var code int
	out, stderr := captureOutput(t, func() { code = run(args) })
	if code != 0 || out != "" || stderr == "" {
		t.Fatalf("%q => exit %d, stdout %q, stderr %q; want successful help on stderr", args, code, out, stderr)
	}
	return stderr
}

func TestRootHelpCommandMap(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	root := captureCLIHelp(t, "help")
	for _, flag := range []string{"--help", "-h"} {
		if got := captureCLIHelp(t, flag); got != root {
			t.Fatalf("%s did not return root help: %q", flag, got)
		}
	}
	for _, line := range []string{
		"Run reviews:", "Manage attempts and drafts:", "Set up reviews:", "Operate and diagnose:",
		"margo help <command> [<subcommand>]", "With no command, margo review is implied.",
		"Agent examples:", "margo review --json", `margo pr "owner/repo#42" --json`, "margo drafts preview " + draftExample + " --json", "MARGO_UI_LANG",
	} {
		if !strings.Contains(root, line) {
			t.Errorf("root help is missing %q", line)
		}
	}
	if lines := strings.Count(root, "\n"); lines > 40 || strings.Contains(root, "--inline-min-severity") {
		t.Fatalf("root help should be a compact map, not an option dump: %s", root)
	}
}

func TestGUILaunchesOnlySiblingTray(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "path with spaces")
	cmd := trayCommand(filepath.Join(dir, "margo"))
	if filepath.Dir(cmd.Path) != dir || strings.TrimSuffix(filepath.Base(cmd.Path), ".exe") != "margo-tray" ||
		len(cmd.Args) != 2 || cmd.Args[1] != "--show" {
		t.Fatalf("wrong tray launch: %q", cmd.Args)
	}
	var code int
	captureOutput(t, func() { code = run([]string{"gui", "serve"}) })
	if code != 2 {
		t.Fatal("gui must not dispatch service arguments")
	}
}

func TestVersionIsLocalEvenWithUnreadableConfig(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	old := ensureService
	t.Cleanup(func() { ensureService = old })
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		t.Fatal("version started a service")
		return nil, nil
	}
	for _, arg := range []string{"version", "--version"} {
		var code int
		out, stderr := captureOutput(t, func() { code = run([]string{arg}) })
		if code != 0 || stderr != "" || out != "margo "+api.BuildVersion()+"\n" {
			t.Fatalf("%s exit=%d stdout=%q stderr=%q", arg, code, out, stderr)
		}
	}
	help := captureCLIHelp(t, "version", "--help")
	if !strings.Contains(help, "--version") || captureCLIHelp(t, "--version", "--help") != help || captureCLIHelp(t, "--version", "-h") != help {
		t.Fatal("version aliases must use the same help")
	}
	var code int
	out, _ := captureOutput(t, func() { code = run([]string{"version", "extra"}) })
	if code != 2 || out != "" {
		t.Fatal("version accepted an unexpected argument")
	}
}

func TestCLIHelpFormsDoNotStartCommands(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	configDir, cacheDir := t.TempDir(), t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(configDir))
	t.Cleanup(store.SetCacheDirForTest(cacheDir))
	const invalid = "{malformed config"
	configPath := filepath.Join(configDir, "config.json")
	if err := os.WriteFile(configPath, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	oldEnsure := ensureService
	t.Cleanup(func() { ensureService = oldEnsure })
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) {
		t.Error("help attempted to start the service")
		return nil, api.ErrNotRunning
	}
	for path, page := range helpPages {
		t.Run(path, func(t *testing.T) {
			words := strings.Fields(path)
			prefix := "Usage: margo " + path
			if page.args != "" {
				prefix += " " + page.args
			}
			want := captureCLIHelp(t, append([]string{"help"}, words...)...)
			if !strings.HasPrefix(want, prefix+"\n") || !strings.Contains(want, page.summary[helpEnglish]) {
				t.Fatalf("expected %s help, got: %s", path, want)
			}
			for _, h := range []string{"--help", "-h"} {
				args := append(slices.Clone(words), h)
				if got := captureCLIHelp(t, args...); got != want {
					t.Errorf("%q => %q; want %q", args, got, want)
				}
			}
			for _, alias := range strings.Fields(page.aliases) {
				for _, args := range [][]string{{"help", words[0], alias}, {words[0], alias, "-h"}} {
					if got := captureCLIHelp(t, args...); got != want {
						t.Errorf("%q => %q; want %q", args, got, want)
					}
				}
			}
		})
	}
	if got, err := os.ReadFile(configPath); err != nil || string(got) != invalid {
		t.Fatalf("help modified config: %q, %v", got, err)
	}
	if entries, err := os.ReadDir(cacheDir); err != nil || len(entries) != 0 {
		t.Fatalf("help touched state: %v, %v", entries, err)
	}
}

func TestCLIHelpInvalidTopicsAndFlagBoundaries(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	for _, args := range [][]string{
		{"help", "bogus"}, {"help", "review", "unknown"}, {"help", "config", "path", "extra"},
		{"config", "bogus", "--help"}, {"providers", "bogus", "-h"},
	} {
		var code int
		_, out := captureOutput(t, func() { code = run(args) })
		if code != 2 || !strings.Contains(out, "Unknown help topic") {
			t.Errorf("%q => exit %d, %q; want unknown help topic", args, code, out)
		}
	}
	for _, args := range [][]string{
		{"review", "--", "--help"}, {"pr", "invalid-ref", "--model", "-h"},
		{"review", "extra", "--help"}, {"config", "explain", "extra", "--help"},
		{"review", "--model", "--help", "not-a-positional"},
		{"config", "explain", "--model=-h", "extra"}, {"jobs", "--", "--help"},
	} {
		var code int
		_, out := captureOutput(t, func() { code = run(args) })
		if code != 2 || strings.Contains(out, "Examples:") {
			t.Errorf("%q => exit %d, %q; help should not consume values or follow --", args, code, out)
		}
	}
	for _, args := range [][]string{
		{"pr", `owner/repo#42`, "--model=example", "-h"},
		{"state-import", "--out", "--help", "-h"},
		{"jobs", "wait", attemptExample, "--timeout", "10m", "--help"},
		{"review", "--json", "-h"}, {"--json", "--help"},
	} {
		captureCLIHelp(t, args...)
	}
}

func TestCLIHelpSelectsLanguageFromEnvironment(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	writeCLIConfig(t, `{"language":"zh"}`)
	var jsonEnglish string
	for _, tc := range []struct{ env, title, options, optionText string }{
		{"", "Usage:", "Options:", "global daily token budget"},
		{"unsupported", "Usage:", "Options:", "global daily token budget"},
		{"en", "Usage:", "Options:", "global daily token budget"},
		{"zh", "用法:", "选项:", "每日 token 预算"},
		{"ja", "使い方:", "オプション:", "一日のトークン予算"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("MARGO_UI_LANG", tc.env)
			root := captureCLIHelp(t, "--help")
			page := captureCLIHelp(t, "config", "limits", "--help")
			if !strings.HasPrefix(root, tc.title) || !strings.HasPrefix(page, tc.title) {
				t.Fatalf("root and subcommand help should begin with %q", tc.title)
			}
			for _, want := range []string{tc.options, tc.optionText, "--tokens-per-day", "--json", "margo config limits --tokens-per-day 500k"} {
				if !strings.Contains(page, want) {
					t.Errorf("localized page missing %q: %s", want, page)
				}
			}
			var code int
			jsonOut, stderr := captureOutput(t, func() { code = run([]string{"config", "limits", "--json"}) })
			if code != 0 || stderr != "" || !json.Valid([]byte(jsonOut)) {
				t.Fatalf("JSON command exited %d with stdout=%q stderr=%q", code, jsonOut, stderr)
			}
			if jsonEnglish == "" {
				jsonEnglish = jsonOut
			} else if jsonOut != jsonEnglish {
				t.Errorf("MARGO_UI_LANG=%q changed non-help JSON: %q vs %q", tc.env, jsonOut, jsonEnglish)
			}
		})
	}
}

func TestCLIReviewHelpOptionsMatchParsers(t *testing.T) {
	// The real Go flag parsers' default -h pages expose their registration.
	// Compare the names, then check the adapter's types via a bool/value scan.
	name := regexp.MustCompile(`(?m)^\s+--?([a-z][a-z-]*)(?:[ \t]|$)`)
	for path, command := range map[string]func([]string) int{"review": runReview, "pr": runPR} {
		t.Run(path, func(t *testing.T) {
			var code int
			_, output := captureOutput(t, func() { code = command([]string{"-h"}) })
			if code != 0 {
				t.Fatalf("underlying %s -h => exit %d, %s", path, code, output)
			}
			matches := name.FindAllStringSubmatch(output, -1)
			var want, got []string
			for _, match := range matches {
				want = append(want, match[1])
			}
			fs := reviewHelpFlags(path)
			fs.VisitAll(func(f *flag.Flag) {
				got = append(got, f.Name)
				line := regexp.MustCompile(`(?m)^\s+-` + f.Name + `(?:[ \t]+(\S+))?[ \t]*$`).FindStringSubmatch(output)
				if len(line) < 2 {
					return // Go may print the description on the same line.
				}
				if value := line[1] != ""; hasHelpFlag([]string{"--" + f.Name, "-h"}, fs) == value {
					t.Errorf("%s --%s: help adapter and parser disagree on flag type", path, f.Name)
				}
			})
			if !slices.Equal(got, want) || len(got) == 0 {
				t.Errorf("%s help flags %v; want parser flags %v\n%s", path, got, want, output)
			}
		})
	}
}

func TestCLIReviewHelpEnglishLayerFSDescriptions(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	out := captureCLIHelp(t, "review", "--help")
	for _, name := range []string{"fs", "layerfs-project", "layerfs-branch", "layerfs-root"} {
		want := helpFlagText[name][helpEnglish]
		if want == "" || !strings.Contains(out, want) {
			t.Errorf("English --%s description missing: %q\n%s", name, want, out)
		}
	}
}

func TestParseCLIFlagsHelpPositionalBoundary(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	for _, positional := range []string{"extra", "-", ""} {
		for _, help := range []string{"--help", "-h"} {
			for _, interspersed := range []bool{false, true} {
				fs := flag.NewFlagSet("config explain", flag.ContinueOnError)
				var out strings.Builder
				fs.SetOutput(&out)
				fs.String("repo", "", "repository")
				args := []string{"--repo", "owner/repo", positional, help}
				if interspersed {
					args = interspersedFlagArgs(args, map[string]bool{"repo": true})
				}
				err := parseCLIFlags(fs, args)
				if interspersed {
					if err != flag.ErrHelp || !strings.Contains(out.String(), "Examples:") {
						t.Errorf("interspersed %q => %v, %q", args, err, out.String())
					}
				} else if err != nil || out.Len() != 0 || !slices.Equal(fs.Args(), []string{positional, help}) {
					t.Errorf("ordinary %q => %v, %q, remaining %q", args, err, out.String(), fs.Args())
				}
			}
		}
	}
}
