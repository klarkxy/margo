package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

type providerPreset struct {
	Name      string
	Protocol  string
	BaseURL   string
	APIKeyEnv string
}

var builtinProviderPresets = []providerPreset{
	{Name: "magpie", Protocol: "", BaseURL: "http://127.0.0.1:3425/v1"},
	{Name: "openai", Protocol: store.ProtocolOpenAIResponses, BaseURL: "https://api.openai.com/v1", APIKeyEnv: "OPENAI_API_KEY"},
	{Name: "anthropic", Protocol: store.ProtocolAnthropic, BaseURL: "https://api.anthropic.com", APIKeyEnv: "ANTHROPIC_API_KEY"},
	{Name: "deepseek", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://api.deepseek.com/v1", APIKeyEnv: "DEEPSEEK_API_KEY"},
	{Name: "gemini", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", APIKeyEnv: "GEMINI_API_KEY"},
}

func findProviderPreset(name string) (providerPreset, bool) {
	for _, p := range builtinProviderPresets {
		if strings.EqualFold(p.Name, strings.TrimSpace(name)) {
			return p, true
		}
	}
	return providerPreset{}, false
}

func runProviders(args []string) int {
	return runProvidersIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runProvidersIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runProvidersList(nil, stdout, stderr)
	}
	switch args[0] {
	case "list", "ls":
		return runProvidersList(args[1:], stdout, stderr)
	case "add":
		return runProvidersAdd(args[1:], stdin, stdout, stderr)
	case "remove", "rm":
		return runProvidersRemove(args[1:], stdout, stderr)
	case "set-key":
		return runProvidersSetKey(args[1:], stdin, stdout, stderr)
	case "clear-key":
		return runProvidersClearKey(args[1:], stdout, stderr)
	case "test":
		return runProvidersTest(args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") {
			return runProvidersList(args, stdout, stderr)
		}
		fmt.Fprintf(stderr, "unknown providers subcommand %q\nusage: margo providers [list|add|remove|set-key|clear-key|test]\n", args[0])
		return 2
	}
}

type providerListEntry struct {
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	BaseURL   string `json:"base_url"`
	APIKeyEnv string `json:"api_key_env,omitempty"`
	KeySource string `json:"key_source"`
	Default   bool   `json:"default,omitempty"`
}

func inspectProviderKeySource(ctx context.Context, cfg store.Config, p store.ProviderConfig) (string, string) {
	keySource := "none"
	baseURL := p.BaseURL
	if p.APIKeyEnv != "" && strings.TrimSpace(os.Getenv(p.APIKeyEnv)) != "" {
		keySource = "env:" + p.APIKeyEnv
	}
	if key, err := secret.Get(p.Name); err == nil && strings.TrimSpace(key) != "" {
		keySource = "keyring"
	}
	if keySource == "none" && p.Name == store.LocalMagpieProviderName && strings.TrimSpace(p.APIKeyEnv) == "" {
		if resolved, ok := llm.ApplyLocalMagpieAuth(ctx, cfg, llm.Provider{
			Name: p.Name, Protocol: p.Protocol, BaseURL: p.BaseURL, APIKeyEnv: p.APIKeyEnv,
		}); ok {
			keySource = "magpie"
			if baseURL == "" {
				baseURL = resolved.BaseURL
			}
		}
	}
	return keySource, baseURL
}

func runProvidersList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers list", flag.ContinueOnError)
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	defaultProv := ""
	if cfg.Model != "" {
		if pName, _, perr := llm.ParseModelSelection(cfg.Model); perr == nil {
			defaultProv = pName
		}
	}

	var entries []providerListEntry
	if len(cfg.Providers) > 0 {
		if defaultProv == "" {
			defaultProv = cfg.Providers[0].Name
		}
		for i, p := range cfg.Providers {
			keySource, baseURL := inspectProviderKeySource(ctx, cfg, p)
			proto := p.Protocol
			if proto == "" {
				proto = "auto"
			}
			isDef := (p.Name != "" && p.Name == defaultProv) || (p.Name == "" && i == 0 && defaultProv == "")
			entries = append(entries, providerListEntry{
				Name:      p.Name,
				Protocol:  proto,
				BaseURL:   baseURL,
				APIKeyEnv: p.APIKeyEnv,
				KeySource: keySource,
				Default:   isDef,
			})
		}
	} else if providers, derr := llm.ProvidersForConfig(ctx, cfg); derr == nil {
		for _, p := range providers {
			proto := p.Protocol
			if proto == "" {
				proto = "auto"
			}
			entries = append(entries, providerListEntry{
				Name:      p.Name,
				Protocol:  proto,
				BaseURL:   p.BaseURL,
				KeySource: "magpie",
				Default:   true,
			})
		}
	}

	if *jsonOut {
		if entries == nil {
			entries = []providerListEntry{}
		}
		data, _ := json.MarshalIndent(map[string]any{"providers": entries}, "", "  ")
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "no providers configured (run: margo providers add <name> --url <https://...> --key-stdin, or --preset <deepseek|openai|anthropic|gemini|magpie>)")
		return 0
	}
	for _, e := range entries {
		name := e.Name
		if name == "" {
			name = "(default)"
		}
		defMark := " "
		if e.Default {
			defMark = "*"
		}
		fmt.Fprintf(stdout, "%s %-14s  protocol=%-16s  key=%-18s  url=%s\n", defMark, name, e.Protocol, e.KeySource, e.BaseURL)
	}
	return 0
}

func readKeyFromStdin(stdin io.Reader) (string, error) {
	if stdin == nil {
		return "", errors.New("stdin is unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 16<<10))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("API key read from stdin is empty")
	}
	if strings.ContainsAny(key, "\r\n") {
		return "", errors.New("API key must be a single line")
	}
	return key, nil
}

func runProvidersAdd(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	presetName := fs.String("preset", "", "built-in preset: openai, anthropic, deepseek, gemini, magpie")
	baseURL := fs.String("url", "", "provider base URL (e.g. https://api.example.com/v1)")
	protocol := fs.String("protocol", "", "wire protocol: auto, openai-chat, openai-responses, or anthropic")
	keyEnv := fs.String("key-env", "", "environment variable holding API key")
	keyStdin := fs.Bool("key-stdin", false, "read API key from stdin and store in OS credential store")
	defaultModel := fs.String("model", "", "optional default model ID to set with this provider")
	replace := fs.Bool("replace", false, "update existing provider if name already exists")
	valueFlags := map[string]bool{"preset": true, "url": true, "protocol": true, "key-env": true, "model": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: margo providers add [name] [--preset NAME] [--url URL] [--protocol PROTO] [--key-stdin | --key-env ENV] [--model ID]")
		return 2
	}
	name := ""
	if fs.NArg() == 1 {
		name = strings.TrimSpace(fs.Arg(0))
	}
	var preset providerPreset
	var hasPreset bool
	if *presetName != "" {
		preset, hasPreset = findProviderPreset(*presetName)
		if !hasPreset {
			fmt.Fprintf(stderr, "unknown preset %q (available: openai, anthropic, deepseek, gemini, magpie)\n", *presetName)
			return 2
		}
		if name == "" {
			name = preset.Name
		}
	} else if name != "" && *baseURL == "" {
		preset, hasPreset = findProviderPreset(name)
	}
	if name == "" {
		fmt.Fprintln(stderr, "provider name is required (or pass --preset)")
		return 2
	}

	resolvedURL := strings.TrimSpace(*baseURL)
	if resolvedURL == "" && hasPreset {
		resolvedURL = preset.BaseURL
	}
	resolvedProto := strings.TrimSpace(*protocol)
	if strings.EqualFold(resolvedProto, "auto") {
		resolvedProto = ""
	} else if resolvedProto == "" && hasPreset && *baseURL == "" {
		resolvedProto = preset.Protocol
	}
	resolvedEnv := strings.TrimSpace(*keyEnv)
	if resolvedEnv == "" && hasPreset && !*keyStdin && *baseURL == "" {
		resolvedEnv = preset.APIKeyEnv
	}

	var keyToStore string
	if *keyStdin {
		var err error
		keyToStore, err = readKeyFromStdin(stdin)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}

	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	entry := store.ProviderConfig{
		Name:      name,
		Protocol:  resolvedProto,
		BaseURL:   resolvedURL,
		APIKeyEnv: resolvedEnv,
	}
	if err := entry.Validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	existingIdx := -1
	for i, p := range cfg.Providers {
		if strings.EqualFold(p.Name, name) {
			existingIdx = i
			break
		}
	}
	if existingIdx >= 0 {
		if !*replace {
			fmt.Fprintf(stderr, "provider %q already exists (pass --replace to update)\n", cfg.Providers[existingIdx].Name)
			return 2
		}
		entry.Name = cfg.Providers[existingIdx].Name
		cfg.Providers[existingIdx] = entry
	} else {
		cfg.Providers = append(cfg.Providers, entry)
	}
	if entry.Name == store.LocalMagpieProviderName && keyToStore == "" && entry.APIKeyEnv == "" {
		cfg.AllowLocalMagpie = true
	}
	if m := strings.TrimSpace(*defaultModel); m != "" {
		cfg.Model = llm.FormatModelSelection(entry.Name, m)
	}
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if keyToStore != "" {
		if err := secret.Set(entry.Name, keyToStore); err != nil {
			fmt.Fprintf(stderr, "provider saved, but storing API key in OS credential store failed: %v\n", err)
			return 1
		}
	}
	llm.ResetMagpieCache()
	fmt.Fprintf(stdout, "provider saved: %s (%s)\n", entry.Name, entry.BaseURL)
	if cfg.Model != "" && strings.TrimSpace(*defaultModel) != "" {
		fmt.Fprintf(stdout, "default model saved: %s\n", cfg.Model)
	}
	return 0
}

func runProvidersRemove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keepKey := fs.Bool("keep-key", false, "keep API key in OS credential store")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: margo providers remove <name> [--keep-key]")
		return 2
	}
	name := strings.TrimSpace(fs.Arg(0))
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	idx := slices.IndexFunc(cfg.Providers, func(p store.ProviderConfig) bool {
		return strings.EqualFold(p.Name, name)
	})
	if idx < 0 {
		fmt.Fprintf(stderr, "provider %q not found\n", name)
		return 2
	}
	exactName := cfg.Providers[idx].Name
	cfg.Providers = slices.Delete(cfg.Providers, idx, idx+1)
	remove := secret.Delete
	if *keepKey {
		remove = nil
	}
	_, pending, err := store.SaveConfigWithProviderCleanup(cfg, revision, remove)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	llm.ResetMagpieCache()
	if pending != nil && len(pending.Check()) != 0 {
		msg := helpText{
			"Provider %q was removed. Its stored API key was kept because a provider with the same name in a different case remains. Check the OS credential store before reusing the old name.\n",
			"已移除供应商 %q。由于仍有仅大小写不同的同名供应商，保留了系统密钥。重新使用旧名称前请检查系统凭据库。\n",
			"プロバイダー %q を削除しました。大文字と小文字だけが異なるプロバイダーが残っているため、保存済みキーは保持しました。以前の名前を再利用する前に OS の資格情報を確認してください。\n",
		}
		fmt.Fprintf(stderr, msg[cliHelpLanguage()], exactName)
	}
	if pending != nil && len(pending.Failed()) != 0 {
		msg := helpText{
			"Provider %q was removed and the configuration was saved, but its stored API key could not be deleted. Check the OS credential store before reusing this name.\n",
			"已移除供应商 %q 并保存配置，但未能删除系统凭据库中的密钥。重新使用该名称前请检查系统凭据库。\n",
			"プロバイダー %q を削除して設定を保存しましたが、保存済みキーを削除できませんでした。同じ名前を再利用する前に OS の資格情報を確認してください。\n",
		}
		fmt.Fprintf(stderr, msg[cliHelpLanguage()], exactName)
		return 1
	}
	fmt.Fprintf(stdout, "provider removed: %s\n", exactName)
	return 0
}

func runProvidersSetKey(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers set-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keyStdin := fs.Bool("key-stdin", true, "read API key from stdin")
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 || !*keyStdin {
		fmt.Fprintln(stderr, "usage: margo providers set-key <name> --key-stdin")
		return 2
	}
	name := strings.TrimSpace(fs.Arg(0))
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	idx := slices.IndexFunc(cfg.Providers, func(p store.ProviderConfig) bool {
		return strings.EqualFold(p.Name, name)
	})
	if idx < 0 {
		fmt.Fprintf(stderr, "provider %q not found\n", name)
		return 2
	}
	key, err := readKeyFromStdin(stdin)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	exactName := cfg.Providers[idx].Name
	if err := secret.Set(exactName, key); err != nil {
		fmt.Fprintf(stderr, "could not store API key in OS credential store: %v\n", err)
		return 1
	}
	llm.ResetMagpieCache()
	fmt.Fprintf(stdout, "API key stored in OS credential store for provider %s\n", exactName)
	return 0
}

func runProvidersClearKey(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: margo providers clear-key <name>")
		return 2
	}
	name := strings.TrimSpace(args[0])
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	idx := slices.IndexFunc(cfg.Providers, func(p store.ProviderConfig) bool {
		return strings.EqualFold(p.Name, name)
	})
	if idx < 0 {
		fmt.Fprintf(stderr, "provider %q not found\n", name)
		return 2
	}
	exactName := cfg.Providers[idx].Name
	if err := secret.Delete(exactName); err != nil {
		fmt.Fprintf(stderr, "could not delete API key from OS credential store: %v\n", err)
		return 1
	}
	llm.ResetMagpieCache()
	fmt.Fprintf(stdout, "API key cleared for provider %s\n", exactName)
	return 0
}

func runProvidersTest(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("providers test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	modelFlag := fs.String("model", "", "optional model ID to run a quick system+tool probe")
	valueFlags := map[string]bool{"model": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "usage: margo providers test [name] [--model ID]")
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	targetName := ""
	if fs.NArg() == 1 {
		targetName = strings.TrimSpace(fs.Arg(0))
	}
	var targets []llm.Provider
	for _, p := range providers {
		if targetName == "" || strings.EqualFold(p.Name, targetName) {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		fmt.Fprintf(stderr, "provider %q not found\n", targetName)
		return 2
	}
	failed := false
	for _, p := range targets {
		label := p.Name
		if label == "" {
			label = "(default)"
		}
		models, lerr := llm.ListProviderModels(ctx, p, true)
		if lerr != nil {
			fmt.Fprintf(stdout, "%s: /v1/models unavailable (%v)\n", label, llm.SanitizeErrorText(lerr.Error()))
			if strings.TrimSpace(*modelFlag) == "" {
				failed = true
			}
		} else {
			fmt.Fprintf(stdout, "%s: reachable (%d models listed)\n", label, len(models))
		}
		probeModel := strings.TrimSpace(*modelFlag)
		if probeModel != "" {
			if pName, mID, perr := llm.ParseModelSelection(probeModel); perr == nil && strings.EqualFold(pName, p.Name) {
				probeModel = mID
			}
			results, selected, perr := llm.QuickProbe(ctx, p, probeModel)
			if perr != nil {
				fmt.Fprintf(stdout, "  probe %s: error: %v\n", probeModel, llm.SanitizeErrorText(perr.Error()))
				failed = true
				continue
			}
			ok := false
			for _, r := range results {
				if r.Protocol == selected && r.SystemOK && r.ToolsOK {
					ok = true
				}
				fmt.Fprintf(stdout, "  %s: system=%v tools=%v\n", r.Protocol, r.SystemOK, r.ToolsOK)
			}
			if !ok {
				failed = true
			}
		}
	}
	if failed {
		return 1
	}
	return 0
}
