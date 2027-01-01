package watch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestSourceTimeoutRetriesOnlyDueOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var slow, healthy, invites, probes, pulls atomic.Int32
		transport := accessTransport(func(r *http.Request) (*http.Response, error) {
			body := "[]"
			switch r.URL.Path {
			case "/user":
				body = `{"login":"viewer"}`
			case "/users/a", "/users/b":
				body = `{"type":"User"}`
			case "/users/a/repos":
				if slow.Add(1) == 2 {
					<-r.Context().Done()
					return nil, r.Context().Err()
				}
				body = `[{"full_name":"a/app"}]`
			case "/users/b/repos":
				healthy.Add(1)
			case "/user/repos":
			case "/user/repository_invitations":
				invites.Add(1)
			case "/graphql":
				probes.Add(1)
				body = `{"data":{"viewer":{"login":"viewer"},"repository":{"nameWithOwner":"a/app","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":1}}}}`
			case "/repos/a/app/pulls":
				pulls.Add(1)
				body = `[{"number":1,"state":"open","head":{"sha":"abc"},"requested_reviewers":[]}]`
			default:
				t.Errorf("unexpected request %s", r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: transport}}
		w := New(Options{GitHub: client, RoundBudget: 12 * time.Second, ProbeReserve: 2 * time.Second})
		cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"a", "b"}}}
		roundPoll(t, w, cfg)
		covered := w.DiscoverySnapshot().LastFullCoverageAt
		time.Sleep(time.Hour)
		res := roundPoll(t, w, cfg)
		s := w.DiscoverySnapshot()
		row := s.Owners["a"]
		if row.Primary.ErrorCode != "timeout" || !row.NextDiscoveryAt.After(time.Now()) || res.Outcome.Summary.FailureKind != "timeout" {
			t.Fatalf("timeout: %+v %+v", row, res.Outcome)
		}
		if res.Outcome.RoundBudget != 12*time.Second || res.Outcome.Elapsed <= 0 || res.Outcome.Elapsed >= res.Outcome.RoundBudget {
			t.Fatalf("poll timing: %+v", res.Outcome)
		}
		if probes.Load() != 2 || pulls.Load() != 2 || s.Scans["a/app"].LastOpenCount != 1 || !s.LastFullCoverageAt.Equal(covered) {
			t.Fatalf("lost access or scan after timeout: %+v", s)
		}
		time.Sleep(time.Until(row.NextDiscoveryAt) - time.Second)
		res = roundPoll(t, w, cfg)
		if slow.Load() != 2 || healthy.Load() != 2 || pulls.Load() != 3 || res.Outcome.Summary.FailedOwners != 1 || !w.DiscoverySnapshot().LastFullCoverageAt.Equal(covered) {
			t.Fatalf("before retry: %+v %+v", w.DiscoverySnapshot(), res.Outcome)
		}
		time.Sleep(time.Second)
		roundPoll(t, w, cfg)
		s = w.DiscoverySnapshot()
		if slow.Load() != 3 || healthy.Load() != 2 || invites.Load() != 2 || pulls.Load() != 4 || s.Owners["a"].State != "complete" || !s.LastFullCoverageAt.Equal(time.Now()) {
			t.Fatalf("recovery: %+v", s)
		}
	})
}

func TestSourceUnavailableRetriesAfterCooldown(t *testing.T) {
	for _, hint := range []string{"", "120"} {
		t.Run("Retry-After="+hint, func(t *testing.T) {
			now := time.Unix(1733000000, 0)
			var primary, affiliated, invites atomic.Int32
			w := roundWatcher(t, Options{Now: func() time.Time { return now }}, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"o"}`)
					return
				case "/user/repos":
					if r.URL.Query().Has("affiliation") {
						affiliated.Add(1)
					} else if primary.Add(1) == 1 {
						if hint != "" {
							w.Header().Set("Retry-After", hint)
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				case "/user/repository_invitations":
					invites.Add(1)
				default:
					t.Errorf("unexpected request %s", r.URL)
				}
				fmt.Fprint(w, "[]")
			})
			cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"o"}}}
			roundPoll(t, w, cfg)
			due := w.DiscoverySnapshot().Owners["o"].NextDiscoveryAt
			if !due.After(now) || hint != "" && !due.Equal(now.Add(2*time.Minute)) {
				t.Fatalf("retry at %v, now %v", due, now)
			}
			now = due.Add(-time.Second)
			roundPoll(t, w, cfg)
			if primary.Load() != 1 {
				t.Fatal("retried before cooldown expired")
			}
			now = due
			roundPoll(t, w, cfg)
			if primary.Load() != 2 || affiliated.Load() != 1 || invites.Load() != 1 || w.DiscoverySnapshot().Owners["o"].State != "complete" {
				t.Fatalf("recovery: %+v", w.DiscoverySnapshot())
			}
		})
	}
}

func TestSlowOwnerPages(t *testing.T) {
	for _, mode := range []string{"retry", "identity", "config", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var first, second atomic.Int32
				login := "viewer"
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					body := "[]"
					h := http.Header{}
					switch r.URL.Path {
					case "/user":
						body = fmt.Sprintf(`{"login":%q}`, login)
					case "/users/owner":
						body = `{"type":"User"}`
					case "/users/owner/repos":
						next := r.URL.Query().Get("page") == "2"
						if next && mode == "cancel" && first.Load() == 1 {
							cancel()
						}
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(10 * time.Second):
						}
						if next {
							second.Add(1)
							body = `[{"full_name":"owner/second"}]`
						} else {
							first.Add(1)
							h.Set("Link", `</users/owner/repos?page=2>; rel="next"`)
							body = `[{"full_name":"owner/first"}]`
						}
					case "/graphql":
						var q struct{ Variables map[string]string }
						_ = json.NewDecoder(r.Body).Decode(&q)
						body = fmt.Sprintf(`{"data":{"viewer":{"login":%q},"repository":{"nameWithOwner":"owner/%s","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, login, q.Variables["name"])
					}
					return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				w := New(Options{GitHub: client})
				cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
				staged, commit := w.StageDiscovery()
				res, err := staged.Poll(ctx, cfg, nil)
				if mode == "cancel" {
					if err != context.Canceled {
						t.Fatalf("cancel: %v", err)
					}
				} else if err != nil || !commit(res.Outcome) {
					t.Fatalf("first poll: %v", err)
				}
				if !w.DiscoverySnapshot().LastFullCoverageAt.IsZero() || second.Load() != 0 {
					t.Fatal("partial coverage accepted")
				}
				if mode == "identity" {
					login = "other"
				} else if mode == "config" {
					roundPoll(t, w, store.Config{})
				}
				time.Sleep(2 * time.Minute)
				roundPoll(t, w, cfg)
				if mode == "retry" && (first.Load() != 2 || second.Load() != 1 || w.DiscoverySnapshot().LastFullCoverageAt.IsZero()) {
					t.Fatal("first due retry did not complete coverage")
				}
				if mode != "retry" && (first.Load() != 2 || second.Load() != 0) {
					t.Fatalf("stale retry reused: first=%d second=%d", first.Load(), second.Load())
				}
				time.Sleep(2 * time.Minute)
				roundPoll(t, w, cfg)
				s := w.DiscoverySnapshot()
				t.Logf("first=%d second=%d owner=%s", first.Load(), second.Load(), s.Owners["owner"].State)
				if second.Load() != 1 || s.Repositories["owner/second"].FullName == "" || s.Scans["owner/second"].State != "success" || s.LastFullCoverageAt.IsZero() || s.Access["owner/second"].WriteReview != gh.AccessAvailable {
					t.Fatal("slow owner never covered")
				}
			})
		})
	}
}

func TestOwnerCursor(t *testing.T) {
	for _, mode := range []string{"long", "five", "seven", "eighteen", "scheduled18", "longer", "changed", "between", "nonanchor", "slowtail", "boundary", "force", "identity", "config", "cancel", "affiliated", "server"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				login := "viewer"
				var pages []int
				delay := 8 * time.Second
				if mode == "boundary" {
					delay = 10 * time.Second
				}
				count := 4
				wide := mode == "scheduled18" || mode == "eighteen" || mode == "seven" || mode == "longer" || mode == "changed" || mode == "between" || mode == "nonanchor" || mode == "slowtail"
				var replace atomic.Bool
				target := 4
				if mode == "nonanchor" {
					target = 2
				}
				if wide {
					count = 7
					delay = 9 * time.Second
					if mode == "eighteen" || mode == "scheduled18" {
						delay = 18 * time.Second
					}
					if mode == "longer" {
						count = 16
					}
				}
				if mode == "five" {
					count = 5
					delay = 11 * time.Second
				}
				if mode == "force" {
					count = 5
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				stop := false
				unavailable := mode == "server"
				started := time.Now()
				client := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
					body := "[]"
					header := http.Header{}
					switch r.URL.Path {
					case "/user":
						body = fmt.Sprintf(`{"login":%q}`, login)
					case "/users/owner":
						if mode == "slowtail" {
							time.Sleep(100 * time.Millisecond)
						}
						body = `{"type":"User"}`
					case "/users/owner/repos", "/user/repos":
						if (mode == "affiliated") != (r.URL.Path == "/user/repos") {
							break
						}
						page, _ := strconv.Atoi(r.URL.Query().Get("page"))
						page = max(1, page)
						if unavailable && page == 3 && len(pages) == 2 && time.Now().Sub(started) > time.Minute {
							unavailable = false
							return &http.Response{StatusCode: 503, Header: header, Body: http.NoBody}, nil
						}
						pageDelay := delay
						if mode == "slowtail" && (page == 1 || page == 4 || page == 6 || page == 7) {
							pageDelay = 14980 * time.Millisecond
						}
						if stop && page == 4 {
							cancel()
						}
						select {
						case <-r.Context().Done():
							return nil, r.Context().Err()
						case <-time.After(pageDelay):
						}
						pages = append(pages, page)
						if page < count {
							header.Set("Link", fmt.Sprintf(`<%s?page=%d>; rel="next"`, r.URL.Path, page+1))
						}
						body = fmt.Sprintf(`[{"full_name":"owner/r%d"}]`, page)
						if replace.Load() && page == target {
							body = `[{"full_name":"owner/replacement"}]`
						}
					case "/graphql":
						var q struct{ Variables map[string]string }
						_ = json.NewDecoder(r.Body).Decode(&q)
						body = fmt.Sprintf(`{"data":{"viewer":{"login":%q},"repository":{"nameWithOwner":"owner/%s","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, login, q.Variables["name"])
					}
					return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				if mode == "scheduled18" {
					client.Scheduler = gh.NewReadScheduler()
					defer client.Scheduler.Close()
				}
				w := New(Options{GitHub: client})
				cfg := store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}
				roundPoll(t, w, cfg)
				before := len(pages)
				if (before == 0) != (mode == "scheduled18") || !w.DiscoverySnapshot().LastFullCoverageAt.IsZero() {
					t.Fatalf("initial pages=%v", pages)
				}
				if mode == "force" {
					w.InvalidateDiscovery()
				} else {
					time.Sleep(2 * time.Minute)
				}
				switch mode {
				case "identity":
					login = "other"
				case "config":
					cfg.Watch.Owners = append(cfg.Watch.Owners, "extra")
				case "cancel":
					stop = true
					if _, err := w.Poll(ctx, cfg, nil); err != context.Canceled {
						t.Fatalf("cancel=%v", err)
					}
					stop = false
					before = len(pages)
					time.Sleep(2 * time.Minute)
				}
				roundPoll(t, w, cfg)
				s := w.DiscoverySnapshot()
				t.Logf("completed pages %v", pages)
				if mode == "identity" || mode == "config" || mode == "cancel" {
					if len(pages) <= before || pages[before] != 1 {
						t.Fatalf("old cursor reused: %v", pages)
					}
					return
				}
				if mode == "server" && (unavailable || !s.LastFullCoverageAt.IsZero()) {
					t.Fatal("503 incorrectly accepted")
				}
				if mode == "force" && len(pages) < count {
					t.Fatalf("force lost recovery budget: %v", pages)
				}
				rounds := 2
				if wide {
					limit := 8
					if mode != "seven" {
						limit = 22
					}
					extended := false
					rejected := false
					for ; rounds < limit && s.LastFullCoverageAt.IsZero(); rounds++ {
						time.Sleep(2 * time.Minute)
						start := time.Now()
						staged, commit := w.StageDiscovery()
						res := roundPoll(t, staged, cfg)
						if !commit(res.Outcome) {
							t.Fatal("staged poll rejected")
						}
						synctest.Wait()
						if (mode == "between" || mode == "nonanchor") && rounds == 5 {
							replace.Store(true)
						}
						elapsed := time.Since(start)
						s = w.DiscoverySnapshot()
						t.Logf("round=%d time=%v state=%s", rounds+1, elapsed, s.Owners["owner"].State)
						maxElapsed := 60 * time.Second
						if mode == "scheduled18" {
							maxElapsed = 75 * time.Second
						}
						if elapsed > maxElapsed {
							t.Fatal("source budget exceeded")
						}
						if replace.Load() && s.Owners["owner"].Primary.ErrorCode == "read_failed" {
							rejected = true
						}
						if elapsed >= 60*time.Second {
							extended = true
							if mode == "changed" {
								replace.Store(true)
							}
						}
						if !s.LastFullCoverageAt.IsZero() && replace.Load() && (!rejected || s.Scans["owner/replacement"].State != "success" || s.Repositories[fmt.Sprintf("owner/r%d", target)].FullName != "") {
							t.Fatal("stale middle accepted")
						}
					}
					if (mode == "between" || mode == "nonanchor") && !rejected {
						t.Fatal("missed change between segments")
					}
					if len(pages) < count {
						t.Fatal("missing verification")
					}
					last := pages[len(pages)-count:]
					t.Logf("final independent pass %v", last)
					for i, n := range last {
						want := count - 1 - i
						if i == count-1 {
							want = count
						}
						if n != want {
							t.Fatalf("incomplete final pass: %v", last)
						}
					}
					if !extended || s.LastFullCoverageAt.IsZero() || len(s.Repositories) != count || s.Scans[fmt.Sprintf("owner/r%d", count)].State != "success" {
						t.Fatal("failed to converge")
					}
					return
				}
				for ; rounds < 5 && s.LastFullCoverageAt.IsZero(); rounds++ {
					time.Sleep(2 * time.Minute)
					start := time.Now()
					offset := len(pages)
					roundPoll(t, w, cfg)
					if mode == "five" && rounds == 3 && time.Since(start) != 33750*time.Millisecond {
						t.Fatalf("verification window %v", time.Since(start))
					}
					if mode == "five" && rounds == 4 && fmt.Sprint(pages[offset:]) != "[4 3 2 1 5]" {
						t.Fatalf("mixed verification rounds %v", pages[offset:])
					}
					s = w.DiscoverySnapshot()
				}
				t.Logf("rounds=%d including offset checks %v", rounds, pages)
				if len(pages) < 2*count || pages[len(pages)-1] != count || len(s.Repositories) != count || s.LastFullCoverageAt.IsZero() || s.Scans[fmt.Sprintf("owner/r%d", count)].State != "success" {
					t.Fatalf("incomplete: pages=%v owner=%s", pages, s.Owners["owner"].State)
				}
				for i, n := range pages[len(pages)-count : len(pages)-1] {
					if n != count-1-i {
						t.Fatalf("wrong prefix check: %v", pages)
					}
				}
				for i, n := range pages[:count] {
					if n != i+1 {
						t.Fatalf("restarted: %v", pages)
					}
				}
			})
		})
	}
}

func TestRepoPageDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ option, want time.Duration }{{0, 30 * time.Second}, {4 * time.Second, 4 * time.Second}, {time.Hour, 30 * time.Second}} {
			var listed bool
			c := &gh.Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: accessTransport(func(r *http.Request) (*http.Response, error) {
				want := 15 * time.Second
				body := "[]"
				switch r.URL.Path {
				case "/user":
					body = `{"login":"owner"}`
				case "/user/repos":
					want = tc.want
					listed = true
				}
				deadline, ok := r.Context().Deadline()
				if !ok || time.Until(deadline) != want {
					t.Errorf("%s deadline %v want %v", r.URL, time.Until(deadline), want)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			w := New(Options{GitHub: c, RepoPageTimeout: tc.option})
			staged, _ := w.StageDiscovery()
			staged.RefreshDiscoveredRepos(t.Context(), store.Config{Watch: store.WatchConfig{Owners: []string{"owner"}}}, nil)
			if !listed {
				t.Fatal("no listing")
			}
		}
	})
}
