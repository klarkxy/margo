// Command ptc sends one synthetic investigation request through a configured provider.
package main

import (
	"context"
	"encoding/json"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
	"log"
	"os"
)

func main() {
	var req llm.Request
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		log.Fatal(err)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	ps, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	p, id, err := llm.ResolveModel(req.Model, ps)
	if err != nil {
		log.Fatal(err)
	}
	req.Model = id
	p.Protocol = llm.ProtocolOpenAIChat
	client := llm.Client{Provider: p}
	var events []llm.Event
	for e, err := range client.Stream(ctx, req) {
		if err != nil {
			log.Fatal(err)
		}
		events = append(events, e)
	}
	if err := json.NewEncoder(os.Stdout).Encode(events); err != nil {
		log.Fatal(err)
	}
}
