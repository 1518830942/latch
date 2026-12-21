package nativeui

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Raycast & Tinycast inspired dual-theme design tokens:
// - Dark mode: deep cool obsidian slate (#0F1115), translucent glass row pill, crisp 1px rim & physical micro-keycaps.
// - Light mode: pure cool snow-alabaster (#FAFAFC), pure white elevated cards, crisp slate hierarchy.
var (
	colorFocusBlue     = s.LightDark(s.Hex("#3B63F5"), s.Hex("#5B7FFF"))
	colorReceiptPurple = s.LightDark(s.Hex("#6D28D9"), s.Hex("#A78BFA"))
	colorDustyDot      = s.LightDark(s.Hex("#D97706"), s.Hex("#F59E0B"))
	colorDanger        = s.LightDark(s.Hex("#DC2626"), s.Hex("#F87171"))
	colorHairline      = s.LightDark(s.RGBA(15, 23, 42, 0.075), s.RGBA(255, 255, 255, 0.075))

	colorSuccess = s.LightDark(s.Hex("#15803D"), s.Hex("#34D399"))
	colorRose    = s.LightDark(s.Hex("#E11D48"), s.Hex("#FB7185"))
	colorCyan    = s.LightDark(s.Hex("#0284C7"), s.Hex("#38BDF8"))
	colorAmber   = s.LightDark(s.Hex("#D97706"), s.Hex("#FBBF24"))

	// Window & frosted glass layers
	colorVibrantCanvas = s.LightDark(s.RGBA(250, 250, 252, 0.76), s.RGBA(15, 17, 21, 0.72))
	colorWindowRim     = s.LightDark(s.RGBA(15, 23, 42, 0.09), s.RGBA(255, 255, 255, 0.11))
	colorFooterBg      = s.LightDark(s.RGBA(243, 245, 249, 0.90), s.RGBA(11, 13, 17, 0.86))
	colorElevatedCard  = s.LightDark(s.Hex("#FFFFFF"), s.Hex("#161920"))
	colorInputSurface  = s.LightDark(s.RGBA(15, 23, 42, 0.035), s.RGBA(255, 255, 255, 0.045))

	// Soft semantic tint backgrounds
	colorFocusSoftBg   = s.LightDark(s.RGBA(59, 99, 245, 0.10), s.RGBA(91, 127, 255, 0.17))
	colorReceiptSoftBg = s.LightDark(s.RGBA(109, 40, 217, 0.09), s.RGBA(167, 139, 250, 0.16))
	colorDangerSoftBg  = s.LightDark(s.RGBA(220, 38, 38, 0.09), s.RGBA(248, 113, 113, 0.16))
	colorSuccessSoftBg = s.LightDark(s.RGBA(21, 128, 61, 0.09), s.RGBA(52, 211, 153, 0.15))
	colorRoseSoftBg    = s.LightDark(s.RGBA(225, 29, 72, 0.09), s.RGBA(251, 113, 133, 0.16))
	colorCyanSoftBg    = s.LightDark(s.RGBA(2, 132, 199, 0.09), s.RGBA(56, 189, 248, 0.16))
	colorAmberSoftBg   = s.LightDark(s.RGBA(217, 119, 6, 0.10), s.RGBA(251, 191, 36, 0.16))
	colorNeutralSoftBg = s.LightDark(s.RGBA(15, 23, 42, 0.05), s.RGBA(255, 255, 255, 0.065))

	// Raycast-style subtle translucent list selection & physical keycaps
	colorRowHoverBg     = s.LightDark(s.RGBA(15, 23, 42, 0.032), s.RGBA(255, 255, 255, 0.04))
	colorRowActiveBg    = s.LightDark(s.RGBA(15, 23, 42, 0.065), s.RGBA(255, 255, 255, 0.088))
	colorKeycapBg       = s.LightDark(s.RGBA(15, 23, 42, 0.045), s.RGBA(255, 255, 255, 0.07))
	colorKeycapBorder   = s.LightDark(s.RGBA(15, 23, 42, 0.10), s.RGBA(255, 255, 255, 0.11))
	colorKeycapActiveBg = s.LightDark(s.RGBA(59, 99, 245, 0.12), s.RGBA(91, 127, 255, 0.22))
	colorTextSubtle     = s.LightDark(s.Hex("#8B92A0"), s.Hex("#697080"))

	// Multi-layer popover elevation shadow for Action Panel (⌘K) & Lightbox
	popoverShadows = []s.BoxShadow{
		{Y: 2, Blur: 6, Color: s.RGBA(0, 0, 0, 0.14)},
		{Y: 14, Blur: 34, Color: s.RGBA(0, 0, 0, 0.34)},
	}

	// Exported semantic color aliases for view modules and visual tests.
	ColorFocusBlue     = colorFocusBlue
	ColorReceiptPurple = colorReceiptPurple
	ColorDustyDot      = colorDustyDot
	ColorDanger        = colorDanger
	ColorHairline      = colorHairline
)

// MyBoxLightTheme returns the Tinycast/Raycast-inspired crisp cool alabaster light theme.
func MyBoxLightTheme() *ui.Theme {
	t := ui.LightTheme()
	t.Dark = false
	t.Radius = 8
	t.FontSize = 13

	t.Background = s.Hex("#FAFAFC")
	t.Surface = s.Hex("#FFFFFF")
	t.SurfaceHover = s.Hex("#F1F3F7")
	t.SurfacePressed = s.Hex("#E6E9F0")
	t.Border = s.Hex("#E3E6EE")
	t.BorderStrong = s.Hex("#CBD1DE")

	t.Text = s.Hex("#111318")
	t.TextMuted = s.Hex("#666D7A")

	t.Accent = s.Hex("#3B63F5")
	t.AccentHover = s.Hex("#2D52DF")
	t.AccentPressed = s.Hex("#2243C7")
	t.AccentText = s.Hex("#FFFFFF")

	t.Danger = s.Hex("#DC2626")
	t.Warning = s.Hex("#D97706")
	t.Success = s.Hex("#15803D")

	t.Selection = s.RGBA(59, 99, 245, 0.16)
	t.Focus = s.Hex("#3B63F5")
	t.Scrollbar = s.RGBA(15, 23, 42, 0.18)
	t.Inverse = s.Hex("#111318")
	t.InverseText = s.Hex("#FAFAFC")
	return t
}

// MyBoxDarkTheme returns the Raycast-inspired deep cool obsidian dark theme.
func MyBoxDarkTheme() *ui.Theme {
	t := ui.DarkTheme()
	t.Dark = true
	t.Radius = 8
	t.FontSize = 13

	t.Background = s.Hex("#0F1115")
	t.Surface = s.Hex("#161920")
	t.SurfaceHover = s.Hex("#1E222B")
	t.SurfacePressed = s.Hex("#262B36")
	t.Border = s.Hex("#232731")
	t.BorderStrong = s.Hex("#343A48")

	t.Text = s.Hex("#F4F5F8")
	t.TextMuted = s.Hex("#8B919E")

	t.Accent = s.Hex("#5B7FFF")
	t.AccentHover = s.Hex("#7090FF")
	t.AccentPressed = s.Hex("#476CEB")
	t.AccentText = s.Hex("#FFFFFF")

	t.Danger = s.Hex("#F87171")
	t.Warning = s.Hex("#FBBF24")
	t.Success = s.Hex("#34D399")

	t.Selection = s.RGBA(91, 127, 255, 0.24)
	t.Focus = s.Hex("#5B7FFF")
	t.Scrollbar = s.RGBA(255, 255, 255, 0.18)
	t.Inverse = s.Hex("#F4F5F8")
	t.InverseText = s.Hex("#0F1115")
	return t
}
