package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func isOpaqueHex16(s string) bool {
	if len(s) != wireHashHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func assertNoSecretLeak(t *testing.T, fp WireFingerprint, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(fp)
	if err != nil {
		t.Fatalf("marshal fingerprint: %v", err)
	}
	blob := string(raw)
	for _, secret := range secrets {
		if secret != "" && strings.Contains(blob, secret) {
			t.Fatalf("wire fingerprint leaked secret %q in %s", secret, blob)
		}
	}
	if !isOpaqueHex16(fp.SystemToolsHash) || !isOpaqueHex16(fp.PrefixHash) || !isOpaqueHex16(fp.ControlHash) {
		t.Fatalf("expected 16-char opaque hex hashes, got sys=%q prefix=%q ctrl=%q", fp.SystemToolsHash, fp.PrefixHash, fp.ControlHash)
	}
	for i, h := range fp.ItemHashes {
		if !isOpaqueHex16(h) {
			t.Fatalf("ItemHashes[%d] = %q, want 16-char hex", i, h)
		}
	}
	if fp.Controls.PromptCacheKeyHash != "" && !isOpaqueHex16(fp.Controls.PromptCacheKeyHash) {
		t.Fatalf("PromptCacheKeyHash = %q, want 16-char hex", fp.Controls.PromptCacheKeyHash)
	}
}

func consumeFakeStream(t *testing.T, client *Client, ctx context.Context, req Request) {
	t.Helper()
	for _, err := range client.Stream(ctx, req) {
		if err != nil {
			t.Fatalf("stream error: %v", err)
		}
	}
}

func testWireTools() []ToolDef {
	return []ToolDef{{
		Name:        "read_file",
		Description: "Read a file from the repository",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}}
}

func TestWireFingerprintOpenAIChatPrefixControlAndFallback(t *testing.T) {
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)

	var mu sync.Mutex
	rejectCacheKey := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reject := rejectCacheKey
		mu.Unlock()
		if reject && strings.Contains(string(body), `"prompt_cache_key"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","param":"prompt_cache_key","message":"Unknown parameter: 'prompt_cache_key'."}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	const (
		secretSys     = "SUPER_SECRET_SYSTEM_PROMPT_TEXT"
		secretUser    = "SENSITIVE_REPO_SOURCE_CODE_SNIPPET"
		secretSession = "raw-session-key-0123456789abcdef"
		secretAPIKey  = "sk-test-secret-api-key-9999"
	)

	client := &Client{
		Provider: Provider{
			Name:     "acme-chat",
			Protocol: ProtocolOpenAIChat,
			BaseURL:  server.URL,
			APIKey:   secretAPIKey,
		},
	}

	capture := func(req Request) WireFingerprint {
		var got WireFingerprint
		ctx := WithWireFingerprintObserver(t.Context(), func(fp WireFingerprint) {
			got = fp
		})
		consumeFakeStream(t, client, ctx, req)
		assertNoSecretLeak(t, got, secretSys, secretUser, secretSession, secretAPIKey)
		return got
	}

	turn1Req := Request{
		Model:     "acme/model-chat",
		System:    secretSys,
		Tools:     testWireTools(),
		Effort:    "high",
		SessionID: secretSession,
		MaxTokens: 4096,
		Messages: []Message{
			TextMessage("user", secretUser),
		},
	}
	fp1 := capture(turn1Req)

	// Turn 2 appends assistant + tool_result: prefix must match Turn 1 byte-for-byte.
	turn2Req := turn1Req
	turn2Req.Messages = append(slices.Clone(turn1Req.Messages),
		Message{Role: "assistant", Parts: []Part{{Kind: PartToolUse, ToolUse: &ToolUse{ID: "call_1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}}}},
		Message{Role: "user", Parts: []Part{{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "call_1", Content: "package a"}}}},
	)
	fp2 := capture(turn2Req)
	drift12 := fp2.ComparePrev(fp1)
	if !drift12.Comparable || drift12.PrefixChanged || drift12.ControlChanged {
		t.Fatalf("expected stable prefix and control across Turn 1->2, got %+v", drift12)
	}
	if fp1.SystemToolsHash != fp2.SystemToolsHash || fp1.SharedPrefixHash() != fp2.SharedPrefixHash() {
		t.Fatalf("expected identical L0 and shared prefix hashes: fp1=%+v fp2=%+v", fp1, fp2)
	}

	// Control-only change (tool_choice="none" + effort="low"): flips ControlHash, keeps PrefixHash intact.
	turn3Req := turn2Req
	turn3Req.ToolChoice = ToolChoiceNone
	turn3Req.Effort = "low"
	fp3 := capture(turn3Req)
	drift23 := fp3.ComparePrev(fp2)
	if !drift23.Comparable || drift23.PrefixChanged || !drift23.ControlChanged {
		t.Fatalf("expected control-only drift, got %+v", drift23)
	}
	if !slices.Contains(drift23.ControlDiff, "tool_choice") || !slices.Contains(drift23.ControlDiff, "effort") {
		t.Fatalf("expected tool_choice and effort in ControlDiff, got %v", drift23.ControlDiff)
	}

	// Mutating an earlier user message must flag wire prefix drift ("messages").
	turn4Req := turn2Req
	turn4Req.Messages = slices.Clone(turn2Req.Messages)
	turn4Req.Messages[0] = TextMessage("user", secretUser+" MUTATED")
	fp4 := capture(turn4Req)
	drift24 := fp4.ComparePrev(fp2)
	if !drift24.Comparable || !drift24.PrefixChanged || drift24.PrefixDriftScope != "messages" || drift24.ControlChanged {
		t.Fatalf("expected messages prefix drift without control drift, got %+v", drift24)
	}

	// Compatibility retry dropping prompt_cache_key must record final post-retry control drift ("cache_key").
	mu.Lock()
	rejectCacheKey = true
	mu.Unlock()
	fp5 := capture(turn2Req)
	drift25 := fp5.ComparePrev(fp2)
	if !drift25.Comparable || drift25.PrefixChanged || !drift25.ControlChanged || !slices.Contains(drift25.ControlDiff, "cache_key") {
		t.Fatalf("expected cache_key control drift after fallback, got %+v", drift25)
	}
}

func TestWireFingerprintOpenAIResponsesAndDeterministicKeyOrder(t *testing.T) {
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)

	var mu sync.Mutex
	var rawBodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		rawBodies = append(rawBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":10}}}\n\n"))
	}))
	defer server.Close()

	const (
		secretSys     = "SECRET_RESPONSES_INSTRUCTIONS"
		secretRepo    = "SECRET_REPO_CONTEXT_L1"
		secretChange  = "SECRET_CHANGE_CONTEXT_L2"
		secretSession = "responses-session-secret-xyz"
		secretAPIKey  = "sk-responses-secret-key"
	)

	client := &Client{
		Provider: Provider{
			Name:     "acme-resp",
			Protocol: ProtocolOpenAIResponses,
			BaseURL:  server.URL,
			APIKey:   secretAPIKey,
		},
	}

	capture := func(req Request) WireFingerprint {
		var got WireFingerprint
		ctx := WithWireFingerprintObserver(t.Context(), func(fp WireFingerprint) {
			got = fp
		})
		consumeFakeStream(t, client, ctx, req)
		assertNoSecretLeak(t, got, secretSys, secretRepo, secretChange, secretSession, secretAPIKey)
		return got
	}

	// Turn 1 with Effort=="" (previously skipped patchResponsesRequestBody) vs Turn 2 with phase patch:
	// top-level JSON key order must be identical and deterministic!
	sharedMsg0 := Message{
		Role: "user",
		Parts: []Part{
			{Kind: PartText, Text: secretRepo},
			{Kind: PartText, Text: secretChange, Cache: true},
			{Kind: PartText, Text: "direction 1 task"},
		},
	}
	reqNoEffort1 := Request{
		Model:     "acme/model-resp",
		System:    secretSys,
		Tools:     testWireTools(),
		Effort:    "",
		SessionID: secretSession,
		Messages:  []Message{sharedMsg0},
	}
	fpNoEff1 := capture(reqNoEffort1)

	reqNoEffort2 := reqNoEffort1
	reqNoEffort2.Messages = []Message{
		sharedMsg0,
		{Role: "assistant", Parts: []Part{{Kind: PartText, Text: "working", Phase: "commentary", PhaseProto: ProtocolOpenAIResponses, PhaseModel: "acme/model-resp"}}},
		TextMessage("user", "continue"),
	}
	fpNoEff2 := capture(reqNoEffort2)

	// Verify top-level JSON keys appeared in identical alphabetical order on Turn 1 and Turn 2!
	mu.Lock()
	body1, body2 := string(rawBodies[0]), string(rawBodies[1])
	mu.Unlock()
	for _, pair := range [][2]string{{"\"include\"", "\"input\""}, {"\"input\"", "\"instructions\""}, {"\"instructions\"", "\"model\""}, {"\"model\"", "\"prompt_cache_key\""}, {"\"prompt_cache_key\"", "\"store\""}} {
		i1a, i1b := strings.Index(body1, pair[0]), strings.Index(body1, pair[1])
		i2a, i2b := strings.Index(body2, pair[0]), strings.Index(body2, pair[1])
		if i1a < 0 || i1b < 0 || i1a >= i1b || i2a < 0 || i2b < 0 || i2a >= i2b {
			t.Fatalf("non-deterministic top-level key order for %v:\nbody1=%s\nbody2=%s", pair, body1, body2)
		}
	}

	driftNoEff := fpNoEff2.ComparePrev(fpNoEff1)
	if !driftNoEff.Comparable || driftNoEff.PrefixChanged || driftNoEff.ControlChanged {
		t.Fatalf("expected stable Responses prefix and control when Effort==\"\", got %+v", driftNoEff)
	}

	// Sibling direction 2 shares L0+L1+L2 via splitResponsesReviewPrefix -> identical SharedPrefixHash!
	reqSibling := reqNoEffort1
	reqSibling.Messages = []Message{{
		Role: "user",
		Parts: []Part{
			{Kind: PartText, Text: secretRepo},
			{Kind: PartText, Text: secretChange, Cache: true},
			{Kind: PartText, Text: "direction 2 task"},
		},
	}}
	fpSibling := capture(reqSibling)
	if fpSibling.SystemToolsHash != fpNoEff1.SystemToolsHash || fpSibling.SharedPrefixHash() != fpNoEff1.SharedPrefixHash() {
		t.Fatalf("siblings sharing L0+L1+L2 must share SystemToolsHash and SharedPrefixHash: d1=%+v d2=%+v", fpNoEff1, fpSibling)
	}
	if fpSibling.PrefixHash == fpNoEff1.PrefixHash {
		t.Fatalf("siblings with distinct direction tasks must have distinct full PrefixHash")
	}

	// Adding Effort="high" flips ControlHash ("effort") without changing prefix!
	reqHigh := reqNoEffort1
	reqHigh.Effort = "high"
	fpHigh := capture(reqHigh)
	driftEffort := fpHigh.ComparePrev(fpNoEff1)
	if !driftEffort.Comparable || driftEffort.PrefixChanged || !driftEffort.ControlChanged || !slices.Contains(driftEffort.ControlDiff, "effort") {
		t.Fatalf("expected effort-only control drift, got %+v", driftEffort)
	}
}

func TestWireFingerprintAnthropicMovingBreakpointAndControls(t *testing.T) {
	ResetRejectedFieldsForTest()
	t.Cleanup(ResetRejectedFieldsForTest)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"acme/claude\",\"usage\":{\"input_tokens\":50,\"output_tokens\":0}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		))
	}))
	defer server.Close()

	const (
		secretSys    = "SECRET_ANTHROPIC_SYSTEM_PROMPT"
		secretUser   = "SECRET_ANTHROPIC_CODE_BLOCK"
		secretAPIKey = "sk-ant-secret-key-8888"
	)

	client := &Client{
		Provider: Provider{
			Name:     "acme-anthropic",
			Protocol: ProtocolAnthropic,
			BaseURL:  server.URL,
			APIKey:   secretAPIKey,
		},
	}

	capture := func(req Request) WireFingerprint {
		var got WireFingerprint
		ctx := WithWireFingerprintObserver(t.Context(), func(fp WireFingerprint) {
			got = fp
		})
		consumeFakeStream(t, client, ctx, req)
		assertNoSecretLeak(t, got, secretSys, secretUser, secretAPIKey)
		return got
	}

	turn1 := Request{
		Model:     "acme/claude-sonnet",
		System:    secretSys,
		Tools:     testWireTools(),
		Effort:    "medium",
		MaxTokens: 16384,
		Messages: []Message{{
			Role: "user",
			Parts: []Part{
				{Kind: PartText, Text: secretUser, Cache: true},
				{Kind: PartText, Text: "initial task"},
			},
		}},
	}
	fp1 := capture(turn1)

	// Turn 2 appends assistant tool_use + user tool_result, moving the trailing
	// cache_control breakpoint off Turn 1's "initial task" block onto the new
	// tool_result block. Prefix and control hashes must BOTH stay stable!
	turn2 := turn1
	turn2.Messages = append(slices.Clone(turn1.Messages),
		Message{Role: "assistant", Parts: []Part{
			{Kind: PartReasoning, Reasoning: &ReasoningBlock{Protocol: ProtocolAnthropic, Text: "step", Signature: "sig1"}},
			{Kind: PartToolUse, ToolUse: &ToolUse{ID: "tu_1", Name: "read_file", Args: json.RawMessage(`{"path":"a.go"}`)}},
		}},
		Message{Role: "user", Parts: []Part{
			{Kind: PartToolResult, ToolResult: &ToolResult{ToolUseID: "tu_1", Content: "package a"}},
		}},
	)
	fp2 := capture(turn2)
	drift12 := fp2.ComparePrev(fp1)
	if !drift12.Comparable || drift12.PrefixChanged || drift12.ControlChanged {
		t.Fatalf("expected stable Anthropic prefix and control across moving trailing breakpoint, got %+v", drift12)
	}

	// Changing Effort from "medium" to "high" flips ControlHash ("effort") without changing prefix!
	turn3 := turn2
	turn3.Effort = "high"
	turn3.MaxTokens = 32768
	fp3 := capture(turn3)
	drift23 := fp3.ComparePrev(fp2)
	if !drift23.Comparable || drift23.PrefixChanged || !drift23.ControlChanged {
		t.Fatalf("expected control-only drift when changing Anthropic thinking budget, got %+v", drift23)
	}
	if !slices.Contains(drift23.ControlDiff, "effort") || !slices.Contains(drift23.ControlDiff, "max_tokens") {
		t.Fatalf("expected effort and max_tokens in ControlDiff, got %v", drift23.ControlDiff)
	}

	// Mutating system prompt flips PrefixChanged with scope "system_tools".
	turn4 := turn2
	turn4.System = secretSys + " edited"
	fp4 := capture(turn4)
	drift24 := fp4.ComparePrev(fp2)
	if !drift24.Comparable || !drift24.PrefixChanged || drift24.PrefixDriftScope != "system_tools" {
		t.Fatalf("expected system_tools prefix drift, got %+v", drift24)
	}

	// Dropping an earlier pinned cache_control breakpoint while keeping only
	// the trailing breakpoint must flip ControlHash ("cache_control") without
	// claiming the request was unchanged.
	bodyWithPinned := []byte(`{"model":"acme/claude-sonnet","max_tokens":16384,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"l1"},{"type":"text","text":"l2","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"text","text":"a1"}]},{"role":"user","content":[{"type":"text","text":"u2","cache_control":{"type":"ephemeral"}}]}]}`)
	bodyDroppedPinned := []byte(`{"model":"acme/claude-sonnet","max_tokens":16384,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"l1"},{"type":"text","text":"l2"}]},{"role":"assistant","content":[{"type":"text","text":"a1"}]},{"role":"user","content":[{"type":"text","text":"u2","cache_control":{"type":"ephemeral"}}]}]}`)
	fpPinned, ok1 := ComputeWireFingerprint(ProtocolAnthropic, bodyWithPinned)
	fpDropped, ok2 := ComputeWireFingerprint(ProtocolAnthropic, bodyDroppedPinned)
	if !ok1 || !ok2 {
		t.Fatalf("expected valid Anthropic fingerprints: ok1=%v ok2=%v", ok1, ok2)
	}
	driftPinned := fpDropped.ComparePrev(fpPinned)
	if !driftPinned.Comparable || driftPinned.PrefixChanged || !driftPinned.ControlChanged || !slices.Contains(driftPinned.ControlDiff, "cache_control") {
		t.Fatalf("expected cache_control drift when pinned prefix breakpoint disappears, got %+v", driftPinned)
	}
}

func TestWireFingerprintTruncationDetection(t *testing.T) {
	body2 := []byte(`{"model":"acme/m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`)
	body1 := []byte(`{"model":"acme/m","messages":[{"role":"system","content":"sys"},{"role":"user","content":"u1"}]}`)

	fpLong, ok := ComputeWireFingerprint(ProtocolOpenAIChat, body2)
	if !ok {
		t.Fatal("expected valid fpLong")
	}
	fpShort, ok := ComputeWireFingerprint(ProtocolOpenAIChat, body1)
	if !ok {
		t.Fatal("expected valid fpShort")
	}
	drift := fpShort.ComparePrev(fpLong)
	if !drift.Comparable || !drift.PrefixChanged || drift.PrefixDriftScope != "truncated" || drift.MatchedPrefixItems != 1 {
		t.Fatalf("expected truncated prefix drift with 1 matched item, got %+v", drift)
	}
}
