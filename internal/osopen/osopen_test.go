package osopen

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo"
)

type fakeShell struct {
	ready      bool
	openedURL  string
	openedPath string
	revealed   string
	launched   mygo.InstalledApp
}

func (f *fakeShell) IsReady() bool                         { return f.ready }
func (f *fakeShell) OpenExternal(rawURL string) error      { f.openedURL = rawURL; return nil }
func (f *fakeShell) OpenPath(path string) error            { f.openedPath = path; return nil }
func (f *fakeShell) ShowItemInFolder(path string)          { f.revealed = path }
func (f *fakeShell) LaunchApp(app mygo.InstalledApp) error { f.launched = app; return nil }

func withTestEnv(t *testing.T, goos string, shell shellAdapter) *[]CommandSpec {
	t.Helper()
	var recorded []CommandSpec

	mu.Lock()
	prevGOOS := currentGOOS
	prevShell := currentShell
	prevCustomShell := customShell
	currentGOOS = goos
	if shell != nil {
		currentShell = shell
		customShell = true
	}
	mu.Unlock()

	restoreRunner := SetRunner(func(spec CommandSpec) error {
		recorded = append(recorded, spec)
		return nil
	})

	t.Cleanup(func() {
		restoreRunner()
		mu.Lock()
		currentGOOS = prevGOOS
		currentShell = prevShell
		customShell = prevCustomShell
		mu.Unlock()
	})
	return &recorded
}

func TestIsVirtualAppPath(t *testing.T) {
	virtualCases := []string{
		`shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`,
		`SHELL:APPSFOLDER\Microsoft.WindowsTerminal_8wekyb3d8bbwe!App`,
		`  shell:AppsFolder/SomeUWPApp  `,
		`shell:RecycleBinFolder`,
		`ms-settings:display`,
		`ms-windows-store://home`,
	}
	for _, p := range virtualCases {
		if !IsVirtualAppPath(p) {
			t.Errorf("IsVirtualAppPath(%q) = false, want true", p)
		}
	}

	diskOrURLCases := []string{
		"",
		"   ",
		`/Applications/WeChat.app`,
		`C:\Program Files\Latch\latch.exe`,
		`/usr/share/applications/firefox.desktop`,
		`https://github.com/1518830942/latch`,
		`file:///Users/test/doc.pdf`,
	}
	for _, p := range diskOrURLCases {
		if IsVirtualAppPath(p) {
			t.Errorf("IsVirtualAppPath(%q) = true, want false", p)
		}
	}
}

func TestOpenURL_CrossPlatformAndInjectionDefense(t *testing.T) {
	rejected := []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"ms-calc:",
		"https://example.com/line\nbreak",
		"https://example.com/line\rbreak",
		"https://example.com/with space",
		"https://example.com/bad%FFutf8",
	}
	for _, bad := range rejected {
		_ = withTestEnv(t, "windows", &fakeShell{ready: false})
		if err := OpenURL(bad); err == nil {
			t.Errorf("OpenURL(%q) = nil, want error", bad)
		}
	}

	// macOS fallback
	macSpecs := withTestEnv(t, "darwin", &fakeShell{ready: false})
	if err := OpenURL("HTTPS://Example.com/docs?tab=1"); err != nil {
		t.Fatalf("darwin OpenURL error: %v", err)
	}
	if len(*macSpecs) != 1 || (*macSpecs)[0].Name != "open" || (*macSpecs)[0].Args[0] != "https://Example.com/docs?tab=1" {
		t.Fatalf("darwin OpenURL spec = %#v", *macSpecs)
	}

	// Linux fallback
	linuxSpecs := withTestEnv(t, "linux", &fakeShell{ready: false})
	if err := OpenURL("https://github.com/egoist/mygo"); err != nil {
		t.Fatalf("linux OpenURL error: %v", err)
	}
	if len(*linuxSpecs) != 1 || (*linuxSpecs)[0].Name != "xdg-open" || (*linuxSpecs)[0].Args[0] != "https://github.com/egoist/mygo" {
		t.Fatalf("linux OpenURL spec = %#v", *linuxSpecs)
	}

	// Windows fallback (rundll32.exe url.dll,FileProtocolHandler, zero cmd /c)
	winSpecs := withTestEnv(t, "windows", &fakeShell{ready: false})
	if err := OpenURL("https://github.com/1518830942/latch/releases"); err != nil {
		t.Fatalf("windows OpenURL error: %v", err)
	}
	if len(*winSpecs) != 1 ||
		(*winSpecs)[0].Name != "rundll32.exe" ||
		len((*winSpecs)[0].Args) != 2 ||
		(*winSpecs)[0].Args[0] != "url.dll,FileProtocolHandler" ||
		(*winSpecs)[0].Args[1] != "https://github.com/1518830942/latch/releases" {
		t.Fatalf("windows OpenURL spec = %#v", *winSpecs)
	}

	// MyGo App.IsReady() == true path
	fs := &fakeShell{ready: true}
	readySpecs := withTestEnv(t, "darwin", fs)
	if err := OpenURL("https://example.com/ready"); err != nil {
		t.Fatalf("ready OpenURL error: %v", err)
	}
	if len(*readySpecs) != 0 || fs.openedURL != "https://example.com/ready" {
		t.Fatalf("ready OpenURL did not delegate to mygo.Shell: specs=%#v opened=%q", *readySpecs, fs.openedURL)
	}
}

func TestOpenPathAndDashPrefixGuard(t *testing.T) {
	tmpDir := t.TempDir()
	sampleFile := filepath.Join(tmpDir, "Project Notes, v1 #draft.txt")
	if err := os.WriteFile(sampleFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reject empty, control chars, virtual path, and missing file
	_ = withTestEnv(t, "darwin", &fakeShell{ready: false})
	if err := OpenPath(""); err == nil {
		t.Fatal("OpenPath empty succeeded")
	}
	if err := OpenPath(sampleFile + "\nevil"); err == nil {
		t.Fatal("OpenPath newline succeeded")
	}
	if err := OpenPath(`shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`); !errors.Is(err, ErrVirtualAppPath) {
		t.Fatalf("OpenPath virtual err = %v, want ErrVirtualAppPath", err)
	}
	if err := OpenPath(filepath.Join(tmpDir, "missing.txt")); err == nil {
		t.Fatal("OpenPath non-existent succeeded")
	}

	// POSIX leading '-' relative path must be converted to an absolute path
	dashFile := filepath.Join(tmpDir, "-flag-like-name.txt")
	if err := os.WriteFile(dashFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	linuxSpecs := withTestEnv(t, "linux", &fakeShell{ready: false})
	if err := OpenPath("-flag-like-name.txt"); err != nil {
		t.Fatalf("OpenPath leading-dash relative file failed: %v", err)
	}
	if len(*linuxSpecs) != 1 || strings.HasPrefix((*linuxSpecs)[0].Args[0], "-") || !filepath.IsAbs((*linuxSpecs)[0].Args[0]) {
		t.Fatalf("OpenPath leading-dash arg was not converted to absolute path: %#v", *linuxSpecs)
	}

	// MyGo ready path
	fs := &fakeShell{ready: true}
	_ = withTestEnv(t, "darwin", fs)
	if err := OpenPath(sampleFile); err != nil {
		t.Fatalf("ready OpenPath error: %v", err)
	}
	if fs.openedPath != filepath.Clean(sampleFile) {
		t.Fatalf("ready OpenPath = %q, want %q", fs.openedPath, filepath.Clean(sampleFile))
	}
}

func TestRevealPath_VirtualPathAndWindowsExplorerSelect(t *testing.T) {
	// 1. Virtual app path returns friendly Chinese error
	_ = withTestEnv(t, "windows", &fakeShell{ready: false})
	err := RevealPath(`shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`)
	if !errors.Is(err, ErrVirtualAppPath) || !strings.Contains(err.Error(), "系统内置或商店应用无独立磁盘目录") {
		t.Fatalf("RevealPath virtual path err = %v, want friendly Chinese ErrVirtualAppPath", err)
	}

	// 2. Quote injection on Windows must be rejected before touching process APIs
	if err := RevealPath(`C:\Users\demo\bad"quote\calc.exe`); err == nil {
		t.Fatal("RevealPath Windows quote injection succeeded, want error")
	}

	// 3. Real file containing spaces, comma, and '#' (valid across Windows/macOS/Linux)
	tmpDir := t.TempDir()
	subDir := filepath.Join(tmpDir, "Design Archive, 2026")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	complexFile := filepath.Join(subDir, "UI Spec, Rev #3 (Final).md")
	if err := os.WriteFile(complexFile, []byte("# spec"), 0o600); err != nil {
		t.Fatal(err)
	}

	// macOS: open -R <clean>
	macSpecs := withTestEnv(t, "darwin", &fakeShell{ready: false})
	if err := RevealPath(complexFile); err != nil {
		t.Fatalf("darwin RevealPath error: %v", err)
	}
	if len(*macSpecs) != 1 || (*macSpecs)[0].Name != "open" || (*macSpecs)[0].Args[0] != "-R" || (*macSpecs)[0].Args[1] != filepath.Clean(complexFile) {
		t.Fatalf("darwin RevealPath spec = %#v", *macSpecs)
	}

	// Linux: xdg-open filepath.Dir(clean)
	linuxSpecs := withTestEnv(t, "linux", &fakeShell{ready: false})
	if err := RevealPath(complexFile); err != nil {
		t.Fatalf("linux RevealPath error: %v", err)
	}
	if len(*linuxSpecs) != 1 || (*linuxSpecs)[0].Name != "xdg-open" || (*linuxSpecs)[0].Args[0] != filepath.Dir(filepath.Clean(complexFile)) {
		t.Fatalf("linux RevealPath spec = %#v", *linuxSpecs)
	}

	// Windows: explorer.exe /select,"<winClean>" via RawCmdLine
	winSpecs := withTestEnv(t, "windows", &fakeShell{ready: false})
	if err := RevealPath(complexFile); err != nil {
		t.Fatalf("windows RevealPath error: %v", err)
	}
	wantWinPath := strings.ReplaceAll(filepath.Clean(complexFile), "/", `\`)
	wantCmdLine := `explorer.exe /select,"` + wantWinPath + `"`
	if len(*winSpecs) != 1 || (*winSpecs)[0].Name != "explorer.exe" || (*winSpecs)[0].RawCmdLine != wantCmdLine {
		t.Fatalf("windows RevealPath spec = %#v, want RawCmdLine=%q", *winSpecs, wantCmdLine)
	}

	// MyGo ready path
	fs := &fakeShell{ready: true}
	_ = withTestEnv(t, "windows", fs)
	if err := RevealPath(complexFile); err != nil {
		t.Fatalf("ready RevealPath error: %v", err)
	}
	if fs.revealed != filepath.Clean(complexFile) {
		t.Fatalf("ready RevealPath = %q, want %q", fs.revealed, filepath.Clean(complexFile))
	}
}

func TestLaunchApp_CrossPlatformAndDefaultRunnerReap(t *testing.T) {
	tmpDir := t.TempDir()

	// macOS .app bundle directory
	appBundle := filepath.Join(tmpDir, "WeChat.app")
	if err := os.MkdirAll(appBundle, 0o700); err != nil {
		t.Fatal(err)
	}
	macSpecs := withTestEnv(t, "darwin", &fakeShell{ready: false})
	if err := LaunchApp("com.tencent.xinWeChat", "微信", appBundle); err != nil {
		t.Fatalf("darwin LaunchApp(.app) error: %v", err)
	}
	if len(*macSpecs) != 1 || (*macSpecs)[0].Name != "open" || (*macSpecs)[0].Args[0] != "-a" || (*macSpecs)[0].Args[1] != filepath.Clean(appBundle) {
		t.Fatalf("darwin LaunchApp(.app) spec = %#v", *macSpecs)
	}

	// Windows virtual shell:AppsFolder\...
	winSpecs := withTestEnv(t, "windows", &fakeShell{ready: false})
	uwpPath := `shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`
	if err := LaunchApp("Microsoft.WindowsCalculator_8wekyb3d8bbwe!App", "计算器", uwpPath); err != nil {
		t.Fatalf("windows LaunchApp(virtual) error: %v", err)
	}
	if len(*winSpecs) != 1 || (*winSpecs)[0].Name != "explorer.exe" || (*winSpecs)[0].Args[0] != uwpPath {
		t.Fatalf("windows LaunchApp(virtual) spec = %#v", *winSpecs)
	}

	// Windows ordinary executable file
	exeFile := filepath.Join(tmpDir, "tool.exe")
	if err := os.WriteFile(exeFile, []byte("MZ"), 0o700); err != nil {
		t.Fatal(err)
	}
	winExeSpecs := withTestEnv(t, "windows", &fakeShell{ready: false})
	if err := LaunchApp("", "Tool", exeFile); err != nil {
		t.Fatalf("windows LaunchApp(exe) error: %v", err)
	}
	wantWinExe := strings.ReplaceAll(filepath.Clean(exeFile), "/", `\`)
	if len(*winExeSpecs) != 1 || (*winExeSpecs)[0].Name != wantWinExe {
		t.Fatalf("windows LaunchApp(exe) spec = %#v, want %q", *winExeSpecs, wantWinExe)
	}

	// Linux .desktop entry & plain executable
	desktopFile := filepath.Join(tmpDir, "latch.desktop")
	if err := os.WriteFile(desktopFile, []byte("[Desktop Entry]"), 0o600); err != nil {
		t.Fatal(err)
	}
	linuxSpecs := withTestEnv(t, "linux", &fakeShell{ready: false})
	if err := LaunchApp("latch.desktop", "Latch", desktopFile); err != nil {
		t.Fatalf("linux LaunchApp(.desktop) error: %v", err)
	}
	if len(*linuxSpecs) != 1 || (*linuxSpecs)[0].Name != "gio" || (*linuxSpecs)[0].Args[0] != "launch" {
		t.Fatalf("linux LaunchApp(.desktop) spec = %#v", *linuxSpecs)
	}

	// MyGo ready path
	fs := &fakeShell{ready: true}
	_ = withTestEnv(t, "darwin", fs)
	if err := LaunchApp("com.apple.calculator", "计算器", "/System/Applications/Calculator.app"); err != nil {
		t.Fatalf("ready LaunchApp error: %v", err)
	}
	if fs.launched.ID != "com.apple.calculator" || fs.launched.Name != "计算器" {
		t.Fatalf("ready LaunchApp = %#v", fs.launched)
	}

	// LaunchAppBackground respects custom Runner / Shell hooks in headless tests and rejects bad inputs
	if err := LaunchAppBackground("", "", ""); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("LaunchAppBackground empty err = %v, want ErrInvalidPath", err)
	}
	if err := LaunchAppBackground("id\n", "Name", "/Applications/Test.app"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("LaunchAppBackground control char err = %v, want ErrInvalidPath", err)
	}
	bgSpecs := withTestEnv(t, "darwin", &fakeShell{ready: false})
	if err := LaunchAppBackground("com.tencent.xinWeChat", "微信", appBundle); err != nil {
		t.Fatalf("LaunchAppBackground(darwin) error: %v", err)
	}
	if len(*bgSpecs) != 1 || (*bgSpecs)[0].Name != "open" {
		t.Fatalf("LaunchAppBackground(darwin) spec = %#v", *bgSpecs)
	}

	// Headless real defaultRunner process spawn + async Wait() reaper check using the current test binary itself.
	if err := defaultRunner(CommandSpec{
		Name: os.Args[0],
		Args: []string{"-test.run=^$"},
	}); err != nil {
		t.Fatalf("defaultRunner headless self-invocation failed: %v", err)
	}
}
