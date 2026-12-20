package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func overviewFixture(t *testing.T, lang, scenario string) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"atlas", "orbit"}
	cfg.Watch.Who = "requested"
	cfg.Repos = []store.RepoConfig{{Name: "orbit/core", WatchMode: store.RepoWatchInclude, TokensPerDay: 500000}, {Name: "atlas/core", WatchMode: store.RepoWatchInclude, TokensPerDay: 12345}}
	inv := discoveryF58(false)
	at := inv.Owners[0].LastCompleteAt
	inv.Repos = nil
	inv.Summary = api.WatchSummary{Discovered: 2, InScope: 2, Success: 2}
	for i, name := range []string{"atlas/core", "orbit/core"} {
		n := []int{7, 323}[i]
		inv.Repos = append(inv.Repos, api.WatchRepo{Name: name, InScope: true, WatchMode: store.RepoWatchInclude, Sources: []string{"owner"}, ScopeReason: "owner", Scan: "success", ReadPulls: "available", WriteReview: "undetermined", OpenCount: &n, LastSuccessAt: at})
	}
	r := &inv.Repos[1]
	switch scenario {
	case "post-unknown", "post-denied", "post-paused":
		cfg.Repos[0].AutoPost = new(true)
		if scenario == "post-denied" {
			r.WriteReview = "no_access"
		}
		inv.Paused = scenario == "post-paused"
	case "zero":
		*r.OpenCount = 0
	case "old":
		r.Stale = true
		r.LastOpenCount, r.OpenCount = r.OpenCount, nil
		inv.Summary.Success--
	case "denied":
		r.Scan = "blocked"
		r.ReadPulls = "no_access"
		r.OpenCount = nil
		inv.Summary.Success--
		inv.Summary.Blocked++
	case "pending":
		r.Scan = "not_attempted"
		r.OpenCount = nil
		r.LastSuccessAt = nil
		inv.Summary.Success--
	case "paused":
		inv.Paused = true
	case "empty":
		cfg.Watch.Authors = []string{}
	case "legacy":
		inv = nil
	}
	m, f := discoveryT10Fixture(t, cfg, inv)
	f.mu.Lock()
	f.status.Language = lang
	f.status.WatchedRepos = []string{"atlas/core", "orbit/core"}
	f.mu.Unlock()
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.repoTab = reposList
	if scenario == "draft" {
		m.cfgForm.WatchAutoPost = true
		m.cfgForm.Repos[0].SetWatchMode(store.RepoWatchExclude)
		m.stageConfigEdit()
	}
	if scenario != "list" {
		m.SetExpanded("inventory:orbit/core", true)
	}
	return m, f
}

func TestRepoOverviewShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			for _, scenario := range []string{"list", "current", "zero", "old", "denied", "pending", "legacy", "paused", "empty", "draft", "post-unknown", "post-denied", "post-paused"} {
				m, _ := overviewFixture(t, lang, scenario)
				w, h := size[0], size[1]
				img := ui.Render(m.View, w, h, 1)
				file, err := os.Create(filepath.Join(dir, fmt.Sprintf("r02-%s-%s-%dx%d.png", lang, scenario, w, h)))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(file, img)
				if e := file.Close(); e != nil {
					t.Fatal(e)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestRepoOverviewAndScanFacts(t *testing.T) {
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{1164, 751}, {480, 750}} {
			w, h := size[0], size[1]
			t.Run(fmt.Sprintf("%s-%d", lang, w), func(t *testing.T) {
				m, f := overviewFixture(t, lang, "list")
				m.inventoryFilter = inventoryAll
				v := ui.NewTester(m.View, w, h)
				v.Frame()
				click := func(text string) {
					t.Helper()
					visibleLabel(t, v, text, float32(w), float32(h-28))
					if err := v.Click(text); err != nil {
						t.Fatal(err)
					}
					v.Frame()
					v.Frame()
				}
				clickTestFieldPlaceholder(t, v, m.Text("searchRepos"))
				v.Type("core")
				v.Frame()
				if w > 500 {
					click("atlas/core")
				}
				click("orbit/core")
				f.mu.Lock()
				rows := f.inventory.Repos
				rows[0], rows[1] = rows[1], rows[0]
				f.mu.Unlock()
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				if _, ok := v.AccessByRole(ui.RoleTextField, "orbit/core · "+m.Text("quotaTokensDay")); !ok {
					t.Fatalf("wrong editor after sorting: %q", v.Texts())
				}
				text := strings.Join(v.Texts(), " ")
				if strings.Count(text, "323") != 1 || strings.Contains(text, "OWNER") || strings.Contains(text, "待审 323") || strings.Contains(text, "2026-12-13") {
					t.Fatalf("unexpected overview: %s", text)
				}
				click(m.Text("pickerEditScope"))
				if m.repoTab != reposScope {
					t.Fatal("missed scope")
				}
				click(m.Text("repoBackToList"))
				if w < 500 {
					click(m.Text("repoBackToList"))
					visibleLabel(t, v, "orbit/core", 480, 722)
				}
				if m.repoQuery != "core" || m.inventoryFilter != inventoryAll || m.cfgDirty || f.saveCalls != 0 {
					t.Fatal("navigation changed filters or configuration")
				}
			})
		}
	}
}

func TestNarrowRepoListRestoresPosition(t *testing.T) {
	m, _ := repoTaskFixture(t, "en")
	m.inventoryFilter, m.repoQuery = inventoryAll, "empty-"
	v := ui.NewTester(m.View, 480, 750)
	v.Frame()
	baselineSettle(t, m, v, nil)
	v.Scroll(230, 460, 0, 180)
	v.Frame()
	v.Frame()
	if m.repoScroll.Y <= 0 {
		t.Fatalf("list did not scroll: %v %v", m.repoScroll, v.Texts())
	}
	const name = "klarkxy/empty-09"
	before := visibleLabel(t, v, name, 480, 722)
	if err := v.Click(name); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Frame()
	if err := v.Click(m.Text("repoBackToList")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	v.Frame()
	if after := visibleLabel(t, v, name, 480, 722); after.Y != before.Y || m.repoQuery != "empty-" || m.inventoryFilter != inventoryAll {
		t.Fatalf("list moved from %v to %v", before, after)
	}
}

func TestRepoOverviewStates(t *testing.T) {
	for _, scenario := range []string{"current", "zero", "old", "denied", "pending", "legacy", "paused", "empty", "draft"} {
		t.Run(scenario, func(t *testing.T) {
			m, f := overviewFixture(t, "zh", scenario)
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			text := strings.Join(v.Texts(), " ")
			want := func(label string) {
				t.Helper()
				if !strings.Contains(text, label) {
					t.Fatalf("missing %q: %s", label, text)
				}
			}
			count := "—"
			switch scenario {
			case "zero":
				count = "0"
			case "old":
				want("323")
				want("2026-12-13")
			case "denied":
				want(m.Text("overviewReadDenied"))
			case "pending":
				want(m.Text("discovery_not_attempted"))
			case "legacy":
				want(m.Text("discoveryLegacy"))
			default:
				count = "323"
			}
			want(m.Text("discoveryColOpen") + " " + count)
			switch scenario {
			case "paused":
				want(m.Text("discoveryPaused"))
			case "empty":
				want(m.Text("repoRolesEmpty"))
			case "draft":
				want(m.Text("discoveryCurrent"))
				want(m.Text("discoveryAfter"))
				want(m.Text("overviewLocal"))
				want(m.Text("overviewGitHub"))
				want(m.Text("overviewTeam"))
				want(m.Text("overviewInactive"))
			case "current":
				if err := v.Click(m.Text("overviewDiagnostics")); err != nil {
					t.Fatal(err)
				}
				v.Frame()
				text = strings.Join(v.Texts(), " ")
				want(m.Text("repoAccess_available"))
				want(m.Text("repoAccess_undetermined"))
				want("2026-12-13")
			}
			if f.saveCalls != 0 {
				t.Fatal("overview saved configuration")
			}
		})
	}
}
