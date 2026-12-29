package store

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/gofrs/flock"
)

func savedProviders(t *testing.T, names ...string) (Config, string) {
	t.Helper()
	t.Cleanup(SetConfigDirForTest(t.TempDir()))
	cfg := DefaultConfig()
	for _, name := range names {
		cfg.Providers = append(cfg.Providers, ProviderConfig{Name: name, BaseURL: "https://test.invalid/v1"})
	}
	rev, err := SaveConfigAtRevision(cfg, MissingConfigRevision)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, rev
}

func TestProviderCleanupUnderWriterLockAndAfterSave(t *testing.T) {
	cfg, rev := savedProviders(t, "", "Removed", "retained", "case")
	path, _ := ConfigPath()
	next := cfg
	next.Providers = slices.Clone(cfg.Providers[2:])
	next.Providers[1].Name = "CASE"
	var calls []string
	remove := func(name string) error {
		calls = append(calls, name)
		now, after, err := readConfigRevision(nil, false)
		if err != nil || rev == after || !slices.Equal(now.Providers, next.Providers) {
			t.Fatalf("cleanup before commit: %s, %v", after, err)
		}
		other := flock.New(path + ".lock")
		locked, err := other.TryLock()
		if locked {
			other.Unlock()
		}
		if locked || err != nil {
			t.Fatalf("writer can re-add during cleanup: locked=%t err=%v", locked, err)
		}
		return nil
	}
	if _, _, err := SaveConfigWithProviderCleanup(next, "stale", remove); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale save: %v", err)
	}
	bad := next
	bad.Providers = []ProviderConfig{{Name: "broken"}}
	if _, _, err := SaveConfigWithProviderCleanup(bad, rev, remove); err == nil {
		t.Fatal("invalid save succeeded")
	}
	if len(calls) != 0 {
		t.Fatalf("deleted on failed save: %q", calls)
	}
	_, pending, err := SaveConfigWithProviderCleanup(next, rev, remove)
	if err != nil || pending == nil || len(pending.Failed()) != 0 || !slices.Equal(pending.Check(), []string{"case"}) || !slices.Equal(calls, []string{"", "Removed"}) {
		t.Fatalf("cleanup: %q %v %v", calls, pending, err)
	}
}

func TestCaseVariantsNeverDeleteRetainedCredential(t *testing.T) {
	for _, names := range [][]string{{"Gateway"}, {"Gateway", "gateway"}} {
		cfg, rev := savedProviders(t, names...)
		cfg.Providers = []ProviderConfig{cfg.Providers[len(cfg.Providers)-1]}
		cfg.Providers[0].Name = "gateway"
		_, pending, err := SaveConfigWithProviderCleanup(cfg, rev, func(string) error {
			t.Fatal("cannot safely delete a case alias")
			return nil
		})
		if err != nil || pending == nil || !slices.Equal(pending.Check(), []string{"Gateway"}) || len(pending.Failed()) != 0 {
			t.Fatalf("names %v: %v %v", names, pending, err)
		}
		if err := pending.Retry(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProviderCleanupNeverReplaysAfterReplacement(t *testing.T) {
	for _, mode := range []string{"readded", "same-content", "missing", "external edit"} {
		t.Run(mode, func(t *testing.T) {
			cfg, rev := savedProviders(t, "old")
			next := cfg
			next.Providers = nil
			calls := 0
			after, pending, err := SaveConfigWithProviderCleanup(next, rev, func(string) error { calls++; return errors.New("unavailable") })
			if err != nil || pending == nil || calls != 1 {
				t.Fatal("missing cleanup receipt", err)
			}
			path, _ := ConfigPath()
			switch mode {
			case "readded", "same-content":
				r, err := SaveConfigAtRevision(cfg, after)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "same-content" {
					// Re-added with a new credential, then removed with --keep-key.
					repeated, err := SaveConfigAtRevision(next, r)
					if err != nil || repeated != after {
						t.Fatalf("different revision %v %v", repeated, err)
					}
				}
			case "missing":
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
			case "external edit":
				if err := os.WriteFile(path, []byte(`{"providers":[{"name":"old","base_url":"https://test.invalid"}]}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := pending.Retry(); !errors.Is(err, ErrConfigConflict) || calls != 1 {
				t.Fatalf("unsafe retry: %v (%d calls)", err, calls)
			}
		})
	}
}
