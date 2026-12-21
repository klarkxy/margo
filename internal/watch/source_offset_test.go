package watch

import (
	"fmt"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSourceOffset(t *testing.T) {
	for _, mode := range []string{"shift", "fresh-shift", "tail-shift", "duplicate", "exported", "paused", "discard"} {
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
						if mode == "tail-shift" || mode == "fresh-shift" {
							names = [][]string{{"a", "b"}, {"c", "d"}, {"target"}}
						}
						if paused {
							names = [][]string{{"a"}, {"b"}, {"target"}}
						}
						if phase >= 2 {
							switch mode {
							case "shift":
								names = [][]string{{"b", "target"}}
							case "tail-shift", "fresh-shift":
								if n == 3 {
									phase = 3
								}
								if phase == 3 {
									names = [][]string{{"a", "b"}, {"d", "target"}}
								}
							case "duplicate", "exported":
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
				if mode != "fresh-shift" {
					roundPoll(t, w, cfg)
				}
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
				if mode == "exported" {
					w.RefreshDiscoveredRepos(t.Context(), cfg, nil)
					row := w.DiscoverySnapshot().Owners["owner"]
					if row.State == "complete" || row.Primary.Complete {
						t.Fatalf("exported refresh accepted overlap: %+v", row)
					}
					return
				}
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
				if s.Owners["owner"].Primary.Complete || s.Owners["owner"].State == "complete" || !s.LastFullCoverageAt.Equal(base) || s.Repositories["owner/target"].FullName == "" || len(res.Vanished) != 0 {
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

func TestPausedInitialOwnerPages(t *testing.T) {
	for _, duplicate := range []bool{true, false} {
		t.Run(fmt.Sprintf("duplicate=%t", duplicate), func(t *testing.T) {
			var overlap atomic.Bool
			overlap.Store(duplicate)
			var pulls atomic.Int32
			w := roundWatcher(t, Options{}, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"owner"}`)
					return
				case r.URL.Path == "/user/repos" && !r.URL.Query().Has("affiliation"):
					name := "a"
					if !r.URL.Query().Has("page") {
						w.Header().Set("Link", `</user/repos?type=owner&page=2>; rel="next"`)
					} else if overlap.Load() {
						name = "A"
					} else {
						name = "b"
					}
					fmt.Fprintf(w, `[{"full_name":"owner/%s"}]`, name)
					return
				case r.URL.Path == "/graphql":
					w.WriteHeader(404)
					return
				case strings.HasSuffix(r.URL.Path, "/pulls"):
					pulls.Add(1)
				}
				fmt.Fprint(w, "[]")
			})
			cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
			w.PausedPoll(t.Context(), cfg)
			s := w.DiscoverySnapshot()
			row := s.Owners["owner"]
			if (row.State == "complete") == duplicate || row.Primary.Complete == duplicate || !s.LastFullCoverageAt.IsZero() || pulls.Load() != 0 {
				t.Fatalf("paused state=%s primary=%t pulls=%d", row.State, row.Primary.Complete, pulls.Load())
			}
			overlap.Store(false)
			w.InvalidateDiscovery()
			roundPoll(t, w, cfg)
			s = w.DiscoverySnapshot()
			if s.Owners["owner"].State != "complete" || s.LastFullCoverageAt.IsZero() || s.Scans["owner/b"].State != "success" || pulls.Load() != 2 {
				t.Fatalf("resume: %+v", s)
			}
		})
	}
}

func TestAffiliatedTimeoutRefreshesPrimary(t *testing.T) {
	for _, added := range []bool{true, false} {
		t.Run(fmt.Sprintf("added=%t", added), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var primary, affiliated int
				client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					body := "[]"
					switch r.URL.Path {
					case "/user":
						body = `{"login":"owner"}`
					case "/user/repos":
						if r.URL.Query().Has("affiliation") {
							affiliated++
							if affiliated <= 2 {
								<-r.Context().Done()
								return nil, r.Context().Err()
							}
						} else {
							primary++
							body = `[{"full_name":"owner/a"}]`
							if added && affiliated >= 2 {
								body = `[{"full_name":"owner/a"},{"full_name":"owner/new"}]`
							}
						}
					case "/graphql":
						return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				w := New(Options{GitHub: client})
				cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
				for round := 1; round <= 3; round++ {
					roundPoll(t, w, cfg)
					s := w.DiscoverySnapshot()
					_, hasNew := s.Repositories["owner/new"]
					t.Logf("round=%d primary=%d affiliated=%d state=%s new=%t", round, primary, affiliated, s.Owners["owner"].State, hasNew)
					if round < 3 {
						if !s.LastFullCoverageAt.IsZero() || s.Owners["owner"].State == "complete" {
							t.Fatal("premature coverage")
						}
					} else if hasNew != added || s.LastFullCoverageAt.IsZero() || s.Owners["owner"].State != "complete" || added && s.Scans["owner/new"].State != "success" {
						t.Fatal("stale primary accepted")
					}
					time.Sleep(2 * time.Minute)
				}
				before := primary
				roundPoll(t, w, cfg)
				if primary != before || affiliated != 3 {
					t.Fatal("fresh complete sources rescanned")
				}
			})
		})
	}
}

func TestSavedTerminalPage(t *testing.T) {
	for _, mode := range []string{"added", "next", "stable", "middle"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var pages []int
				changed := false
				client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					body := "[]"
					h := http.Header{}
					if r.URL.Path == "/user" {
						body = `{"login":"owner"}`
					}
					if r.URL.Path == "/graphql" {
						return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
					}
					if r.URL.Path == "/user/repos" && !r.URL.Query().Has("affiliation") {
						n, _ := strconv.Atoi(r.URL.Query().Get("page"))
						n = max(1, n)
						pages = append(pages, n)
						if n == 1 && len(pages) > 1 && !changed {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						if n == 1 || n == 2 && (mode == "middle" || changed && mode == "next") {
							h.Set("Link", fmt.Sprintf(`</user/repos?type=owner&page=%d>; rel="next"`, n+1))
						}
						body = fmt.Sprintf(`[{"full_name":"owner/r%d"}]`, n)
						if n == 2 && changed && mode == "middle" {
							body = `[{"full_name":"owner/r2b"}]`
						}
						if n == 2 && changed && mode == "added" {
							body = `[{"full_name":"owner/r2"},{"full_name":"owner/r3"}]`
						}
					}
					return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				w := New(Options{GitHub: client})
				cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
				roundPoll(t, w, cfg)
				want := "[1 2 1]"
				if mode == "middle" {
					want = "[1 2 3 2 1]"
				}
				if fmt.Sprint(pages) != want || !w.DiscoverySnapshot().LastFullCoverageAt.IsZero() {
					t.Fatalf("initial %v", pages)
				}
				changed = true
				time.Sleep(2 * time.Minute)
				roundPoll(t, w, cfg)
				s := w.DiscoverySnapshot()
				t.Logf("pages=%v state=%s", pages, s.Owners["owner"].State)
				if mode == "stable" {
					if s.LastFullCoverageAt.IsZero() || s.Owners["owner"].State != "complete" {
						t.Fatal("stable listing rejected")
					}
					return
				}
				if !s.LastFullCoverageAt.IsZero() || s.Owners["owner"].Primary.Complete || s.Owners["owner"].State == "complete" {
					t.Fatal("stale saved page accepted")
				}
				time.Sleep(2 * time.Minute)
				roundPoll(t, w, cfg)
				s = w.DiscoverySnapshot()
				if mode == "middle" && (s.Scans["owner/r2b"].State != "success" || s.Repositories["owner/r2"].FullName != "") {
					t.Fatal("replacement not reconciled")
				}
				if s.LastFullCoverageAt.IsZero() || s.Scans["owner/r3"].State != "success" {
					t.Fatal("new repository missing after refresh")
				}
			})
		})
	}
}
