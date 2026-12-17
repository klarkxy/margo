package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryLegacyOwnerOnlySetup(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	m, _ := phaseBFixture(t, cfg)
	snap := api.ConfigSnapshot{Config: cfg}
	if step := m.discoverySetup(true, snap, nil); !step.Done {
		t.Fatalf("owner-only setup incomplete on legacy service: %v", step)
	}
	if m.discoverySetup(false, snap, nil).Done {
		t.Fatal("offline is not legacy")
	}
	snap.Config.Watch.Owners = nil
	if m.discoverySetup(true, snap, nil).Done {
		t.Fatal("no sources configured")
	}
	snap.Config.Watch.Owners = []string{"bad/org"}
	if m.discoverySetup(true, snap, nil).Done {
		t.Fatal("invalid owner must not complete setup")
	}
}
