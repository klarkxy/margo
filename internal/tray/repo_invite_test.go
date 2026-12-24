package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestAccessMatchesInventoryRepoIncludesRenamedAndUndetermined(t *testing.T) {
	st := gh.RepoAccess{Repo: "org/old-name", RenamedTo: "org/new-name", ReadPulls: gh.AccessUndetermined, WriteReview: gh.AccessNoAccess}
	r := api.WatchRepo{Name: "org/new-name"}
	if !accessMatchesInventoryRepo(st, r) {
		t.Fatal("renamed actionable access record did not match visible inventory row")
	}
	if !repoAccessActionable(st) {
		t.Fatal("no-access state should remain actionable with read permission undetermined")
	}
}

func TestRepositoryPickerInviteHelperAndAccept(t *testing.T) {
	f := &fakeClient{
		githubLogin: "margo-bot",
		inventory: &api.WatchInventory{
			InventoryVersion: "v1",
			ConfigRevision:   "current",
			State:            "complete",
			Login:            "margo-bot",
			Repos: []api.WatchRepo{
				{Name: "klarkxy/public-app", WatchMode: "inherit", InScope: true, Scan: "success", ReadPulls: "available", WriteReview: "available"},
				{Name: "klarkxy/pending-app", WatchMode: "include", InScope: true, Scan: "blocked", ReadPulls: "pending_invitation", WriteReview: "pending_invitation", Sources: []string{"config", "invitation"}},
			},
		},
		cfg:                 store.Config{Model: "m", Language: "zh", Watch: store.WatchConfig{Owners: []string{"klarkxy"}, Who: "all"}},
		hasCfg:              true,
		acceptInviteRefresh: &api.WatchRefresh{RefreshID: "ref-accept-1", State: "queued", Mode: "full"},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.openRepositoryPicker()

	// 1. Accessible repository in discovery does not show invite helper.
	m.cfgForm.NewRepoName = "klarkxy/public-app"
	v := ui.NewTester(m.View, 1164, 950)
	v.Frame()
	if v.HasText(m.Text("inviteAccept")) {
		t.Fatal("accessible repository should not show invite helper in picker")
	}

	// 2. Unlisted private repository shows copy login, collaborator settings link, and accept button.
	m.cfgForm.NewRepoName = "klarkxy/novel-net"
	v.Frame()
	saveInviteShot(t, m, "invite-picker-private", 1164, 780)
	copyLabel := fmt.Sprintf(m.Text("inviteCopyLogin"), "margo-bot")
	if !v.HasText(copyLabel) || !v.HasText(m.Text("inviteOpenSettings")) || !v.HasText(m.Text("inviteAccept")) {
		t.Fatalf("missing private repo invite actions in picker: copy=%v settings=%v accept=%v",
			v.HasText(copyLabel), v.HasText(m.Text("inviteOpenSettings")), v.HasText(m.Text("inviteAccept")))
	}
	if err := v.Click(copyLabel); err != nil {
		t.Fatalf("click copy login: %v", err)
	}
	v.Frame()
	if !v.HasText(fmt.Sprintf(m.Text("inviteCopiedLogin"), "margo-bot")) {
		t.Fatal("expected copied login feedback")
	}

	// 3. Clicking Accept invokes AcceptRepoInvitation, updates rediscovery, and renders success message.
	done := make(chan struct{}, 1)
	m.Redraw = func() {
		select {
		case done <- struct{}{}:
		default:
		}
	}
	if err := v.Click(m.Text("inviteAccept")); err != nil {
		t.Fatalf("click accept invite: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := m.inviteSnapshot(); st.inFlightRepo == "" && st.lastRepo == "klarkxy/novel-net" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := m.inviteSnapshot()
	if !st.lastOK || !strings.Contains(st.lastMessage, "klarkxy/novel-net") {
		t.Fatalf("unexpected invite state after accept: %+v", st)
	}
	f.mu.Lock()
	calls := append([]string{}, f.acceptInviteCalls...)
	f.mu.Unlock()
	if len(calls) != 1 || calls[0] != "klarkxy/novel-net" {
		t.Fatalf("acceptInviteCalls = %v, want [klarkxy/novel-net]", calls)
	}
	v.Frame()
	if !v.HasText(st.lastMessage) {
		t.Fatalf("picker missing accepted feedback %q", st.lastMessage)
	}

	// 4. Business 404 from API formats localized invite-first hint, while legacy 404 shows legacy service hint.
	f.mu.Lock()
	f.acceptInviteErr = &api.Error{Status: 404, Code: "invitation_not_found", Message: "no pending repository invitation found"}
	f.mu.Unlock()
	m.cfgForm.NewRepoName = "klarkxy/uninvited"
	v.Frame()
	if err := v.Click(m.Text("inviteAccept")); err != nil {
		t.Fatalf("click accept for uninvited: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur := m.inviteSnapshot(); cur.inFlightRepo == "" && cur.lastRepo == "klarkxy/uninvited" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st = m.inviteSnapshot()
	wantErr := fmt.Sprintf(m.Text("inviteNotFound"), "klarkxy/uninvited", "margo-bot")
	if st.lastOK || st.lastMessage != wantErr {
		t.Fatalf("404 invite state = %+v, want %q", st, wantErr)
	}

	if got := m.formatInviteError(&api.Error{Status: 404, Message: "Not Found"}, "klarkxy/uninvited", "margo-bot"); got != m.Text("inviteLegacyService") {
		t.Fatalf("legacy 404 message = %q, want %q", got, m.Text("inviteLegacyService"))
	}

	// Recovered repository with historical "invitation" source is not treated as pending.
	if repoHasPendingInvite(api.WatchRepo{Name: "klarkxy/recovered", Sources: []string{"invitation"}, ReadPulls: "available", WriteReview: "available"}) {
		t.Fatal("recovered available repository should not be flagged as pending invitation")
	}

	// Account/discovery reset clears stale invite feedback and copied state.
	m.mu.Lock()
	m.clearDiscoveryLocked()
	m.mu.Unlock()
	if st := m.inviteSnapshot(); st.lastMessage != "" || st.copiedLogin != "" {
		t.Fatalf("clearDiscoveryLocked did not clear inviteState: %+v", st)
	}

	// Re-refresh discovery so pending repo test has live inventory again.
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	// 5. Pending invitation repository in picker shows pending hint and accept button without copy-login clutter.
	m.cfgForm.NewRepoName = "klarkxy/pending-app"
	v.Frame()
	if !v.HasText(fmt.Sprintf(m.Text("inviteHintPending"), "klarkxy/pending-app")) || !v.HasText(m.Text("inviteAccept")) {
		t.Fatal("pending invitation repo in picker should show pending hint and accept button")
	}
}

func TestRepoOverviewAndAccessPanelShowAcceptAction(t *testing.T) {
	f := &fakeClient{
		githubLogin: "margo-bot",
		inventory: &api.WatchInventory{
			InventoryVersion: "v1",
			ConfigRevision:   "current",
			State:            "complete",
			Login:            "margo-bot",
			Repos: []api.WatchRepo{
				{Name: "klarkxy/private-pending", WatchMode: "include", InScope: true, Scan: "blocked", ReadPulls: "pending_invitation", WriteReview: "pending_invitation", Sources: []string{"config", "invitation"}},
			},
		},
		status: api.Status{
			Readiness: "ready",
			RepoAccess: []gh.RepoAccess{{
				Repo:        "klarkxy/private-pending",
				Reviewer:    "margo-bot",
				ReadPulls:   gh.AccessPending,
				WriteReview: gh.AccessPending,
				CheckedAt:   time.Now(),
				SettingsURL: "https://github.com/klarkxy/private-pending/settings/access",
				InviteURL:   "https://github.com/klarkxy/private-pending/invitations",
				Blocked:     true,
			}},
		},
		cfg:    store.Config{Model: "m", Language: "en", Watch: store.WatchConfig{Who: "all"}, Repos: []store.RepoConfig{{Name: "klarkxy/private-pending", WatchMode: store.RepoWatchInclude}}},
		hasCfg: true,
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.openRepoList("klarkxy/private-pending")
	v := ui.NewTester(m.View, 1164, 950)
	v.Frame()
	saveInviteShot(t, m, "invite-overview-pending", 1164, 780)
	if !v.HasText(m.Text("inviteAccept")) {
		t.Fatal("repo overview missing Accept invitation button")
	}

	v2 := ui.NewTester(func(c *ui.Context) { m.repoAccessPanel(c, f.status.RepoAccess) }, 900, 500)
	v2.Frame()
	if !v2.HasText(m.Text("inviteAccept")) {
		t.Fatal("repoAccessPanel missing Accept invitation button")
	}
}

func saveInviteShot(t *testing.T, m *Model, name string, w, h int) {
	t.Helper()
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	img := ui.Render(m.View, w, h, 1)
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}
