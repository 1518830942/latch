package desktop

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/1518830942/latch/internal/service/apps"
	"github.com/1518830942/latch/internal/service/settings"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const (
	// PanelWidth is the default launcher window width in DIPs (Raycast/Tinycast compact 750px proportion).
	PanelWidth = 750
	// PanelHeight is the default launcher window height in DIPs (480px eliminates bottom blank void).
	PanelHeight = 480
	// PanelMinWidth is the minimum resizable width supporting compact 390px mode.
	PanelMinWidth = 390
	// PanelMinHeight is the minimum resizable launcher window height.
	PanelMinHeight = 400

	// DefaultTrayIconSize is the default template PNG dimension in pixels.
	DefaultTrayIconSize = 22
	// PanelCornerRadius is the frameless launcher window corner radius in DIPs.
	PanelCornerRadius = 14

	maxTrayIconSize = 512

	MenuIDAppHide       = "app.hide"
	MenuIDAppQuit       = "app.quit"
	MenuIDEditPaste     = "edit.paste"
	MenuIDEditSelectAll = "edit.select_all"

	TrayMenuIDToggle      = "tray.toggle"
	TrayMenuIDCheckUpdate = "tray.check_updates"
	TrayMenuIDOpenAtLogin = "tray.open_at_login"
	TrayMenuIDQuit        = "tray.quit"
)

// PanelWindow abstracts the launcher panel window so visibility, focus,
// positioning, blur/close policies, and pinning run headlessly in unit tests.
type PanelWindow interface {
	Show()
	Hide()
	Focus()
	IsVisible() bool
	IsDestroyed() bool
	Size() (width, height int)
	SetPosition(x, y int)
	SetAlwaysOnTop(v bool)
	Update(fn func())
	Destroy()
}

// ShortcutRegistrar abstracts OS-wide global hotkey registration and rollback.
type ShortcutRegistrar interface {
	Register(accelerator string, fn func()) error
	Unregister(accelerator string)
	UnregisterAll()
	IsRegistered(accelerator string) bool
}

// TrayBackend abstracts the system notification-area / menu-bar icon.
type TrayBackend interface {
	SetMenuItems(items []*mygo.MenuItem)
	SetToolTip(tip string)
	OnClick(fn func()) func()
	Destroy()
}

// ScreenProvider supplies the active display's usable work area for summoning the panel.
type ScreenProvider interface {
	ActiveWorkArea() mygo.Rectangle
}

type mygoShortcutRegistrar struct{}

func (mygoShortcutRegistrar) Register(accelerator string, fn func()) error {
	if !mygo.App.IsReady() {
		return errors.New("桌面运行环境尚未就绪，暂无法注册全局快捷键")
	}
	return mygo.GlobalShortcut.Register(accelerator, fn)
}

func (mygoShortcutRegistrar) Unregister(accelerator string) {
	if !mygo.App.IsReady() {
		return
	}
	mygo.GlobalShortcut.Unregister(accelerator)
}

func (mygoShortcutRegistrar) UnregisterAll() {
	if !mygo.App.IsReady() {
		return
	}
	mygo.GlobalShortcut.UnregisterAll()
}

func (mygoShortcutRegistrar) IsRegistered(accelerator string) bool {
	if !mygo.App.IsReady() {
		return false
	}
	return mygo.GlobalShortcut.IsRegistered(accelerator)
}

type mygoTrayAdapter struct {
	tray *mygo.Tray
}

func (a *mygoTrayAdapter) SetMenuItems(items []*mygo.MenuItem) {
	if a == nil || a.tray == nil || !mygo.App.IsReady() {
		return
	}
	a.tray.SetMenu(mygo.NewMenu(items))
}

func (a *mygoTrayAdapter) SetToolTip(tip string) {
	if a == nil || a.tray == nil || !mygo.App.IsReady() {
		return
	}
	a.tray.SetToolTip(tip)
}

func (a *mygoTrayAdapter) OnClick(fn func()) func() {
	if a == nil || a.tray == nil || !mygo.App.IsReady() {
		return func() {}
	}
	return a.tray.OnClick(fn)
}

func (a *mygoTrayAdapter) Destroy() {
	if a == nil || a.tray == nil || !mygo.App.IsReady() {
		return
	}
	a.tray.Destroy()
}

type mygoScreenProvider struct{}

func (mygoScreenProvider) ActiveWorkArea() mygo.Rectangle {
	fallback := mygo.Rectangle{X: 0, Y: 0, Width: 1920, Height: 1080}
	if !mygo.App.IsReady() {
		return fallback
	}
	pt := mygo.Screen.CursorScreenPoint()
	disp := mygo.Screen.DisplayNearestPoint(pt)
	if disp.WorkArea.Width > 0 && disp.WorkArea.Height > 0 {
		return disp.WorkArea
	}
	prim := mygo.Screen.PrimaryDisplay()
	if prim.WorkArea.Width > 0 && prim.WorkArea.Height > 0 {
		return prim.WorkArea
	}
	return fallback
}

// CalcPanelPosition centers the launcher horizontally within a display's usable work area
// and places it in the upper-third Spotlight sweet spot while clamping to display edges
// (including negative coordinates on secondary monitors).
func CalcPanelPosition(workX, workY, workW, workH, winW, winH int) (int, int) {
	if winW <= 0 {
		winW = PanelWidth
	}
	if winH <= 0 {
		winH = PanelHeight
	}

	x := workX
	if workW > winW {
		x = workX + (workW-winW)/2
		x = max(workX, min(x, workX+workW-winW))
	}

	y := workY
	if workH > winH {
		y = workY + (workH-winH)/3
		y = max(workY, min(y, workY+workH-winH))
	}

	return x, y
}

// RenderTrayIconPNG draws a crisp, anti-aliased black-on-transparent template PNG icon
// (Latch precision pill-toggle track with engaged slider knob and center indicator slit)
// purely in Go memory with zero external assets.
func RenderTrayIconPNG(size int) ([]byte, error) {
	if size == 0 {
		size = DefaultTrayIconSize
	}
	if size < 0 || size > maxTrayIconSize {
		return nil, fmt.Errorf("托盘图标尺寸无效（%d），须在 1~%d 像素之间", size, maxTrayIconSize)
	}

	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fs := float64(size)

	// Normalized horizontal pill-toggle geometry matching Latch's hardware icon motif.
	cx, cy := fs*0.5, fs*0.5
	trackHalfW := fs * 0.42
	trackHalfH := fs * 0.27
	trackR := trackHalfH
	strokeHalf := max(0.72, fs*0.048)

	// Engaged sliding latch knob on the right side of the pill track.
	knobCX := cx + fs*0.145
	knobCY := cy
	knobR := fs * 0.175

	// Vertical center indicator slit carved out of the solid knob (negative space).
	slitHalfH := fs * 0.082
	slitHalfW := max(0.58, fs*0.030)

	// Left subtle strike-pin detent dot inside the open track.
	detentCX := cx - fs*0.175
	detentCY := cy
	detentR := max(0.95, fs*0.056)

	for py := 0; py < size; py++ {
		y := float64(py) + 0.5
		for px := 0; px < size; px++ {
			x := float64(px) + 0.5

			// 1. Pill-track outline stroke.
			trackSD := math.Abs(sdRoundedBox(x-cx, y-cy, trackHalfW, trackHalfH, trackR)) - strokeHalf

			// 2. Solid right slider knob with carved vertical LED slit (CSG subtraction: max(knob, -slit)).
			knobFillSD := math.Hypot(x-knobCX, y-knobCY) - knobR
			slitSD := distToSegment(x, y, knobCX, knobCY-slitHalfH, knobCX, knobCY+slitHalfH) - slitHalfW
			knobSD := max(knobFillSD, -slitSD)

			// 3. Small left lock detent pin.
			detentSD := math.Hypot(x-detentCX, y-detentCY) - detentR

			minDist := min(trackSD, min(knobSD, detentSD))
			coverage := clamp01(0.5 - minDist)
			if coverage <= 0 {
				continue
			}
			alpha := uint8(math.Round(coverage * 255))
			if alpha > 0 {
				img.SetNRGBA(px, py, color.NRGBA{R: 0, G: 0, B: 0, A: alpha})
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sdRoundedBox(px, py, bx, by, r float64) float64 {
	qx := math.Abs(px) - bx + r
	qy := math.Abs(py) - by + r
	out := math.Hypot(max(qx, 0), max(qy, 0))
	in := min(max(qx, qy), 0)
	return out + in - r
}

func distToSegment(px, py, ax, ay, bx, by float64) float64 {
	vx, vy := bx-ax, by-ay
	wx, wy := px-ax, py-ay
	lenSq := vx*vx + vy*vy
	t := 0.0
	if lenSq > 0 {
		t = clamp01((wx*vx + wy*vy) / lenSq)
	}
	projX := ax + t*vx
	projY := ay + t*vy
	return math.Hypot(px-projX, py-projY)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// BuildAppMenuItems constructs the minimal macOS application menu template.
// It intentionally excludes global Copy (Cmd+C), Undo/Redo (Cmd+Z), Reload (Cmd+R),
// and Close (Cmd+W) roles so the native launcher panel receives those shortcuts directly
// without NSMenu interception, while keeping standard Hide, Quit, Paste, and Select All.
func BuildAppMenuItems() []*mygo.MenuItem {
	return []*mygo.MenuItem{
		{
			Label: "Latch",
			Submenu: []*mygo.MenuItem{
				{
					ID:    MenuIDAppHide,
					Label: "隐藏 Latch",
					Role:  mygo.RoleHide,
				},
				mygo.Separator(),
				{
					ID:          MenuIDAppQuit,
					Label:       "退出 Latch",
					Role:        mygo.RoleQuit,
					Accelerator: "CmdOrCtrl+Q",
				},
			},
		},
		{
			Label: "编辑",
			Submenu: []*mygo.MenuItem{
				{
					ID:          MenuIDEditPaste,
					Label:       "粘贴",
					Role:        mygo.RolePaste,
					Accelerator: "CmdOrCtrl+V",
				},
				{
					ID:          MenuIDEditSelectAll,
					Label:       "全选",
					Role:        mygo.RoleSelectAll,
					Accelerator: "CmdOrCtrl+A",
				},
			},
		},
	}
}

// BuildTrayMenuItems constructs the system tray context menu template with live shortcut
// label and bidirectional Open-at-Login checkbox state.
func BuildTrayMenuItems(
	shortcut string,
	openAtLogin bool,
	onToggle func(),
	onCheckUpdates func(),
	onToggleOpenAtLogin func(item *mygo.MenuItem, win *mygo.Window),
	onQuit func(),
) []*mygo.MenuItem {
	toggleLabel := "打开 / 隐藏 Latch"
	if sc := strings.TrimSpace(shortcut); sc != "" {
		toggleLabel = fmt.Sprintf("打开 / 隐藏 Latch (%s)", sc)
	}

	return []*mygo.MenuItem{
		{
			ID:    TrayMenuIDToggle,
			Label: toggleLabel,
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if onToggle != nil {
					onToggle()
				}
			},
		},
		mygo.Separator(),
		{
			ID:    TrayMenuIDCheckUpdate,
			Label: "检查更新…",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if onCheckUpdates != nil {
					onCheckUpdates()
				}
			},
		},
		{
			ID:      TrayMenuIDOpenAtLogin,
			Label:   "开机自动启动",
			Type:    mygo.MenuItemCheckbox,
			Checked: openAtLogin,
			Click:   onToggleOpenAtLogin,
		},
		mygo.Separator(),
		{
			ID:    TrayMenuIDQuit,
			Label: "退出 Latch",
			Click: func(*mygo.MenuItem, *mygo.Window) {
				if onQuit != nil {
					onQuit()
				}
			},
		},
	}
}

// FilterLaunchArgs removes macOS Finder process serial number (-psn_*) flags from argv.
func FilterLaunchArgs(args []string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if strings.HasPrefix(arg, "-psn_") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

// Shell coordinates the desktop host lifecycle: single-instance activation, frameless
// launcher panel show/hide/pin state machine, minimal macOS system menu, tray click &
// login-item sync, dynamic global shortcut rebind with rollback, and deadlock-free quit.
type Shell struct {
	settingsSvc *settings.Service
	appsSvc     *apps.Service

	quitting       atomic.Bool
	stopping       atomic.Bool
	closed         atomic.Bool
	pinned         atomic.Bool
	visible        atomic.Bool
	refreshRunning atomic.Bool
	refreshWG      sync.WaitGroup

	mu             sync.RWMutex
	panel          PanelWindow
	rawWindow      *mygo.Window
	tray           TrayBackend
	trayClickOff   func()
	shortcuts      ShortcutRegistrar
	screen         ScreenProvider
	windowFactory  func() (PanelWindow, *mygo.Window)
	trayFactory    func(iconPNG []byte, items []*mygo.MenuItem, toolTip string) (TrayBackend, error)
	activeShortcut string
	appliedTheme   string
	lastTrayItems  []*mygo.MenuItem

	viewFn         func()
	onReadyHook    func()
	onShowHook     func()
	onHideHook     func()
	onFileDrop     func(paths []string)
	onCheckUpdates func()
}

// NewShell constructs a thread-safe desktop Shell and binds settingsSvc's shortcut handler.
func NewShell(settingsSvc *settings.Service, appsSvc *apps.Service, viewFn func()) *Shell {
	cfg := settings.DefaultConfig()
	if settingsSvc != nil {
		cfg = settingsSvc.CurrentConfig()
	}

	s := &Shell{
		settingsSvc:    settingsSvc,
		appsSvc:        appsSvc,
		shortcuts:      mygoShortcutRegistrar{},
		screen:         mygoScreenProvider{},
		activeShortcut: strings.TrimSpace(cfg.Shortcut),
		appliedTheme:   normalizeThemeName(cfg.Theme),
		viewFn:         viewFn,
	}
	s.windowFactory = s.defaultWindowFactory
	s.trayFactory = s.defaultTrayFactory

	if settingsSvc != nil {
		// Inside preference mutation methods, the service mutex is already held;
		// pass syncStatus=false so applyLocked updates ShortcutStatus atomically without lock re-entrancy.
		settingsSvc.SetShortcutHandler(func(oldShortcut, newShortcut string) error {
			return s.rebindShortcutCore(oldShortcut, newShortcut, false)
		})
	}
	return s
}

// SetView updates the Native UI root view function rendered inside the launcher panel.
func (s *Shell) SetView(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.viewFn = fn
	s.mu.Unlock()
}

// SetOnReadyHook registers a callback invoked once the desktop host is initialized.
func (s *Shell) SetOnReadyHook(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onReadyHook = fn
	s.mu.Unlock()
}

// SetOnShowHook registers a callback invoked each time the panel is summoned
// (used for auto-reset-to-home timeout checks and lightweight clipboard hints).
func (s *Shell) SetOnShowHook(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onShowHook = fn
	s.mu.Unlock()
}

// SetOnHideHook registers a callback invoked when the panel transitions to hidden
// (used to record the blur/hide timestamp).
func (s *Shell) SetOnHideHook(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onHideHook = fn
	s.mu.Unlock()
}

// SetOnFileDrop registers a callback receiving dropped local file or folder paths.
func (s *Shell) SetOnFileDrop(fn func(paths []string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onFileDrop = fn
	s.mu.Unlock()
}

// SetOnCheckUpdates registers a callback triggered from the tray's "检查更新…" action.
func (s *Shell) SetOnCheckUpdates(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onCheckUpdates = fn
	s.mu.Unlock()
}

// SetPanelWindow injects a PanelWindow implementation (used by headless unit tests).
func (s *Shell) SetPanelWindow(w PanelWindow) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.panel = w
	if mw, ok := w.(*mygo.Window); ok {
		s.rawWindow = mw
	} else {
		s.rawWindow = nil
	}
	isVis := w != nil && !w.IsDestroyed() && w.IsVisible()
	s.visible.Store(isVis)
	s.mu.Unlock()
}

// SetShortcutRegistrar replaces the global hotkey backend (nil restores MyGo default).
func (s *Shell) SetShortcutRegistrar(reg ShortcutRegistrar) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if reg == nil {
		s.shortcuts = mygoShortcutRegistrar{}
	} else {
		s.shortcuts = reg
	}
	s.mu.Unlock()
}

// SetTrayBackend attaches a TrayBackend, binds left-click Toggle, and syncs its menu.
func (s *Shell) SetTrayBackend(tray TrayBackend) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.trayClickOff != nil {
		off := s.trayClickOff
		s.trayClickOff = nil
		off()
	}
	s.tray = tray
	if tray != nil {
		s.trayClickOff = tray.OnClick(s.Toggle)
	}
	s.mu.Unlock()

	if tray != nil {
		s.RefreshTrayMenu()
	}
}

// SetScreenProvider replaces the display work-area query provider (nil restores MyGo default).
func (s *Shell) SetScreenProvider(sp ScreenProvider) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if sp == nil {
		s.screen = mygoScreenProvider{}
	} else {
		s.screen = sp
	}
	s.mu.Unlock()
}

// Window returns the underlying *mygo.Window when running with a native MyGo window.
func (s *Shell) Window() *mygo.Window {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	w := s.rawWindow
	s.mu.RUnlock()
	return w
}

// Panel returns the active PanelWindow abstraction.
func (s *Shell) Panel() PanelWindow {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	p := s.panel
	s.mu.RUnlock()
	return p
}

// Update schedules fn on the panel window's UI thread when a live panel exists.
func (s *Shell) Update(fn func()) {
	if s == nil || fn == nil || s.quitting.Load() || s.stopping.Load() || s.closed.Load() {
		return
	}
	s.mu.RLock()
	p := s.panel
	s.mu.RUnlock()
	if p != nil && !p.IsDestroyed() {
		p.Update(fn)
	}
}

// Pinned reports whether the launcher panel is currently pinned above other windows
// (suppressing auto-hide on focus loss).
func (s *Shell) Pinned() bool {
	if s == nil {
		return false
	}
	return s.pinned.Load()
}

// SetPinned toggles panel pin-on-top mode.
func (s *Shell) SetPinned(pinned bool) {
	if s == nil {
		return
	}
	s.pinned.Store(pinned)
	s.mu.RLock()
	p := s.panel
	s.mu.RUnlock()
	if pinned && p != nil && !p.IsDestroyed() {
		p.SetAlwaysOnTop(true)
	}
}

// TogglePinned flips the current pin state and returns the new value.
func (s *Shell) TogglePinned() bool {
	if s == nil {
		return false
	}
	next := !s.pinned.Load()
	s.SetPinned(next)
	return next
}

// IsVisible reports whether the main launcher panel is currently visible.
func (s *Shell) IsVisible() bool {
	if s == nil {
		return false
	}
	return s.visible.Load()
}

// IsQuitting reports whether the application has entered its quit/shutdown sequence.
func (s *Shell) IsQuitting() bool {
	if s == nil {
		return false
	}
	return s.quitting.Load() || s.stopping.Load() || s.closed.Load()
}

// ActiveShortcut returns the currently active global shortcut string.
func (s *Shell) ActiveShortcut() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	sc := s.activeShortcut
	s.mu.RUnlock()
	return sc
}

// AppliedTheme returns the most recently applied theme source ("system", "light", or "dark").
func (s *Shell) AppliedTheme() string {
	if s == nil {
		return settings.DefaultTheme
	}
	s.mu.RLock()
	th := s.appliedTheme
	s.mu.RUnlock()
	return th
}

// ApplyTheme synchronizes MyGo's native appearance override with user settings.
func (s *Shell) ApplyTheme(theme string) {
	if s == nil {
		return
	}
	norm := normalizeThemeName(theme)
	s.mu.Lock()
	s.appliedTheme = norm
	s.mu.Unlock()

	if !mygo.App.IsReady() {
		return
	}
	switch norm {
	case settings.ThemeLight:
		mygo.Theme.SetSource(mygo.ThemeLight)
	case settings.ThemeDark:
		mygo.Theme.SetSource(mygo.ThemeDark)
	default:
		mygo.Theme.SetSource(mygo.ThemeSystem)
	}
}

func normalizeThemeName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case settings.ThemeLight:
		return settings.ThemeLight
	case settings.ThemeDark:
		return settings.ThemeDark
	default:
		return settings.ThemeSystem
	}
}

// Show positions (when hidden), reveals, and focuses the launcher panel, dispatches
// the OnShow hook, and triggers a deduplicated background apps refresh.
func (s *Shell) Show() {
	if s == nil || s.IsQuitting() {
		return
	}

	s.mu.Lock()
	if s.IsQuitting() {
		s.mu.Unlock()
		return
	}
	p := s.panel
	sp := s.screen
	showHook := s.onShowHook
	wasVisible := s.visible.Load()
	s.visible.Store(true)
	s.mu.Unlock()

	if p != nil && !p.IsDestroyed() {
		if !wasVisible && sp != nil {
			work := sp.ActiveWorkArea()
			winW, winH := p.Size()
			x, y := CalcPanelPosition(work.X, work.Y, work.Width, work.Height, winW, winH)
			p.SetPosition(x, y)
		}
		p.SetAlwaysOnTop(true)
		p.Show()
		p.Focus()
	}

	if showHook != nil {
		showHook()
	}

	s.triggerAsyncAppsRefresh()
}

// Hide conceals the launcher panel and notifies OnHideHook once per visible->hidden transition.
func (s *Shell) Hide() {
	if s == nil {
		return
	}

	s.mu.Lock()
	p := s.panel
	hideHook := s.onHideHook
	wasVisible := s.visible.Swap(false)
	s.mu.Unlock()

	if p != nil && !p.IsDestroyed() {
		p.Hide()
	}

	if wasVisible && hideHook != nil {
		hideHook()
	}
}

// Toggle hides the launcher panel when visible or summons it when hidden.
func (s *Shell) Toggle() {
	if s == nil || s.IsQuitting() {
		return
	}
	if s.IsVisible() {
		s.Hide()
		return
	}
	s.Show()
}

// HandleBlur implements focus-loss auto-hide governed by Pinned and Config.HideOnBlur.
func (s *Shell) HandleBlur() {
	if s == nil || s.IsQuitting() {
		return
	}
	if s.Pinned() {
		return
	}
	if !s.currentConfig().HideOnBlur {
		return
	}
	s.Hide()
}

// HandleClose intercepts window close requests during normal runtime (converting them into Hide)
// and lets the window close normally once the app has entered quitting state.
func (s *Shell) HandleClose(e *mygo.CloseEvent) {
	if s == nil {
		return
	}
	if s.IsQuitting() {
		s.visible.Store(false)
		return
	}
	if e != nil {
		e.PreventDefault()
	}
	s.Hide()
}

// HandleFileDrop cleans dropped file paths, summons the panel if hidden, and forwards
// an isolated slice copy to OnFileDrop.
func (s *Shell) HandleFileDrop(paths []string) {
	if s == nil || s.IsQuitting() || len(paths) == 0 {
		return
	}
	cleaned := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		cleaned = append(cleaned, trimmed)
	}
	if len(cleaned) == 0 {
		return
	}

	if !s.IsVisible() {
		s.Show()
	}

	s.mu.RLock()
	dropFn := s.onFileDrop
	s.mu.RUnlock()

	if dropFn != nil {
		dropFn(slices.Clone(cleaned))
	}
}

// HandleBeforeQuit marks quitting non-blockingly so window OnClose listeners allow teardown.
// Never call WaitGroup.Wait() here because this runs on the native UI main thread.
func (s *Shell) HandleBeforeQuit(_ *mygo.QuitEvent) {
	if s == nil {
		return
	}
	s.quitting.Store(true)
}

// HandleWillQuit sets non-blocking atomic shutdown flags right before the native loop exits.
// Never call WaitGroup.Wait() here because AppKit/Win32/GTK dispatch OnWillQuit on the main thread.
func (s *Shell) HandleWillQuit(_ *mygo.QuitEvent) {
	if s == nil {
		return
	}
	s.quitting.Store(true)
	s.stopping.Store(true)
}

// HandleQuitCanceled clears transient quit flags if another listener aborted quit.
func (s *Shell) HandleQuitCanceled() {
	if s == nil || s.closed.Load() {
		return
	}
	s.quitting.Store(false)
	s.stopping.Store(false)
}

// Quit initiates application shutdown safely from tray or UI commands.
func (s *Shell) Quit() {
	if s == nil {
		return
	}
	s.quitting.Store(true)
	s.stopping.Store(true)
	if mygo.App.IsReady() {
		mygo.App.Quit()
	}
}

func (s *Shell) handleCheckUpdates() {
	if s == nil || s.IsQuitting() {
		return
	}
	s.Show()
	s.mu.RLock()
	fn := s.onCheckUpdates
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *Shell) handleTrayOpenAtLoginClick(item *mygo.MenuItem, _ *mygo.Window) {
	if s == nil || s.IsQuitting() {
		return
	}
	if s.settingsSvc != nil {
		target := !s.settingsSvc.CurrentConfig().OpenAtLogin
		_ = s.settingsSvc.SetOpenAtLogin(target)
	}
	actual := s.currentConfig().OpenAtLogin
	if item != nil {
		if mygo.App.IsReady() {
			item.SetChecked(actual)
		} else {
			item.Checked = actual
		}
	}
	s.RefreshTrayMenu()
}

// RefreshTrayMenu rebuilds and applies the tray menu and tooltip from the latest settings
// so changes made in either the Settings view or the tray stay bidirectionally synchronized.
func (s *Shell) RefreshTrayMenu() {
	if s == nil {
		return
	}
	cfg := s.currentConfig()
	s.mu.RLock()
	sc := strings.TrimSpace(s.activeShortcut)
	s.mu.RUnlock()
	if sc == "" {
		sc = strings.TrimSpace(cfg.Shortcut)
	}
	s.refreshTrayMenuState(sc, cfg.OpenAtLogin)
}

func (s *Shell) refreshTrayMenuState(shortcut string, openAtLogin bool) {
	items := BuildTrayMenuItems(
		shortcut,
		openAtLogin,
		s.Toggle,
		s.handleCheckUpdates,
		s.handleTrayOpenAtLoginClick,
		s.Quit,
	)
	tip := formatTrayToolTip(shortcut)

	s.mu.Lock()
	s.lastTrayItems = items
	tray := s.tray
	s.mu.Unlock()

	if tray != nil {
		tray.SetToolTip(tip)
		tray.SetMenuItems(items)
	}
}

// TrayMenuItems returns a snapshot of the most recently built tray menu items.
func (s *Shell) TrayMenuItems() []*mygo.MenuItem {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	items := slices.Clone(s.lastTrayItems)
	s.mu.RUnlock()
	if len(items) > 0 {
		return items
	}
	cfg := s.currentConfig()
	return BuildTrayMenuItems(
		cfg.Shortcut,
		cfg.OpenAtLogin,
		s.Toggle,
		s.handleCheckUpdates,
		s.handleTrayOpenAtLoginClick,
		s.Quit,
	)
}

func formatTrayToolTip(shortcut string) string {
	if sc := strings.TrimSpace(shortcut); sc != "" {
		return fmt.Sprintf("Latch (%s)", sc)
	}
	return "Latch"
}

// RebindShortcut atomically registers newShortcut before unregistering oldShortcut,
// rolling back to oldShortcut on conflict and synchronizing settings status & tray menu.
func (s *Shell) RebindShortcut(oldShortcut, newShortcut string) error {
	return s.rebindShortcut(oldShortcut, newShortcut)
}

func (s *Shell) rebindShortcut(oldShortcut, newShortcut string) error {
	return s.rebindShortcutCore(oldShortcut, newShortcut, true)
}

func (s *Shell) rebindShortcutCore(oldShortcut, newShortcut string, syncStatus bool) error {
	if s == nil {
		return errors.New("桌面宿主尚未初始化")
	}

	oldSC := strings.TrimSpace(oldShortcut)
	newSC := strings.TrimSpace(newShortcut)
	if newSC == "" {
		return errors.New("全局快捷键不能为空")
	}

	s.mu.RLock()
	reg := s.shortcuts
	s.mu.RUnlock()
	if reg == nil {
		reg = mygoShortcutRegistrar{}
	}

	openAtLogin := s.currentConfig().OpenAtLogin

	// Fast skip when oldShortcut == newShortcut and already registered.
	if oldSC == newSC && reg.IsRegistered(newSC) {
		s.mu.Lock()
		s.activeShortcut = newSC
		s.mu.Unlock()
		if syncStatus && s.settingsSvc != nil {
			s.settingsSvc.SetShortcutStatus(newSC, true, "")
		}
		s.refreshTrayMenuState(newSC, openAtLogin)
		return nil
	}

	// Register candidate shortcut first so oldShortcut is never lost on conflict.
	if regErr := reg.Register(newSC, s.Toggle); regErr != nil {
		cnErr := fmt.Errorf("快捷键 %s 注册失败，可能已被系统或其他程序占用", humanizeShortcutForOS(newSC))
		keepOld := oldSC != "" && oldSC != newSC && reg.IsRegistered(oldSC)
		if keepOld {
			s.mu.Lock()
			s.activeShortcut = oldSC
			s.mu.Unlock()
			if syncStatus && s.settingsSvc != nil {
				s.settingsSvc.SetShortcutStatus(oldSC, true, "")
			}
			s.refreshTrayMenuState(oldSC, openAtLogin)
		} else {
			s.mu.Lock()
			if oldSC == "" || !reg.IsRegistered(oldSC) {
				s.activeShortcut = ""
			}
			s.mu.Unlock()
			if syncStatus && s.settingsSvc != nil {
				s.settingsSvc.SetShortcutStatus(newSC, false, cnErr.Error())
			}
			fallbackLabel := oldSC
			if fallbackLabel == "" {
				fallbackLabel = newSC
			}
			s.refreshTrayMenuState(fallbackLabel, openAtLogin)
		}
		return cnErr
	}

	// New shortcut succeeded; now safely release oldShortcut.
	if oldSC != "" && !strings.EqualFold(oldSC, newSC) {
		reg.Unregister(oldSC)
	}

	s.mu.Lock()
	s.activeShortcut = newSC
	s.mu.Unlock()

	if syncStatus && s.settingsSvc != nil {
		s.settingsSvc.SetShortcutStatus(newSC, true, "")
	}
	s.refreshTrayMenuState(newSC, openAtLogin)
	return nil
}

func (s *Shell) currentConfig() settings.Config {
	if s != nil && s.settingsSvc != nil {
		return s.settingsSvc.CurrentConfig()
	}
	return settings.DefaultConfig()
}

func (s *Shell) triggerAsyncAppsRefresh() {
	if s == nil || s.appsSvc == nil || s.IsQuitting() {
		return
	}
	if !s.refreshRunning.CompareAndSwap(false, true) {
		return
	}

	// Hold RLock across closed check + refreshWG.Add(1) so Close() setting closed=true
	// under write Lock before refreshWG.Wait() can never trigger a WaitGroup Add/Wait race.
	s.mu.RLock()
	if s.IsQuitting() {
		s.mu.RUnlock()
		s.refreshRunning.Store(false)
		return
	}
	s.refreshWG.Add(1)
	s.mu.RUnlock()

	go func() {
		defer s.refreshWG.Done()
		defer s.refreshRunning.Store(false)
		if s.IsQuitting() {
			return
		}
		_ = s.appsSvc.Refresh()
	}()
}

func (s *Shell) renderView() {
	s.mu.RLock()
	fn := s.viewFn
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *Shell) buildWindowOptions() mygo.WindowOptions {
	s.mu.RLock()
	sp := s.screen
	s.mu.RUnlock()
	if sp == nil {
		sp = mygoScreenProvider{}
	}
	work := sp.ActiveWorkArea()
	x, y := CalcPanelPosition(work.X, work.Y, work.Width, work.Height, PanelWidth, PanelHeight)

	return mygo.WindowOptions{
		Title:           "Latch",
		Width:           PanelWidth,
		Height:          PanelHeight,
		MinWidth:        PanelMinWidth,
		MinHeight:       PanelMinHeight,
		Position:        &mygo.Point{X: x, Y: y},
		Hidden:          true,
		Frameless:       true,
		Transparent:     true,
		Vibrancy:        mygo.VibrancyGlass,
		Panel:           true,
		AlwaysOnTop:     true,
		SkipTaskbar:     true,
		CornerRadius:    PanelCornerRadius,
		BackgroundColor: "light-dark(#fafafc, #0f1115)",
		Content:         ui.View(s.renderView),
	}
}

func (s *Shell) defaultWindowFactory() (PanelWindow, *mygo.Window) {
	if !mygo.App.IsReady() {
		return nil, nil
	}
	win := mygo.NewWindow(s.buildWindowOptions())
	win.OnBlur(s.HandleBlur)
	win.OnClose(s.HandleClose)
	win.OnFileDrop(func(e *mygo.FileDropEvent) {
		if e != nil {
			s.HandleFileDrop(e.Paths)
		}
	})
	return win, win
}

func (s *Shell) defaultTrayFactory(iconPNG []byte, items []*mygo.MenuItem, toolTip string) (TrayBackend, error) {
	if !mygo.App.IsReady() {
		return nil, errors.New("桌面运行环境尚未就绪")
	}
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID:             "latch-main-tray",
		Icon:           iconPNG,
		IconIsTemplate: true,
		ToolTip:        toolTip,
		Menu:           mygo.NewMenu(items),
	})
	if err != nil {
		return nil, err
	}
	return &mygoTrayAdapter{tray: tray}, nil
}

func (s *Shell) ready() {
	if s == nil || s.IsQuitting() {
		return
	}

	if mygo.App.IsReady() {
		if runtime.GOOS == "darwin" {
			mygo.App.SetMenu(mygo.NewMenu(BuildAppMenuItems()))
		} else {
			mygo.App.SetMenu(nil)
		}
	}

	cfg := s.currentConfig()
	s.ApplyTheme(cfg.Theme)

	s.mu.RLock()
	winFactory := s.windowFactory
	trayFactory := s.trayFactory
	s.mu.RUnlock()

	if winFactory != nil {
		panel, raw := winFactory()
		if panel != nil {
			s.mu.Lock()
			s.panel = panel
			s.rawWindow = raw
			s.visible.Store(!panel.IsDestroyed() && panel.IsVisible())
			s.mu.Unlock()
		}
	}

	iconPNG, iconErr := RenderTrayIconPNG(DefaultTrayIconSize)
	if iconErr == nil && trayFactory != nil {
		initItems := BuildTrayMenuItems(
			cfg.Shortcut,
			cfg.OpenAtLogin,
			s.Toggle,
			s.handleCheckUpdates,
			s.handleTrayOpenAtLoginClick,
			s.Quit,
		)
		if tray, tErr := trayFactory(iconPNG, initItems, formatTrayToolTip(cfg.Shortcut)); tErr == nil && tray != nil {
			s.mu.Lock()
			s.tray = tray
			s.lastTrayItems = initItems
			s.trayClickOff = tray.OnClick(s.Toggle)
			s.mu.Unlock()
		}
	}

	_ = s.rebindShortcut("", cfg.Shortcut)

	s.mu.RLock()
	readyHook := s.onReadyHook
	s.mu.RUnlock()
	if readyHook != nil {
		readyHook()
	}

	s.triggerAsyncAppsRefresh()
}

// Run acquires the single-instance lock, registers lifecycle hooks, and blocks on MyGo's native event loop.
func (s *Shell) Run() error {
	if s == nil {
		return errors.New("桌面宿主尚未初始化")
	}

	mygo.App.SetName("Latch")
	if !mygo.App.RequestSingleInstanceLock() {
		return nil
	}

	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
	mygo.App.OnWindowAllClosed(func() {})
	mygo.App.OnSecondInstance(func(args []string, workingDir string) {
		s.handleSecondInstance(args, workingDir)
	})
	mygo.App.OnActivate(func(_ bool) {
		s.Show()
	})
	mygo.App.OnOpenFile(func(path string) {
		s.HandleFileDrop([]string{path})
	})
	mygo.App.OnBeforeQuit(s.HandleBeforeQuit)
	mygo.App.OnWillQuit(s.HandleWillQuit)
	mygo.App.OnQuitCanceled(s.HandleQuitCanceled)

	mygo.App.WhenReady(s.ready)
	return mygo.App.Run()
}

func humanizeShortcutForOS(raw string) string {
	s := strings.TrimSpace(raw)
	if runtime.GOOS == "darwin" {
		s = strings.ReplaceAll(s, "CmdOrCtrl", "Cmd")
		s = strings.ReplaceAll(s, "CommandOrControl", "Cmd")
		s = strings.ReplaceAll(s, "Alt", "Option")
	} else {
		s = strings.ReplaceAll(s, "CmdOrCtrl", "Ctrl")
		s = strings.ReplaceAll(s, "CommandOrControl", "Ctrl")
	}
	return s
}

func isValueBearingCLIFlag(arg string) bool {
	lower := strings.ToLower(strings.TrimLeft(arg, "-"))
	return lower == "data-dir" || lower == "index-roots"
}

func (s *Shell) handleSecondInstance(args []string, workingDir string) {
	if s == nil || s.IsQuitting() {
		return
	}
	filtered := FilterLaunchArgs(args)
	baseDir := strings.TrimSpace(workingDir)
	var fileArgs []string
	skipNext := false
	for _, arg := range filtered {
		if skipNext {
			skipNext = false
			continue
		}
		trimmed := strings.TrimSpace(arg)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "-") {
			if !strings.Contains(trimmed, "=") && isValueBearingCLIFlag(trimmed) {
				skipNext = true
			}
			continue
		}
		if baseDir != "" && !filepath.IsAbs(trimmed) && !strings.HasPrefix(strings.ToLower(trimmed), "shell:") {
			trimmed = filepath.Clean(filepath.Join(baseDir, trimmed))
		}
		fileArgs = append(fileArgs, trimmed)
	}
	if len(fileArgs) > 0 {
		s.HandleFileDrop(fileArgs)
		return
	}
	s.Show()
}

// Close safely drains any in-flight background refresh goroutine after the native event loop exits,
// unregisters global hotkeys, and destroys the tray icon without main-thread deadlock.
func (s *Shell) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	alreadyClosed := s.closed.Swap(true)
	s.quitting.Store(true)
	s.stopping.Store(true)

	var clickOff func()
	if s.trayClickOff != nil {
		clickOff = s.trayClickOff
		s.trayClickOff = nil
	}
	tray := s.tray
	s.tray = nil
	reg := s.shortcuts
	panel := s.panel
	s.panel = nil
	s.rawWindow = nil
	s.visible.Store(false)
	s.mu.Unlock()

	// Safe to wait outside s.mu and outside AppKit/Win32/GTK main-thread quit callbacks.
	s.refreshWG.Wait()

	if alreadyClosed {
		return nil
	}

	if clickOff != nil {
		clickOff()
	}
	if reg != nil {
		reg.UnregisterAll()
	}
	if tray != nil {
		tray.Destroy()
	}
	if panel != nil && !panel.IsDestroyed() {
		panel.Destroy()
	}
	return nil
}
