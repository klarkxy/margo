package tray

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

type cacheTestClient struct {
	*fakeClient
	query func(state.PRKey, string) (api.PRCacheDetail, error)
}

func (f *cacheTestClient) PRCache(_ context.Context, key state.PRKey, id string) (api.PRCacheDetail, error) {
	f.record("cache " + id)
	return f.query(key, id)
}

func TestPRCacheFallback(t *testing.T) {
	attempts := []engine.AttemptView{
		{ID: "one", Usage: &state.Usage{UncachedInput: 5, CacheRead: 90, CacheWrite: 5, Output: 1000, Reasoning: 500}},
		{ID: "two", Usage: &state.Usage{CacheWrite: 20}},
		{ID: "three", Usage: &state.Usage{Output: 5}},
		{ID: "four"},
		{ID: "foreign", ReviewLogin: "other", Usage: &state.Usage{CacheRead: 500}},
	}
	page := api.BuildTimeline(nil, attempts, 0)
	page.Before = "four"
	d := prDetails{timeline: reviewScope{login: "reviewer"}.timeline("acme/app", page)}
	v, scope := d.loadedCache(PRItem{})
	if v.Attempts != 4 || v.Reported != 2 || v.Input != 120 || v.Read != 90 || v.Write != 25 ||
		prCacheRate(v.Read, v.Input) != "75.0%" || scope != "prcache.loaded" {
		t.Fatalf("wrong visible sample: %s %+v", scope, v)
	}
	for i, want := range []string{"90.0%", "0.0%", "—", "—"} {
		v := d.attemptCache(&attempts[i])
		if got := prCacheRate(v.Read, v.Input); got != want {
			t.Errorf("attempt %d: got %q, want %q", i, got, want)
		}
	}
	d.timeline = api.Timeline{}
	it := PRItem{View: engine.PRView{Last: &attempts[0], Running: &attempts[3]}}
	if got, scope := d.loadedCache(it); got.Input != 0 || scope != "prcache.current" {
		t.Fatal("a previous run was labelled as current")
	}
}

func TestPRCacheReadScope(t *testing.T) {
	for _, change := range []string{"page", "revision", "PR", "account", "connection", "wrong PR", "wrong attempt", "legacy"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := sampleClient()
				a := newTestApp(f)
				a.drain()
				wait := make(chan struct{})
				a.client = &cacheTestClient{f, func(k state.PRKey, id string) (api.PRCacheDetail, error) {
					<-wait
					switch change {
					case "wrong PR":
						k.Number++
					case "wrong attempt":
						id = "other"
					case "legacy":
						return api.PRCacheDetail{}, &api.Error{Status: http.StatusNotFound}
					}
					return api.PRCacheDetail{PR: k.String(), AttemptID: id, Input: 10, Read: 7}, nil
				}}
				it := a.snap.Items[0]
				d := a.details(it)
				entry := a.loadPRCache(d, "")
				synctest.Wait()
				a.drain()
				if d.loading || entry == nil || !entry.loading || a.loadPRCache(d, "") != entry {
					t.Fatal("cache read blocked or duplicated during timeline load")
				}
				switch change {
				case "page":
					a.loadTimeline(d, it.View.Key, "older")
				case "revision":
					it.View.AttemptsRevision++
					a.details(it)
				case "PR":
					a.details(a.snap.Items[1])
				case "account":
					next := *a.snap
					next.accountEpoch++
					a.snap = &next
				case "connection":
					next := *a.snap
					next.generation++
					a.snap = &next
				}
				close(wait)
				synctest.Wait()
				a.drain()
				switch change {
				case "page":
					if a.loadPRCache(d, "") != entry || entry.detail.Read != 7 {
						t.Fatal("pagination invalidated the PR total")
					}
				case "legacy":
					if !d.cache.unsupported || a.loadPRCache(d, "one") != nil {
						t.Fatal("old endpoint probed again")
					}
				default:
					if entry.detail.Input != 0 {
						t.Fatal("obsolete or mismatched result accepted")
					}
				}
			})
		})
	}
}

func TestPRCacheRetryUsesVisibleAttemptsUntilSuccess(t *testing.T) {
	f := sampleClient()
	a := newTestApp(f)
	a.drain()
	first := true
	a.client = &cacheTestClient{f, func(key state.PRKey, id string) (api.PRCacheDetail, error) {
		if first {
			first = false
			return api.PRCacheDetail{}, context.DeadlineExceeded
		}
		return samplePRCache(key, id)
	}}
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	fallback := a.T("prcache.loaded") + " · " + a.Tf("prcache.hit", "0.0%")
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && a.prs.detail.cache.entries[""] != nil && a.prs.detail.cache.entries[""].failed && !a.prs.detail.loading
	})
	syncFrame(a, tt)
	click(t, tt, a.T("pr.usage"))
	if !tt.HasText(fallback) {
		t.Fatal("missing fallback summary")
	}
	if !tt.HasText(a.Tf("prcache.coverage", 2, 2)) {
		t.Fatal("fallback lost the visible attempt count")
	}
	click(t, tt, a.T("prcache.retry"))
	framesUntil(t, tt, func() bool { return tt.HasText(a.Tf("prcache.coverage", 37, 43)) })
	if tt.HasText(fallback) || tt.HasText(a.T("prcache.retry")) {
		t.Fatal("successful retry kept the fallback")
	}
}

func samplePRCache(key state.PRKey, id string) (api.PRCacheDetail, error) {
	if id == "" {
		return api.PRCacheDetail{PR: key.String(), Input: 2000000, Read: 1806000, Write: 36000, Attempts: 43, Reported: 37}, nil
	}
	return api.PRCacheDetail{
		PR: key.String(), AttemptID: id, Input: 100000, Read: 85000, Write: 4000, Attempts: 1, Reported: 1,
		Stages: []api.PRCacheStage{
			{Kind: "planner", Model: "gateway/model", Turns: 1, Input: 10000, Read: 4000, FirstInput: 10000, FirstRead: 4000},
			{Kind: "reviewer", Model: "gateway/long-context-review-model", Turns: 9, Drops: 2, Input: 90000, Read: 81000,
				FirstInput: 10000, FirstRead: 6500, PriorInput: 70000, PriorRead: 68600, GrowthInput: 8000, GrowthRead: 4200},
		},
	}, nil
}

func TestPRCacheDisclosure(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, dark := range []bool{false, true} {
			for _, w := range []float32{1180, 800} {
				if dir == "" && (dark || lang != "zh") {
					continue
				}
				name, h := "pr-cache-"+lang, float32(760)
				if w == 800 {
					name, h = name+"-narrow", 560
				}
				if dark {
					name += "-dark"
				}
				t.Run(name, func(t *testing.T) {
					checkPRCacheDisclosure(t, dir, name, lang, w, h, dark)
				})
			}
		}
	}
}

func checkPRCacheDisclosure(t *testing.T, dir, name, lang string, w, h float32, dark bool) {
	f := sampleClient()
	ats := f.attempts["acme/web-app#4616"]
	ats[0].Model = "gateway/long-context-review-model"
	ats[0].Usage = &state.Usage{UncachedInput: 11000, CacheRead: 85000, CacheWrite: 4000, Output: 2300}
	ats[1].Usage = nil
	a := newTestApp(f)
	a.drain()
	a.client = &cacheTestClient{f, samplePRCache}
	a.lang = lang
	tt := openTester(t, a.View, w, h, ui.TesterOptions{Dark: dark})
	total := a.T("prcache.total") + " · " + a.Tf("prcache.hit", "90.3%")
	coverage := a.Tf("prcache.coverage", 37, 43)
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && !a.prs.detail.loading && a.prs.detail.cache.entries[""].ready()
	})
	if tt.HasText(total) || tt.HasText(a.Tf("prcache.hit", "85.0%")) {
		t.Fatal("usage or attempt details visible before expansion")
	}
	click(t, tt, a.T("pr.timeline"))
	if f.called("cache "+ats[0].ID) || tt.HasText(coverage) || !tt.HasText(a.Tf("prcache.hit", "85.0%")) || !tt.HasText(a.Tf("prcache.hit", "—")) {
		t.Fatal("collapsed rows fetched details or misreported missing input")
	}
	shot := func(suffix string) {
		if dir != "" {
			writePNG(t, filepath.Join(dir, name+suffix+".png"), tt)
		}
	}
	shot("")
	click(t, tt, a.T("pr.usage"))
	if !tt.HasText(total) || !tt.HasText(coverage) || !tt.HasText(a.Tf("prcache.misses", "194,000", "36,000")) {
		t.Fatalf("missing PR coverage or misses: %v", tt.Texts())
	}
	var row string
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleDisclosure && strings.Contains(n.Name, "85.0%") {
			row = n.Name
		}
	}
	if err := tt.Focus(row); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	framesUntil(t, tt, func() bool { return tt.HasText("gateway/model") })
	for _, text := range []string{a.Tf("prcache.input", "100,000", "85,000"), a.Tf("prcache.misses", "15,000", "4,000"),
		a.Tf("prcache.first", "65.0%"), a.Tf("prcache.prior", "98.0%"), a.Tf("prcache.growth", "52.5%"), a.Tf("prcache.drops", 2)} {
		if !tt.HasText(text) {
			t.Fatalf("missing %q: %v", text, tt.Texts())
		}
	}
	shot("-expanded")
	if w == 800 {
		tt.Scroll(ui.Point{X: w - 80, Y: h / 2}, 0, 360)
		shot("-stages")
	}
	click(t, tt, row)
	if tt.HasText("gateway/model") {
		t.Fatal("timeline entry did not collapse")
	}
	click(t, tt, row)
	if !tt.HasText("gateway/model") || f.called("cache "+ats[1].ID) {
		t.Fatal("reopening an attempt lost its data or fetched a sibling")
	}
}

func TestPRCacheValidationAttributionAndNegativeCount(t *testing.T) {
	if got := cacheCount(-123); got != "-123" {
		t.Fatalf("cacheCount(-123) = %q, want -123", got)
	}
	if got := cacheCount(-12345); got != "-12,345" {
		t.Fatalf("cacheCount(-12345) = %q, want -12,345", got)
	}
	d := &prDetails{account: "reviewer"}
	badUsage := &engine.AttemptView{
		ID:          "bad",
		ReviewLogin: "reviewer",
		Usage:       &state.Usage{UncachedInput: -10, CacheRead: 100},
	}
	if got := d.attemptCache(badUsage); got.Input != 0 || got.Reported != 0 || got.Attempts != 1 {
		t.Fatalf("negative usage was accepted: %+v", got)
	}
	mixed := &engine.AttemptView{
		ID:          "mixed",
		ReviewLogin: "reviewer",
		Publish:     &state.Publication{Account: "other"},
		Usage:       &state.Usage{UncachedInput: 200, CacheRead: 800},
	}
	if got := d.attemptCache(mixed); got.Attempts != 0 || got.Input != 0 || got.Read != 0 {
		t.Fatalf("conflicting review/publish attribution leaked cache usage: %+v", got)
	}
	d.timeline.Events = []api.TimelineEvent{{Attempt: badUsage}, {Attempt: mixed}}
	got, _ := d.loadedCache(PRItem{})
	if got.Attempts != 1 || got.Reported != 0 || got.Input != 0 {
		t.Fatalf("loadedCache leaked invalid or conflicting attempts: %+v", got)
	}
}

func TestPRCacheRefreshClearsUnsupportedAndSameLoginCaseFold(t *testing.T) {
	f := sampleClient()
	var calls int
	a := newTestApp(f)
	a.drain()
	a.client = &cacheTestClient{f, func(key state.PRKey, id string) (api.PRCacheDetail, error) {
		calls++
		if calls == 1 {
			return api.PRCacheDetail{}, &api.Error{Status: http.StatusNotFound, Message: "not found"}
		}
		return api.PRCacheDetail{PR: key.String(), AttemptID: id, Attempts: 1, Reported: 1, Input: 1000, Read: 900}, nil
	}}
	tt := openTester(t, a.View, 1168, 720, ui.TesterOptions{})
	framesUntil(t, tt, func() bool { return a.prs.detail != nil && a.prs.detail.cache.unsupported })
	// Simulate case-only login change before clicking refresh.
	a.snap.AuthLoaded = true
	a.snap.Auth.VerifiedLogin = strings.ToUpper(a.identity())
	syncFrame(a, tt)
	click(t, tt, a.T("pr.timeline"))
	click(t, tt, a.T("common.refresh"))
	framesUntil(t, tt, func() bool {
		return a.prs.detail != nil && !a.prs.detail.cache.unsupported && a.prs.detail.cache.entries[""].ready()
	})
	if got := a.prs.detail.cache.entries[""].detail.Read; got != 900 {
		t.Fatalf("after manual refresh Read = %d, want 900", got)
	}
}
