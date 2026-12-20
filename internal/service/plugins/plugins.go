package plugins

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/pinyin"
	"github.com/1518830942/mybox/internal/store"
)

const (
	maxManifestFileBytes  = 256 * 1024
	maxInstallPluginFiles = 256
	maxInstallTotalBytes  = 16 * 1024 * 1024
)

var (
	ErrPluginNotFound = errors.New("插件不存在")
	ErrPluginDisabled = errors.New("插件已停用")
	ErrServiceClosed  = errors.New("插件服务已关闭")
)

// TodoBridge decouples plugins from todo.Service while matching its CreateTodoFromPlugin signature.
type TodoBridge interface {
	CreateTodoFromPlugin(pluginID, title, note string, attachments [][3]string) (string, error)
}

// FloatingWindowSpec defines a native always-on-top mini window requested by a plugin.
type FloatingWindowSpec struct {
	ID          string
	PluginID    string
	Kind        string // "music" | "editor" | "custom"
	Title       string
	Width       int
	Height      int
	AlwaysOnTop bool
	Text        string
}

// FloatingWindowState tracks ownership and open state of a floating window.
type FloatingWindowState struct {
	Spec FloatingWindowSpec
	Open bool
}

// FloatingDriver bridges plugin floating window operations to the native desktop UI layer.
type FloatingDriver interface {
	OpenFloating(spec FloatingWindowSpec) error
	CloseFloating(id string) error
	SyncFloatingText(id, text string)
}

// PluginFeature describes a searchable trigger command group in plugin.json.
type PluginFeature struct {
	Code    string   `json:"code"`
	Explain string   `json:"explain"`
	Cmds    []string `json:"cmds"`
}

// PluginManifest models plugin.json metadata and permission declarations.
type PluginManifest struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Main        string          `json:"main"`
	Permissions []string        `json:"permissions"`
	Features    []PluginFeature `json:"features"`
}

// PluginInfo summarizes an installed or builtin plugin and its current enabled state.
type PluginInfo struct {
	Manifest    PluginManifest
	Enabled     bool
	IsBuiltin   bool
	InstallPath string
}

// CommandMatch represents a ranked Super Input command hit for an enabled plugin feature.
type CommandMatch struct {
	PluginID    string
	PluginName  string
	FeatureCode string
	Cmd         string
	Explain     string
	Score       int
}

// PluginAction describes a clickable/keyboard-triggerable button in a plugin header or list row.
type PluginAction struct {
	ID      string
	Label   string
	Primary bool
}

// PluginSearchSpec configures a plugin's inline search bar and quick-pick chips.
type PluginSearchSpec struct {
	Placeholder string
	Value       string
	ButtonLabel string
	Chips       []string
}

// PluginEditorSpec configures a plugin's multi-line text editor surface (e.g. quick-notes).
type PluginEditorSpec struct {
	Value       string
	Placeholder string
}

// PluginBanner configures a top status strip inside a plugin view (e.g. active music queue bar).
type PluginBanner struct {
	Text        string
	ActionID    string
	ActionLabel string
}

// PluginListItem represents a single structured result row rendered by a plugin.
type PluginListItem struct {
	ID       string
	Title    string
	Subtitle string
	Badge    string
	CoverURL string
	Actions  []PluginAction
}

// PluginView is the pure-native UI view model produced by utools.render(...).
type PluginView struct {
	PluginID   string
	Title      string
	Status     string
	Actions    []PluginAction
	Search     *PluginSearchSpec
	Editor     *PluginEditorSpec
	Banner     *PluginBanner
	Items      []PluginListItem
	EmptyTitle string
	EmptySub   string
	Revision   uint64
}

// MusicTrack holds metadata and dynamically hydrated loopback stream URLs for a Bilibili audio item.
type MusicTrack struct {
	BVID     string
	CID      int64
	Title    string
	Author   string
	Duration string
	Play     int64
	Pic      string
	CoverURL string
	AudioURL string
}

// MusicState snapshots the cross-platform pure-Go audio queue and playback state.
type MusicState struct {
	Queue       []MusicTrack
	Index       int
	Playing     bool
	Loading     bool
	PositionSec float64
	DurationSec float64
	Volume      float64
	Muted       bool
	Error       string
}

// Options configures the plugin sandbox service, bridges, and media/network clients.
type Options struct {
	BuiltinDir     string
	TodoBridge     TodoBridge
	FloatingDriver FloatingDriver
	HTTPClient     *http.Client
	StreamClient   *http.Client
	CallTimeout    time.Duration
	TempDir        string
}

type indexedCmd struct {
	cmd string
	tok pinyin.Tokens
}

type indexedFeature struct {
	code       string
	explain    string
	explainTok pinyin.Tokens
	cmds       []indexedCmd
}

type pluginEntry struct {
	info     PluginInfo
	nameTok  pinyin.Tokens
	features []indexedFeature
	rt       *pluginRuntime
}

// Service manages plugin discovery, atomic installation, Goja sandboxes, Bilibili media proxy, and audio playback.
type Service struct {
	st          *store.Store
	mediaSrv    *media.Server
	callTimeout time.Duration

	directClient     *http.Client
	proxyClient      *http.Client
	streamClient     *http.Client
	customHTTPClient *http.Client

	kv       *kvEngine
	programs *programCache
	bili     *biliMediaGateway
	audio    *audioEngine

	installMu sync.Mutex

	mu             sync.RWMutex
	closed         bool
	todoBridge     TodoBridge
	floatingDriver FloatingDriver
	entries        map[string]*pluginEntry
	order          []string
	floating       map[string]FloatingWindowState
	views          map[string]PluginView

	viewRev  atomic.Uint64
	viewCbMu sync.RWMutex
	onView   func(PluginView)
}

// New initializes the plugin host, mounts protected Bilibili media routes, loads builtin and user plugins,
// and starts the coalesced KV writeback and pure-Go audio playback engines.
func New(st *store.Store, mediaSrv *media.Server, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("plugins: store must not be nil")
	}

	callTimeout := opts.CallTimeout
	if callTimeout <= 0 {
		callTimeout = defaultPluginCallTimeout
	}

	directClient := netutil.DirectClient(12 * time.Second)
	proxyClient := netutil.ProxyClient(15 * time.Second)
	streamClient := opts.StreamClient
	if streamClient == nil {
		streamClient = netutil.StreamClient()
	}

	kv, err := newKVEngine(st)
	if err != nil {
		return nil, fmt.Errorf("plugins: init kv engine: %w", err)
	}

	bili := newBiliMediaGateway(directClient, streamClient, opts.HTTPClient)

	tempDir := strings.TrimSpace(opts.TempDir)
	if tempDir == "" {
		tempDir = filepath.Join(st.DataDir(), "tmp-audio")
	}

	svc := &Service{
		st:               st,
		mediaSrv:         mediaSrv,
		callTimeout:      callTimeout,
		directClient:     directClient,
		proxyClient:      proxyClient,
		streamClient:     streamClient,
		customHTTPClient: opts.HTTPClient,
		kv:               kv,
		programs:         newProgramCache(),
		bili:             bili,
		todoBridge:       opts.TodoBridge,
		floatingDriver:   opts.FloatingDriver,
		entries:          make(map[string]*pluginEntry),
		floating:         make(map[string]FloatingWindowState),
		views:            make(map[string]PluginView),
	}

	bili.verifiedLocalAudio = svc.isVerifiedProtectedAudioURL
	svc.audio = newAudioEngine(bili, tempDir, svc.hydrateMusicTrack, svc.isVerifiedProtectedAudioURL)

	if mediaSrv != nil {
		mediaSrv.HandleProtected("/bili/cover", bili.handleCover)
		mediaSrv.HandleProtected("/bili/audio", bili.handleAudioStream)
	}

	builtinDir := resolveBuiltinDir(opts.BuiltinDir)
	if err := svc.discoverPlugins(builtinDir); err != nil {
		_ = kv.close()
		svc.audio.close()
		return nil, err
	}

	return svc, nil
}

func resolveBuiltinDir(configured string) string {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return trimmed
	}

	var candidates []string
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for depth := 0; depth < 5; depth++ {
			candidates = append(candidates, filepath.Join(cur, "builtin-plugins"))
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "builtin-plugins"),
			filepath.Join(exeDir, "..", "Resources", "builtin-plugins"),
		)
	}

	for _, c := range candidates {
		info, err := os.Stat(c)
		if err == nil && info.IsDir() {
			if abs, err := filepath.Abs(c); err == nil {
				return abs
			}
			return c
		}
	}
	return ""
}

type persistedPluginState struct {
	enabled     bool
	installPath string
	isBuiltin   bool
	installedAt int64
}

func (s *Service) discoverPlugins(builtinDir string) error {
	persisted := make(map[string]persistedPluginState)
	rows, err := s.st.Query(`SELECT plugin_id, enabled, install_path, is_builtin, installed_at FROM plugins_state`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, path string
		var en, builtin int
		var ts int64
		if err := rows.Scan(&id, &en, &path, &builtin, &ts); err != nil {
			_ = rows.Close()
			return err
		}
		persisted[id] = persistedPluginState{
			enabled:     en != 0,
			installPath: path,
			isBuiltin:   builtin != 0,
			installedAt: ts,
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	type stateUpsert struct {
		id          string
		enabled     bool
		installPath string
		isBuiltin   bool
		installedAt int64
	}
	var upserts []stateUpsert
	nowUnix := time.Now().Unix()

	// 1. Load builtin plugins first.
	if builtinDir != "" {
		if dirEntries, err := os.ReadDir(builtinDir); err == nil {
			for _, de := range dirEntries {
				if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
					continue
				}
				dirPath := filepath.Join(builtinDir, de.Name())
				manifest, err := readAndValidateManifest(dirPath)
				if err != nil {
					continue
				}
				enabled := true
				installedAt := nowUnix
				if st, ok := persisted[manifest.ID]; ok {
					enabled = st.enabled
					if st.installedAt > 0 {
						installedAt = st.installedAt
					}
					if st.installPath != dirPath || !st.isBuiltin {
						upserts = append(upserts, stateUpsert{
							id:          manifest.ID,
							enabled:     enabled,
							installPath: dirPath,
							isBuiltin:   true,
							installedAt: installedAt,
						})
					}
				} else {
					upserts = append(upserts, stateUpsert{
						id:          manifest.ID,
						enabled:     true,
						installPath: dirPath,
						isBuiltin:   true,
						installedAt: installedAt,
					})
				}

				info := PluginInfo{
					Manifest:    manifest,
					Enabled:     enabled,
					IsBuiltin:   true,
					InstallPath: dirPath,
				}
				s.registerEntryLocked(info)
			}
		}
	}

	// 2. Load user-installed plugins from st.PluginsDir(), cleaning orphan .staging-* dirs.
	pluginsDir := s.st.PluginsDir()
	if dirEntries, err := os.ReadDir(pluginsDir); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, ".staging-") {
				_ = os.RemoveAll(filepath.Join(pluginsDir, name))
				continue
			}
			if !de.IsDir() || strings.HasPrefix(name, ".") {
				continue
			}
			dirPath := filepath.Join(pluginsDir, name)
			manifest, err := readAndValidateManifest(dirPath)
			if err != nil {
				continue
			}
			// Never allow user-installed directories to shadow builtin plugins.
			if existing, exists := s.entries[manifest.ID]; exists && existing.info.IsBuiltin {
				continue
			}

			enabled := true
			installedAt := nowUnix
			if st, ok := persisted[manifest.ID]; ok {
				enabled = st.enabled
				if st.installedAt > 0 {
					installedAt = st.installedAt
				}
				if st.installPath != dirPath || st.isBuiltin {
					upserts = append(upserts, stateUpsert{
						id:          manifest.ID,
						enabled:     enabled,
						installPath: dirPath,
						isBuiltin:   false,
						installedAt: installedAt,
					})
				}
			} else {
				upserts = append(upserts, stateUpsert{
					id:          manifest.ID,
					enabled:     true,
					installPath: dirPath,
					isBuiltin:   false,
					installedAt: installedAt,
				})
			}

			info := PluginInfo{
				Manifest:    manifest,
				Enabled:     enabled,
				IsBuiltin:   false,
				InstallPath: dirPath,
			}
			s.registerEntryLocked(info)
		}
	}

	if len(upserts) > 0 {
		err := s.st.WithTx(func(tx *sql.Tx) error {
			for _, u := range upserts {
				enInt := 0
				if u.enabled {
					enInt = 1
				}
				biInt := 0
				if u.isBuiltin {
					biInt = 1
				}
				if _, err := tx.Exec(`
					INSERT INTO plugins_state (plugin_id, enabled, install_path, is_builtin, installed_at)
					VALUES (?, ?, ?, ?, ?)
					ON CONFLICT(plugin_id) DO UPDATE SET
						enabled = excluded.enabled,
						install_path = excluded.install_path,
						is_builtin = excluded.is_builtin
				`, u.id, enInt, u.installPath, biInt, u.installedAt); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func (s *Service) registerEntryLocked(info PluginInfo) {
	entry := buildPluginEntry(info)
	if _, exists := s.entries[info.Manifest.ID]; !exists {
		s.order = append(s.order, info.Manifest.ID)
	}
	s.entries[info.Manifest.ID] = entry
}

func buildPluginEntry(info PluginInfo) *pluginEntry {
	feats := make([]indexedFeature, 0, len(info.Manifest.Features))
	for _, f := range info.Manifest.Features {
		icmds := make([]indexedCmd, 0, len(f.Cmds))
		for _, c := range f.Cmds {
			trimmed := strings.TrimSpace(c)
			if trimmed == "" {
				continue
			}
			icmds = append(icmds, indexedCmd{
				cmd: trimmed,
				tok: pinyin.Build(trimmed),
			})
		}
		feats = append(feats, indexedFeature{
			code:       f.Code,
			explain:    f.Explain,
			explainTok: pinyin.Build(f.Explain),
			cmds:       icmds,
		})
	}
	return &pluginEntry{
		info:     info,
		nameTok:  pinyin.Build(info.Manifest.Name),
		features: feats,
	}
}

// SetTodoBridge attaches or updates the TodoBridge after service initialization.
func (s *Service) SetTodoBridge(b TodoBridge) {
	s.mu.Lock()
	s.todoBridge = b
	s.mu.Unlock()
}

// SetFloatingDriver attaches or updates the native UI floating window driver.
func (s *Service) SetFloatingDriver(d FloatingDriver) {
	s.mu.Lock()
	s.floatingDriver = d
	s.mu.Unlock()
}

// SetOnViewChange registers a listener invoked whenever an active plugin renders a new PluginView.
func (s *Service) SetOnViewChange(fn func(PluginView)) {
	s.viewCbMu.Lock()
	s.onView = fn
	s.viewCbMu.Unlock()
}

func (s *Service) nextViewRevision() uint64 {
	return s.viewRev.Add(1)
}

func (s *Service) recordAndEmitView(v PluginView) {
	s.mu.Lock()
	s.views[v.PluginID] = v
	s.mu.Unlock()

	s.viewCbMu.RLock()
	fn := s.onView
	s.viewCbMu.RUnlock()
	if fn != nil {
		fn(v)
	}
}

// CurrentView returns the most recently rendered view for pluginID.
func (s *Service) CurrentView(pluginID string) (PluginView, bool) {
	s.mu.RLock()
	v, ok := s.views[strings.TrimSpace(pluginID)]
	s.mu.RUnlock()
	return v, ok
}

// ListPlugins returns all discovered builtin and installed plugins in registration order.
func (s *Service) ListPlugins() []PluginInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]PluginInfo, 0, len(s.order))
	for _, id := range s.order {
		if e, ok := s.entries[id]; ok {
			out = append(out, clonePluginInfo(e.info))
		}
	}
	return out
}

// GetPlugin returns metadata and enabled status for a single plugin ID.
func (s *Service) GetPlugin(id string) (PluginInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[strings.TrimSpace(id)]
	if !ok {
		return PluginInfo{}, false
	}
	return clonePluginInfo(e.info), true
}

func clonePluginInfo(in PluginInfo) PluginInfo {
	out := in
	out.Manifest.Permissions = slices.Clone(in.Manifest.Permissions)
	if len(in.Manifest.Features) > 0 {
		out.Manifest.Features = make([]PluginFeature, len(in.Manifest.Features))
		for i, f := range in.Manifest.Features {
			out.Manifest.Features[i] = PluginFeature{
				Code:    f.Code,
				Explain: f.Explain,
				Cmds:    slices.Clone(f.Cmds),
			}
		}
	}
	return out
}

// SearchCommands matches query (supporting Chinese, English, full pinyin, initials, and @-prefixed commands)
// against all enabled plugin features.
func (s *Service) SearchCommands(query string) []CommandMatch {
	trimmed := strings.TrimSpace(query)
	trimmed = strings.TrimPrefix(trimmed, "@")
	trimmed = strings.TrimSpace(trimmed)

	s.mu.RLock()
	defer s.mu.RUnlock()

	if trimmed == "" {
		var all []CommandMatch
		for _, id := range s.order {
			e := s.entries[id]
			if e == nil || !e.info.Enabled {
				continue
			}
			for _, f := range e.features {
				primaryCmd := e.info.Manifest.Name
				if len(f.cmds) > 0 {
					primaryCmd = f.cmds[0].cmd
				}
				all = append(all, CommandMatch{
					PluginID:    e.info.Manifest.ID,
					PluginName:  e.info.Manifest.Name,
					FeatureCode: f.code,
					Cmd:         primaryCmd,
					Explain:     f.explain,
					Score:       1000,
				})
			}
		}
		return all
	}

	pq := pinyin.PrepareQuery(trimmed)
	if pq.Norm == "" {
		return nil
	}

	var firstWordPQ pinyin.Query
	hasFirstWord := false
	if fields := strings.Fields(trimmed); len(fields) > 1 {
		firstWordPQ = pinyin.PrepareQuery(fields[0])
		hasFirstWord = firstWordPQ.Norm != ""
	}

	var matches []CommandMatch
	for _, id := range s.order {
		e := s.entries[id]
		if e == nil || !e.info.Enabled {
			continue
		}
		for _, f := range e.features {
			bestScore := 0
			bestCmd := ""

			for _, ic := range f.cmds {
				if sc, ok := pinyin.MatchTokens(pq, ic.tok); ok && sc > bestScore {
					bestScore = sc
					bestCmd = ic.cmd
				}
				// Support command + argument queries such as "bz 周杰伦" or "notes 买咖啡".
				if hasFirstWord && strings.EqualFold(ic.cmd, firstWordPQ.Norm) {
					if 1850 > bestScore {
						bestScore = 1850
						bestCmd = ic.cmd
					}
				}
			}

			if sc, ok := pinyin.MatchTokens(pq, e.nameTok); ok && sc > bestScore {
				bestScore = sc
				if len(f.cmds) > 0 {
					bestCmd = f.cmds[0].cmd
				} else {
					bestCmd = e.info.Manifest.Name
				}
			}
			if sc, ok := pinyin.MatchTokens(pq, f.explainTok); ok && sc-40 > bestScore {
				bestScore = max(1, sc-40)
				if bestCmd == "" {
					if len(f.cmds) > 0 {
						bestCmd = f.cmds[0].cmd
					} else {
						bestCmd = e.info.Manifest.Name
					}
				}
			}

			if bestScore > 0 {
				matches = append(matches, CommandMatch{
					PluginID:    e.info.Manifest.ID,
					PluginName:  e.info.Manifest.Name,
					FeatureCode: f.code,
					Cmd:         bestCmd,
					Explain:     f.explain,
					Score:       bestScore,
				})
			}
		}
	}

	slices.SortStableFunc(matches, func(a, b CommandMatch) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.PluginID, b.PluginID)
	})
	return matches
}

// SetEnabled enables or disables a plugin. Disabling immediately interrupts any running Goja VM
// and closes any floating windows owned by that plugin.
func (s *Service) SetEnabled(id string, enabled bool) error {
	cleanID := strings.TrimSpace(id)

	var oldRt *pluginRuntime
	var ownedWindows []FloatingWindowSpec
	var driver FloatingDriver

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrServiceClosed
	}
	e, ok := s.entries[cleanID]
	if !ok {
		s.mu.Unlock()
		return ErrPluginNotFound
	}
	e.info.Enabled = enabled
	if !enabled {
		oldRt = e.rt
		e.rt = nil
		driver = s.floatingDriver
		for winID, st := range s.floating {
			if st.Spec.PluginID == cleanID && st.Open {
				st.Open = false
				s.floating[winID] = st
				ownedWindows = append(ownedWindows, st.Spec)
			}
		}
	}
	s.mu.Unlock()

	if !enabled {
		if oldRt != nil {
			oldRt.Interrupt("插件已被停用")
		}
		for _, spec := range ownedWindows {
			if spec.Kind == "music" {
				s.MusicStop()
			}
			if driver != nil {
				_ = driver.CloseFloating(spec.ID)
			}
		}
	}

	enInt := 0
	if enabled {
		enInt = 1
	}
	_, err := s.st.ExecWrite(`UPDATE plugins_state SET enabled = ? WHERE plugin_id = ?`, enInt, cleanID)
	return err
}

// InstallFromDir validates plugin.json and main.js, blocks ".." IDs and out-of-tree symlinks,
// stages files into a sibling .staging-* directory, and atomically replaces the target plugin directory
// (safe even when reinstalling in-place over the existing installed directory).
func (s *Service) InstallFromDir(srcDir string) (PluginInfo, error) {
	trimmedSrc := strings.TrimSpace(srcDir)
	if trimmedSrc == "" {
		return PluginInfo{}, errors.New("插件目录路径不能为空")
	}

	absSrc, err := filepath.Abs(trimmedSrc)
	if err != nil {
		return PluginInfo{}, fmt.Errorf("解析插件路径失败: %w", err)
	}
	realSrc, err := filepath.EvalSymlinks(absSrc)
	if err != nil {
		return PluginInfo{}, fmt.Errorf("插件源目录不存在或无法访问: %w", err)
	}
	srcStat, err := os.Stat(realSrc)
	if err != nil || !srcStat.IsDir() {
		return PluginInfo{}, errors.New("插件源路径必须是有效文件夹")
	}

	manifest, err := readAndValidateManifest(realSrc)
	if err != nil {
		return PluginInfo{}, err
	}

	if err := validateSourceTreeNoSymlinkEscape(realSrc); err != nil {
		return PluginInfo{}, err
	}

	// Verify main.js compiles cleanly in Goja before touching any installed files.
	mainPath := filepath.Join(realSrc, filepath.FromSlash(manifest.Main))
	if _, err := s.programs.compileFile(mainPath); err != nil {
		return PluginInfo{}, err
	}

	s.installMu.Lock()
	defer s.installMu.Unlock()

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return PluginInfo{}, ErrServiceClosed
	}
	if existing, ok := s.entries[manifest.ID]; ok && existing.info.IsBuiltin {
		s.mu.RUnlock()
		return PluginInfo{}, fmt.Errorf("禁止覆盖系统内置插件 %q", manifest.ID)
	}
	s.mu.RUnlock()

	pluginsDir := s.st.PluginsDir()
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return PluginInfo{}, fmt.Errorf("创建插件目录失败: %w", err)
	}

	stagingDir, err := os.MkdirTemp(pluginsDir, ".staging-"+manifest.ID+"-")
	if err != nil {
		return PluginInfo{}, fmt.Errorf("创建插件暂存目录失败: %w", err)
	}
	stagingCommitted := false
	defer func() {
		if !stagingCommitted {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	if err := copyValidatedPluginTree(realSrc, stagingDir); err != nil {
		return PluginInfo{}, err
	}

	// Stop any active runtime for this plugin ID before replacing files on disk.
	var oldRt *pluginRuntime
	s.mu.Lock()
	if existing, ok := s.entries[manifest.ID]; ok {
		oldRt = existing.rt
		existing.rt = nil
	}
	s.mu.Unlock()

	if oldRt != nil {
		oldRt.Interrupt("插件正在更新重装")
		oldRt.mu.Lock()
		oldRt.mu.Unlock()
	}

	destDir := filepath.Join(pluginsDir, manifest.ID)
	backupDir := stagingDir + ".bak"
	_ = os.RemoveAll(backupDir)

	hadDest := false
	if _, statErr := os.Lstat(destDir); statErr == nil {
		hadDest = true
		if err := os.Rename(destDir, backupDir); err != nil {
			return PluginInfo{}, fmt.Errorf("备份旧版插件目录失败: %w", err)
		}
	}

	if err := os.Rename(stagingDir, destDir); err != nil {
		if hadDest {
			_ = os.Rename(backupDir, destDir)
		}
		return PluginInfo{}, fmt.Errorf("激活插件安装目录失败: %w", err)
	}
	stagingCommitted = true

	nowUnix := time.Now().Unix()
	if _, err := s.st.ExecWrite(`
		INSERT INTO plugins_state (plugin_id, enabled, install_path, is_builtin, installed_at)
		VALUES (?, 1, ?, 0, ?)
		ON CONFLICT(plugin_id) DO UPDATE SET
			enabled = 1,
			install_path = excluded.install_path,
			is_builtin = 0,
			installed_at = excluded.installed_at
	`, manifest.ID, destDir, nowUnix); err != nil {
		_ = os.RemoveAll(destDir)
		if hadDest {
			_ = os.Rename(backupDir, destDir)
		}
		return PluginInfo{}, fmt.Errorf("保存插件安装状态失败: %w", err)
	}

	if hadDest {
		_ = os.RemoveAll(backupDir)
	}

	s.kv.resetInstalledPlugin(manifest.ID)

	info := PluginInfo{
		Manifest:    manifest,
		Enabled:     true,
		IsBuiltin:   false,
		InstallPath: destDir,
	}

	s.mu.Lock()
	s.registerEntryLocked(info)
	s.mu.Unlock()

	return clonePluginInfo(info), nil
}

// Uninstall stops and removes a user-installed plugin, closes its floating windows,
// purges its KV data synchronously without resurrection race, and deletes its directory.
func (s *Service) Uninstall(id string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ErrPluginNotFound
	}

	s.installMu.Lock()
	defer s.installMu.Unlock()

	var oldRt *pluginRuntime
	var installPath string
	var ownedWindows []FloatingWindowSpec
	var driver FloatingDriver

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrServiceClosed
	}
	e, ok := s.entries[cleanID]
	if !ok {
		s.mu.Unlock()
		return ErrPluginNotFound
	}
	if e.info.IsBuiltin {
		s.mu.Unlock()
		return errors.New("系统内置插件不可卸载，可在插件中心将其停用")
	}

	oldRt = e.rt
	installPath = e.info.InstallPath
	delete(s.entries, cleanID)
	delete(s.views, cleanID)
	s.order = slices.DeleteFunc(s.order, func(item string) bool {
		return item == cleanID
	})

	driver = s.floatingDriver
	for winID, st := range s.floating {
		if st.Spec.PluginID == cleanID {
			if st.Open {
				ownedWindows = append(ownedWindows, st.Spec)
			}
			delete(s.floating, winID)
		}
	}
	s.mu.Unlock()

	// 1. Immediately interrupt and drain VM lock so no in-flight JS callback can touch kvEngine afterwards.
	if oldRt != nil {
		oldRt.Interrupt("插件已卸载")
		oldRt.mu.Lock()
		oldRt.mu.Unlock()
	}

	// 2. Close any owned floating windows.
	for _, spec := range ownedWindows {
		if spec.Kind == "music" {
			s.MusicStop()
		}
		if driver != nil {
			_ = driver.CloseFloating(spec.ID)
		}
	}

	// 3. Synchronously tombstone and purge plugin_kv + plugins_state under strict lock order.
	if err := s.kv.purgePlugin(cleanID, true); err != nil {
		return err
	}

	// 4. Remove plugin files strictly inside st.PluginsDir().
	if installPath != "" && isStrictSubpath(s.st.PluginsDir(), installPath) {
		_ = os.RemoveAll(installPath)
	}
	return nil
}

func (s *Service) ensureRuntime(pluginID string) (*pluginRuntime, PluginManifest, error) {
	cleanID := strings.TrimSpace(pluginID)

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, PluginManifest{}, ErrServiceClosed
	}
	e, ok := s.entries[cleanID]
	if !ok {
		s.mu.RUnlock()
		return nil, PluginManifest{}, ErrPluginNotFound
	}
	if !e.info.Enabled {
		s.mu.RUnlock()
		return nil, PluginManifest{}, ErrPluginDisabled
	}
	if e.rt != nil && !e.rt.stopped.Load() {
		rt := e.rt
		manifest := e.info.Manifest
		s.mu.RUnlock()
		return rt, manifest, nil
	}
	infoCopy := clonePluginInfo(e.info)
	s.mu.RUnlock()

	mainFile := filepath.Join(infoCopy.InstallPath, filepath.FromSlash(infoCopy.Manifest.Main))
	prog, err := s.programs.compileFile(mainFile)
	if err != nil {
		return nil, PluginManifest{}, err
	}

	newRt, err := newPluginRuntime(s, infoCopy, prog, s.callTimeout)
	if err != nil {
		return nil, PluginManifest{}, err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		newRt.Interrupt("服务已关闭")
		return nil, PluginManifest{}, ErrServiceClosed
	}
	e, ok = s.entries[cleanID]
	if !ok || !e.info.Enabled {
		s.mu.Unlock()
		newRt.Interrupt("插件不可用")
		if !ok {
			return nil, PluginManifest{}, ErrPluginNotFound
		}
		return nil, PluginManifest{}, ErrPluginDisabled
	}
	if e.rt != nil && !e.rt.stopped.Load() {
		existingRt := e.rt
		manifest := e.info.Manifest
		s.mu.Unlock()
		newRt.Interrupt("合并并发实例")
		return existingRt, manifest, nil
	}
	e.rt = newRt
	s.mu.Unlock()

	return newRt, infoCopy.Manifest, nil
}

// Enter activates a plugin feature with normalized command payload (preventing longest-match prefix residue such as "notes" -> "s").
func (s *Service) Enter(pluginID, featureCode, payload string) (PluginView, error) {
	rt, manifest, err := s.ensureRuntime(pluginID)
	if err != nil {
		return PluginView{}, err
	}
	cleanCode := strings.TrimSpace(featureCode)
	if cleanCode == "" && len(manifest.Features) > 0 {
		cleanCode = manifest.Features[0].Code
	}
	cleanPayload := stripMatchedCommandPrefix(manifest, cleanCode, payload)
	return rt.callEnter(cleanCode, cleanPayload)
}

// stripMatchedCommandPrefix strips an optional leading '@' and any full-token command trigger
// sorted longest-first with strict end-of-string / whitespace boundary so "notes" never leaves "s".
func stripMatchedCommandPrefix(manifest PluginManifest, featureCode, rawPayload string) string {
	trimmed := strings.TrimSpace(rawPayload)
	if trimmed == "" {
		return ""
	}

	var cmds []string
	for _, f := range manifest.Features {
		if featureCode == "" || f.Code == featureCode {
			for _, c := range f.Cmds {
				tc := strings.TrimSpace(c)
				if tc != "" {
					cmds = append(cmds, tc)
				}
			}
		}
	}
	if len(cmds) == 0 {
		return trimmed
	}

	slices.SortFunc(cmds, func(a, b string) int {
		if len(a) != len(b) {
			if len(a) > len(b) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})

	candidate := trimmed
	hasAt := strings.HasPrefix(candidate, "@")
	if hasAt {
		candidate = strings.TrimSpace(candidate[1:])
	}

	for _, cmd := range cmds {
		if len(candidate) < len(cmd) {
			continue
		}
		if !strings.EqualFold(candidate[:len(cmd)], cmd) {
			continue
		}
		rest := candidate[len(cmd):]
		if rest == "" {
			return ""
		}
		r, _ := utf8.DecodeRuneInString(rest)
		if unicode.IsSpace(r) {
			return strings.TrimSpace(rest)
		}
	}

	return trimmed
}

// DispatchInput delivers editor text changes from the main panel to the plugin's utools.onInput handler.
func (s *Service) DispatchInput(pluginID, value string) (PluginView, error) {
	rt, _, err := s.ensureRuntime(pluginID)
	if err != nil {
		return PluginView{}, err
	}
	return rt.callInput(value)
}

// DispatchSearch delivers search bar queries to the plugin's utools.onSearch handler.
func (s *Service) DispatchSearch(pluginID, query string) (PluginView, error) {
	rt, _, err := s.ensureRuntime(pluginID)
	if err != nil {
		return PluginView{}, err
	}
	return rt.callSearch(query)
}

// DispatchAction delivers header or list-item action clicks to the plugin's utools.onAction handler.
func (s *Service) DispatchAction(pluginID, actionID, itemID string) (PluginView, error) {
	rt, _, err := s.ensureRuntime(pluginID)
	if err != nil {
		return PluginView{}, err
	}
	return rt.callAction(strings.TrimSpace(actionID), strings.TrimSpace(itemID))
}

// DispatchFloatingInput delivers live text edits from a floating window back to its owner plugin's utools.onFloatingInput handler.
func (s *Service) DispatchFloatingInput(windowID, text string) (PluginView, error) {
	cleanWinID := strings.TrimSpace(windowID)
	if cleanWinID == "" {
		return PluginView{}, errors.New("悬浮窗 ID 不能为空")
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return PluginView{}, ErrServiceClosed
	}
	st, ok := s.floating[cleanWinID]
	if !ok || st.Spec.PluginID == "" {
		s.mu.Unlock()
		return PluginView{}, errors.New("未找到对应的插件悬浮窗")
	}
	st.Spec.Text = text
	s.floating[cleanWinID] = st
	ownerPluginID := st.Spec.PluginID
	s.mu.Unlock()

	rt, _, err := s.ensureRuntime(ownerPluginID)
	if err != nil {
		return PluginView{}, err
	}
	return rt.callFloatingInput(cleanWinID, text)
}

func (s *Service) createTodoFromPlugin(pluginID, title, note string, attachments [][3]string) (string, error) {
	s.mu.RLock()
	bridge := s.todoBridge
	s.mu.RUnlock()
	if bridge == nil {
		return "", errors.New("待办服务尚未连接")
	}
	return bridge.CreateTodoFromPlugin(pluginID, title, note, attachments)
}

func (s *Service) openFloatingByPlugin(pluginID string, spec FloatingWindowSpec) error {
	if spec.ID == "" {
		spec.ID = pluginID + "-float"
	}
	spec.PluginID = pluginID
	switch spec.Kind {
	case "music", "editor", "custom":
	default:
		spec.Kind = "custom"
	}
	if spec.Width <= 0 {
		spec.Width = 340
	} else {
		spec.Width = min(max(spec.Width, 200), 1200)
	}
	if spec.Height <= 0 {
		spec.Height = 220
	} else {
		spec.Height = min(max(spec.Height, 110), 900)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrServiceClosed
	}
	if existing, ok := s.floating[spec.ID]; ok && existing.Spec.PluginID != "" && existing.Spec.PluginID != pluginID {
		s.mu.Unlock()
		return fmt.Errorf("%w: 无权覆盖其他插件创建的悬浮窗 %s", ErrPermissionDenied, spec.ID)
	}
	if spec.Title == "" {
		if e, ok := s.entries[pluginID]; ok {
			spec.Title = e.info.Manifest.Name
		}
	}
	s.floating[spec.ID] = FloatingWindowState{
		Spec: spec,
		Open: true,
	}
	driver := s.floatingDriver
	s.mu.Unlock()

	if driver != nil {
		return driver.OpenFloating(spec)
	}
	return nil
}

func (s *Service) closeFloatingByPlugin(pluginID, windowID string) error {
	if windowID == "" {
		return errors.New("悬浮窗 ID 不能为空")
	}

	s.mu.Lock()
	existing, ok := s.floating[windowID]
	if !ok || existing.Spec.PluginID != pluginID {
		s.mu.Unlock()
		return fmt.Errorf("%w: 无权关闭非本插件所属的悬浮窗 %s", ErrPermissionDenied, windowID)
	}
	existing.Open = false
	s.floating[windowID] = existing
	isMusic := existing.Spec.Kind == "music"
	driver := s.floatingDriver
	s.mu.Unlock()

	if isMusic {
		s.MusicStop()
	}
	if driver != nil {
		return driver.CloseFloating(windowID)
	}
	return nil
}

func (s *Service) syncFloatingTextByPlugin(pluginID, windowID, text string) error {
	if windowID == "" {
		return nil
	}

	s.mu.Lock()
	existing, ok := s.floating[windowID]
	if ok && existing.Spec.PluginID != "" && existing.Spec.PluginID != pluginID {
		s.mu.Unlock()
		return fmt.Errorf("%w: 无权更新非本插件所属的悬浮窗 %s", ErrPermissionDenied, windowID)
	}
	if !ok {
		s.mu.Unlock()
		return nil
	}
	existing.Spec.Text = text
	isOpen := existing.Open
	s.floating[windowID] = existing
	driver := s.floatingDriver
	s.mu.Unlock()

	if isOpen && driver != nil {
		driver.SyncFloatingText(windowID, text)
	}
	return nil
}

// FloatingWindows returns a snapshot of all registered plugin floating windows.
func (s *Service) FloatingWindows() []FloatingWindowState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FloatingWindowState, 0, len(s.floating))
	for _, st := range s.floating {
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b FloatingWindowState) int {
		return strings.Compare(a.Spec.ID, b.Spec.ID)
	})
	return out
}

// FloatingWindow returns the current state of a single floating window by ID.
func (s *Service) FloatingWindow(windowID string) (FloatingWindowState, bool) {
	s.mu.RLock()
	st, ok := s.floating[strings.TrimSpace(windowID)]
	s.mu.RUnlock()
	return st, ok
}

// CloseFloatingWindow closes a floating window from the host UI. Closing a "music" floating window
// immediately stops background audio playback and cleans up temporary stream files (R-07 defense).
func (s *Service) CloseFloatingWindow(windowID string) error {
	cleanID := strings.TrimSpace(windowID)
	s.mu.Lock()
	st, ok := s.floating[cleanID]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	st.Open = false
	s.floating[cleanID] = st
	isMusic := st.Spec.Kind == "music"
	driver := s.floatingDriver
	s.mu.Unlock()

	if isMusic {
		s.MusicStop()
	}
	if driver != nil {
		return driver.CloseFloating(cleanID)
	}
	return nil
}

// NotifyFloatingClosed records that the native OS window for windowID was closed by the user,
// stopping background audio immediately if it was a mini music player window.
func (s *Service) NotifyFloatingClosed(windowID string) {
	cleanID := strings.TrimSpace(windowID)
	s.mu.Lock()
	st, ok := s.floating[cleanID]
	if !ok {
		s.mu.Unlock()
		return
	}
	st.Open = false
	s.floating[cleanID] = st
	isMusic := st.Spec.Kind == "music"
	s.mu.Unlock()

	if isMusic {
		s.MusicStop()
	}
}

func (s *Service) buildBiliCoverURL(pic string) string {
	if s.mediaSrv == nil {
		return ""
	}
	norm, ok := normalizeBiliCoverInput(pic)
	if !ok {
		return ""
	}
	return s.mediaSrv.BuildProtectedURL("/bili/cover", url.Values{"url": {norm}})
}

func (s *Service) buildBiliAudioURL(bvid string, cid int64) string {
	if s.mediaSrv == nil || !isValidBVID(bvid) {
		return ""
	}
	q := url.Values{"bvid": {bvid}}
	if cid > 0 {
		q.Set("cid", strconv.FormatInt(cid, 10))
	}
	return s.mediaSrv.BuildProtectedURL("/bili/audio", q)
}

func (s *Service) isVerifiedProtectedCoverURL(rawURL string) bool {
	return s.isVerifiedProtectedMediaURL(rawURL, "/bili/cover", "/icon")
}

func (s *Service) isVerifiedProtectedAudioURL(rawURL string) bool {
	return s.isVerifiedProtectedMediaURL(rawURL, "/bili/audio")
}

func (s *Service) isVerifiedProtectedMediaURL(rawURL string, allowedPaths ...string) bool {
	if s.mediaSrv == nil || rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" || u.Host != s.mediaSrv.Addr() {
		return false
	}
	pathOK := slices.Contains(allowedPaths, u.Path)
	if !pathOK {
		return false
	}
	gotTok := u.Query().Get("token")
	wantTok := s.mediaSrv.Token()
	if len(gotTok) == 0 || len(gotTok) != len(wantTok) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(gotTok), []byte(wantTok)) == 1
}

func (s *Service) isLoopbackBiliAudioURL(rawURL string) bool {
	return isLoopbackPathURL(rawURL, "/bili/audio")
}

func isLoopbackPathURL(rawURL, wantPath string) bool {
	if rawURL == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Path != wantPath {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (s *Service) hydrateMusicTrack(tr MusicTrack) MusicTrack {
	out := tr
	out.BVID = strings.TrimSpace(out.BVID)
	if s.mediaSrv != nil && isValidBVID(out.BVID) {
		if out.AudioURL == "" || isLoopbackPathURL(out.AudioURL, "/bili/audio") {
			out.AudioURL = s.buildBiliAudioURL(out.BVID, out.CID)
		}
		if out.Pic != "" && (out.CoverURL == "" || isLoopbackPathURL(out.CoverURL, "/bili/cover")) {
			out.CoverURL = s.buildBiliCoverURL(out.Pic)
		}
	}
	return out
}

// MusicGetState returns a live snapshot of the pure-Go audio queue and playback position.
func (s *Service) MusicGetState() MusicState {
	return s.audio.getState()
}

// MusicPlay loads and plays the given queue state via pure-Go mygo/audio with automatic primary->backup stream failover.
func (s *Service) MusicPlay(state MusicState) {
	s.audio.play(state)
}

// MusicSync updates or restores the persisted music queue (hydrating fresh loopback port/token URLs) without restarting an active track.
func (s *Service) MusicSync(state MusicState) {
	s.audio.syncState(state)
}

// MusicToggle toggles play/pause on the current queue track (or starts loading if restored in paused state).
func (s *Service) MusicToggle() {
	s.audio.toggle()
}

// MusicNext advances to the next track in the queue (safe no-op on empty queue).
func (s *Service) MusicNext() {
	s.audio.next()
}

// MusicPrev moves to the previous track in the queue with strict boundary normalization (never panics on empty queue or negative Index).
func (s *Service) MusicPrev() {
	s.audio.prev()
}

// MusicSeek moves playback position to sec seconds from the start of the active track.
func (s *Service) MusicSeek(sec float64) {
	s.audio.seek(sec)
}

// MusicSetVolume updates player gain in [0, 1] and mute state.
func (s *Service) MusicSetVolume(vol float64, muted bool) {
	s.audio.setVolume(vol, muted)
}

// MusicStop immediately closes the active audio.Player and deletes all temporary audio files.
func (s *Service) MusicStop() {
	s.audio.stop()
}

// SetOnMusicChange registers a callback notified whenever queue or playback state changes.
func (s *Service) SetOnMusicChange(fn func(MusicState)) {
	s.audio.setOnChange(fn)
}

// Flush synchronously drains all pending coalesced plugin KV mutations to SQLite.
func (s *Service) Flush() error {
	return s.kv.flushAllSync()
}

// Close interrupts all running Goja VMs, stops audio playback and removes temporary audio files,
// terminates background KV goroutines, and synchronously flushes 100% of dirty KV data to SQLite.
func (s *Service) Close() error {
	var runtimes []*pluginRuntime

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for _, e := range s.entries {
		if e != nil && e.rt != nil {
			runtimes = append(runtimes, e.rt)
			e.rt = nil
		}
	}
	s.mu.Unlock()

	for _, rt := range runtimes {
		rt.Interrupt("插件服务正在关闭")
	}
	for _, rt := range runtimes {
		rt.mu.Lock()
		rt.mu.Unlock()
	}

	s.audio.close()
	return s.kv.close()
}

func readAndValidateManifest(pluginDir string) (PluginManifest, error) {
	manifestPath := filepath.Join(pluginDir, "plugin.json")
	f, err := os.Open(manifestPath)
	if err != nil {
		return PluginManifest{}, fmt.Errorf("未找到 plugin.json: %w", err)
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil || stat.IsDir() {
		return PluginManifest{}, errors.New("plugin.json 不是有效文件")
	}
	if stat.Size() <= 0 || stat.Size() > maxManifestFileBytes {
		return PluginManifest{}, errors.New("plugin.json 文件大小非法")
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxManifestFileBytes))
	if err != nil {
		return PluginManifest{}, fmt.Errorf("读取 plugin.json 失败: %w", err)
	}

	var m PluginManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return PluginManifest{}, fmt.Errorf("解析 plugin.json 格式失败: %w", err)
	}

	m.ID = strings.TrimSpace(m.ID)
	if err := validatePluginID(m.ID); err != nil {
		return PluginManifest{}, err
	}

	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return PluginManifest{}, errors.New("plugin.json 缺少插件名称 name")
	}
	if strings.TrimSpace(m.Version) == "" {
		m.Version = "1.0.0"
	}

	mainRel := strings.TrimSpace(m.Main)
	if mainRel == "" {
		mainRel = "main.js"
	}
	if err := validateRelativePluginPath(mainRel); err != nil {
		return PluginManifest{}, fmt.Errorf("非法入口文件 main %q: %w", m.Main, err)
	}
	m.Main = filepath.ToSlash(filepath.Clean(mainRel))

	mainFull := filepath.Join(pluginDir, filepath.FromSlash(m.Main))
	mainInfo, err := os.Stat(mainFull)
	if err != nil || mainInfo.IsDir() {
		return PluginManifest{}, fmt.Errorf("入口脚本 %s 不存在", m.Main)
	}

	return m, nil
}

func validatePluginID(id string) error {
	if id == "" {
		return errors.New("插件 ID 不能为空")
	}
	if len(id) > 64 {
		return errors.New("插件 ID 长度不能超过 64 字符")
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, `/\:`) {
		return fmt.Errorf("非法插件 ID %q：禁止包含路径穿越字符", id)
	}
	first := id[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return fmt.Errorf("非法插件 ID %q：必须以字母或数字开头", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.') {
			return fmt.Errorf("非法插件 ID %q：包含不允许的字符", id)
		}
	}
	return nil
}

func validateRelativePluginPath(rel string) error {
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return errors.New("必须为插件目录内的相对路径")
	}
	norm := strings.ReplaceAll(rel, `\`, "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return errors.New("禁止包含 .. 上级路径")
		}
	}
	clean := filepath.Clean(filepath.FromSlash(norm))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return errors.New("路径越出插件目录")
	}
	return nil
}

func validateSourceTreeNoSymlinkEscape(realRoot string) error {
	var fileCount int
	var totalBytes int64

	return filepath.WalkDir(realRoot, func(currPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if currPath == realRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() && strings.HasPrefix(name, ".staging-") {
			return filepath.SkipDir
		}

		fileCount++
		if fileCount > maxInstallPluginFiles {
			return errors.New("插件包含文件数量超过安全上限")
		}

		linfo, err := os.Lstat(currPath)
		if err != nil {
			return err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(currPath)
			if err != nil {
				return fmt.Errorf("插件内包含失效的符号链接 %s", name)
			}
			if !isSameOrSubpath(realRoot, resolved) {
				return fmt.Errorf("禁止安装：检测到逃逸出插件目录的符号链接 %s", name)
			}
			tinfo, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if tinfo.IsDir() {
				return fmt.Errorf("禁止安装包含目录符号链接的插件 %s", name)
			}
			totalBytes += tinfo.Size()
		} else if linfo.Mode().IsRegular() {
			totalBytes += linfo.Size()
		} else if !linfo.IsDir() {
			return fmt.Errorf("插件包含不支持的特殊文件类型 %s", name)
		}

		if totalBytes > maxInstallTotalBytes {
			return errors.New("插件总文件体积超过 16MB 安全上限")
		}
		return nil
	})
}

func copyValidatedPluginTree(realRoot, dstRoot string) error {
	return filepath.WalkDir(realRoot, func(currPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if currPath == realRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() && strings.HasPrefix(name, ".staging-") {
			return filepath.SkipDir
		}

		rel, err := filepath.Rel(realRoot, currPath)
		if err != nil {
			return err
		}
		if err := validateRelativePluginPath(rel); err != nil {
			return err
		}
		dstPath := filepath.Join(dstRoot, rel)

		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}

		// Open regular file (or validated in-tree file symlink) and copy contents cleanly.
		srcFile, err := os.Open(currPath)
		if err != nil {
			return err
		}
		defer srcFile.Close()

		info, err := srcFile.Stat()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return errors.New("检测到非法目录符号链接")
		}

		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		dstFile, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(dstFile, io.LimitReader(srcFile, maxInstallTotalBytes))
		closeErr := dstFile.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

func isSameOrSubpath(rootDir, target string) bool {
	realRoot, err1 := filepath.EvalSymlinks(rootDir)
	realTarget, err2 := filepath.EvalSymlinks(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isStrictSubpath(rootDir, target string) bool {
	absRoot, err1 := filepath.Abs(rootDir)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
