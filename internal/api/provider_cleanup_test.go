package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

func keyCleanupFixture(t *testing.T) (*Client, ConfigSnapshot) {
	t.Helper()
	f := newAPIFixture(t)
	secret.UseMemoryForTest(t)
	cfg := store.DefaultConfig()
	for _, name := range []string{"", "gateway", "other", "kept", "env-only"} {
		p := store.ProviderConfig{Name: name, BaseURL: "https://test.invalid/v1"}
		if name == "env-only" {
			p.APIKeyEnv = "MARGO_FAKE_ENV_KEY"
			t.Setenv(p.APIKeyEnv, "memory-only")
		} else if err := secret.Set(name, "memory-only"); err != nil {
			t.Fatal(err)
		}
		cfg.Providers = append(cfg.Providers, p)
	}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := client.Config(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return client, snap
}

func TestProviderCleanupReceiptAndRetry(t *testing.T) {
	c, snap := keyCleanupFixture(t)
	ctx := t.Context()
	failure := errors.New("never-return-this-backend-text memory-only")
	secret.SetDeleteErrorForTest(t, "", failure)
	secret.SetDeleteErrorForTest(t, "gateway", failure)
	next := snap.Config
	next.Providers = next.Providers[3:4]
	raw, _, _, err := c.doRaw(ctx, http.MethodPut, configSavePath, configUpdate{Config: &next, Revision: snap.Revision}, "")
	if err != nil || bytes.Contains(raw, []byte("never-return")) || bytes.Contains(raw, []byte("memory-only")) {
		t.Fatal("save failed or exposed backend data")
	}
	var saved ConfigSnapshot
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	receipt := saved.KeyCleanup
	if receipt == nil || receipt.RetryID == "" || !slices.Equal(receipt.Failed, []string{"", "gateway"}) {
		t.Fatalf("unexpected partial success: %+v", receipt)
	}
	if saved.Revision == snap.Revision || saved.ActiveRevision != saved.Revision || len(saved.Config.Providers) != 1 {
		t.Fatal("save did not advance the revision")
	}
	if _, err := secret.Get("other"); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("failed key stopped later cleanup")
	}
	if err := secret.Set("other", "replacement"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SaveConfig(ctx, snap.Config, snap.Revision); err == nil {
		t.Fatal("stale config accepted")
	}
	for _, id := range []string{"", "unrelated"} {
		if _, err := c.RetryProviderKeyCleanup(ctx, id); err == nil {
			t.Fatal("unknown receipt accepted")
		}
	}
	secret.SetDeleteErrorForTest(t, "", nil)
	result, err := c.RetryProviderKeyCleanup(ctx, receipt.RetryID)
	if err != nil || result.RetryID != receipt.RetryID || !slices.Equal(result.Failed, []string{"gateway"}) {
		t.Fatalf("remaining failures: %+v %v", result, err)
	}
	if _, err := secret.Get(""); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("default key was not removed")
	}
	secret.SetDeleteErrorForTest(t, "gateway", nil)
	result, err = c.RetryProviderKeyCleanup(ctx, receipt.RetryID)
	if err != nil || result.RetryID != "" || len(result.Failed) != 0 {
		t.Fatalf("retry: %+v %v", result, err)
	}
	if _, err := secret.Get("gateway"); !errors.Is(err, secret.ErrNotFound) {
		t.Fatal("retry missed the failed key")
	}
	for name, want := range map[string]string{"kept": "memory-only", "other": "replacement"} {
		if key, err := secret.Get(name); err != nil || key != want {
			t.Fatalf("retry changed an unrelated credential for %q", name)
		}
	}
	if _, err = c.RetryProviderKeyCleanup(ctx, receipt.RetryID); err == nil {
		t.Fatal("used receipt remained active")
	}
	fresh, err := c.Config(ctx)
	if err != nil || fresh.Revision != saved.Revision || fresh.KeyCleanup != nil {
		t.Fatal("cleanup rewrote configuration or leaked a save receipt into reads")
	}
}

func TestProviderCleanupReaddedNameIsSafe(t *testing.T) {
	for _, via := range []string{"api", "cli", "cli-keep-key"} {
		t.Run(via, func(t *testing.T) {
			c, snap := keyCleanupFixture(t)
			ctx := t.Context()
			secret.SetDeleteErrorForTest(t, "gateway", errors.New("locked"))
			next := snap.Config
			next.Providers = slices.Delete(slices.Clone(next.Providers), 1, 2)
			saved, err := c.SaveConfig(ctx, next, snap.Revision)
			if err != nil || saved.KeyCleanup == nil || saved.KeyCleanup.RetryID == "" {
				t.Fatalf("missing receipt: %v", err)
			}
			secret.SetDeleteErrorForTest(t, "gateway", nil)
			if via == "api" {
				if _, err = c.SaveConfig(ctx, snap.Config, saved.Revision); err != nil {
					t.Fatal(err)
				}
			} else {
				rev, err := store.SaveConfigAtRevision(snap.Config, saved.Revision)
				if err != nil {
					t.Fatal(err)
				}
				if via == "cli-keep-key" {
					if _, err := store.SaveConfigAtRevision(next, rev); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := secret.Set("gateway", "new-memory-only"); err != nil {
				t.Fatal(err)
			}
			_, err = c.RetryProviderKeyCleanup(ctx, saved.KeyCleanup.RetryID)
			var e *Error
			if !errors.As(err, &e) || e.Status != http.StatusConflict {
				t.Fatalf("stale receipt: %v", err)
			}
			if key, err := secret.Get("gateway"); err != nil || key != "new-memory-only" {
				t.Fatal("old receipt deleted a new key")
			}
		})
	}
}

func TestProviderCleanupOnlyAfterCommit(t *testing.T) {
	c, snap := keyCleanupFixture(t)
	next := snap.Config
	next.Providers = nil
	for _, revision := range []string{"", "stale"} {
		if _, err := c.SaveConfig(t.Context(), next, revision); err == nil {
			t.Fatal("invalid save succeeded")
		}
	}
	if _, err := secret.Get("gateway"); err != nil {
		t.Fatal("failed save lost key")
	}
	next = snap.Config
	next.Language = "ja"
	saved, err := c.SaveConfig(t.Context(), next, snap.Revision)
	if err != nil || saved.KeyCleanup == nil || saved.KeyCleanup.Failed == nil || len(saved.KeyCleanup.Failed) != 0 {
		t.Fatalf("unexpected receipt %v", err)
	}
	if _, err := secret.Get("gateway"); err != nil {
		t.Fatal("unrelated edit lost key")
	}
}
