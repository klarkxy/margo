package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleCatalogJSON = `{
  "unofficial-relay": {
    "id": "unofficial-relay",
    "models": {
      "gpt-4.1": {
        "limit": {"context": 999, "output": 111},
        "reasoning": true,
        "tool_call": false
      }
    }
  },
  "openai": {
    "id": "openai",
    "name": "OpenAI",
    "models": {
      "gpt-4.1": {
        "name": "GPT-4.1",
        "cost": {"input": 2.0, "output": 8.0},
        "limit": {"context": 1047576, "output": 32768},
        "reasoning": false,
        "tool_call": true,
        "structured_output": true
      },
      "gpt-image-2": {
        "limit": {"context": 0, "output": 0},
        "reasoning": false,
        "tool_call": false
      },
      "empty-entry": {
        "name": "Should Be Skipped"
      }
    }
  },
  "zhipuai": {
    "models": {
      "glm-5.4": {
        "limit": {"context": 1000000, "output": 131072},
        "reasoning": true,
        "tool_call": true
      }
    }
  },
  "alibaba": {
    "models": {
      "glm-5.4": {
        "limit": {"context": 1048576, "output": 131072},
        "reasoning": true,
        "tool_call": true,
        "structured_output": true
      }
    }
  }
}`

func TestRunDeterministicByteIdenticalAndSlimExtraction(t *testing.T) {
	dir := t.TempDir()
	inPath := filepath.Join(dir, "api.json")
	if err := os.WriteFile(inPath, []byte(sampleCatalogJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	out1 := filepath.Join(dir, "snap1.json")
	out2 := filepath.Join(dir, "snap2.json")

	stats1, err := run(context.Background(), generateOptions{InPath: inPath, OutPath: out1})
	if err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	stats2, err := run(context.Background(), generateOptions{InPath: inPath, OutPath: out2})
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}

	b1, err := os.ReadFile(out1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := os.ReadFile(out2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(b1, b2) {
		t.Fatalf("repeated runs produced different bytes:\nrun1:\n%s\nrun2:\n%s", b1, b2)
	}
	if bytes.Contains(b1, []byte("\r")) {
		t.Fatal("generated snapshot must use LF line endings only")
	}
	if stats1 != stats2 || stats1.Providers != 3 || stats1.Models != 4 {
		t.Fatalf("unexpected stats: stats1=%+v stats2=%+v", stats1, stats2)
	}

	// Verify unconsumed fields and unofficial relay provider were dropped.
	text := string(b1)
	for _, forbidden := range []string{"unofficial-relay", `"cost"`, `"name"`, "empty-entry"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("snapshot unexpectedly retained %s:\n%s", forbidden, text)
		}
	}

	var doc snapshotDoc
	if err := json.Unmarshal(b1, &doc); err != nil {
		t.Fatalf("unmarshal generated snapshot: %v", err)
	}
	if doc.SchemaVersion != snapshotSchemaVersion || doc.Source != defaultSourceURL || doc.InputSHA256 == "" || doc.RefreshCommand != defaultRefreshCommand {
		t.Fatalf("unexpected metadata: %+v", doc)
	}

	// Same-named model across two official providers keeps distinct limits & capabilities.
	zhipu := doc.Providers["zhipuai"]["glm-5.4"]
	alibaba := doc.Providers["alibaba"]["glm-5.4"]
	if zhipu.ContextWindow != 1000000 || alibaba.ContextWindow != 1048576 {
		t.Fatalf("cross-provider collision: zhipu=%+v alibaba=%+v", zhipu, alibaba)
	}
	if zhipu.StructuredOutput != nil {
		t.Fatalf("missing structured_output must stay nil, got %v", *zhipu.StructuredOutput)
	}
	if alibaba.StructuredOutput == nil || !*alibaba.StructuredOutput {
		t.Fatalf("expected alibaba structured_output=true, got %+v", alibaba.StructuredOutput)
	}

	// Zero limits stay omitted (0) while explicit false booleans are preserved.
	img := doc.Providers["openai"]["gpt-image-2"]
	if img.ContextWindow != 0 || img.MaxOutput != 0 {
		t.Fatalf("zero limits should stay 0: %+v", img)
	}
	if img.Reasoning == nil || *img.Reasoning || img.ToolCall == nil || *img.ToolCall {
		t.Fatalf("explicit false booleans should be preserved: %+v", img)
	}
	if img.StructuredOutput != nil {
		t.Fatalf("omitted structured_output should stay nil: %+v", img.StructuredOutput)
	}
}

func TestRunInvalidOrEmptyInputRefusesToOverwriteExistingSnapshot(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "models_dev_snapshot.json")
	original := []byte("{\"schema_version\":1,\"sentinel\":\"keep-existing\"}\n")
	if err := os.WriteFile(outPath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	badInputs := []struct {
		name string
		body string
	}{
		{"empty file", ""},
		{"whitespace only", "   \n\t  "},
		{"empty object", "{}"},
		{"null", "null"},
		{"array", "[]"},
		{"invalid json", `{"openai": {"models": `},
		{"trailing garbage", sampleCatalogJSON + ` {"extra":true}`},
		{"no official providers", `{"custom-proxy":{"models":{"m":{"limit":{"context":4096}}}}}`},
		{"official provider with empty models", `{"openai":{"models":{}}}`},
		{"official provider with only empty entries", `{"openai":{"models":{"m":{"name":"no-fields"}}}}`},
		{"negative context limit", `{"openai":{"models":{"m":{"limit":{"context":-100}}}}}`},
		{"negative output limit", `{"openai":{"models":{"m":{"limit":{"context":4096,"output":-1}}}}}`},
		{"bad capability type", `{"openai":{"models":{"m":{"reasoning":"yes"}}}}`},
		{"null provider definition", `{"openai":null}`},
		{"duplicate top-level provider key", `{"openai":{"models":{"m":{"limit":{"context":-1}}}},"openai":{"models":{"m":{"limit":{"context":4096}}}}}`},
		{"duplicate model key shadowing negative limit", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":-1}},"gpt-4.1":{"limit":{"context":4096}}}}}`},
		{"duplicate nested limit key", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":-1,"context":4096}}}}}`},
		{"partial null models on second official provider", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}}}},"anthropic":{"models":null}}`},
		{"partial missing models on second official provider", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}}}},"anthropic":{}}`},
		{"partial empty models on second official provider", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}}}},"anthropic":{"models":{}}}`},
		{"null model entry alongside valid model", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}},"bad":null}}}`},
		{"empty model ID alongside valid model", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}},"":{"limit":{"context":100}}}}}`},
		{"whitespace-padded duplicate model ID", `{"openai":{"models":{"gpt-4.1":{"limit":{"context":1047576}},"gpt-4.1 ":{"limit":{"context":4096}}}}}`},
		{"mismatched embedded model id", `{"openai":{"models":{"gpt-4.1":{"id":"other-id","limit":{"context":4096}}}}}`},
	}

	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			inPath := filepath.Join(dir, "bad.json")
			if err := os.WriteFile(inPath, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := run(context.Background(), generateOptions{InPath: inPath, OutPath: outPath}); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			after, err := os.ReadFile(outPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("existing snapshot was overwritten on %s: got %q", tc.name, after)
			}
		})
	}
}

func TestRunHTTPFetchAndErrorRefusal(t *testing.T) {
	dir := t.TempDir()
	outPath := filepath.Join(dir, "snapshot.json")
	original := []byte("{\"sentinel\":true}\n")
	if err := os.WriteFile(outPath, original, 0o600); err != nil {
		t.Fatal(err)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	if _, err := run(context.Background(), generateOptions{
		URL:        failSrv.URL,
		OutPath:    outPath,
		HTTPClient: failSrv.Client(),
	}); err == nil {
		t.Fatal("expected HTTP 503 failure")
	}
	if got, _ := os.ReadFile(outPath); !bytes.Equal(got, original) {
		t.Fatalf("HTTP error overwrote existing snapshot: %q", got)
	}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sampleCatalogJSON))
	}))
	defer okSrv.Close()

	stats, err := run(context.Background(), generateOptions{
		URL:        okSrv.URL + "/api.json?token=secret#frag",
		OutPath:    outPath,
		HTTPClient: okSrv.Client(),
	})
	if err != nil {
		t.Fatalf("valid HTTP fetch failed: %v", err)
	}
	if stats.Providers != 3 || stats.Models != 4 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	rawOut, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc snapshotDoc
	if err := json.Unmarshal(rawOut, &doc); err != nil {
		t.Fatal(err)
	}
	wantSource := okSrv.URL + "/api.json"
	if doc.Source != wantSource {
		t.Fatalf("custom URL source = %q, want sanitized %q", doc.Source, wantSource)
	}
	if strings.Contains(doc.Source, "secret") || strings.Contains(doc.RefreshCommand, "secret") || !strings.Contains(doc.RefreshCommand, wantSource) {
		t.Fatalf("unexpected custom URL metadata: source=%q refresh=%q", doc.Source, doc.RefreshCommand)
	}
}
