package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestPoolsCLIRoutesExplainAndDoctorPoolProbe(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	secret.UseMemoryForTest(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		if _, hasTools := body["tools"]; hasTools {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"text\\\":\\\"doctor\\\"}\"}}]}}]}\n\ndata: [DONE]\n\n"))
			return
		}
		nonce := "ok"
		if msgs, ok := body["messages"].([]any); ok {
			for _, m := range msgs {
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
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + nonce + "\"}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer upstream.Close()

	var out, errBuf bytes.Buffer
	if code := runProvidersIO(
		[]string{"add", "p1", "--url", upstream.URL + "/v1", "--protocol", "openai-chat", "--key-stdin"},
		strings.NewReader("sk-1\n"), &out, &errBuf,
	); code != 0 {
		t.Fatalf("add p1 exit %d: %s", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runProvidersIO(
		[]string{"add", "p2", "--url", upstream.URL + "/v1", "--protocol", "openai-chat", "--key-stdin"},
		strings.NewReader("sk-2\n"), &out, &errBuf,
	); code != 0 {
		t.Fatalf("add p2 exit %d: %s", code, errBuf.String())
	}

	// 1. Add pool @daily and set as default
	out.Reset()
	errBuf.Reset()
	if code := runPoolsIO(
		[]string{"add", "daily", "p1/deepseek-v4.1-flash", "p2/glm-5.3-flash", "--strategy", "failover", "--effort", "medium", "--overflow", "--set-default"},
		&out, &errBuf,
	); code != 0 {
		t.Fatalf("pools add exit %d: %s", code, errBuf.String())
	}

	// 2. List pools in JSON
	out.Reset()
	errBuf.Reset()
	if code := runPoolsIO([]string{"list", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("pools list exit %d: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), `"ref": "@daily"`) || !strings.Contains(out.String(), `"default": true`) || !strings.Contains(out.String(), `"overflow": true`) {
		t.Fatalf("pools list json: %s", out.String())
	}

	if code := runModels([]string{"--set", "@daily", "--max-concurrency", "3"}); code != 2 {
		t.Fatalf("models --set @daily --max-concurrency exit %d, want 2", code)
	}
	if code := runModels([]string{"--set", "p2/glm-5.3-flash", "--repo", "klarkxy/margo", "--max-concurrency", "3"}); code != 0 {
		t.Fatalf("models --max-concurrency exit %d", code)
	}
	if cfg, err := store.LoadConfig(); err != nil || cfg.Models["p2/glm-5.3-flash"].MaxConcurrency != 3 {
		t.Fatalf("max_concurrency not saved: %+v %v", cfg.Models, err)
	}

	// 3. Assign @daily to a repo via margo models --set @daily --repo klarkxy/margo
	if code := runModels([]string{"--set", "@daily", "--repo", "klarkxy/margo"}); code != 0 {
		t.Fatalf("models --set @daily exit %d", code)
	}

	// 4. Add declarative route and verify margo config explain --repo ... --author ... --role ...
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) > 0 {
		cfg.Repos[0].SetWatchMode(store.RepoWatchExclude)
	}
	cfg.Routes = []store.RouteConfig{
		{
			Name:      "feicraft-ext",
			Repos:     []string{"Fei-Craft/*"},
			Authors:   []string{"CONTRIBUTOR"},
			Model:     "@daily",
			Intensity: "heavy",
			Effort:    "high",
		},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	explainJSON := captureStdout(t, func() {
		if code := runConfig([]string{"explain", "--repo", "Fei-Craft/DS-Bot", "--author", "guest", "--role", "CONTRIBUTOR", "--json"}); code != 0 {
			t.Fatalf("config explain exit %d", code)
		}
	})
	if !strings.Contains(explainJSON, `"routes[0] (feicraft-ext)"`) || !strings.Contains(explainJSON, `"heavy"`) {
		t.Fatalf("explain json did not trace route: %s", explainJSON)
	}

	// 5. Doctor --quick expands @daily and probes both pool members
	out.Reset()
	errBuf.Reset()
	if code := runDoctorIO([]string{"--quick", "@daily"}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor --quick @daily exit %d: stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "pool: @daily") || !strings.Contains(out.String(), "deepseek-v4.1-flash") || !strings.Contains(out.String(), "glm-5.3-flash") {
		t.Fatalf("doctor pool output missing members:\n%s", out.String())
	}

	// 6. Refuses to remove pool while referenced by default model / route, succeeds once unreferenced
	out.Reset()
	errBuf.Reset()
	if code := runPoolsIO([]string{"remove", "daily"}, &out, &errBuf); code != 2 {
		t.Fatalf("expected remove refusal exit 2 while referenced, got %d", code)
	}
	cfg, _ = store.LoadConfig()
	cfg.Model = "p1/deepseek-v4.1-flash"
	cfg.Routes = nil
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runPoolsIO([]string{"remove", "daily"}, &out, &errBuf); code == 0 || !strings.Contains(errBuf.String(), "repos[0].model") {
		t.Fatalf("pool removal with repository reference exit %d: %s", code, errBuf.String())
	}
	cfg.Repos[0].Model = ""
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runPoolsIO([]string{"remove", "daily"}, &out, &errBuf); code != 0 {
		t.Fatalf("pools remove after unreferencing exit %d: %s", code, errBuf.String())
	}
}

func TestSaveModelSelectionCanonicalizesBareSingleProviderSettingsKey(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "p1", Protocol: store.ProtocolOpenAIChat, BaseURL: "https://api.example.com/v1"}}
	cfg.Models = map[string]store.ModelSettings{"p1/m1": {Protocol: store.ProtocolAnthropic}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	cfg, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	limit := 2
	if err := saveModelSelection(cfg, rev, modelTarget{kind: targetGlobal}, "m1", "", "", &limit); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := store.ModelConcurrency(saved, "p1/m1"); got != 2 {
		t.Fatalf("ModelConcurrency(p1/m1) = %d, want 2; models=%+v", got, saved.Models)
	}
	if saved.Models["p1/m1"].Protocol != store.ProtocolAnthropic {
		t.Fatalf("existing protocol lost on p1/m1: %+v", saved.Models)
	}
}
