package tray

import (
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/layout"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
)

type chatBlockSlot struct {
	index  int
	kind   string
	toolID string
}

func (a *App) findAssistantMessage(msgID string) (assistant.Message, bool, bool) {
	msgs := a.assistant.snap.Messages
	for i := range msgs {
		if msgs[i].ID == msgID {
			return msgs[i], i == len(msgs)-1, true
		}
	}
	return assistant.Message{}, false, false
}

func (a *App) renderChatMessage(msgID string) {
	initial, _, ok := a.findAssistantMessage(msgID)
	if !ok {
		return
	}
	if initial.Role == "user" {
		ui.Row().Key(msgID).Style(fillW, s.Justify(s.End)).Children(func() {
			ui.Column().Style(s.MaxWidth(560), s.MinWidth(0), s.Padding(sp1, 0), s.Gap(sp1), s.Align(s.End)).Children(func() {
				if initial.Context != nil && !a.assistant.drawer {
					muted(a.focusLabel(*initial.Context)).Style(fillW)
				}
				ui.Text(func() string {
					a.watch()
					msg, _, ok := a.findAssistantMessage(msgID)
					if !ok {
						return ""
					}
					var text strings.Builder
					for _, blk := range msg.Blocks {
						if blk.Kind == assistant.BlockText && blk.Text != "" {
							if text.Len() > 0 {
								text.WriteByte('\n')
							}
							text.WriteString(blk.Text)
						}
					}
					return text.String()
				}).Style(s.FontSize(fsBody), s.FontWeight(s.Semibold), s.TextColor(colAccentInk), s.LineHeight(1.5)).Selectable()
			})
		})
		return
	}

	slots := ui.NewMemoFunc(func() []chatBlockSlot {
		a.watch()
		msg, _, ok := a.findAssistantMessage(msgID)
		if !ok {
			return nil
		}
		out := make([]chatBlockSlot, 0, len(msg.Blocks))
		for j, blk := range msg.Blocks {
			toolID := ""
			if blk.Tool != nil {
				toolID = blk.Tool.ID
			}
			out = append(out, chatBlockSlot{index: j, kind: blk.Kind, toolID: toolID})
		}
		return out
	}, slices.Equal)

	ui.Column().Key(msgID).Style(fillW, s.Gap(sp2)).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
			ui.Box().Style(s.Width(18), s.Height(18), s.Radius(5), s.Background(s.Palette.Accent),
				s.Align(s.Center), s.Justify(s.Center)).Children(func() {
				ui.Text("M").Style(s.FontSize(11), s.FontWeight(s.Bold), s.TextColor(s.Palette.AccentText))
			})
			ui.Text("Margo").Style(s.FontSize(fsSmall), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
			ui.Show(func() bool {
				a.watch()
				msg, _, ok := a.findAssistantMessage(msgID)
				return ok && msg.Model != ""
			}, func() {
				muted(func() string {
					a.watch()
					msg, _, _ := a.findAssistantMessage(msgID)
					return msg.Model
				}).Style(s.SingleLine(true))
			})
			ui.Show(func() bool {
				a.watch()
				msg, _, ok := a.findAssistantMessage(msgID)
				return ok && !msg.CreatedAt.IsZero()
			}, func() {
				muted(func() string {
					a.watch()
					msg, _, _ := a.findAssistantMessage(msgID)
					return fmtClock(msg.CreatedAt)
				})
			})
		})

		ui.Column().Style(fillW, s.Gap(sp2), s.Padding(0, 0, 0, 26)).Children(func() {
			ui.For(slots, func(sl chatBlockSlot) chatBlockSlot { return sl }, func(sl chatBlockSlot) {
				switch sl.kind {
				case assistant.BlockText:
					a.renderMarkdown(func() string {
						a.watch()
						msg, _, ok := a.findAssistantMessage(msgID)
						if !ok || sl.index >= len(msg.Blocks) {
							return ""
						}
						return msg.Blocks[sl.index].Text
					})
				case assistant.BlockTool:
					if sl.toolID != "" {
						a.renderToolBlock(msgID, sl.index, sl.toolID)
					}
				}
			})

			ui.Show(func() bool {
				a.watch()
				msg, _, ok := a.findAssistantMessage(msgID)
				return ok && msg.Error != ""
			}, func() {
				ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp2, sp3), s.Radius(radius),
					s.Background(colDangerSoft), s.Align(s.Center)).Children(func() {
					dot(toneDanger)
					ui.Text(func() string {
						a.watch()
						msg, _, _ := a.findAssistantMessage(msgID)
						return msg.Error
					}).Style(s.FontSize(fsSmall), s.TextColor(colDangerInk), grow1).Selectable()
				})
			})

			ui.Show(func() bool {
				a.watch()
				_, isLast, ok := a.findAssistantMessage(msgID)
				return ok && isLast && a.assistant.snap.Running
			}, func() {
				ui.Row().Style(s.Gap(sp2), s.Align(s.Center)).Children(func() {
					feedback.Spin(a.T("asst.thinking"), feedback.SpinOptions{Size: feedback.SpinSmall})
					muted(func() string {
						a.watch()
						return a.assistantStatusLabel(a.assistant.snap.StatusText)
					})
				})
			})
		})
	})
}

type toolBlockKey struct {
	status         string
	summary        string
	changesCount   int
	hasConfirm     bool
	confirmID      string
	confirmSummary string
	confirmDanger  bool
	detailsCount   int
	argsLen        int
}

func (a *App) findToolBlock(msgID string, blockIdx int) *assistant.ToolBlock {
	msg, _, ok := a.findAssistantMessage(msgID)
	if !ok || blockIdx < 0 || blockIdx >= len(msg.Blocks) {
		return nil
	}
	return msg.Blocks[blockIdx].Tool
}

func (a *App) renderToolBlock(msgID string, blockIdx int, toolID string) {
	stateMemo := ui.NewMemo(func() toolBlockKey {
		a.watch()
		tb := a.findToolBlock(msgID, blockIdx)
		if tb == nil {
			return toolBlockKey{}
		}
		k := toolBlockKey{
			status:       tb.Status,
			summary:      tb.Summary,
			changesCount: len(tb.Changes),
			argsLen:      len(tb.Args),
		}
		if tb.Confirm != nil {
			k.hasConfirm = true
			k.confirmID = tb.Confirm.ID
			k.confirmSummary = tb.Confirm.Summary
			k.confirmDanger = tb.Confirm.Danger
			k.detailsCount = len(tb.Confirm.Details)
		}
		return k
	})

	ui.DynamicOn(stateMemo.Get, func(_ toolBlockKey) {
		tb := a.findToolBlock(msgID, blockIdx)
		if tb == nil {
			return
		}
		a.renderToolBlockBody(tb, toolID)
	})
}

func (a *App) renderToolBlockBody(tb *assistant.ToolBlock, toolID string) {
	// High-risk pending confirmation.
	if tb.Confirm != nil && tb.Status == assistant.ToolStatusPendingConfirm {
		confirmInfo := tb.Confirm
		borderColor := s.Palette.Warning
		t := toneWarning
		if confirmInfo.Danger {
			borderColor = colDangerInk
			t = toneDanger
		}
		ui.Column().Key(toolID).Style(
			fillW, s.Gap(sp2), s.Padding(sp2, sp3), s.BorderWidth(0, 0, 0, 2), s.BorderColor(borderColor),
		).Children(func() {
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				dot(t)
				ui.Text(a.confirmTitle(confirmInfo)).Style(s.FontSize(fsBody), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text), grow1)
				chip(a.T("asst.pendingConfirm"), t)
			})
			if confirmInfo.Summary != "" {
				ui.Text(confirmInfo.Summary).Style(s.FontSize(fsBody), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45), fillW)
			}
			if len(confirmInfo.Details) > 0 {
				ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp1, 0)).Children(func() {
					for i, line := range confirmInfo.Details {
						ui.Text(line).Key(i).Style(s.Font("monospace"), s.FontSize(fsSmall), s.TextColor(s.Palette.Text), fillW).Selectable()
					}
				})
			}
			disabled := func() bool {
				a.watch()
				return a.isBusy("assistant.confirm") || a.assistant.snap.Running || !a.snap.Online
			}
			ui.Row().Style(fillW, s.Gap(sp2), s.Justify(s.End), s.Margin(sp1, 0, 0, 0)).Children(func() {
				actionButton(a.T("common.cancel"), func() {
					a.confirmAssistant(confirmInfo.ID, false)
				}).Disabled(disabled)
				if confirmInfo.Danger {
					dangerConfirmButton(a.T("asst.confirmAction"), func() {
						a.confirmAssistant(confirmInfo.ID, true)
					}).Disabled(disabled)
				} else {
					primaryButton(a.T("asst.confirmAction"), func() {
						a.confirmAssistant(confirmInfo.ID, true)
					}).Disabled(disabled)
				}
			})
		})
		return
	}

	if q := tb.Suggestion; q != nil {
		a.queueSuggestion(*q)
		return
	}
	if a.assistantResult(tb) {
		return
	}
	if tb.Proposed {
		chip(a.T("guide.proposal")+" · "+a.toolDisplayName(tb.Name), toneAccent).Style(s.AlignSelf(s.Start))
		return
	}
	t := toneSuccess
	statusLabel := a.T("asst.toolDone")
	switch tb.Status {
	case assistant.ToolStatusRunning:
		t, statusLabel = toneInfo, a.T("asst.toolRunning")
	case assistant.ToolStatusError:
		t, statusLabel = toneDanger, a.T("common.failed")
	case assistant.ToolStatusRejected:
		t, statusLabel = toneNeutral, a.T("asst.toolCanceled")
	}

	// Mutation details (shows exact before -> after changes inline).
	if len(tb.Changes) > 0 || tb.Confirm != nil || tb.Status == assistant.ToolStatusError {
		ui.Column().Key(toolID).Style(
			fillW, s.Gap(sp2), s.Padding(sp1, 0),
		).Children(func() {
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				dot(t)
				ui.Text(a.toolDisplayName(tb.Name)).Style(s.FontSize(fsSmall), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
				if tb.Summary != "" {
					muted(tb.Summary).Style(s.SingleLine(true), grow1).Tooltip(tb.Summary)
				} else {
					ui.Spacer()
				}
				chip(statusLabel, t)
			})
			if len(tb.Changes) > 0 {
				ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
					for i, ch := range tb.Changes {
						ui.Row().Key(i).Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
							ui.Text(ch.Field).Style(s.Font("monospace"), s.FontSize(fsSmall), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
							ui.Text(ch.Before+"  →  "+ch.After).Style(s.FontSize(fsSmall), s.TextColor(s.Palette.Text), grow1).Selectable()
						})
					}
				})
			}
		})
		return
	}

	// Compact disclosure for read-only / simple action steps.
	open := func() bool {
		a.watch()
		return a.assistant.expandedTools[toolID]
	}
	argsText := string(tb.Args)
	ui.Column().Key(toolID).Style(fillW, s.Gap(sp1), s.Padding(sp1, 0)).Children(func() {
		ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center), s.Cursor(s.CursorPointer)).OnClick(func() {
			if a.assistant.expandedTools == nil {
				a.assistant.expandedTools = map[string]bool{}
			}
			a.assistant.expandedTools[toolID] = !a.assistant.expandedTools[toolID]
			a.bump()
		}).Children(func() {
			if tb.Status == assistant.ToolStatusRunning {
				feedback.Spin(a.T("asst.toolRunning"), feedback.SpinOptions{Size: feedback.SpinSmall})
			} else {
				dot(t)
			}
			ui.Text(a.toolDisplayName(tb.Name)).Style(s.FontSize(fsSmall), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Text))
			if tb.Summary != "" {
				muted(tb.Summary).Style(s.SingleLine(true), grow1)
			} else {
				ui.Spacer()
			}
			muted(statusLabel)
		})
		if argsText != "" {
			layout.Collapse(open, func() {
				ui.Text(argsText).Style(s.Font("monospace"), s.FontSize(fsSmall), s.TextColor(s.Palette.TextMuted), fillW).Selectable()
			})
		}
	})
}
