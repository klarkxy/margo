package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
	trayapp "github.com/klarkxy/margo/internal/tray"
)

func TestQuitPolicy(t *testing.T) {
	if stopOwned.shouldStop(false) || !stopOwned.shouldStop(true) || keepService.shouldStop(true) || !stopService.shouldStop(false) {
		t.Fatal("wrong quit policy")
	}
}

func TestQuitMenuDuringStartupAndSharedConnection(t *testing.T) {
	holder := &clientHolder{}
	model := trayapp.NewApp(holder)
	var requested []quitMode
	request := func(mode quitMode) { requested = append(requested, mode) }
	holder.lifecycle.Lock()
	items := holder.quitMenu(model, request)
	holder.lifecycle.Unlock()
	items[0].Click(nil, nil)
	holder.set(api.NewClient("http://127.0.0.1:1", "test"))
	items = holder.quitMenu(model, request)
	items[0].Click(nil, nil)
	items[1].Click(nil, nil)
	if len(requested) != 3 || requested[0] != stopOwned || requested[1] != keepService || requested[2] != stopService {
		t.Fatalf("quit actions: %v", requested)
	}
}

func TestQuitWithRealTrayService(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and launches an isolated tray service")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "margo-tray.exe")
	if output, err := exec.CommandContext(ctx, "go", "build", "-buildvcs=false", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build test tray: %v: %s", err, output)
	}
	store.IsolateUserDirsForTest(t)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	for _, keep := range []bool{false, true} {
		owner := &clientHolder{}
		child, err := api.StartTrayService(exe)
		if err != nil {
			t.Fatal(err)
		}
		owner.child = child
		if err := owner.connectChild(ctx); err != nil {
			t.Fatal(err)
		}
		client, err := owner.get()
		if err != nil || !child.Owns(client) {
			t.Fatal("tray did not identify its own service")
		}
		defer func() {
			if child.Running() {
				if status, err := client.Status(ctx); err == nil {
					_ = client.StopService(ctx, status)
					_ = child.Wait(ctx)
				}
			}
		}()
		shared := &clientHolder{}
		if started, err := shared.discoverOrStart(ctx); err != nil || started {
			t.Fatalf("another tray started a duplicate service: %t, %v", started, err)
		}
		unexpected := func(api.Status, bool) bool {
			t.Fatal("unexpected confirmation for an idle private service or detach")
			return false
		}
		if ok, err := shared.prepareQuit(ctx, stopOwned, unexpected); !ok || err != nil || !child.Running() {
			t.Fatalf("shared detach stopped the owner: %t, %v", ok, err)
		}
		var choice quitMode
		items := owner.quitMenu(trayapp.NewApp(owner), func(mode quitMode) { choice = mode })
		if keep {
			items[1].Click(nil, nil)
		} else {
			items[0].Click(nil, nil)
		}
		if ok, err := owner.prepareQuit(ctx, choice, unexpected); !ok || err != nil || child.Running() != keep {
			t.Fatalf("quit (keep=%t): ok=%t, err=%v, running=%t", keep, ok, err, child.Running())
		}
		if keep {
			attached := &clientHolder{c: client}
			confirmed := false
			ok, err := attached.prepareQuit(ctx, stopService, func(status api.Status, owned bool) bool {
				confirmed = !owned && status.CanStop
				return confirmed
			})
			if !ok || !confirmed || err != nil || child.Wait(ctx) != nil {
				t.Fatalf("could not explicitly stop shared service: %t, %v", ok, err)
			}
		}
		if _, err := api.DiscoverContext(ctx); err != api.ErrNotRunning {
			t.Fatalf("unexpected service after quit: %v", err)
		}
	}
}

func TestQuitSharedServiceNeedsConfirmationAndStaysPinned(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			fmt.Fprint(w, `{"can_stop":true,"handoff_id":"original","running":2,"ready":1}`)
		case "/api/serve/stop":
			calls.Add(1)
			w.WriteHeader(http.StatusConflict)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	client := api.NewClient(server.URL, "local")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, mode := range []quitMode{stopOwned, keepService} {
		holder := &clientHolder{c: client}
		if ok, err := holder.prepareQuit(ctx, mode, nil); err != nil || !ok || !holder.closing {
			t.Fatalf("detach: %t, %v", ok, err)
		}
		if _, err := holder.discoverOrStart(ctx); err != context.Canceled {
			t.Fatalf("late startup: %v", err)
		}
	}
	holder := &clientHolder{c: client}
	if ok, err := holder.prepareQuit(ctx, stopService, func(status api.Status, owned bool) bool {
		if owned || status.Running != 2 || status.Ready != 1 {
			t.Fatal("incorrect stop warning")
		}
		return false
	}); ok || err != nil || holder.closing || calls.Load() != 0 {
		t.Fatalf("cancel: %t, %v", ok, err)
	}
	if ok, err := holder.prepareQuit(ctx, stopService, func(api.Status, bool) bool {
		holder.set(nil)
		return true
	}); ok || err == nil || holder.closing || calls.Load() != 1 {
		t.Fatalf("failed stop dismissed tray or changed target: %t, %v", ok, err)
	}
}
