package nativeui

import (
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// Pre-parsed GPU-cached Lucide vector SVGs (rendered via MyGo's native glyph/mask atlas at 0 runtime allocations).
var (
	svgSearch = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><circle cx="11" cy="11" r="7.5"/><path d="m20.5 20.5-4.1-4.1"/></svg>`))

	svgArrowLeft = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>`))

	svgPin = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M12 17v5"/><path d="M9 10.76a2 2 0 0 1-1.11 1.79l-1.78.9A2 2 0 0 0 5 15.24V16a1 1 0 0 0 1 1h12a1 1 0 0 0 1-1v-.76a2 2 0 0 0-1.11-1.79l-1.78-.9A2 2 0 0 1 15 10.76V7a1 1 0 0 1 1-1 1 1 0 0 0 1-1V4a1 1 0 0 0-1-1H8a1 1 0 0 0-1 1v1a1 1 0 0 0 1 1 1 1 0 0 1 1 1z"/></svg>`))

	svgX = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M18 6 6 18"/><path d="m6 6 12 12"/></svg>`))

	svgSparkles = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="m12 3-1.9 5.8a2 2 0 0 1-1.3 1.3L3 12l5.8 1.9a2 2 0 0 1 1.3 1.3L12 21l1.9-5.8a2 2 0 0 1 1.3-1.3L21 12l-5.8-1.9a2 2 0 0 1-1.3-1.3Z"/></svg>`))

	svgLatchBrand = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="5.5" width="20" height="13" rx="6.5"/><circle cx="15.5" cy="12" r="3.6"/><line x1="15.5" y1="10.4" x2="15.5" y2="13.6"/><circle cx="8" cy="12" r="1.1" fill="currentColor" stroke="none"/></svg>`))

	svgAppGrid = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><rect width="7" height="7" x="3" y="3" rx="1.5"/><rect width="7" height="7" x="14" y="3" rx="1.5"/><rect width="7" height="7" x="14" y="14" rx="1.5"/><rect width="7" height="7" x="3" y="14" rx="1.5"/></svg>`))

	svgFolder = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/></svg>`))

	svgFolderOpen = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="m6 14 1.5-2.9A2 2 0 0 1 9.24 10H20a2 2 0 0 1 1.94 2.5l-1.54 6a2 2 0 0 1-1.95 1.5H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h3.9a2 2 0 0 1 1.69.9l.81 1.2a2 2 0 0 0 1.67.9H18a2 2 0 0 1 2 2v2"/></svg>`))

	svgFile = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/></svg>`))

	svgFileText = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M10 9H8"/><path d="M16 13H8"/><path d="M16 17H8"/></svg>`))

	svgFileCode = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="m10 13-2 2 2 2"/><path d="m14 17 2-2-2-2"/></svg>`))

	svgFileImage = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><rect width="18" height="18" x="3" y="3" rx="2"/><circle cx="9" cy="9" r="2"/><path d="m21 15-3.1-3.1a2 2 0 0 0-2.8 0L6 21"/></svg>`))

	svgFileArchive = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><rect width="20" height="5" x="2" y="3" rx="1"/><path d="M4 8v11a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8"/><path d="M10 12h4"/></svg>`))

	svgLayers = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="m12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z"/><path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65"/><path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65"/></svg>`))

	svgCircle = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/></svg>`))

	svgCheckCircle = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.95" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="m8.5 12.5 2.3 2.3 4.8-5"/></svg>`))

	svgBookmark = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="m19 21-7-4-7 4V5a2 2 0 0 1 2-2h10a2 2 0 0 1 2 2v16z"/></svg>`))

	svgPuzzle = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M19.439 7.85c-.049.322.059.648.289.878l1.568 1.568c.47.47.706 1.087.706 1.704s-.235 1.233-.706 1.704l-1.611 1.611a.98.98 0 0 1-.837.276c-.47-.07-.802-.48-.968-.925a2.501 2.501 0 1 0-3.214 3.214c.446.166.855.497.925.968a.979.979 0 0 1-.276.837l-1.61 1.61a2.404 2.404 0 0 1-1.705.707 2.402 2.402 0 0 1-1.704-.706l-1.568-1.568a1.026 1.026 0 0 0-.877-.29c-.493.074-.84.504-1.02.968a2.5 2.5 0 1 1-3.237-3.237c.464-.18.894-.527.967-1.02a1.026 1.026 0 0 0-.289-.877l-1.568-1.568A2.402 2.402 0 0 1 1.998 12c0-.617.236-1.234.706-1.704L4.23 8.77c.24-.24.581-.353.917-.303.515.077.877.528 1.073 1.01a2.5 2.5 0 1 0 3.259-3.259c-.482-.196-.933-.558-1.01-1.073-.05-.336.062-.676.303-.917l1.525-1.525A2.402 2.402 0 0 1 12 1.998c.617 0 1.234.236 1.704.706l1.568 1.568c.23.23.556.338.877.29.493-.074.84-.504 1.02-.968a2.5 2.5 0 1 1 3.237 3.237c-.464.18-.894.527-.967 1.02Z"/></svg>`))

	svgSliders = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><line x1="4" x2="4" y1="21" y2="14"/><line x1="4" x2="4" y1="10" y2="3"/><line x1="12" x2="12" y1="21" y2="12"/><line x1="12" x2="12" y1="8" y2="3"/><line x1="20" x2="20" y1="21" y2="16"/><line x1="20" x2="20" y1="12" y2="3"/><line x1="2" x2="6" y1="14" y2="14"/><line x1="10" x2="14" y1="8" y2="8"/><line x1="18" x2="22" y1="16" y2="16"/></svg>`))

	svgRefresh = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/><path d="M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16"/><path d="M8 16H3v5"/></svg>`))

	svgMusic = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/></svg>`))

	svgStickyNote = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M16 3H5a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2V8Z"/><path d="M15 3v4a2 2 0 0 0 2 2h4"/></svg>`))

	svgBraces = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M8 3H7a2 2 0 0 0-2 2v5a2 2 0 0 1-2 2 2 2 0 0 1 2 2v5c0 1.1.9 2 2 2h1"/><path d="M16 21h1a2 2 0 0 0 2-2v-5c0-1.1.9-2 2-2a2 2 0 0 1-2-2V5a2 2 0 0 0-2-2h-1"/></svg>`))

	svgGlobe = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="10"/><path d="M12 2a14.5 14.5 0 0 0 0 20 14.5 14.5 0 0 0 0-20"/><path d="M2 12h20"/></svg>`))

	svgClipboard = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><rect width="8" height="4" x="8" y="2" rx="1" ry="1"/><path d="M16 4h2a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2h2"/></svg>`))

	svgExternalLink = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/></svg>`))

	svgCopy = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><rect width="14" height="14" x="8" y="8" rx="2" ry="2"/><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/></svg>`))

	svgTrash = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><path d="M3 6h18"/><path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/><path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/></svg>`))

	svgPlus = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M5 12h14"/><path d="M12 5v14"/></svg>`))

	svgPlay = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polygon points="6 3 20 12 6 21 6 3"/></svg>`))

	svgPause = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect width="4" height="16" x="6" y="4" rx="1"/><rect width="4" height="16" x="14" y="4" rx="1"/></svg>`))

	svgSkipBack = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polygon points="19 20 9 12 19 4 19 20"/><line x1="5" x2="5" y1="19" y2="5"/></svg>`))

	svgSkipForward = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polygon points="5 4 15 12 5 20 5 4"/><line x1="19" x2="19" y1="5" y2="19"/></svg>`))

	svgVolume = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><polygon points="11 5 6 9 2 9 2 15 6 15 11 19 11 5"/><path d="M15.54 8.46a5 5 0 0 1 0 7.07"/></svg>`))

	svgVolumeMute = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round"><polygon points="11 5 6 9 2 9 2 15 6 15 11 19 11 5"/><line x1="22" x2="16" y1="9" y2="15"/><line x1="16" x2="22" y1="9" y2="15"/></svg>`))
)

// VectorIcon renders a crisp pre-parsed SVG icon sized to size DIPs and tinted with col.
func VectorIcon(svg *ui.SVG, size float32, col s.Color) ui.Element {
	return ui.Icon(svg).Style(
		s.FontSize(size),
		s.Width(s.Px(size)),
		s.Height(s.Px(size)),
		s.TextColor(col),
		s.Shrink(0),
	)
}

func resolveToneColors(tone string) (bg, fg s.Color) {
	switch strings.ToLower(strings.TrimSpace(tone)) {
	case "blue", "accent", "primary":
		return colorFocusSoftBg, colorFocusBlue
	case "purple", "violet", "receipt":
		return colorReceiptSoftBg, colorReceiptPurple
	case "rose", "pink":
		return colorRoseSoftBg, colorRose
	case "green", "emerald", "success":
		return colorSuccessSoftBg, colorSuccess
	case "amber", "warning":
		return colorAmberSoftBg, colorAmber
	case "cyan", "sky":
		return colorCyanSoftBg, colorCyan
	case "danger", "red":
		return colorDangerSoftBg, colorDanger
	default:
		return colorNeutralSoftBg, s.Palette.TextMuted
	}
}

// TintedIconTile renders a Raycast/Tinycast-style rounded icon badge holding a vector icon.
func TintedIconTile(svg *ui.SVG, boxSize, radius, iconSize float32, tone string) ui.Element {
	bg, fg := resolveToneColors(tone)
	return ui.Row().Style(
		s.Width(s.Px(boxSize)),
		s.Height(s.Px(boxSize)),
		s.Radius(radius),
		s.Background(bg),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Shrink(0),
	).Children(func() {
		VectorIcon(svg, iconSize, fg)
	})
}

// SlashCmdIconTile maps each "/" module shortcut to its semantic Raycast-style vector icon tile.
func SlashCmdIconTile(cmdID string) ui.Element {
	switch strings.ToLower(strings.TrimSpace(cmdID)) {
	case "apps", "/yy":
		return TintedIconTile(svgAppGrid, 24, 6, 14, "blue")
	case "files", "/wj":
		return TintedIconTile(svgFolder, 24, 6, 14, "cyan")
	case "vault", "/gd":
		return TintedIconTile(svgLayers, 24, 6, 14, "purple")
	case "todo", "/db":
		return TintedIconTile(svgCheckCircle, 24, 6, 14, "green")
	case "favorites", "/sc":
		return TintedIconTile(svgBookmark, 24, 6, 14, "amber")
	case "plugins", "/cj":
		return TintedIconTile(svgPuzzle, 24, 6, 14, "rose")
	case "update", "/gx":
		return TintedIconTile(svgSparkles, 24, 6, 14, "blue")
	case "settings", "/sz":
		return TintedIconTile(svgSliders, 24, 6, 14, "neutral")
	default:
		return TintedIconTile(svgSparkles, 24, 6, 14, "blue")
	}
}

// ModuleTabIcon returns the leading vector icon for the active Super Input module scope chip.
func ModuleTabIcon(tab string, runningPlugin bool) *ui.SVG {
	if runningPlugin {
		return svgPuzzle
	}
	switch tab {
	case TabFiles:
		return svgFolder
	case TabVault:
		return svgLayers
	case TabTodo:
		return svgCheckCircle
	case TabFavorites:
		return svgBookmark
	case TabPlugins:
		return svgPuzzle
	case TabSettings:
		return svgSliders
	default:
		return svgSearch
	}
}

// FileKindIconTile renders a semantic file/folder vector icon tile for file search and vault rows.
func FileKindIconTile(kind, ext string, isDir bool, boxSize float32) ui.Element {
	iconSz := boxSize * 0.56
	rad := float32(6)
	if isDir || kind == "dir" {
		return TintedIconTile(svgFolder, boxSize, rad, iconSz, "cyan")
	}
	cleanExt := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	switch {
	case kind == "code" || cleanExt == "go" || cleanExt == "ts" || cleanExt == "js" || cleanExt == "json" || cleanExt == "py" || cleanExt == "sh" || cleanExt == "env":
		return TintedIconTile(svgFileCode, boxSize, rad, iconSz, "green")
	case kind == "image" || cleanExt == "png" || cleanExt == "jpg" || cleanExt == "jpeg" || cleanExt == "webp" || cleanExt == "svg":
		return TintedIconTile(svgFileImage, boxSize, rad, iconSz, "purple")
	case kind == "archive" || cleanExt == "zip" || cleanExt == "tar" || cleanExt == "gz" || cleanExt == "dmg":
		return TintedIconTile(svgFileArchive, boxSize, rad, iconSz, "amber")
	case kind == "media" || cleanExt == "mp3" || cleanExt == "flac" || cleanExt == "wav" || cleanExt == "m4a":
		return TintedIconTile(svgMusic, boxSize, rad, iconSz, "rose")
	case kind == "doc" || cleanExt == "pdf" || cleanExt == "doc" || cleanExt == "docx" || cleanExt == "md" || cleanExt == "txt" || cleanExt == "xlsx" || cleanExt == "pptx":
		if cleanExt == "pdf" {
			return TintedIconTile(svgFileText, boxSize, rad, iconSz, "rose")
		}
		return TintedIconTile(svgFileText, boxSize, rad, iconSz, "blue")
	default:
		return TintedIconTile(svgFile, boxSize, rad, iconSz, "neutral")
	}
}

// PluginIconTile renders a tailored vector icon tile for built-in and third-party plugins.
func PluginIconTile(idOrName string, enabled bool, boxSize float32) ui.Element {
	iconSz := boxSize * 0.56
	rad := float32(7)
	lower := strings.ToLower(strings.TrimSpace(idOrName))
	if !enabled {
		return TintedIconTile(svgPuzzle, boxSize, rad, iconSz, "neutral")
	}
	switch {
	case strings.Contains(lower, "bili") || strings.Contains(lower, "music") || strings.Contains(lower, "音乐"):
		return TintedIconTile(svgMusic, boxSize, rad, iconSz, "rose")
	case strings.Contains(lower, "note") || strings.Contains(lower, "便签") || strings.Contains(lower, "速记"):
		return TintedIconTile(svgStickyNote, boxSize, rad, iconSz, "amber")
	case strings.Contains(lower, "json") || strings.Contains(lower, "fmt"):
		return TintedIconTile(svgBraces, boxSize, rad, iconSz, "purple")
	default:
		return TintedIconTile(svgPuzzle, boxSize, rad, iconSz, "blue")
	}
}

// ActionVectorIcon chooses a semantic vector icon for an Action Panel command row.
func ActionVectorIcon(act ActionItem) ui.Element {
	if act.Danger {
		return VectorIcon(svgTrash, 14, colorDanger)
	}
	id := strings.ToLower(act.ID)
	switch {
	case strings.Contains(id, "reveal"):
		return VectorIcon(svgFolderOpen, 14, s.Palette.TextMuted)
	case strings.Contains(id, "copy"):
		return VectorIcon(svgCopy, 14, s.Palette.TextMuted)
	case strings.Contains(id, "archive") || strings.Contains(id, "vault") || strings.Contains(id, "switch"):
		return VectorIcon(svgLayers, 14, s.Palette.TextMuted)
	case strings.Contains(id, "todo") || strings.Contains(id, "toggle"):
		return VectorIcon(svgCheckCircle, 14, s.Palette.TextMuted)
	case strings.Contains(id, "reload") || strings.Contains(id, "enable") || strings.Contains(id, "disable"):
		return VectorIcon(svgRefresh, 14, s.Palette.TextMuted)
	case strings.Contains(id, "attach") || strings.Contains(id, "new"):
		return VectorIcon(svgPlus, 14, s.Palette.TextMuted)
	case strings.Contains(id, "plugin"):
		return VectorIcon(svgPuzzle, 14, s.Palette.TextMuted)
	default:
		return VectorIcon(svgExternalLink, 14, s.Palette.TextMuted)
	}
}

// CleanTextInput constructs a borderless Raycast-style single-line input wrapped in a subtle container
// with zero browser-style bright blue focus box border.
func CleanTextInput(sig *ui.Signal[string], placeholder string) *ui.TextInputElement {
	inp := ui.TextInputBase(sig).Placeholder(placeholder)
	inp.Style(
		s.Padding(7, 10),
		s.MinHeight(s.Px(30)),
		s.Radius(7),
		s.Background(colorInputSurface),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
		s.Focused(s.BorderColor(s.Palette.BorderStrong)),
		s.FontSize(13),
		s.TextColor(s.Palette.Text),
	)
	return inp
}
