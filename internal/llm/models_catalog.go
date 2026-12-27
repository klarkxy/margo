package llm

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
)

//go:generate go run ./cmd/genmodels -out models_dev_snapshot.json

//go:embed models_dev_snapshot.json
var embeddedModelsSnapshotJSON []byte

const (
	MetadataSourceConfig   = "config"
	MetadataSourceProvider = "provider"
	MetadataSourceSnapshot = "snapshot"
)

// ModelMetadata holds the consumed model limits and capability flags extracted
// from models.dev or reported by a provider. Missing numeric limits remain 0
// (unknown) and missing boolean capabilities remain nil (unknown).
type ModelMetadata struct {
	ContextWindow    int   `json:"context,omitempty"`
	MaxOutput        int   `json:"output,omitempty"`
	Reasoning        *bool `json:"reasoning,omitempty"`
	ToolCall         *bool `json:"tool_call,omitempty"`
	StructuredOutput *bool `json:"structured_output,omitempty"`
}

func (m ModelMetadata) clone() ModelMetadata {
	return ModelMetadata{
		ContextWindow:    m.ContextWindow,
		MaxOutput:        m.MaxOutput,
		Reasoning:        cloneBoolPtr(m.Reasoning),
		ToolCall:         cloneBoolPtr(m.ToolCall),
		StructuredOutput: cloneBoolPtr(m.StructuredOutput),
	}
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// ModelsSnapshot is the offline embedded catalog snapshot generated from
// models.dev/api.json by internal/llm/cmd/genmodels.
type ModelsSnapshot struct {
	SchemaVersion  int                                 `json:"schema_version"`
	Source         string                              `json:"source"`
	InputSHA256    string                              `json:"input_sha256"`
	RefreshCommand string                              `json:"refresh_command"`
	Providers      map[string]map[string]ModelMetadata `json:"providers"`
}

var (
	defaultSnapshotOnce sync.Once
	defaultSnapshot     *ModelsSnapshot
	defaultSnapshotErr  error

	snapshotOverrideMu sync.RWMutex
	snapshotOverride   *ModelsSnapshot

	testOfficialHostsMu sync.RWMutex
	testOfficialHosts   = map[string]string{}
)

var officialProviderHosts = map[string]string{
	"api.openai.com":                    "openai",
	"api.anthropic.com":                 "anthropic",
	"api.deepseek.com":                  "deepseek",
	"generativelanguage.googleapis.com": "google",
	"api.x.ai":                          "xai",
	"api.mistral.ai":                    "mistral",
	"api.minimax.io":                    "minimax",
	"api.minimax.cn":                    "minimax-cn",
	"api.minimaxi.com":                  "minimax-cn",
	"api.moonshot.ai":                   "moonshotai",
	"api.moonshot.cn":                   "moonshotai-cn",
	"open.bigmodel.cn":                  "zhipuai",
	"api.z.ai":                          "zai",
	"dashscope-intl.aliyuncs.com":       "alibaba",
	"dashscope.aliyuncs.com":            "alibaba-cn",
	"openrouter.ai":                     "openrouter",
	"api.groq.com":                      "groq",
	"api.together.xyz":                  "togetherai",
	"api.fireworks.ai":                  "fireworks-ai",
	"api.cerebras.ai":                   "cerebras",
	"api.cohere.com":                    "cohere",
	"api.cohere.ai":                     "cohere",
	"api.perplexity.ai":                 "perplexity",
}

var officialProviderNameAliases = map[string]string{
	"gemini": "google",
}

// ParseModelsSnapshot validates and parses an offline models.dev snapshot JSON document.
func ParseModelsSnapshot(data []byte) (*ModelsSnapshot, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("models snapshot is empty")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var snap ModelsSnapshot
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("decode models snapshot: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return nil, errors.New("models snapshot contains trailing non-whitespace data")
	}
	if snap.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported models snapshot schema_version %d", snap.SchemaVersion)
	}
	if len(snap.Providers) == 0 {
		return nil, errors.New("models snapshot contains no providers")
	}
	totalModels := 0
	for pid, models := range snap.Providers {
		if strings.TrimSpace(pid) == "" {
			return nil, errors.New("models snapshot contains empty provider ID")
		}
		for mid, meta := range models {
			if strings.TrimSpace(mid) == "" {
				return nil, fmt.Errorf("models snapshot provider %q contains empty model ID", pid)
			}
			if meta.ContextWindow < 0 || meta.MaxOutput < 0 {
				return nil, fmt.Errorf("models snapshot %s/%s has negative limit", pid, mid)
			}
			totalModels++
		}
	}
	if totalModels == 0 {
		return nil, errors.New("models snapshot contains no models")
	}
	return &snap, nil
}

// DefaultModelsSnapshot returns the embedded offline snapshot parsed once at runtime.
func DefaultModelsSnapshot() *ModelsSnapshot {
	defaultSnapshotOnce.Do(func() {
		defaultSnapshot, defaultSnapshotErr = ParseModelsSnapshot(embeddedModelsSnapshotJSON)
	})
	if defaultSnapshotErr != nil {
		panic(fmt.Sprintf("embedded models snapshot invalid: %v", defaultSnapshotErr))
	}
	return defaultSnapshot
}

func activeModelsSnapshot() *ModelsSnapshot {
	snapshotOverrideMu.RLock()
	override := snapshotOverride
	snapshotOverrideMu.RUnlock()
	if override != nil {
		return override
	}
	return DefaultModelsSnapshot()
}

func setModelsSnapshotForTest(snap *ModelsSnapshot) func() {
	snapshotOverrideMu.Lock()
	prev := snapshotOverride
	snapshotOverride = snap
	snapshotOverrideMu.Unlock()
	return func() {
		snapshotOverrideMu.Lock()
		snapshotOverride = prev
		snapshotOverrideMu.Unlock()
	}
}

// SetOfficialProviderHostForTest maps a local httptest server's host:port to
// an official models.dev provider ID during tests without allowing custom
// BaseURL hosts to match official providers in production.
func SetOfficialProviderHostForTest(t testing.TB, rawBaseURL, providerID string) {
	t.Helper()
	if !testing.Testing() {
		panic("SetOfficialProviderHostForTest may only be called from tests")
	}
	u, err := url.Parse(strings.TrimSpace(rawBaseURL))
	if err != nil || u.Host == "" {
		t.Fatalf("invalid test base URL %q: %v", rawBaseURL, err)
	}
	key := strings.ToLower(u.Host)
	pid := strings.ToLower(strings.TrimSpace(providerID))
	testOfficialHostsMu.Lock()
	prev, hadPrev := testOfficialHosts[key]
	testOfficialHosts[key] = pid
	testOfficialHostsMu.Unlock()
	t.Cleanup(func() {
		testOfficialHostsMu.Lock()
		if hadPrev {
			testOfficialHosts[key] = prev
		} else {
			delete(testOfficialHosts, key)
		}
		testOfficialHostsMu.Unlock()
	})
}

// ResolveOfficialProviderID maps a Margo provider to an official models.dev
// provider ID using its BaseURL host. A configured provider with a custom
// unrecognized BaseURL host returns "" even if its user-chosen Name matches an
// official provider ID. Only when BaseURL is empty does lookup fall back to the
// provider Name (or official preset alias) when present in the snapshot.
func ResolveOfficialProviderID(provider Provider) string {
	return activeModelsSnapshot().resolveProviderID(provider)
}

func (s *ModelsSnapshot) resolveProviderID(provider Provider) string {
	if s == nil {
		return ""
	}
	if raw := strings.TrimSpace(provider.BaseURL); raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		if testing.Testing() && u.Host != "" {
			testOfficialHostsMu.RLock()
			pid, ok := testOfficialHosts[strings.ToLower(u.Host)]
			testOfficialHostsMu.RUnlock()
			if ok {
				if mapped, alias := officialProviderNameAliases[pid]; alias {
					pid = mapped
				}
				if _, exists := s.Providers[pid]; exists {
					return pid
				}
				return ""
			}
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if pid, ok := officialProviderHosts[host]; ok {
			if _, exists := s.Providers[pid]; exists {
				return pid
			}
			return ""
		}
		// Never guess an official provider identity from a user-chosen name
		// when BaseURL points to an unrecognized custom gateway or local proxy.
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(provider.Name))
	if name == "" {
		return ""
	}
	if mapped, ok := officialProviderNameAliases[name]; ok {
		name = mapped
	}
	if _, exists := s.Providers[name]; exists {
		return name
	}
	return ""
}

// LookupByProviderID looks up exact model metadata under an explicit official
// models.dev provider ID without cross-provider fallback.
func (s *ModelsSnapshot) LookupByProviderID(providerID, modelID string) (ModelMetadata, bool) {
	if s == nil {
		return ModelMetadata{}, false
	}
	pid := strings.ToLower(strings.TrimSpace(providerID))
	if mapped, ok := officialProviderNameAliases[pid]; ok {
		pid = mapped
	}
	mid := strings.TrimSpace(modelID)
	if pid == "" || mid == "" {
		return ModelMetadata{}, false
	}
	models, ok := s.Providers[pid]
	if !ok {
		return ModelMetadata{}, false
	}
	if meta, found := models[mid]; found {
		return meta.clone(), true
	}
	// Google's OpenAI-compatible /models endpoint prefixes IDs with "models/".
	if pid == "google" {
		if trimmed, ok := strings.CutPrefix(mid, "models/"); ok && trimmed != "" {
			if meta, found := models[trimmed]; found {
				return meta.clone(), true
			}
		}
	}
	return ModelMetadata{}, false
}

// Lookup resolves a Margo Provider and exact upstream model ID against the
// snapshot. Custom/unknown providers and unknown models return found=false.
func (s *ModelsSnapshot) Lookup(provider Provider, modelID string) (ModelMetadata, bool) {
	pid := s.resolveProviderID(provider)
	if pid == "" {
		return ModelMetadata{}, false
	}
	return s.LookupByProviderID(pid, modelID)
}

// LookupModelSnapshot looks up offline metadata for provider + modelID in the
// active embedded models.dev snapshot.
func LookupModelSnapshot(provider Provider, modelID string) (ModelMetadata, bool) {
	return activeModelsSnapshot().Lookup(provider, modelID)
}

// mergeModelMetadata fills only missing fields in base from fallback.
func mergeModelMetadata(base, fallback ModelMetadata) ModelMetadata {
	out := base.clone()
	if out.ContextWindow <= 0 && fallback.ContextWindow > 0 {
		out.ContextWindow = fallback.ContextWindow
	}
	if out.MaxOutput <= 0 && fallback.MaxOutput > 0 {
		out.MaxOutput = fallback.MaxOutput
	}
	if out.Reasoning == nil && fallback.Reasoning != nil {
		out.Reasoning = cloneBoolPtr(fallback.Reasoning)
	}
	if out.ToolCall == nil && fallback.ToolCall != nil {
		out.ToolCall = cloneBoolPtr(fallback.ToolCall)
	}
	if out.StructuredOutput == nil && fallback.StructuredOutput != nil {
		out.StructuredOutput = cloneBoolPtr(fallback.StructuredOutput)
	}
	return out
}

func applyExplicitModelLimits(meta ModelMetadata, contextWindow, maxOutput int) (ModelMetadata, bool) {
	out := meta.clone()
	explicitContext := false
	if contextWindow > 0 {
		out.ContextWindow = contextWindow
		explicitContext = true
	}
	if maxOutput > 0 {
		out.MaxOutput = maxOutput
	}
	return out, explicitContext
}

func enrichProviderModelWithSnapshot(provider Provider, m ProviderModel) ProviderModel {
	hadProviderToolCall := m.ToolCall != nil
	base := ModelMetadata{
		ContextWindow:    m.ContextWindow,
		MaxOutput:        m.MaxOutput,
		Reasoning:        m.Reasoning,
		ToolCall:         m.ToolCall,
		StructuredOutput: m.StructuredOutput,
	}
	if snap, ok := LookupModelSnapshot(provider, m.ID); ok {
		base = mergeModelMetadata(base, snap)
	} else {
		base = base.clone()
	}
	m.ContextWindow = base.ContextWindow
	m.MaxOutput = base.MaxOutput
	m.Reasoning = base.Reasoning
	m.ToolCall = base.ToolCall
	if hadProviderToolCall {
		m.ToolCallSource = MetadataSourceProvider
	} else if m.ToolCall != nil {
		m.ToolCallSource = MetadataSourceSnapshot
	}
	m.StructuredOutput = base.StructuredOutput
	return m
}
