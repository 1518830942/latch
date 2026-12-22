package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/latch/internal/desktop"
	"github.com/1518830942/latch/internal/media"
	"github.com/1518830942/latch/internal/nativeui"
	"github.com/1518830942/latch/internal/service/apps"
	"github.com/1518830942/latch/internal/service/favorites"
	"github.com/1518830942/latch/internal/service/filesearch"
	"github.com/1518830942/latch/internal/service/plugins"
	"github.com/1518830942/latch/internal/service/settings"
	"github.com/1518830942/latch/internal/service/todo"
	"github.com/1518830942/latch/internal/service/updater"
	"github.com/1518830942/latch/internal/service/vault"
	"github.com/1518830942/latch/internal/store"
)

//go:embed all:builtin-plugins
var builtinPluginsFS embed.FS

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Printf("latch exit: %v", err)
		os.Exit(1)
	}
}

func run(rawArgs []string) error {
	cleanArgs := desktop.FilterLaunchArgs(rawArgs)

	flagSet := flag.NewFlagSet("latch", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)

	dataDirFlag := flagSet.String("data-dir", "", "Latch 本地数据存储目录")
	indexRootsFlag := flagSet.String("index-roots", "", "初始文件索引根目录列表")
	checkInitFlag := flagSet.Bool("check-init", false, "执行无头全栈初始化校验后立即退出")

	if err := flagSet.Parse(cleanArgs); err != nil {
		return fmt.Errorf("解析启动参数失败: %w", err)
	}

	resolvedDataDir := strings.TrimSpace(*dataDirFlag)
	migratedFromLegacy := ""
	if resolvedDataDir == "" {
		var legacyDir string
		var err error
		resolvedDataDir, legacyDir, err = resolveDefaultDataDirs()
		if err != nil {
			return fmt.Errorf("确定应用数据目录失败: %w", err)
		}
		if migrated, migErr := migrateLegacyDataDirIfNeeded(legacyDir, resolvedDataDir); migErr != nil {
			log.Printf("latch: legacy data migration skipped (%v)", migErr)
		} else if migrated {
			migratedFromLegacy = legacyDir
			log.Printf("latch: migrated legacy MyBox data from %s to %s", legacyDir, resolvedDataDir)
		}
	}

	// 1. SQLite WAL Store
	st, err := store.Open(resolvedDataDir)
	if err != nil {
		return fmt.Errorf("打开本地数据库失败: %w", err)
	}
	defer func() {
		_ = st.Close()
	}()
	if migratedFromLegacy != "" {
		if err := st.MigrateManagedPaths(migratedFromLegacy); err != nil {
			log.Printf("latch: rewrite migrated internal paths failed: %v", err)
		}
	}

	// 2. Protected Loopback Media Gateway
	mediaSrv, err := media.Start()
	if err != nil {
		return fmt.Errorf("启动本地媒体网关失败: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mediaSrv.Close(shutdownCtx)
	}()

	// 3. Settings Service
	settingsSvc, err := settings.New(st, mediaSrv.BaseURL())
	if err != nil {
		return fmt.Errorf("加载偏好设置失败: %w", err)
	}

	// 4. Installed Applications Search Service
	appsSvc, err := apps.New(st, mediaSrv, nil)
	if err != nil {
		return fmt.Errorf("初始化应用搜索服务失败: %w", err)
	}
	defer func() {
		_ = appsSvc.Close()
	}()

	// 5. Local File Search Service (SkipAutoScan: true so cold start only loads snapshot)
	var uiAppRef atomic.Pointer[nativeui.App]
	defaultRoots := parseIndexRootsArg(*indexRootsFlag)
	fileSvc, err := filesearch.New(st, filesearch.Options{
		DefaultRoots: defaultRoots,
		SkipAutoScan: true,
		OnStatusChange: func(status filesearch.Status) {
			if app := uiAppRef.Load(); app != nil {
				app.HandleFilesStatusChange(status)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("初始化文件搜索服务失败: %w", err)
	}
	defer func() {
		_ = fileSvc.Close()
	}()

	// 6. Department / Project Multi-Version Vault Service
	vaultSvc := vault.New(st)

	// 7. Minimalist Todo Service
	todoSvc := todo.New(st, mediaSrv)

	// 8. Multi-Platform Favorites Inbox Service
	favSvc := favorites.New(st, todoSvc, favorites.Options{})

	// 9. Extract embedded builtin plugins and initialize Goja Plugin Host
	builtinDir := filepath.Join(st.DataDir(), "builtin-plugins")
	if err := syncEmbeddedBuiltinPlugins(builtinDir); err != nil {
		return fmt.Errorf("准备内置插件目录失败: %w", err)
	}

	pluginSvc, err := plugins.New(st, mediaSrv, plugins.Options{
		BuiltinDir: builtinDir,
		TodoBridge: todoSvc,
	})
	if err != nil {
		return fmt.Errorf("初始化插件运行时失败: %w", err)
	}
	defer func() {
		_ = pluginSvc.Close()
	}()

	// 10. Application Self-Updater Service
	updaterSvc := updater.New(updater.Options{})

	// 11. Pure-Go Native UI Application
	uiApp := nativeui.New(nativeui.Services{
		Media:     mediaSrv,
		Settings:  settingsSvc,
		Apps:      appsSvc,
		Files:     fileSvc,
		Vault:     vaultSvc,
		Todo:      todoSvc,
		Favorites: favSvc,
		Plugins:   pluginSvc,
		Updater:   updaterSvc,
	})
	uiAppRef.Store(uiApp)
	defer func() {
		uiAppRef.Store(nil)
		_ = uiApp.Close()
	}()

	pluginSvc.SetFloatingDriver(uiApp.FloatingDriver())

	// 12. Native Desktop Host Shell
	shell := desktop.NewShell(settingsSvc, appsSvc, uiApp.MainView)
	defer func() {
		_ = shell.Close()
	}()

	// Bind bidirectional lifecycle callbacks between Desktop Shell, Services, and Native UI
	shell.SetOnShowHook(uiApp.HandleWindowShown)
	shell.SetOnHideHook(uiApp.HandleWindowHidden)
	shell.SetOnFileDrop(uiApp.HandleFileDrop)
	shell.SetOnCheckUpdates(uiApp.OpenUpdateCheck)

	uiApp.SetOnHideRequest(shell.Hide)
	uiApp.SetOnPinToggle(shell.TogglePinned)
	uiApp.SetOnThemeApplied(shell.ApplyTheme)
	uiApp.SetOnTraySync(shell.RefreshTrayMenu)

	autoHideAfterOpen := func() {
		if !shell.Pinned() && settingsSvc.CurrentConfig().HideOnBlur {
			shell.Hide()
		}
	}
	appsSvc.SetOnLaunch(autoHideAfterOpen)
	fileSvc.SetOnOpenAction(autoHideAfterOpen)
	vaultSvc.SetOnOpenAction(autoHideAfterOpen)
	todoSvc.SetOnOpenAction(autoHideAfterOpen)

	startupCtx, cancelStartup := context.WithCancel(context.Background())
	var startupWG sync.WaitGroup
	defer func() {
		cancelStartup()
		startupWG.Wait()
	}()

	shell.SetOnReadyHook(func() {
		updaterSvc.ConfirmStart()

		startupWG.Add(1)
		go func() {
			defer startupWG.Done()
			if startupCtx.Err() != nil {
				return
			}
			_ = appsSvc.Refresh()
			uiApp.RequestRefreshAll()

			if startupCtx.Err() != nil {
				return
			}
			_ = fileSvc.RebuildIndex()
			uiApp.RequestRefreshAll()

			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			select {
			case <-startupCtx.Done():
				return
			case <-timer.C:
				_, _ = updaterSvc.Check(startupCtx)
			}
		}()
	})

	if *checkInitFlag {
		discovered := pluginSvc.ListPlugins()
		if len(discovered) < 2 {
			return fmt.Errorf("内置插件加载不完整：仅发现 %d 个插件", len(discovered))
		}
		if mediaSrv.BaseURL() == "" {
			return errors.New("媒体网关未绑定有效回环地址")
		}
		return nil
	}

	return shell.Run()
}

func resolveDefaultDataDirs() (targetDir, legacyDir string, err error) {
	if cfgDir, cfgErr := os.UserConfigDir(); cfgErr == nil && strings.TrimSpace(cfgDir) != "" {
		return filepath.Join(cfgDir, "Latch"), filepath.Join(cfgDir, "MyBox"), nil
	}
	home, homeErr := os.UserHomeDir()
	if homeErr != nil || strings.TrimSpace(home) == "" {
		return "", "", errors.New("无法解析当前用户主目录")
	}
	return filepath.Join(home, ".latch"), filepath.Join(home, ".mybox"), nil
}

// migrateLegacyDataDirIfNeeded non-destructively copies a legacy MyBox user data directory
// into the new Latch data directory on first launch so existing settings, notes, todos,
// favorites, vault projects, and user plugins carry over seamlessly.
func migrateLegacyDataDirIfNeeded(legacyDir, targetDir string) (bool, error) {
	if strings.TrimSpace(legacyDir) == "" || strings.TrimSpace(targetDir) == "" {
		return false, nil
	}
	if filepath.Clean(legacyDir) == filepath.Clean(targetDir) {
		return false, nil
	}

	// Skip if target already has an initialized database.
	if _, err := os.Stat(filepath.Join(targetDir, store.DBFileName)); err == nil {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(targetDir, store.LegacyDBFileName)); err == nil {
		return false, nil
	}

	// Only migrate when a real legacy mybox.db exists.
	legacyDB := filepath.Join(legacyDir, store.LegacyDBFileName)
	if info, err := os.Stat(legacyDB); err != nil || info.IsDir() {
		return false, nil
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return false, err
	}

	err := filepath.WalkDir(legacyDir, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if srcPath == legacyDir {
			return nil
		}
		rel, err := filepath.Rel(legacyDir, srcPath)
		if err != nil {
			return err
		}
		// Embedded builtin plugins are always freshly extracted by syncEmbeddedBuiltinPlugins.
		if rel == "builtin-plugins" || strings.HasPrefix(rel, "builtin-plugins"+string(os.PathSeparator)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Ignore symlinks for safety.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		dstRel := rel
		switch rel {
		case store.LegacyDBFileName:
			dstRel = store.DBFileName
		case store.LegacyDBFileName + "-wal":
			dstRel = store.DBFileName + "-wal"
		case store.LegacyDBFileName + "-shm":
			dstRel = store.DBFileName + "-shm"
		}
		dstPath := filepath.Join(targetDir, dstRel)

		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyFileAtomic(srcPath, dstPath)
	})
	if err != nil {
		return false, err
	}
	return true, nil
}

func copyFileAtomic(srcPath, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()

	tmpPath := dstPath + ".migtmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dstPath)
}

func parseIndexRootsArg(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	sep := ","
	if strings.ContainsRune(trimmed, os.PathListSeparator) && !strings.Contains(trimmed, ",") {
		sep = string(os.PathListSeparator)
	}
	parts := strings.Split(trimmed, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		clean := strings.TrimSpace(p)
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func syncEmbeddedBuiltinPlugins(targetRoot string) error {
	if err := os.MkdirAll(targetRoot, 0o755); err != nil {
		return err
	}

	const embedPrefix = "builtin-plugins"
	return fs.WalkDir(builtinPluginsFS, embedPrefix, func(embedPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if embedPath == embedPrefix {
			return nil
		}
		rel := strings.TrimPrefix(embedPath, embedPrefix+"/")
		if rel == "" || strings.Contains(rel, "..") {
			return nil
		}
		dstPath := filepath.Join(targetRoot, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}

		data, err := builtinPluginsFS.ReadFile(embedPath)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		tmpPath := dstPath + ".tmp"
		if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
			return err
		}
		return os.Rename(tmpPath, dstPath)
	})
}
