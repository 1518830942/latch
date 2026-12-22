package desktop

import (
	"bytes"
	"errors"
	"image/png"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/latch/internal/service/apps"
	"github.com/1518830942/latch/internal/service/settings"
	"github.com/1518830942/latch/internal/store"
	"github.com/egoist/mygo"
)

// fakePanelWindow is an in-memory headless PanelWindow test double (zero native GUI calls).
type fakePanelWindow struct {
	mu          sync.Mutex
	visible     bool
	focused     bool
	destroyed   bool
	alwaysOnTop bool
	x, y        int
	w, h        int
	showCalls   int
	hideCalls   int
	focusCalls  int
	posCalls    int
	updateCalls int
}

func newFakePanelWindow() *fakePanelWindow {
	return &fakePanelWindow{
		w: PanelWidth,
		h: PanelHeight,
	}
}

func (w *fakePanelWindow) Show() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.destroyed {
		return
	}
	w.visible = true
	w.showCalls++
}

func (w *fakePanelWindow) Hide() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.destroyed {
		return
	}
	w.visible = false
	w.focused = false
	w.hideCalls++
}

func (w *fakePanelWindow) Focus() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.destroyed {
		return
	}
	w.focused = true
	w.focusCalls++
}

func (w *fakePanelWindow) IsVisible() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.destroyed && w.visible
}

func (w *fakePanelWindow) IsDestroyed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.destroyed
}

func (w *fakePanelWindow) Size() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w, w.h
}

func (w *fakePanelWindow) SetPosition(x, y int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.x = x
	w.y = y
	w.posCalls++
}

func (w *fakePanelWindow) Position() (int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.x, w.y
}

func (w *fakePanelWindow) SetAlwaysOnTop(v bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.alwaysOnTop = v
}

func (w *fakePanelWindow) Update(fn func()) {
	w.mu.Lock()
	w.updateCalls++
	destroyed := w.destroyed
	w.mu.Unlock()
	if !destroyed && fn != nil {
		fn()
	}
}

func (w *fakePanelWindow) Destroy() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.destroyed = true
	w.visible = false
	w.focused = false
}

// fakeShortcutRegistrar simulates OS global shortcut binding and conflict injection in memory.
type fakeShortcutRegistrar struct {
	mu              sync.Mutex
	registered      map[string]func()
	conflicts       map[string]error
	registerCalls   int
	unregisterCalls int
	unregisterAllN  int
}

func newFakeShortcutRegistrar() *fakeShortcutRegistrar {
	return &fakeShortcutRegistrar{
		registered: make(map[string]func()),
		conflicts:  make(map[string]error),
	}
}

func (r *fakeShortcutRegistrar) SetConflict(acc string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(acc))
	if err == nil {
		delete(r.conflicts, key)
	} else {
		r.conflicts[key] = err
	}
}

func (r *fakeShortcutRegistrar) Register(acc string, fn func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registerCalls++
	key := strings.ToLower(strings.TrimSpace(acc))
	if key == "" {
		return errors.New("empty shortcut")
	}
	if err, blocked := r.conflicts[key]; blocked {
		return err
	}
	if _, exists := r.registered[key]; exists {
		return errors.New("already registered")
	}
	r.registered[key] = fn
	return nil
}

func (r *fakeShortcutRegistrar) Unregister(acc string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregisterCalls++
	key := strings.ToLower(strings.TrimSpace(acc))
	delete(r.registered, key)
}

func (r *fakeShortcutRegistrar) UnregisterAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unregisterAllN++
	clear(r.registered)
}

func (r *fakeShortcutRegistrar) IsRegistered(acc string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(acc))
	_, ok := r.registered[key]
	return ok
}

func (r *fakeShortcutRegistrar) Trigger(acc string) bool {
	r.mu.Lock()
	key := strings.ToLower(strings.TrimSpace(acc))
	fn := r.registered[key]
	r.mu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

// fakeTrayBackend captures tray menu updates, tooltip, left-click activation, and teardown.
type fakeTrayBackend struct {
	mu        sync.Mutex
	items     []*mygo.MenuItem
	toolTip   string
	iconBytes []byte
	onClick   func()
	destroyed bool
}

func (t *fakeTrayBackend) SetMenuItems(items []*mygo.MenuItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.items = slices.Clone(items)
}

func (t *fakeTrayBackend) SetToolTip(tip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.toolTip = tip
}

func (t *fakeTrayBackend) OnClick(fn func()) func() {
	t.mu.Lock()
	t.onClick = fn
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.onClick = nil
		t.mu.Unlock()
	}
}

func (t *fakeTrayBackend) Destroy() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.destroyed = true
	t.onClick = nil
}

func (t *fakeTrayBackend) SimulateLeftClick() {
	t.mu.Lock()
	fn := t.onClick
	t.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (t *fakeTrayBackend) ItemByID(id string) *mygo.MenuItem {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, it := range t.items {
		if it != nil && it.ID == id {
			return it
		}
	}
	return nil
}

func (t *fakeTrayBackend) ToolTip() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.toolTip
}

type fakeScreenProvider struct {
	mu   sync.Mutex
	rect mygo.Rectangle
}

func (s *fakeScreenProvider) ActiveWorkArea() mygo.Rectangle {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rect
}

type fakeAppsProvider struct {
	listFn func() ([]apps.InstalledApp, error)
}

func (p *fakeAppsProvider) ListInstalled() ([]apps.InstalledApp, error) {
	if p.listFn != nil {
		return p.listFn()
	}
	return []apps.InstalledApp{
		{ID: "com.example.demo", Name: "DemoApp", Path: "/Applications/DemoApp.app"},
	}, nil
}

func (p *fakeAppsProvider) IconPNG(_ string, _ int) ([]byte, error) {
	return nil, nil
}

func (p *fakeAppsProvider) Launch(_ apps.InstalledApp) error {
	return nil
}

func newTestServices(t *testing.T, provider apps.Provider) (*store.Store, *settings.Service, *apps.Service) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})

	settingsSvc, err := settings.New(st, "http://127.0.0.1:54321")
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	// Ensure tests never touch OS login-item registration.
	settingsSvc.SetOpenAtLoginHandler(func(bool) error { return nil })

	if provider == nil {
		provider = &fakeAppsProvider{}
	}
	appsSvc, err := apps.New(st, nil, provider)
	if err != nil {
		t.Fatalf("apps.New: %v", err)
	}
	t.Cleanup(func() {
		_ = appsSvc.Close()
	})
	return st, settingsSvc, appsSvc
}

func TestCalcPanelPosition(t *testing.T) {
	// Standard 1080p work area (menu bar / taskbar excluded).
	x, y := CalcPanelPosition(0, 25, 1920, 1055, PanelWidth, PanelHeight)
	if x != (1920-PanelWidth)/2 {
		t.Fatalf("expected horizontally centered x=%d, got %d", (1920-PanelWidth)/2, x)
	}
	centerY := 25 + (1055-PanelHeight)/2
	if y < 25 || y >= centerY {
		t.Fatalf("expected upper-third y in [25, %d), got %d", centerY, y)
	}

	// Secondary monitor positioned at negative coordinates (left and above primary display).
	nx, ny := CalcPanelPosition(-1920, -1080, 1920, 1080, PanelWidth, PanelHeight)
	if nx < -1920 || nx+PanelWidth > 0 {
		t.Fatalf("secondary monitor x=%d out of [-1920, 0] bounds", nx)
	}
	if ny < -1080 || ny+PanelHeight > 0 {
		t.Fatalf("secondary monitor y=%d out of [-1080, 0] bounds", ny)
	}

	// Tiny display smaller than panel dimensions clamps cleanly to top-left of work area.
	tx, ty := CalcPanelPosition(100, 50, 640, 480, PanelWidth, PanelHeight)
	if tx != 100 || ty != 50 {
		t.Fatalf("expected clamped position (100, 50), got (%d, %d)", tx, ty)
	}

	// Zero/negative window dimensions fall back to PanelWidth x PanelHeight.
	zx, zy := CalcPanelPosition(0, 0, 1600, 900, 0, -1)
	wantZX, wantZY := CalcPanelPosition(0, 0, 1600, 900, PanelWidth, PanelHeight)
	if zx != wantZX || zy != wantZY {
		t.Fatalf("zero win size fallback mismatch: got (%d,%d), want (%d,%d)", zx, zy, wantZX, wantZY)
	}
}

func TestRenderTrayIconPNG(t *testing.T) {
	for _, size := range []int{0, DefaultTrayIconSize, 32} {
		data, err := RenderTrayIconPNG(size)
		if err != nil {
			t.Fatalf("RenderTrayIconPNG(%d) failed: %v", size, err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("png.Decode(%d) failed: %v", size, err)
		}
		wantDim := size
		if wantDim == 0 {
			wantDim = DefaultTrayIconSize
		}
		bounds := img.Bounds()
		if bounds.Dx() != wantDim || bounds.Dy() != wantDim {
			t.Fatalf("unexpected icon dimensions %dx%d, want %dx%d", bounds.Dx(), bounds.Dy(), wantDim, wantDim)
		}

		var transparentPixels, opaquePixels int
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				r, g, b, a := img.At(x, y).RGBA()
				if r != 0 || g != 0 || b != 0 {
					t.Fatalf("template icon pixel (%d,%d) must be pure black with alpha, got RGBA=(%d,%d,%d,%d)", x, y, r, g, b, a)
				}
				if a == 0 {
					transparentPixels++
				} else if a > 0xc000 {
					opaquePixels++
				}
			}
		}
		if transparentPixels == 0 || opaquePixels == 0 {
			t.Fatalf("icon (%dpx) missing template contrast: transparent=%d opaque=%d", wantDim, transparentPixels, opaquePixels)
		}
	}

	if _, err := RenderTrayIconPNG(-4); err == nil {
		t.Fatal("expected error for negative tray icon size")
	}
	if _, err := RenderTrayIconPNG(2048); err == nil {
		t.Fatal("expected error for oversized tray icon size")
	}
}

func TestBuildAppMenuItems_NoPanelShortcutInterception(t *testing.T) {
	items := BuildAppMenuItems()
	if len(items) != 2 {
		t.Fatalf("expected 2 top-level menus (Latch, 编辑), got %d", len(items))
	}

	foundRoles := make(map[mygo.MenuRole]bool)
	foundIDs := make(map[string]bool)

	forbiddenRoles := map[mygo.MenuRole]string{
		mygo.RoleCopy:        "RoleCopy steals panel list copy (Cmd+C)",
		mygo.RoleCut:         "RoleCut steals panel shortcuts",
		mygo.RoleUndo:        "RoleUndo steals 7-second true undo (Cmd+Z)",
		mygo.RoleRedo:        "RoleRedo steals undo/redo routing",
		mygo.RoleReload:      "RoleReload swallows refresh (Cmd+R)",
		mygo.RoleForceReload: "RoleForceReload swallows refresh",
		mygo.RoleViewMenu:    "RoleViewMenu installs default reload/zoom interceptors",
		mygo.RoleEditMenu:    "RoleEditMenu installs default copy/undo interceptors",
		mygo.RoleClose:       "RoleClose intercepts Cmd+W",
		mygo.RoleFileMenu:    "RoleFileMenu installs close/open interceptors",
		mygo.RoleWindowMenu:  "RoleWindowMenu installs window interceptors",
	}
	forbiddenAccels := map[string]bool{
		"cmdorctrl+c": true,
		"cmd+c":       true,
		"ctrl+c":      true,
		"cmdorctrl+z": true,
		"cmd+z":       true,
		"ctrl+z":      true,
		"cmdorctrl+r": true,
		"cmd+r":       true,
		"ctrl+r":      true,
		"cmdorctrl+w": true,
		"cmd+w":       true,
	}

	var walk func(list []*mygo.MenuItem)
	walk = func(list []*mygo.MenuItem) {
		for _, it := range list {
			if it == nil {
				continue
			}
			if reason, bad := forbiddenRoles[it.Role]; bad {
				t.Fatalf("forbidden menu role %q present: %s", it.Role, reason)
			}
			accLower := strings.ToLower(strings.TrimSpace(it.Accelerator))
			if forbiddenAccels[accLower] {
				t.Fatalf("forbidden global menu accelerator %q on item %q", it.Accelerator, it.Label)
			}
			if it.Role != "" {
				foundRoles[it.Role] = true
			}
			if it.ID != "" {
				foundIDs[it.ID] = true
			}
			if len(it.Submenu) > 0 {
				walk(it.Submenu)
			}
		}
	}
	walk(items)

	for _, wantID := range []string{MenuIDAppHide, MenuIDAppQuit, MenuIDEditPaste, MenuIDEditSelectAll} {
		if !foundIDs[wantID] {
			t.Fatalf("missing required minimal menu item ID %q", wantID)
		}
	}
	for _, wantRole := range []mygo.MenuRole{mygo.RoleHide, mygo.RoleQuit, mygo.RolePaste, mygo.RoleSelectAll} {
		if !foundRoles[wantRole] {
			t.Fatalf("missing required minimal menu role %q", wantRole)
		}
	}
}

func TestShowHideToggleAndHooks(t *testing.T) {
	refreshedCh := make(chan struct{}, 4)
	_, settingsSvc, appsSvc := newTestServices(t, &fakeAppsProvider{
		listFn: func() ([]apps.InstalledApp, error) {
			select {
			case refreshedCh <- struct{}{}:
			default:
			}
			return []apps.InstalledApp{
				{ID: "app.one", Name: "One", Path: "/Applications/One.app"},
			}, nil
		},
	})

	var viewRendered atomic.Int32
	shell := NewShell(settingsSvc, appsSvc, func() {
		viewRendered.Add(1)
	})
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	fakeScreen := &fakeScreenProvider{
		rect: mygo.Rectangle{X: 2560, Y: 30, Width: 1440, Height: 870},
	}
	shell.SetPanelWindow(fakeWin)
	shell.SetScreenProvider(fakeScreen)
	shell.SetShortcutRegistrar(newFakeShortcutRegistrar())

	var showCount, hideCount atomic.Int32
	shell.SetOnShowHook(func() { showCount.Add(1) })
	shell.SetOnHideHook(func() { hideCount.Add(1) })

	if shell.IsVisible() {
		t.Fatal("expected shell initially hidden")
	}
	if shell.Panel() != fakeWin {
		t.Fatal("expected Panel() to return injected fakePanelWindow")
	}
	if shell.Window() != nil {
		t.Fatal("expected Window() to be nil when headless PanelWindow is injected")
	}

	// Summon via Show(): should position on cursor monitor, focus, fire OnShowHook, and refresh apps.
	shell.Show()
	if !shell.IsVisible() || !fakeWin.IsVisible() {
		t.Fatal("expected panel visible after Show()")
	}
	wantX, wantY := CalcPanelPosition(2560, 30, 1440, 870, PanelWidth, PanelHeight)
	gotX, gotY := fakeWin.Position()
	if gotX != wantX || gotY != wantY {
		t.Fatalf("unexpected panel position (%d,%d), want (%d,%d)", gotX, gotY, wantX, wantY)
	}
	if showCount.Load() != 1 {
		t.Fatalf("expected showHook count=1, got %d", showCount.Load())
	}

	select {
	case <-refreshedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async appsSvc.Refresh() triggered by Show()")
	}

	// Simulate user dragging the visible panel; calling Show() while already visible must preserve custom position.
	fakeWin.SetPosition(2700, 120)
	shell.Show()
	gotX, gotY = fakeWin.Position()
	if gotX != 2700 || gotY != 120 {
		t.Fatalf("re-calling Show() while visible overwrote dragged position: (%d,%d)", gotX, gotY)
	}
	if showCount.Load() != 2 {
		t.Fatalf("expected showHook count=2, got %d", showCount.Load())
	}

	// Hide transitions visible->hidden and fires OnHideHook exactly once.
	shell.Hide()
	if shell.IsVisible() || fakeWin.IsVisible() {
		t.Fatal("expected panel hidden after Hide()")
	}
	if hideCount.Load() != 1 {
		t.Fatalf("expected hideHook count=1, got %d", hideCount.Load())
	}

	// Redundant Hide() while already hidden must NOT overwrite blur timestamp with duplicate hook calls.
	shell.Hide()
	if hideCount.Load() != 1 {
		t.Fatalf("expected duplicate Hide() not to re-fire hideHook, got %d", hideCount.Load())
	}

	// Toggle() cycles hidden -> visible -> hidden.
	shell.Toggle()
	if !shell.IsVisible() {
		t.Fatal("expected Toggle() to show hidden panel")
	}
	shell.Toggle()
	if shell.IsVisible() {
		t.Fatal("expected second Toggle() to hide visible panel")
	}

	// SetView + renderView + Update dispatch cleanly.
	var updated atomic.Bool
	shell.Update(func() { updated.Store(true) })
	if !updated.Load() {
		t.Fatal("expected shell.Update to execute callback on PanelWindow")
	}
	shell.renderView()
	if viewRendered.Load() != 1 {
		t.Fatalf("expected viewFn rendered once, got %d", viewRendered.Load())
	}
	shell.SetView(func() { viewRendered.Add(10) })
	shell.renderView()
	if viewRendered.Load() != 11 {
		t.Fatalf("expected replaced viewFn rendered, got %d", viewRendered.Load())
	}
}

func TestOnBlur_PinnedAndHideOnBlurPolicy(t *testing.T) {
	_, settingsSvc, appsSvc := newTestServices(t, nil)
	shell := NewShell(settingsSvc, appsSvc, nil)
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	shell.SetPanelWindow(fakeWin)
	shell.SetShortcutRegistrar(newFakeShortcutRegistrar())

	// 1. Default: Pinned=false, HideOnBlur=true -> OnBlur hides the panel.
	shell.Show()
	shell.HandleBlur()
	if shell.IsVisible() {
		t.Fatal("expected HandleBlur to hide unpinned panel when HideOnBlur=true")
	}

	// 2. Pinned=true -> OnBlur keeps panel visible even when HideOnBlur=true.
	shell.SetPinned(true)
	if !shell.Pinned() {
		t.Fatal("expected Pinned() == true")
	}
	shell.Show()
	shell.HandleBlur()
	if !shell.IsVisible() {
		t.Fatal("expected pinned panel to stay visible on blur")
	}

	// 3. Unpin via TogglePinned(), disable HideOnBlur in Settings -> OnBlur keeps panel visible.
	if shell.TogglePinned() {
		t.Fatal("expected TogglePinned() to flip pinned to false")
	}
	if err := settingsSvc.SetHideOnBlur(false); err != nil {
		t.Fatalf("SetHideOnBlur(false): %v", err)
	}
	shell.HandleBlur()
	if !shell.IsVisible() {
		t.Fatal("expected panel to stay visible on blur when HideOnBlur=false")
	}

	// 4. Re-enable HideOnBlur -> OnBlur hides unpinned panel again.
	if err := settingsSvc.SetHideOnBlur(true); err != nil {
		t.Fatalf("SetHideOnBlur(true): %v", err)
	}
	shell.HandleBlur()
	if shell.IsVisible() {
		t.Fatal("expected panel to hide on blur once HideOnBlur=true is restored")
	}
}

func TestOnClose_InterceptVsQuittingPassThrough(t *testing.T) {
	_, settingsSvc, appsSvc := newTestServices(t, nil)
	shell := NewShell(settingsSvc, appsSvc, nil)
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	shell.SetPanelWindow(fakeWin)
	shell.SetShortcutRegistrar(newFakeShortcutRegistrar())

	// Non-quitting close request must be prevented and converted into Hide().
	shell.Show()
	ev := &mygo.CloseEvent{}
	shell.HandleClose(ev)
	if !ev.DefaultPrevented() {
		t.Fatal("expected CloseEvent.PreventDefault() when not quitting")
	}
	if shell.IsVisible() || fakeWin.IsVisible() {
		t.Fatal("expected panel hidden after intercepted OnClose")
	}
	if fakeWin.IsDestroyed() {
		t.Fatal("expected intercepted OnClose not to destroy window")
	}

	// If quit starts and is canceled, OnClose must resume intercepting.
	shell.HandleBeforeQuit(&mygo.QuitEvent{})
	if !shell.IsQuitting() {
		t.Fatal("expected IsQuitting() == true after HandleBeforeQuit")
	}
	shell.HandleQuitCanceled()
	if shell.IsQuitting() {
		t.Fatal("expected IsQuitting() == false after HandleQuitCanceled")
	}

	shell.Show()
	evCanceled := &mygo.CloseEvent{}
	shell.HandleClose(evCanceled)
	if !evCanceled.DefaultPrevented() {
		t.Fatal("expected CloseEvent.PreventDefault() after quit was canceled")
	}

	// Real quit sequence: HandleBeforeQuit / HandleWillQuit lets OnClose pass through without PreventDefault.
	shell.Show()
	shell.HandleBeforeQuit(&mygo.QuitEvent{})
	evQuit := &mygo.CloseEvent{}
	shell.HandleClose(evQuit)
	if evQuit.DefaultPrevented() {
		t.Fatal("expected CloseEvent NOT prevented when IsQuitting() == true")
	}
}

func TestOnFileDrop_CleaningDeduplicationAndSecondInstance(t *testing.T) {
	_, settingsSvc, appsSvc := newTestServices(t, nil)
	shell := NewShell(settingsSvc, appsSvc, nil)
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	shell.SetPanelWindow(fakeWin)
	shell.SetShortcutRegistrar(newFakeShortcutRegistrar())

	var dropped [][]string
	shell.SetOnFileDrop(func(paths []string) {
		cp := slices.Clone(paths)
		if len(paths) > 0 {
			paths[0] = "MUTATED_BY_CALLER"
		}
		dropped = append(dropped, cp)
	})

	// Empty / whitespace drop should be ignored without summoning panel.
	shell.HandleFileDrop([]string{"", "   "})
	if shell.IsVisible() || len(dropped) != 0 {
		t.Fatal("expected whitespace-only file drop to be ignored")
	}

	// Valid drop while hidden summons panel and delivers trimmed, deduplicated paths.
	shell.HandleFileDrop([]string{"  /tmp/report.docx ", "", "/tmp/slide.pptx", "/tmp/report.docx"})
	if !shell.IsVisible() {
		t.Fatal("expected HandleFileDrop to summon hidden panel")
	}
	if len(dropped) != 1 || !slices.Equal(dropped[0], []string{"/tmp/report.docx", "/tmp/slide.pptx"}) {
		t.Fatalf("unexpected dropped paths: %+v", dropped)
	}

	// FilterLaunchArgs & second-instance wakeup with macOS -psn_* flag and file arguments.
	filtered := FilterLaunchArgs([]string{"-psn_0_445566", "--flag", "/tmp/note.txt"})
	if !slices.Equal(filtered, []string{"--flag", "/tmp/note.txt"}) {
		t.Fatalf("FilterLaunchArgs mismatch: %v", filtered)
	}

	shell.Hide()
	shell.handleSecondInstance([]string{"-psn_0_445566", "-data-dir", "/tmp/ignored-dir", "--index-roots=/tmp/r"}, "")
	if !shell.IsVisible() {
		t.Fatal("expected second instance without file args to summon panel")
	}
	if len(dropped) != 1 {
		t.Fatalf("value-bearing CLI flags must not be treated as dropped files: %+v", dropped)
	}

	shell.Hide()
	baseWorkDir := t.TempDir()
	shell.handleSecondInstance([]string{"-psn_0_445566", "-data-dir", "/tmp/ignored", "docs/second.png"}, baseWorkDir)
	if !shell.IsVisible() {
		t.Fatal("expected second instance with file args to summon panel")
	}
	wantResolved := filepath.Join(baseWorkDir, "docs", "second.png")
	if len(dropped) != 2 || !slices.Equal(dropped[1], []string{wantResolved}) {
		t.Fatalf("expected second-instance relative file path resolved against workingDir (%s), got %+v", wantResolved, dropped)
	}
}

func TestShortcutRebind_SuccessSkipAndConflictRollback(t *testing.T) {
	refreshed := make(chan struct{}, 2)
	_, settingsSvc, appsSvc := newTestServices(t, &fakeAppsProvider{
		listFn: func() ([]apps.InstalledApp, error) {
			select {
			case refreshed <- struct{}{}:
			default:
			}
			return nil, nil
		},
	})
	if err := settingsSvc.SetTheme(settings.ThemeDark); err != nil {
		t.Fatalf("SetTheme: %v", err)
	}

	shell := NewShell(settingsSvc, appsSvc, nil)
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	fakeTray := &fakeTrayBackend{}
	fakeReg := newFakeShortcutRegistrar()

	shell.SetShortcutRegistrar(fakeReg)
	shell.windowFactory = func() (PanelWindow, *mygo.Window) {
		return fakeWin, nil
	}
	shell.trayFactory = func(iconPNG []byte, items []*mygo.MenuItem, toolTip string) (TrayBackend, error) {
		fakeTray.iconBytes = slices.Clone(iconPNG)
		fakeTray.SetToolTip(toolTip)
		fakeTray.SetMenuItems(items)
		return fakeTray, nil
	}

	var readyCalled atomic.Bool
	shell.SetOnReadyHook(func() { readyCalled.Store(true) })

	// Drive full ready() headlessly without mygo.App.Run().
	shell.ready()

	if !readyCalled.Load() {
		t.Fatal("expected OnReadyHook invoked during ready()")
	}
	if shell.AppliedTheme() != settings.ThemeDark {
		t.Fatalf("expected theme %q applied on ready, got %q", settings.ThemeDark, shell.AppliedTheme())
	}
	if len(fakeTray.iconBytes) == 0 {
		t.Fatal("expected non-empty rendered tray PNG passed to trayFactory")
	}
	if !fakeReg.IsRegistered("Alt+Space") || shell.ActiveShortcut() != "Alt+Space" {
		t.Fatalf("expected Alt+Space registered on ready, active=%q", shell.ActiveShortcut())
	}
	if st := settingsSvc.Get().ShortcutStatus; !st.Registered || st.Shortcut != "Alt+Space" || st.ConflictErr != "" {
		t.Fatalf("unexpected initial ShortcutStatus: %+v", st)
	}
	select {
	case <-refreshed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected initial async appsSvc.Refresh() during ready()")
	}

	// Triggering global shortcut toggles panel headlessly.
	if !fakeReg.Trigger("Alt+Space") || !shell.IsVisible() {
		t.Fatal("expected pressing registered Alt+Space hotkey to summon panel")
	}
	if !fakeReg.Trigger("Alt+Space") || shell.IsVisible() {
		t.Fatal("expected pressing registered Alt+Space hotkey again to hide panel")
	}

	// 1. Rebinding identical already-registered shortcut must skip redundant Register/Unregister.
	regCallsBefore := fakeReg.registerCalls
	if err := shell.RebindShortcut("Alt+Space", "Alt+Space"); err != nil {
		t.Fatalf("same-shortcut RebindShortcut failed: %v", err)
	}
	if fakeReg.registerCalls != regCallsBefore {
		t.Fatalf("expected 0 Register calls on identical registered shortcut, got %d -> %d", regCallsBefore, fakeReg.registerCalls)
	}

	// 2. Dynamic rebind via settingsSvc.UpdateShortcut("Alt+Q") (verifies zero settingsSvc.mu deadlock!).
	view, err := settingsSvc.UpdateShortcut("Alt+Q")
	if err != nil {
		t.Fatalf("UpdateShortcut(Alt+Q) failed: %v", err)
	}
	if view.Config.Shortcut != "Alt+Q" || !view.ShortcutStatus.Registered {
		t.Fatalf("unexpected settings view after rebind: %+v", view)
	}
	if fakeReg.IsRegistered("Alt+Space") {
		t.Fatal("expected old shortcut Alt+Space unregistered after rebind")
	}
	if !fakeReg.IsRegistered("Alt+Q") || shell.ActiveShortcut() != "Alt+Q" {
		t.Fatalf("expected new shortcut Alt+Q active, got %q", shell.ActiveShortcut())
	}
	if toggleItem := fakeTray.ItemByID(TrayMenuIDToggle); toggleItem == nil || toggleItem.Label != "打开 / 隐藏 Latch (Alt+Q)" {
		t.Fatalf("expected tray toggle label updated to Alt+Q, got %+v", toggleItem)
	}
	if fakeTray.ToolTip() != "Latch (Alt+Q)" {
		t.Fatalf("expected tray tooltip 'Latch (Alt+Q)', got %q", fakeTray.ToolTip())
	}

	// 3. Conflict rollback: target shortcut occupied by another process.
	fakeReg.SetConflict("CmdOrCtrl+Shift+Space", errors.New("hotkey already occupied by system"))
	if _, err := settingsSvc.UpdateShortcut("CmdOrCtrl+Shift+Space"); err == nil {
		t.Fatal("expected conflict error when rebinding to occupied shortcut")
	} else if !strings.Contains(err.Error(), "快捷键") {
		t.Fatalf("expected clear Chinese conflict error, got %q", err.Error())
	}
	if !fakeReg.IsRegistered("Alt+Q") || shell.ActiveShortcut() != "Alt+Q" {
		t.Fatal("expected previous shortcut Alt+Q preserved after conflict rollback")
	}
	if settingsSvc.CurrentConfig().Shortcut != "Alt+Q" {
		t.Fatalf("expected settings config rolled back to Alt+Q, got %q", settingsSvc.CurrentConfig().Shortcut)
	}
	if toggleItem := fakeTray.ItemByID(TrayMenuIDToggle); toggleItem == nil || toggleItem.Label != "打开 / 隐藏 Latch (Alt+Q)" {
		t.Fatalf("expected tray menu label preserved as Alt+Q on rollback, got %+v", toggleItem)
	}

	// Direct RebindShortcut conflict rollback & empty shortcut validation.
	if err := shell.RebindShortcut("Alt+Q", "   "); err == nil {
		t.Fatal("expected error for empty shortcut")
	}
	if err := shell.RebindShortcut("Alt+Q", "CmdOrCtrl+Shift+Space"); err == nil {
		t.Fatal("expected error for direct conflict RebindShortcut")
	}
	if !fakeReg.IsRegistered("Alt+Q") || !settingsSvc.Get().ShortcutStatus.Registered {
		t.Fatal("expected Alt+Q to remain registered after direct RebindShortcut rollback")
	}

	// 4. Cold-start shortcut conflict: status records Registered=false + Chinese ConflictErr, then succeeds on retry.
	_, settingsSvc2, appsSvc2 := newTestServices(t, nil)
	shell2 := NewShell(settingsSvc2, appsSvc2, nil)
	defer shell2.Close()
	fakeReg2 := newFakeShortcutRegistrar()
	fakeReg2.SetConflict("Alt+Space", errors.New("occupied at login"))
	shell2.SetShortcutRegistrar(fakeReg2)
	shell2.windowFactory = func() (PanelWindow, *mygo.Window) { return newFakePanelWindow(), nil }
	shell2.trayFactory = nil

	shell2.ready()
	st2 := settingsSvc2.Get().ShortcutStatus
	if st2.Registered || st2.ConflictErr == "" {
		t.Fatalf("expected startup shortcut conflict recorded, got %+v", st2)
	}

	fakeReg2.SetConflict("Alt+Space", nil)
	view2, err := settingsSvc2.UpdateShortcut("Alt+Space")
	if err != nil || !view2.ShortcutStatus.Registered || view2.ShortcutStatus.ConflictErr != "" {
		t.Fatalf("expected retry after releasing conflict to succeed, view=%+v err=%v", view2, err)
	}
}

func TestTrayClickAndOpenAtLoginBidirectionalSync(t *testing.T) {
	_, settingsSvc, appsSvc := newTestServices(t, nil)

	var osLoginState bool
	var failOSLogin bool
	settingsSvc.SetOpenAtLoginHandler(func(open bool) error {
		if failOSLogin {
			return errors.New("login item permission denied")
		}
		osLoginState = open
		return nil
	})

	shell := NewShell(settingsSvc, appsSvc, nil)
	defer shell.Close()

	fakeWin := newFakePanelWindow()
	fakeTray := &fakeTrayBackend{}
	shell.SetPanelWindow(fakeWin)
	shell.SetShortcutRegistrar(newFakeShortcutRegistrar())
	shell.SetTrayBackend(fakeTray)

	var updateChecks atomic.Int32
	shell.SetOnCheckUpdates(func() { updateChecks.Add(1) })

	// 1. Windows / Linux tray left-click directly toggles launcher panel.
	fakeTray.SimulateLeftClick()
	if !shell.IsVisible() {
		t.Fatal("expected tray left-click to summon hidden panel")
	}
	fakeTray.SimulateLeftClick()
	if shell.IsVisible() {
		t.Fatal("expected second tray left-click to hide visible panel")
	}

	// 2. Tray menu "打开 / 隐藏 Latch" item toggles panel.
	toggleItem := fakeTray.ItemByID(TrayMenuIDToggle)
	if toggleItem == nil || toggleItem.Label != "打开 / 隐藏 Latch (Alt+Space)" {
		t.Fatalf("unexpected toggle tray menu item: %+v", toggleItem)
	}
	toggleItem.Click(toggleItem, nil)
	if !shell.IsVisible() {
		t.Fatal("expected clicking tray toggle menu item to show panel")
	}
	shell.Hide()

	// 3. Tray menu "检查更新…" summons panel and invokes OnCheckUpdates callback.
	checkItem := fakeTray.ItemByID(TrayMenuIDCheckUpdate)
	if checkItem == nil || checkItem.Label != "检查更新…" {
		t.Fatalf("unexpected check-updates menu item: %+v", checkItem)
	}
	checkItem.Click(checkItem, nil)
	if !shell.IsVisible() || updateChecks.Load() != 1 {
		t.Fatalf("expected check-updates click to show panel and fire hook once, vis=%v count=%d", shell.IsVisible(), updateChecks.Load())
	}

	// 4. Tray menu "开机自动启动" checkbox -> Settings bidirectional sync.
	loginItem := fakeTray.ItemByID(TrayMenuIDOpenAtLogin)
	if loginItem == nil || loginItem.Type != mygo.MenuItemCheckbox || loginItem.Checked {
		t.Fatalf("expected unchecked OpenAtLogin checkbox initially, got %+v", loginItem)
	}
	loginItem.Click(loginItem, nil)
	if !settingsSvc.CurrentConfig().OpenAtLogin || !osLoginState {
		t.Fatal("expected clicking tray OpenAtLogin checkbox to enable OpenAtLogin in settings & OS")
	}
	if refreshedItem := fakeTray.ItemByID(TrayMenuIDOpenAtLogin); refreshedItem == nil || !refreshedItem.Checked {
		t.Fatalf("expected tray menu checkbox synced to Checked=true, got %+v", refreshedItem)
	}

	// 5. Settings UI toggles OpenAtLogin -> RefreshTrayMenu() updates tray checkbox back to false.
	if err := settingsSvc.SetOpenAtLogin(false); err != nil {
		t.Fatalf("SetOpenAtLogin(false): %v", err)
	}
	shell.RefreshTrayMenu()
	if refreshedItem := fakeTray.ItemByID(TrayMenuIDOpenAtLogin); refreshedItem == nil || refreshedItem.Checked {
		t.Fatalf("expected RefreshTrayMenu() to sync checkbox to Checked=false, got %+v", refreshedItem)
	}

	// 6. OS login-item failure rolls back checkbox state cleanly even if native menu pre-toggled Checked.
	failOSLogin = true
	preToggled := fakeTray.ItemByID(TrayMenuIDOpenAtLogin)
	preToggled.Checked = true // simulate native menu toggling Checked before Click callback
	preToggled.Click(preToggled, nil)
	if settingsSvc.CurrentConfig().OpenAtLogin || preToggled.Checked {
		t.Fatal("expected failed SetOpenAtLogin to roll back item.Checked to false")
	}
	if refreshedItem := fakeTray.ItemByID(TrayMenuIDOpenAtLogin); refreshedItem == nil || refreshedItem.Checked {
		t.Fatal("expected tray menu snapshot to remain unchecked after failed SetOpenAtLogin")
	}

	// 7. Tray menu "退出 Latch" enters quitting state without touching native loop when !App.IsReady().
	quitItem := fakeTray.ItemByID(TrayMenuIDQuit)
	if quitItem == nil || quitItem.Label != "退出 Latch" {
		t.Fatalf("unexpected quit menu item: %+v", quitItem)
	}
	if len(shell.TrayMenuItems()) == 0 {
		t.Fatal("expected TrayMenuItems() snapshot to be non-empty")
	}
	quitItem.Click(quitItem, nil)
	if !shell.IsQuitting() {
		t.Fatal("expected clicking tray Quit item to mark shell as quitting")
	}
}

func TestOnWillQuitNonBlockingAndCloseZeroGoroutineLeak(t *testing.T) {
	refreshStarted := make(chan struct{})
	unblockRefresh := make(chan struct{})
	var refreshCalls atomic.Int32
	var refreshFinished atomic.Bool

	_, settingsSvc, appsSvc := newTestServices(t, &fakeAppsProvider{
		listFn: func() ([]apps.InstalledApp, error) {
			if refreshCalls.Add(1) == 1 {
				close(refreshStarted)
			}
			<-unblockRefresh
			refreshFinished.Store(true)
			return nil, nil
		},
	})

	baselineGoroutines := runtime.NumGoroutine()

	shell := NewShell(settingsSvc, appsSvc, nil)
	fakeWin := newFakePanelWindow()
	fakeTray := &fakeTrayBackend{}
	fakeReg := newFakeShortcutRegistrar()
	shell.SetPanelWindow(fakeWin)
	shell.SetTrayBackend(fakeTray)
	shell.SetShortcutRegistrar(fakeReg)
	_ = shell.RebindShortcut("", "Alt+Space")

	// Start first Show(), blocking background appsSvc.Refresh() to simulate slow OS icon/app scan.
	shell.Show()
	select {
	case <-refreshStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background refresh to start")
	}

	// Spam Show() concurrently while first refresh is in flight -> single-flight deduplication must prevent stacking.
	for range 8 {
		shell.Show()
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected deduplicated single in-flight refresh (1 call), got %d", got)
	}

	// Simulate AppKit main thread executing OnBeforeQuit & OnWillQuit while refresh is STILL blocked:
	// MUST return non-blockingly within milliseconds (never calling WaitGroup.Wait() on main thread!).
	quitDone := make(chan struct{})
	go func() {
		shell.HandleBeforeQuit(&mygo.QuitEvent{})
		shell.HandleWillQuit(&mygo.QuitEvent{})
		close(quitDone)
	}()

	select {
	case <-quitDone:
	case <-time.After(150 * time.Millisecond):
		close(unblockRefresh)
		t.Fatal("DEADLOCK: HandleBeforeQuit / HandleWillQuit blocked while background refresh was in flight")
	}

	if !shell.IsQuitting() {
		t.Fatal("expected IsQuitting() == true after HandleWillQuit")
	}

	// Event loop has now exited: unblock background worker and verify Close() drains refreshWG cleanly.
	close(unblockRefresh)
	if err := shell.Close(); err != nil {
		t.Fatalf("shell.Close() returned error: %v", err)
	}
	// Idempotent second Close().
	if err := shell.Close(); err != nil {
		t.Fatalf("second shell.Close() returned error: %v", err)
	}

	if !refreshFinished.Load() {
		t.Fatal("expected Close() to wait until in-flight background refresh finished")
	}
	if fakeReg.unregisterAllN != 1 {
		t.Fatalf("expected UnregisterAll called once during Close(), got %d", fakeReg.unregisterAllN)
	}
	if !fakeTray.destroyed || !fakeWin.IsDestroyed() {
		t.Fatalf("expected Close() to destroy tray (%v) and panel (%v)", fakeTray.destroyed, fakeWin.IsDestroyed())
	}

	// Verify zero goroutine leak.
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baselineGoroutines+1 && time.Now().Before(deadline) {
		runtime.Gosched()
		time.Sleep(5 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baselineGoroutines+1 {
		t.Fatalf("goroutine leak detected: baseline=%d after=%d", baselineGoroutines, after)
	}
}

func TestConcurrentShellOperationsRaceFree(t *testing.T) {
	_, settingsSvc, appsSvc := newTestServices(t, nil)
	shell := NewShell(settingsSvc, appsSvc, func() {})

	fakeWin := newFakePanelWindow()
	fakeTray := &fakeTrayBackend{}
	fakeReg := newFakeShortcutRegistrar()
	shell.SetPanelWindow(fakeWin)
	shell.SetTrayBackend(fakeTray)
	shell.SetShortcutRegistrar(fakeReg)

	var wg sync.WaitGroup
	for g := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 25 {
				switch (id + i) % 8 {
				case 0:
					shell.Show()
				case 1:
					shell.Hide()
				case 2:
					shell.Toggle()
				case 3:
					shell.TogglePinned()
				case 4:
					shell.HandleBlur()
				case 5:
					shell.RefreshTrayMenu()
				case 6:
					shell.ApplyTheme(settings.ThemeLight)
					_ = shell.AppliedTheme()
				case 7:
					shell.HandleFileDrop([]string{"/tmp/item.txt"})
					_ = shell.ActiveShortcut()
				}
			}
		}(g)
	}
	wg.Wait()

	if err := shell.Close(); err != nil {
		t.Fatalf("Close after concurrent hammer: %v", err)
	}
}

func TestNilSafetyAndPreReadyGuards(t *testing.T) {
	var nilShell *Shell
	nilShell.SetView(nil)
	nilShell.SetOnReadyHook(nil)
	nilShell.SetOnShowHook(nil)
	nilShell.SetOnHideHook(nil)
	nilShell.SetOnFileDrop(nil)
	nilShell.SetOnCheckUpdates(nil)
	nilShell.SetPanelWindow(nil)
	nilShell.SetShortcutRegistrar(nil)
	nilShell.SetTrayBackend(nil)
	nilShell.SetScreenProvider(nil)
	nilShell.Show()
	nilShell.Hide()
	nilShell.Toggle()
	nilShell.HandleBlur()
	nilShell.HandleClose(&mygo.CloseEvent{})
	nilShell.HandleFileDrop([]string{"/tmp/a"})
	nilShell.HandleBeforeQuit(&mygo.QuitEvent{})
	nilShell.HandleWillQuit(&mygo.QuitEvent{})
	nilShell.HandleQuitCanceled()
	nilShell.Quit()
	nilShell.RefreshTrayMenu()
	nilShell.ApplyTheme("dark")
	nilShell.Update(func() {})
	if nilShell.IsVisible() || nilShell.Pinned() || nilShell.TogglePinned() || nilShell.IsQuitting() {
		t.Fatal("expected false states on nil *Shell")
	}
	if nilShell.Window() != nil || nilShell.Panel() != nil || nilShell.TrayMenuItems() != nil {
		t.Fatal("expected nil accessors on nil *Shell")
	}
	if nilShell.ActiveShortcut() != "" || nilShell.AppliedTheme() != settings.DefaultTheme {
		t.Fatal("expected safe default strings on nil *Shell")
	}
	if err := nilShell.RebindShortcut("Alt+Space", "Alt+Q"); err == nil {
		t.Fatal("expected error from RebindShortcut on nil *Shell")
	}
	if err := nilShell.Run(); err == nil {
		t.Fatal("expected error from Run on nil *Shell")
	}
	if err := nilShell.Close(); err != nil {
		t.Fatalf("expected nil error from Close on nil *Shell, got %v", err)
	}
	if FilterLaunchArgs(nil) != nil {
		t.Fatal("expected nil from FilterLaunchArgs(nil)")
	}

	// Pre-ready MyGo default adapters must safely no-op / return error without panicking or popping up windows.
	reg := mygoShortcutRegistrar{}
	if err := reg.Register("Alt+Space", func() {}); err == nil {
		t.Fatal("expected pre-ready mygoShortcutRegistrar.Register to return safe error")
	}
	reg.Unregister("Alt+Space")
	reg.UnregisterAll()
	if reg.IsRegistered("Alt+Space") {
		t.Fatal("expected pre-ready IsRegistered == false")
	}

	sp := mygoScreenProvider{}
	rect := sp.ActiveWorkArea()
	if rect.Width <= 0 || rect.Height <= 0 {
		t.Fatalf("expected non-empty fallback work area before App.Run, got %+v", rect)
	}

	var trayAdapter *mygoTrayAdapter
	trayAdapter.SetMenuItems(nil)
	trayAdapter.SetToolTip("Latch")
	off := trayAdapter.OnClick(func() {})
	off()
	trayAdapter.Destroy()

	shell := NewShell(nil, nil, nil)
	defer shell.Close()
	shell.SetShortcutRegistrar(nil)
	shell.SetScreenProvider(nil)
	shell.SetTrayBackend(&fakeTrayBackend{})
	shell.SetTrayBackend(nil)

	opts := shell.buildWindowOptions()
	if opts.Width != PanelWidth || opts.Height != PanelHeight ||
		opts.MinWidth != PanelMinWidth || opts.MinHeight != PanelMinHeight ||
		!opts.Hidden || !opts.Panel || !opts.Frameless {
		t.Fatalf("unexpected WindowOptions: %+v", opts)
	}
	if pw, rw := shell.defaultWindowFactory(); pw != nil || rw != nil {
		t.Fatal("expected defaultWindowFactory to return nil safely before App.IsReady()")
	}
	if tb, err := shell.defaultTrayFactory([]byte("png"), nil, "Latch"); tb != nil || err == nil {
		t.Fatal("expected defaultTrayFactory to return safe error before App.IsReady()")
	}
}
