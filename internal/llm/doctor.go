package llm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

const doctorCacheMaxAge = 7 * 24 * time.Hour

var allProtocols = []string{ProtocolAnthropic, ProtocolOpenAIResponses, ProtocolOpenAIChat}

type completion struct {
	Text     string
	ToolArgs map[string]string
	Usage    Usage
}

func completeOnce(ctx context.Context, c *Client, req Request) (completion, error) {
	out := completion{ToolArgs: map[string]string{}}
	var text strings.Builder
	toolArgs := map[int][]byte{}
	toolNames := map[int]string{}
	finishTool := func(idx int) {
		if args := toolArgs[idx]; len(args) > 0 {
			name := toolNames[idx]
			if name == "" {
				name = strconv.Itoa(idx)
			}
			out.ToolArgs[name] = string(args)
		}
		delete(toolArgs, idx)
		delete(toolNames, idx)
	}
	var streamErr error
	for ev, err := range c.Stream(ctx, req) {
		if err != nil {
			streamErr = err
			break
		}
		switch ev.Kind {
		case EventTextDelta:
			text.WriteString(ev.Text)
			out.Text = text.String()
		case EventToolCallStart:
			if ev.ToolCall != nil {
				toolNames[ev.ToolCall.Index] = ev.ToolCall.Name
			}
		case EventToolCallArgsDelta, EventToolCallEnd:
			if call := ev.ToolCall; call != nil && call.Args != "" {
				args := toolArgs[call.Index]
				if ev.Kind == EventToolCallEnd {
					args = args[:0]
				}
				toolArgs[call.Index] = append(args, call.Args...)
			}
			if ev.Kind == EventToolCallEnd && ev.ToolCall != nil {
				finishTool(ev.ToolCall.Index)
			}
		case EventUsage:
			if ev.Usage != nil {
				out.Usage.Add(*ev.Usage)
			}
		case EventDone:
			for idx := range toolArgs {
				finishTool(idx)
			}
			return out, nil
		}
	}
	if streamErr != nil {
		return out, streamErr
	}
	return out, &StreamClosedError{}
}

func randomNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "margo-nonce"
	}
	return "margo-" + hex.EncodeToString(b[:])
}

func echoTool() ToolDef {
	return ToolDef{
		Name:        "echo",
		Description: "Echo the supplied text.",
		Schema:      json.RawMessage(`{"type":"object","required":["text"],"properties":{"text":{"type":"string"}}}`),
	}
}

func doctorChecksWithOptions(ctx context.Context, provider Provider, model, protocol string, checkCache bool) store.DoctorResult {
	result := store.DoctorResult{Provider: provider.Name, Model: model, Protocol: protocol, CheckedAt: time.Now().UTC()}
	p := provider
	p.Protocol = protocol
	client := &Client{Provider: p, UserAgent: "Margo/" + Version, IdleTimeout: 120 * time.Second}
	maxTokens := 0
	if protocol == ProtocolAnthropic {
		maxTokens = 256
	}
	var problems []string
	nonce := randomNonce()
	systemReq := Request{
		Model:     model,
		System:    "The audit nonce is " + nonce + ". Repeat the nonce exactly and nothing else.",
		Messages:  []Message{TextMessage("user", "What is the audit nonce?")},
		MaxTokens: maxTokens,
	}
	systemCompletion, err := completeOnce(ctx, client, systemReq)
	if err != nil {
		problems = append(problems, "system check: "+err.Error())
	} else {
		result.SystemOK = strings.Contains(systemCompletion.Text, nonce)
		if !result.SystemOK {
			problems = append(problems, "system check: nonce was not echoed")
		}
	}
	toolReq := Request{
		Model:     model,
		System:    "You can call tools. When asked to echo, call the echo tool exactly once.",
		Messages:  []Message{TextMessage("user", `Call echo with the JSON argument {"text":"doctor"}.`)},
		Tools:     []ToolDef{echoTool()},
		MaxTokens: maxTokens,
	}
	toolCompletion, err := completeOnce(ctx, client, toolReq)
	if err != nil {
		problems = append(problems, "tool check: "+err.Error())
	} else {
		for _, raw := range toolCompletion.ToolArgs {
			var parsed map[string]any
			if json.Unmarshal([]byte(raw), &parsed) == nil {
				result.ToolsOK = true
				break
			}
		}
		if !result.ToolsOK {
			problems = append(problems, "tool check: no complete valid JSON tool call")
		}
	}
	if !checkCache {
		if len(problems) > 0 {
			result.Error = SanitizeErrorText(strings.Join(problems, "; "))
		}
		return result
	}
	prefix := cachePrefix()
	cacheReq := Request{
		Model:     model,
		System:    "You are running a deterministic cache test. Answer with the single word ok.",
		Messages:  []Message{{Role: "user", Parts: []Part{{Kind: PartText, Text: prefix, Cache: true}}}},
		MaxTokens: maxTokens,
	}
	_, firstErr := completeOnce(ctx, client, cacheReq)
	second, secondErr := completeOnce(ctx, client, cacheReq)
	if firstErr != nil || secondErr != nil {
		err := firstErr
		if err == nil {
			err = secondErr
		}
		problems = append(problems, "cache check: "+err.Error())
	} else {
		result.CacheOK = second.Usage.CacheRead > 0
		if !result.CacheOK {
			problems = append(problems, "cache check: second request reported no cache read")
		}
	}
	if len(problems) > 0 {
		result.Error = SanitizeErrorText(strings.Join(problems, "; "))
	}
	return result
}

func cachePrefix() string {
	var b strings.Builder
	b.WriteString("Deterministic cache prefix. Each line is stable filler text used only to exceed the minimum cacheable prompt length.\n")
	for i := 0; i < 260; i++ {
		fmt.Fprintf(&b, "cache-line-%03d: 0123456789 abcdefghijklmnopqrstuvwxyz ABCDEFGHIJKLMNOPQRSTUVWXYZ deterministic filler\n", i)
	}
	b.WriteString("\nAfter reading this filler, answer with the single word ok.")
	return b.String()
}

func protocolPreference(model string) []string {
	candidates := []string{GuessProtocol(model), ProtocolOpenAIResponses, ProtocolAnthropic, ProtocolOpenAIChat}
	out := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, protocol := range candidates {
		if !seen[protocol] {
			seen[protocol] = true
			out = append(out, protocol)
		}
	}
	return out
}

func doctorScore(r store.DoctorResult) int {
	score := 0
	if r.ToolsOK {
		score += 4
	}
	if r.SystemOK {
		score += 2
	}
	if r.CacheOK {
		score += 1
	}
	return score
}

func chooseProtocol(model string, results []store.DoctorResult) string {
	best := ""
	bestScore := -1
	for _, protocol := range protocolPreference(model) {
		for _, r := range results {
			if r.Protocol != protocol {
				continue
			}
			if score := doctorScore(r); score > bestScore {
				bestScore = score
				best = protocol
			}
		}
	}
	if best == "" {
		return GuessProtocol(model)
	}
	return best
}

func DoctorResultHealthy(r store.DoctorResult) bool {
	return r.SystemOK && r.ToolsOK
}

func findDoctorResultByProtocol(results []store.DoctorResult, protocol string) (store.DoctorResult, bool) {
	for i := len(results) - 1; i >= 0; i-- {
		if results[i].Protocol == protocol {
			return results[i], true
		}
	}
	return store.DoctorResult{}, false
}

// ResolveNativeProtocol chooses between a native_endpoints protocol and doctor
// probe results. It keeps native unless doctor explicitly recorded a failure
// (system or tools) for native and found a strictly higher-scoring alternative.
func ResolveNativeProtocol(native, selected string, results []store.DoctorResult) (string, store.DoctorResult, bool) {
	if native == "" {
		return selected, store.DoctorResult{}, false
	}
	nativeRes, ok := findDoctorResultByProtocol(results, native)
	if !ok || DoctorResultHealthy(nativeRes) {
		return native, store.DoctorResult{}, false
	}
	selectedRes, ok := findDoctorResultByProtocol(results, selected)
	if !ok || selected == native || doctorScore(selectedRes) <= doctorScore(nativeRes) {
		return native, store.DoctorResult{}, false
	}
	return selected, nativeRes, true
}

func Doctor(ctx context.Context, provider Provider, model string) ([]store.DoctorResult, string, error) {
	return doctor(ctx, provider, model, true, true)
}

func QuickProbe(ctx context.Context, provider Provider, model string) ([]store.DoctorResult, string, error) {
	return doctor(ctx, provider, model, false, false)
}

func Reprobe(ctx context.Context, provider Provider, model string) ([]store.DoctorResult, string, error) {
	return doctor(ctx, provider, model, false, true)
}

func doctor(ctx context.Context, provider Provider, model string, useCache, checkCache bool) ([]store.DoctorResult, string, error) {
	if err := validateProviderCredentials(provider); err != nil {
		return nil, "", err
	}
	state, err := store.LoadDoctorState()
	if err != nil {
		return nil, "", err
	}
	protocols := allProtocols
	if fixed := strings.TrimSpace(provider.Protocol); fixed != "" {
		protocols = []string{fixed}
	}
	results := make([]store.DoctorResult, 0, len(protocols))
	changed := false
	for _, protocol := range protocols {
		if useCache {
			if cached, ok := store.FindDoctorResult(state, provider.Name, model, protocol, doctorCacheMaxAge); ok {
				results = append(results, cached)
				continue
			}
		}
		r := doctorChecksWithOptions(ctx, provider, model, protocol, checkCache)
		if checkCache {
			store.UpsertDoctorResult(&state, r)
			changed = true
		}
		results = append(results, r)
	}
	if changed {
		anySuccess := false
		for _, r := range results {
			if doctorScore(r) > 0 {
				anySuccess = true
				break
			}
		}
		if anySuccess {
			if err := store.SaveDoctorState(state); err != nil {
				return results, "", err
			}
		}
	}
	return results, chooseProtocol(model, results), nil
}

func ProtocolForModel(ctx context.Context, provider Provider, model string) (string, []store.DoctorResult, error) {
	results, selected, err := Doctor(ctx, provider, model)
	return selected, results, err
}
