package nativeui

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Restrained dual-theme semantic colors resolved at paint time without extra reactive bindings.
var (
	colorFocusBlue     = s.LightDark(s.Hex("#2563EB"), s.Hex("#3B7AF5"))
	colorReceiptPurple = s.LightDark(s.Hex("#6D28D9"), s.Hex("#A78BFA"))
	colorDustyDot      = s.LightDark(s.Hex("#D97706"), s.Hex("#F59E0B"))
	colorDanger        = s.LightDark(s.Hex("#DC2626"), s.Hex("#F87171"))
	colorHairline      = s.LightDark(s.RGBA(23, 22, 20, 0.08), s.RGBA(243, 242, 238, 0.08))

	colorSuccess        = s.LightDark(s.Hex("#15803D"), s.Hex("#4ADE80"))
	colorFocusSoftBg    = s.LightDark(s.RGBA(37, 99, 235, 0.10), s.RGBA(59, 122, 245, 0.18))
	colorReceiptSoftBg  = s.LightDark(s.RGBA(109, 40, 217, 0.10), s.RGBA(167, 139, 250, 0.16))
	colorDangerSoftBg   = s.LightDark(s.RGBA(220, 38, 38, 0.10), s.RGBA(248, 113, 113, 0.16))
	colorSuccessSoftBg  = s.LightDark(s.RGBA(21, 128, 61, 0.10), s.RGBA(74, 222, 128, 0.15))
	colorNeutralSoftBg  = s.LightDark(s.RGBA(23, 22, 20, 0.06), s.RGBA(243, 242, 238, 0.08))
	colorRowHoverBg     = s.LightDark(s.RGBA(23, 22, 20, 0.035), s.RGBA(243, 242, 238, 0.045))
	colorRowActiveBg    = s.LightDark(s.Hex("#ECEAE4"), s.Hex("#262623"))
	colorKeycapBg       = s.LightDark(s.RGBA(23, 22, 20, 0.06), s.RGBA(243, 242, 238, 0.08))
	colorKeycapActiveBg = s.LightDark(s.RGBA(37, 99, 235, 0.13), s.RGBA(59, 122, 245, 0.24))

	// Exported semantic color aliases for view modules and visual tests.
	ColorFocusBlue     = colorFocusBlue
	ColorReceiptPurple = colorReceiptPurple
	ColorDustyDot      = colorDustyDot
	ColorDanger        = colorDanger
	ColorHairline      = colorHairline
)

// MyBoxLightTheme returns the warm, high-contrast light theme with crisp pure-white primary button text.
func MyBoxLightTheme() *ui.Theme {
	t := ui.LightTheme()
	t.Dark = false
	t.Radius = 8
	t.FontSize = 13

	t.Background = s.Hex("#FAF9F7")
	t.Surface = s.Hex("#F3F2EE")
	t.SurfaceHover = s.Hex("#EAE8E3")
	t.SurfacePressed = s.Hex("#E0DDD6")
	t.Border = s.Hex("#E4E2DC")
	t.BorderStrong = s.Hex("#CFCBC2")

	t.Text = s.Hex("#171614")
	t.TextMuted = s.Hex("#6E6B64")

	t.Accent = s.Hex("#2563EB")
	t.AccentHover = s.Hex("#1D4ED8")
	t.AccentPressed = s.Hex("#1E40AF")
	t.AccentText = s.Hex("#FFFFFF")

	t.Danger = s.Hex("#DC2626")
	t.Warning = s.Hex("#D97706")
	t.Success = s.Hex("#15803D")

	t.Selection = s.RGBA(37, 99, 235, 0.16)
	t.Focus = s.Hex("#2563EB")
	t.Scrollbar = s.RGBA(23, 22, 20, 0.22)
	t.Inverse = s.Hex("#1C1B19")
	t.InverseText = s.Hex("#FAF9F7")
	return t
}

// MyBoxDarkTheme returns the warm obsidian dark theme with pure-white AccentText for maximum primary button legibility.
func MyBoxDarkTheme() *ui.Theme {
	t := ui.DarkTheme()
	t.Dark = true
	t.Radius = 8
	t.FontSize = 13

	t.Background = s.Hex("#161615")
	t.Surface = s.Hex("#1F1F1D")
	t.SurfaceHover = s.Hex("#282825")
	t.SurfacePressed = s.Hex("#31312D")
	t.Border = s.Hex("#2B2A27")
	t.BorderStrong = s.Hex("#3E3D38")

	t.Text = s.Hex("#F3F2EE")
	t.TextMuted = s.Hex("#9B9890")

	t.Accent = s.Hex("#3B7AF5")
	t.AccentHover = s.Hex("#528BFF")
	t.AccentPressed = s.Hex("#2B67DC")
	t.AccentText = s.Hex("#FFFFFF")

	t.Danger = s.Hex("#EF4444")
	t.Warning = s.Hex("#F59E0B")
	t.Success = s.Hex("#22C55E")

	t.Selection = s.RGBA(59, 122, 245, 0.24)
	t.Focus = s.Hex("#3B7AF5")
	t.Scrollbar = s.RGBA(243, 242, 238, 0.22)
	t.Inverse = s.Hex("#F3F2EE")
	t.InverseText = s.Hex("#161615")
	return t
}
