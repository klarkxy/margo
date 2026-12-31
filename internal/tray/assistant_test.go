package tray

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
)

func TestAssistantSidebarSetup(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	defer a.stopAssistantStream()
	a.setup.force = true
	syncFrame(a, tt)
	click(t, tt, a.T("nav.assistant"))
	if a.assistant.focus.Area != "setup" || a.assistant.input != "" || !tt.HasText(a.T("guide.setup")) {
		t.Fatalf("unexpected setup context: %+v", a.assistant.focus)
	}
	click(t, tt, a.T("guide.setup"))
	a.finishSetup()
	syncFrame(a, tt)
	if Page(a.page) != PageRepos || a.assistant.input != a.T("overview.plan") || a.isBusy("assistant.send") {
		t.Fatal("setup completion should open repository management and leave the draft alone")
	}
}

func TestAssistantSidebarScopes(t *testing.T) {
	a := newTestApp(sampleClient())
	showSampleHistory(a)
	h := &a.prs.history
	at := h.attempts[1]
	h.selected = at.ID
	if got := a.currentFocus(); got != (assistant.Focus{Area: "history", PR: at.PR, Head: at.Head, Attempt: at.ID}) {
		t.Fatalf("wrong historical attempt: %+v", got)
	}
	a.navigate(PageRepos)
	a.repos.selected = "acme"
	if got := a.currentFocus(); got != (assistant.Focus{Area: "repositories", Section: "acme"}) {
		t.Fatalf("owner was confused with a repository: %+v", got)
	}
	for tab, section := range map[rulesTab]string{rulesList: "", rulesAuthors: "authors", rulesTrial: "trial"} {
		a.jumpRules(tab)
		if got := a.currentFocus(); got != (assistant.Focus{Area: "rules", Section: section}) {
			t.Fatalf("wrong rules context: %+v", got)
		}
	}
}

func TestAssistantSendConfirmAndClear(t *testing.T) {
	f := sampleClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()

	click(t, tt, a.T("nav.assistant"))
	click(t, tt, a.T("guide.clearFocus"))
	if !tt.HasText(a.T("asst.welcomeTitle")) || !tt.HasText(a.T("asst.prompt1")) {
		t.Fatalf("assistant empty state missing: %q", tt.Texts())
	}

	click(t, tt, a.T("asst.prompt1"))
	if a.assistant.input != a.T("asst.prompt1") || a.isBusy("assistant.send") || f.called("assistant send "+a.T("asst.prompt1")) {
		t.Fatal("suggestion was sent without confirmation")
	}
	click(t, tt, a.T("asst.prompt4"))
	click(t, tt, a.T("common.cancel"))
	if a.assistant.input != a.T("asst.prompt1") || a.assistant.suggestion != "" {
		t.Fatal("suggestion lost the existing draft")
	}
	click(t, tt, a.T("asst.send"))
	framesUntil(t, tt, func() bool { return !a.isBusy("assistant.send") && len(a.assistant.snap.Messages) == 2 })
	if !f.called("assistant send "+a.T("asst.prompt1")) || !tt.HasText("Received: "+a.T("asst.prompt1")) {
		t.Fatalf("message did not render: %q", tt.Texts())
	}

	// Populate a pending confirmation card and approve it.
	populateSampleAssistantChat(a)
	f.mu.Lock()
	f.assistant = cloneAssistantSnapshot(a.assistant.snap)
	f.mu.Unlock()
	syncFrame(a, tt)
	if !tt.HasText(a.T("asst.confirmAction")) || !tt.HasText("concurrency") {
		t.Fatalf("missing diff or confirmation card: %q", tt.Texts())
	}
	a.sendAssistant("leave the pending action intact")
	if a.isBusy("assistant.send") || !tt.HasText(a.T("asst.resolveFirst")) {
		t.Fatal("pending confirmation could be silently discarded")
	}
	click(t, tt, a.T("asst.confirmAction"))
	framesUntil(t, tt, func() bool { return !a.isBusy("assistant.confirm") })
	if !f.called("assistant approve cfm-1") {
		t.Fatalf("confirmation did not reach service: %v", f.calls)
	}

	// Clear chat via confirmation dialog.
	click(t, tt, a.T("asst.clear"))
	if !a.assistant.clearConfirm {
		t.Fatal("clear did not open confirmation dialog")
	}
	// Confirm clear using modal button.
	a.assistant.clearConfirm = false
	a.clearAssistant()
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return !a.isBusy("assistant.clear") && len(a.assistant.snap.Messages) == 0 })
	if !f.called("assistant clear") {
		t.Fatal("clear did not reach service")
	}
}

type disconnectedAssistant struct {
	*fakeClient
}

func (client disconnectedAssistant) StreamAssistant(context.Context, func(assistant.StreamEvent)) error {
	return io.ErrUnexpectedEOF
}

func TestAssistantDisconnectWaitsBeforeReconnecting(t *testing.T) {
	app := NewApp(disconnectedAssistant{sampleClient()})
	app.SetWindowVisible(true)
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	app.navigate(PageAssistant)
	tester := openTester(t, app.View, 1180, 760, ui.TesterOptions{})
	tester.Frame()
	framesUntil(t, tester, func() bool { return !app.assistant.streamActive })
	retry := app.assistant.retryAfter
	if !retry.After(time.Now()) {
		t.Fatal("disconnect did not set a reconnect delay")
	}
	for range 5 {
		tester.Frame()
	}
	if app.assistant.streamActive || app.assistant.retryAfter != retry {
		t.Fatal("idle frames retried the failed stream immediately")
	}
	app.applyAssistantEvent(assistant.StreamEvent{Op: "done", Snapshot: &assistant.Snapshot{Error: "turn failed"}})
	if app.assistant.streamErr != "turn failed" {
		t.Fatal("final snapshot lost the stream error")
	}
}

func TestAssistantUnsupportedServiceShowsNotice(t *testing.T) {
	f := sampleClient()
	f.status.Assistant = false
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()

	click(t, tt, a.T("nav.assistant"))
	if !tt.HasText(a.T("asst.unsupported")) {
		t.Fatalf("missing unsupported notice: %q", tt.Texts())
	}
}

func TestAssistantMarkdownRendering(t *testing.T) {
	f := sampleClient()
	f.assistant = assistant.Snapshot{
		SessionID: "s1",
		Messages: []assistant.Message{
			{
				ID:   "m1",
				Role: "assistant",
				Blocks: []assistant.Block{{
					Kind: assistant.BlockText,
					Text: "## Summary\n\nUpdated `concurrency` to **2**.\n\n- First item\n- Second item\n\n```json\n{\"concurrency\": 2}\n```\n\n> Ready to review.\n",
				}},
			},
		},
	}
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	a.navigate(PageAssistant)
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return len(a.assistant.snap.Messages) == 1 })
	if !tt.HasText("Summary") || !tt.HasText("First item") || !tt.HasText(a.T("asst.copy")) {
		t.Fatalf("markdown blocks missing: %q", tt.Texts())
	}
}
