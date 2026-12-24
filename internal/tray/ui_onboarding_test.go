package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func onboardingModel(t *testing.T, lang string, setup func(*fakeClient)) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	f := &fakeClient{
		status: api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
		cfg:    cfg, hasCfg: true,
	}
	if setup != nil {
		setup(f)
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetActivePage(PageWorkbench)
	return m, f
}
