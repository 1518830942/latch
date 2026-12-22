package osopen

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/egoist/mygo"
)

var (
	// ErrInvalidURL indicates a rejected non-HTTP(S) or unsafe URL.
	ErrInvalidURL = errors.New("仅支持打开安全的 http 或 https 链接")
	// ErrInvalidPath indicates an empty, non-existent, or unsafe file system path.
	ErrInvalidPath = errors.New("无效的目标路径")
	// ErrVirtualAppPath indicates an operation requiring a physical disk directory was called on a virtual shell app.
	ErrVirtualAppPath = errors.New("系统内置或商店应用无独立磁盘目录")
)

// CommandSpec describes a direct OS process invocation without any shell interpreter.
type CommandSpec struct {
	Name       string
	Args       []string
	RawCmdLine string // Exact Windows CreateProcess command line when non-empty (SysProcAttr.CmdLine).
}

// Runner executes a validated CommandSpec asynchronously.
type Runner func(spec CommandSpec) error

type shellAdapter interface {
	IsReady() bool
	OpenExternal(rawURL string) error
	OpenPath(path string) error
	ShowItemInFolder(path string)
	LaunchApp(app mygo.InstalledApp) error
}

type mygoShellAdapter struct{}

func (mygoShellAdapter) IsReady() bool {
	return mygo.App.IsReady()
}

func (mygoShellAdapter) OpenExternal(rawURL string) error {
	return mygo.Shell.OpenExternal(rawURL)
}

func (mygoShellAdapter) OpenPath(path string) error {
	return mygo.Shell.OpenPath(path)
}

func (mygoShellAdapter) ShowItemInFolder(path string) {
	mygo.Shell.ShowItemInFolder(path)
}

func (mygoShellAdapter) LaunchApp(app mygo.InstalledApp) error {
	return mygo.Shell.LaunchApp(app)
}

var (
	mu            sync.RWMutex
	currentRunner Runner       = defaultRunner
	customRunner  bool         = false
	currentShell  shellAdapter = mygoShellAdapter{}
	customShell   bool         = false
	currentGOOS   string       = runtime.GOOS
)

// SetRunner installs a custom Runner (primarily for headless unit testing) and
// returns a restore function that resets the previous Runner.
func SetRunner(r Runner) (restore func()) {
	mu.Lock()
	prev := currentRunner
	prevCustom := customRunner
	if r == nil {
		currentRunner = defaultRunner
		customRunner = false
	} else {
		currentRunner = r
		customRunner = true
	}
	mu.Unlock()
	return func() {
		mu.Lock()
		currentRunner = prev
		customRunner = prevCustom
		mu.Unlock()
	}
}

func getHooks() (Runner, shellAdapter, string) {
	mu.RLock()
	defer mu.RUnlock()
	return currentRunner, currentShell, currentGOOS
}

func getHooksWithFlags() (Runner, bool, shellAdapter, bool, string) {
	mu.RLock()
	defer mu.RUnlock()
	return currentRunner, customRunner, currentShell, customShell, currentGOOS
}

func defaultRunner(spec CommandSpec) error {
	if spec.Name == "" {
		return ErrInvalidPath
	}
	cmd := exec.Command(spec.Name, spec.Args...)
	configureCmd(cmd, spec)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap child process asynchronously to prevent zombie accumulation.
	go func() {
		_ = cmd.Wait()
	}()
	return nil
}

// IsVirtualAppPath reports whether path refers to a Windows shell virtual namespace item
// (such as "shell:AppsFolder\..." or "ms-settings:...") rather than a physical disk path.
func IsVirtualAppPath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, `shell:appsfolder\`) ||
		strings.HasPrefix(lower, "shell:appsfolder/") ||
		lower == "shell:appsfolder" ||
		strings.HasPrefix(lower, "shell:") ||
		strings.HasPrefix(lower, "ms-settings:") ||
		strings.HasPrefix(lower, "ms-windows-store:") {
		return true
	}
	return false
}

// OpenURL opens a validated http:// or https:// URL in the user's default browser.
// It rejects control characters, newlines, and non-HTTP(S) schemes.
func OpenURL(rawURL string) error {
	if rawURL == "" || hasControlChar(rawURL) {
		return fmt.Errorf("%w: %q", ErrInvalidURL, rawURL)
	}
	if !netutil.IsValidHTTPURL(rawURL) {
		return fmt.Errorf("%w: %q", ErrInvalidURL, rawURL)
	}

	normalized := normalizeHTTPPrefix(rawURL)
	runner, shell, goos := getHooks()
	if shell.IsReady() {
		return shell.OpenExternal(normalized)
	}

	var spec CommandSpec
	switch goos {
	case "darwin":
		spec = CommandSpec{Name: "open", Args: []string{normalized}}
	case "windows":
		spec = CommandSpec{
			Name: "rundll32.exe",
			Args: []string{"url.dll,FileProtocolHandler", normalized},
		}
	default:
		spec = CommandSpec{Name: "xdg-open", Args: []string{normalized}}
	}
	return runner(spec)
}

// OpenPath opens an existing local file or directory with the OS default handler.
func OpenPath(path string) error {
	if strings.TrimSpace(path) == "" || hasControlChar(path) {
		return ErrInvalidPath
	}
	if IsVirtualAppPath(path) {
		return ErrVirtualAppPath
	}

	runner, shell, goos := getHooks()
	clean, _, err := cleanAndStatDiskPath(goos, path)
	if err != nil {
		return err
	}

	if shell.IsReady() {
		return shell.OpenPath(clean)
	}

	var spec CommandSpec
	switch goos {
	case "darwin":
		spec = CommandSpec{Name: "open", Args: []string{clean}}
	case "windows":
		winClean := toWindowsPath(clean)
		spec = CommandSpec{
			Name: "rundll32.exe",
			Args: []string{"url.dll,FileProtocolHandler", winClean},
		}
	default:
		spec = CommandSpec{Name: "xdg-open", Args: []string{clean}}
	}
	return runner(spec)
}

// RevealPath highlights or reveals an existing local file or folder in Finder / Explorer / file manager.
// Virtual application paths return ErrVirtualAppPath with a user-friendly Chinese explanation.
func RevealPath(path string) error {
	if strings.TrimSpace(path) == "" || hasControlChar(path) {
		return ErrInvalidPath
	}
	if IsVirtualAppPath(path) {
		return ErrVirtualAppPath
	}

	runner, shell, goos := getHooks()
	clean, _, err := cleanAndStatDiskPath(goos, path)
	if err != nil {
		return err
	}

	if shell.IsReady() {
		shell.ShowItemInFolder(clean)
		return nil
	}

	var spec CommandSpec
	switch goos {
	case "darwin":
		spec = CommandSpec{Name: "open", Args: []string{"-R", clean}}
	case "windows":
		winClean := toWindowsPath(clean)
		if strings.ContainsRune(winClean, '"') {
			return fmt.Errorf("%w: 路径包含非法引号字符", ErrInvalidPath)
		}
		rawCmdLine := fmt.Sprintf(`explorer.exe /select,"%s"`, winClean)
		spec = CommandSpec{
			Name:       "explorer.exe",
			Args:       []string{"/select," + winClean},
			RawCmdLine: rawCmdLine,
		}
	default:
		dir := filepath.Dir(clean)
		if strings.HasPrefix(dir, "-") {
			absDir, absErr := filepath.Abs(dir)
			if absErr != nil {
				return fmt.Errorf("%w: %v", ErrInvalidPath, absErr)
			}
			dir = absDir
		}
		spec = CommandSpec{Name: "xdg-open", Args: []string{dir}}
	}
	return runner(spec)
}

// LaunchAppBackground launches an installed desktop application from a background worker
// without blocking the UI main thread (avoiding Win32 onMainValue ShellExecute freezes
// and macOS AppKit NSWorkspace main-thread stalls while preserving test Runner hooks).
func LaunchAppBackground(id, name, path string) error {
	if hasControlChar(id) || hasControlChar(name) || hasControlChar(path) {
		return ErrInvalidPath
	}
	if strings.TrimSpace(id) == "" && strings.TrimSpace(name) == "" && strings.TrimSpace(path) == "" {
		return ErrInvalidPath
	}

	_, isCustomRunner, shell, isCustomShell, goos := getHooksWithFlags()
	if isCustomRunner || isCustomShell {
		return LaunchApp(id, name, path)
	}
	return launchAppNativeBackground(goos, shell, id, name, path)
}

// LaunchApp launches an installed desktop application via mygo.Shell.LaunchApp when the
// MyGo event loop is active, or falls back to safe platform-native process invocation.
func LaunchApp(id, name, path string) error {
	if hasControlChar(id) || hasControlChar(name) || hasControlChar(path) {
		return ErrInvalidPath
	}
	if strings.TrimSpace(id) == "" && strings.TrimSpace(name) == "" && strings.TrimSpace(path) == "" {
		return ErrInvalidPath
	}

	runner, shell, goos := getHooks()
	if shell.IsReady() {
		return shell.LaunchApp(mygo.InstalledApp{
			ID:   id,
			Name: name,
			Path: path,
		})
	}

	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return fmt.Errorf("%w: 应用路径为空", ErrInvalidPath)
	}

	if IsVirtualAppPath(trimmedPath) {
		if goos != "windows" {
			return fmt.Errorf("%w: 当前系统不支持虚拟应用路径", ErrInvalidPath)
		}
		if strings.ContainsRune(trimmedPath, '"') {
			return fmt.Errorf("%w: 路径包含非法引号字符", ErrInvalidPath)
		}
		return runner(CommandSpec{
			Name: "explorer.exe",
			Args: []string{trimmedPath},
		})
	}

	clean, info, err := cleanAndStatDiskPath(goos, trimmedPath)
	if err != nil {
		return err
	}

	switch goos {
	case "darwin":
		if strings.HasSuffix(strings.ToLower(clean), ".app") {
			return runner(CommandSpec{Name: "open", Args: []string{"-a", clean}})
		}
		if info.IsDir() {
			return fmt.Errorf("%w: 无法直接启动普通目录", ErrInvalidPath)
		}
		return runner(CommandSpec{Name: clean})
	case "windows":
		if info.IsDir() {
			return fmt.Errorf("%w: 无法直接启动普通目录", ErrInvalidPath)
		}
		winClean := toWindowsPath(clean)
		lower := strings.ToLower(winClean)
		if strings.HasSuffix(lower, ".lnk") || strings.HasSuffix(lower, ".appref-ms") || strings.HasSuffix(lower, ".url") {
			return runner(CommandSpec{
				Name: "rundll32.exe",
				Args: []string{"url.dll,FileProtocolHandler", winClean},
			})
		}
		return runner(CommandSpec{Name: winClean})
	default:
		if info.IsDir() {
			return fmt.Errorf("%w: 无法直接启动普通目录", ErrInvalidPath)
		}
		if strings.HasSuffix(strings.ToLower(clean), ".desktop") {
			return runner(CommandSpec{Name: "gio", Args: []string{"launch", clean}})
		}
		return runner(CommandSpec{Name: clean})
	}
}

func cleanAndStatDiskPath(goos, rawPath string) (string, os.FileInfo, error) {
	if goos == "windows" && strings.ContainsRune(rawPath, '"') {
		return "", nil, fmt.Errorf("%w: 路径包含非法引号字符", ErrInvalidPath)
	}

	clean := filepath.Clean(rawPath)
	if clean == "" {
		return "", nil, ErrInvalidPath
	}

	// Guard against CLI flag injection on POSIX tools (open / xdg-open / gio)
	// when a relative path begins with "-".
	if goos != "windows" && strings.HasPrefix(clean, "-") {
		abs, err := filepath.Abs(clean)
		if err != nil {
			return "", nil, fmt.Errorf("%w: %v", ErrInvalidPath, err)
		}
		clean = abs
	}

	info, err := os.Stat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("目标文件或目录不存在: %w", err)
		}
		return "", nil, fmt.Errorf("无法访问目标路径: %w", err)
	}
	return clean, info, nil
}

func toWindowsPath(p string) string {
	return strings.ReplaceAll(p, "/", `\`)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func normalizeHTTPPrefix(raw string) string {
	if len(raw) >= 8 && strings.EqualFold(raw[:8], "https://") {
		return "https://" + raw[8:]
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "http://") {
		return "http://" + raw[7:]
	}
	return raw
}
