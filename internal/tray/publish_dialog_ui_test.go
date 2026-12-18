package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type publishPostCall struct {
	id    string
	drops []string
}

// publishBoundClient is a fake service whose previews can be held in flight
// and whose posts are recorded per draft, so a dialog bound to one draft can
// never silently post another.
type publishBoundClient struct {
	*fakeClient
	previews map[string]string

	gateID  string
	gate    chan struct{}
	started chan string

	postGate  chan struct{}
	postStart chan string
	posted    chan publishPostCall

	reconcileGate  chan struct{}
	reconcileStart chan string
}

func newPublishBoundClient(previews map[string]string) *publishBoundClient {
	status := api.Status{Language: "en", APIVersion: api.APIVersion}
	return &publishBoundClient{
		fakeClient:     &fakeClient{status: status},
		previews:       previews,
		started:        make(chan string, 8),
		postStart:      make(chan string, 8),
		posted:         make(chan publishPostCall, 8),
		reconcileStart: make(chan string, 8),
	}
}

func (f *publishBoundClient) DraftPreview(_ context.Context, id string, drop []string) (store.Draft, string, error) {
	if f.gate != nil && id == f.gateID {
		f.started <- id
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewIDs = append(f.previewIDs, id)
	f.previewDrops = append([]string(nil), drop...)
	for _, d := range f.drafts {
		if d.ID == id {
			preview := f.previews[id]
			if preview == "" {
				preview = "preview " + id
			}
			return d, preview, nil
		}
	}
	return store.Draft{}, "", store.ErrDraftNotFound
}

func (f *publishBoundClient) PostDraft(_ context.Context, id string, drop []string) (runner.PostResult, error) {
	f.mu.Lock()
	f.postCalls++
	f.postDrops = append([]string(nil), drop...)
	f.mu.Unlock()
	if f.postStart != nil {
		f.postStart <- id
	}
	if f.postGate != nil {
		<-f.postGate
	}
	f.posted <- publishPostCall{id: id, drops: append([]string(nil), drop...)}
	return runner.PostResult{Warnings: []string{"partial warning"}}, nil
}

func (f *publishBoundClient) ReconcileDraft(_ context.Context, id, intentID string) (runner.PostResult, error) {
	f.mu.Lock()
	f.reconciled = append(f.reconciled, id, intentID)
	f.mu.Unlock()
	if f.reconcileStart != nil {
		f.reconcileStart <- id
	}
	if f.reconcileGate != nil {
		<-f.reconcileGate
	}
	return runner.PostResult{ReviewID: 701, HTMLURL: "https://github.com/owner/alpha/pull/11#pullrequestreview-701"}, nil
}

func publishTestDraft(id, repo string, number int, head string) store.Draft {
	d := draft(id)
	d.Owner, d.Repo, d.Number, d.HeadSHA = "owner", repo, number, head
	return d
}

func publishTestModel(t *testing.T, f *publishBoundClient, drafts ...store.Draft) *Model {
	t.Helper()
	f.drafts = drafts
	f.githubLogin = "klarkxy"
	f.prs = f.prs[:0]
	for _, d := range drafts {
		view := testPRView(d.Owner+"/"+d.Repo, d.Number)
		view.Head, view.Title = d.HeadSHA, d.Title
		f.prs = append(f.prs, view)
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m
}

func roleButton(t *testing.T, view *ui.Tester, label string) ui.Rect {
	t.Helper()
	info, ok := view.AccessByRole(ui.RoleButton, label)
	if !ok || info.Bounds.W <= 0 || info.Bounds.H <= 0 {
		t.Fatalf("missing button %q: %q", label, view.Texts())
	}
	return info.Bounds
}

func waitPosted(t *testing.T, f *publishBoundClient, want publishPostCall) {
	t.Helper()
	select {
	case call := <-f.posted:
		if call.id != want.id || !reflect.DeepEqual(call.drops, want.drops) {
			t.Fatalf("posted %q with drops %v; want %q with %v", call.id, call.drops, want.id, want.drops)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirmation never posted the bound draft")
	}
}

func TestUIPublishBoundPreview(t *testing.T) {
	ctx := context.Background()

	t.Run("refresh and selection keep A bound and click posts once", func(t *testing.T) {
		a := publishTestDraft("draft-a", "alpha", 11, "aaaaaaa111")
		b := publishTestDraft("draft-b", "beta", 22, "bbbbbbb222")
		f := newPublishBoundClient(map[string]string{"draft-a": "Preview A body", "draft-b": "Preview B body"})
		m := publishTestModel(t, f, a, b)
		m.Select("owner/alpha", 11)
		m.SetDropped(a.ID, "b", true)
		if err := m.PreparePublish(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		old := ui.NewTester(m.publishDialog, 1180, 760)
		if !old.HasText("owner/alpha#11") || !old.HasText("Preview A body") {
			t.Fatalf("preview dialog lost A: %q", old.Texts())
		}
		if old.HasText("owner/beta#22") || old.HasText("Preview B body") {
			t.Fatalf("preview dialog leaked B: %q", old.Texts())
		}

		f.mu.Lock()
		f.prs[0].Title = "renamed by a later refresh"
		f.mu.Unlock()
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		m.Select("owner/beta", 22)
		if latest := m.publishState(); latest == nil || latest.draftID != a.ID || latest.number != 11 {
			t.Fatalf("refresh or selection re-bound the dialog: %+v", latest)
		}
		view := ui.NewTester(m.publishDialog, 1180, 760)
		if !view.HasText("owner/alpha#11") || !view.HasText("Preview A body") {
			t.Fatalf("open dialog followed the browsed PR instead of A: %q", view.Texts())
		}
		if view.HasText("owner/beta#22") || view.HasText("Preview B body") {
			t.Fatalf("open dialog picked up the browsed PR B: %q", view.Texts())
		}
		button := roleButton(t, view, m.Text("confirmPublish"))
		view.ClickAt(button.X+button.W/2, button.Y+button.H/2)
		view.ClickAt(button.X+button.W/2, button.Y+button.H/2)
		waitPosted(t, f, publishPostCall{id: a.ID, drops: []string{"b"}})
		select {
		case call := <-f.posted:
			t.Fatalf("repeated click posted again: %+v", call)
		case <-time.After(200 * time.Millisecond):
		}
		f.mu.Lock()
		calls := f.postCalls
		f.mu.Unlock()
		if calls != 1 {
			t.Fatalf("post calls = %d; want 1", calls)
		}
		if m.publishState() != nil {
			t.Fatal("successful post kept the dialog open")
		}
	})

	t.Run("old confirmation never submits B", func(t *testing.T) {
		a := publishTestDraft("draft-a", "alpha", 11, "aaaaaaa111")
		b := publishTestDraft("draft-b", "beta", 22, "bbbbbbb222")
		f := newPublishBoundClient(map[string]string{"draft-a": "Preview A body", "draft-b": "Preview B body"})
		m := publishTestModel(t, f, a, b)
		m.SetDropped(a.ID, "b", true)
		if err := m.PreparePublish(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		boundA := m.publishState()
		if err := m.PreparePublish(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
		boundB := m.publishState()
		if boundA == nil || boundB == nil || boundA == boundB || boundB.draftID != b.ID {
			t.Fatalf("replacement preview = %+v (old %+v)", boundB, boundA)
		}
		view := ui.NewTester(m.publishDialog, 1180, 760)
		if !view.HasText("owner/beta#22") || view.HasText("owner/alpha#11") || view.HasText("Preview A body") {
			t.Fatalf("replacement dialog mixed A into B: %q", view.Texts())
		}
		if err := m.ConfirmPublish(ctx, boundA); err != nil {
			t.Fatal(err)
		}
		waitPosted(t, f, publishPostCall{id: a.ID, drops: []string{"b"}})
		if err := m.ConfirmPublish(ctx, boundA); err == nil {
			t.Fatal("old confirmation posted twice")
		}
		f.mu.Lock()
		calls := f.postCalls
		f.mu.Unlock()
		if calls != 1 {
			t.Fatalf("old confirmation posted %d times; want 1 on A only", calls)
		}
		if latest := m.publishState(); latest == nil || latest != boundB || latest.used {
			t.Fatalf("old confirmation consumed or replaced B: %+v", latest)
		}
		m.CancelPublish()
		if m.publishState() != nil {
			t.Fatal("cancel did not close B after A's old confirmation")
		}
	})

	t.Run("late preview does not replace the current dialog", func(t *testing.T) {
		a := publishTestDraft("draft-a", "alpha", 11, "aaaaaaa111")
		b := publishTestDraft("draft-b", "beta", 22, "bbbbbbb222")
		f := newPublishBoundClient(map[string]string{"draft-a": "Preview A body", "draft-b": "Preview B body"})
		m := publishTestModel(t, f, a, b)
		redrawn := make(chan struct{}, 1)
		m.Redraw = func() {
			select {
			case redrawn <- struct{}{}:
			default:
			}
		}
		m.Select("owner/alpha", 11)
		f.gateID, f.gate = a.ID, make(chan struct{})
		m.Run(m.publishPreviewAction(a.ID, ""))
		select {
		case id := <-f.started:
			if id != a.ID {
				t.Fatalf("started preview for %q; want %q", id, a.ID)
			}
		case <-time.After(time.Second):
			t.Fatal("stale preview never started")
		}
		if err := m.PreparePublish(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
		if got := m.publishState(); got == nil || got.draftID != b.ID {
			t.Fatalf("current preview = %+v; want draft B", got)
		}
		close(f.gate)
		select {
		case <-redrawn:
		case <-time.After(2 * time.Second):
			t.Fatal("late preview never finished")
		}
		got := m.publishState()
		if got == nil || got.draftID != b.ID || got.number != 22 || got.preview != "Preview B body" {
			t.Fatalf("late preview overwrote the current dialog: %+v", got)
		}
		view := ui.NewTester(m.publishDialog, 1180, 760)
		if !view.HasText("owner/beta#22") || view.HasText("owner/alpha#11") || view.HasText("Preview A body") {
			t.Fatalf("dialog no longer shows draft B only: %q", view.Texts())
		}
		f.mu.Lock()
		calls := f.postCalls
		f.mu.Unlock()
		if calls != 0 {
			t.Fatalf("preview writes posted %d reviews", calls)
		}
	})

	t.Run("canceled compact scaled dialog cannot submit", func(t *testing.T) {
		d := publishTestDraft("draft-compact", "alpha", 11, "123456789abcdef")
		preview := strings.Repeat("Preview line that must scroll.\n", 150)
		f := newPublishBoundClient(map[string]string{d.ID: preview})
		m := publishTestModel(t, f, d)
		m.Select("owner/alpha", 11)
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		confirm := m.publishState()
		view := ui.NewTester(m.publishDialog, 1180, 760)
		wide := visibleLabel(t, view, m.Text("confirmPublish"), 1180, 760)
		visibleLabel(t, view, m.Text("cancel"), 1180, 760)

		view.SetSize(650, 420)
		view.SetScale(1.5)
		compact := visibleLabel(t, view, m.Text("confirmPublish"), 650, 420)
		cancelRect := visibleLabel(t, view, m.Text("cancel"), 650, 420)
		if compact.Y >= wide.Y {
			t.Fatalf("actions did not move into the shorter viewport: wide=%+v compact=%+v", wide, compact)
		}
		before, found := view.Find(preview)
		if !found || before.Y+30 >= cancelRect.Y {
			t.Fatalf("compact dialog did not reserve space for the preview: %+v (found %t)", before, found)
		}
		view.Scroll(before.X+20, before.Y+20, 0, 150)
		after, found := view.Find(preview)
		if !found || after.Y >= before.Y {
			t.Fatalf("long preview did not scroll: before=%+v after=%+v (found %t)", before, after, found)
		}
		if got := visibleLabel(t, view, m.Text("confirmPublish"), 650, 420); got != compact {
			t.Fatalf("scrolling moved the publish button: before=%+v after=%+v", compact, got)
		}
		if got := visibleLabel(t, view, m.Text("cancel"), 650, 420); got != cancelRect {
			t.Fatalf("scrolling moved the cancel button: before=%+v after=%+v", cancelRect, got)
		}
		for taps := 0; taps < 8 && !view.Focused(m.Text("cancel")); taps++ {
			view.Key(0, ui.KeyTab)
		}
		if !view.Focused(m.Text("cancel")) {
			t.Fatal("compact dialog's cancel button is not keyboard reachable")
		}
		view.Key(0, ui.KeyEnter)
		if m.publishState() != nil {
			t.Fatal("cancel did not dismiss the compact publish dialog")
		}
		if err := m.ConfirmPublish(ctx, confirm); err == nil {
			t.Fatal("a closed dialog still confirmed its preview")
		}
		f.mu.Lock()
		calls := f.postCalls
		f.mu.Unlock()
		if calls != 0 {
			t.Fatalf("closed dialog posted %d reviews", calls)
		}
	})
}

func TestUIPublishDialogIdentityReconcileAndPosting(t *testing.T) {
	ctx := context.Background()

	t.Run("identity shows target account scope and draft ids", func(t *testing.T) {
		d := publishTestDraft("draft-7f3a2c9e", "alpha", 11, "aaaaaaa111")
		f := newPublishBoundClient(map[string]string{d.ID: "Review preview body"})
		m := publishTestModel(t, f, d)
		m.SetDropped(d.ID, "b", true)
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		view := ui.NewTester(m.publishDialog, 1180, 760)
		for _, want := range []string{
			"owner/alpha#11",
			fmt.Sprintf(m.Text("publishHead"), "aaaaaaa"),
			fmt.Sprintf(m.Text("keptCount"), 1, 2),
			fmt.Sprintf(m.Text("publishVerifiedAccount"), "@klarkxy"),
			fmt.Sprintf(m.Text("publishDraftID"), d.ID),
			"Review preview body",
		} {
			if !view.HasText(want) {
				t.Fatalf("publish dialog missing %q: %q", want, view.Texts())
			}
		}
		if _, ok := view.AccessByRole(ui.RoleButton, m.Text("confirmPublish")); !ok {
			t.Fatal("publish dialog lost its confirm action")
		}
	})

	t.Run("reconcile keeps id receipt and its own cancel rule", func(t *testing.T) {
		d := publishTestDraft("draft-7f3a2c9e", "alpha", 11, "aaaaaaa111")
		d.PublishIntent = &store.PublishIntent{ID: "intent-9f2c", Dropped: []string{"b"}}
		d.Posted = &store.PostRecord{ReviewID: 701, HTMLURL: "https://github.com/owner/alpha/pull/11#pullrequestreview-701"}
		f := newPublishBoundClient(map[string]string{d.ID: "Reconcile preview body"})
		m := publishTestModel(t, f, d)
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		confirm := m.publishState()
		if confirm == nil || confirm.intentID != "intent-9f2c" {
			t.Fatalf("reconcile confirmation = %+v", confirm)
		}
		view := ui.NewTester(m.publishDialog, 1180, 760)
		for _, want := range []string{
			m.Text("reconcileDraft"),
			fmt.Sprintf(m.Text("publishDraftID"), d.ID),
			fmt.Sprintf(m.Text("publishIntentID"), "intent-9f2c"),
			fmt.Sprintf(m.Text("publishHead"), "aaaaaaa"),
			fmt.Sprintf(m.Text("keptCount"), 1, 2),
			fmt.Sprintf("%s: #%d", m.Text("openGitHub"), 701),
		} {
			if !view.HasText(want) {
				t.Fatalf("reconcile dialog missing %q: %q", want, view.Texts())
			}
		}
		if view.HasText(m.Text("confirmPublish")) {
			t.Fatalf("reconcile dialog still offers a fresh post: %q", view.Texts())
		}
		button, ok := view.AccessByRole(ui.RoleButton, m.Text("reconcileDraft"))
		if !ok || button.Disabled {
			t.Fatalf("reconcile primary action = %+v (found %t)", button, ok)
		}
		linkLabel := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), 701)
		if _, ok := view.AccessByRole(ui.RoleLink, linkLabel); !ok {
			t.Fatalf("reconcile receipt is not a link: %q", view.Texts())
		}

		// While reconciling, the title says so, the primary action is locked
		// and cancel stays available exactly as cancelPublish allows.
		f.reconcileGate = make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- m.ConfirmPublish(ctx, confirm) }()
		select {
		case id := <-f.reconcileStart:
			if id != d.ID {
				t.Fatalf("reconciled %q; want %q", id, d.ID)
			}
		case <-time.After(time.Second):
			t.Fatal("reconciliation never started")
		}
		posting := ui.NewTester(m.publishDialog, 1180, 760)
		if !posting.HasText(m.Text("reconcilingDraft")) || posting.HasText(m.Text("publishingDraft")) {
			t.Fatalf("reconcile posting title = %q", posting.Texts())
		}
		if primary, ok := posting.AccessByRole(ui.RoleButton, m.Text("reconcileDraft")); !ok || !primary.Disabled {
			t.Fatalf("reconcile primary action during posting = %+v (found %t)", primary, ok)
		}
		if cancel, ok := posting.AccessByRole(ui.RoleButton, m.Text("cancel")); !ok || cancel.Disabled {
			t.Fatalf("reconcile cancel during posting = %+v (found %t)", cancel, ok)
		}
		close(f.reconcileGate)
		if err := <-done; err != nil {
			t.Fatalf("reconciliation failed: %v", err)
		}
		if m.publishState() != nil {
			t.Fatal("completed reconciliation left its dialog open")
		}
		f.mu.Lock()
		reconciled, calls := append([]string(nil), f.reconciled...), f.postCalls
		f.mu.Unlock()
		if !reflect.DeepEqual(reconciled, []string{d.ID, "intent-9f2c"}) || calls != 0 {
			t.Fatalf("reconcile calls = %v, post calls = %d", reconciled, calls)
		}
	})

	t.Run("in-flight post locks both actions", func(t *testing.T) {
		d := publishTestDraft("draft-7f3a2c9e", "alpha", 11, "aaaaaaa111")
		f := newPublishBoundClient(map[string]string{d.ID: "Preview body"})
		m := publishTestModel(t, f, d)
		if err := m.PreparePublish(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		confirm := m.publishState()
		f.postGate = make(chan struct{})
		done := make(chan error, 1)
		go func() { done <- m.ConfirmPublish(ctx, confirm) }()
		select {
		case id := <-f.postStart:
			if id != d.ID {
				t.Fatalf("posted %q; want %q", id, d.ID)
			}
		case <-time.After(time.Second):
			t.Fatal("post never started")
		}
		posting := ui.NewTester(m.publishDialog, 1180, 760)
		if !posting.HasText(m.Text("publishingDraft")) {
			t.Fatalf("posting title = %q", posting.Texts())
		}
		for _, label := range []string{"confirmPublish", "cancel"} {
			if btn, ok := posting.AccessByRole(ui.RoleButton, m.Text(label)); !ok || !btn.Disabled {
				t.Fatalf("%s during posting = %+v (found %t)", label, btn, ok)
			}
		}
		close(f.postGate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		select {
		case <-f.posted:
		case <-time.After(time.Second):
			t.Fatal("post never recorded")
		}
		f.mu.Lock()
		calls := f.postCalls
		f.mu.Unlock()
		if calls != 1 {
			t.Fatalf("post calls = %d; want 1", calls)
		}
	})
}

func TestUIPublishPartialFailureKeepsReceiptWarningsAndRetry(t *testing.T) {
	ctx := context.Background()
	d := publishTestDraft("draft-partial", "alpha", 11, "aaaaaaa111")
	receipt := runner.PostResult{
		ReviewID: 701,
		HTMLURL:  "https://github.com/owner/alpha/pull/11#pullrequestreview-701",
		Warnings: []string{"comment readback failed"},
	}
	f := &fakeClient{
		status:      api.Status{Language: "en", APIVersion: api.APIVersion},
		drafts:      []store.Draft{d},
		prs:         []engine.PRView{testPRView("owner/alpha", 11)},
		githubLogin: "klarkxy",
		postResult:  &receipt,
		postErr:     errors.New("partial post failure: comment readback failed"),
	}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	confirm := m.publishState()
	if err := m.ConfirmPublish(ctx, confirm); err == nil || !errors.Is(m.ActionError(), f.postErr) {
		t.Fatalf("publish error = %v (action error %v)", err, m.ActionError())
	}
	view := ui.NewTester(m.publishDialog, 1180, 760)
	linkLabel := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), 701)
	for _, want := range []string{firstLine(f.postErr.Error()), m.Text("warnings"), receipt.Warnings[0], linkLabel} {
		if !view.HasText(want) {
			t.Fatalf("partial failure dialog missing %q: %q", want, view.Texts())
		}
	}
	if _, ok := view.AccessByRole(ui.RoleLink, linkLabel); !ok {
		t.Fatalf("partial failure receipt is not a link: %q", view.Texts())
	}
	retry, ok := view.AccessByRole(ui.RoleButton, m.Text("confirmPublish"))
	if !ok || retry.Disabled {
		t.Fatalf("partial failure did not keep the retry action: %+v (found %t)", retry, ok)
	}

	f.mu.Lock()
	f.postErr = nil
	f.mu.Unlock()
	view.ClickAt(retry.Bounds.X+retry.Bounds.W/2, retry.Bounds.Y+retry.Bounds.H/2)
	deadline := time.Now().Add(2 * time.Second)
	for m.publishState() != nil {
		if time.Now().After(deadline) {
			t.Fatal("retry did not close the dialog")
		}
		time.Sleep(time.Millisecond)
	}
	f.mu.Lock()
	calls := f.postCalls
	f.mu.Unlock()
	_, kept := m.recentPublishFeedback("owner/alpha", 11)
	if calls != 2 {
		t.Fatalf("post calls after retry = %d; want 2", calls)
	}
	if kept.ReviewID != receipt.ReviewID {
		t.Fatalf("retry lost the receipt: %+v", kept)
	}
	detail := ui.NewTester(func(c *ui.Context) {
		m.warningsView(c, d.ID, kept)
	}, 760, 220)
	for _, want := range []string{linkLabel, m.Text("warnings"), receipt.Warnings[0]} {
		if !detail.HasText(want) {
			t.Fatalf("detail warning panel missing %q: %q", want, detail.Texts())
		}
	}
}

// rectsOverlap reports whether two 2D rectangles intersect beyond a
// half-pixel tolerance. Both axes must overlap for the rectangles to collide.
func rectsOverlap(a, b ui.Rect) bool {
	return a.X < b.X+b.W-0.5 && a.X+a.W > b.X+0.5 &&
		a.Y < b.Y+b.H-0.5 && a.Y+a.H > b.Y+0.5
}

func assertDiscardActionsLayout(t *testing.T, view *ui.Tester, width, height float32, m *Model, wantWrap bool) (cancelRect, confirmRect ui.Rect) {
	t.Helper()
	cancelLabel, confirmLabel := m.Text("cancel"), m.Text("discardDraftConfirm")
	visibleLabel(t, view, cancelLabel, width, height)
	visibleLabel(t, view, confirmLabel, width, height)
	cancelRect = roleButton(t, view, cancelLabel)
	confirmRect = roleButton(t, view, confirmLabel)
	if rectsOverlap(cancelRect, confirmRect) {
		t.Fatalf("discard actions overlap: cancel=%+v confirm=%+v", cancelRect, confirmRect)
	}
	for _, r := range []ui.Rect{cancelRect, confirmRect} {
		if r.X < 0 || r.Y < 0 || r.X+r.W > width+0.5 || r.Y+r.H > height+0.5 {
			t.Fatalf("discard action leaves the %gx%g window: cancel=%+v confirm=%+v", width, height, cancelRect, confirmRect)
		}
	}
	wrapped := confirmRect.Y >= cancelRect.Y+cancelRect.H-0.5 || cancelRect.Y >= confirmRect.Y+confirmRect.H-0.5
	if wrapped != wantWrap {
		t.Fatalf("discard actions wrapped=%t; want %t (cancel=%+v confirm=%+v)", wrapped, wantWrap, cancelRect, confirmRect)
	}
	return cancelRect, confirmRect
}

func TestUIDiscardDialogFitsCompactWindow(t *testing.T) {
	f := &discardRecordingClient{fakeClient: &fakeClient{status: api.Status{Language: "ja", APIVersion: api.APIVersion}}, discards: make(chan string, 4)}
	m := NewModel(f)
	d := publishTestDraft("draft-7f3a2c9e", "alpha", 11, "aaaaaaa111")
	m.requestDiscard(d)
	view := ui.NewTester(m.discardDialog, 360, 550)
	question := m.Text("discardDraftQuestion")
	target := fmt.Sprintf(m.Text("discardDraftTarget"), d.ID, "owner/alpha#11")
	visibleLabel(t, view, question, 360, 550)
	targetRect := visibleLabel(t, view, target, 360, 550)
	if targetRect.X < 0 || targetRect.X+targetRect.W > 360 {
		t.Fatalf("discard target leaves the compact window: %+v", targetRect)
	}
	assertDiscardActionsLayout(t, view, 360, 550, m, false)
	if dupe := m.publishState(); dupe != nil {
		t.Fatalf("discard confirmation reopened a publish dialog: %+v", dupe)
	}
	if err := view.Click(m.Text("cancel")); err != nil {
		t.Fatal(err)
	}
	view.Frame()
	if prompt, _ := m.discardState(); prompt != nil {
		t.Fatal("cancel did not close the discard confirmation")
	}
	select {
	case id := <-f.discards:
		t.Fatalf("cancel discarded draft %q", id)
	default:
	}
	m.requestDiscard(d)
	view.Frame()
	if err := view.Click(m.Text("discardDraftConfirm")); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-f.discards:
		if id != d.ID {
			t.Fatalf("discarded %q; want %q", id, d.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("confirm did not discard the bound draft")
	}
}

func TestUIDiscardDialogWrapsActionsAtNarrowWidth(t *testing.T) {
	f := &discardRecordingClient{fakeClient: &fakeClient{status: api.Status{Language: "ja", APIVersion: api.APIVersion}}, discards: make(chan string, 4)}
	m := NewModel(f)
	d := publishTestDraft("draft-7f3a2c9e", "alpha", 11, "aaaaaaa111")
	m.requestDiscard(d)
	const width, height = 190, 520
	view := ui.NewTester(m.discardDialog, width, height)
	visibleLabel(t, view, m.Text("discardDraftQuestion"), width, height)
	target := fmt.Sprintf(m.Text("discardDraftTarget"), d.ID, "owner/alpha#11")
	visibleLabel(t, view, target, width, height)
	cancelRect, confirmRect := assertDiscardActionsLayout(t, view, width, height, m, true)
	if confirmRect.Y < cancelRect.Y {
		t.Fatalf("wrapped confirm action moved above cancel: cancel=%+v confirm=%+v", cancelRect, confirmRect)
	}
	if dupe := m.publishState(); dupe != nil {
		t.Fatalf("discard confirmation reopened a publish dialog: %+v", dupe)
	}
	// The wrapped actions stay reachable: cancel closes without discarding and
	// confirm still discards the bound draft.
	view.ClickAt(cancelRect.X+cancelRect.W/2, cancelRect.Y+cancelRect.H/2)
	view.Frame()
	if prompt, _ := m.discardState(); prompt != nil {
		t.Fatal("cancel did not close the wrapped discard confirmation")
	}
	select {
	case id := <-f.discards:
		t.Fatalf("cancel discarded draft %q", id)
	default:
	}
	m.requestDiscard(d)
	view.Frame()
	_, confirmRect = assertDiscardActionsLayout(t, view, width, height, m, true)
	view.ClickAt(confirmRect.X+confirmRect.W/2, confirmRect.Y+confirmRect.H/2)
	select {
	case id := <-f.discards:
		if id != d.ID {
			t.Fatalf("discarded %q; want %q", id, d.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("confirm did not discard the bound draft at narrow width")
	}
}

func TestUINotificationFailureKeepsTargetErrorAndLink(t *testing.T) {
	f := &notificationClient{
		fakeClient: &fakeClient{
			status: api.Status{Language: "en", APIVersion: api.APIVersion},
			prs:    []engine.PRView{{Key: state.NewPRKey("o", "r", 8), Tracked: true, State: "open"}},
		},
		err: &api.Error{Status: http.StatusServiceUnavailable, Message: "review service down"},
	}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	target := openTestNotification(t, m, EventDraftReady{Repo: "o/r", Number: 7, DraftID: "missing"})
	if target.notice != "notificationLoadFailed" || target.errText != "review service down" {
		t.Fatalf("failed notification detail = %+v", target)
	}
	view := ui.NewTester(m.View, 1180, 760)
	for _, want := range []string{m.Text("notificationLoadFailed"), "review service down", "o/r#7", m.Text("openGitHub")} {
		if !view.HasText(want) {
			t.Fatalf("failed notification view missing %q: %q", want, view.Texts())
		}
	}
	if _, ok := view.AccessByRole(ui.RoleLink, m.Text("openGitHub")); !ok {
		t.Fatalf("failed notification lost its GitHub link: %q", view.Texts())
	}
}
