package llm

import (
	"context"
	"fmt"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func ProvidersForConfig(ctx context.Context, cfg store.Config) ([]Provider, error) {
	if len(cfg.Providers) > 0 {
		out := make([]Provider, 0, len(cfg.Providers))
		for _, p := range cfg.Providers {
			out = append(out, Provider{Name: p.Name, Protocol: p.Protocol, BaseURL: p.BaseURL, APIKeyEnv: p.APIKeyEnv})
		}
		return out, nil
	}
	if magpie, ok := DetectMagpie(ctx); ok {
		return []Provider{magpie}, nil
	}
	return nil, fmt.Errorf("no providers configured and no local magpie gateway detected")
}

type ResolvedModel struct {
	Client        *Client
	Provider      Provider
	Model         string
	Protocol      string
	Doctor        []store.DoctorResult
	ContextWindow int
}

func ClientForModel(ctx context.Context, cfg store.Config, model string) (*ResolvedModel, error) {
	providers, err := ProvidersForConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	provider, modelID, err := ResolveModel(model, providers)
	if err != nil {
		return nil, err
	}
	protocol := provider.Protocol
	contextWindow := 0
	if provider.Name == "magpie" {
		if models, err := ListMagpieModels(ctx, provider); err == nil {
			for _, item := range models {
				if item.ID == modelID {
					if protocol == "" {
						protocol = nativeProtocol(modelID, item.NativeEndpoints)
					}
					contextWindow = item.ContextWindow
					break
				}
			}
		}
	}
	var results []store.DoctorResult
	if protocol == "" {
		var err error
		protocol, results, err = ProtocolForModel(ctx, provider, modelID)
		if err != nil {
			return nil, err
		}
	}
	provider.Protocol = protocol
	client := &Client{Provider: provider, UserAgent: "Margo/" + Version, IdleTimeout: 120 * time.Second}
	return &ResolvedModel{Client: client, Provider: provider, Model: modelID, Protocol: protocol, Doctor: results, ContextWindow: contextWindow}, nil
}
