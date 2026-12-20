package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestAutoReviewScopeShots(t *testing.T) {
	dir := os.Getenv("MARGO_SCOPE_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, state := range []struct {
			name, who string
			roles     []string
		}{
			{"default", "all", nil},
			{"requested", "requested", nil},
			{"all", "all", knownRoles},
			{"empty", "mine", []string{}},
			{"repair", "requested", []string{" OWNER ", "UNKNOWN"}},
		} {
			cfg := store.DefaultConfig()
			cfg.Watch.Who, cfg.Watch.Authors = state.who, state.roles
			m, f := discoveryT10Fixture(t, cfg, discoveryF58(false))
			f.status.Language = lang
			if _, err := m.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			m.repoTab = reposScope
			for _, size := range []struct {
				name string
				w, h int
			}{{"wide", 1164, 751}, {"narrow", 480, 750}} {
				ui.Render(m.View, size.w, size.h, 1)
				img := ui.Render(m.View, size.w, size.h, 1)
				file, err := os.Create(filepath.Join(dir, lang+"-"+state.name+"-"+size.name+".png"))
				if err != nil {
					t.Fatal(err)
				}
				err = png.Encode(file, img)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func TestAutoReviewScopeExplanation(t *testing.T) {
	for _, login := range []string{"", "octocat"} {
		inv := discoveryF58(false)
		inv.Login = login
		m, client := discoveryT10Fixture(t, store.DefaultConfig(), inv)
		m.repoTab = reposScope
		v := ui.NewTester(m.View, 480, 750)
		v.Frame()
		account := "@" + login
		if login == "" {
			account = m.Text("repoScopePending")
		}
		if !v.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), account)) || !v.HasText(m.Text("repoScopeGlobal")) || client.saveCalls != 0 {
			t.Fatalf("account %q or global scope missing: %q", login, v.Texts())
		}
	}
	for _, who := range []string{"all", "requested"} {
		t.Run(who, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.Who = who
			m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
			m.repoTab = reposScope
			v := ui.NewTester(m.View, 1164, 1100)
			v.Frame()
			before := m.repoScopeSummary()
			if strings.Contains(before, "OWNER") || strings.Contains(before, "∩") || !strings.Contains(before, m.Text("roleOwner")) {
				t.Fatalf("expected localized roles in %q", before)
			}
			decide := func(me string, invited, posted, draft bool) policy.Decision {
				t.Helper()
				next, err := m.cfgForm.toConfig(cfg)
				if err != nil {
					t.Fatal(err)
				}
				w, err := store.ResolveWatch(next)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now()
				obs := &policy.Observation{State: "open", HeadSHA: "abc", HeadSeenAt: now.Add(-time.Hour), Author: "alice", AuthorAssociation: "FIRST_TIME_CONTRIBUTOR", ReviewersKnown: true, Draft: draft}
				if invited {
					obs.RequestedReviewers = []string{"bot"}
				}
				w.WaitForChecks = false
				in := policy.Input{Now: now, Me: me, Pull: obs, Settings: w, Repo: policy.RepoScope{Watched: true}}
				in.Doc.Tracked, in.Doc.HasPostedDraft = posted, posted
				return policy.Decide(in)
			}
			if d := decide("bot", true, false, false); d.Reason != policy.ReasonAuthorNotAllowed {
				t.Fatal(d)
			}
			if err := v.Click(m.Text("repoRolesAll")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if m.repoScopeSummary() == before || !v.HasText(m.repoScopeSummary()) {
				t.Fatalf("summary did not update: %q", v.Texts())
			}
			if d := decide("bot", true, false, false); d.Action != policy.ActionRun {
				t.Fatal(d)
			}
			if d := decide("bot", true, false, true); d.Reason != policy.ReasonDraftPR {
				t.Fatal(d)
			}
			if who == "requested" {
				if d := decide("", true, false, false); d.Reason != policy.ReasonIdentityUnknown {
					t.Fatal(d)
				}
				// Team requests do not populate the list of individual reviewers.
				if d := decide("bot", false, false, false); d.Reason != policy.ReasonWhoMismatch {
					t.Fatal(d)
				}
				if d := decide("bot", false, true, false); d.Action != policy.ActionRun {
					t.Fatal(d)
				}
			}
		})
	}
	for _, tc := range []struct {
		name    string
		roles   []string
		invalid bool
	}{
		{"inherit", nil, false},
		{"empty", []string{}, false},
		{"explicit", store.DefaultWatchAuthors(), false},
		{"seven", knownRoles, false},
		{"unknown", []string{"OWNER", "UNKNOWN"}, true},
		{"spaces", []string{" OWNER "}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.DefaultConfig()
			cfg.Watch.Authors = tc.roles
			m, client := discoveryT10Fixture(t, cfg, discoveryF58(false))
			base := newConfigForm(cfg)
			v := ui.NewTester(m.View, 1164, 1200)
			for _, tab := range []int{reposScope, reposDiscovery, reposScope} {
				m.repoTab = tab
				v.Frame()
			}
			if client.saveCalls != 0 || !reflect.DeepEqual(client.cfg.Watch.Authors, tc.roles) {
				t.Fatal("navigation rewrote authors")
			}
			click := func(key string) {
				t.Helper()
				if err := v.Click(m.Text(key)); err != nil {
					t.Fatal(err)
				}
				v.Frame()
			}
			edit := "repoRolesAll"
			if tc.name == "seven" {
				edit = "repoRolesNone"
			}
			click(edit)
			m.configChange("watch.authors", &base).undo()
			m.stageConfigEdit()
			v.Frame()
			if m.cfgForm.WatchAuthors != base.WatchAuthors || m.cfgForm.UseDefaultAuthors != base.UseDefaultAuthors || m.cfgForm.ConfirmRoleRepair {
				t.Fatal("undo changed original authors")
			}
			want := tc.roles
			if tc.invalid {
				if _, err := m.cfgForm.toConfig(cfg); err == nil {
					t.Fatal("invalid role accepted")
				}
				click(edit)
				if _, err := m.cfgForm.toConfig(cfg); err == nil {
					t.Fatal("repair accepted before confirmation")
				}
				click("repoConfirmRoles")
				want = knownRoles
			} else {
				click("whoReq")
			}
			done := make(chan struct{}, 1)
			m.Redraw = func() { done <- struct{}{} }
			clickConfigApply(t, m, v)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("save timeout")
			}
			v.Frame()
			if client.saveCalls != 1 || !reflect.DeepEqual(client.cfg.Watch.Authors, want) {
				t.Fatalf("save calls=%d roles=%#v want %#v", client.saveCalls, client.cfg.Watch.Authors, want)
			}
			reopened, _ := discoveryT10Fixture(t, client.cfg, discoveryF58(false))
			next, err := reopened.cfgForm.toConfig(client.cfg)
			if err != nil || !reflect.DeepEqual(next.Watch.Authors, want) {
				t.Fatalf("reopened roles=%#v err=%v", next.Watch.Authors, err)
			}
		})
	}
}

func TestScopeCustomSelectionAndOfflineAccount(t *testing.T) {
	for _, extra := range []bool{false, true} {
		cfg := store.DefaultConfig()
		if extra {
			cfg.Watch.Authors = []string{"MANNEQUIN"}
		}
		m, _ := discoveryT10Fixture(t, cfg, discoveryF58(false))
		m.repoTab = reposScope
		m.mu.Lock()
		m.discovery.err = api.ErrNotRunning
		m.mu.Unlock()
		v := ui.NewTester(m.View, 1164, 1000)
		v.Frame()
		if !v.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), m.Text("serviceUnknownVersion")+" · "+m.Text("serviceOffline"))) {
			t.Fatal(v.Texts())
		}
		for _, key := range []string{"repoRolesAll", "repoRolesCustom"} {
			if err := v.Click(m.Text(key)); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			next, err := m.cfgForm.toConfig(cfg)
			want := append([]string{}, knownRoles...)
			if extra {
				want = append(want, "MANNEQUIN")
			}
			if err != nil || !reflect.DeepEqual(next.Watch.Authors, want) {
				t.Fatalf("%s: got %v want %v, err=%v", key, next.Watch.Authors, want, err)
			}
		}
	}
}

func TestScopeReloadRestoresAllRolesPreset(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Authors = knownRoles
	m, client := discoveryT10Fixture(t, cfg, discoveryF58(false))
	m.repoTab = reposScope
	v := ui.NewTester(m.View, 1164, 1000)
	v.Frame()
	for _, key := range []string{"repoRolesCustom", "whoReq"} {
		if err := v.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		v.Frame()
	}
	if !m.customAuthorSelection || !m.cfgDirty {
		t.Fatal("expected a custom selection and a pending relationship change")
	}
	if err := m.prepareConfigReload()(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if m.customAuthorSelection || m.cfgDirty || !m.cfgForm.allAuthorsSelected() || client.saveCalls != 0 {
		t.Fatal("discard should restore the saved seven-role preset without saving")
	}
}
