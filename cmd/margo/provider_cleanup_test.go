package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func TestProviderRemovalCaseAliasCommitsWithoutDeletingKeys(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	secret.UseMemoryForTest(t)
	t.Setenv("MARGO_UI_LANG", "en")
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "Gateway", BaseURL: "https://a.invalid/v1"},
		{Name: "gateway", BaseURL: "https://b.invalid/v1"},
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, p := range cfg.Providers {
		if err := secret.Set(p.Name, "local-test-key"); err != nil {
			t.Fatal(err)
		}
	}
	var out, stderr bytes.Buffer
	if code := runProvidersIO([]string{"remove", "Gateway"}, nil, &out, &stderr); code != 0 ||
		!strings.Contains(out.String(), "provider removed: Gateway") || !strings.Contains(stderr.String(), "was kept") ||
		strings.Contains(stderr.String(), "could not be deleted") || strings.Contains(out.String()+stderr.String(), "local-test-key") {
		t.Fatalf("incorrect case warning, exit %d", code)
	}
	cfg, err := store.LoadConfig()
	if err != nil || len(cfg.Providers) != 1 || cfg.Providers[0].Name != "gateway" {
		t.Fatal("wrong saved providers", err)
	}
	for _, name := range []string{"Gateway", "gateway"} {
		if _, err := secret.Get(name); err != nil {
			t.Fatalf("key for %s lost: %v", name, err)
		}
	}
}

func TestProviderRemovalCleanupFailureAndKeepKey(t *testing.T) {
	for _, tc := range []struct {
		lang, want string
		keep       bool
	}{
		{"en", "configuration was saved", false}, {"zh", "并保存配置", false}, {"ja", "設定を保存しました", false}, {"en", "", true},
	} {
		t.Run(tc.lang+tc.want, func(t *testing.T) {
			store.IsolateUserDirsForTest(t)
			secret.UseMemoryForTest(t)
			t.Setenv("MARGO_UI_LANG", tc.lang)
			cfg := store.DefaultConfig()
			cfg.Providers = []store.ProviderConfig{{Name: "Gateway", BaseURL: "https://test.invalid/v1"}}
			if err := store.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			const dummy = "memory-value-never-print"
			if err := secret.Set("Gateway", dummy); err != nil {
				t.Fatal(err)
			}
			secret.SetDeleteErrorForTest(t, "Gateway", errors.New("backend mentions "+dummy))
			args := []string{"remove", "gateway"}
			wantCode := 1
			if tc.keep {
				args = append(args, "--keep-key")
				wantCode = 0
			}
			var out, stderr bytes.Buffer
			code := runProvidersIO(args, nil, &out, &stderr)
			if code != wantCode || strings.Contains(out.String()+stderr.String(), dummy) || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("bad removal feedback (code %d)", code)
			}
			if !tc.keep && (out.Len() != 0 || !strings.Contains(stderr.String(), "Gateway")) {
				t.Fatal("missing partial failure or misleading success")
			}
			cfg, err := store.LoadConfig()
			if err != nil || len(cfg.Providers) != 0 {
				t.Fatal("committed removal not visible", err)
			}
			if key, err := secret.Get("Gateway"); err != nil || key != dummy {
				t.Fatal("memory key lost")
			}
		})
	}
}
