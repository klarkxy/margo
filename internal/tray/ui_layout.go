package tray

import (
	"github.com/egoist/mygo/ui"
)

// Layout primitives shared by the desktop pages. Every number is a float32
// in MyGo logical units and a multiple of 4, so a page composes rows instead
// of re-deriving paddings. Colours come from the semantic palette only;
// nothing here names a hex value.

// Row, group and control metrics.
const (
	layoutRowPadY        float32 = 8
	layoutRowPadX        float32 = 12
	layoutRowGap         float32 = 4
	layoutRowRadius      float32 = 6
	layoutRowLineH       float32 = 2
	layoutRowMarkW       float32 = 3
	layoutRowMarkIn      float32 = 6
	layoutControlGap     float32 = 8
	layoutFieldGap       float32 = 4
	layoutGroupPadY      float32 = 12
	layoutGroupPadX      float32 = 16
	layoutGroupRadius    float32 = 8
	layoutRowContentMin  float32 = 120
	layoutLabelWidth     float32 = 180
	layoutDataLabelWidth float32 = 112
	layoutControlMin     float32 = 200
)

// Text metrics.
const (
	layoutTitleSize  float32 = 15
	layoutBodySize   float32 = 13
	layoutMetaSize   float32 = 12
	layoutLabelSize  float32 = 12
	layoutTitleLines int     = 2
)

// rowState is the visual state of a list row. Callers may set several flags;
// drawRow resolves them in a fixed order, so an errored row keeps its own
// mark, focus stays visible, selection persists and hover only supplements.
type rowState struct {
	Selected bool
	Hovered  bool
	Focused  bool
	Disabled bool
	Busy     bool
	Failed   bool
}

// drawRow paints a borderless list row: a continuous surface with no frame
// of its own. Selection adds the tinted surface and the accent border, hover
// only the hover surface, a disabled row the muted surface, a busy row an
// info underline and a failed row a danger mark on its leading edge. Because
// the failure mark is independent of the background, a failed row that is
// also selected still reads as both.
func drawRow(p *ui.Painter, r ui.Rect, colors palette, state rowState) {
	if r.W <= 0 || r.H <= 0 {
		return
	}
	bg := colors.Surface
	border := ui.Transparent
	switch {
	case state.Disabled:
		bg = colors.SurfaceMuted
	case state.Selected:
		bg, border = colors.AccentSoft, colors.Accent
	case state.Hovered:
		bg = colors.SurfaceHover
	}
	p.Fill(r, bg, layoutRowRadius)
	if border != ui.Transparent {
		p.Stroke(r, border, layoutRowRadius, 1)
	}
	if state.Focused {
		p.Stroke(r, colors.Accent, layoutRowRadius, 1.5)
	}
	if state.Busy {
		p.Fill(ui.Rect{X: r.X + layoutRowMarkIn, Y: r.Y + r.H - layoutRowLineH, W: r.W - 2*layoutRowMarkIn, H: layoutRowLineH}, colors.Info, 0)
	}
	if state.Failed {
		p.Fill(ui.Rect{X: r.X, Y: r.Y + layoutRowMarkIn, W: layoutRowMarkW, H: r.H - 2*layoutRowMarkIn}, colors.Danger, 0)
	}
}

// uiListRow is the borderless list row. head is the first line, which
// shares its row with the trailing actions; rest holds the lines below it.
// The content is Grow(1) Basis(0) with a minimum width, and the head line
// wraps: when a long action label no longer leaves the content that
// minimum, the action moves to its own line instead of squeezing the
// content to nothing. A content block with no minimum collapses to a zero
// box once the action is wide enough, which leaves the row showing no title
// at all. The actions are Shrink(0) so they never lose their hit area.
//
// Only the content is a click target, so an inline action never triggers
// the row and the row never swallows an action's input. Nothing overlays
// the whole row: a caller that wants a clickable row passes onClick and
// gets one focus target per content block, never a transparent control
// covering the actions.
//
// A row without onClick, and a disabled row, mount no button at all: the
// content stays a plain block that stretches the same way a button would,
// so a non-interactive row with actions still leaves them their space. A
// disabled row takes no pointer or keyboard input, which covers its inline
// actions too.
func uiListRow(c *ui.Context, key string, state rowState, onClick func(), head, rest, actions func()) ui.Element {
	colors := pal(c)
	interactive := onClick != nil && !state.Disabled
	row := ui.Column(c).
		Key(key).
		FillWidth().
		Padding(layoutRowPadY, layoutRowPadX, layoutRowPadY, layoutRowPadX).
		Gap(layoutRowGap).
		Transition(uiColorTransition)
	if state.Disabled {
		row.IgnoreInput(true).AccessDisabled(true)
	}
	row.Draw(func(p *ui.Painter, r ui.Rect) {
		state.Hovered = row.Hovered()
		drawRow(p, r, colors, state)
	})
	// content mounts a block of lines: a button when the row is
	// interactive, a plain column otherwise. Both stretch the same way, so
	// the action slot keeps its width either way.
	content := func(lines func(), stretch bool) {
		if lines == nil {
			return
		}
		minWidth := float32(0)
		if stretch {
			minWidth = layoutRowContentMin
		}
		if !interactive {
			block := ui.Column(c).MinWidth(minWidth).Gap(layoutRowGap)
			if stretch {
				block.Grow(1).Basis(0)
			} else {
				block.FillWidth()
			}
			block.Children(lines)
			return
		}
		btn := ui.ButtonBase(c).
			MinWidth(minWidth).
			Cursor(ui.CursorPointer).
			FocusRing(true)
		if stretch {
			btn.Grow(1).Basis(0)
		} else {
			btn.FillWidth()
		}
		btn.Children(func() {
			ui.Column(c).FillWidth().Gap(layoutRowGap).Children(lines)
		})
		if btn.Clicked() {
			onClick()
		}
	}
	row.Children(func() {
		ui.Row(c).FillWidth().Gap(layoutControlGap).AlignItems(ui.Center).Wrap().Children(func() {
			content(head, true)
			if actions != nil {
				ui.Row(c).Shrink(0).Gap(layoutControlGap).AlignItems(ui.Center).Wrap().Children(actions)
			}
		})
		content(rest, false)
	})
	return row
}

// uiPageHeader is the page or section title row: one title per content area,
// an optional count, and an action slot that never shrinks.
func uiPageHeader(c *ui.Context, title, count string, actions func()) {
	colors := pal(c)
	ui.Row(c).FillWidth().Gap(layoutControlGap).AlignItems(ui.Center).Wrap().Shrink(0).Children(func() {
		ui.Text(c, title).FontSize(layoutTitleSize).Bold().TextColor(colors.Text).Shrink(1).MinWidth(0)
		if count != "" {
			ui.Text(c, count).FontSize(layoutMetaSize).TextColor(colors.TextDim).NoWrap().Shrink(0)
		}
		ui.Spacer(c)
		if actions != nil {
			ui.Row(c).Gap(layoutControlGap).AlignItems(ui.Center).Wrap().Shrink(0).Children(actions)
		}
	})
}

// uiGroup is a titled block on a continuous surface. It draws no outer
// frame, so a page of groups stops repeating borders; the title carries the
// hierarchy and a muted surface marks a group that holds controls.
func uiGroup(c *ui.Context, title string, filled bool, body func()) {
	colors := pal(c)
	group := ui.Column(c).
		FillWidth().
		Gap(layoutFieldGap).
		Padding(layoutGroupPadY, layoutGroupPadX, layoutGroupPadY, layoutGroupPadX)
	if filled {
		group.Background(colors.SurfaceMuted).Radius(layoutGroupRadius)
	}
	group.Children(func() {
		if title != "" {
			// A group title wraps and then truncates, so a long translated
			// title or one carrying a repository name cannot push the group
			// past a narrow window.
			ui.Text(c, title).
				FontSize(layoutLabelSize).
				Bold().
				TextColor(colors.TextMuted).
				MaxLines(layoutTitleLines).
				Ellipsis("...")
		}
		if body != nil {
			body()
		}
	})
}

// uiFormRow is the label-left, control-right form row. The row wraps, so
// once the container is too narrow for the label column plus the control's
// minimum the control moves to its own line and takes the whole width
// instead of keeping a narrow fixed column. That keeps the hit area of an
// input usable at the narrowest window.
//
// An empty label mounts no label column at all, so an unlabelled control
// takes the whole row instead of sitting behind 188 units of blank space.
func uiFormRow(c *ui.Context, label string, control func()) {
	colors := pal(c)
	ui.Row(c).FillWidth().Gap(layoutControlGap).AlignItems(ui.Center).Wrap().Children(func() {
		if label != "" {
			ui.Text(c, label).
				Width(layoutLabelWidth).
				Shrink(0).
				MinWidth(0).
				FontSize(layoutLabelSize).
				Bold().
				TextColor(colors.TextMuted).
				MaxLines(layoutTitleLines).
				Ellipsis("...")
		}
		if control != nil {
			ui.Column(c).Grow(1).Basis(0).MinWidth(layoutControlMin).Children(control)
		}
	})
}

// uiDataRow is the compact key-value row: a narrow fixed label column and a
// value that takes the rest of the line. Both sides stay on one line and
// truncate instead of wrapping into a narrow strip, which keeps a two-column
// detail panel readable at its 640 breakpoint. The label column is narrower
// than a form row's because a data row carries short labels.
func uiDataRow(c *ui.Context, label, value, tip string) {
	colors := pal(c)
	if value == "" {
		value = "--"
	}
	ui.Row(c).FillWidth().Gap(layoutControlGap).AlignItems(ui.Center).Children(func() {
		ui.Text(c, label).
			Width(layoutDataLabelWidth).
			Shrink(0).
			MinWidth(0).
			FontSize(layoutLabelSize).
			Bold().
			TextColor(colors.TextMuted).
			MaxLines(1).
			Ellipsis("...")
		text := ui.Text(c, value).
			Grow(1).
			Basis(0).
			MinWidth(0).
			FontSize(layoutBodySize).
			TextColor(colors.Text).
			MaxLines(1).
			Ellipsis("...")
		if tip != "" {
			text.Tooltip(tip)
		}
	})
}
