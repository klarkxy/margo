package tray

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"

	cuiChoice "github.com/ELY-Open-Source/CrychicUI/choice"
	"github.com/ELY-Open-Source/CrychicUI/feedback"
	"github.com/ELY-Open-Source/CrychicUI/overlay"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/assistant"
)

type assistantPage struct {
	drawer                 bool
	focus, suggestionFocus assistant.Focus
	snap                   assistant.Snapshot
	loaded                 bool
	streamErr              string
	input                  string
	suggestion             string
	retryAfter             time.Time
	scroll                 *ui.ScrollState
	stickToBottom          bool
	scrollGen              uint64
	clearConfirm           bool
	expandedTools          map[string]bool

	streamCancel context.CancelFunc
	streamGen    uint64
	streamActive bool
}

func (a *App) suggestAssistant(prompt string) {
	if strings.TrimSpace(prompt) == "" || a.assistant.input == prompt {
		return
	}
	if strings.TrimSpace(a.assistant.input) != "" {
		a.assistant.suggestion = prompt
		a.assistant.suggestionFocus = a.assistant.focus
	} else {
		a.assistant.input = prompt
	}
	a.bump()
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
	want := !a.exiting && a.snap.Online && a.snap.Status.Assistant && (Page(a.page) == PageAssistant || as.drawer || as.snap.Running || as.snap.Proposal != nil || a.assistantHasPendingConfirm() || a.snap.Status.AssistantRunning || a.snap.Status.AssistantPending)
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
			as.scrollGen++
		}
	case "done":
		if ev.Snapshot != nil {
			as.snap = *ev.Snapshot
			as.loaded = true
			as.scrollGen++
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
		as.scrollGen++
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
			as.scrollGen++
			break
		}
	}
	a.bump()
}

func (a *App) canSendAssistant() bool {
	return a.assistantReady() && strings.TrimSpace(a.assistant.input) != ""
}

func (a *App) assistantReady() bool {
	return a.snap.Online && a.snap.Status.Assistant && a.snap.Status.AssistantDrafts && a.schemaCompatible() && !a.snap.Status.Draining() && !a.assistant.snap.Running &&
		!a.isBusy("assistant.proposal") && a.assistant.snap.Proposal == nil && !a.isBusy("config.save") && a.cfg.remoteRev == "" &&
		!a.isBusy("assistant.send") && !a.isBusy("assistant.confirm") && !a.isBusy("assistant.clear") && !a.assistantHasPendingConfirm()
}

func (a *App) sendAssistant(text string) {
	text = strings.TrimSpace(text)
	if text == "" || !a.assistantReady() {
		return
	}
	focus := a.assistant.focus
	a.assistant.input = ""
	a.assistant.streamErr = ""
	a.assistant.stickToBottom = true
	a.assistant.scrollGen++
	req := a.draftRequest(text)
	var snap assistant.Snapshot
	a.query("assistant.send", func(ctx context.Context) error {
		var err error
		snap, err = a.client.ComposeAssistant(ctx, req)
		return err
	}, func(err error) {
		if err != nil {
			as := &a.assistant
			if as.focus == focus && strings.TrimSpace(as.input) == "" {
				as.input = text
			} else {
				as.suggestion = text
				as.suggestionFocus = focus
			}
			a.toastErr(err)
			return
		}
		// An SSE reply can finish before the HTTP acknowledgement arrives.
		if !a.assistant.snap.UpdatedAt.After(snap.UpdatedAt) && !a.assistant.replyAheadOf(snap) {
			a.assistant.snap = snap
			a.assistant.loaded = true
			a.assistant.scrollGen++
		}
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
		a.assistant.scrollGen++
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
		if a.assistant.loaded {
			// Preserve newer SSE state (e.g. a resolved proposal) when a model change ack arrives late.
			a.assistant.snap.Model = snap.Model
		} else {
			a.assistant.snap = snap
			a.assistant.loaded = true
		}
	})
}

func (a *App) assistantView() {
	mode := ui.NewMemo(func() string {
		a.watch()
		if !a.snap.Online {
			return "offline"
		}
		if !a.snap.Status.Assistant {
			return "unsupported"
		}
		return "ready"
	})
	ui.DynamicOn(mode.Get, func(m string) {
		switch m {
		case "offline":
			emptyState(a.T("nav.assistant"), a.T("alert.offline"))
		case "unsupported":
			emptyState(a.T("nav.assistant"), a.T("asst.unsupported"))
		default:
			a.assistantReadyView()
		}
	})
}

func (a *App) assistantReadyView() {
	as := &a.assistant
	if as.scroll == nil {
		as.scroll = ui.NewScrollState()
		as.stickToBottom = true
	}

	// Track whether the user is near the bottom so streaming only auto-scrolls
	// when they haven't scrolled up to read earlier messages.
	ui.Watch(func() [2]float32 {
		return [2]float32{as.scroll.Y(), as.scroll.MaxY()}
	}, func(pos, prev [2]float32) {
		if pos[1] <= 0 || pos[1]-pos[0] <= 48 {
			as.stickToBottom = true
		} else if pos[0] < prev[0] {
			as.stickToBottom = false
		}
	})

	ui.Watch(func() uint64 {
		a.watch()
		if !as.stickToBottom {
			return 0
		}
		return as.scrollGen
	}, func(gen, prev uint64) {
		if gen != 0 && gen != prev {
			as.scroll.ScrollTo(0, math.MaxFloat32)
		}
	})

	// The drawer supplies its own compact header.
	if !as.drawer {
		ui.Row().Style(fillW, s.Gap(sp2), s.Padding(sp3+2, sp5, sp3, sp5), s.Align(s.Center),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider)).Children(func() {
			ui.Text(a.T("nav.assistant")).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text))
			ui.Show(func() bool {
				a.watch()
				return as.snap.Running
			}, func() {
				feedback.Spin(a.T("asst.thinking"), feedback.SpinOptions{Size: feedback.SpinSmall})
				muted(func() string {
					a.watch()
					return a.assistantStatusLabel(as.snap.StatusText)
				})
			})
			ui.Spacer()
			a.assistantModelPicker()
			actionButton(a.T("asst.clear"), func() {
				as.clearConfirm = true
				a.bump()
			}).Disabled(func() bool {
				a.watch()
				return len(as.snap.Messages) == 0 || a.isBusy("assistant.clear")
			})
		})
	}
	a.focusBar()
	ui.Show(func() bool { a.watch(); return as.otherDecision() }, func() {
		banner(toneWarning, a.T("guide.otherContext"), "", nil)
	})
	ui.DynamicOn(func() string {
		a.watch()
		return as.streamErr
	}, func(errMsg string) {
		if errMsg != "" {
			banner(toneWarning, errMsg, "", nil)
		}
	})
	ui.Show(func() bool {
		a.watch()
		return !a.snap.Status.AssistantDrafts
	}, func() {
		banner(toneWarning, a.T("guide.upgrade"), "", nil)
	}, func() {
		ui.Show(func() bool { a.watch(); return a.cfg.remoteRev != "" }, func() {
			banner(toneWarning, a.T("cfg.remoteChanged"), "", nil)
		})
	})

	// Scrollable message area.
	msgIDs := ui.NewMemoFunc(func() []string {
		a.watch()
		return a.assistantMessageIDs()
	}, slices.Equal)

	ui.ScrollView().Key("assistant-scroll").TrackScroll(as.scroll).Style(growV, fillW).Children(func() {
		ui.Column().Style(fillW, s.Align(s.Center), s.Padding(sp4, sp5, sp5, sp5)).Children(func() {
			ui.Column().Style(fillW, s.MaxWidth(760), s.Gap(sp4)).Children(func() {
				ui.Show(func() bool {
					return len(msgIDs.Get()) == 0
				}, func() {
					if as.drawer || as.focus.Area == "setup" {
						a.focusWelcome()
					} else {
						a.assistantEmptyState()
					}
				}, func() {
					ui.For(msgIDs, func(id string) string { return id }, func(msgID string) {
						a.renderChatMessage(msgID)
					})
				})
				a.assistantProposal()
			})
		})
	})

	// Composer dock.
	a.assistantComposer()

	// Replace-draft confirmation dialog when user clicks a suggestion with an existing draft.
	ui.DynamicOn(func() string {
		a.watch()
		return as.suggestion
	}, func(sug string) {
		if sug == "" {
			return
		}
		openSig := ui.NewSignal(true)
		overlay.ConfirmDialog(a.T("asst.replaceAsk"), sug, openSig, overlay.ConfirmDialogOptions{
			Cancel:  a.T("common.cancel"),
			Confirm: a.T("asst.replace"),
			OnAction: func(string) {
				as.input = sug
				as.focus = as.suggestionFocus
				as.suggestion = ""
				a.bump()
			},
			OnClose: func() {
				as.suggestion = ""
				a.bump()
			},
		})
	})

	confirm(a, &as.clearConfirm, a.T("asst.clear"), a.T("asst.clearAsk"), a.T("asst.clear"), true, func() {
		a.clearAssistant()
	})
}

type assistantModelOptions struct {
	opts      []string
	rawValues []string
}

func sameModelOptions(x, y assistantModelOptions) bool {
	return slices.Equal(x.opts, y.opts) && slices.Equal(x.rawValues, y.rawValues)
}

func (a *App) assistantModelPicker() {
	as := &a.assistant
	size := ui.Current().Size()

	optsMemo := ui.NewMemoFunc(func() assistantModelOptions {
		a.watch()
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
		return assistantModelOptions{opts: opts, rawValues: rawValues}
	}, sameModelOptions)

	ui.Dynamic(func() {
		st := optsMemo.Get()
		if len(st.opts) == 0 {
			return
		}
		selSig := bindValue(a, func() string {
			if m := strings.TrimSpace(as.snap.Model); m != "" && slices.Contains(st.opts, m) {
				return m
			}
			return st.opts[0]
		})
		cuiChoice.Dropdown(a.T("asst.model"), st.opts, selSig).
			Key("asst-model").
			Disabled(func() bool {
				a.watch()
				return as.snap.Running || a.isBusy("assistant.model")
			}).
			Style(s.Width(func() s.Length {
				if size.Get().Width < 900 {
					return s.Px(176)
				}
				return s.Px(236)
			})).
			OnChange(func() {
				if idx := slices.Index(st.opts, selSig.Peek()); idx >= 0 {
					a.setAssistantModel(st.rawValues[idx])
				}
			})
	})
}

func (a *App) assistantEmptyState() {
	size := ui.Current().Size()
	ui.Column().Style(
		fillW, s.Gap(sp4), s.Align(s.Center),
		s.Dynamic(func() s.Attr {
			h := size.Get().Height
			topPad := float32(sp5)
			if h > 640 {
				topPad = min(110, (h-500)*0.42)
			}
			return s.Padding(topPad, 0, sp4, 0)
		}),
	).Children(func() {
		ui.Box().Style(s.Width(40), s.Height(40), s.Radius(10), s.Background(s.Palette.Accent),
			s.Align(s.Center), s.Justify(s.Center)).Children(func() {
			ui.Text("M").Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.AccentText))
		})
		ui.Column().Style(fillW, s.Gap(sp1), s.Align(s.Center)).Children(func() {
			ui.Text(a.T("asst.welcomeTitle")).Style(s.FontSize(fsTitle), s.FontWeight(s.Bold), s.TextColor(s.Palette.Text), s.TextAlign(s.Center))
			ui.Text(a.T("asst.welcomeBody")).Style(s.FontSize(fsBody), s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center), s.MaxWidth(460), s.LineHeight(1.55))
		})

		ui.Show(func() bool {
			a.watch()
			return a.cfg.loaded && a.snap.ProvidersLoaded && !a.modelReady()
		}, func() {
			ui.Row().Style(fillW, s.MaxWidth(560), s.Gap(sp3), s.Padding(sp3, sp4), s.Radius(radius),
				s.Background(colWarningSoft), s.Align(s.Center)).Children(func() {
				dot(toneWarning)
				ui.Text(a.T("asst.needModel")).Style(s.FontSize(fsBody), s.TextColor(s.Palette.Warning), grow1)
				primaryButton(a.T("asst.openModels"), func() {
					a.jumpSettings("models")
				})
			})
		})

		suggestions := []string{
			a.T("asst.prompt1"),
			a.T("asst.prompt2"),
			a.T("asst.prompt3"),
			a.T("asst.prompt4"),
		}
		ui.Row().Style(fillW, s.MaxWidth(520), s.Wrap(true), s.Gap(sp2), s.Justify(s.Center)).Children(func() {
			for i, prompt := range suggestions {
				p := prompt
				ghostButton(p, func() {
					a.suggestAssistant(p)
				}).Key(i)
			}
		})
	})
}

func (a *App) assistantComposer() {
	as := &a.assistant
	inputSig := bindSignal(a, &as.input)

	ui.Column().Style(fillW, s.Align(s.Center), s.Padding(sp3, sp5, sp4, sp5),
		s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider)).Children(func() {
		ui.Column().Style(
			fillW, s.Gap(sp2), s.MaxWidth(760),
		).Children(func() {
			ui.TextArea(inputSig).
				Placeholder(a.T("asst.placeholder")).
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
				}).
				OnChange(func() {
					as.input = inputSig.Peek()
					a.bump()
				}).
				Key("assistant-input").
				Label(a.T("nav.assistant")).
				Disabled(func() bool {
					a.watch()
					return !a.snap.Online || !a.snap.Status.Assistant
				}).
				Style(fillW, s.MinHeight(44), s.MaxHeight(136), s.BorderWidth(0), s.Padding(sp2, sp3), s.Background(s.Palette.Surface))

			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				ui.Show(func() bool {
					a.watch()
					return a.assistantHasPendingConfirm() || as.snap.Proposal != nil
				}, func() {
					muted(func() string {
						a.watch()
						if as.otherDecision() {
							return a.T("guide.pendingHere")
						}
						return a.T("asst.resolveFirst")
					}).Style(s.TextColor(s.Palette.Warning), grow1)
				}, func() {
					muted(func() string {
						a.watch()
						if a.cfg.dirty() {
							return a.T("guide.currentDraft")
						}
						return a.T("asst.hint")
					}).Style(grow1)
				})
				ui.Show(func() bool {
					a.watch()
					return as.snap.Running
				}, func() {
					dangerButton(a.T("asst.stop"), func() {
						a.stopAssistantRun()
					}).Disabled(func() bool {
						a.watch()
						return a.isBusy("assistant.stop")
					})
				}, func() {
					primaryButton(a.T("asst.send"), func() {
						a.sendAssistant(as.input)
					}).Disabled(func() bool {
						a.watch()
						return !a.canSendAssistant()
					})
				})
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
		"asst.welcomeBody":    {"询问审查进度，排查失败，或说说你希望怎样审查。设置建议会先交给你核对。", "Ask about a review, diagnose a failure or describe how to review. You can check proposed settings before saving.", "進捗や失敗の原因、希望するレビュー方法を相談できます。設定案は保存前に確認できます。"},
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
