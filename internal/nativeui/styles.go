package nativeui

import (
	"strings"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Pre-decoded package-level style bundles to avoid allocating attribute slices per frame.
var (
	StyleFlatRowBase = s.Of(
		s.Width(s.Fill),
		s.MinHeight(s.Px(38)),
		s.Radius(8),
		s.BorderWidth(0),
		s.PaddingX(10),
		s.PaddingY(6),
		s.Gap(10),
		s.Align(s.Center),
		s.Background(s.Transparent),
		s.Hover(s.Background(colorRowHoverBg)),
	)

	StyleFlatRowActive = s.Of(
		s.Background(colorRowActiveBg),
		s.Hover(s.Background(colorRowActiveBg)),
	)

	styleFlatRowSelected = s.Of(
		StyleFlatRowBase,
		StyleFlatRowActive,
	)

	styleOpacityZero = s.Of(s.Opacity(0))
	styleOpacityOne  = s.Of(s.Opacity(1))

	styleKeycapContainer = s.Of(
		s.Height(s.Px(19)),
		s.Position(s.Relative),
		s.Shrink(0),
		s.Radius(4),
	)

	styleKeycapIdleLayer = s.Of(
		s.Position(s.Absolute),
		s.Insets(0),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Radius(4),
		s.Background(colorKeycapBg),
		s.BorderWidth(1),
		s.BorderColor(colorKeycapBorder),
		s.Opacity(0.85),
	)

	styleKeycapActiveLayer = s.Of(
		s.Position(s.Absolute),
		s.Insets(0),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Radius(4),
		s.Background(colorKeycapActiveBg),
		s.BorderWidth(1),
		s.BorderColor(colorKeycapBorder),
		s.Opacity(0),
	)

	styleKeycapIdleText = s.Of(
		s.FontSize(10.5),
		s.FontWeight(s.Medium),
		s.TextColor(s.Palette.TextMuted),
		s.SingleLine(true),
	)

	styleKeycapActiveText = s.Of(
		s.FontSize(11),
		s.FontWeight(s.Semibold),
		s.TextColor(colorFocusBlue),
		s.SingleLine(true),
	)

	styleStaticKeycapBox = s.Of(
		s.Height(s.Px(19)),
		s.PaddingX(5),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Radius(4),
		s.Background(colorKeycapBg),
		s.BorderWidth(1),
		s.BorderColor(colorKeycapBorder),
		s.Shrink(0),
	)

	styleHairline = s.Of(
		s.Width(s.Fill),
		s.Height(s.Px(1)),
		s.Background(colorHairline),
		s.Shrink(0),
	)

	styleDustyDot = s.Of(
		s.Width(s.Px(6)),
		s.Height(s.Px(6)),
		s.Radius(999),
		s.Background(colorDustyDot),
		s.Shrink(0),
	)

	stylePillBase = s.Of(
		s.PaddingX(7),
		s.PaddingY(2),
		s.Radius(999),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Shrink(0),
	)

	stylePillTextBase = s.Of(
		s.FontSize(11),
		s.FontWeight(s.Medium),
		s.SingleLine(true),
	)

	stylePillNeutral = s.Of(stylePillBase, s.Background(colorNeutralSoftBg))
	stylePillAccent  = s.Of(stylePillBase, s.Background(colorFocusSoftBg))
	stylePillReceipt = s.Of(stylePillBase, s.Background(colorReceiptSoftBg))
	stylePillDanger  = s.Of(stylePillBase, s.Background(colorDangerSoftBg))
	stylePillSuccess = s.Of(stylePillBase, s.Background(colorSuccessSoftBg))

	stylePillTextNeutral = s.Of(stylePillTextBase, s.TextColor(s.Palette.TextMuted))
	stylePillTextAccent  = s.Of(stylePillTextBase, s.TextColor(colorFocusBlue))
	stylePillTextReceipt = s.Of(stylePillTextBase, s.TextColor(colorReceiptPurple))
	stylePillTextDanger  = s.Of(stylePillTextBase, s.TextColor(colorDanger))
	stylePillTextSuccess = s.Of(stylePillTextBase, s.TextColor(colorSuccess))
	stylePillTextDusty   = s.Of(stylePillTextBase, s.TextColor(colorDustyDot))

	styleEmptyStateBox = s.Of(
		s.Width(s.Fill),
		s.PaddingX(20),
		s.PaddingY(32),
		s.Gap(6),
		s.Align(s.Center),
		s.Justify(s.Center),
	)

	styleEmptyTitle = s.Of(
		s.FontSize(13),
		s.FontWeight(s.Medium),
		s.TextColor(s.Palette.Text),
		s.TextAlign(s.Center),
	)

	styleEmptySub = s.Of(
		s.FontSize(12),
		s.TextColor(s.Palette.TextMuted),
		s.TextAlign(s.Center),
	)

	styleSectionHeaderRow = s.Of(
		s.Width(s.Fill),
		s.Padding(6, 10, 3, 10),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
		s.Shrink(0),
	)

	styleSectionTitle = s.Of(
		s.FontSize(11),
		s.FontWeight(s.Semibold),
		s.LetterSpacing(0.2),
		s.TextColor(s.Palette.TextMuted),
		s.SingleLine(true),
	)

	styleSectionHint = s.Of(
		s.FontSize(11),
		s.TextColor(s.Palette.TextMuted),
		s.SingleLine(true),
	)
)

// FlatRowStyle returns the pre-decoded borderless single-axis list row style for static active states.
func FlatRowStyle(active bool) s.Attr {
	if active {
		return styleFlatRowSelected
	}
	return StyleFlatRowBase
}

// ReactiveFlatRowStyle binds a flat borderless row's highlight to sel.Is(rowIdx) so moving
// keyboard selection updates only the outgoing and incoming rows without DOM reconstruction.
func ReactiveFlatRowStyle(sel *ui.Selector[int], rowIdx int) s.Attr {
	if sel == nil {
		return StyleFlatRowBase
	}
	return s.Of(
		StyleFlatRowBase,
		s.When(func() bool { return sel.Is(rowIdx) }, StyleFlatRowActive),
	)
}

// ReactiveKeycap stacks two static text layers inside a fixed-width keycap slot and toggles
// them purely via opacity, achieving 0 text reshaping and 0 flex relayout on ↑/↓ navigation.
func ReactiveKeycap(sel *ui.Selector[int], rowIdx int, idleText, activeText string) ui.Element {
	w := calcKeycapSlotWidth(idleText, activeText)
	if sel == nil {
		return ui.Box().Style(styleKeycapContainer, s.Width(s.Px(w))).Children(func() {
			if idleText != "" {
				ui.Row().Style(styleKeycapIdleLayer).Children(func() {
					ui.Text(idleText).Style(styleKeycapIdleText)
				})
			}
		})
	}

	isSelected := func() bool { return sel.Is(rowIdx) }
	return ui.Box().Style(styleKeycapContainer, s.Width(s.Px(w))).Children(func() {
		if idleText != "" {
			ui.Row().Style(
				styleKeycapIdleLayer,
				s.When(isSelected, styleOpacityZero),
			).Children(func() {
				ui.Text(idleText).Style(styleKeycapIdleText)
			})
		}
		if activeText != "" {
			ui.Row().Style(
				styleKeycapActiveLayer,
				s.When(isSelected, styleOpacityOne),
			).Children(func() {
				ui.Text(activeText).Style(styleKeycapActiveText)
			})
		}
	})
}

func calcKeycapSlotWidth(a, b string) float32 {
	minW := KeycapMinWidth()
	wa := estimateKeycapTextWidth(a)
	wb := estimateKeycapTextWidth(b)
	w := minW
	if wa > w {
		w = wa
	}
	if wb > w {
		w = wb
	}
	return w
}

func estimateKeycapTextWidth(label string) float32 {
	if label == "" {
		return 0
	}
	n := utf8.RuneCountInString(label)
	// Base horizontal padding 12px + ~7.5px per character/symbol for 11px font.
	return 12 + float32(n)*7.5
}

// Hairline renders a crisp 1px horizontal divider line.
func Hairline() ui.Element {
	return ui.Box().Style(styleHairline)
}

// DustyDot renders a restrained 6px soft-amber indicator dot (never a loud yellow background box).
func DustyDot() ui.Element {
	return ui.Box().Style(styleDustyDot)
}

// PillBadge renders a compact semantic status pill.
// Supported tones: "accent"/"primary"/"blue", "receipt"/"purple", "danger"/"error"/"red",
// "dusty"/"warning"/"amber", "success"/"green", and default neutral.
func PillBadge(text string, tone string) ui.Element {
	boxStyle := stylePillNeutral
	txtStyle := stylePillTextNeutral

	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "accent", "primary", "blue", "focus":
		boxStyle = stylePillAccent
		txtStyle = stylePillTextAccent
	case "receipt", "purple":
		boxStyle = stylePillReceipt
		txtStyle = stylePillTextReceipt
	case "danger", "error", "red":
		boxStyle = stylePillDanger
		txtStyle = stylePillTextDanger
	case "success", "green", "ok":
		boxStyle = stylePillSuccess
		txtStyle = stylePillTextSuccess
	case "dusty", "warning", "amber":
		boxStyle = stylePillNeutral
		txtStyle = stylePillTextDusty
		return ui.Row().Style(boxStyle, s.Gap(5)).Children(func() {
			DustyDot()
			ui.Text(text).Style(txtStyle)
		})
	}

	return ui.Row().Style(boxStyle).Children(func() {
		ui.Text(text).Style(txtStyle)
	})
}

// SpinnerPillBadge renders a compact semantic status pill with a smooth 12-spoke native GPU spinner.
func SpinnerPillBadge(text string, tone string) ui.Element {
	boxStyle := stylePillNeutral
	txtStyle := stylePillTextNeutral
	spinCol := s.Palette.TextMuted

	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "accent", "primary", "blue", "focus":
		boxStyle = stylePillAccent
		txtStyle = stylePillTextAccent
		spinCol = colorFocusBlue
	case "receipt", "purple":
		boxStyle = stylePillReceipt
		txtStyle = stylePillTextReceipt
		spinCol = colorReceiptPurple
	case "success", "green", "ok":
		boxStyle = stylePillSuccess
		txtStyle = stylePillTextSuccess
		spinCol = colorSuccess
	}

	return ui.Row().Style(boxStyle, s.Gap(5), s.PaddingX(8)).Children(func() {
		ui.Spinner().Label(text).Style(
			s.Width(s.Px(12)),
			s.Height(s.Px(12)),
			s.TextColor(spinCol),
		)
		ui.Text(text).Style(txtStyle)
	})
}

// KeycapBadge renders a static keyboard shortcut keycap sized tightly to its glyph or modifier text.
func KeycapBadge(text string) ui.Element {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ui.Box().Style(s.Shrink(0))
	}
	w := max(float32(22), estimateKeycapTextWidth(trimmed))
	return ui.Row().Style(styleStaticKeycapBox, s.MinWidth(s.Px(w))).Children(func() {
		ui.Text(trimmed).Style(styleKeycapIdleText)
	})
}

// EmptyStateBox renders a calm centered empty-state message with title and optional subtitle.
func EmptyStateBox(title, sub string) ui.Element {
	return ui.Column().Style(styleEmptyStateBox).Children(func() {
		if strings.TrimSpace(title) != "" {
			ui.Text(title).Style(styleEmptyTitle)
		}
		if strings.TrimSpace(sub) != "" {
			ui.Text(sub).Style(styleEmptySub)
		}
	})
}

// SectionHeader renders a compact single-row group title with an optional right-aligned hint.
func SectionHeader(title, rightHint string) ui.Element {
	return ui.Row().Style(styleSectionHeaderRow).Children(func() {
		ui.Text(title).Style(styleSectionTitle)
		if strings.TrimSpace(rightHint) != "" {
			ui.Text(rightHint).Style(styleSectionHint)
		}
	})
}

// primaryRowTitleStyle prevents short primary titles (e.g. "B 站音乐", "速记便签") from being squeezed
// by long inline descriptions on desktop viewports, while still allowing very long titles or narrow
// viewports to truncate gracefully.
func primaryRowTitleStyle(title string, col s.Color, narrow bool, hasInlineSub bool) s.Attr {
	if !narrow && hasInlineSub && utf8.RuneCountInString(title) <= 26 {
		return s.Of(
			s.FontSize(13.5),
			s.FontWeight(s.Medium),
			s.TextColor(col),
			s.SingleLine(true),
			s.Shrink(0),
		)
	}
	return s.Of(
		s.FontSize(13.5),
		s.FontWeight(s.Medium),
		s.TextColor(col),
		s.SingleLine(true),
	)
}
