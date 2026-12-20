package apps

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/store"
)

var fakePNGv1 = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'v', '1'}
var fakePNGv2 = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'v', '2'}

type stubProvider struct {
	mu       sync.Mutex
	apps     []InstalledApp
	iconFn   func(path string, size int) ([]byte, error)
	launched []InstalledApp
}

func (p *stubProvider) ListInstalled() ([]InstalledApp, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]InstalledApp, len(p.apps))
	copy(out, p.apps)
	return out, nil
}

func (p *stubProvider) IconPNG(path string, size int) ([]byte, error) {
	p.mu.Lock()
	fn := p.iconFn
	p.mu.Unlock()
	if fn != nil {
		return fn(path, size)
	}
	return fakePNGv1, nil
}

func (p *stubProvider) Launch(app InstalledApp) error {
	p.mu.Lock()
	p.launched = append(p.launched, app)
	p.mu.Unlock()
	return nil
}

func openAppsTestDeps(t *testing.T) (*store.Store, *media.Server) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ms, err := media.Start()
	if err != nil {
		_ = st.Close()
		t.Fatalf("media.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = ms.Close(context.Background())
		_ = st.Close()
	})
	return st, ms
}

// TestMyGoProviderZeroPanicBeforeWhenReady verifies R-01 defense:
// calling MyGoProvider and Service methods before mygo.App.Run() never panics.
func TestMyGoProviderZeroPanicBeforeWhenReady(t *testing.T) {
	p := NewMyGoProvider()
	list, err := p.ListInstalled()
	if err != nil || len(list) != 0 {
		t.Fatalf("expected (nil, nil) before WhenReady, got len=%d err=%v", len(list), err)
	}
	icon, err := p.IconPNG("/Applications/WeChat.app", 64)
	if err != nil || len(icon) != 0 {
		t.Fatalf("expected (nil, nil) icon before WhenReady, got len=%d err=%v", len(icon), err)
	}

	st, ms := openAppsTestDeps(t)
	svc, err := New(st, ms, p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh before WhenReady failed: %v", err)
	}
	if got := svc.Search("wx", 10); len(got) != 0 {
		t.Fatalf("expected empty results before WhenReady, got %d", len(got))
	}
}

// TestAppKitMainThreadABBADeadlockDefense simulates macOS AppKit's threading model (R-02 defense):
// background IconPNG blocks waiting for the UI main thread to service a request channel;
// meanwhile, the UI main thread calls Search + CachedIconBytes + CachedIconBytesByURL and MUST
// return in < 10ms without blocking!
func TestAppKitMainThreadABBADeadlockDefense(t *testing.T) {
	st, ms := openAppsTestDeps(t)

	appBundle := filepath.Join(t.TempDir(), "WeChat.app")
	if err := os.MkdirAll(filepath.Join(appBundle, "Contents", "Resources", "zh-Hans.lproj"), 0o755); err != nil {
		t.Fatalf("mkdir fake bundle: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(appBundle, "Contents", "Resources", "zh-Hans.lproj", "InfoPlist.strings"),
		encodeUTF16LEWithBOM(`"CFBundleDisplayName" = "微信";`),
		0o644,
	); err != nil {
		t.Fatalf("write strings: %v", err)
	}

	type mainThreadIconReq struct {
		reply chan []byte
	}
	mainQueue := make(chan mainThreadIconReq, 4)
	enteredIconPNG := make(chan struct{})
	var enterOnce sync.Once
	var activePNG atomic.Value
	activePNG.Store(fakePNGv1)

	prov := &stubProvider{
		apps: []InstalledApp{
			{ID: "com.tencent.xinWeChat", Name: "WeChat", Path: appBundle},
		},
		iconFn: func(path string, size int) ([]byte, error) {
			enterOnce.Do(func() { close(enteredIconPNG) })
			req := mainThreadIconReq{reply: make(chan []byte, 1)}
			mainQueue <- req
			png := <-req.reply
			return png, nil
		},
	}

	iconsUpdatedCh := make(chan struct{}, 4)
	svc, err := New(st, ms, prov)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	svc.SetOnIconsUpdated(func() {
		select {
		case iconsUpdatedCh <- struct{}{}:
		default:
		}
	})

	// Refresh must publish the searchable snapshot immediately without waiting for IconPNG.
	refreshStart := time.Now()
	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if d := time.Since(refreshStart); d > 100*time.Millisecond {
		t.Fatalf("Refresh blocked unexpectedly for %v", d)
	}

	// Wait until background worker is actively blocked inside IconPNG waiting on main thread.
	select {
	case <-enteredIconPNG:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for background worker to enter IconPNG")
	}

	// Simulated AppKit Main Thread: MUST NOT block while IconPNG is waiting on mainQueue!
	uiStart := time.Now()
	items := svc.Search("weixin", 5)
	if len(items) != 1 || items[0].Name != "微信" {
		t.Fatalf("unexpected Search result while icon blocked: %+v", items)
	}
	if items[0].IconURL == "" {
		t.Fatalf("expected deterministic protected IconURL")
	}
	if b, ok := svc.CachedIconBytes(items[0].Path); ok || len(b) != 0 {
		t.Fatalf("expected cache miss while icon still blocked")
	}
	if b, ok := svc.CachedIconBytesByURL(items[0].IconURL); ok || len(b) != 0 {
		t.Fatalf("expected URL cache miss while icon still blocked")
	}
	uiElapsed := time.Since(uiStart)
	if uiElapsed >= 10*time.Millisecond {
		t.Fatalf("R-02 ABBA regression: main-thread Search + CachedIconBytesByURL took %v (>= 10ms)", uiElapsed)
	}

	// Now let simulated AppKit main thread service the pending icon dispatch.
	req := <-mainQueue
	req.reply <- activePNG.Load().([]byte)

	select {
	case <-iconsUpdatedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SetOnIconsUpdated callback")
	}

	gotBytes, ok := svc.CachedIconBytesByURL(items[0].IconURL)
	if !ok || !bytes.Equal(gotBytes, fakePNGv1) {
		t.Fatalf("expected cached fakePNGv1 after worker completion, ok=%v got=%v", ok, gotBytes)
	}

	// Simulate in-place .app bundle update (ModTime bump) -> Refresh must purge stale icon and re-extract v2!
	activePNG.Store(fakePNGv2)
	future := time.Now().Add(2 * time.Minute)
	if err := os.Chtimes(appBundle, future, future); err != nil {
		t.Fatalf("os.Chtimes: %v", err)
	}

	if err := svc.Refresh(); err != nil {
		t.Fatalf("second Refresh: %v", err)
	}

	// Pump main thread for re-extraction.
	select {
	case req2 := <-mainQueue:
		req2.reply <- activePNG.Load().([]byte)
	case <-time.After(2 * time.Second):
		t.Fatalf("expected IconPNG re-extraction after .app ModTime change")
	}

	select {
	case <-iconsUpdatedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for updated icon notification")
	}

	gotBytesV2, ok := svc.CachedIconBytes(appBundle)
	if !ok || !bytes.Equal(gotBytesV2, fakePNGv2) {
		t.Fatalf("expected updated fakePNGv2 after ModTime invalidation, ok=%v got=%v", ok, gotBytesV2)
	}
}

func TestSyntheticBundleFormatsAndDesktopLocalization(t *testing.T) {
	root := t.TempDir()

	// 1. UTF-8 InfoPlist.strings with block/line comments & \U escapes
	utf8App := filepath.Join(root, "AlphaNote.app")
	mustWriteFile(t, filepath.Join(utf8App, "Contents", "Resources", "zh-Hans.lproj", "InfoPlist.strings"),
		[]byte("/* Header comment */\n// Line comment\n\"CFBundleDisplayName\" = \"灵感笔记\";\n"))

	// 2. UTF-16LE with BOM InfoPlist.strings
	utf16LEApp := filepath.Join(root, "WeChatMock.app")
	mustWriteFile(t, filepath.Join(utf16LEApp, "Contents", "Resources", "zh-Hans.lproj", "InfoPlist.strings"),
		encodeUTF16LEWithBOM("/* UTF-16LE */\n\"CFBundleName\" = \"微信测试版\";\n"))

	// 3. UTF-16BE with BOM InfoPlist.strings
	utf16BEApp := filepath.Join(root, "CloudBox.app")
	mustWriteFile(t, filepath.Join(utf16BEApp, "Contents", "Resources", "zh_CN.lproj", "InfoPlist.strings"),
		encodeUTF16BEWithBOM("\"CFBundleDisplayName\" = \"云端魔盒\";\n"))

	// 4. XML plist InfoPlist.strings
	xmlApp := filepath.Join(root, "DrawPro.app")
	mustWriteFile(t, filepath.Join(xmlApp, "Contents", "Resources", "zh_CN.lproj", "InfoPlist.strings"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDisplayName</key>
	<string>矢量画板</string>
</dict>
</plist>`))

	// 5. Binary bplist00 InfoPlist.strings (with UTF-16BE 0x6 CJK string object)
	bplistStringsApp := filepath.Join(root, "MatrixCalc.app")
	mustWriteFile(t, filepath.Join(bplistStringsApp, "Contents", "Resources", "zh-Hans.lproj", "InfoPlist.strings"),
		buildTestBplistFlatDict(map[string]string{
			"CFBundleDisplayName": "矩阵计算器",
		}))

	// 6. Binary bplist00 InfoPlist.loctable (with LocProvenance metadata + zh_CN sub-dict)
	loctableApp := filepath.Join(root, "SystemClock.app")
	mustWriteFile(t, filepath.Join(loctableApp, "Contents", "Resources", "InfoPlist.loctable"),
		buildTestBplistLoctable("zh_CN", "世界时钟"))

	// 7. Linux .desktop file with [Desktop Entry] and [Desktop Action new-window]
	desktopFile := filepath.Join(root, "org.example.Reader.desktop")
	mustWriteFile(t, desktopFile, []byte(`[Desktop Entry]
Type=Application
Name=PDF Reader
Name[zh_CN]=极速阅读器

[Desktop Action new-window]
Name=New Window
Name[zh_CN]=新建窗口
`))

	cases := []struct {
		app       InstalledApp
		wantName  string
		wantQuery string
	}{
		{InstalledApp{Name: "AlphaNote", Path: utf8App}, "灵感笔记", "lgbj"},
		{InstalledApp{Name: "WeChatMock", Path: utf16LEApp}, "微信测试版", "wxcsb"},
		{InstalledApp{Name: "CloudBox", Path: utf16BEApp}, "云端魔盒", "ydmh"},
		{InstalledApp{Name: "DrawPro", Path: xmlApp}, "矢量画板", "slhb"},
		{InstalledApp{Name: "MatrixCalc", Path: bplistStringsApp}, "矩阵计算器", "jzjsq"},
		{InstalledApp{Name: "SystemClock", Path: loctableApp}, "世界时钟", "sjsz"},
		{InstalledApp{Name: "PDF Reader", Path: desktopFile}, "极速阅读器", "jsydq"},
	}

	st, ms := openAppsTestDeps(t)
	prov := &stubProvider{}
	for _, tc := range cases {
		prov.apps = append(prov.apps, tc.app)
	}

	svc, err := New(st, ms, prov)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	for _, tc := range cases {
		got := svc.Search(tc.wantQuery, 3)
		if len(got) == 0 || got[0].Name != tc.wantName {
			t.Fatalf("query %q expected #1 %q, got %+v", tc.wantQuery, tc.wantName, got)
		}
		// Original English name must also remain searchable via aliases!
		enGot := svc.Search(tc.app.Name, 3)
		if len(enGot) == 0 || enGot[0].Path != tc.app.Path {
			t.Fatalf("English alias query %q failed to find %q: %+v", tc.app.Name, tc.wantName, enGot)
		}
	}
}

// TestRealMacOSApplicationsLocalization tests against genuine installed macOS bundles on disk
// (such as /Applications/WeChat.app and /System/Applications/Calculator.app) when present.
func TestRealMacOSApplicationsLocalization(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS real bundle check skipped on non-darwin")
	}

	candidates := []InstalledApp{
		{ID: "com.tencent.xinWeChat", Name: "WeChat", Path: "/Applications/WeChat.app"},
		{ID: "com.tencent.wechat.devtools", Name: "wechatwebdevtools", Path: "/Applications/wechatwebdevtools.app"},
		{ID: "com.tencent.weread", Name: "WeRead", Path: "/Applications/WeRead.app"},
		{ID: "com.apple.calculator", Name: "Calculator", Path: "/System/Applications/Calculator.app"},
		{ID: "com.electron.lark", Name: "Lark", Path: "/Applications/Lark.app"},
		{ID: "com.baidu.BaiduNetdisk-mac", Name: "BaiduNetdisk_mac", Path: "/Applications/BaiduNetdisk_mac.app"},
	}

	var existing []InstalledApp
	hasWeChat := false
	hasCalc := false
	for _, c := range candidates {
		if _, err := os.Stat(c.Path); err == nil {
			existing = append(existing, c)
			if c.Path == "/Applications/WeChat.app" {
				hasWeChat = true
			}
			if c.Path == "/System/Applications/Calculator.app" {
				hasCalc = true
			}
		}
	}
	if len(existing) == 0 {
		t.Skip("no target real macOS bundles found on this host")
	}

	st, ms := openAppsTestDeps(t)
	svc, err := New(st, ms, &stubProvider{apps: existing})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if hasWeChat {
		for _, q := range []string{"weixin", "wx", "微信", "wechat"} {
			res := svc.Search(q, 5)
			if len(res) == 0 || res[0].Path != "/Applications/WeChat.app" || res[0].Name != "微信" {
				t.Fatalf("real WeChat.app must rank #1 with Name=微信 for query %q, got %+v", q, res)
			}
		}
	}

	if hasCalc {
		for _, q := range []string{"jsq", "jisuanqi", "计算器", "calc"} {
			res := svc.Search(q, 5)
			if len(res) == 0 || res[0].Path != "/System/Applications/Calculator.app" || res[0].Name != "计算器" {
				t.Fatalf("real Calculator.app must rank #1 with Name=计算器 for query %q, got %+v", q, res)
			}
		}
	}
}

func TestSearchMRUBonusNeverOvertakesExactMatchTier(t *testing.T) {
	st, _ := openAppsTestDeps(t)
	prov := &stubProvider{
		apps: []InstalledApp{
			{ID: "app.fuzzy", Name: "Work Xpress Helper", Path: "/Applications/WorkXpress.app"},
			{ID: "app.exact", Name: "微信", Path: "/Applications/WeChatExact.app"},
		},
	}
	svc, err := New(st, nil, prov)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// Give the fuzzy candidate heavy MRU launches (without latching prefix "wx").
	for i := 0; i < 50; i++ {
		if err := svc.RecordLaunch("/Applications/WorkXpress.app", ""); err != nil {
			t.Fatalf("RecordLaunch: %v", err)
		}
	}

	got := svc.Search("wx", 5)
	if len(got) < 2 || got[0].Path != "/Applications/WeChatExact.app" {
		t.Fatalf("R-12 regression: heavy MRU fuzzy candidate overtook exact pinyin initials match: %+v", got)
	}
}

func TestWindowsVirtualPathsAndCrossPlatformAliases(t *testing.T) {
	st, ms := openAppsTestDeps(t)
	prov := &stubProvider{
		apps: []InstalledApp{
			{
				ID:   "Microsoft.WindowsCalculator_8wekyb3d8bbwe!App",
				Name: "Calculator",
				Path: `shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`,
			},
			{
				ID:   "windows.immersivecontrolpanel_cw5n1h2txyewy!microsoft.windows.immersivecontrolpanel",
				Name: "Settings",
				Path: "ms-settings:display",
			},
			{
				ID:   "Tencent.WeChat",
				Name: "WeChat",
				Path: `C:\Program Files\Tencent\WeChat\WeChat.exe`,
			},
			{
				ID:   "Microsoft.VisualStudioCode",
				Name: "Visual Studio Code",
				Path: `C:\Users\demo\AppData\Local\Programs\Microsoft VS Code\Code.exe`,
			},
			{
				ID:   "Baidu.Netdisk",
				Name: "BaiduNetdisk",
				Path: `C:\Program Files\Baidu\BaiduNetdisk\BaiduNetdisk.exe`,
			},
		},
	}

	svc, err := New(st, ms, prov)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()

	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	// Virtual path must hide ugly shell:AppsFolder\... and reject Reveal with friendly Chinese error.
	calcRes := svc.Search("jsq", 3)
	if len(calcRes) == 0 || !calcRes[0].IsVirtualPath || calcRes[0].DisplayPath != "系统应用" {
		t.Fatalf("unexpected virtual Calculator item: %+v", calcRes)
	}
	if err := svc.Reveal(calcRes[0].Path); !errors.Is(err, osopen.ErrVirtualAppPath) {
		t.Fatalf("expected ErrVirtualAppPath on virtual Reveal, got %v", err)
	}

	// Bilingual queries on Windows .exe entries.
	for _, tc := range []struct {
		query    string
		wantPath string
	}{
		{"weixin", `C:\Program Files\Tencent\WeChat\WeChat.exe`},
		{"wx", `C:\Program Files\Tencent\WeChat\WeChat.exe`},
		{"vscode", `C:\Users\demo\AppData\Local\Programs\Microsoft VS Code\Code.exe`},
		{"bdwp", `C:\Program Files\Baidu\BaiduNetdisk\BaiduNetdisk.exe`},
		{"xtsz", "ms-settings:display"},
	} {
		got := svc.Search(tc.query, 3)
		if len(got) == 0 || got[0].Path != tc.wantPath {
			t.Fatalf("query %q expected #1 path %q, got %+v", tc.query, tc.wantPath, got)
		}
	}
}

func TestAlfredPrefixLatchAndMRUPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	installed := []InstalledApp{
		{ID: "com.google.Chrome", Name: "Chrome", Path: "/Applications/Google Chrome.app"},
		{ID: "com.todesktop.cursor", Name: "Cursor", Path: "/Applications/Cursor.app"},
		{ID: "com.apple.Safari", Name: "Safari", Path: "/Applications/Safari.app"},
	}
	prov := &stubProvider{apps: installed}

	svc, err := New(st, nil, prov)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	launchCallbacks := 0
	svc.SetOnLaunch(func() {
		launchCallbacks++
	})

	// Launch Cursor after typing prefix "c" -> latches "c" -> Cursor!
	if err := svc.Launch("/Applications/Cursor.app", "c"); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if launchCallbacks != 1 {
		t.Fatalf("expected OnLaunch fired once, got %d", launchCallbacks)
	}

	gotC := svc.Search("c", 5)
	if len(gotC) < 2 || gotC[0].Path != "/Applications/Cursor.app" || !gotC[0].Latched || gotC[0].LaunchCount != 1 {
		t.Fatalf("expected Cursor latched at #1 for 'c', got %+v", gotC)
	}

	// Empty query must place recently launched Cursor at #1.
	gotEmpty := svc.Search("", 5)
	if len(gotEmpty) == 0 || gotEmpty[0].Path != "/Applications/Cursor.app" {
		t.Fatalf("expected Cursor #1 in empty-query MRU, got %+v", gotEmpty)
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("svc.Close: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}

	// Cold restart against the same dataDir must preserve Alfred prefix latch and MRU count!
	st2, err := store.Open(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()

	svc2, err := New(st2, nil, &stubProvider{apps: installed})
	if err != nil {
		t.Fatalf("New after reopen: %v", err)
	}
	defer svc2.Close()

	if err := svc2.Refresh(); err != nil {
		t.Fatalf("Refresh after reopen: %v", err)
	}

	gotAfterRestart := svc2.Search("c", 5)
	if len(gotAfterRestart) == 0 || gotAfterRestart[0].Path != "/Applications/Cursor.app" || !gotAfterRestart[0].Latched || gotAfterRestart[0].LaunchCount != 1 {
		t.Fatalf("latch/MRU lost after cold restart: %+v", gotAfterRestart)
	}
}

func TestCloseZeroGoroutineLeak(t *testing.T) {
	st, ms := openAppsTestDeps(t)

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	unblockIcons := make(chan struct{})
	prov := &stubProvider{
		apps: []InstalledApp{
			{ID: "app.1", Name: "One", Path: "/tmp/One.app"},
			{ID: "app.2", Name: "Two", Path: "/tmp/Two.app"},
			{ID: "app.3", Name: "Three", Path: "/tmp/Three.app"},
			{ID: "app.4", Name: "Four", Path: "/tmp/Four.app"},
		},
		iconFn: func(path string, size int) ([]byte, error) {
			select {
			case <-unblockIcons:
				return fakePNGv1, nil
			case <-time.After(80 * time.Millisecond):
				return fakePNGv1, nil
			}
		},
	}

	for iter := 0; iter < 5; iter++ {
		svc, err := New(st, ms, prov)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := svc.Refresh(); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		if err := svc.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Idempotent second Close.
		if err := svc.Close(); err != nil {
			t.Fatalf("idempotent Close: %v", err)
		}
	}
	close(unblockIcons)

	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+2 {
		t.Fatalf("potential goroutine leak: before=%d after=%d", baseGoroutines, afterGoroutines)
	}
}

func FuzzParseBundleLocalization(f *testing.F) {
	f.Add([]byte(`/* comment */ "CFBundleDisplayName" = "微信";`))
	f.Add(encodeUTF16LEWithBOM(`"CFBundleDisplayName" = "飞书";`))
	f.Add(encodeUTF16BEWithBOM(`"CFBundleName" = "计算器";`))
	f.Add([]byte(`<?xml version="1.0"?><plist><dict><key>CFBundleDisplayName</key><string>终端</string></dict></plist>`))
	f.Add(buildTestBplistFlatDict(map[string]string{"CFBundleDisplayName": "访达"}))
	f.Add(buildTestBplistLoctable("zh_CN", "备忘录"))
	f.Add([]byte("bplist00corrupted"))
	f.Add([]byte{0xFF, 0xFE, 0x00})

	f.Fuzz(func(t *testing.T, data []byte) {
		_ = ParseStringsData(data)
		_ = ParseLoctableData(data)
	})
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func encodeUTF16LEWithBOM(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u16)*2)
	out[0], out[1] = 0xFF, 0xFE
	for i, v := range u16 {
		binary.LittleEndian.PutUint16(out[2+i*2:], v)
	}
	return out
}

func encodeUTF16BEWithBOM(s string) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u16)*2)
	out[0], out[1] = 0xFE, 0xFF
	for i, v := range u16 {
		binary.BigEndian.PutUint16(out[2+i*2:], v)
	}
	return out
}

func appendBplistObjectHeader(buf []byte, kind byte, count int) []byte {
	if count < 0x0F {
		return append(buf, (kind<<4)|byte(count))
	}
	buf = append(buf, (kind<<4)|0x0F, 0x11)
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], uint16(count))
	return append(buf, b[:]...)
}

func encodeBplistStringObj(s string) []byte {
	pureASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			pureASCII = false
			break
		}
	}
	if pureASCII {
		out := appendBplistObjectHeader(nil, 0x5, len(s))
		return append(out, s...)
	}
	u16 := utf16.Encode([]rune(s))
	out := appendBplistObjectHeader(nil, 0x6, len(u16))
	for _, code := range u16 {
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], code)
		out = append(out, b[:]...)
	}
	return out
}

// buildTestBplistFlatDict synthesizes a valid Apple bplist00 root dictionary for unit & fuzz seed testing.
func buildTestBplistFlatDict(entries map[string]string) []byte {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}

	// Object 0 is root dict; objects 1..N are keys; objects N+1..2N are values.
	var objects [][]byte
	dictObj := appendBplistObjectHeader(nil, 0xD, len(keys))
	for i := range keys {
		dictObj = append(dictObj, byte(1+i))
	}
	for i := range keys {
		dictObj = append(dictObj, byte(1+len(keys)+i))
	}
	objects = append(objects, dictObj)
	for _, k := range keys {
		objects = append(objects, encodeBplistStringObj(k))
	}
	for _, k := range keys {
		objects = append(objects, encodeBplistStringObj(entries[k]))
	}
	return assembleBplist00(objects, 0)
}

// buildTestBplistLoctable synthesizes an Apple InfoPlist.loctable bplist00 containing both
// a nested locale dict and a LocProvenance integer dict (mirroring macOS Calculator.app).
func buildTestBplistLoctable(locale, zhName string) []byte {
	// obj 0: root dict { locale (1): subDict (3), "LocProvenance" (2): provDict (6) }
	// obj 1: locale string
	// obj 2: "LocProvenance"
	// obj 3: subDict { "CFBundleDisplayName" (4): zhName (5) }
	// obj 4: "CFBundleDisplayName"
	// obj 5: zhName (UTF-16BE)
	// obj 6: provDict { locale (1): int 1 (7) }
	// obj 7: int 1
	objects := [][]byte{
		{0xD2, 1, 2, 3, 6},
		encodeBplistStringObj(locale),
		encodeBplistStringObj("LocProvenance"),
		{0xD1, 4, 5},
		encodeBplistStringObj("CFBundleDisplayName"),
		encodeBplistStringObj(zhName),
		{0xD1, 1, 7},
		{0x10, 0x01},
	}
	return assembleBplist00(objects, 0)
}

func assembleBplist00(objects [][]byte, topIdx uint64) []byte {
	buf := []byte("bplist00")
	offsets := make([]uint16, len(objects))
	for i, obj := range objects {
		offsets[i] = uint16(len(buf))
		buf = append(buf, obj...)
	}
	offsetTableStart := uint64(len(buf))
	for _, off := range offsets {
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], off)
		buf = append(buf, b[:]...)
	}
	var trailer [32]byte
	trailer[6] = 2 // offsetIntSize = 2 bytes
	trailer[7] = 1 // objectRefSize = 1 byte
	binary.BigEndian.PutUint64(trailer[8:16], uint64(len(objects)))
	binary.BigEndian.PutUint64(trailer[16:24], topIdx)
	binary.BigEndian.PutUint64(trailer[24:32], offsetTableStart)
	return append(buf, trailer[:]...)
}
