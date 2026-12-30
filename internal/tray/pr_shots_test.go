package tray

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
)

func showFailures(app *App) {
	app.drain()
	client := app.client.(*fakeClient)
	moreFailures(client)
	client.status.Running, client.status.Concurrency = 4, 5
	client.status.Workers = &review.PoolSnapshot{Active: 13, Limit: 20}
	failed := &client.prs[1]
	failed.Title = "fix(stream): resume a review after the model connection drops"
	failed.Last.Model = "deepseek/deepseek-v4.1-flash"
	failed.Last.ErrorClass = policy.ErrClassProviderTransient
	failed.Last.Error = "model API returned HTTP 503: connection closed before the final response"
	for index, attempt := range client.attempts[failed.Key.String()] {
		attempt.Model = failed.Last.Model
		attempt.ErrorClass, attempt.Error = failed.Last.ErrorClass, failed.Last.Error
		client.attempts[failed.Key.String()][index] = attempt
	}
	next := *app.snap
	next.Status = client.status
	next.Items = classifyPRs(client.prs, client.drafts)
	app.snap = &next
	app.OpenURL = func(string) error { return nil }
	showScope(app, queueFailed)
	app.prs.selected = failed.Key.String()
}

func showTrash(app *App) {
	showFailures(app)
	rows := app.visiblePRs()
	_ = app.saveRemoval(app.identity(), rows[:3], false)
	showScope(app, queueRemoved)
}

func showBulkRemoval(app *App) {
	showFailures(app)
	items := app.visiblePRs()
	app.askRemoval(items, false)
	app.prs.removal.selected[items[1].Key] = false
}

func showDraftRemoval(app *App) {
	app.drain()
	app.OpenURL = func(string) error { return nil }
	app.openPR("example/chat", 7)
	item, _ := app.selectedPR()
	app.askRemoval([]PRItem{item}, false)
}

func init() {
	extraShots["queue-trash"] = showTrash
	extraShots["remove-bulk"] = showBulkRemoval
	extraShots["remove-draft"] = showDraftRemoval
}

func TestPRShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name    string
		width   float32
		height  float32
		prepare func(*App)
		after   func(*testing.T, *App, *ui.Tester)
	}{
		{"trash-menu", 1180, 760, func(app *App) {
			showFailures(app)
			rows := app.visiblePRs()
			_ = app.saveRemoval(app.identity(), rows[:3], false)
		}, func(t *testing.T, app *App, tt *ui.Tester) {
			trigger, ok := tt.AccessByRole(ui.RoleMenuButton, app.T("queue.filter"))
			if !ok {
				t.Fatalf("missing status menu: %q", tt.Texts())
			}
			tt.ClickAt(trigger.Bounds.Center())
			tt.Frame()
			settleFrames(tt)
			if !tt.HasText(app.T(string(queueRemoved))) {
				t.Fatalf("trash missing from status menu: %q", tt.Texts())
			}
		}},
		{"trash-view", 1180, 760, showTrash, func(t *testing.T, app *App, tt *ui.Tester) {
			if !tt.HasText(app.T("remove.restore")) || !tt.HasText(app.T("remove.bulkRestore")) {
				t.Fatalf("trash view missing restore controls: %q", tt.Texts())
			}
		}},
		{"trash-bulk", 1180, 760, showBulkRemoval, func(t *testing.T, app *App, tt *ui.Tester) {
			want := fmt.Sprintf("%s (%d)", app.T("remove.confirm"), len(app.prs.removal.rows)-1)
			if !tt.HasText(want) {
				t.Fatalf("bulk dialog missing %q: %q", want, tt.Texts())
			}
		}},
		{"trash-draft-dialog", 800, 560, showDraftRemoval, func(t *testing.T, app *App, tt *ui.Tester) {
			if !tt.HasText(app.T("remove.discard")) {
				t.Fatalf("draft dialog missing discard checkbox: %q", tt.Texts())
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dark := range []bool{false, true} {
				app := newTestApp(sampleClient())
				tc.prepare(app)
				tt, done := newScopedTester(t, app.View, tc.width, tc.height, ui.TesterOptions{Dark: dark})
				settleFrames(tt)
				if tc.after != nil {
					tc.after(t, app, tt)
				}
				app.stopAssistantStream()
				if dir != "" {
					name := tc.name
					if dark {
						name += "-dark"
					}
					writePNG(t, filepath.Join(dir, name+".png"), tt)
				}
				done()
			}
		})
	}
}
