package settings

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/store"
	"github.com/egoist/mygo"
)

const (
	// DefaultShortcut is the default global hotkey ("Alt+Space", Option+Space on macOS).
	DefaultShortcut = "Alt+Space"

	ThemeSystem = "system"
	ThemeLight  = "light"
	ThemeDark   = "dark"

	DefaultTheme          = ThemeSystem
	DefaultHideOnBlur     = true
	DefaultAutoResetSec   = 60
	DefaultClipboardSense = true
	DefaultOpenAtLogin    = false
	DefaultAllowAnyWebFav = true

	maxShortcutLen = 64
	minAutoReset   = 5
	maxAutoReset   = 3600

	KeyShortcut       = "shortcut"
	KeyTheme          = "theme"
	KeyHideOnBlur     = "hide_on_blur"
	KeyAutoResetSec   = "auto_reset_sec"
	KeyClipboardSense = "clipboard_sense"
	KeyOpenAtLogin    = "open_at_login"
	KeyAllowAnyWebFav = "allow_any_web_fav"
)

var defaultPresetShortcuts = []string{
	"Alt+Space",
	"CmdOrCtrl+Shift+Space",
	"Alt+Q",
}

// Config holds user-configurable runtime preferences.
type Config struct {
	Shortcut       string `json:"shortcut"`
	Theme          string `json:"theme"`
	HideOnBlur     bool   `json:"hideOnBlur"`
	AutoResetSec   int    `json:"autoResetSec"`
	ClipboardSense bool   `json:"clipboardSense"`
	OpenAtLogin    bool   `json:"openAtLogin"`
	AllowAnyWebFav bool   `json:"allowAnyWebFav"`
}

// ShortcutStatus tracks global hotkey registration state and conflict feedback.
type ShortcutStatus struct {
	Shortcut    string `json:"shortcut"`
	Registered  bool   `json:"registered"`
	ConflictErr string `json:"conflictErr"`
}

// View bundles the active configuration snapshot, hotkey status, and workspace metadata for UI rendering.
type View struct {
	Config          Config         `json:"config"`
	ShortcutStatus  ShortcutStatus `json:"shortcutStatus"`
	MediaBaseURL    string         `json:"mediaBaseURL"`
	DataDir         string         `json:"dataDir"`
	PresetShortcuts []string       `json:"presetShortcuts"`
}

type stateSnapshot struct {
	cfg    Config
	status ShortcutStatus
}

type kvDiff struct {
	key    string
	oldVal string
	newVal string
}

// Service provides O(1) lock-free configuration reads and serialized transactional preference mutations
// with full rollback when OS hotkey / login registration or SQLite persistence fails.
type Service struct {
	st           *store.Store
	mediaBaseURL string
	dataDir      string

	cfgPtr  atomic.Pointer[Config]
	snapPtr atomic.Pointer[stateSnapshot]

	mu                 sync.Mutex
	shortcutHandler    func(oldShortcut, newShortcut string) error
	openAtLoginHandler func(open bool) error
}

// DefaultConfig returns the factory configuration values.
func DefaultConfig() Config {
	return Config{
		Shortcut:       DefaultShortcut,
		Theme:          DefaultTheme,
		HideOnBlur:     DefaultHideOnBlur,
		AutoResetSec:   DefaultAutoResetSec,
		ClipboardSense: DefaultClipboardSense,
		OpenAtLogin:    DefaultOpenAtLogin,
		AllowAnyWebFav: DefaultAllowAnyWebFav,
	}
}

// ValidateConfig normalizes and validates a candidate Config.
func ValidateConfig(cfg Config) (Config, error) {
	sc, err := validateShortcut(cfg.Shortcut)
	if err != nil {
		return Config{}, err
	}
	cfg.Shortcut = sc

	th, err := validateTheme(cfg.Theme)
	if err != nil {
		return Config{}, err
	}
	cfg.Theme = th

	if err := validateAutoResetSec(cfg.AutoResetSec); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func validateShortcut(raw string) (string, error) {
	sc := strings.TrimSpace(raw)
	if sc == "" {
		return "", errors.New("全局快捷键不能为空")
	}
	if !utf8.ValidString(sc) {
		return "", errors.New("全局快捷键包含非法字符")
	}
	if len(sc) > maxShortcutLen {
		return "", fmt.Errorf("全局快捷键长度不能超过 %d 个字符", maxShortcutLen)
	}
	for _, r := range sc {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errors.New("全局快捷键不能包含控制字符")
		}
	}
	return sc, nil
}

func validateTheme(raw string) (string, error) {
	th := strings.ToLower(strings.TrimSpace(raw))
	switch th {
	case ThemeSystem, ThemeLight, ThemeDark:
		return th, nil
	default:
		return "", errors.New("主题模式仅支持跟随系统、浅色或深色")
	}
}

func validateAutoResetSec(sec int) error {
	if sec == 0 || (sec >= minAutoReset && sec <= maxAutoReset) {
		return nil
	}
	return fmt.Errorf("失焦自动回首页时长须为 0（关闭）或 %d~%d 秒", minAutoReset, maxAutoReset)
}

func defaultOpenAtLogin(open bool) error {
	if mygo.App.IsReady() {
		return mygo.App.SetOpenAtLogin(open)
	}
	return nil
}

// New loads persisted preferences via store.GetSetting and publishes the initial lock-free snapshot.
func New(st *store.Store, mediaBaseURL string) (*Service, error) {
	if st == nil {
		return nil, errors.New("存储实例不能为空")
	}

	cfg, err := loadPersistedConfig(st)
	if err != nil {
		return nil, err
	}

	s := &Service{
		st:                 st,
		mediaBaseURL:       strings.TrimSpace(mediaBaseURL),
		dataDir:            st.DataDir(),
		openAtLoginHandler: defaultOpenAtLogin,
	}

	cfgCopy := cfg
	initSnap := stateSnapshot{
		cfg: cfgCopy,
		status: ShortcutStatus{
			Shortcut:   cfgCopy.Shortcut,
			Registered: true,
		},
	}
	s.cfgPtr.Store(&cfgCopy)
	s.snapPtr.Store(&initSnap)
	return s, nil
}

func loadPersistedConfig(st *store.Store) (Config, error) {
	cfg := DefaultConfig()

	if val, ok, err := st.GetSetting(KeyShortcut); err != nil {
		return Config{}, err
	} else if ok {
		if sc, vErr := validateShortcut(val); vErr == nil {
			cfg.Shortcut = sc
		}
	}

	if val, ok, err := st.GetSetting(KeyTheme); err != nil {
		return Config{}, err
	} else if ok {
		if th, vErr := validateTheme(val); vErr == nil {
			cfg.Theme = th
		}
	}

	if val, ok, err := st.GetSetting(KeyHideOnBlur); err != nil {
		return Config{}, err
	} else if ok {
		if b, pErr := strconv.ParseBool(strings.TrimSpace(val)); pErr == nil {
			cfg.HideOnBlur = b
		}
	}

	if val, ok, err := st.GetSetting(KeyAutoResetSec); err != nil {
		return Config{}, err
	} else if ok {
		if n, pErr := strconv.Atoi(strings.TrimSpace(val)); pErr == nil && validateAutoResetSec(n) == nil {
			cfg.AutoResetSec = n
		}
	}

	if val, ok, err := st.GetSetting(KeyClipboardSense); err != nil {
		return Config{}, err
	} else if ok {
		if b, pErr := strconv.ParseBool(strings.TrimSpace(val)); pErr == nil {
			cfg.ClipboardSense = b
		}
	}

	if val, ok, err := st.GetSetting(KeyOpenAtLogin); err != nil {
		return Config{}, err
	} else if ok {
		if b, pErr := strconv.ParseBool(strings.TrimSpace(val)); pErr == nil {
			cfg.OpenAtLogin = b
		}
	}

	if val, ok, err := st.GetSetting(KeyAllowAnyWebFav); err != nil {
		return Config{}, err
	} else if ok {
		if b, pErr := strconv.ParseBool(strings.TrimSpace(val)); pErr == nil {
			cfg.AllowAnyWebFav = b
		}
	}

	return cfg, nil
}

// CurrentConfig returns the active Config in O(1) via atomic.Pointer without locking.
func (s *Service) CurrentConfig() Config {
	if s == nil {
		return DefaultConfig()
	}
	if p := s.cfgPtr.Load(); p != nil {
		return *p
	}
	return DefaultConfig()
}

// Get returns a consistent View snapshot without blocking readers.
func (s *Service) Get() View {
	if s == nil {
		def := DefaultConfig()
		return View{
			Config: def,
			ShortcutStatus: ShortcutStatus{
				Shortcut:   def.Shortcut,
				Registered: false,
			},
			PresetShortcuts: slices.Clone(defaultPresetShortcuts),
		}
	}
	snap := s.snapPtr.Load()
	if snap == nil {
		def := DefaultConfig()
		return View{
			Config:          def,
			MediaBaseURL:    s.mediaBaseURL,
			DataDir:         s.dataDir,
			PresetShortcuts: slices.Clone(defaultPresetShortcuts),
		}
	}
	return s.viewFromSnap(*snap)
}

func (s *Service) viewFromSnap(snap stateSnapshot) View {
	return View{
		Config:          snap.cfg,
		ShortcutStatus:  snap.status,
		MediaBaseURL:    s.mediaBaseURL,
		DataDir:         s.dataDir,
		PresetShortcuts: slices.Clone(defaultPresetShortcuts),
	}
}

// SetShortcutHandler registers the OS global hotkey rebind callback.
func (s *Service) SetShortcutHandler(fn func(oldShortcut, newShortcut string) error) {
	s.mu.Lock()
	s.shortcutHandler = fn
	s.mu.Unlock()
}

// SetOpenAtLoginHandler registers the OS login-item callback (nil restores default mygo behavior).
func (s *Service) SetOpenAtLoginHandler(fn func(open bool) error) {
	s.mu.Lock()
	if fn == nil {
		s.openAtLoginHandler = defaultOpenAtLogin
	} else {
		s.openAtLoginHandler = fn
	}
	s.mu.Unlock()
}

// SetShortcutStatus records the latest global hotkey registration result from the desktop shell.
func (s *Service) SetShortcutStatus(shortcut string, ok bool, errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	curSnap := *s.snapPtr.Load()
	sc := strings.TrimSpace(shortcut)
	if sc == "" {
		sc = curSnap.cfg.Shortcut
	}
	conflict := ""
	if !ok {
		conflict = strings.TrimSpace(errMsg)
	}
	nextSnap := stateSnapshot{
		cfg: curSnap.cfg,
		status: ShortcutStatus{
			Shortcut:    sc,
			Registered:  ok,
			ConflictErr: conflict,
		},
	}
	s.snapPtr.Store(&nextSnap)
}

// Update validates and applies a full Config transition atomically under serialization lock,
// rolling back OS handlers and persisted keys if any step fails.
func (s *Service) Update(next Config) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyLocked(next)
}

// UpdateShortcut changes or retries registering the global shortcut while preserving other fields.
func (s *Service) UpdateShortcut(sc string) (View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.Shortcut = sc
	return s.applyLocked(next)
}

// SetTheme changes the UI theme preference ("system", "light", or "dark").
func (s *Service) SetTheme(theme string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.Theme = theme
	_, err := s.applyLocked(next)
	return err
}

// SetHideOnBlur toggles hiding the launcher window on focus loss.
func (s *Service) SetHideOnBlur(v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.HideOnBlur = v
	_, err := s.applyLocked(next)
	return err
}

// SetOpenAtLogin toggles launching the app on user login.
func (s *Service) SetOpenAtLogin(v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.OpenAtLogin = v
	_, err := s.applyLocked(next)
	return err
}

// SetClipboardSense toggles lightweight clipboard hints when summoning the panel.
func (s *Service) SetClipboardSense(v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.ClipboardSense = v
	_, err := s.applyLocked(next)
	return err
}

// SetAutoResetSec changes the idle blur duration before resetting to home view (0 or 5..3600).
func (s *Service) SetAutoResetSec(sec int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.AutoResetSec = sec
	_, err := s.applyLocked(next)
	return err
}

// SetAllowAnyWebFav toggles allowing arbitrary HTTP(S) web links in Favorites.
func (s *Service) SetAllowAnyWebFav(v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.snapPtr.Load().cfg
	next.AllowAnyWebFav = v
	_, err := s.applyLocked(next)
	return err
}

func (s *Service) applyLocked(rawNext Config) (View, error) {
	curSnap := *s.snapPtr.Load()
	next, err := ValidateConfig(rawNext)
	if err != nil {
		return s.viewFromSnap(curSnap), err
	}

	prev := curSnap.cfg
	prevStatus := curSnap.status

	cfgChanged := next != prev
	needShortcut := next.Shortcut != prev.Shortcut || !prevStatus.Registered || prevStatus.Shortcut != next.Shortcut
	needLogin := next.OpenAtLogin != prev.OpenAtLogin

	// Fast path: nothing changed and previous shortcut registration succeeded.
	if !cfgChanged && !needShortcut {
		return s.viewFromSnap(curSnap), nil
	}

	shortcutApplied := false
	if needShortcut && s.shortcutHandler != nil {
		if hErr := s.shortcutHandler(prev.Shortcut, next.Shortcut); hErr != nil {
			if !cfgChanged && !prevStatus.Registered {
				failedSnap := stateSnapshot{
					cfg: prev,
					status: ShortcutStatus{
						Shortcut:    prev.Shortcut,
						Registered:  false,
						ConflictErr: hErr.Error(),
					},
				}
				s.snapPtr.Store(&failedSnap)
				return s.viewFromSnap(failedSnap), hErr
			}
			return s.viewFromSnap(curSnap), hErr
		}
		shortcutApplied = true
	}

	loginApplied := false
	if needLogin && s.openAtLoginHandler != nil {
		if lErr := s.openAtLoginHandler(next.OpenAtLogin); lErr != nil {
			if shortcutApplied && next.Shortcut != prev.Shortcut && s.shortcutHandler != nil {
				_ = s.shortcutHandler(next.Shortcut, prev.Shortcut)
			}
			return s.viewFromSnap(curSnap), lErr
		}
		loginApplied = true
	}

	if cfgChanged {
		diffs := collectDiffs(prev, next)
		written := make([]kvDiff, 0, len(diffs))
		for _, d := range diffs {
			if dbErr := s.st.SetSetting(d.key, d.newVal); dbErr != nil {
				for i := len(written) - 1; i >= 0; i-- {
					_ = s.st.SetSetting(written[i].key, written[i].oldVal)
				}
				if loginApplied && s.openAtLoginHandler != nil {
					_ = s.openAtLoginHandler(prev.OpenAtLogin)
				}
				if shortcutApplied && next.Shortcut != prev.Shortcut && s.shortcutHandler != nil {
					_ = s.shortcutHandler(next.Shortcut, prev.Shortcut)
				}
				return s.viewFromSnap(curSnap), dbErr
			}
			written = append(written, d)
		}
	}

	newStatus := prevStatus
	if needShortcut {
		newStatus = ShortcutStatus{
			Shortcut:    next.Shortcut,
			Registered:  true,
			ConflictErr: "",
		}
	} else {
		newStatus.Shortcut = next.Shortcut
	}

	cfgCopy := next
	newSnap := stateSnapshot{
		cfg:    cfgCopy,
		status: newStatus,
	}
	s.cfgPtr.Store(&cfgCopy)
	s.snapPtr.Store(&newSnap)
	return s.viewFromSnap(newSnap), nil
}

func collectDiffs(prev, next Config) []kvDiff {
	var diffs []kvDiff
	if prev.Shortcut != next.Shortcut {
		diffs = append(diffs, kvDiff{
			key:    KeyShortcut,
			oldVal: prev.Shortcut,
			newVal: next.Shortcut,
		})
	}
	if prev.Theme != next.Theme {
		diffs = append(diffs, kvDiff{
			key:    KeyTheme,
			oldVal: prev.Theme,
			newVal: next.Theme,
		})
	}
	if prev.HideOnBlur != next.HideOnBlur {
		diffs = append(diffs, kvDiff{
			key:    KeyHideOnBlur,
			oldVal: strconv.FormatBool(prev.HideOnBlur),
			newVal: strconv.FormatBool(next.HideOnBlur),
		})
	}
	if prev.AutoResetSec != next.AutoResetSec {
		diffs = append(diffs, kvDiff{
			key:    KeyAutoResetSec,
			oldVal: strconv.Itoa(prev.AutoResetSec),
			newVal: strconv.Itoa(next.AutoResetSec),
		})
	}
	if prev.ClipboardSense != next.ClipboardSense {
		diffs = append(diffs, kvDiff{
			key:    KeyClipboardSense,
			oldVal: strconv.FormatBool(prev.ClipboardSense),
			newVal: strconv.FormatBool(next.ClipboardSense),
		})
	}
	if prev.OpenAtLogin != next.OpenAtLogin {
		diffs = append(diffs, kvDiff{
			key:    KeyOpenAtLogin,
			oldVal: strconv.FormatBool(prev.OpenAtLogin),
			newVal: strconv.FormatBool(next.OpenAtLogin),
		})
	}
	if prev.AllowAnyWebFav != next.AllowAnyWebFav {
		diffs = append(diffs, kvDiff{
			key:    KeyAllowAnyWebFav,
			oldVal: strconv.FormatBool(prev.AllowAnyWebFav),
			newVal: strconv.FormatBool(next.AllowAnyWebFav),
		})
	}
	return diffs
}
