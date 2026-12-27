package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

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
