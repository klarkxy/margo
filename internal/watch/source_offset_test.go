package watch

import (
	"fmt"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSourceOffset(t *testing.T) {
	for _, mode := range []string{"shift", "duplicate", "paused", "discard"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				phase := 0
				var requests []int
				client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					h := http.Header{}
					body := "[]"
					switch r.URL.Path {
					case "/user":
						body = `{"login":"owner"}`
					case "/user/repos":
						if r.URL.Query().Has("affiliation") {
							break
						}
						n, _ := strconv.Atoi(r.URL.Query().Get("page"))
						n = max(1, n)
						requests = append(requests, n)
						paused := mode == "paused" || mode == "discard"
						if phase == 1 && ((!paused && n == 2) || (paused && n == 3)) {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						names := [][]string{{"a", "b"}, {"target"}}
						if paused {
							names = [][]string{{"a"}, {"b"}, {"target"}}
						}
						if phase >= 2 {
							switch mode {
							case "shift":
								names = [][]string{{"b", "target"}}
							case "duplicate":
								names = [][]string{{"a", "b"}, {"B"}}
							case "paused", "discard":
								names = [][]string{{"new"}, {"fresh"}, {"target"}}
							}
						}
						if n < len(names) {
							h.Set("Link", fmt.Sprintf(`</user/repos?type=owner&page=%d>; rel="next"`, n+1))
						}
						if n <= len(names) {
							var rows []string
							for _, name := range names[n-1] {
								rows = append(rows, fmt.Sprintf(`{"full_name":"owner/%s"}`, name))
							}
							body = "[" + strings.Join(rows, ",") + "]"
						}
					case "/graphql":
						return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
					}
					return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				w := New(Options{GitHub: client})
				cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
				roundPoll(t, w, cfg)
				base := w.DiscoverySnapshot().LastFullCoverageAt
				if base.IsZero() {
					t.Fatal("initial coverage missing")
				}
				phase = 1
				time.Sleep(time.Hour)
				roundPoll(t, w, cfg)
				phase = 2
				if mode == "paused" || mode == "discard" {
					late, lateCommit := w.StageDiscovery()
					staged, commit := w.StageDiscovery()
					staged.InvalidateDiscovery()
					if err := staged.PollDiscoveryOnly(t.Context(), cfg); err != nil {
						t.Fatal(err)
					}
					if mode == "paused" {
						late.InvalidateDiscovery()
						if err := late.PollDiscoveryOnly(t.Context(), cfg); err != nil {
							t.Fatal(err)
						}
						if !commit(nil) {
							t.Fatal("commit failed")
						}
						if lateCommit(nil) {
							t.Fatal("stale generation accepted")
						}
					} else {
						phase = 0
					}
					w.InvalidateDiscovery()
				} else {
					time.Sleep(2 * time.Minute)
				}
				requests = nil
				res, err := w.Poll(t.Context(), cfg, map[string]bool{"owner/target": true})
				if err != nil {
					t.Fatal(err)
				}
				s := w.DiscoverySnapshot()
				t.Logf("requests=%v state=%s repos=%v", requests, s.Owners["owner"].State, s.Repositories)
				if mode == "paused" {
					if len(requests) == 0 || requests[0] != 1 || s.Repositories["owner/new"].FullName == "" || s.Repositories["owner/a"].FullName != "" {
						t.Fatal("paused refresh left stale prefix")
					}
					return
				}
				if mode == "discard" {
					if len(requests) == 0 || requests[0] != 3 || s.Repositories["owner/new"].FullName != "" {
						t.Fatal("discarded generation escaped")
					}
					return
				}
				if s.Owners["owner"].State == "complete" || !s.LastFullCoverageAt.Equal(base) || s.Repositories["owner/target"].FullName == "" || len(res.Vanished) != 0 {
					t.Fatal("unstable listing became authoritative")
				}
				phase = 0
				time.Sleep(2 * time.Minute)
				roundPoll(t, w, cfg)
				if !w.DiscoverySnapshot().LastFullCoverageAt.After(base) {
					t.Fatal("clean rescan did not recover")
				}
			})
		})
	}
}
