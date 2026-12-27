package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	defaultSourceURL      = "https://models.dev/api.json"
	defaultOutputPath     = "models_dev_snapshot.json"
	defaultRefreshCommand = "go generate ./internal/llm"
	snapshotSchemaVersion = 1
	maxInputBytes         = 64 << 20
)

// officialProviderIDs is the curated allowlist of official models.dev provider
// IDs retained in Margo's offline snapshot.
var officialProviderIDs = []string{
	"alibaba",
	"alibaba-cn",
	"anthropic",
	"cerebras",
	"cohere",
	"deepseek",
	"fireworks-ai",
	"google",
	"groq",
	"minimax",
	"minimax-cn",
	"mistral",
	"moonshotai",
	"moonshotai-cn",
	"openai",
	"openrouter",
	"perplexity",
	"togetherai",
	"xai",
	"zai",
	"zhipuai",
}

type rawProvider struct {
	Models json.RawMessage `json:"models"`
}

type rawModel struct {
	Limit            *rawLimit `json:"limit"`
	Reasoning        *bool     `json:"reasoning"`
	ToolCall         *bool     `json:"tool_call"`
	StructuredOutput *bool     `json:"structured_output"`
}

type rawLimit struct {
	Context *int `json:"context"`
	Output  *int `json:"output"`
}

type snapshotModel struct {
	ContextWindow    int   `json:"context,omitempty"`
	MaxOutput        int   `json:"output,omitempty"`
	Reasoning        *bool `json:"reasoning,omitempty"`
	ToolCall         *bool `json:"tool_call,omitempty"`
	StructuredOutput *bool `json:"structured_output,omitempty"`
}

func (m snapshotModel) empty() bool {
	return m.ContextWindow <= 0 &&
		m.MaxOutput <= 0 &&
		m.Reasoning == nil &&
		m.ToolCall == nil &&
		m.StructuredOutput == nil
}

type snapshotDoc struct {
	SchemaVersion  int                                 `json:"schema_version"`
	Source         string                              `json:"source"`
	InputSHA256    string                              `json:"input_sha256"`
	RefreshCommand string                              `json:"refresh_command"`
	Providers      map[string]map[string]snapshotModel `json:"providers"`
}

type generateOptions struct {
	InPath         string
	URL            string
	OutPath        string
	Source         string
	RefreshCommand string
	Providers      []string
	Timeout        time.Duration
	HTTPClient     *http.Client
}

func main() {
	inPath := flag.String("in", "", "path to local models.dev api.json (reads -url when empty)")
	rawURL := flag.String("url", defaultSourceURL, "URL to fetch models.dev api.json when -in is empty")
	outPath := flag.String("out", defaultOutputPath, "output path for the compact embedded snapshot JSON")
	sourceLabel := flag.String("source", defaultSourceURL, "source label recorded in snapshot metadata")
	providersFlag := flag.String("providers", "", "optional comma-separated official provider IDs override")
	timeout := flag.Duration("timeout", 30*time.Second, "HTTP fetch timeout when reading -url")
	flag.Parse()

	var providers []string
	if trimmed := strings.TrimSpace(*providersFlag); trimmed != "" {
		for _, part := range strings.Split(trimmed, ",") {
			if id := strings.ToLower(strings.TrimSpace(part)); id != "" {
				providers = append(providers, id)
			}
		}
	}

	opts := generateOptions{
		InPath:         strings.TrimSpace(*inPath),
		URL:            strings.TrimSpace(*rawURL),
		OutPath:        strings.TrimSpace(*outPath),
		Source:         strings.TrimSpace(*sourceLabel),
		RefreshCommand: defaultRefreshCommand,
		Providers:      providers,
		Timeout:        *timeout,
	}
	stats, err := run(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "genmodels: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s (%d providers, %d models, %d bytes)\n", opts.OutPath, stats.Providers, stats.Models, stats.Bytes)
}

type snapshotStats struct {
	Providers int
	Models    int
	Bytes     int
}

func run(ctx context.Context, opts generateOptions) (snapshotStats, error) {
	if strings.TrimSpace(opts.OutPath) == "" {
		return snapshotStats{}, errors.New("output path must not be empty")
	}
	raw, err := readInput(ctx, opts)
	if err != nil {
		return snapshotStats{}, err
	}
	data, doc, err := buildSnapshot(raw, opts)
	if err != nil {
		return snapshotStats{}, err
	}
	if err := writeFileAtomic(opts.OutPath, data); err != nil {
		return snapshotStats{}, err
	}
	totalModels := 0
	for _, models := range doc.Providers {
		totalModels += len(models)
	}
	return snapshotStats{
		Providers: len(doc.Providers),
		Models:    totalModels,
		Bytes:     len(data),
	}, nil
}

func readInput(ctx context.Context, opts generateOptions) ([]byte, error) {
	if opts.InPath != "" {
		f, err := os.Open(opts.InPath)
		if err != nil {
			return nil, fmt.Errorf("open input %q: %w", opts.InPath, err)
		}
		defer f.Close()
		return readBounded(f, opts.InPath)
	}
	targetURL := opts.URL
	if targetURL == "" {
		targetURL = defaultSourceURL
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request for %q: %w", targetURL, err)
	}
	req.Header.Set("Accept", "application/json")
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %q: %w", targetURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %q: unexpected HTTP status %d", targetURL, resp.StatusCode)
	}
	return readBounded(resp.Body, targetURL)
}

func readBounded(r io.Reader, label string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", label, err)
	}
	if len(data) > maxInputBytes {
		return nil, fmt.Errorf("input %q exceeded %d bytes limit", label, maxInputBytes)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("input %q is empty", label)
	}
	return data, nil
}

func buildSnapshot(raw []byte, opts generateOptions) ([]byte, snapshotDoc, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, snapshotDoc{}, errors.New("input is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var catalog map[string]json.RawMessage
	if err := dec.Decode(&catalog); err != nil {
		return nil, snapshotDoc{}, fmt.Errorf("decode catalog JSON: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, snapshotDoc{}, errors.New("catalog JSON has trailing non-whitespace content")
	}
	if len(catalog) == 0 {
		return nil, snapshotDoc{}, errors.New("catalog JSON contains no providers")
	}

	allow := normalizeAllowlist(opts.Providers)
	if len(allow) == 0 {
		return nil, snapshotDoc{}, errors.New("provider allowlist is empty")
	}

	outProviders := make(map[string]map[string]snapshotModel, len(allow))
	totalModels := 0
	for _, pid := range allow {
		rawProv, ok := catalog[pid]
		if !ok {
			continue
		}
		if len(bytes.TrimSpace(rawProv)) == 0 || string(bytes.TrimSpace(rawProv)) == "null" {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q has null or empty definition", pid)
		}
		var prov rawProvider
		if err := json.Unmarshal(rawProv, &prov); err != nil {
			return nil, snapshotDoc{}, fmt.Errorf("decode provider %q: %w", pid, err)
		}
		trimmedModels := bytes.TrimSpace(prov.Models)
		if len(trimmedModels) == 0 || string(trimmedModels) == "null" {
			continue
		}
		var rawModels map[string]json.RawMessage
		if err := json.Unmarshal(trimmedModels, &rawModels); err != nil {
			return nil, snapshotDoc{}, fmt.Errorf("decode provider %q models: %w", pid, err)
		}
		if len(rawModels) == 0 {
			continue
		}
		modelIDs := make([]string, 0, len(rawModels))
		for mid := range rawModels {
			modelIDs = append(modelIDs, mid)
		}
		slices.Sort(modelIDs)

		extracted := make(map[string]snapshotModel, len(modelIDs))
		for _, mid := range modelIDs {
			cleanID := strings.TrimSpace(mid)
			if cleanID == "" {
				continue
			}
			var rm rawModel
			if err := json.Unmarshal(rawModels[mid], &rm); err != nil {
				return nil, snapshotDoc{}, fmt.Errorf("decode %s/%s: %w", pid, mid, err)
			}
			entry, err := extractModel(pid, cleanID, rm)
			if err != nil {
				return nil, snapshotDoc{}, err
			}
			if entry.empty() {
				continue
			}
			extracted[cleanID] = entry
		}
		if len(extracted) > 0 {
			outProviders[pid] = extracted
			totalModels += len(extracted)
		}
	}

	if len(outProviders) == 0 || totalModels == 0 {
		return nil, snapshotDoc{}, errors.New("no valid models extracted for allowed official providers")
	}

	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = defaultSourceURL
	}
	refreshCmd := strings.TrimSpace(opts.RefreshCommand)
	if refreshCmd == "" {
		refreshCmd = defaultRefreshCommand
	}
	sum := sha256.Sum256(raw)
	doc := snapshotDoc{
		SchemaVersion:  snapshotSchemaVersion,
		Source:         source,
		InputSHA256:    hex.EncodeToString(sum[:]),
		RefreshCommand: refreshCmd,
		Providers:      outProviders,
	}

	data, err := marshalDeterministic(doc)
	if err != nil {
		return nil, snapshotDoc{}, err
	}
	var roundTrip snapshotDoc
	if err := json.Unmarshal(data, &roundTrip); err != nil {
		return nil, snapshotDoc{}, fmt.Errorf("round-trip verify snapshot: %w", err)
	}
	return data, doc, nil
}

func extractModel(providerID, modelID string, rm rawModel) (snapshotModel, error) {
	var out snapshotModel
	if rm.Limit != nil {
		if rm.Limit.Context != nil {
			if *rm.Limit.Context < 0 {
				return snapshotModel{}, fmt.Errorf("model %s/%s has negative context limit %d", providerID, modelID, *rm.Limit.Context)
			}
			if *rm.Limit.Context > 0 {
				out.ContextWindow = *rm.Limit.Context
			}
		}
		if rm.Limit.Output != nil {
			if *rm.Limit.Output < 0 {
				return snapshotModel{}, fmt.Errorf("model %s/%s has negative output limit %d", providerID, modelID, *rm.Limit.Output)
			}
			if *rm.Limit.Output > 0 {
				out.MaxOutput = *rm.Limit.Output
			}
		}
	}
	if rm.Reasoning != nil {
		v := *rm.Reasoning
		out.Reasoning = &v
	}
	if rm.ToolCall != nil {
		v := *rm.ToolCall
		out.ToolCall = &v
	}
	if rm.StructuredOutput != nil {
		v := *rm.StructuredOutput
		out.StructuredOutput = &v
	}
	return out, nil
}

func normalizeAllowlist(override []string) []string {
	src := officialProviderIDs
	if len(override) > 0 {
		src = override
	}
	out := make([]string, 0, len(src))
	seen := make(map[string]struct{}, len(src))
	for _, raw := range src {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func marshalDeterministic(doc snapshotDoc) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode snapshot JSON: %w", err)
	}
	out := bytes.ReplaceAll(buf.Bytes(), []byte("\r\n"), []byte("\n"))
	if len(out) == 0 || out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return out, nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create output directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".models-snapshot-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %q: %w", path, err)
	}
	cleanup = false
	return nil
}
