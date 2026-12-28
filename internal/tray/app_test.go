package tray

import (
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/store"
)

func newScopedTester(t testing.TB, view func(), w, h float32, opts ui.TesterOptions) (*ui.Tester, func()) {
	t.Helper()
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	tt := ui.NewTesterWith(view, w, h, opts)
	cleanup := sync.OnceFunc(func() {
		t.Helper()
		for _, r := range []struct {
			name string
			at   []string
		}{
			{"Untracked", tt.Untracked()},
			{"OwnedWrites", tt.OwnedWrites()},
			{"StaticEffects", tt.StaticEffects()},
			{"StoreWrites", tt.StoreWrites()},
		} {
			if len(r.at) > 0 {
				t.Errorf("%s: %q", r.name, r.at)
			}
		}
		tt.Close()
	})
	t.Cleanup(cleanup)
	return tt, cleanup
}

func openTester(t testing.TB, view func(), w, h float32, opts ui.TesterOptions) *ui.Tester {
	t.Helper()
	tt, _ := newScopedTester(t, view, w, h, opts)
	return tt
}

// settleFrames advances pending frames and finite mount/transition animations
// until the window rests or a bounded animation budget elapses.
func settleFrames(tt *ui.Tester) {
	for range 5 {
		if !tt.Animating() && !tt.FrameRequested() {
			break
		}
		tt.Advance(200 * time.Millisecond)
	}
	tt.Frame()
}

// syncFrame drains queued closures, bumps reactive state, and renders a frame.
func syncFrame(a *App, tt *ui.Tester) {
	a.SyncUI()
	tt.Frame()
}

func TestCatalogComplete(t *testing.T) {
	for _, k := range catalogKeys() {
		m := catalog[k]
		if strings.TrimSpace(m.zh) == "" || strings.TrimSpace(m.en) == "" || strings.TrimSpace(m.ja) == "" {
			t.Errorf("string %q lacks a translation: %+v", k, m)
		}
		if n := strings.Count(m.zh, "%"); n != strings.Count(m.en, "%") || n != strings.Count(m.ja, "%") {
			t.Errorf("string %q has mismatched format verbs: %+v", k, m)
		}
	}
}

func TestClassifySample(t *testing.T) {
	f := sampleClient()
	items := classifyPRs(f.prs, f.drafts)
	got := map[string]prKind{}
	attn := map[string]attnReason{}
	for _, it := range items {
		got[it.Key] = it.Kind
		attn[it.Key] = it.Attention
	}
	want := map[string]prKind{
		"klarkxy/margo#414":     kindRunning,
		"fei-craft/ds-bot#4616": kindFailed,
		"klarkxy/dorothy#7":     kindDraft,
		"fei-craft/ds-bot#2644": kindCI,
		"klarkxy/doro#12":       kindDone,
		"klarkxy/novel-net#8":   kindSkipped,
		"fei-craft/ds-bot#3377": kindQueued,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: kind %v, want %v", k, got[k], w)
		}
	}
	if attn["fei-craft/ds-bot#4616"] != attnFailed || attn["klarkxy/dorothy#7"] != attnDraft || attn["klarkxy/doro#12"] != attnNone {
		t.Errorf("attention = %v", attn)
	}
}

func TestClassifyClosedNeverNeedsAttention(t *testing.T) {
	f := sampleClient()
	v := f.prs[1] // failed
	v.State = "closed"
	items := classifyPRs([]engine.PRView{v}, nil)
	if items[0].Kind != kindClosed || items[0].Attention != attnNone {
		t.Fatalf("kind = %v attention = %v", items[0].Kind, items[0].Attention)
	}
}

func TestNotificationsSkipFirstObservation(t *testing.T) {
	f := sampleClient()
	var n notifyTracker
	items := classifyPRs(f.prs, f.drafts)
	if ev := n.observe(items, f.drafts); len(ev) != 0 {
		t.Fatalf("first observation announced %v", ev)
	}
	drafts := append(f.drafts, store.DraftSummary{ID: "d-new", Owner: "o", Repo: "r", Number: 1, Status: store.DraftOpen})
	ev := n.observe(items, drafts)
	if len(ev) != 1 {
		t.Fatalf("events = %v", ev)
	}
	if _, ok := ev[0].(EventDraftReady); !ok {
		t.Fatalf("event = %#v", ev[0])
	}
	_, body, id := NotificationText("en", ev[0])
	if id != "draft:d-new" || !strings.Contains(body, "o/r#1") {
		t.Fatalf("text = %q %q", body, id)
	}
}

func TestShellRendersEveryPage(t *testing.T) {
	a := newTestApp(sampleClient())
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	for _, p := range []Page{PagePRs, PageAssistant, PageHistory, PageRepos, PageUsage, PageSettings} {
		a.post(func() { a.navigate(p) })
		tt.Frame()
		if !tt.HasText(a.T("nav.prs")) {
			t.Fatalf("%s: sidebar missing: %q", p, tt.Texts())
		}
	}
	a.stopAssistantStream()
}

func TestOfflineShowsStartAction(t *testing.T) {
	f := sampleClient()
	f.offline = true
	a := newTestApp(f)
	a.StartService = func() {}
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText(a.T("alert.offline")) || !tt.HasText(a.T("service.start")) {
		t.Fatalf("offline texts: %q", tt.Texts())
	}
}

// TestShots renders each page for visual review when MARGO_SHOTS names a
// directory.
func TestShots(t *testing.T) {
	dir := os.Getenv("MARGO_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_SHOTS to render screenshots")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{false, true} {
		for _, p := range []Page{PagePRs, PageAssistant, PageRepos, PageUsage, PageSettings} {
			a := newTestApp(sampleClient())
			a.page = string(p)
			a.OpenURL = func(string) error { return nil }
			if p == PagePRs {
				a.prs.selected = "fei-craft/ds-bot#4616"
			}
			if hook := shotHooks[p]; hook != nil {
				hook(a)
			}
			tt, done := newScopedTester(t, a.View, 1180, 760, ui.TesterOptions{Dark: dark})
			settleFrames(tt)
			a.stopAssistantStream()
			name := strings.TrimPrefix(string(p), "/")
			if dark {
				name += "-dark"
			}
			writePNG(t, filepath.Join(dir, name+".png"), tt)
			done()
		}
		for name, prepare := range extraShots {
			a := newTestApp(sampleClient())
			prepare(a)
			tt, done := newScopedTester(t, a.View, 1180, 760, ui.TesterOptions{Dark: dark})
			settleFrames(tt)
			a.stopAssistantStream()
			if dark {
				name += "-dark"
			}
			writePNG(t, filepath.Join(dir, name+".png"), tt)
			done()
		}
	}
}

// shotHooks let page tests prepare extra state for a page's screenshot. Each
// page's test file sets its own entry from init.
var shotHooks = map[Page]func(a *App){}

// extraShots let page tests render additional named screenshots: each entry
// prepares an app and returns the page to show.
var extraShots = map[string]func(a *App){}

func writePNG(t *testing.T, path string, tt *ui.Tester) {
	t.Helper()
	settleFrames(tt)
	img := tt.Image()
	if img == nil {
		t.Fatalf("%s: no frame", path)
	}
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := png.Encode(out, img); err != nil {
		t.Fatal(err)
	}
}
