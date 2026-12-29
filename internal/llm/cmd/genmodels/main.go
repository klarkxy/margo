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
	"net/url"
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
	ID               string    `json:"id"`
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
	sourceLabel := flag.String("source", "", "source label recorded in snapshot metadata (defaults to official URL or sanitized -url)")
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
		InPath:    strings.TrimSpace(*inPath),
		URL:       strings.TrimSpace(*rawURL),
		OutPath:   strings.TrimSpace(*outPath),
		Source:    strings.TrimSpace(*sourceLabel),
		Providers: providers,
		Timeout:   *timeout,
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

// decodeStrictTopObject decodes a single JSON object while rejecting duplicate
// keys at the object level and any trailing non-whitespace tokens.
func decodeStrictTopObject(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string object key")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate JSON key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing non-whitespace content after JSON document")
	}
	return out, nil
}

// validateNoDuplicateJSONKeys recursively checks every JSON object inside raw
// for duplicate keys so a later valid value cannot shadow an earlier invalid one.
func validateNoDuplicateJSONKeys(raw []byte) error {
	type frame struct {
		isObj     bool
		expectKey bool
		seen      map[string]struct{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var stack []frame
	finishValue := func() {
		if n := len(stack); n > 0 && stack[n-1].isObj {
			stack[n-1].expectKey = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n := len(stack); n > 0 && stack[n-1].isObj && stack[n-1].expectKey {
			if delim, ok := tok.(json.Delim); ok && delim == '}' {
				stack = stack[:n-1]
				finishValue()
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			if _, dup := stack[n-1].seen[key]; dup {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			stack[n-1].seen[key] = struct{}{}
			stack[n-1].expectKey = false
			continue
		}
		switch d := tok.(type) {
		case json.Delim:
			switch d {
			case '{':
				stack = append(stack, frame{isObj: true, expectKey: true, seen: make(map[string]struct{})})
			case '[':
				stack = append(stack, frame{isObj: false})
			case '}', ']':
				if len(stack) == 0 {
					return fmt.Errorf("unexpected JSON delimiter %q", d)
				}
				stack = stack[:len(stack)-1]
				finishValue()
			}
		default:
			finishValue()
		}
	}
}

func sanitizeSourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.TrimSpace(raw)
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func resolveMetadataLabels(opts generateOptions) (source, refreshCmd string) {
	source = strings.TrimSpace(opts.Source)
	refreshCmd = strings.TrimSpace(opts.RefreshCommand)
	customRemote := opts.InPath == "" && opts.URL != "" && opts.URL != defaultSourceURL
	sanitizedURL := ""
	if customRemote {
		sanitizedURL = sanitizeSourceURL(opts.URL)
	}
	if source == "" {
		if sanitizedURL != "" {
			source = sanitizedURL
		} else {
			source = defaultSourceURL
		}
	}
	if refreshCmd == "" {
		if sanitizedURL != "" {
			refreshCmd = fmt.Sprintf("go run ./internal/llm/cmd/genmodels -url %s -out internal/llm/models_dev_snapshot.json", sanitizedURL)
		} else {
			refreshCmd = defaultRefreshCommand
		}
	}
	return source, refreshCmd
}

func buildSnapshot(raw []byte, opts generateOptions) ([]byte, snapshotDoc, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, snapshotDoc{}, errors.New("input is empty")
	}
	catalog, err := decodeStrictTopObject(raw)
	if err != nil {
		return nil, snapshotDoc{}, fmt.Errorf("decode catalog JSON: %w", err)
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
		trimmedProv := bytes.TrimSpace(rawProv)
		if len(trimmedProv) == 0 || trimmedProv[0] != '{' {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q definition must be a JSON object", pid)
		}
		if err := validateNoDuplicateJSONKeys(trimmedProv); err != nil {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q: %w", pid, err)
		}
		var prov rawProvider
		if err := json.Unmarshal(trimmedProv, &prov); err != nil {
			return nil, snapshotDoc{}, fmt.Errorf("decode provider %q: %w", pid, err)
		}
		trimmedModels := bytes.TrimSpace(prov.Models)
		if len(trimmedModels) == 0 || trimmedModels[0] != '{' {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q models field must be a non-empty JSON object", pid)
		}
		rawModels, err := decodeStrictTopObject(trimmedModels)
		if err != nil {
			return nil, snapshotDoc{}, fmt.Errorf("decode provider %q models: %w", pid, err)
		}
		if len(rawModels) == 0 {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q contains no models", pid)
		}
		modelIDs := make([]string, 0, len(rawModels))
		for mid := range rawModels {
			modelIDs = append(modelIDs, mid)
		}
		slices.Sort(modelIDs)

		extracted := make(map[string]snapshotModel, len(modelIDs))
		for _, mid := range modelIDs {
			if mid == "" || strings.TrimSpace(mid) != mid {
				return nil, snapshotDoc{}, fmt.Errorf("provider %q contains empty or whitespace-padded model ID %q", pid, mid)
			}
			rawEntry := bytes.TrimSpace(rawModels[mid])
			if len(rawEntry) == 0 || rawEntry[0] != '{' {
				return nil, snapshotDoc{}, fmt.Errorf("model %s/%s definition must be a JSON object", pid, mid)
			}
			var rm rawModel
			if err := json.Unmarshal(rawEntry, &rm); err != nil {
				return nil, snapshotDoc{}, fmt.Errorf("decode %s/%s: %w", pid, mid, err)
			}
			if rm.ID != "" && rm.ID != mid {
				return nil, snapshotDoc{}, fmt.Errorf("model %s/%s has mismatched embedded id %q", pid, mid, rm.ID)
			}
			entry, err := extractModel(pid, mid, rm)
			if err != nil {
				return nil, snapshotDoc{}, err
			}
			if entry.empty() {
				continue
			}
			extracted[mid] = entry
		}
		if len(extracted) == 0 {
			return nil, snapshotDoc{}, fmt.Errorf("provider %q yielded no usable models", pid)
		}
		outProviders[pid] = extracted
		totalModels += len(extracted)
	}

	if len(outProviders) == 0 || totalModels == 0 {
		return nil, snapshotDoc{}, errors.New("no valid models extracted for allowed official providers")
	}

	source, refreshCmd := resolveMetadataLabels(opts)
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
	if err := tmp.Chmod(0o644); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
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
