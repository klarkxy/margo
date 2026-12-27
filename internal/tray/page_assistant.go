package tray

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
)

type assistantPage struct {
	snap          assistant.Snapshot
	loaded        bool
	streamErr     string
	input         string
	suggestion    string
	retryAfter    time.Time
	scroll        ui.ScrollState
	stickToBottom bool
	scrollDirty   bool
	clearConfirm  bool
	expandedTools map[string]bool

	streamCancel context.CancelFunc
	streamGen    uint64
	streamActive bool
}

// openAssistant navigates to the Margo Assistant page and optionally prefills
// the composer with an intent prompt.
func (a *App) openAssistant(prefill string) {
	a.leaveSetup()
	a.navigate(PageAssistant)
	a.suggestAssistant(prefill)
}

func (a *App) suggestAssistant(prompt string) {
	if strings.TrimSpace(prompt) == "" || a.assistant.input == prompt {
		return
	}
	if strings.TrimSpace(a.assistant.input) != "" {
		a.assistant.suggestion = prompt
	} else {
		a.assistant.input = prompt
	}
}

func (a *App) stopAssistantStream() {
	if a.assistant.streamCancel != nil {
		a.assistant.streamCancel()
		a.assistant.streamCancel = nil
	}
	a.assistant.streamActive = false
}

func (a *App) ensureAssistantStream() {
	as := &a.assistant
	want := !a.exiting && a.snap.Online && a.snap.Status.Assistant && (Page(a.page) == PageAssistant || as.snap.Running)
	if !want {
		if as.streamActive {
			a.stopAssistantStream()
		}
		return
	}
	if as.streamGen == a.snap.generation && (as.streamActive || time.Now().Before(as.retryAfter)) {
		return
	}
	a.stopAssistantStream()
	ctx, cancel := context.WithCancel(context.Background())
	as.streamCancel = cancel
	as.streamGen = a.snap.generation
	as.streamActive = true
	as.retryAfter = time.Time{}
	gen := a.snap.generation

	go func() {
		err := a.client.StreamAssistant(ctx, func(ev assistant.StreamEvent) {
			a.post(func() {
				if ctx.Err() != nil || a.snap.generation != gen {
					return
				}
				a.applyAssistantEvent(ev)
			})
		})
		a.post(func() {
			if ctx.Err() != nil || a.snap.generation != gen {
				return
			}
			cancel()
			a.assistant.streamActive = false
			a.assistant.streamCancel = nil
			a.assistant.retryAfter = time.Now().Add(2 * time.Second)
			if err != nil && !serviceDisconnected(err) {
				a.assistant.streamErr = firstLine(errText(err))
			}
		})
	}()
}

func (a *App) applyAssistantEvent(ev assistant.StreamEvent) {
	as := &a.assistant
	as.streamErr = ""
	if ev.Snapshot != nil {
		as.streamErr = ev.Snapshot.Error
	}
	switch ev.Op {
	case "snapshot", "cleared":
		if ev.Snapshot != nil {
			as.snap = *ev.Snapshot
			as.loaded = true
			as.scrollDirty = true
		}
	case "done":
		if ev.Snapshot != nil {
			as.snap = *ev.Snapshot
			as.loaded = true
			as.scrollDirty = true
		}
		a.requestReload(func(r *reloadFlags) {
			r.config, r.inventory, r.metrics, r.providers = true, true, true, true
		})
	case "error":
		if ev.Snapshot != nil {
			as.snap = *ev.Snapshot
			as.loaded = true
		}
		if ev.Error != "" {
			as.streamErr = ev.Error
		}
		as.scrollDirty = true
	case "delta":
		if ev.BlockIndex < 0 {
			return
		}
		for i := len(as.snap.Messages) - 1; i >= 0; i-- {
			if as.snap.Messages[i].ID != ev.MessageID {
				continue
			}
			blocks := as.snap.Messages[i].Blocks
			if ev.BlockIndex > len(blocks) {
				return
			}
			if len(blocks) == ev.BlockIndex {
				blocks = append(blocks, assistant.Block{Kind: assistant.BlockText})
			}
			blocks[ev.BlockIndex].Kind = assistant.BlockText
			blocks[ev.BlockIndex].Text += ev.Text
			as.snap.Messages[i].Blocks = blocks
			as.scrollDirty = true
			break
		}
	}
}

func (a *App) canSendAssistant() bool {
	return a.assistantReady() && strings.TrimSpace(a.assistant.input) != ""
}

func (a *App) assistantReady() bool {
	return a.snap.Online && a.snap.Status.Assistant && !a.snap.Status.Draining() && !a.assistant.snap.Running &&
		!a.isBusy("assistant.send") && !a.isBusy("assistant.confirm") && !a.isBusy("assistant.clear") && !a.assistantHasPendingConfirm()
}

func (a *App) sendAssistant(text string) {
	text = strings.TrimSpace(text)
	if text == "" || !a.assistantReady() {
		return
	}
	a.assistant.input = ""
	a.assistant.streamErr = ""
	a.assistant.stickToBottom = true
	a.assistant.scrollDirty = true
	model := a.assistant.snap.Model
	var snap assistant.Snapshot
	a.query("assistant.send", func(ctx context.Context) error {
		var err error
		snap, err = a.client.SendAssistantMessage(ctx, text, model)
		return err
	}, func(err error) {
		if err != nil {
			a.suggestAssistant(text)
			a.toastErr(err)
			return
		}
		a.assistant.snap = snap
		a.assistant.loaded = true
		a.assistant.scrollDirty = true
		a.ensureAssistantStream()
	})
}

func (a *App) confirmAssistant(id string, approved bool) {
	if !a.snap.Online || !a.snap.Status.Assistant || a.assistant.snap.Running {
		return
	}
	a.assistant.stickToBottom = true
	var snap assistant.Snapshot
	a.query("assistant.confirm", func(ctx context.Context) error {
		var err error
		snap, err = a.client.ConfirmAssistantAction(ctx, id, approved)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.assistant.snap = snap
		a.assistant.loaded = true
		a.assistant.scrollDirty = true
		a.requestReload(func(r *reloadFlags) {
			r.config, r.inventory, r.metrics, r.providers = true, true, true, true
		})
	})
}

func (a *App) stopAssistantRun() {
	var snap assistant.Snapshot
	a.query("assistant.stop", func(ctx context.Context) error {
		var err error
		snap, err = a.client.StopAssistant(ctx)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.assistant.snap = snap
	})
}

func (a *App) clearAssistant() {
	var snap assistant.Snapshot
	a.query("assistant.clear", func(ctx context.Context) error {
		var err error
		snap, err = a.client.ClearAssistant(ctx)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.assistant.snap = snap
		a.assistant.streamErr = ""
		a.assistant.expandedTools = nil
	})
}

func (a *App) setAssistantModel(model string) {
	var snap assistant.Snapshot
	a.query("assistant.model", func(ctx context.Context) error {
		var err error
		snap, err = a.client.SetAssistantModel(ctx, model)
		return err
	}, func(err error) {
		if err != nil {
			a.toastErr(err)
			return
		}
		a.assistant.snap = snap
	})
}

func (a *App) assistantView(c *ui.Context) {
	as := &a.assistant
	p := pal(c)

	if !a.snap.Online {
		emptyState(c, a.T("nav.assistant"), a.T("alert.offline"))
		return
	}
	if !a.snap.Status.Assistant {
		emptyState(c, a.T("nav.assistant"), a.T("asst.unsupported"))
		return
	}
	// Track whether the user is near the bottom so streaming only auto-scrolls
	// when they haven't scrolled up to read earlier messages.
	if as.scroll.MaxY <= 0 || as.scroll.MaxY-as.scroll.Y <= 48 {
		as.stickToBottom = true
	} else if !as.scrollDirty {
		as.stickToBottom = false
	}

	// Header bar.
	ui.Row(c).FillWidth().Gap(sp2).Padding(sp3+2, sp5, sp3, sp5).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(p.Divider).Children(func() {
		ui.Text(c, a.T("nav.assistant")).FontSize(fsTitle).Bold().TextColor(p.Text)
		if as.snap.Running {
			ui.Spinner(c)
			muted(c, a.assistantStatusLabel(as.snap.StatusText))
		}
		ui.Spacer(c)
		a.assistantModelPicker(c)
		if ui.Button(c, a.T("asst.clear")).Disabled(len(as.snap.Messages) == 0 || a.isBusy("assistant.clear")).Clicked() {
			as.clearConfirm = true
		}
	})

	if as.streamErr != "" {
		banner(c, toneWarning, as.streamErr, "")
	}
	if a.cfg.dirty() {
		banner(c, toneWarning, a.T("asst.unsaved"), "")
	}

	// Scrollable message area.
	if as.scrollDirty && as.stickToBottom {
		as.scroll.Y = math.MaxFloat32
		as.scrollDirty = false
	}
	ui.Scroll(c.Key("assistant-scroll")).TrackScroll(&as.scroll).Grow(1).FillWidth().Children(func() {
		ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(sp4, sp5, sp5, sp5).Children(func() {
			ui.Column(c).FillWidth().MaxWidth(760).Gap(sp4).Children(func() {
				if len(as.snap.Messages) == 0 {
					a.assistantEmptyState(c)
					return
				}
				for i := range as.snap.Messages {
					msg := as.snap.Messages[i]
					isLast := i == len(as.snap.Messages)-1
					a.renderChatMessage(c.Key(msg.ID), msg, isLast && as.snap.Running)
				}
			})
		})
	})

	// Composer dock.
	a.assistantComposer(c)
	if as.suggestion != "" {
		open := true
		if confirm(c.Key("replace-message"), a, &open, a.T("asst.replaceAsk"), as.suggestion, a.T("asst.replace"), false) {
			as.input = as.suggestion
		}
		if !open {
			as.suggestion = ""
		}
	}

	if confirm(c.Key("clear-assistant"), a, &as.clearConfirm, a.T("asst.clear"), a.T("asst.clearAsk"), a.T("asst.clear"), true) {
		a.clearAssistant()
	}
}

func (a *App) assistantModelPicker(c *ui.Context) {
	as := &a.assistant
	defaultLabel := a.T("asst.followDefault")
	if m := strings.TrimSpace(a.cfg.base.Model); m != "" {
		defaultLabel = a.Tf("asst.followDefaultV", m)
	}
	opts := []string{defaultLabel}
	rawValues := []string{""}
	seen := map[string]bool{"": true}
	addOpt := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		opts = append(opts, v)
		rawValues = append(rawValues, v)
	}
	for _, opt := range a.modelOptions(true) {
		addOpt(opt)
	}
	addOpt(as.snap.Model)

	selected := defaultLabel
	if as.snap.Model != "" {
		selected = as.snap.Model
	}
	w, _ := c.Size()
	pickerWidth := float32(236)
	if w < 900 {
		pickerWidth = 176
	}
	if ui.Select(c.Key("asst-model"), &selected, opts).Width(pickerWidth).
		Label(a.T("asst.model")).Disabled(as.snap.Running || a.isBusy("assistant.model")).Changed() {
		if idx := slices.Index(opts, selected); idx >= 0 {
			a.setAssistantModel(rawValues[idx])
		}
	}
}

func (a *App) assistantEmptyState(c *ui.Context) {
	p := pal(c)
	_, h := c.Size()
	topPad := float32(sp5)
	if h > 640 {
		topPad = min(110, (h-500)*0.42)
	}
	ui.Column(c).FillWidth().Padding(topPad, 0, sp4, 0).Gap(sp4).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Size(40, 40).Radius(10).Background(p.Accent).Center().Children(func() {
			ui.Text(c, "M").FontSize(fsTitle).Bold().TextColor(p.AccentText)
		})
		ui.Column(c).FillWidth().Gap(sp1).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.T("asst.welcomeTitle")).FontSize(fsTitle).Bold().TextColor(p.Text).TextAlign(ui.Center)
			ui.Text(c, a.T("asst.welcomeBody")).FontSize(fsBody).TextColor(p.Muted).TextAlign(ui.Center).MaxWidth(460).LineHeight(1.55)
		})

		if a.cfg.loaded && a.snap.ProvidersLoaded && !a.modelReady() {
			ui.Row(c).FillWidth().MaxWidth(560).Gap(sp3).Padding(sp3, sp4).Radius(radius).
				Background(p.WarningSoft).AlignItems(ui.Center).Children(func() {
				dot(c, toneWarning)
				ui.Text(c, a.T("asst.needModel")).FontSize(fsBody).TextColor(p.Warning).Grow(1)
				if ui.PrimaryButton(c, a.T("asst.openModels")).Clicked() {
					a.jumpSettings("models")
				}
			})
		}

		suggestions := []string{
			a.T("asst.prompt1"),
			a.T("asst.prompt2"),
			a.T("asst.prompt3"),
			a.T("asst.prompt4"),
		}
		ui.Row(c).FillWidth().MaxWidth(520).Wrap().Gap(sp2).Justify(ui.Center).Children(func() {
			for i, prompt := range suggestions {
				if ui.Button(c.Key(i), prompt).Clicked() {
					a.suggestAssistant(prompt)
				}
			}
		})
	})
}

func (a *App) renderChatMessage(c *ui.Context, msg assistant.Message, active bool) {
	p := pal(c)
	if msg.Role == "user" {
		var text strings.Builder
		for _, blk := range msg.Blocks {
			if blk.Kind == assistant.BlockText && blk.Text != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(blk.Text)
			}
		}
		ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
			ui.Column(c).MaxWidth(560).Padding(sp2+2, sp3+2).Radius(10).Background(p.AccentSoft).Children(func() {
				ui.Text(c, text.String()).FontSize(fsBody).TextColor(p.Text).LineHeight(1.5).Selectable()
			})
		})
		return
	}

	ui.Column(c).FillWidth().Gap(sp2).Children(func() {
		ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
			ui.Box(c).Size(18, 18).Radius(5).Background(p.Accent).Center().Children(func() {
				ui.Text(c, "M").FontSize(11).Bold().TextColor(p.AccentText)
			})
			ui.Text(c, "Margo").FontSize(fsSmall).FontWeight(600).TextColor(p.Text)
			if msg.Model != "" {
				muted(c, msg.Model).SingleLine()
			}
			if !msg.CreatedAt.IsZero() {
				muted(c, fmtClock(msg.CreatedAt))
			}
		})

		ui.Column(c).FillWidth().Gap(sp2).Padding(0, 0, 0, 26).Children(func() {
			for j, blk := range msg.Blocks {
				switch blk.Kind {
				case assistant.BlockText:
					a.renderMarkdown(c.Key(j), blk.Text)
				case assistant.BlockTool:
					if blk.Tool != nil {
						a.renderToolBlock(c.Key(blk.Tool.ID), blk.Tool)
					}
				}
			}
			if msg.Error != "" {
				ui.Row(c).FillWidth().Gap(sp2).Padding(sp2, sp3).Radius(radius).Background(p.DangerSoft).AlignItems(ui.Center).Children(func() {
					dot(c, toneDanger)
					ui.Text(c, msg.Error).FontSize(fsSmall).TextColor(p.Danger).Selectable().Grow(1)
				})
			}
			if active {
				ui.Row(c).Gap(sp2).AlignItems(ui.Center).Children(func() {
					ui.Spinner(c)
					muted(c, a.assistantStatusLabel(a.assistant.snap.StatusText))
				})
			}
		})
	})
}

func (a *App) renderToolBlock(c *ui.Context, tb *assistant.ToolBlock) {
	p := pal(c)

	// High-risk pending confirmation card.
	if tb.Confirm != nil && tb.Status == assistant.ToolStatusPendingConfirm {
		borderColor := p.Warning
		if tb.Confirm.Danger {
			borderColor = p.Danger
		}
		ui.Column(c).FillWidth().Gap(sp2).Padding(sp3, sp4).Radius(8).
			Background(p.Surface).BorderWidth(1).BorderColor(borderColor).Children(func() {
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				t := toneWarning
				if tb.Confirm.Danger {
					t = toneDanger
				}
				dot(c, t)
				ui.Text(c, a.confirmTitle(tb.Confirm)).FontSize(fsBody).FontWeight(600).TextColor(p.Text).Grow(1)
				chip(c, a.T("asst.pendingConfirm"), t)
			})
			if tb.Confirm.Summary != "" {
				ui.Text(c, tb.Confirm.Summary).FontSize(fsBody).TextColor(p.Muted).LineHeight(1.45).FillWidth()
			}
			if len(tb.Confirm.Details) > 0 {
				ui.Column(c).FillWidth().Gap(sp1).Padding(sp2, sp3).Radius(radius).Background(p.Bg).Children(func() {
					for i, line := range tb.Confirm.Details {
						ui.Text(c.Key(i), line).Font("monospace").FontSize(fsSmall).TextColor(p.Text).Selectable().FillWidth()
					}
				})
			}
			disabled := a.isBusy("assistant.confirm") || a.assistant.snap.Running || !a.snap.Online
			ui.Row(c).FillWidth().Gap(sp2).Justify(ui.End).Margin(sp1, 0, 0, 0).Children(func() {
				if ui.Button(c, a.T("common.cancel")).Disabled(disabled).Clicked() {
					a.confirmAssistant(tb.Confirm.ID, false)
				}
				var okBtn ui.Element
				if tb.Confirm.Danger {
					okBtn = dangerButton(c, a.T("asst.confirmAction"))
				} else {
					okBtn = ui.PrimaryButton(c, a.T("asst.confirmAction"))
				}
				if okBtn.Disabled(disabled).Clicked() {
					a.confirmAssistant(tb.Confirm.ID, true)
				}
			})
		})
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

	// Mutation / diff card (shows exact before -> after changes inline).
	if len(tb.Changes) > 0 || tb.Confirm != nil || tb.Status == assistant.ToolStatusError {
		ui.Column(c).FillWidth().Gap(sp2).Padding(sp2+2, sp3).Radius(radius).
			Background(p.Surface).BorderWidth(1).BorderColor(p.Divider).Children(func() {
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				dot(c, t)
				ui.Text(c, a.toolDisplayName(tb.Name)).FontSize(fsSmall).FontWeight(600).TextColor(p.Text)
				if tb.Summary != "" {
					muted(c, tb.Summary).SingleLine().Grow(1).Tooltip(tb.Summary)
				} else {
					ui.Spacer(c)
				}
				chip(c, statusLabel, t)
			})
			if len(tb.Changes) > 0 {
				ui.Column(c).FillWidth().Gap(sp1).Children(func() {
					for i, ch := range tb.Changes {
						ui.Row(c.Key(i)).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
							ui.Text(c, ch.Field).Font("monospace").FontSize(fsSmall).TextColor(p.Muted).Shrink(0)
							ui.Text(c, ch.Before+"  →  "+ch.After).FontSize(fsSmall).TextColor(p.Text).Selectable().Grow(1)
						})
					}
				})
			}
		})
		return
	}

	// Compact collapsible pill for read-only / simple action steps.
	if a.assistant.expandedTools == nil {
		a.assistant.expandedTools = map[string]bool{}
	}
	open := a.assistant.expandedTools[tb.ID]
	ui.Column(c).FillWidth().Gap(sp1).Padding(sp1+2, sp3).Radius(radius).Background(p.Surface).Children(func() {
		row := ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Cursor(ui.CursorPointer).Children(func() {
			if tb.Status == assistant.ToolStatusRunning {
				ui.Spinner(c)
			} else {
				dot(c, t)
			}
			ui.Text(c, a.toolDisplayName(tb.Name)).FontSize(fsSmall).FontWeight(600).TextColor(p.Text)
			if tb.Summary != "" {
				muted(c, tb.Summary).SingleLine().Grow(1)
			} else {
				ui.Spacer(c)
			}
			muted(c, statusLabel)
		})
		if row.Clicked() {
			a.assistant.expandedTools[tb.ID] = !open
		}
		if open && len(tb.Args) > 0 {
			ui.Text(c, string(tb.Args)).Font("monospace").FontSize(fsSmall).TextColor(p.Muted).Selectable().FillWidth()
		}
	})
}

func (a *App) assistantComposer(c *ui.Context) {
	as := &a.assistant
	p := pal(c)
	ui.Column(c).FillWidth().AlignItems(ui.Center).Padding(sp3, sp5, sp4, sp5).
		BorderWidth(1, 0, 0, 0).BorderColor(p.Divider).Children(func() {
		ui.Column(c).FillWidth().MaxWidth(760).Gap(sp2).Padding(sp2+2, sp3).Radius(10).
			Background(p.Surface).BorderWidth(1).BorderColor(p.Border).Children(func() {
			ui.TextArea(c.Key("assistant-input"), &as.input).
				FillWidth().MinHeight(44).MaxHeight(136).
				BorderWidth(0).Background(ui.Transparent).
				Placeholder(a.T("asst.placeholder")).
				Label(a.T("nav.assistant")).
				Disabled(!a.snap.Online || !a.snap.Status.Assistant).
				OnTextKey(func(k ui.TextKey) bool {
					if k.Key == ui.KeyEnter && k.Mods&(ui.Shift|ui.Ctrl|ui.Alt|ui.Super) == 0 {
						text := strings.TrimSpace(k.Text())
						if text != "" && a.assistantReady() {
							k.SetText("")
							a.sendAssistant(text)
						}
						return true
					}
					return false
				})
			ui.Row(c).FillWidth().Gap(sp2).AlignItems(ui.Center).Children(func() {
				if a.assistantHasPendingConfirm() {
					muted(c, a.T("asst.resolveFirst")).TextColor(p.Warning).Grow(1)
				} else {
					muted(c, a.T("asst.hint")).Grow(1)
				}
				if as.snap.Running {
					if dangerButton(c, a.T("asst.stop")).Disabled(a.isBusy("assistant.stop")).Clicked() {
						a.stopAssistantRun()
					}
				} else {
					if ui.PrimaryButton(c, a.T("asst.send")).Disabled(!a.canSendAssistant()).Clicked() {
						a.sendAssistant(as.input)
					}
				}
			})
		})
	})
}

func (a *App) assistantStatusLabel(code string) string {
	if strings.HasPrefix(code, "tool:") {
		name := strings.TrimPrefix(code, "tool:")
		return a.Tf("asst.callingTool", a.toolDisplayName(name))
	}
	if code == "executing" {
		return a.T("asst.executing")
	}
	return a.T("asst.thinking")
}

func (a *App) confirmTitle(info *assistant.ConfirmInfo) string {
	if info == nil {
		return ""
	}
	k := "asst.confirm." + info.Action
	if _, ok := catalog[k]; ok {
		return a.T(k)
	}
	return info.Title
}

func (a *App) toolDisplayName(name string) string {
	k := "asst.tool." + name
	if _, ok := catalog[k]; ok {
		return a.T(k)
	}
	return name
}

func init() {
	register(map[string]msg{
		"nav.assistant":       {"助手", "Assistant", "アシスタント"},
		"asst.welcomeTitle":   {"Margo 助手", "Margo Assistant", "Margo アシスタント"},
		"asst.welcomeBody":    {"像普通模型一样自然聊天，或直接让我修改设置、管理监控仓库与规则、检查 PR 状态和调整队列。", "Chat naturally like any AI assistant, or ask me to update settings, manage repositories and rules, inspect PRs, and control the queue.", "通常の AI のように会話したり、設定変更・リポジトリやルールの管理・PR の確認・キュー操作を直接依頼できます。"},
		"asst.needModel":      {"尚未配置可用模型，请先在设置中接入网关并选择默认模型。", "No ready model yet. Connect a provider and pick a default model in Settings first.", "利用可能なモデルがありません。先に設定でプロバイダーと既定モデルを設定してください。"},
		"asst.openModels":     {"配置网关与模型", "Configure provider & model", "プロバイダーとモデルを設定"},
		"asst.placeholder":    {"给 Margo 助手发消息…", "Message Margo Assistant…", "Margo アシスタントにメッセージ…"},
		"asst.hint":           {"Enter 发送 · Shift+Enter 换行", "Enter to send · Shift+Enter for newline", "Enter で送信 · Shift+Enter で改行"},
		"asst.send":           {"发送", "Send", "送信"},
		"asst.unsaved":        {"助手使用已保存的配置。请先保存或放弃本地修改，以免发生冲突。", "The assistant uses saved settings. Save or discard your local edits to avoid conflicts.", "アシスタントは保存済みの設定を使用します。競合を避けるには変更を保存または破棄してください。"},
		"asst.replaceAsk":     {"用这段文字替换当前输入？", "Replace your current message?", "入力中の内容を置き換えますか？"},
		"asst.replace":        {"替换输入", "Replace text", "置き換え"},
		"asst.resolveFirst":   {"请先确认或取消上方的操作，再发送新消息。", "Confirm or cancel the pending action before sending a new message.", "新しいメッセージを送る前に上の操作を承認またはキャンセルしてください。"},
		"asst.stop":           {"停止", "Stop", "停止"},
		"asst.clear":          {"清空对话", "Clear chat", "会話をクリア"},
		"asst.clearAsk":       {"确定清空当前全部对话记录？", "Clear all messages in this conversation?", "この会話の履歴をすべて削除しますか？"},
		"asst.copy":           {"复制", "Copy", "コピー"},
		"asst.model":          {"聊天模型", "Chat model", "チャットモデル"},
		"asst.followDefault":  {"跟随默认模型", "Follow default model", "既定モデルを使用"},
		"asst.followDefaultV": {"默认 (%s)", "Default (%s)", "既定 (%s)"},
		"asst.thinking":       {"思考中…", "Thinking…", "考え中…"},
		"asst.executing":      {"正在执行…", "Executing…", "実行中…"},
		"asst.callingTool":    {"正在调用 %s…", "Running %s…", "%s を実行中…"},
		"asst.pendingConfirm": {"待确认", "Needs confirmation", "確認待ち"},
		"asst.confirmAction":  {"确认执行", "Confirm", "確認して実行"},
		"asst.toolDone":       {"已完成", "Done", "完了"},
		"asst.toolRunning":    {"执行中", "Running", "実行中"},
		"asst.toolCanceled":   {"已取消", "Canceled", "キャンセル"},
		"asst.unsupported":    {"当前后台服务版本不支持 Margo 助手，请更新并重启服务。", "The running service does not support Margo Assistant yet. Update and restart the service.", "稼働中のサービスは Margo アシスタントに対応していません。更新して再起動してください。"},
		"asst.prompt1":        {"查看当前配置和今日额度", "Show current settings and today's quota", "現在の設定と本日の上限を確認"},
		"asst.prompt2":        {"查看监控中的仓库和异常情况", "Check monitored repositories and issues", "監視中のリポジトリと異常を確認"},
		"asst.prompt3":        {"检查待处理和失败的 PR", "Inspect pending and failed PRs", "要対応や失敗した PR を確認"},
		"asst.prompt4":        {"把审查强度改成标准并开启跟进审查", "Set review intensity to medium and enable follow-up reviews", "レビュー強度を標準にし、フォローアップを有効にする"},
		"asst.prefillLimits":  {"帮我查看并调整当前的审查额度设置", "Help me inspect and adjust the current review quota limits", "現在のレビュー上限設定を確認して調整して"},
		"asst.prefillRepos":   {"帮我调整监控仓库或审查规则：", "Help me adjust monitored repositories or review rules: ", "監視リポジトリやレビュールールを調整して: "},
		"asst.prefillRepoOne": {"帮我调整仓库 %s 的监控或审查配置：", "Help me adjust settings for repository %s: ", "リポジトリ %s の監視やレビュー設定を調整して: "},

		"asst.tool.get_status":             {"读取服务状态", "Check status", "状態を確認"},
		"asst.tool.get_config":             {"读取配置", "Read config", "設定を読み取り"},
		"asst.tool.update_settings":        {"更新设置", "Update settings", "設定を更新"},
		"asst.tool.disable_all_auto_post":  {"停用全部自动发布", "Stop all auto-post", "自動公開を全停止"},
		"asst.tool.list_repos":             {"查看仓库列表", "List repositories", "リポジトリ一覧"},
		"asst.tool.manage_repos":           {"调整仓库配置", "Update repositories", "リポジトリ設定を更新"},
		"asst.tool.manage_rules":           {"调整审查规则", "Update rules", "ルールを更新"},
		"asst.tool.manage_models":          {"调整模型与模型池", "Update models & pools", "モデル・プールを更新"},
		"asst.tool.test_rules":             {"测试规则匹配", "Test rules", "ルールをテスト"},
		"asst.tool.list_pulls":             {"查看 PR 队列", "List PRs", "PR 一覧"},
		"asst.tool.get_pr_detail":          {"查看 PR 详情", "Inspect PR", "PR 詳細"},
		"asst.tool.manage_queue":           {"调整审查队列", "Manage queue", "キュー操作"},
		"asst.tool.manage_draft":           {"处理审查草稿", "Manage draft", "下書き操作"},
		"asst.tool.accept_repo_invitation": {"接受仓库邀请", "Accept invitation", "招待を承諾"},
		"asst.tool.get_usage":              {"查看用量统计", "Check usage", "使用量を確認"},

		"asst.confirm.config_auto_post":  {"确认自动发布范围", "Confirm automatic publication scope", "自動公開の範囲を確認"},
		"asst.confirm.delete_pool":       {"确认删除模型池", "Confirm removing model pool", "モデルプールの削除を確認"},
		"asst.confirm.post_draft":        {"确认发布审查到 GitHub", "Confirm publishing review to GitHub", "GitHub へのレビュー公開を確認"},
		"asst.confirm.discard_draft":     {"确认丢弃审查草稿", "Confirm discarding review draft", "レビュー下書きの破棄を確認"},
		"asst.confirm.accept_invitation": {"确认接受仓库邀请", "Confirm accepting repository invitation", "リポジトリ招待の承諾を確認"},
	})
}
