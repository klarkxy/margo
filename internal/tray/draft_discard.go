package tray

import (
	"context"
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

type discardConfirmation struct {
	draftID    string
	target     string
	generation uint64
	working    bool
}

func (m *Model) requestDiscard(draft store.Draft) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if draft.ID == "" || m.posting != nil || m.confirmation != nil || m.discardPrompt != nil {
		return
	}
	// A late publish preview must not open over an active discard confirmation.
	m.previewGeneration++
	m.actionErr = nil
	m.discardPrompt = &discardConfirmation{
		draftID: draft.ID, target: prRef(draft.Owner+"/"+draft.Repo, draft.Number),
		generation: m.draftGenerations[draft.ID],
	}
}

func (m *Model) discardState() (*discardConfirmation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prompt := m.discardPrompt
	return prompt, prompt != nil && prompt.working
}

func (m *Model) cancelDiscard(prompt *discardConfirmation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if prompt != nil && m.discardPrompt == prompt && !prompt.working {
		m.discardPrompt = nil
	}
}

func (m *Model) startDiscard(prompt *discardConfirmation) {
	m.mu.Lock()
	if prompt == nil || m.discardPrompt != prompt || prompt.working ||
		m.draftGenerations[prompt.draftID] != prompt.generation {
		m.mu.Unlock()
		return
	}
	prompt.working = true
	m.actionErr = nil
	m.mu.Unlock()
	m.Run(func(ctx context.Context) error { return m.discardDraft(ctx, prompt.draftID, prompt) })
}

func (m *Model) discardDraft(ctx context.Context, id string, prompt *discardConfirmation) error {
	if prompt == nil && m.isPostingDraft(id) {
		return nil
	}
	m.draftOpMu.Lock()
	defer m.draftOpMu.Unlock()

	m.mu.Lock()
	if prompt != nil && (m.discardPrompt != prompt || !prompt.working ||
		id != prompt.draftID || m.draftGenerations[id] != prompt.generation) {
		m.mu.Unlock()
		return nil
	}
	m.actionErr = nil
	m.mu.Unlock()
	if prompt != nil && m.Redraw != nil {
		m.Redraw()
	}

	err := m.client.DiscardDraft(ctx, id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		if prompt != nil && m.discardPrompt == prompt {
			prompt.working = false
		}
		m.actionErr = err
		return err
	}
	m.finishDraftLocked(id)
	return nil
}

func (m *Model) discardDialog(c *ui.Context) {
	prompt, working := m.discardState()
	if prompt == nil {
		return
	}
	pal := pal(c)
	open := true
	width, _ := c.Size()
	ui.DialogBase(c, &open, func(backdrop, panel ui.Element) {
		applyDialogChrome(backdrop, panel, pal)
		panel.Width(min(460, max(1, width-32)))
		ui.Column(c).FillWidth().Padding(18).Gap(12).Children(func() {
			ui.Text(c, m.Text("discardDraftQuestion")).FontSize(15).Bold().TextColor(pal.Text)
			ui.Text(c, fmt.Sprintf(m.Text("discardDraftTarget"), prompt.draftID, prompt.target)).LineHeight(1.45).TextColor(pal.Text)
			if working {
				ui.Text(c, m.Text("discardDraftWorking")).TextColor(pal.Text)
			} else if err := m.ActionError(); err != nil {
				ui.Text(c, m.formatActionError(err)).TextColor(pal.Danger).MaxLines(2).Ellipsis("...")
			}
			ui.Row(c).FillWidth().Wrap().Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Spacer(c)
				if uiButton(c, m.Text("cancel"), btnSecondary).Disabled(working).Clicked() {
					open = false
				}
				if uiButton(c, m.Text("discardDraftConfirm"), btnDangerSolid).Disabled(working).Clicked() && open {
					m.startDiscard(prompt)
				}
			})
		})
	})
	if !open {
		m.cancelDiscard(prompt)
	}
}
