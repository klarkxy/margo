package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestProvidersCLIAddSetKeyListTestAndRemove(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	var modelCalls, chatCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			modelCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4.1-flash","tool_call":true,"context_window":128000},{"id":"claude-opus-5.5","tool_call":true}]}`))
		case "/v1/chat/completions":
			chatCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "text/event-stream")
			if _, hasTools := body["tools"]; hasTools {
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"doctor\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"))
				return
			}
			sys, _ := body["messages"].([]any)
			nonce := "ok"
			for _, m := range sys {
				mm, _ := m.(map[string]any)
				if content, _ := mm["content"].(string); strings.Contains(content, "margo-") {
					for _, word := range strings.Fields(content) {
						word = strings.TrimRight(word, ".")
						if strings.HasPrefix(word, "margo-") {
							nonce = word
						}
					}
				}
			}
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + nonce + "\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	// 1. Add custom multi-protocol gateway with API key via stdin and default model
	var out, errBuf bytes.Buffer
	code := runProvidersIO(
		[]string{"add", "upstream", "--url", upstream.URL + "/v1", "--protocol", "auto", "--key-stdin", "--model", "deepseek-v4.1-flash"},
		strings.NewReader("sk-test-secret\n"),
		&out,
		&errBuf,
	)
	if code != 0 {
		t.Fatalf("providers add exit %d: %s", code, errBuf.String())
	}
	storedKey, err := secret.Get("upstream")
	if err != nil || storedKey != "sk-test-secret" {
		t.Fatalf("keyring key = %q, err = %v", storedKey, err)
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "upstream/deepseek-v4.1-flash" || len(cfg.Providers) != 1 || cfg.Providers[0].Protocol != "" {
		t.Fatalf("saved config = %#v", cfg)
	}

	// 2. List providers in JSON
	out.Reset()
	errBuf.Reset()
	if code := runProvidersIO([]string{"list", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("providers list exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"key_source": "keyring"`) || !strings.Contains(out.String(), `"default": true`) {
		t.Fatalf("unexpected list json: %s", out.String())
	}

	// 3. Test provider with quick probe (fixed protocol override via models --set --protocol)
	if mCode := runModels([]string{"--set", "upstream/deepseek-v4.1-flash", "--protocol", llm.ProtocolOpenAIChat, "--effort", "medium"}); mCode != 0 {
		t.Fatalf("models --set --protocol exit %d", mCode)
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models["upstream/deepseek-v4.1-flash"].Protocol != llm.ProtocolOpenAIChat || cfg.Effort != "medium" {
		t.Fatalf("per-model protocol or effort not saved: %#v, effort=%q", cfg.Models, cfg.Effort)
	}

	// Verify ClientForModel honors per-model protocol override without running full 12-call Doctor
	resolved, err := llm.ClientForModel(t.Context(), cfg, "upstream/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Protocol != llm.ProtocolOpenAIChat || chatCalls.Load() != 0 {
		t.Fatalf("ClientForModel protocol=%q chatCalls=%d", resolved.Protocol, chatCalls.Load())
	}

	// Quick probe via `margo doctor --quick` sends only 2 requests (system + tool), not 4
	out.Reset()
	errBuf.Reset()
	if dCode := runDoctorIO([]string{"--quick"}, &out, &errBuf); dCode != 0 {
		t.Fatalf("doctor --quick exit %d: stdout=%s stderr=%s", dCode, out.String(), errBuf.String())
	}
	if got := chatCalls.Load(); got != 2 {
		t.Fatalf("doctor --quick sent %d chat requests, want 2 (no cache double-probe)", got)
	}

	// 4. Models --filter and --author
	mOut := captureStdout(t, func() {
		if mCode := runModels([]string{"--filter", "claude", "--json"}); mCode != 0 {
			t.Fatalf("models --filter exit %d", mCode)
		}
	})
	if !strings.Contains(mOut, "claude-opus-5.5") || strings.Contains(mOut, "deepseek-v4.1-flash") {
		t.Fatalf("models --filter output: %s", mOut)
	}
	if mCode := runModels([]string{"--set", "upstream/claude-opus-5.5", "--author", "@alice", "--protocol", llm.ProtocolAnthropic, "--effort", "high"}); mCode != 0 {
		t.Fatalf("models --author exit %d", mCode)
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.People) != 1 || cfg.People[0].Login != "alice" || cfg.People[0].Model != "upstream/claude-opus-5.5" || cfg.People[0].Effort != "high" {
		t.Fatalf("people config: %#v", cfg.People)
	}
	if cfg.Models["upstream/claude-opus-5.5"].Protocol != llm.ProtocolAnthropic {
		t.Fatalf("claude protocol override: %#v", cfg.Models)
	}

	// 5. Refuse removal until the provider's active references are cleared.
	out.Reset()
	errBuf.Reset()
	if code := runProvidersIO([]string{"remove", "upstream"}, nil, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "unknown model provider") {
		t.Fatalf("referenced provider removal exit %d: %s", code, errBuf.String())
	}
	if _, err := secret.Get("upstream"); err != nil {
		t.Fatalf("rejected removal lost the provider key: %v", err)
	}
	cfg.Model, cfg.People[0].Model = "", ""
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runProvidersIO([]string{"remove", "upstream"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("providers remove exit %d: %s", code, errBuf.String())
	}
	if _, err := secret.Get("upstream"); err == nil {
		t.Fatal("expected keyring entry to be deleted on provider removal")
	}
}

func TestProvidersListSeparatesPreferredProviderAndReviewModel(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	isolateModelsTest(t)
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Pools = map[string]store.PoolConfig{"daily": {Models: []string{"second/m"}}}
	for _, model := range []string{"second/m", "@daily", "//second/m", ""} {
		cfg.Model = model
		if err := store.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		if code := runProvidersIO([]string{"list", "--json"}, nil, &out, &stderr); code != 0 {
			t.Fatalf("providers list --json exit %d: %s", code, stderr.String())
		}
		var result struct {
			Providers []providerListEntry `json:"providers"`
			Model     string              `json:"default_review_model"`
		}
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Providers) != 2 || result.Providers[0].Name != "first" || !result.Providers[0].Default ||
			result.Providers[1].Default || result.Model != model {
			t.Errorf("review model %q: %s", model, out.String())
		}
		out.Reset()
		if code := runProvidersIO([]string{"ls"}, nil, &out, &stderr); code != 0 {
			t.Fatalf("providers ls exit %d: %s", code, stderr.String())
		}
		if !strings.HasPrefix(out.String(), "* first ") || strings.Contains(out.String(), "* second ") ||
			!strings.Contains(out.String(), "unqualified") || (model != "" && !strings.Contains(out.String(), "default review model: "+model)) {
			t.Errorf("review model %q: %s", model, out.String())
		}
	}
}

func TestProvidersPresetAdd(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	var out, errBuf bytes.Buffer
	if code := runProvidersIO([]string{"add", "--preset", "deepseek"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("preset add exit %d: %s", code, errBuf.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].Name != "deepseek" || cfg.Providers[0].Protocol != store.ProtocolOpenAIChat || cfg.Providers[0].APIKeyEnv != "DEEPSEEK_API_KEY" {
		t.Fatalf("preset provider = %#v", cfg.Providers)
	}
}

func TestProvidersListEmptyShowsDefaultReviewModel(t *testing.T) {
	t.Setenv("MARGO_UI_LANG", "en")
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	if err := store.SaveConfig(store.Config{Model: "m1"}); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := runProvidersIO([]string{"list"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("providers list exit %d: %s", code, stderr.String())
	}
	got := out.String()
	if !strings.Contains(got, "no providers configured") || !strings.Contains(got, "default review model: m1") || strings.Contains(got, "unqualified") {
		t.Fatalf("unexpected empty providers list output:\n%s", got)
	}
}
