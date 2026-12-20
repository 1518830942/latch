package nativeui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/service/apps"
	"github.com/1518830942/mybox/internal/service/favorites"
	"github.com/1518830942/mybox/internal/service/filesearch"
	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/settings"
	"github.com/1518830942/mybox/internal/service/todo"
	"github.com/1518830942/mybox/internal/service/updater"
	"github.com/1518830942/mybox/internal/service/vault"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

const (
	maxPendingUITasks    = 256
	clipboardHintTimeout = 5 * time.Second
	undoRetentionWindow  = 7 * time.Second
	maxUndoEntries       = 16
	narrowWindowMaxW     = 520
)

// Services bundles all domain services consumed by the pure-Go Native UI layer.
type Services struct {
	Media     *media.Server
	Settings  *settings.Service
	Apps      *apps.Service
	Files     *filesearch.Service
	Vault     *vault.Service
	Todo      *todo.Service
	Favorites *favorites.Service
	Plugins   *plugins.Service
	Updater   *updater.Service
}

type autoURLPasteRecord struct {
	restoreQuery    string
	queryAfterPaste string
	chipIDs         []string
}

type undoKind uint8

const (
	undoTodoDelete undoKind = iota + 1
	undoTodoToggle
	undoFavDelete
)

type undoEntry struct {
	kind      undoKind
	expiresAt time.Time
	todoSnap  todo.DeletedSnapshot
	todoID    string
	favItem   favorites.Item
}

// App coordinates the Native UI state, thread-safe UI dispatch queue, keyboard router,
// unified action panel, image lightbox, status island, and plugin floating windows.
type App struct {
	svc Services

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgDone   <-chan struct{}
	bgWG     sync.WaitGroup
	closed   atomic.Bool

	clockMu sync.RWMutex
	nowFn   func() time.Time

	uiMu        sync.Mutex
	uiCtx       *ui.Context
	floatCtxs   map[string]*ui.Context
	pendingUI   []func()
	renderingUI atomic.Bool

	hookMu         sync.RWMutex
	onHideRequest  func()
	onPinToggle    func() bool
	onThemeApplied func(theme string)
	onTraySync     func()

	imgLoader      *imageLoader
	floating       *NativeFloatingDriver
	atIndex        *AtIndex
	actionIndex    *ActionIndex
	confirmGuard   *ConfirmGuard
	backspaceGuard *BackspaceGuard
	updaterUnsub   func()

	// Super Input & global navigation state
	superInputEl       *ui.TextInputElement
	actionInputEl      *ui.TextInputElement
	tab                *ui.Signal[string]
	query              *ui.Signal[string]
	chips              *ui.Signal[[]ContextChip]
	armedChipID        *ui.Signal[string]
	pinned             *ui.Signal[bool]
	selectedIdx        *ui.Signal[int]
	overlaySelectedIdx *ui.Signal[int]
	dataRev            *ui.Signal[uint64]

	// 5-second clipboard summon hint & auto-URL paste undo
	clipHintVisible *ui.Signal[bool]
	clipHintLabel   *ui.Signal[string]
	clipHintChips   []ContextChip
	clipHintUntil   time.Time
	lastClipHash    string
	lastClipSeenAt  time.Time
	lastAutoURLChip *autoURLPasteRecord

	hideMu       sync.Mutex
	lastHiddenAt time.Time

	// 7-second lossless undo stack
	undoStack []undoEntry

	// Running plugin view state
	runningPluginID   *ui.Signal[string]
	activePluginView  *ui.Signal[plugins.PluginView]
	pluginSearchText  *ui.Signal[string]
	pluginEditorText  *ui.Signal[string]
	pluginSelectedIdx *ui.Signal[int]

	// Unified action panel state
	actionPanelOpen      *ui.Signal[bool]
	actionPanelTitle     *ui.Signal[string]
	actionTargetID       string
	actionQuery          *ui.Signal[string]
	actionSelectedIdx    *ui.Signal[int]
	confirmArmedActionID *ui.Signal[string]
	actionRev            *ui.Signal[uint64]

	// High-res image preview lightbox state
	lightboxOpen *ui.Signal[bool]
	lightboxAtt  *ui.Signal[todo.Attachment]

	// Files module state
	fileKindFilter   *ui.Signal[string]
	drawerFilesRoots *ui.Signal[bool]
	newRootInput     *ui.Signal[string]
	filesStatus      *ui.Signal[filesearch.Status]
	indexingSince    time.Time

	// Vault module state
	vaultProjectFilter  *ui.Signal[string]
	drawerVaultProjects *ui.Signal[bool]
	drawerVaultArchive  *ui.Signal[bool]
	vaultScanBaseInput  *ui.Signal[string]
	vaultNewDept        *ui.Signal[string]
	vaultNewProj        *ui.Signal[string]
	vaultNewDir         *ui.Signal[string]
	vaultArchiveProjID  *ui.Signal[string]
	vaultArchiveSrc     *ui.Signal[string]
	vaultArchiveDocName *ui.Signal[string]
	vaultArchiveVer     *ui.Signal[string]
	vaultArchiveNote    *ui.Signal[string]
	vaultArchiveMove    *ui.Signal[bool]
	vaultPendingFile    *ui.Signal[string]

	// Todo module state
	todoStatusFilter   *ui.Signal[string]
	drawerTodoAttachID *ui.Signal[string]
	todoAttachInput    *ui.Signal[string]

	// Favorites module state
	favStatusFilter      *ui.Signal[string]
	favPlatformFilter    *ui.Signal[string]
	drawerFavImport      *ui.Signal[bool]
	favPasteInput        *ui.Signal[string]
	favNoteInput         *ui.Signal[string]
	favBookmarkPathInput *ui.Signal[string]

	// Plugins center state
	drawerPluginInstall   *ui.Signal[bool]
	pluginInstallDirInput *ui.Signal[string]

	// Settings & Updater state
	themeMode           *ui.Signal[string]
	shortcutInput       *ui.Signal[string]
	shortcutConflictMsg *ui.Signal[string]
	prefHideOnBlur      *ui.Signal[bool]
	prefOpenAtLogin     *ui.Signal[bool]
	prefClipboardSense  *ui.Signal[bool]
	prefAllowAnyWebFav  *ui.Signal[bool]
	prefAutoResetSec    *ui.Signal[int]
	updateState         *ui.Signal[updater.State]

	// Bottom Dynamic Status Island state
	errorText        *ui.Signal[string]
	receiptText      *ui.Signal[string]
	receiptUntil     *ui.Signal[time.Time]
	musicState       *ui.Signal[plugins.MusicState]
	musicPausedAt    *ui.Signal[time.Time]
	prevMusicPlaying bool
	islandTick       *ui.Signal[uint64]
}

// New constructs a race-free App reading only existing in-memory/SQLite snapshots without invoking
// any unready OS shell or native window APIs during cold startup.
func New(svc Services) *App {
	bgCtx, bgCancel := context.WithCancel(context.Background())

	cfg := settings.DefaultConfig()
	conflictMsg := ""
	if svc.Settings != nil {
		v := svc.Settings.Get()
		cfg = v.Config
		if !v.ShortcutStatus.Registered && v.ShortcutStatus.ConflictErr != "" {
			conflictMsg = v.ShortcutStatus.ConflictErr
		}
	}

	initUpState := updater.State{
		Phase:          updater.PhaseIdle,
		CurrentVersion: updater.DefaultVersion,
	}
	if svc.Updater != nil {
		initUpState = svc.Updater.State()
	}

	var initFileStatus filesearch.Status
	if svc.Files != nil {
		initFileStatus = svc.Files.GetStatus()
	}

	var initMusic plugins.MusicState
	if svc.Plugins != nil {
		initMusic = svc.Plugins.MusicGetState()
	}

	a := &App{
		svc:            svc,
		bgCtx:          bgCtx,
		bgCancel:       bgCancel,
		bgDone:         bgCtx.Done(),
		nowFn:          time.Now,
		floatCtxs:      make(map[string]*ui.Context),
		imgLoader:      newImageLoader(),
		atIndex:        NewAtIndex(),
		actionIndex:    NewActionIndex(nil),
		confirmGuard:   NewConfirmGuard(),
		backspaceGuard: &BackspaceGuard{},

		tab:                ui.NewSignal(TabApps),
		query:              ui.NewSignal(""),
		chips:              ui.NewSignalFunc[[]ContextChip](nil, nil),
		armedChipID:        ui.NewSignal(""),
		pinned:             ui.NewSignal(false),
		selectedIdx:        ui.NewSignal(0),
		overlaySelectedIdx: ui.NewSignal(0),
		dataRev:            ui.NewSignal(uint64(1)),

		clipHintVisible: ui.NewSignal(false),
		clipHintLabel:   ui.NewSignal(""),

		runningPluginID:   ui.NewSignal(""),
		activePluginView:  ui.NewSignalFunc(plugins.PluginView{}, nil),
		pluginSearchText:  ui.NewSignal(""),
		pluginEditorText:  ui.NewSignal(""),
		pluginSelectedIdx: ui.NewSignal(0),

		actionPanelOpen:      ui.NewSignal(false),
		actionPanelTitle:     ui.NewSignal(""),
		actionQuery:          ui.NewSignal(""),
		actionSelectedIdx:    ui.NewSignal(0),
		confirmArmedActionID: ui.NewSignal(""),
		actionRev:            ui.NewSignal(uint64(1)),

		lightboxOpen: ui.NewSignal(false),
		lightboxAtt:  ui.NewSignal(todo.Attachment{}),

		fileKindFilter:   ui.NewSignal(""),
		drawerFilesRoots: ui.NewSignal(false),
		newRootInput:     ui.NewSignal(""),
		filesStatus:      ui.NewSignalFunc(initFileStatus, nil),

		vaultProjectFilter:  ui.NewSignal(""),
		drawerVaultProjects: ui.NewSignal(false),
		drawerVaultArchive:  ui.NewSignal(false),
		vaultScanBaseInput:  ui.NewSignal(""),
		vaultNewDept:        ui.NewSignal(""),
		vaultNewProj:        ui.NewSignal(""),
		vaultNewDir:         ui.NewSignal(""),
		vaultArchiveProjID:  ui.NewSignal(""),
		vaultArchiveSrc:     ui.NewSignal(""),
		vaultArchiveDocName: ui.NewSignal(""),
		vaultArchiveVer:     ui.NewSignal("1.0"),
		vaultArchiveNote:    ui.NewSignal(""),
		vaultArchiveMove:    ui.NewSignal(false),
		vaultPendingFile:    ui.NewSignal(""),

		todoStatusFilter:   ui.NewSignal(todo.StatusTodo),
		drawerTodoAttachID: ui.NewSignal(""),
		todoAttachInput:    ui.NewSignal(""),

		favStatusFilter:      ui.NewSignal(favorites.StatusUnread),
		favPlatformFilter:    ui.NewSignal(""),
		drawerFavImport:      ui.NewSignal(false),
		favPasteInput:        ui.NewSignal(""),
		favNoteInput:         ui.NewSignal(""),
		favBookmarkPathInput: ui.NewSignal(""),

		drawerPluginInstall:   ui.NewSignal(false),
		pluginInstallDirInput: ui.NewSignal(""),

		themeMode:           ui.NewSignal(cfg.Theme),
		shortcutInput:       ui.NewSignal(cfg.Shortcut),
		shortcutConflictMsg: ui.NewSignal(conflictMsg),
		prefHideOnBlur:      ui.NewSignal(cfg.HideOnBlur),
		prefOpenAtLogin:     ui.NewSignal(cfg.OpenAtLogin),
		prefClipboardSense:  ui.NewSignal(cfg.ClipboardSense),
		prefAllowAnyWebFav:  ui.NewSignal(cfg.AllowAnyWebFav),
		prefAutoResetSec:    ui.NewSignal(cfg.AutoResetSec),
		updateState:         ui.NewSignal(initUpState),

		errorText:        ui.NewSignal(""),
		receiptText:      ui.NewSignal(""),
		receiptUntil:     ui.NewSignal(time.Time{}),
		musicState:       ui.NewSignalFunc(initMusic, nil),
		musicPausedAt:    ui.NewSignal(time.Time{}),
		prevMusicPlaying: initMusic.Playing || initMusic.Loading,
		islandTick:       ui.NewSignal(uint64(1)),
	}

	if initFileStatus.Indexing {
		a.indexingSince = a.now()
	}

	a.floating = NewNativeFloatingDriver(a)
	a.rebuildAtIndexSnapshot()

	if svc.Apps != nil {
		svc.Apps.SetOnIconsUpdated(func() {
			a.postUI(func() {
				a.imgLoader.refreshMemoryIcons(a)
				a.bumpDataRev()
			})
		})
	}

	if svc.Updater != nil {
		a.updaterUnsub = svc.Updater.OnChange(func(st updater.State) {
			a.postUI(func() {
				a.updateState.Set(st)
			})
		})
	}

	if svc.Plugins != nil {
		svc.Plugins.SetFloatingDriver(a.floating)
		svc.Plugins.SetOnViewChange(func(v plugins.PluginView) {
			a.postUI(func() {
				a.handlePluginViewEmitted(v)
			})
		})
		svc.Plugins.SetOnMusicChange(func(ms plugins.MusicState) {
			a.postUI(func() {
				a.handleMusicStateChanged(ms)
			})
		})
	}

	return a
}

// Close cancels background UI tasks, unsubscribes service listeners, and closes floating windows.
func (a *App) Close() error {
	if a == nil {
		return nil
	}
	if a.closed.Swap(true) {
		return nil
	}
	if a.updaterUnsub != nil {
		a.updaterUnsub()
		a.updaterUnsub = nil
	}
	a.bgCancel()
	if a.floating != nil {
		a.floating.CloseAll()
	}
	a.bgWG.Wait()
	if a.imgLoader != nil {
		a.imgLoader.closeIdle()
	}

	a.uiMu.Lock()
	a.uiCtx = nil
	clear(a.floatCtxs)
	a.pendingUI = nil
	a.uiMu.Unlock()
	return nil
}

// SetClock injects a custom time source for deterministic testing.
func (a *App) SetClock(fn func() time.Time) {
	a.clockMu.Lock()
	if fn == nil {
		a.nowFn = time.Now
	} else {
		a.nowFn = fn
	}
	a.clockMu.Unlock()
}

func (a *App) now() time.Time {
	a.clockMu.RLock()
	fn := a.nowFn
	a.clockMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// FloatingDriver returns the NativeFloatingDriver wired to this App.
func (a *App) FloatingDriver() *NativeFloatingDriver {
	return a.floating
}

// SetOnHideRequest registers the host callback invoked when Esc on empty Home hides the panel.
func (a *App) SetOnHideRequest(fn func()) {
	a.hookMu.Lock()
	a.onHideRequest = fn
	a.hookMu.Unlock()
}

// SetOnPinToggle registers the host callback invoked when the user toggles the top-right Pin button.
func (a *App) SetOnPinToggle(fn func() bool) {
	a.hookMu.Lock()
	a.onPinToggle = fn
	a.hookMu.Unlock()
}

// SetOnThemeApplied registers the host callback invoked when theme preferences change.
func (a *App) SetOnThemeApplied(fn func(theme string)) {
	a.hookMu.Lock()
	a.onThemeApplied = fn
	a.hookMu.Unlock()
}

// SetOnTraySync registers the host callback invoked when login-item or shortcut settings change.
func (a *App) SetOnTraySync(fn func()) {
	a.hookMu.Lock()
	a.onTraySync = fn
	a.hookMu.Unlock()
}

func (a *App) requestHidePanel() {
	a.hookMu.RLock()
	fn := a.onHideRequest
	a.hookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *App) notifyThemeApplied(theme string) {
	a.hookMu.RLock()
	fn := a.onThemeApplied
	a.hookMu.RUnlock()
	if fn != nil {
		fn(theme)
	}
}

func (a *App) notifyTraySync() {
	a.hookMu.RLock()
	fn := a.onTraySync
	a.hookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (a *App) activeUICtx() *ui.Context {
	if a == nil {
		return nil
	}
	a.uiMu.Lock()
	defer a.uiMu.Unlock()
	if a.uiCtx != nil {
		return a.uiCtx
	}
	for _, fc := range a.floatCtxs {
		if fc != nil {
			return fc
		}
	}
	return nil
}

// postUI safely marshals signal mutations onto the mounted UI main thread, buffering bounded
// tasks while unmounted so background service callbacks never race with reactive readers.
func (a *App) postUI(fn func()) {
	if a == nil || fn == nil || a.closed.Load() {
		return
	}

	a.uiMu.Lock()
	if a.closed.Load() {
		a.uiMu.Unlock()
		return
	}

	targetCtx := a.uiCtx
	var extraFloatCtxs []*ui.Context
	for _, fc := range a.floatCtxs {
		if fc == nil {
			continue
		}
		if targetCtx == nil {
			targetCtx = fc
		} else if fc != targetCtx {
			extraFloatCtxs = append(extraFloatCtxs, fc)
		}
	}

	if targetCtx != nil {
		a.uiMu.Unlock()
		targetCtx.Post(func() {
			fn()
			for _, fc := range extraFloatCtxs {
				fc.Post(func() {})
			}
		})
		return
	}

	if len(a.pendingUI) >= maxPendingUITasks {
		copy(a.pendingUI, a.pendingUI[1:])
		a.pendingUI[len(a.pendingUI)-1] = fn
	} else {
		a.pendingUI = append(a.pendingUI, fn)
	}
	a.uiMu.Unlock()
}

func (a *App) registerFloatCtx(winID string, ctx *ui.Context) {
	if a == nil || ctx == nil {
		return
	}
	a.uiMu.Lock()
	a.floatCtxs[winID] = ctx
	var drained []func()
	if a.uiCtx == nil && len(a.pendingUI) > 0 {
		drained = a.pendingUI
		a.pendingUI = nil
	}
	a.uiMu.Unlock()

	if len(drained) > 0 {
		ctx.Post(func() {
			for _, task := range drained {
				if task != nil {
					task()
				}
			}
		})
	}
}

func (a *App) unregisterFloatCtx(winID string, ctx *ui.Context) {
	if a == nil {
		return
	}
	a.uiMu.Lock()
	if cur, ok := a.floatCtxs[winID]; ok && cur == ctx {
		delete(a.floatCtxs, winID)
	}
	a.uiMu.Unlock()
}

func (a *App) scheduleUIAfter(d time.Duration, fn func()) {
	if a == nil || fn == nil || a.closed.Load() {
		return
	}
	a.uiMu.Lock()
	ctx := a.uiCtx
	a.uiMu.Unlock()
	if ctx != nil {
		ctx.After(d, func() {
			if !a.closed.Load() {
				fn()
			}
		})
	}
}

func (a *App) runAsync(fn func()) {
	if a == nil || fn == nil || a.closed.Load() {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		if a.closed.Load() {
			return
		}
		fn()
	}()
}

// RequestRefreshAll rebuilds the "@" target index and schedules a reactive view refresh via postUI.
func (a *App) RequestRefreshAll() {
	if a == nil || a.closed.Load() {
		return
	}
	a.rebuildAtIndexSnapshot()
	a.postUI(func() {
		a.imgLoader.refreshMemoryIcons(a)
		if a.svc.Files != nil {
			a.filesStatus.Set(a.svc.Files.GetStatus())
		}
		a.bumpDataRev()
	})
}

// HandleFilesStatusChange safely receives asynchronous status updates from filesearch.Service.
func (a *App) HandleFilesStatusChange(st filesearch.Status) {
	if a == nil || a.closed.Load() {
		return
	}
	a.postUI(func() {
		now := a.now()
		if st.Indexing {
			if a.indexingSince.IsZero() {
				a.indexingSince = now
				a.scheduleUIAfter(IslandIndexSpinDelay+15*time.Millisecond, func() {
					a.bumpIslandTick()
				})
			}
		} else {
			a.indexingSince = time.Time{}
		}
		a.filesStatus.Set(st)
		a.bumpDataRev()
	})
}

// OpenUpdateCheck switches the UI to Settings and starts a manual update check.
func (a *App) OpenUpdateCheck() {
	if a == nil || a.closed.Load() {
		return
	}
	a.postUI(func() {
		a.exitRunningPlugin()
		a.closeActionPanel()
		a.closeLightbox()
		a.query.Set("")
		a.switchTab(TabSettings)
		a.triggerManualUpdateCheck()
	})
}

// HandleFileDrop converts dropped OS file paths into inline Super Input ContextChips via postUI.
func (a *App) HandleFileDrop(paths []string) {
	if a == nil || len(paths) == 0 || a.closed.Load() {
		return
	}
	droppedChips, _ := ParsePastedContent("", paths, nil, false)
	if len(droppedChips) == 0 {
		return
	}
	a.postUI(func() {
		a.exitRunningPlugin()
		a.closeActionPanel()
		a.closeLightbox()
		a.disarmBackspaceGuard()
		a.dismissClipboardHint()
		a.lastAutoURLChip = nil

		cur := a.chips.Peek()
		merged := make([]ContextChip, 0, len(cur)+len(droppedChips))
		seenPaths := make(map[string]struct{}, len(cur)+len(droppedChips))
		for _, c := range cur {
			if c.FilePath != "" {
				seenPaths[c.FilePath] = struct{}{}
			}
			merged = append(merged, c)
		}
		for _, dc := range droppedChips {
			if dc.FilePath != "" {
				if _, dup := seenPaths[dc.FilePath]; dup {
					continue
				}
				seenPaths[dc.FilePath] = struct{}{}
			}
			merged = append(merged, dc)
		}
		a.chips.Set(merged)
		a.selectedIdx.Set(0)
		a.focusSuperInput()
	})
}

func (a *App) rebuildAtIndexSnapshot() {
	var pluginList []plugins.PluginInfo
	if a.svc.Plugins != nil {
		pluginList = a.svc.Plugins.ListPlugins()
	}
	var projects []vault.VaultProject
	if a.svc.Vault != nil {
		projects, _ = a.svc.Vault.ListProjects("")
	}
	a.atIndex.Rebuild(pluginList, projects)
}

func (a *App) bumpDataRev() {
	a.dataRev.Set(a.dataRev.Peek() + 1)
}

func (a *App) bumpIslandTick() {
	a.islandTick.Set(a.islandTick.Peek() + 1)
}

func (a *App) showReceipt(msg string) {
	clean := strings.TrimSpace(msg)
	if clean == "" {
		return
	}
	now := a.now()
	a.receiptText.Set(clean)
	a.receiptUntil.Set(now.Add(IslandReceiptHold))
	a.scheduleUIAfter(IslandReceiptHold+25*time.Millisecond, func() {
		a.bumpIslandTick()
	})
}

func (a *App) showError(msg string) {
	clean := strings.TrimSpace(msg)
	if clean == "" {
		return
	}
	a.errorText.Set(clean)
}

func (a *App) clearError() {
	a.errorText.Set("")
}

func (a *App) handlePluginViewEmitted(v plugins.PluginView) {
	if v.PluginID == "" {
		return
	}
	curRun := a.runningPluginID.Peek()
	if curRun == v.PluginID {
		a.applyPluginViewToSignals(v)
	}
}

func (a *App) applyPluginViewToSignals(v plugins.PluginView) {
	a.activePluginView.Set(v)
	if v.Search != nil && a.pluginSearchText.Peek() != v.Search.Value {
		a.pluginSearchText.Set(v.Search.Value)
	}
	if v.Editor != nil && a.pluginEditorText.Peek() != v.Editor.Value {
		a.pluginEditorText.Set(v.Editor.Value)
	}
	if len(v.Items) == 0 {
		a.pluginSelectedIdx.Set(0)
	} else if cur := a.pluginSelectedIdx.Peek(); cur >= len(v.Items) {
		a.pluginSelectedIdx.Set(len(v.Items) - 1)
	}
}

func (a *App) handleMusicStateChanged(ms plugins.MusicState) {
	now := a.now()
	pausedAt := TrackMusicPauseTimestamp(a.musicPausedAt.Peek(), a.prevMusicPlaying, ms, now)
	wasActive := a.prevMusicPlaying
	isActive := ms.Playing || ms.Loading
	a.prevMusicPlaying = isActive
	a.musicPausedAt.Set(pausedAt)
	a.musicState.Set(ms)

	if a.floating != nil {
		a.floating.syncScrubFromMusicState(ms, now)
	}

	if wasActive && !isActive && !pausedAt.IsZero() {
		a.scheduleUIAfter(IslandMusicPauseHold+50*time.Millisecond, func() {
			a.bumpIslandTick()
		})
	}
}

func (a *App) currentSettingsConfig() settings.Config {
	if a.svc.Settings != nil {
		return a.svc.Settings.CurrentConfig()
	}
	return settings.DefaultConfig()
}

func (a *App) switchTab(nextTab string) {
	if nextTab == "" {
		nextTab = TabApps
	}
	// Always close drawers from any previous tab so background drawers never trap Esc.
	a.closeAllDrawers()
	a.disarmBackspaceGuard()
	a.dismissClipboardHint()
	a.tab.Set(nextTab)
	a.selectedIdx.Set(0)
}

func (a *App) closeAllDrawers() {
	a.drawerFilesRoots.Set(false)
	a.drawerVaultProjects.Set(false)
	a.drawerVaultArchive.Set(false)
	a.drawerTodoAttachID.Set("")
	a.drawerFavImport.Set(false)
	a.drawerPluginInstall.Set(false)
}

func (a *App) hasActiveDrawer() bool {
	switch a.tab.Peek() {
	case TabFiles:
		return a.drawerFilesRoots.Peek()
	case TabVault:
		return a.drawerVaultProjects.Peek() || a.drawerVaultArchive.Peek()
	case TabTodo:
		return a.drawerTodoAttachID.Peek() != ""
	case TabFavorites:
		return a.drawerFavImport.Peek()
	case TabPlugins:
		return a.drawerPluginInstall.Peek()
	default:
		return false
	}
}

func (a *App) closeActiveTabDrawer() bool {
	switch a.tab.Peek() {
	case TabFiles:
		if a.drawerFilesRoots.Peek() {
			a.drawerFilesRoots.Set(false)
			a.focusSuperInput()
			return true
		}
	case TabVault:
		if a.drawerVaultArchive.Peek() {
			a.drawerVaultArchive.Set(false)
			a.focusSuperInput()
			return true
		}
		if a.drawerVaultProjects.Peek() {
			a.drawerVaultProjects.Set(false)
			a.focusSuperInput()
			return true
		}
	case TabTodo:
		if a.drawerTodoAttachID.Peek() != "" {
			a.drawerTodoAttachID.Set("")
			a.focusSuperInput()
			return true
		}
	case TabFavorites:
		if a.drawerFavImport.Peek() {
			a.drawerFavImport.Set(false)
			a.focusSuperInput()
			return true
		}
	case TabPlugins:
		if a.drawerPluginInstall.Peek() {
			a.drawerPluginInstall.Set(false)
			a.focusSuperInput()
			return true
		}
	}
	return false
}

func (a *App) disarmBackspaceGuard() {
	a.backspaceGuard.Disarm()
	if a.armedChipID.Peek() != "" {
		a.armedChipID.Set("")
	}
}

func (a *App) dismissClipboardHint() {
	if a.clipHintVisible.Peek() {
		a.clipHintVisible.Set(false)
	}
	a.clipHintChips = nil
}

func (a *App) acceptClipboardHint() {
	if !a.clipHintVisible.Peek() || len(a.clipHintChips) == 0 {
		a.dismissClipboardHint()
		return
	}
	chipsCopy := make([]ContextChip, len(a.clipHintChips))
	copy(chipsCopy, a.clipHintChips)
	a.dismissClipboardHint()
	a.disarmBackspaceGuard()
	a.chips.Set(chipsCopy)
	a.selectedIdx.Set(0)
	a.focusSuperInput()
}

func (a *App) focusSuperInput() {
	if a.superInputEl != nil && a.superInputEl.Valid() {
		a.superInputEl.Focus()
	}
}

func (a *App) enterPlugin(pluginID, featureCode, payload string) {
	if a.svc.Plugins == nil || strings.TrimSpace(pluginID) == "" {
		return
	}
	cleanID := strings.TrimSpace(pluginID)
	a.closeAllDrawers()
	a.disarmBackspaceGuard()
	a.dismissClipboardHint()
	a.runningPluginID.Set(cleanID)
	a.pluginSelectedIdx.Set(0)

	v, err := a.svc.Plugins.Enter(cleanID, featureCode, payload)
	if err != nil {
		a.runningPluginID.Set("")
		a.showError(err.Error())
		return
	}
	a.applyPluginViewToSignals(v)

	// If entering with a non-empty query primed an inline search bar without blocking on network I/O,
	// kick off the actual search asynchronously via dispatchPluginSearch.
	if strings.TrimSpace(payload) != "" && v.Search != nil && strings.TrimSpace(v.Search.Value) != "" && len(v.Items) == 0 {
		a.dispatchPluginSearch(cleanID, v.Search.Value)
	}
}

func (a *App) exitRunningPlugin() {
	if a.runningPluginID.Peek() == "" {
		return
	}
	a.runningPluginID.Set("")
	a.activePluginView.Set(plugins.PluginView{})
	a.pluginSearchText.Set("")
	a.pluginEditorText.Set("")
	a.pluginSelectedIdx.Set(0)
	a.focusSuperInput()
}

func (a *App) openLightbox(att todo.Attachment) {
	if att.PreviewURL == "" && att.Target == "" {
		return
	}
	a.closeActionPanel()
	a.lightboxAtt.Set(att)
	a.lightboxOpen.Set(true)
}

func (a *App) closeLightbox() {
	if a.lightboxOpen.Peek() {
		a.lightboxOpen.Set(false)
	}
	a.focusSuperInput()
}

func (a *App) openActionPanel(targetID, title string, items []ActionItem) {
	if len(items) == 0 {
		return
	}
	a.actionTargetID = targetID
	a.actionPanelTitle.Set(title)
	a.actionIndex.Rebuild(items)
	a.actionQuery.Set("")
	a.actionSelectedIdx.Set(0)
	a.confirmGuard.Reset()
	a.confirmArmedActionID.Set("")
	a.actionRev.Set(a.actionRev.Peek() + 1)
	a.actionPanelOpen.Set(true)
}

func (a *App) closeActionPanel() {
	a.confirmGuard.Reset()
	a.confirmArmedActionID.Set("")
	a.actionQuery.Set("")
	if a.actionPanelOpen.Peek() {
		a.actionPanelOpen.Set(false)
	}
	a.focusSuperInput()
}

func (a *App) pushUndo(e undoEntry) {
	now := a.now()
	valid := a.undoStack[:0]
	for _, existing := range a.undoStack {
		if now.Before(existing.expiresAt) {
			valid = append(valid, existing)
		}
	}
	if len(valid) >= maxUndoEntries {
		copy(valid, valid[1:])
		valid = valid[:maxUndoEntries-1]
	}
	e.expiresAt = now.Add(undoRetentionWindow)
	a.undoStack = append(valid, e)
}

func (a *App) popValidUndo() (undoEntry, bool) {
	now := a.now()
	for len(a.undoStack) > 0 {
		lastIdx := len(a.undoStack) - 1
		top := a.undoStack[lastIdx]
		a.undoStack = a.undoStack[:lastIdx]
		if now.Before(top.expiresAt) {
			return top, true
		}
	}
	return undoEntry{}, false
}

func (a *App) handleSuperInputPaste(pastedText string) bool {
	var files []string
	var imgPNG []byte

	if ctx := a.activeUICtx(); ctx != nil {
		d := ctx.Clipboard().Data(transfer.FileList, transfer.URIList, transfer.Text, transfer.PNG)
		if fList, err := d.Files(); err == nil && len(fList) > 0 {
			files = fList
		}
		if len(files) == 0 && strings.TrimSpace(pastedText) == "" {
			if pngBytes, err := d.Read(transfer.PNG); err == nil && len(pngBytes) > 0 {
				imgPNG = pngBytes
			}
		}
	}

	if len(files) == 0 && strings.TrimSpace(pastedText) == "" && len(imgPNG) == 0 && a.svc.Todo != nil {
		if clip, err := a.svc.Todo.PeekClipboard(); err == nil {
			files = clip.Files
			if strings.TrimSpace(pastedText) == "" {
				pastedText = clip.Text
			}
			if len(files) == 0 && strings.TrimSpace(pastedText) == "" {
				imgPNG = clip.ImagePNG
			}
		}
	}

	newChips, remainText := ParsePastedContent(pastedText, files, imgPNG, false)
	a.disarmBackspaceGuard()
	a.dismissClipboardHint()

	if len(newChips) == 0 {
		a.lastAutoURLChip = nil
		return false
	}

	prevQuery := a.query.Peek()
	curChips := a.chips.Peek()
	merged := make([]ContextChip, 0, len(curChips)+len(newChips))
	merged = append(merged, curChips...)
	merged = append(merged, newChips...)
	a.chips.Set(merged)
	a.selectedIdx.Set(0)

	nextQuery := prevQuery
	if remainText != "" {
		if strings.TrimSpace(prevQuery) == "" {
			nextQuery = remainText
		} else {
			nextQuery = strings.TrimSpace(prevQuery) + " " + remainText
		}
	}
	if nextQuery != prevQuery {
		a.query.Set(nextQuery)
	}

	allURL := len(newChips) > 0
	chipIDs := make([]string, 0, len(newChips))
	for _, c := range newChips {
		if c.Kind != ChipKindURL {
			allURL = false
		}
		chipIDs = append(chipIDs, c.ID)
	}
	if allURL && strings.TrimSpace(pastedText) != "" {
		restore := pastedText
		if prevQuery != "" {
			restore = prevQuery + pastedText
		}
		a.lastAutoURLChip = &autoURLPasteRecord{
			restoreQuery:    restore,
			queryAfterPaste: nextQuery,
			chipIDs:         chipIDs,
		}
	} else {
		a.lastAutoURLChip = nil
	}

	return true
}

func (a *App) peekClipboardForSummonHint() ([]ContextChip, string, string) {
	var text string
	var files []string
	var imgPNG []byte

	if a.svc.Todo != nil {
		if clip, err := a.svc.Todo.PeekClipboard(); err == nil {
			text = clip.Text
			files = clip.Files
			imgPNG = clip.ImagePNG
		}
	}
	if len(files) == 0 && strings.TrimSpace(text) == "" && len(imgPNG) == 0 {
		if ctx := a.activeUICtx(); ctx != nil {
			d := ctx.Clipboard().Data(transfer.FileList, transfer.URIList, transfer.Text, transfer.PNG)
			files, _ = d.Files()
			text = ctx.Clipboard().Text()
			if len(files) == 0 && strings.TrimSpace(text) == "" {
				imgPNG, _ = d.Read(transfer.PNG)
			}
		}
	}

	chips, _ := ParsePastedContent(text, files, imgPNG, false)
	if len(chips) == 0 {
		return nil, "", ""
	}

	h := sha256.New()
	for _, c := range chips {
		h.Write([]byte(c.Kind))
		h.Write([]byte{0})
		h.Write([]byte(c.FilePath))
		h.Write([]byte{0})
		h.Write([]byte(c.URL))
		h.Write([]byte{0})
		if len(c.ImageBytes) > 0 {
			sample := c.ImageBytes
			if len(sample) > 512 {
				sample = sample[:512]
			}
			h.Write(sample)
			h.Write([]byte(strconv.Itoa(len(c.ImageBytes))))
		}
	}
	fingerprint := hex.EncodeToString(h.Sum(nil))

	var summary string
	switch chips[0].Kind {
	case ChipKindFile:
		if len(chips) == 1 {
			summary = "检测到剪贴板文件「" + truncateValidRunes(chips[0].Label, 24) + "」 · 点此一键转为胶囊"
		} else {
			summary = fmt.Sprintf("检测到剪贴板 %d 个文件 · 点此一键转为胶囊", len(chips))
		}
	case ChipKindImage:
		summary = "检测到剪贴板截图（" + chips[0].Subtitle + "） · 点此一键转为胶囊"
	case ChipKindURL:
		summary = "检测到剪贴板链接「" + truncateValidRunes(chips[0].Label, 28) + "」 · 点此一键转为胶囊"
	default:
		summary = "检测到剪贴板内容 · 点此一键转为胶囊"
	}
	return chips, fingerprint, summary
}

func (a *App) currentSmartIntents() []SmartIntent {
	chips := a.chips.Peek()
	if len(chips) == 0 {
		return nil
	}
	q := a.query.Peek()
	if _, _, atActive := a.atIndex.Match(q); atActive {
		return nil
	}
	return a.buildSmartIntentsWithState(chips, q)
}

func (a *App) buildSmartIntentsWithState(chips []ContextChip, noteText string) []SmartIntent {
	var projects []vault.VaultProject
	if a.svc.Vault != nil {
		allProjs, _ := a.svc.Vault.ListProjects("")
		lockedID := a.vaultProjectFilter.Peek()
		if lockedID != "" {
			for _, p := range allProjs {
				if p.ID == lockedID {
					projects = append(projects, p)
				}
			}
			for _, p := range allProjs {
				if p.ID != lockedID {
					projects = append(projects, p)
				}
			}
		} else {
			projects = allProjs
		}
	}
	var suggestFn func(projID, srcPath string) string
	if a.svc.Vault != nil {
		suggestFn = a.svc.Vault.SuggestVersion
	}
	return BuildSmartIntents(chips, noteText, projects, suggestFn)
}

const asyncVaultArchiveThresholdBytes = 8 * 1024 * 1024

func (a *App) executeVaultArchiveRequests(reqs []vault.FileInRequest, projectID, projectName string, onAccepted func()) {
	if a.svc.Vault == nil || len(reqs) == 0 {
		return
	}
	var totalBytes int64
	for _, r := range reqs {
		if info, err := os.Stat(r.SourcePath); err == nil && !info.IsDir() {
			totalBytes += info.Size()
		}
	}

	formatReceipt := func(lastDoc vault.VaultDoc, count int) string {
		if count == 1 {
			if projectName != "" {
				return fmt.Sprintf("已归档 %s v%s 至 %s", lastDoc.DocName, lastDoc.ActiveVersionLabel, projectName)
			}
			return fmt.Sprintf("已归档 %s v%s", lastDoc.DocName, lastDoc.ActiveVersionLabel)
		}
		if projectName != "" {
			return fmt.Sprintf("已批量归档 %d 个文件至 %s", count, projectName)
		}
		return fmt.Sprintf("已批量归档 %d 个文件", count)
	}

	// Fast synchronous path for regular office documents (<= 8 MiB); offload large binaries asynchronously.
	if totalBytes <= asyncVaultArchiveThresholdBytes {
		var lastDoc vault.VaultDoc
		for _, r := range reqs {
			doc, err := a.svc.Vault.FileIn(r)
			if err != nil {
				a.showError(err.Error())
				return
			}
			lastDoc = doc
		}
		if onAccepted != nil {
			onAccepted()
		}
		a.bumpDataRev()
		a.showReceipt(formatReceipt(lastDoc, len(reqs)))
		return
	}

	if onAccepted != nil {
		onAccepted()
	}
	a.showReceipt("正在后台归档大文件…")
	reqsCopy := append([]vault.FileInRequest(nil), reqs...)
	a.runAsync(func() {
		var lastDoc vault.VaultDoc
		for _, r := range reqsCopy {
			doc, err := a.svc.Vault.FileIn(r)
			if err != nil {
				a.postUI(func() {
					a.showError(err.Error())
				})
				return
			}
			lastDoc = doc
		}
		msg := formatReceipt(lastDoc, len(reqsCopy))
		a.postUI(func() {
			if projectID != "" {
				a.vaultProjectFilter.Set(projectID)
			}
			a.bumpDataRev()
			a.showReceipt(msg)
		})
	})
}

func sanitizeConflictMessageForOS(msg string) string {
	out := strings.TrimSpace(msg)
	if CurrentPlatform() == "darwin" {
		out = strings.ReplaceAll(out, "CmdOrCtrl", "Cmd")
		out = strings.ReplaceAll(out, "CommandOrControl", "Cmd")
	} else {
		out = strings.ReplaceAll(out, "CmdOrCtrl", "Ctrl")
		out = strings.ReplaceAll(out, "CommandOrControl", "Ctrl")
	}
	return out
}

func (a *App) executeSmartIntent(intent SmartIntent) {
	switch intent.Kind {
	case IntentArchiveCopy, IntentArchiveMove:
		if a.svc.Vault == nil {
			a.showError("归档服务尚未就绪")
			return
		}
		var reqs []vault.FileInRequest
		for _, c := range intent.Chips {
			if c.FilePath == "" {
				continue
			}
			reqs = append(reqs, vault.FileInRequest{
				ProjectID:  intent.ProjectID,
				SourcePath: c.FilePath,
				Note:       intent.NoteText,
				Move:       intent.MoveSource,
			})
		}
		if len(reqs) == 0 {
			return
		}
		a.executeVaultArchiveRequests(reqs, intent.ProjectID, intent.ProjectName, func() {
			a.clearChipsAndQuery()
			a.vaultProjectFilter.Set(intent.ProjectID)
			a.switchTab(TabVault)
		})

	case IntentArchiveNewProject:
		firstFile := ""
		for _, c := range intent.Chips {
			if c.FilePath != "" {
				firstFile = c.FilePath
				break
			}
		}
		a.clearChipsAndQuery()
		a.startArchiveFileFlow(firstFile)

	case IntentTodoWithFiles:
		if a.svc.Todo == nil {
			a.showError("待办服务尚未就绪")
			return
		}
		var paths []string
		for _, c := range intent.Chips {
			if c.FilePath != "" {
				paths = append(paths, c.FilePath)
			}
		}
		item, err := a.svc.Todo.AddFiles(paths, intent.NoteText, "")
		if err != nil {
			a.showError(err.Error())
			return
		}
		a.clearChipsAndQuery()
		a.switchTab(TabTodo)
		a.bumpDataRev()
		a.showReceipt("已加入待办：" + truncateValidRunes(item.Title, 22))

	case IntentTodoWithImage:
		if a.svc.Todo == nil {
			a.showError("待办服务尚未就绪")
			return
		}
		title := strings.TrimSpace(intent.NoteText)
		if title == "" {
			title = "剪贴板截图待办"
		}
		item, err := a.svc.Todo.Add(title, "", "clipboard", "")
		if err != nil {
			a.showError(err.Error())
			return
		}
		for idx, c := range intent.Chips {
			if len(c.ImageBytes) == 0 {
				continue
			}
			lbl := fmt.Sprintf("剪贴板截图_%d.png", idx+1)
			if len(intent.Chips) == 1 {
				lbl = "剪贴板截图.png"
			}
			if _, aErr := a.svc.Todo.AttachImageBytes(item.ID, lbl, c.ImageBytes); aErr != nil {
				a.showError(aErr.Error())
				return
			}
		}
		a.clearChipsAndQuery()
		a.switchTab(TabTodo)
		a.bumpDataRev()
		a.showReceipt("已保存截图待办：" + truncateValidRunes(title, 20))

	case IntentFavoriteSave:
		if a.svc.Favorites == nil {
			a.showError("收藏服务尚未就绪")
			return
		}
		var urls []string
		for _, c := range intent.Chips {
			if c.URL != "" {
				urls = append(urls, c.URL)
			}
		}
		rawJoined := strings.Join(urls, "\n")
		note := intent.NoteText
		allowOther := a.currentSettingsConfig().AllowAnyWebFav
		a.clearChipsAndQuery()
		a.switchTab(TabFavorites)
		// Add asynchronously if remote fetch is enabled so UI never blocks, or run via runAsync + postUI.
		a.runAsync(func() {
			sum, _, err := a.svc.Favorites.AddFromText(rawJoined, note, allowOther)
			a.postUI(func() {
				if err != nil {
					a.showError(err.Error())
					return
				}
				a.bumpDataRev()
				if sum.Added > 0 {
					a.showReceipt(fmt.Sprintf("已收入收藏箱（新增 %d 条）", sum.Added))
				} else if sum.Updated > 0 {
					a.showReceipt("已更新已有收藏备注")
				} else {
					a.showReceipt("链接已在收藏箱中")
				}
			})
		})

	case IntentTodoWithURL:
		if a.svc.Todo == nil || len(intent.Chips) == 0 {
			return
		}
		first := intent.Chips[0]
		title := strings.TrimSpace(intent.NoteText)
		if title == "" {
			title = first.Label
		}
		todoID, err := a.svc.Todo.CreateTodoWithURL(title, "", "url", first.URL, first.Label, first.URL)
		if err != nil {
			a.showError(err.Error())
			return
		}
		for _, extra := range intent.Chips[1:] {
			if extra.URL != "" {
				_, _ = a.svc.Todo.AttachURL(todoID, extra.Label, extra.URL)
			}
		}
		a.clearChipsAndQuery()
		a.switchTab(TabTodo)
		a.bumpDataRev()
		a.showReceipt("已记为链接待办：" + truncateValidRunes(title, 20))
	}
}

func (a *App) clearChipsAndQuery() {
	a.disarmBackspaceGuard()
	a.lastAutoURLChip = nil
	a.chips.Set(nil)
	a.query.Set("")
	a.selectedIdx.Set(0)
}

func tabBadgeName(tab string) string {
	switch tab {
	case TabFiles:
		return "文件"
	case TabVault:
		return "归档"
	case TabTodo:
		return "待办"
	case TabFavorites:
		return "收藏"
	case TabPlugins:
		return "插件"
	case TabSettings:
		return "设置"
	default:
		return ""
	}
}

func superInputPlaceholder(tab string, hasChips bool, runningPlugin string) string {
	if runningPlugin != "" {
		return "插件运行中 · 按 Esc 返回主面板"
	}
	if hasChips {
		return "输入补充备注或说明，按 ↵ 一步执行推荐动作（或输入 @项目 直接归档）…"
	}
	switch tab {
	case TabFiles:
		return "搜索本地文件名、拼音首字母或扩展名（输入 / 切模块）…"
	case TabVault:
		return "搜索归档文档、项目或版本号（支持 @项目 筛选）…"
	case TabTodo:
		return "搜索待办事项，或输入新事项按 ↵ 直接创建…"
	case TabFavorites:
		return "搜索收藏标题、作者、备注或平台…"
	case TabPlugins:
		return "搜索已安装插件名称或触发词…"
	case TabSettings:
		return "偏好设置与软件更新（按 Esc 返回首页）…"
	default:
		return "搜索应用、输入 / 切换模块、输入 @ 唤起插件与项目，或直接粘贴文件/截图/链接…"
	}
}

// MainView mounts the complete MyBox pure-Go Native UI tree.
func (a *App) MainView() {
	ctx := ui.Current()
	if ctx != nil {
		ctx.SetThemes(MyBoxLightTheme(), MyBoxDarkTheme())
		a.uiMu.Lock()
		a.uiCtx = ctx
		var drained []func()
		if len(a.pendingUI) > 0 {
			drained = a.pendingUI
			a.pendingUI = nil
		}
		a.uiMu.Unlock()

		if len(drained) > 0 {
			ctx.Post(func() {
				for _, task := range drained {
					if task != nil {
						task()
					}
				}
			})
		}

		ui.OnCleanup(func() {
			a.uiMu.Lock()
			if a.uiCtx == ctx {
				a.uiCtx = nil
			}
			a.uiMu.Unlock()
		})
	}

	// Synchronize explicit light/dark/system theme preference with the UI Context.
	ui.Watch(a.themeMode.Get, func(mode, _ string) {
		c := ui.Current()
		if c == nil {
			return
		}
		switch mode {
		case settings.ThemeLight:
			c.SetTheme(MyBoxLightTheme())
		case settings.ThemeDark:
			c.SetTheme(MyBoxDarkTheme())
		default:
			c.SetTheme(nil)
		}
	})

	// Ensure closing the Action Panel by backdrop click or Esc resets two-stage confirmation locks.
	ui.Watch(a.actionPanelOpen.Get, func(open, prev bool) {
		if !open && prev {
			a.confirmGuard.Reset()
			a.confirmArmedActionID.Set("")
			a.actionQuery.Set("")
		}
	})

	// Persistent reactive preference watchers (bound once so toggling switches in Settings persists cleanly).
	a.installSettingsWatchers()

	listSel := ui.NewSelector(a.selectedIdx)
	overlaySel := ui.NewSelector(a.overlaySelectedIdx)
	actionSel := ui.NewSelector(a.actionSelectedIdx)
	pluginSel := ui.NewSelector(a.pluginSelectedIdx)

	ui.Column().Style(
		s.Width(s.Fill),
		s.Height(s.Fill),
		s.Background(s.Palette.Background),
	).Focusable().OnFileDrop(a.HandleFileDrop).OnKey(func(ev ui.KeyEvent) bool {
		return a.HandleKeyEvent(ev, keySourceRoot)
	}).Children(func() {
		// 1. Top Super Input Bar
		a.renderSuperInputBar()
		Hairline()

		// 2. Smart Context Layer + Active Main Body (occupies remaining height)
		ui.Column().Style(
			s.Width(s.Fill),
			s.Grow(1),
			s.MinHeight(s.Px(0)),
		).Children(func() {
			a.renderSmartMiddleLayer(listSel, overlaySel, pluginSel)
		})

		Hairline()
		// 3. Bottom Dynamic Status Island + Adaptive Shortcut Hints
		a.renderBottomIslandBar()

		// 4. Modal Overlays: Unified Action Panel & High-Res Image Lightbox
		a.renderActionPanelDialog(actionSel)
		a.renderImageLightboxDialog()
	})
}

func (a *App) renderSuperInputBar() {
	ui.Row().Style(
		s.Width(s.Fill),
		s.MinHeight(s.Px(52)),
		s.PaddingX(12),
		s.PaddingY(8),
		s.Gap(8),
		s.Align(s.Center),
		s.Shrink(0),
	).Children(func() {
		// Left active module capsule + inline context chips
		ui.Dynamic(func() {
			curTab := a.tab.Get()
			runPID := a.runningPluginID.Get()
			curChips := a.chips.Get()
			armedID := a.armedChipID.Get()

			if runPID != "" {
				pTitle := runPID
				if pv := a.activePluginView.Get(); strings.TrimSpace(pv.Title) != "" {
					pTitle = pv.Title
				}
				renderDismissibleModuleChip("插件 · "+pTitle, func() {
					a.exitRunningPlugin()
				})
			} else if badge := tabBadgeName(curTab); badge != "" {
				renderDismissibleModuleChip(badge, func() {
					a.switchTab(TabApps)
					a.focusSuperInput()
				})
			}

			for i := range curChips {
				chip := curChips[i]
				chipID := chip.ID
				if chipID == "" {
					chipID = "__chip_" + strconv.Itoa(i)
				}
				isArmed := armedID != "" && armedID == chipID
				renderInlineContextChip(chip, isArmed, func() {
					a.removeContextChipByID(chip.ID, i)
				})
			}
		})

		// Primary text input
		inp := ui.TextInput(a.query).
			Placeholder(func() string {
				return superInputPlaceholder(
					a.tab.Get(),
					len(a.chips.Get()) > 0,
					a.runningPluginID.Get(),
				)
			}).
			ReadOnly(func() bool {
				return a.lightboxOpen.Get() || a.actionPanelOpen.Get()
			})
		inp.AutoFocus()

		inp.Style(
			s.Grow(1),
			s.MinWidth(s.Px(90)),
			s.FontSize(15),
			s.BorderWidth(0),
			s.Background(s.Transparent),
		)

		inp.OnChange(func() {
			q := a.query.Peek()
			a.backspaceGuard.OnTextChange(q)
			a.disarmBackspaceGuard()
			a.dismissClipboardHint()
			if a.lastAutoURLChip != nil && q != a.lastAutoURLChip.queryAfterPaste {
				a.lastAutoURLChip = nil
			}
			a.selectedIdx.Set(0)
			a.overlaySelectedIdx.Set(0)
		})

		inp.OnPaste(func(text string) bool {
			return a.handleSuperInputPaste(text)
		})

		inp.OnKey(func(ev ui.KeyEvent) bool {
			if inp.Composing() {
				return false
			}
			return a.HandleKeyEvent(ev, keySourceSuperInput)
		})

		a.superInputEl = inp

		// Right compact Pin toggle & Actions button
		ui.Dynamic(func() {
			isPinned := a.pinned.Get()
			narrow := isCurrentWindowNarrow()

			pinLabel := "固定"
			if isPinned {
				pinLabel = "已固定"
			}
			pinTone := colorNeutralSoftBg
			pinFg := s.Palette.TextMuted
			if isPinned {
				pinTone = colorFocusSoftBg
				pinFg = colorFocusBlue
			}

			ui.Row().Style(
				s.Height(s.Px(26)),
				s.PaddingX(8),
				s.Radius(6),
				s.Background(pinTone),
				s.Align(s.Center),
				s.Shrink(0),
				s.Cursor(s.CursorPointer),
			).OnClick(func() {
				a.togglePinState()
			}).Children(func() {
				ui.Text(pinLabel).Style(
					s.FontSize(11),
					s.FontWeight(s.Medium),
					s.TextColor(pinFg),
					s.SingleLine(true),
				)
			})

			if !narrow {
				ui.Row().Style(
					s.Height(s.Px(26)),
					s.PaddingX(8),
					s.Gap(4),
					s.Radius(6),
					s.Background(colorNeutralSoftBg),
					s.Align(s.Center),
					s.Shrink(0),
					s.Cursor(s.CursorPointer),
				).OnClick(func() {
					a.openActionPanelForCurrentSelection()
				}).Children(func() {
					ui.Text("动作").Style(
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
					ui.Text(FormatModShortcut("K")).Style(
						s.FontSize(11),
						s.FontWeight(s.Medium),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				})
			}
		})
	})
}

func renderDismissibleModuleChip(label string, onDismiss func()) {
	ui.Row().Style(
		s.Height(s.Px(26)),
		s.PaddingX(8),
		s.Gap(5),
		s.Radius(6),
		s.Background(colorFocusSoftBg),
		s.Align(s.Center),
		s.Shrink(0),
		s.Cursor(s.CursorPointer),
	).OnClick(onDismiss).Children(func() {
		ui.Text(label).Style(
			s.FontSize(12),
			s.FontWeight(s.Semibold),
			s.TextColor(colorFocusBlue),
			s.SingleLine(true),
		)
		ui.Text("×").Style(
			s.FontSize(12),
			s.TextColor(colorFocusBlue),
			s.SingleLine(true),
		)
	})
}

func renderInlineContextChip(chip ContextChip, isArmed bool, onRemove func()) {
	bg := colorNeutralSoftBg
	fg := s.Palette.Text
	borderW := float32(0)
	if isArmed {
		bg = colorDangerSoftBg
		fg = colorDanger
		borderW = 1
	}

	prefix := "文件"
	switch chip.Kind {
	case ChipKindImage:
		prefix = "截图"
	case ChipKindURL:
		prefix = platformBadgeName(chip.Platform)
	}

	displayText := prefix + ": " + truncateValidRunes(chip.Label, 18)
	if isArmed {
		displayText = displayText + " · 再按 ⌫ 删除"
	}

	ui.Row().Style(
		s.Height(s.Px(26)),
		s.PaddingX(8),
		s.Gap(5),
		s.Radius(6),
		s.Background(bg),
		s.BorderWidth(borderW),
		s.BorderColor(colorDanger),
		s.Align(s.Center),
		s.Shrink(0),
	).Children(func() {
		ui.Text(displayText).Style(
			s.FontSize(12),
			s.FontWeight(s.Medium),
			s.TextColor(fg),
			s.SingleLine(true),
		)
		ui.Row().Style(
			s.PaddingX(2),
			s.Cursor(s.CursorPointer),
		).OnClick(onRemove).Children(func() {
			ui.Text("×").Style(
				s.FontSize(12),
				s.TextColor(s.Palette.TextMuted),
				s.SingleLine(true),
			)
		})
	})
}

func (a *App) removeContextChipByID(id string, fallbackIdx int) {
	cur := a.chips.Peek()
	if len(cur) == 0 {
		return
	}
	next := make([]ContextChip, 0, len(cur)-1)
	removed := false
	for i, c := range cur {
		if !removed && ((id != "" && c.ID == id) || (id == "" && i == fallbackIdx)) {
			removed = true
			continue
		}
		next = append(next, c)
	}
	a.disarmBackspaceGuard()
	a.lastAutoURLChip = nil
	a.chips.Set(next)
	a.selectedIdx.Set(0)
}

func (a *App) togglePinState() {
	a.hookMu.RLock()
	fn := a.onPinToggle
	a.hookMu.RUnlock()
	if fn != nil {
		a.pinned.Set(fn())
		return
	}
	a.pinned.Set(!a.pinned.Peek())
}

// renderSmartMiddleLayer enforces strict visual priority underneath Super Input:
//  1. 5-second non-intrusive clipboard summon strip (when active & query empty & no chips)
//  2. "/" slash command overlay
//  3. "@" plugin & vault project overlay
//  4. One-Enter context-chip SmartIntent recommendations
//  5. Active view body (running plugin view or current tab view)
func (a *App) renderSmartMiddleLayer(listSel, overlaySel, pluginSel *ui.Selector[int]) {
	// 1. Non-intrusive 5-second clipboard light hint bar
	ui.Dynamic(func() {
		showHint := a.clipHintVisible.Get()
		q := a.query.Get()
		chips := a.chips.Get()
		runPID := a.runningPluginID.Get()
		if !showHint || q != "" || len(chips) > 0 || runPID != "" {
			return
		}
		label := a.clipHintLabel.Get()
		ui.Row().Style(
			s.Width(s.Fill),
			s.PaddingX(14),
			s.PaddingY(7),
			s.Gap(8),
			s.Background(colorFocusSoftBg),
			s.Align(s.Center),
			s.Justify(s.SpaceBetween),
			s.Shrink(0),
		).Children(func() {
			ui.Row().Style(
				s.Grow(1),
				s.MinWidth(s.Px(0)),
				s.Cursor(s.CursorPointer),
			).OnClick(func() {
				a.acceptClipboardHint()
			}).Children(func() {
				ui.Text(label).Style(
					s.FontSize(12),
					s.FontWeight(s.Medium),
					s.TextColor(colorFocusBlue),
					s.SingleLine(true),
				)
			})
			ui.Row().Style(
				s.PaddingX(4),
				s.Cursor(s.CursorPointer),
			).OnClick(func() {
				a.dismissClipboardHint()
			}).Children(func() {
				ui.Text("忽略").Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			})
		})
		Hairline()
	})

	// 2..5 Scrollable priority view body
	ui.ScrollView().Style(
		s.Width(s.Fill),
		s.Grow(1),
		s.MinHeight(s.Px(0)),
	).Children(func() {
		ui.Column().Style(
			s.Width(s.Fill),
			s.Padding(8),
			s.Gap(4),
		).Children(func() {
			ui.Dynamic(func() {
				runPID := a.runningPluginID.Get()
				q := a.query.Get()
				chips := a.chips.Get()
				curTab := a.tab.Get()
				_ = a.dataRev.Get()

				if runPID != "" {
					a.renderRunningPluginView(pluginSel)
					return
				}

				// Priority 2: "/" slash commands (when no chips attached)
				if len(chips) == 0 {
					if slashItems, slashActive := MatchSlashCommands(q); slashActive {
						a.renderSlashOverlay(slashItems, overlaySel)
						return
					}
				}

				// Priority 3: "@" plugin & archive project selector (supports attached file chips for direct project archive!)
				if atTargets, atPayload, atActive := a.atIndex.Match(q); atActive {
					a.renderAtOverlay(atTargets, atPayload, len(chips) > 0, overlaySel)
					return
				}

				// Priority 4: One-Enter SmartIntent recommendations when context chips exist
				if len(chips) > 0 {
					intents := a.buildSmartIntentsWithState(chips, q)
					a.renderSmartIntentsList(intents, listSel)
					return
				}

				// Priority 5: Active module view
				switch curTab {
				case TabFiles:
					a.renderFilesView(q, listSel)
				case TabVault:
					a.renderVaultView(q, listSel)
				case TabTodo:
					a.renderTodoView(q, listSel)
				case TabFavorites:
					a.renderFavoritesView(q, listSel)
				case TabPlugins:
					a.renderPluginsCenterView(q, listSel)
				case TabSettings:
					a.renderSettingsView()
				default:
					a.renderAppsHomeView(q, listSel)
				}
			})
		})
	})
}

func (a *App) renderSlashOverlay(items []SlashCommand, sel *ui.Selector[int]) {
	SectionHeader("斜杠快捷指令", fmt.Sprintf("共 %d 项", len(items)))
	if len(items) == 0 {
		EmptyStateBox("未匹配到斜杠指令", "支持 /yy 应用、/wj 文件、/gd 归档、/db 待办、/sc 收藏、/cj 插件、/gx 更新、/sz 设置")
		return
	}
	for i := range items {
		cmd := items[i]
		rowIdx := i
		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.overlaySelectedIdx.Set(rowIdx)
			a.executeSlashCommand(cmd)
		}).Children(func() {
			PillBadge(cmd.Primary, "accent").Style(s.MinWidth(s.Px(40)), s.Justify(s.Center))
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
				ui.Text(cmd.Title).Style(
					s.FontSize(13),
					s.FontWeight(s.Medium),
					s.TextColor(s.Palette.Text),
					s.SingleLine(true),
				)
				ui.Text(cmd.Subtitle).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			})
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderAtOverlay(targets []AtTarget, payload string, hasFileChips bool, sel *ui.Selector[int]) {
	hint := "选择插件或归档项目"
	if payload != "" {
		hint = "参数：" + truncateValidRunes(payload, 20)
	}
	SectionHeader("@ 直达唤起", hint)
	if len(targets) == 0 {
		EmptyStateBox("未找到匹配的插件或归档项目", "可在插件中心开启扩展，或在部门归档页绑定项目目录")
		return
	}
	for i := range targets {
		target := targets[i]
		rowIdx := i
		tone := "accent"
		badgeText := "插件"
		subText := target.Subtitle
		if target.Kind == AtKindProject {
			tone = "receipt"
			badgeText = "归档项目"
			if hasFileChips {
				subText = "按 ↵ 直接将当前文件胶囊归档至该项目 · " + target.Subtitle
			}
		}

		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.overlaySelectedIdx.Set(rowIdx)
			a.executeAtTarget(target, payload)
		}).Children(func() {
			PillBadge(badgeText, tone)
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
				ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
					ui.Text(target.Title).Style(
						s.FontSize(13),
						s.FontWeight(s.Medium),
						s.TextColor(s.Palette.Text),
						s.SingleLine(true),
					)
					ui.Text(target.CmdHint).Style(
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				})
				if subText != "" {
					ui.Text(subText).Style(
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderSmartIntentsList(intents []SmartIntent, sel *ui.Selector[int]) {
	SectionHeader("上下文胶囊 · 一步回车动作", "直接输入文字可作为备注或标题")
	if len(intents) == 0 {
		EmptyStateBox("暂无可用推荐动作", "按 Esc 清空当前上下文胶囊")
		return
	}
	for i := range intents {
		intent := intents[i]
		rowIdx := i
		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			a.executeSmartIntent(intent)
		}).Children(func() {
			PillBadge(intent.Badge, "accent").Style(s.MinWidth(s.Px(44)), s.Justify(s.Center))
			ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
				ui.Text(intent.Title).Style(
					s.FontSize(13),
					s.FontWeight(s.Medium),
					s.TextColor(s.Palette.Text),
					s.SingleLine(true),
				)
				ui.Text(intent.Subtitle).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true),
				)
			})
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderActionPanelDialog(actionSel *ui.Selector[int]) {
	ui.Dialog(a.actionPanelOpen, func(panel ui.Element) {
		panel.Style(
			s.Width(s.Px(460)),
			s.MaxWidth(s.Percent(92)),
			s.MaxHeight(s.Percent(82)),
			s.Padding(12),
			s.Gap(8),
			s.Radius(12),
			s.Background(s.Palette.Surface),
			s.BorderWidth(1),
			s.BorderColor(s.Palette.Border),
		).OnKey(func(ev ui.KeyEvent) bool {
			return a.handleActionPanelKey(ev)
		})

		ui.Row().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.SpaceBetween),
		).Children(func() {
			ui.Text(a.actionPanelTitle).Style(
				s.FontSize(12),
				s.FontWeight(s.Semibold),
				s.TextColor(s.Palette.TextMuted),
				s.SingleLine(true),
			)
			KeycapBadge("Esc")
		})

		filterInp := ui.TextInput(a.actionQuery).
			Placeholder("搜索动作（支持中文、英文与拼音首字母）…")
		filterInp.AutoFocus()
		filterInp.Style(
			s.Width(s.Fill),
			s.FontSize(13),
		)
		filterInp.OnChange(func() {
			a.actionSelectedIdx.Set(0)
			a.confirmGuard.Reset()
			a.confirmArmedActionID.Set("")
		})
		filterInp.OnKey(func(ev ui.KeyEvent) bool {
			if filterInp.Composing() {
				return false
			}
			return a.handleActionPanelKey(ev)
		})
		a.actionInputEl = filterInp

		Hairline()

		ui.ScrollView().Style(
			s.Width(s.Fill),
			s.MaxHeight(s.Px(310)),
		).Children(func() {
			ui.Column().Style(
				s.Width(s.Fill),
				s.Gap(3),
			).Children(func() {
				ui.Dynamic(func() {
					_ = a.actionRev.Get()
					q := a.actionQuery.Get()
					armedActID := a.confirmArmedActionID.Get()
					filtered := a.actionIndex.Filter(q)

					if len(filtered) == 0 {
						EmptyStateBox("无匹配动作", "尝试更换拼音或关键词")
						return
					}

					for i := range filtered {
						act := filtered[i]
						rowIdx := i
						isArmed := act.Danger && armedActID != "" && armedActID == act.ID
						titleColor := s.Palette.Text
						if act.Danger {
							titleColor = colorDanger
						}
						displayTitle := act.Title
						if isArmed {
							if strings.TrimSpace(act.ConfirmTitle) != "" {
								displayTitle = act.ConfirmTitle
							} else {
								displayTitle = "再按一次确认执行：" + act.Title
							}
						}

						ui.Row().Style(
							ReactiveFlatRowStyle(actionSel, rowIdx),
							s.Cursor(s.CursorPointer),
						).OnClick(func() {
							if a.actionSelectedIdx.Peek() != rowIdx {
								a.actionSelectedIdx.Set(rowIdx)
								a.confirmGuard.Reset()
								a.confirmArmedActionID.Set("")
							}
							a.executeActionPanelAt(rowIdx)
						}).Children(func() {
							ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
								ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
									ui.Text(displayTitle).Style(
										s.FontSize(13),
										s.FontWeight(s.Medium),
										s.TextColor(titleColor),
										s.SingleLine(true),
									)
									if isArmed {
										PillBadge("二次确认", "danger")
									}
								})
								if act.Subtitle != "" {
									ui.Text(act.Subtitle).Style(
										s.FontSize(11),
										s.TextColor(s.Palette.TextMuted),
										s.SingleLine(true),
									)
								}
							})
							idleCap := FormatIndexShortcut(rowIdx)
							if act.Shortcut != "" && rowIdx == 0 {
								idleCap = act.Shortcut
							}
							ReactiveKeycap(actionSel, rowIdx, idleCap, "↵")
						})
					}
				})
			})
		})
	})
}

func (a *App) renderImageLightboxDialog() {
	ui.Dialog(a.lightboxOpen, func(panel ui.Element) {
		panel.Style(
			s.Width(s.Px(640)),
			s.MaxWidth(s.Percent(94)),
			s.MaxHeight(s.Percent(90)),
			s.Padding(14),
			s.Gap(10),
			s.Radius(12),
			s.Background(s.Palette.Surface),
			s.BorderWidth(1),
			s.BorderColor(s.Palette.Border),
		).Focusable().AutoFocus().OnKey(func(ev ui.KeyEvent) bool {
			return a.handleLightboxKey(ev)
		})

		ui.Dynamic(func() {
			att := a.lightboxAtt.Get()
			title := att.Label
			if title == "" {
				title = filepath.Base(att.Target)
			}

			ui.Row().Style(
				s.Width(s.Fill),
				s.Align(s.Center),
				s.Justify(s.SpaceBetween),
				s.Gap(8),
			).Children(func() {
				ui.Text(title).Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.TextColor(s.Palette.Text),
					s.Grow(1),
					s.SingleLine(true),
				)
				ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
					if att.Target != "" && a.svc.Todo != nil {
						ui.Button("打开原文件").OnClick(func() {
							if err := a.svc.Todo.OpenAttachment(att); err != nil {
								a.showError(err.Error())
							}
						})
						ui.Button(RevealInFolderLabel()).OnClick(func() {
							if err := a.svc.Todo.RevealAttachment(att); err != nil {
								a.showError(err.Error())
							}
						})
					}
					ui.Button("关闭").OnClick(func() {
						a.closeLightbox()
					})
				})
			})

			Hairline()

			ui.Row().Style(
				s.Width(s.Fill),
				s.Height(s.Px(380)),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Background(colorNeutralSoftBg),
				s.Radius(8),
				s.Overflow(s.Clip),
			).Children(func() {
				a.renderHighResPreview(att.PreviewURL, title)
			})
		})
	})
}

func (a *App) renderHighResPreview(previewURL, fallbackLabel string) {
	trimmed := strings.TrimSpace(previewURL)
	if trimmed == "" {
		EmptyStateBox(fallbackLabel, "原图不可用或已被移走")
		return
	}
	if src := a.imgLoader.getCached(trimmed); src != nil {
		ui.Image(func() ui.ImageSource { return src }).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
		return
	}
	readySig := a.imgLoader.ensureAsyncSlot(a, trimmed)
	ui.Dynamic(func() {
		if readySig.Get() {
			if src := a.imgLoader.getCached(trimmed); src != nil {
				ui.Image(func() ui.ImageSource { return src }).Fit(ui.Contain).Style(s.Width(s.Fill), s.Height(s.Fill))
				return
			}
		}
		EmptyStateBox("正在加载高清原图…", fallbackLabel)
	})
}

func (a *App) renderBottomIslandBar() {
	ui.Row().Style(
		s.Width(s.Fill),
		s.Height(s.Px(34)),
		s.PaddingX(12),
		s.Gap(8),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
		s.Shrink(0),
	).Children(func() {
		// Left dynamic status island (elastic shrink container with MinWidth(0) to prevent 390px collision)
		ui.Row().Style(
			s.Grow(1),
			s.MinWidth(s.Px(0)),
			s.Gap(6),
			s.Align(s.Center),
			s.Overflow(s.Clip),
		).Children(func() {
			ui.Dynamic(func() {
				_ = a.islandTick.Get()
				narrow := isCurrentWindowNarrow()
				errTxt := a.errorText.Get()
				recTxt := a.receiptText.Get()
				recUntil := a.receiptUntil.Get()
				upSt := a.updateState.Get()
				fSt := a.filesStatus.Get()
				mSt := a.musicState.Get()
				mPaused := a.musicPausedAt.Get()

				out := ArbitrateIsland(IslandInput{
					ErrorText:     errTxt,
					ReceiptText:   recTxt,
					ReceiptUntil:  recUntil,
					UpdateState:   upSt,
					Indexing:      fSt.Indexing,
					IndexingSince: a.indexingSince,
					IndexedCount:  fSt.TotalIndexed,
					Music:         mSt,
					MusicPausedAt: mPaused,
					Now:           a.now(),
					Narrow:        narrow,
				})

				if out.Primary != nil {
					a.renderIslandSlotCapsule(*out.Primary)
				} else {
					ui.Text("MyBox 就绪").Style(
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
				if out.Secondary != nil {
					a.renderIslandSlotCapsule(*out.Secondary)
				}
				if out.ExtraCount > 0 {
					PillBadge("+"+strconv.Itoa(out.ExtraCount), "neutral")
				}
			})
		})

		// Right adaptive context shortcut hints (compact on < 520px narrow screens)
		ui.Row().Style(
			s.Gap(6),
			s.Align(s.Center),
			s.Shrink(0),
		).Children(func() {
			ui.Dynamic(func() {
				narrow := isCurrentWindowNarrow()
				runPID := a.runningPluginID.Get()
				curTab := a.tab.Get()
				hasChips := len(a.chips.Get()) > 0

				if runPID != "" {
					renderBottomHintPair("返回主面板", "Esc")
					return
				}

				if curTab == TabSettings && !hasChips {
					if narrow {
						renderBottomHintPair("回首页", "Esc")
						return
					}
					renderBottomHintPair("切模块", "/")
					renderBottomHintPair("回首页", "Esc")
					return
				}

				if narrow {
					renderBottomHintPair("执行", "↵")
					return
				}

				primaryLabel := "打开"
				switch {
				case hasChips:
					primaryLabel = "一步执行"
				case curTab == TabTodo:
					primaryLabel = "切换完成"
				case curTab == TabPlugins:
					primaryLabel = "进入"
				}
				renderBottomHintPair(primaryLabel, "↵")
				renderBottomHintPair("动作", FormatModShortcut("K"))
				if curTab == TabTodo || curTab == TabFavorites {
					renderBottomHintPair("删除", FormatModShortcut("⌫"))
				}
			})
		})
	})
}

func (a *App) renderIslandSlotCapsule(slot IslandSlot) {
	if slot.Kind == IslandKindError {
		ui.Row().Style(
			s.PaddingX(8),
			s.PaddingY(2),
			s.Gap(5),
			s.Radius(999),
			s.Background(colorDangerSoftBg),
			s.Align(s.Center),
			s.Shrink(0),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.clearError()
		}).Children(func() {
			ui.Text(slot.Text).Style(
				s.FontSize(11),
				s.FontWeight(s.Medium),
				s.TextColor(colorDanger),
				s.SingleLine(true),
			)
			ui.Text("×").Style(
				s.FontSize(11),
				s.FontWeight(s.Semibold),
				s.TextColor(colorDanger),
				s.SingleLine(true),
			)
		})
		return
	}

	wrapper := ui.Row().Style(s.Shrink(0))
	if slot.Clickable {
		wrapper.Style(s.Cursor(s.CursorPointer)).OnClick(func() {
			switch slot.Kind {
			case IslandKindUpdate:
				a.exitRunningPlugin()
				a.query.Set("")
				a.switchTab(TabSettings)
			case IslandKindMusic:
				a.summonMusicMiniFloating()
			}
		})
	}
	wrapper.Children(func() {
		PillBadge(slot.Text, slot.Tone)
	})
}

func (a *App) summonMusicMiniFloating() {
	if a.floating == nil {
		return
	}
	spec := plugins.FloatingWindowSpec{
		ID:          "bili-music-mini",
		PluginID:    "bili-music",
		Kind:        "music",
		Title:       "B 站音乐 · 迷你悬浮窗",
		Width:       360,
		Height:      148,
		AlwaysOnTop: true,
	}
	if a.svc.Plugins != nil {
		if _, err := a.svc.Plugins.DispatchAction("bili-music", "open-mini", ""); err == nil {
			return
		}
	}
	_ = a.floating.OpenFloating(spec)
}

func renderBottomHintPair(label, keycap string) {
	ui.Row().Style(
		s.Gap(4),
		s.Align(s.Center),
		s.Shrink(0),
	).Children(func() {
		ui.Text(label).Style(
			s.FontSize(11),
			s.TextColor(s.Palette.TextMuted),
			s.SingleLine(true),
		)
		KeycapBadge(keycap)
	})
}

func isCurrentWindowNarrow() bool {
	if ctx := ui.Current(); ctx != nil {
		sz := ctx.Size().Get()
		if sz.Width > 0 && sz.Width < narrowWindowMaxW {
			return true
		}
	}
	return false
}
