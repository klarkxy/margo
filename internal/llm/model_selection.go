package llm

import (
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

const Version = "0.1.0"

func DefaultModelSelection(modelID string) string {
	if strings.Contains(modelID, "/") {
		return "//" + modelID
	}
	return modelID
}

func FormatModelSelection(provider, modelID string) string {
	if provider == "" {
		return DefaultModelSelection(modelID)
	}
	return provider + "/" + modelID
}

func ParseModelSelection(sel string) (provider, modelID string, err error) {
	return splitModelSelection(sel)
}

func splitModelSelection(model string) (string, string, error) {
	return store.ParseModelSelection(model)
}

func ResolveModel(model string, providers []Provider) (Provider, string, error) {
	if len(providers) == 0 {
		return Provider{}, "", fmt.Errorf("no model provider is configured")
	}
	name, modelID, err := splitModelSelection(model)
	if err != nil {
		return Provider{}, "", err
	}
	if name == "" {
		return providers[0], modelID, nil
	}
	for _, p := range providers {
		if p.Name == name {
			return p, modelID, nil
		}
	}
	// When an unnamed single default provider is configured, treat vendor/model
	// without a "//" escape directly as the upstream model ID.
	if len(providers) == 1 && providers[0].Name == "" {
		return providers[0], model, nil
	}
	return Provider{}, "", store.UnknownModelProvider(name)
}

func GuessProtocol(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	base := lower
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	if strings.Contains(lower, "claude") || strings.Contains(lower, "minimax") {
		return ProtocolAnthropic
	}
	if strings.HasPrefix(base, "gpt-") || strings.HasPrefix(base, "chatgpt-") ||
		strings.HasPrefix(base, "codex") || strings.Contains(base, "-codex") ||
		base == "o1" || strings.HasPrefix(base, "o1-") ||
		base == "o3" || strings.HasPrefix(base, "o3-") ||
		base == "o4" || strings.HasPrefix(base, "o4-") ||
		strings.HasPrefix(base, "computer-use") {
		return ProtocolOpenAIResponses
	}
	return ProtocolOpenAIChat
}
