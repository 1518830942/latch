package settings

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/1518830942/latch/internal/store"
)

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st, dir
}

func TestDefaultsPersistenceAndNoOpSkip(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	svc, err := New(st, "http://127.0.0.1:51234")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	def := svc.CurrentConfig()
	if def != DefaultConfig() {
		t.Fatalf("unexpected initial config: %+v", def)
	}

	view := svc.Get()
	if view.MediaBaseURL != "http://127.0.0.1:51234" {
		t.Fatalf("unexpected MediaBaseURL: %q", view.MediaBaseURL)
	}
	if view.DataDir != st.DataDir() {
		t.Fatalf("unexpected DataDir: %q != %q", view.DataDir, st.DataDir())
	}
	if len(view.PresetShortcuts) < 3 {
		t.Fatalf("expected preset shortcuts, got %v", view.PresetShortcuts)
	}
	// Mutating returned slice must not corrupt service presets.
	view.PresetShortcuts[0] = "MUTATED"
	if svc.Get().PresetShortcuts[0] != "Alt+Space" {
		t.Fatalf("PresetShortcuts slice was aliased")
	}

	var shortcutCalls int
	svc.SetShortcutHandler(func(oldSC, newSC string) error {
		shortcutCalls++
		return nil
	})

	// Unchanged config with Registered == true must skip SQLite write and handler call.
	genBefore := st.CommitGen()
	if _, err := svc.Update(def); err != nil {
		t.Fatalf("no-op Update failed: %v", err)
	}
	if st.CommitGen() != genBefore {
		t.Fatalf("expected no SQLite write on unchanged config, gen %d -> %d", genBefore, st.CommitGen())
	}
	if shortcutCalls != 0 {
		t.Fatalf("expected 0 shortcut handler calls on no-op, got %d", shortcutCalls)
	}

	// Mutate every field and verify cold-restart persistence.
	if err := svc.SetTheme("DARK"); err != nil {
		t.Fatalf("SetTheme: %v", err)
	}
	if err := svc.SetHideOnBlur(false); err != nil {
		t.Fatalf("SetHideOnBlur: %v", err)
	}
	if err := svc.SetAutoResetSec(0); err != nil {
		t.Fatalf("SetAutoResetSec(0): %v", err)
	}
	if err := svc.SetAutoResetSec(120); err != nil {
		t.Fatalf("SetAutoResetSec(120): %v", err)
	}
	if err := svc.SetClipboardSense(false); err != nil {
		t.Fatalf("SetClipboardSense: %v", err)
	}
	if err := svc.SetAllowAnyWebFav(false); err != nil {
		t.Fatalf("SetAllowAnyWebFav: %v", err)
	}
	var loginStates []bool
	svc.SetOpenAtLoginHandler(func(open bool) error {
		loginStates = append(loginStates, open)
		return nil
	})
	if err := svc.SetOpenAtLogin(true); err != nil {
		t.Fatalf("SetOpenAtLogin: %v", err)
	}
	if _, err := svc.UpdateShortcut("  Alt+Q  "); err != nil {
		t.Fatalf("UpdateShortcut: %v", err)
	}

	want := Config{
		Shortcut:       "Alt+Q",
		Theme:          "dark",
		HideOnBlur:     false,
		AutoResetSec:   120,
		ClipboardSense: false,
		OpenAtLogin:    true,
		AllowAnyWebFav: false,
	}
	if got := svc.CurrentConfig(); got != want {
		t.Fatalf("config mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if len(loginStates) != 1 || !loginStates[0] {
		t.Fatalf("unexpected login handler calls: %v", loginStates)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Reopen same data directory and confirm every setting survived.
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()

	svc2, err := New(st2, "http://127.0.0.1:59999")
	if err != nil {
		t.Fatalf("New after reopen: %v", err)
	}
	if got := svc2.CurrentConfig(); got != want {
		t.Fatalf("persisted config mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestValidationRejectsIllegalParameters(t *testing.T) {
	st, _ := openTestStore(t)
	svc, err := New(st, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []struct {
		name string
		fn   func() error
	}{
		{
			name: "empty shortcut",
			fn: func() error {
				_, err := svc.UpdateShortcut("   ")
				return err
			},
		},
		{
			name: "control char in shortcut",
			fn: func() error {
				_, err := svc.UpdateShortcut("Alt+\nSpace")
				return err
			},
		},
		{
			name: "DEL char in shortcut",
			fn: func() error {
				_, err := svc.UpdateShortcut("Alt+\x7fQ")
				return err
			},
		},
		{
			name: "overlong shortcut (>64)",
			fn: func() error {
				_, err := svc.UpdateShortcut("Alt+" + strings.Repeat("A", 61))
				return err
			},
		},
		{
			name: "invalid theme",
			fn: func() error {
				return svc.SetTheme("neon-pink")
			},
		},
		{
			name: "negative autoResetSec",
			fn: func() error {
				return svc.SetAutoResetSec(-1)
			},
		},
		{
			name: "too small non-zero autoResetSec",
			fn: func() error {
				return svc.SetAutoResetSec(4)
			},
		},
		{
			name: "too large autoResetSec",
			fn: func() error {
				return svc.SetAutoResetSec(3601)
			},
		},
	}

	genBefore := st.CommitGen()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.fn(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if got := svc.CurrentConfig(); got != DefaultConfig() {
				t.Fatalf("state mutated on invalid input %s: %+v", tc.name, got)
			}
		})
	}
	if st.CommitGen() != genBefore {
		t.Fatalf("SQLite was written despite invalid inputs")
	}

	// Boundary valid values: 64-byte shortcut, 0, 5, 3600.
	sc64 := "Alt+" + strings.Repeat("K", 60)
	if _, err := svc.UpdateShortcut(sc64); err != nil {
		t.Fatalf("expected 64-char shortcut to pass: %v", err)
	}
	for _, sec := range []int{0, 5, 3600} {
		if err := svc.SetAutoResetSec(sec); err != nil {
			t.Fatalf("expected AutoResetSec=%d to pass: %v", sec, err)
		}
	}
}

func TestShortcutRollbackAndRetryOnFailure(t *testing.T) {
	st, _ := openTestStore(t)
	svc, err := New(st, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. Startup conflict status -> retry same shortcut fails once, then succeeds on retry.
	svc.SetShortcutStatus("Alt+Space", false, "快捷键已被其他应用占用")
	if svc.Get().ShortcutStatus.Registered {
		t.Fatalf("expected Registered=false after conflict report")
	}

	failNext := true
	activeOSHotkey := "NONE"
	svc.SetShortcutHandler(func(oldSC, newSC string) error {
		if failNext {
			return errors.New("系统热键冲突")
		}
		activeOSHotkey = newSC
		return nil
	})

	// Retry #1 fails -> stays unregistered with error, no DB mutation.
	if _, err := svc.Update(svc.CurrentConfig()); err == nil {
		t.Fatalf("expected retry error when failNext=true")
	}
	if svc.Get().ShortcutStatus.Registered {
		t.Fatalf("expected Registered=false after failed retry")
	}

	// Retry #2 succeeds even though Config is unchanged!
	failNext = false
	v, err := svc.Update(svc.CurrentConfig())
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if !v.ShortcutStatus.Registered || v.ShortcutStatus.ConflictErr != "" {
		t.Fatalf("expected Registered=true and empty ConflictErr, got %+v", v.ShortcutStatus)
	}
	if activeOSHotkey != "Alt+Space" {
		t.Fatalf("expected OS hotkey Alt+Space, got %q", activeOSHotkey)
	}

	// 2. Changing shortcut to Alt+Q fails -> memory & DB remain Alt+Space, then retry Alt+Q succeeds.
	failNext = true
	if _, err := svc.UpdateShortcut("Alt+Q"); err == nil {
		t.Fatalf("expected UpdateShortcut failure")
	}
	if svc.CurrentConfig().Shortcut != "Alt+Space" {
		t.Fatalf("shortcut should remain Alt+Space, got %q", svc.CurrentConfig().Shortcut)
	}
	if !svc.Get().ShortcutStatus.Registered || svc.Get().ShortcutStatus.Shortcut != "Alt+Space" {
		t.Fatalf("previous valid shortcut status was corrupted: %+v", svc.Get().ShortcutStatus)
	}

	failNext = false
	v, err = svc.UpdateShortcut("Alt+Q")
	if err != nil {
		t.Fatalf("retry UpdateShortcut(Alt+Q) failed: %v", err)
	}
	if svc.CurrentConfig().Shortcut != "Alt+Q" || activeOSHotkey != "Alt+Q" || !v.ShortcutStatus.Registered {
		t.Fatalf("unexpected state after successful retry: cfg=%+v os=%q view=%+v", svc.CurrentConfig(), activeOSHotkey, v.ShortcutStatus)
	}

	// 3. Combined update where Shortcut succeeds, then OpenAtLogin fails -> must roll back OS shortcut to Alt+Q!
	svc.SetOpenAtLoginHandler(func(open bool) error {
		return errors.New("登录项权限被拒绝")
	})
	next := svc.CurrentConfig()
	next.Shortcut = "CmdOrCtrl+Shift+Space"
	next.OpenAtLogin = true
	if _, err := svc.Update(next); err == nil {
		t.Fatalf("expected OpenAtLogin failure")
	}
	if activeOSHotkey != "Alt+Q" {
		t.Fatalf("OS hotkey was NOT rolled back to Alt+Q after OpenAtLogin error: got %q", activeOSHotkey)
	}
	if svc.CurrentConfig().Shortcut != "Alt+Q" || svc.CurrentConfig().OpenAtLogin {
		t.Fatalf("in-memory config was corrupted: %+v", svc.CurrentConfig())
	}

	// 4. SQLite persistence fails AFTER both Shortcut and OpenAtLogin handlers succeed -> must roll back BOTH!
	activeLogin := false
	svc.SetOpenAtLoginHandler(func(open bool) error {
		activeLogin = open
		return nil
	})
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	next2 := svc.CurrentConfig()
	next2.Shortcut = "CmdOrCtrl+Shift+Space"
	next2.OpenAtLogin = true
	next2.Theme = "light"
	if _, err := svc.Update(next2); err == nil {
		t.Fatalf("expected SQLite error after closing store")
	}
	if activeOSHotkey != "Alt+Q" {
		t.Fatalf("OS hotkey was NOT rolled back after SQLite failure: got %q", activeOSHotkey)
	}
	if activeLogin {
		t.Fatalf("OpenAtLogin was NOT rolled back after SQLite failure")
	}
	if got := svc.CurrentConfig(); got.Shortcut != "Alt+Q" || got.OpenAtLogin || got.Theme != "system" {
		t.Fatalf("in-memory config left dirty after SQLite failure: %+v", got)
	}
}

func TestConcurrentLockFreeReadsAndSerializedWrites(t *testing.T) {
	st, _ := openTestStore(t)
	svc, err := New(st, "http://127.0.0.1:50000")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var hotkeyMu sync.Mutex
	curHotkey := DefaultShortcut
	svc.SetShortcutHandler(func(oldSC, newSC string) error {
		hotkeyMu.Lock()
		curHotkey = newSC
		hotkeyMu.Unlock()
		return nil
	})
	svc.SetOpenAtLoginHandler(func(open bool) error {
		return nil
	})

	var stop atomic.Bool
	var readWG sync.WaitGroup
	for r := 0; r < 16; r++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for !stop.Load() {
				cfg := svc.CurrentConfig()
				if _, err := ValidateConfig(cfg); err != nil {
					t.Errorf("concurrent reader observed invalid config %+v: %v", cfg, err)
					return
				}
				v := svc.Get()
				if _, err := ValidateConfig(v.Config); err != nil {
					t.Errorf("concurrent Get observed invalid config %+v: %v", v.Config, err)
					return
				}
			}
		}()
	}

	themes := []string{ThemeSystem, ThemeLight, ThemeDark}
	shortcuts := []string{"Alt+Space", "CmdOrCtrl+Shift+Space", "Alt+Q"}
	resets := []int{0, 15, 60, 300}

	var writeWG sync.WaitGroup
	for w := 0; w < 8; w++ {
		writeWG.Add(1)
		go func(worker int) {
			defer writeWG.Done()
			for i := 0; i < 30; i++ {
				switch (worker + i) % 7 {
				case 0:
					_ = svc.SetTheme(themes[i%len(themes)])
				case 1:
					_ = svc.SetHideOnBlur(i%2 == 0)
				case 2:
					_ = svc.SetAutoResetSec(resets[i%len(resets)])
				case 3:
					_ = svc.SetClipboardSense(i%2 == 1)
				case 4:
					_ = svc.SetOpenAtLogin(i%2 == 0)
				case 5:
					_ = svc.SetAllowAnyWebFav(i%2 == 1)
				case 6:
					_, _ = svc.UpdateShortcut(shortcuts[i%len(shortcuts)])
				}
			}
		}(w)
	}

	writeWG.Wait()
	stop.Store(true)
	readWG.Wait()

	hotkeyMu.Lock()
	finalOSHotkey := curHotkey
	hotkeyMu.Unlock()

	if got := svc.CurrentConfig().Shortcut; got != finalOSHotkey {
		t.Fatalf("final OS hotkey %q diverged from final config shortcut %q", finalOSHotkey, got)
	}
}
