package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func manualTestModel(t *testing.T) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Model, cfg.Effort, cfg.Intensity = "base", "high", store.IntensityLight
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}, {Name: "another/r"}}
	cfg.Routes = []store.RouteConfig{{Repos: []string{"o/r"}, Authors: []string{"@author"}, Model: "matched", Intensity: store.IntensityMedium}}
	client := &fakeClient{
		cfg: cfg, hasCfg: true, prs: []engine.PRView{testPRView("o/r", 7)},
		status: api.Status{Language: "en", Version: "dev", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
	}
	m := NewModel(client)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	return m, client
}
