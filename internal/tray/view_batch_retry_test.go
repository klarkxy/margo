package tray

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

var batchRetrySizes = []baselineSize{{"wide", 1164, 751}, {"narrow", 480, 750}}

type batchUIClient struct {
	*fakeClient
	preview engine.BatchPreview
	receipt engine.BatchProgress
	commits int
}

func (f *batchUIClient) PreviewBatchRetry(_ context.Context, filter engine.BatchFilter) (engine.BatchPreview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := engine.BatchPreview{ID: "preview-" + fmt.Sprint(filter.AttemptIDs), Account: "alex", ExpiresAt: time.Now().Add(10 * time.Minute), Skipped: map[string]int{}}
	for _, pr := range f.prs {
		last := pr.Last
		if id := batchRetryAttemptID(pr); id != "" && (last == nil || last.ID != id) && pr.Current != nil && pr.Current.LastFailure != nil {
			last = pr.Current.LastFailure
		}
		if last == nil || (len(filter.AttemptIDs) > 0 && !slices.Contains(filter.AttemptIDs, last.ID)) {
			continue
		}
		var params state.ReviewParams
		if last.Params != nil {
			params = *last.Params
		}
		item := engine.BatchItem{Key: pr.Key, Head: pr.Head, AttemptID: last.ID, Hits: 1, Params: params}
		switch pr.Key.Number {
		case 43:
			item.Status, item.Reason = "verify", "verify"
			p.Verify++
		case 44:
			item.Status, item.Reason = "skipped", "head_changed"
			p.Skipped[item.Reason]++
		default:
			item.Status = "ready"
			p.Retryable++
		}
		p.Items = append(p.Items, item)
	}
	p.Hits, p.PRs = len(p.Items), len(p.Items)
	f.preview = p
	return p, nil
}

func (f *batchUIClient) CommitBatchRetry(_ context.Context, c engine.BatchCommit) (engine.BatchProgress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits++
	if c.PreviewID != f.preview.ID || c.Account != f.preview.Account || c.BatchID == "" {
		return engine.BatchProgress{}, engine.ErrBatchConflict
	}
	p := engine.BatchProgress{BatchID: c.BatchID, Account: c.Account}
	for _, item := range f.preview.Items {
		if !c.All && !slices.Contains(c.AttemptIDs, item.AttemptID) {
			continue
		}
		switch item.Status {
		case "ready":
			item.Status = "queued"
		case "verify":
			item.Status, item.Reason = "deferred", "rate_limit"
		}
		p.Items = append(p.Items, item)
	}
	f.receipt = p
	return p, nil
}

func (f *batchUIClient) BatchRetryProgress(_ context.Context, id string) (engine.BatchProgress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id != f.receipt.BatchID {
		return engine.BatchProgress{}, engine.ErrBatchNotFound
	}
	return f.receipt, nil
}

func (f *batchUIClient) StopBatchRetry(ctx context.Context, id string) (engine.BatchProgress, error) {
	p, err := f.BatchRetryProgress(ctx, id)
	p.Done, p.Stopped = true, true
	return p, err
}

func batchUIFixture(t *testing.T, lang string) (*Model, *batchUIClient) {
	t.Helper()
	f := &batchUIClient{fakeClient: &fakeClient{status: baselineStatus(lang), githubLogin: "alex"}}
	for n := 41; n <= 44; n++ {
		pr := errorPRView("studio/editor", n, fmt.Sprintf("run-%d", n))
		pr.Last.ErrorClass = policy.ErrClassGitHubTransient
		pr.Last.Params = &state.ReviewParams{Model: "local/reviewer", Effort: "high", Intensity: "light"}
		f.prs = append(f.prs, pr)
		f.attempts = append(f.attempts, *pr.Last)
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return m, f
}

func TestBatchRetryInteraction(t *testing.T) {
	for _, lang := range baselineLanguages {
		for _, size := range batchRetrySizes {
			for _, entry := range []string{"runs", "reviews"} {
				t.Run(lang+"/"+entry+"/"+size.name, func(t *testing.T) {
					m, f := batchUIFixture(t, lang)
					if entry == "runs" {
						m.navigate(navRuns)
					}
					v := ui.NewTester(m.View, size.w, size.h)
					click := func(key string) {
						t.Helper()
						label := m.Text(key)
						baselineReveal(t, v, label, size)
						if err := v.Click(label); err != nil {
							t.Fatalf("click %s: %v, texts=%q", key, err, v.Texts())
						}
						v.Frame()
					}
					wait := func(key string) {
						t.Helper()
						baselineSettle(t, m, v, func(v *ui.Tester) bool {
							return !m.batchSnapshot().Busy && v.HasText(m.Text(key))
						})
					}
					if entry == "runs" {
						click("filterError")
					}
					click("batchRetry")
					wait("batchConfirm")
					click("batchCancel")
					wait("batchRetry")
					if b := m.batchSnapshot(); b.Open || b.Preview.ID != "" {
						t.Fatal("cancel kept the preview")
					}
					click("batchRetry")
					wait("batchConfirm")
					const ref = "studio/editor#41"
					box, ok := v.AccessByRole(ui.RoleCheckBox, ref)
					for i := 0; i < 10 && (!ok || box.Bounds.H <= 0 || box.Bounds.Y+box.Bounds.H > float32(size.h)); i++ {
						v.Scroll(float32(size.w)/2, float32(size.h)/2, 0, 100)
						v.Frame()
						box, ok = v.AccessByRole(ui.RoleCheckBox, ref)
					}
					if !ok || box.Bounds.H <= 0 {
						t.Fatalf("missing checkbox for %s", ref)
					}
					b := box.Bounds
					v.ClickAt(b.X+b.W/2, b.Y+b.H/2)
					v.Frame()
					wait("batchRepreview")
					click("batchRepreview")
					wait("batchConfirm")
					f.mu.Lock()
					commits, singles := f.commits, len(f.reviewRequests)
					f.mu.Unlock()
					if commits != 0 || singles != 0 {
						t.Fatalf("before confirmation: %d commits, %d single retries", commits, singles)
					}
					click("batchConfirm")
					wait("batchStop")
					id := m.batchSnapshot().Progress.BatchID
					click("batchClose")
					wait("batchRetry")
					click("batchRetry")
					wait("batchStop")
					if b := m.batchSnapshot(); !b.Open || id == "" || b.Progress.BatchID != id {
						t.Fatalf("reopened batch %q, want %q", b.Progress.BatchID, id)
					}
					click("batchStop")
					wait("batchNew")
					if !m.batchSnapshot().Progress.Stopped {
						t.Fatal("stop did not reach the reopened batch")
					}
					f.mu.Lock()
					defer f.mu.Unlock()
					var ids []string
					for _, item := range f.receipt.Items {
						ids = append(ids, item.AttemptID)
					}
					if f.commits != 1 || len(f.reviewRequests) != 0 || !slices.Equal(ids, []string{"run-42", "run-43", "run-44"}) {
						t.Fatalf("%d commits, %d single retries, receipt %v", f.commits, len(f.reviewRequests), ids)
					}
				})
			}
		}
	}

}

func TestBatchRetryRequiresReadySelection(t *testing.T) {
	for _, entry := range []string{"runs", "reviews"} {
		for _, action := range []policy.Action{policy.ActionIdle, policy.ActionWait, ""} {
			t.Run(entry+"/verify/"+string(action), func(t *testing.T) {
				m, f := batchUIFixture(t, "en")
				f.prs = f.prs[2:3]
				if entry == "runs" {
					m.navigate(navRuns)
					f.prs[0].Action = action
				}
				// The review entry can become uncertain after the current PR lookup.
				var err error
				if entry == "reviews" {
					err = m.RetryAll(t.Context())
					f.prs[0].Action = action
				} else {
					err = m.previewBatch(t.Context(), engine.BatchFilter{})
				}
				if err != nil {
					t.Fatal(err)
				}
				p := m.batchSnapshot().Preview
				if p.Retryable != 0 || p.Verify != 1 || len(p.Items) != 1 || p.Items[0].Reason != "verify" {
					t.Fatalf("verify preview %+v", p)
				}
				v := ui.NewTester(m.View, 480, 750)
				v.Frame()
				v.Frame()
				button, ok := v.AccessByRole(ui.RoleButton, m.Text("batchConfirm"))
				if err := m.confirmBatch(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !ok || !button.Disabled || !v.HasText(m.Text("batch_verify")) || !v.HasText(m.Text("batchVerifyOnly")) || !v.HasText(m.Text("batchCheckAgain")) || f.commits != 0 || m.batchSnapshot().Pending.BatchID != "" {
					t.Fatalf("verify only: disabled=%v commits=%d", button.Disabled, f.commits)
				}
			})
		}
		t.Run(entry+"/mixed", func(t *testing.T) {
			m, f := batchUIFixture(t, "en")
			f.prs = f.prs[1:3]
			var err error
			if entry == "reviews" {
				err = m.RetryAll(t.Context())
			} else {
				m.navigate(navRuns)
				err = m.previewBatch(t.Context(), engine.BatchFilter{})
			}
			if err != nil {
				t.Fatal(err)
			}
			m.toggleBatch([]string{"run-42"}, false)
			v := ui.NewTester(m.View, 1164, 751)
			v.Frame()
			v.Frame()
			button, ok := v.AccessByRole(ui.RoleButton, m.Text("batchRepreview"))
			if err := m.confirmBatch(t.Context()); err != nil || !ok || !button.Disabled || f.commits != 0 || m.batchSnapshot().Preview.Verify != 1 {
				t.Fatalf("last ready removed: %+v %v", m.batchSnapshot(), err)
			}
			m.toggleBatch([]string{"run-42"}, true)
			v.Frame()
			v.Frame()
			button, ok = v.AccessByRole(ui.RoleButton, m.Text("batchConfirm"))
			if err := m.confirmBatch(t.Context()); err != nil || !ok || button.Disabled || f.commits != 1 || len(f.receipt.Items) != 2 {
				t.Fatalf("mixed control: %+v %v", f.receipt, err)
			}
		})
	}
}

func TestBatchRetryShots(t *testing.T) {
	for _, lang := range baselineLanguages {
		for _, size := range batchRetrySizes {
			t.Run(lang+"/"+size.name, func(t *testing.T) {
				m, _ := batchUIFixture(t, lang)
				m.navigate(navRuns)
				if err := m.previewBatch(t.Context(), engine.BatchFilter{Repo: "studio/editor"}); err != nil {
					t.Fatal(err)
				}
				baselineFrame(t, m, lang, "batch-preview", size, func(v *ui.Tester) bool {
					return v.HasText(m.Text("batchDraft")) && v.HasText(m.Text("batchConfirm"))
				})
				if err := m.confirmBatch(t.Context()); err != nil {
					t.Fatal(err)
				}
				baselineFrame(t, m, lang, "batch-receipt", size, func(v *ui.Tester) bool {
					return v.HasText(m.Text("batchRefresh")) && v.HasText(m.Text("batchStop"))
				})
				m, _ = batchUIFixture(t, lang)
				m.navigate(navRuns)
				if err := m.previewBatch(t.Context(), engine.BatchFilter{AttemptIDs: []string{"run-43"}}); err != nil {
					t.Fatal(err)
				}
				baselineFrame(t, m, lang, "batch-verify-only", size, func(v *ui.Tester) bool {
					button, ok := v.AccessByRole(ui.RoleButton, m.Text("batchConfirm"))
					return ok && button.Disabled && v.HasText(m.Text("batch_verify"))
				})
			})
		}
	}
}

func TestBatchRetryReasonsAndPartialReceipt(t *testing.T) {
	for _, lang := range baselineLanguages {
		t.Run(lang, func(t *testing.T) {
			m, _ := batchUIFixture(t, lang)
			m.navigate(navRuns)
			reasons := []string{"stale", "succeeded", "retrying", "head_changed", "closed", "running", "no_permission", "publish_failed", "request_missing"}
			p := engine.BatchPreview{ID: "skips", Hits: len(reasons), PRs: len(reasons)}
			m.batch = batchRetryState{Open: true, Preview: p, Selected: map[string]bool{}, Filter: engine.BatchFilter{ErrorType: "github_transient"}}
			for n, reason := range reasons {
				id := fmt.Sprint(n)
				m.batch.Preview.Items = append(m.batch.Preview.Items, engine.BatchItem{Key: state.NewPRKey("fiction", "demo", n+1), AttemptID: id, Status: "skipped", Reason: reason})
				m.batch.Selected[id] = true
			}
			v := ui.NewTester(m.View, 480, 750)
			v.Frame()
			v.Frame()
			button, ok := v.AccessByRole(ui.RoleButton, m.Text("batchConfirm"))
			if !ok || !button.Disabled || !v.HasText(m.Text("batchLegacy")) || !v.HasText(m.Text("batchCause")+": github_transient") {
				t.Fatalf("skips-only preview %v", v.Texts())
			}
			if !v.HasText(m.Text("batchPreview")) {
				t.Fatal("collapsed filters should keep preview recovery visible")
			}
			if err := v.Click(m.Text("batchAdvancedFilters")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			if !v.HasText(m.Text("batchPreview")) || !v.HasText(m.Text("batchTransient")) {
				t.Fatalf("advanced filter actions were not revealed: %q", v.Texts())
			}
			if err := v.Click(m.Text("batchAdvancedFilters")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
			for _, r := range reasons {
				if !v.HasText(m.Text("batch_skipped") + " · " + m.Text("batch_"+r)) {
					t.Errorf("missing reason %s", r)
				}
			}
			m.batch.Progress = engine.BatchProgress{BatchID: "mixed", Items: []engine.BatchItem{
				{AttemptID: "1", Status: "queued"},
				{AttemptID: "2", Status: "finished", Reason: state.OutcomeSucceeded},
				{AttemptID: "3", Status: "finished", Reason: state.OutcomeFailed},
				{AttemptID: "4", Status: "error", Reason: "storage"},
				{AttemptID: "5", Status: "deferred", Reason: string(policy.ReasonQuotaHour)},
			}}
			v.Frame()
			v.Frame()
			var parts []string
			for _, k := range []string{"deferred", "queued", "succeeded", "failed", "error"} {
				parts = append(parts, m.Text("batch_"+k)+" 1")
			}
			if !v.HasText(strings.Join(parts, " · ")) {
				t.Fatalf("mixed receipt %v", v.Texts())
			}
			if want := m.Text("batch_deferred") + " · " + m.runReason(string(policy.ReasonQuotaHour)); !v.HasText(want) {
				t.Fatalf("missing localized policy wait reason %q in %v", want, v.Texts())
			}
		})
	}
}

func TestBatchRetryReenterAfterPRsLeaveFailedState(t *testing.T) {
	for _, entry := range []string{"reviews", "runs"} {
		for _, size := range batchRetrySizes {
			t.Run(entry+"/"+size.name, func(t *testing.T) {
				m, f := batchUIFixture(t, "en")
				m.setup.escaped = true
				if entry == "runs" {
					m.navigate(navRuns)
					m.queueFilter = queueFilterAll
				}
				if err := m.previewBatch(t.Context(), engine.BatchFilter{Repo: "studio/editor"}); err != nil {
					t.Fatal(err)
				}
				if err := m.confirmBatch(t.Context()); err != nil {
					t.Fatal(err)
				}
				id := m.batchSnapshot().Progress.BatchID
				m.showBatch(false)
				// Simulate all PRs transitioning out of failed state once queued.
				for i := range f.prs {
					f.prs[i].Action = policy.ActionRun
					f.prs[i].Reason = policy.ReasonManualRequest
				}
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				v := ui.NewTester(m.View, size.w, size.h)
				v.Frame()
				v.Frame()
				if err := v.Click(m.Text("batchProgress")); err != nil {
					t.Fatalf("missing re-entry button %q: %v (texts=%q)", m.Text("batchProgress"), err, v.Texts())
				}
				v.Frame()
				if got := m.batchSnapshot(); !got.Open || got.Progress.BatchID != id {
					t.Fatalf("re-enter failed: open=%v id=%q want=%q", got.Open, got.Progress.BatchID, id)
				}
			})
		}
	}
}

func TestBatchRetryReenterEmptyInboxWithStoppedHeldCandidate(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		for _, size := range batchRetrySizes {
			t.Run(fmt.Sprintf("confirmed=%t/%s", confirmed, size.name), func(t *testing.T) {
				m, f := batchUIFixture(t, "en")
				m.setup.escaped = true
				stopped := errorPRView("studio/editor", 41, "run-41")
				stopped.Last.ErrorClass = policy.ErrClassGitHubTransient
				stopped.Last.Params = &state.ReviewParams{Model: "local/reviewer"}
				prior := *stopped.Last
				held := testAttempt("held-41", "studio/editor", 41, state.OutcomeInterrupted)
				held.ErrorClass = "batch_stopped_read_held"
				stopped.Last = &held
				stopped.Current = &engine.RunStatus{State: "failed", Reason: string(policy.ReasonFailed), LastFailure: &prior}
				f.prs = []engine.PRView{stopped}
				f.attempts = []engine.AttemptView{held}
				if _, err := m.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !batchRetryCandidate(stopped) {
					t.Fatal("expected stopped-held PR to be a batchRetryCandidate")
				}
				if err := m.previewBatch(t.Context(), engine.BatchFilter{AttemptIDs: []string{"run-41"}}); err != nil {
					t.Fatal(err)
				}
				if confirmed {
					if err := m.confirmBatch(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				m.showBatch(false)
				wantKey := "batchRetry"
				if confirmed {
					wantKey = "batchProgress"
				}
				v := ui.NewTester(m.View, size.w, size.h)
				v.Frame()
				v.Frame()
				if err := v.Click(m.Text(wantKey)); err != nil {
					t.Fatalf("missing reopen button %q: %v (texts=%q)", m.Text(wantKey), err, v.Texts())
				}
				v.Frame()
				if got := m.batchSnapshot(); !got.Open {
					t.Fatalf("reopen failed: %+v", got)
				}
			})
		}
	}
}

func TestBatchRetryReenterClosedPreviewOutsideFailedFilter(t *testing.T) {
	for _, size := range batchRetrySizes {
		t.Run(size.name, func(t *testing.T) {
			m, _ := batchUIFixture(t, "en")
			m.navigate(navRuns)
			if err := m.previewBatch(t.Context(), engine.BatchFilter{Repo: "studio/editor"}); err != nil {
				t.Fatal(err)
			}
			previewID := m.batchSnapshot().Preview.ID
			m.showBatch(false)
			m.queueFilter = queueFilterAll
			v := ui.NewTester(m.View, size.w, size.h)
			v.Frame()
			v.Frame()
			if err := v.Click(m.Text("batchRetry")); err != nil {
				t.Fatalf("missing reopen button outside Failed filter: %v (texts=%q)", err, v.Texts())
			}
			v.Frame()
			if got := m.batchSnapshot(); !got.Open || got.Preview.ID != previewID {
				t.Fatalf("reopen failed: open=%v id=%q want=%q", got.Open, got.Preview.ID, previewID)
			}
		})
	}
}
