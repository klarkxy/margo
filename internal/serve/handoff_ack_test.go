package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestHandoffWithLostAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, id, state string
		accept          bool
	}{
		{"draining", "old", api.DaemonRestarting, true},
		{"other owner", "replacement", api.DaemonReady, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.IsolateUserDirsForTest(t)
			dir := mustStateDir(t)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "serve.lock")
			owner, next := flock.New(path), flock.New(path)
			if ok, err := owner.TryLock(); err != nil || !ok {
				t.Fatalf("setup %t %v", ok, err)
			}
			defer func() { _ = owner.Unlock() }()
			defer func() { _ = next.Unlock() }()
			var reached sync.Once
			checked := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Do(func() { close(checked) })
				if r.Method != http.MethodGet || r.URL.Path != "/api/status" {
					t.Errorf("unexpected operation during recovery: %s %s", r.Method, r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(api.Status{HandoffID: tc.id, Readiness: tc.state})
			}))
			defer server.Close()
			info, _ := json.Marshal(map[string]any{"addr": strings.TrimPrefix(server.URL, "http://"), "token": "fixture", "pid": os.Getpid()})
			if err := os.WriteFile(filepath.Join(dir, "serve.json"), info, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- waitForOwner(ctx, next, "old") }()
			select {
			case <-checked:
			case err := <-done:
				t.Fatalf("did not check owner: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if tc.accept {
				if err := owner.Unlock(); err != nil {
					t.Fatal(err)
				}
			}
			err := <-done
			if (err == nil) != tc.accept || errors.Is(err, context.DeadlineExceeded) || next.Locked() != tc.accept {
				t.Fatalf("unexpected ownership after lost response: %v, owns=%t", err, next.Locked())
			}
		})
	}
}

func TestHandoffWithdrawsOnlyUnacceptedOffers(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		dir := t.TempDir()
		var delayed string
		err := offerHandoff(t.Context(), dir, api.HandoffRequest{}, func(ctx context.Context, request api.HandoffRequest) error {
			delayed = request.Offer
			if accepted {
				if err := acceptHandoff(dir, delayed); err != nil {
					t.Fatal(err)
				}
			}
			return io.ErrUnexpectedEOF
		})
		if (err == nil) != accepted || !accepted && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
		if err := acceptHandoff(dir, delayed); err == nil {
			t.Fatal("late callback consumed a withdrawn or completed offer")
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
			t.Fatal("handoff file leaked", entries, err)
		}
	}
}
