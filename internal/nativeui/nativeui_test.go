package nativeui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/service/apps"
	"github.com/1518830942/mybox/internal/service/favorites"
	"github.com/1518830942/mybox/internal/service/filesearch"
	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/settings"
	"github.com/1518830942/mybox/internal/service/todo"
	"github.com/1518830942/mybox/internal/service/updater"
	"github.com/1518830942/mybox/internal/service/vault"
	"github.com/1518830942/mybox/internal/store"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

type fakeAppsProvider struct {
	mu       sync.Mutex
	apps     []apps.InstalledApp
	iconPNG  []byte
	launched []string
	launchFn func(app apps.InstalledApp) error
}

func (p *fakeAppsProvider) ListInstalled() ([]apps.InstalledApp, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]apps.InstalledApp, len(p.apps))
	copy(out, p.apps)
	return out, nil
}

func (p *fakeAppsProvider) IconPNG(_ string, _ int) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.iconPNG, nil
}

func (p *fakeAppsProvider) Launch(app apps.InstalledApp) error {
	p.mu.Lock()
	p.launched = append(p.launched, app.Path)
	fn := p.launchFn
	p.mu.Unlock()
	if fn != nil {
		return fn(app)
	}
	return nil
}

type fakeClipboard struct {
	mu   sync.Mutex
	data todo.ClipboardData
}

func (c *fakeClipboard) Set(d todo.ClipboardData) {
	c.mu.Lock()
	c.data = d
	c.mu.Unlock()
}

func (c *fakeClipboard) Read() (todo.ClipboardData, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data, nil
}

type testHarness struct {
	t         *testing.T
	tmpDir    string
	st        *store.Store
	mediaSrv  *media.Server
	settings  *settings.Service
	appsSvc   *apps.Service
	filesSvc  *filesearch.Service
	vaultSvc  *vault.Service
	todoSvc   *todo.Service
	favSvc    *favorites.Service
	pluginSvc *plugins.Service
	upSvc     *updater.Service
	app       *App
	clip      *fakeClipboard
	appsProv  *fakeAppsProvider

	clockMu sync.Mutex
	now     time.Time

	traySyncCount int
	hideCount     int
	samplePNG     []byte
}

func makeSamplePNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode sample png: %v", err)
	}
	return buf.Bytes()
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()

	restoreRunner := osopen.SetRunner(func(_ osopen.CommandSpec) error {
		return nil
	})
	t.Cleanup(restoreRunner)

	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "data")
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	mediaSrv, err := media.Start()
	if err != nil {
		_ = st.Close()
		t.Fatalf("media.Start: %v", err)
	}

	settingsSvc, err := settings.New(st, mediaSrv.BaseURL())
	if err != nil {
		_ = mediaSrv.Close(nil)
		_ = st.Close()
		t.Fatalf("settings.New: %v", err)
	}

	samplePNG := makeSamplePNG(t, 24, 24, color.RGBA{R: 37, G: 99, B: 235, A: 255})
	fakeAppPath := filepath.Join(tmpDir, "Visual Studio Code.app")
	_ = os.MkdirAll(fakeAppPath, 0o755)

	appsProv := &fakeAppsProvider{
		apps: []apps.InstalledApp{
			{ID: "com.microsoft.VSCode", Name: "Visual Studio Code", Path: fakeAppPath},
			{ID: "ms-calc", Name: "计算器", Path: `shell:AppsFolder\Microsoft.WindowsCalculator_8wekyb3d8bbwe!App`},
		},
		iconPNG: samplePNG,
	}
	appsSvc, err := apps.New(st, mediaSrv, appsProv)
	if err != nil {
		t.Fatalf("apps.New: %v", err)
	}
	_ = appsSvc.Refresh()

	filesRoot := filepath.Join(tmpDir, "workspace-files")
	_ = os.MkdirAll(filesRoot, 0o755)
	_ = os.WriteFile(filepath.Join(filesRoot, "年度预算方案.xlsx"), []byte("sheet-data"), 0o644)
	_ = os.WriteFile(filepath.Join(filesRoot, "architecture.go"), []byte("package main\n"), 0o644)

	var appPtr *App
	var appPtrMu sync.RWMutex

	filesSvc, err := filesearch.New(st, filesearch.Options{
		DefaultRoots: []string{filesRoot},
		SkipAutoScan: false,
		OnStatusChange: func(status filesearch.Status) {
			appPtrMu.RLock()
			a := appPtr
			appPtrMu.RUnlock()
			if a != nil {
				a.HandleFilesStatusChange(status)
			}
		},
	})
	if err != nil {
		t.Fatalf("filesearch.New: %v", err)
	}

	vaultSvc := vault.New(st)
	clip := &fakeClipboard{}
	todoSvc := todo.New(st, mediaSrv, clip)
	favSvc := favorites.New(st, todoSvc, favorites.Options{
		SkipRemoteFetch: true,
	})

	repoBuiltinDir := filepath.Clean(filepath.Join("..", "..", "builtin-plugins"))
	pluginSvc, err := plugins.New(st, mediaSrv, plugins.Options{
		BuiltinDir: repoBuiltinDir,
		TodoBridge: todoSvc,
	})
	if err != nil {
		t.Fatalf("plugins.New: %v", err)
	}

	upSvc := updater.New(updater.Options{
		CurrentVersion: "1.0.0",
		OpenURLFunc:    func(string) error { return nil },
	})

	h := &testHarness{
		t:         t,
		tmpDir:    tmpDir,
		st:        st,
		mediaSrv:  mediaSrv,
		settings:  settingsSvc,
		appsSvc:   appsSvc,
		filesSvc:  filesSvc,
		vaultSvc:  vaultSvc,
		todoSvc:   todoSvc,
		favSvc:    favSvc,
		pluginSvc: pluginSvc,
		upSvc:     upSvc,
		clip:      clip,
		appsProv:  appsProv,
		now:       time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
		samplePNG: samplePNG,
	}

	uiApp := New(Services{
		Media:     mediaSrv,
		Settings:  settingsSvc,
		Apps:      appsSvc,
		Files:     filesSvc,
		Vault:     vaultSvc,
		Todo:      todoSvc,
		Favorites: favSvc,
		Plugins:   pluginSvc,
		Updater:   upSvc,
	})
	uiApp.SetClock(h.currentTime)
	uiApp.SetOnTraySync(func() {
		h.traySyncCount++
	})
	uiApp.SetOnHideRequest(func() {
		h.hideCount++
	})

	appPtrMu.Lock()
	appPtr = uiApp
	appPtrMu.Unlock()
	h.app = uiApp

	t.Cleanup(func() {
		_ = uiApp.Close()
		_ = pluginSvc.Close()
		_ = filesSvc.Close()
		_ = appsSvc.Close()
		_ = mediaSrv.Close(nil)
		_ = st.Close()
	})

	return h
}

func (h *testHarness) currentTime() time.Time {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	return h.now
}

func (h *testHarness) advanceClock(d time.Duration) {
	h.clockMu.Lock()
	h.now = h.now.Add(d)
	h.clockMu.Unlock()
}

func assertReactiveHygiene(t *testing.T, tester *ui.Tester) {
	t.Helper()
	if untracked := tester.Untracked(); len(untracked) > 0 {
		t.Fatalf("detected untracked signal reads: %v", untracked)
	}
	if owned := tester.OwnedWrites(); len(owned) > 0 {
		t.Fatalf("detected illegal component-body signal writes: %v", owned)
	}
	if statics := tester.StaticEffects(); len(statics) > 0 {
		t.Fatalf("detected static effects reading no signals: %v", statics)
	}
}

func TestHeadlessWideAndNarrowDualThemeAllModules(t *testing.T) {
	h := newTestHarness(t)

	projDir := filepath.Join(h.tmpDir, "vault", "设计部", "品牌视觉")
	proj, err := h.vaultSvc.AddProject("设计部", "品牌视觉", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	srcDoc := filepath.Join(h.tmpDir, "LOGO规范.pdf")
	_ = os.WriteFile(srcDoc, []byte("pdf-bytes"), 0o644)
	_, err = h.vaultSvc.FileIn(vault.FileInRequest{
		ProjectID:  proj.ID,
		SourcePath: srcDoc,
		Note:       "定稿版",
	})
	if err != nil {
		t.Fatalf("Vault.FileIn: %v", err)
	}
	h.app.RequestRefreshAll()

	_, _ = h.todoSvc.Add("核对发版清单", "检查跨平台构建产物", "manual", "")
	_, _, _ = h.favSvc.AddFromText("7.41 复制打开抖音 https://v.douyin.com/iRNBho6u/ 桌面效率指南", "周末看", true)

	// Wide 780x580 headless tester across light & dark themes and all 7 tabs
	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	for _, dark := range []bool{false, true} {
		tester.SetDark(dark)
		tester.Frame()

		for _, slash := range []string{"/yy", "/wj", "/gd", "/db", "/sc", "/cj", "/sz", "/yy"} {
			h.app.query.Set(slash)
			tester.Frame()
			tester.Key(0, ui.KeyEnter)
			tester.Frame()
		}
	}

	imgWide := tester.Image()
	if imgWide == nil || imgWide.Bounds().Dx() <= 0 || imgWide.Bounds().Dy() <= 0 {
		t.Fatal("expected non-empty rendered RGBA image in 780x580 wide mode")
	}

	// Narrow 390x720 mode with concurrent status island sources (verify convergence & zero collision)
	h.app.showError("网络连接超时")
	h.app.showReceipt("已完成归档")
	tester.Resize(390, 720)
	tester.SetDark(true)
	tester.Frame()

	if !tester.HasText("+1") {
		t.Fatalf("expected narrow 390px status island to converge extra slots into +1, texts=%v", tester.Texts())
	}
	imgNarrow := tester.Image()
	if imgNarrow == nil || imgNarrow.Bounds().Dx() <= 0 {
		t.Fatal("expected non-empty rendered RGBA image in 390x720 narrow mode")
	}

	assertReactiveHygiene(t, tester)
}

func TestSlashChineseDunhaoAtPluginAndAtProjectFlows(t *testing.T) {
	h := newTestHarness(t)

	projDir := filepath.Join(h.tmpDir, "vault", "市场部", "秋季发布会")
	proj, err := h.vaultSvc.AddProject("市场部", "秋季发布会", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	h.app.RequestRefreshAll()

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	// 1. Chinese IME "、wj" switches to File Search
	tester.Type("、wj")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if got := h.app.tab.Peek(); got != TabFiles {
		t.Fatalf("after 、wj + Enter, tab = %q, want %q", got, TabFiles)
	}
	if !tester.HasText("年度预算方案.xlsx") {
		t.Fatalf("expected indexed file visible in TabFiles, texts=%v", tester.Texts())
	}

	// 2. "@bz" opens Bilibili Music plugin
	tester.Type("@bz")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if got := h.app.runningPluginID.Peek(); got != "bili-music" {
		t.Fatalf("after @bz + Enter, runningPluginID = %q, want bili-music", got)
	}
	if !tester.HasText("B 站音乐") || !tester.HasText("迷你悬浮窗") {
		t.Fatalf("expected Bilibili music plugin view rendered, texts=%v", tester.Texts())
	}

	// Esc exits running plugin cleanly
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	if got := h.app.runningPluginID.Peek(); got != "" {
		t.Fatalf("after Esc, runningPluginID = %q, want empty", got)
	}

	// 3. "@秋季发布会" locks Vault project filter
	tester.Type("@秋季发布会")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if h.app.tab.Peek() != TabVault || h.app.vaultProjectFilter.Peek() != proj.ID {
		t.Fatalf("expected TabVault locked to %s, got tab=%s filter=%s", proj.ID, h.app.tab.Peek(), h.app.vaultProjectFilter.Peek())
	}

	// 4. Dropped file chip + "@秋季发布会" archives directly into that project on Enter!
	slideFile := filepath.Join(h.tmpDir, "主视觉海报.png")
	_ = os.WriteFile(slideFile, h.samplePNG, 0o644)
	h.app.HandleFileDrop([]string{slideFile})
	tester.Frame()

	tester.Type("@秋季发布会 首版主视觉")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	docs, err := h.vaultSvc.ListDocs(proj.ID, "")
	if err != nil || len(docs) != 1 || docs[0].DocName != "主视觉海报" {
		t.Fatalf("expected direct @project archive of 主视觉海报, got docs=%+v err=%v", docs, err)
	}

	assertReactiveHygiene(t, tester)
}

func TestOneEnterChipsBackspaceGuardLightboxAndPasteUndo(t *testing.T) {
	h := newTestHarness(t)

	projDir := filepath.Join(h.tmpDir, "vault", "研发部", "核心底座")
	proj, err := h.vaultSvc.AddProject("研发部", "核心底座", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	h.app.RequestRefreshAll()

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	// 1. File drop -> two-stage Backspace guard -> typing disarms -> one-Enter archive
	docPath := filepath.Join(h.tmpDir, "接口设计文档.md")
	_ = os.WriteFile(docPath, []byte("# API Spec"), 0o644)
	h.app.HandleFileDrop([]string{docPath})
	tester.Frame()

	if len(h.app.chips.Peek()) != 1 {
		t.Fatalf("expected 1 file chip after drop, got %d", len(h.app.chips.Peek()))
	}

	// 1st Backspace arms trailing chip without deleting it
	tester.Key(0, ui.KeyBackspace)
	tester.Frame()
	if len(h.app.chips.Peek()) != 1 || h.app.armedChipID.Peek() == "" {
		t.Fatal("expected 1st Backspace to arm chip without removing it")
	}
	if !tester.HasText("再按 ⌫ 删除") {
		t.Fatalf("expected armed warning text in UI, texts=%v", tester.Texts())
	}

	// Typing immediately disarms the pending chip deletion!
	tester.Type("评审通过版")
	tester.Frame()
	if h.app.armedChipID.Peek() != "" {
		t.Fatal("expected typing to disarm BackspaceGuard immediately")
	}

	// Press Enter -> one-step archive with note "评审通过版"
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	docs, _ := h.vaultSvc.ListDocs(proj.ID, "")
	if len(docs) != 1 || len(docs[0].Versions) != 1 || docs[0].Versions[0].Note != "评审通过版" {
		t.Fatalf("expected archived v1.0 with note 评审通过版, got %+v", docs)
	}

	// 2. Paste pure PNG screenshot -> one-Enter Todo creation -> click thumbnail -> Lightbox open & isolation
	pngClip := transfer.New(transfer.NewItem(transfer.Bytes(transfer.PNG, h.samplePNG)))
	tester.SetClipboardData(pngClip)
	tester.Key(ui.Cmd, ui.KeyV)
	tester.Frame()

	if len(h.app.chips.Peek()) != 1 || h.app.chips.Peek()[0].Kind != ChipKindImage {
		t.Fatalf("expected pasted PNG to become inline image chip, got %+v", h.app.chips.Peek())
	}
	tester.Type("跟进截图排版问题")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	todoSum, _ := h.todoSvc.List(todo.StatusTodo, "")
	if len(todoSum.Items) != 1 || len(todoSum.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 screenshot todo item, got %+v", todoSum.Items)
	}
	if todoSum.Items[0].Title != "跟进截图排版问题" {
		t.Fatalf("todo title = %q, want 跟进截图排版问题", todoSum.Items[0].Title)
	}

	// Click inline screenshot label to open High-Res Lightbox
	if err := tester.Click("剪贴板截图.png"); err != nil {
		t.Fatalf("click inline image attachment: %v", err)
	}
	tester.Frame()
	if !h.app.lightboxOpen.Peek() {
		t.Fatal("expected lightboxOpen == true after clicking image thumbnail")
	}

	// While Lightbox is open, Cmd+Backspace must NOT delete the todo behind it!
	tester.Key(ui.Cmd, ui.KeyBackspace)
	tester.Frame()
	if sumAfter, _ := h.todoSvc.List(todo.StatusTodo, ""); len(sumAfter.Items) != 1 {
		t.Fatal("Cmd+Backspace leaked through open Lightbox and deleted background todo!")
	}

	// Space closes Lightbox cleanly
	tester.Key(0, ui.KeySpace)
	tester.Frame()
	if h.app.lightboxOpen.Peek() {
		t.Fatal("expected Space to close Lightbox")
	}

	// 3. Paste URL -> auto chip -> Cmd+Z immediately reverts back to plain text
	rawLink := "https://www.zhihu.com/question/654321"
	tester.SetClipboard(rawLink)
	tester.Key(ui.Cmd, ui.KeyV)
	tester.Frame()

	if len(h.app.chips.Peek()) != 1 || h.app.chips.Peek()[0].Kind != ChipKindURL {
		t.Fatalf("expected pasted URL to convert into URL chip, got %+v", h.app.chips.Peek())
	}

	tester.Key(ui.Cmd, ui.KeyZ)
	tester.Frame()
	if len(h.app.chips.Peek()) != 0 || h.app.query.Peek() != rawLink {
		t.Fatalf("expected Cmd+Z to revert URL chip to plain text %q, got chips=%d query=%q",
			rawLink, len(h.app.chips.Peek()), h.app.query.Peek())
	}

	assertReactiveHygiene(t, tester)
}

func TestActionPanelVault22VersionsS1ArchiveFlowAndTwoStageUninstall(t *testing.T) {
	h := newTestHarness(t)

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	// 1. S1 regression guard: File Search "归档到部门项目…" with 0 projects must NOT add to Todo
	// and must NOT pollute archive note with the file search keyword!
	h.app.switchTab(TabFiles)
	h.app.query.Set("预算")
	tester.Frame()

	// Open Action Panel via Tab
	tester.Key(0, ui.KeyTab)
	tester.Frame()
	if !h.app.actionPanelOpen.Peek() {
		t.Fatal("expected Tab to open Action Panel")
	}

	// Filter action panel by pinyin initials "gd" ("归档到部门项目…")
	tester.Type("gd")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	if h.app.tab.Peek() != TabVault || !h.app.drawerVaultProjects.Peek() {
		t.Fatalf("expected jump to TabVault with project onboarding drawer open, got tab=%s drawer=%v",
			h.app.tab.Peek(), h.app.drawerVaultProjects.Peek())
	}
	if h.app.query.Peek() != "" || h.app.vaultArchiveNote.Peek() != "" {
		t.Fatalf("S1 regression: search keyword leaked into query=%q or archiveNote=%q",
			h.app.query.Peek(), h.app.vaultArchiveNote.Peek())
	}
	if sum, _ := h.todoSvc.List("all", ""); len(sum.Items) != 0 {
		t.Fatalf("S1 regression: archive action polluted Todo list: %+v", sum.Items)
	}

	// 2. Seed a Vault project with 22 historical versions and switch active version via Action Panel
	projDir := filepath.Join(h.tmpDir, "vault", "法务部", "年度合同")
	proj, err := h.vaultSvc.AddProject("法务部", "年度合同", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	var docID string
	for v := 1; v <= 22; v++ {
		src := filepath.Join(h.tmpDir, "src_"+strconv.Itoa(v)+".docx")
		_ = os.WriteFile(src, []byte("contract-v"+strconv.Itoa(v)), 0o644)
		doc, fErr := h.vaultSvc.FileIn(vault.FileInRequest{
			ProjectID:    proj.ID,
			SourcePath:   src,
			DocName:      "主服务协议",
			VersionLabel: strconv.Itoa(v) + ".0",
		})
		if fErr != nil {
			t.Fatalf("FileIn v%d.0: %v", v, fErr)
		}
		docID = doc.ID
	}

	h.app.closeAllDrawers()
	h.app.vaultProjectFilter.Set(proj.ID)
	h.app.bumpDataRev()
	tester.Frame()

	// Open Action Panel via Cmd+K, filter for "选用版本为 v5.0", press Enter
	tester.Key(ui.Cmd, ui.KeyK)
	tester.Frame()
	tester.Type("选用版本为 v5.0")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	docs, _ := h.vaultSvc.ListDocs(proj.ID, "")
	if len(docs) != 1 || docs[0].ID != docID || docs[0].ActiveVersionLabel != "5.0" {
		t.Fatalf("expected active version switched to 5.0 across 22-version list, got %+v", docs)
	}

	// 3. External plugin Cmd+Enter safety & 300ms two-stage ConfirmGuard uninstall
	extPluginSrc := filepath.Join(h.tmpDir, "ext-hello-plugin")
	_ = os.MkdirAll(extPluginSrc, 0o755)
	_ = os.WriteFile(filepath.Join(extPluginSrc, "plugin.json"), []byte(`{
		"id": "ext-hello",
		"name": "外部测试扩展",
		"version": "1.0.0",
		"description": "用于测试安全卸载与二段蓄力确认",
		"main": "main.js",
		"features": [{"code": "hello", "explain": "打招呼", "cmds": ["hello"]}]
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(extPluginSrc, "main.js"), []byte(`utools.onPluginEnter(function(){ utools.render({title:"Hello"}); });`), 0o644)

	if _, err := h.pluginSvc.InstallFromDir(extPluginSrc); err != nil {
		t.Fatalf("InstallFromDir: %v", err)
	}
	if err := h.pluginSvc.SetEnabled("ext-hello", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	h.app.RequestRefreshAll()

	h.app.switchTab(TabPlugins)
	h.app.query.Set("外部测试扩展")
	tester.Frame()

	// Cmd+Enter on disabled external plugin MUST only enable it, NEVER uninstall it!
	tester.Key(ui.Cmd, ui.KeyEnter)
	tester.Frame()
	pInfo, exists := h.pluginSvc.GetPlugin("ext-hello")
	if !exists || !pInfo.Enabled {
		t.Fatalf("expected Cmd+Enter on disabled plugin to safely enable it (never uninstall), exists=%v enabled=%v", exists, pInfo.Enabled)
	}

	// Open Action Panel, filter "卸载外部插件", verify 300ms two-stage confirmation
	tester.Key(ui.Cmd, ui.KeyK)
	tester.Frame()
	tester.Type("xzwb") // pinyin initials for "卸载外部插件"
	tester.Frame()

	// 1st Enter arms ConfirmGuard
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if !h.app.actionPanelOpen.Peek() || !tester.HasText("再按一次确认卸载") {
		t.Fatalf("expected 1st Enter to arm confirmation prompt, texts=%v", tester.Texts())
	}

	// Bounce press at 100ms (< 300ms) must NOT uninstall
	h.advanceClock(100 * time.Millisecond)
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if _, stillThere := h.pluginSvc.GetPlugin("ext-hello"); !stillThere {
		t.Fatal("plugin uninstalled prematurely within <300ms bounce window!")
	}

	// 2nd valid press after >= 300ms confirms uninstall
	h.advanceClock(300 * time.Millisecond)
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if _, stillThere := h.pluginSvc.GetPlugin("ext-hello"); stillThere {
		t.Fatal("expected external plugin to be uninstalled after valid 2nd confirmation")
	}

	assertReactiveHygiene(t, tester)
}

func TestSettingsSwitchSQLitePersistenceAutoResetAndClipboardSense(t *testing.T) {
	h := newTestHarness(t)

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	h.app.switchTab(TabSettings)
	tester.Frame()

	// Click real ui.Switch widgets (bound strictly via ui.Watch without .OnClick override!)
	if err := tester.Click("失焦后自动收起窗口"); err != nil {
		t.Fatalf("click HideOnBlur switch: %v", err)
	}
	tester.Frame()

	val, ok, err := h.st.GetSetting(settings.KeyHideOnBlur)
	if err != nil || !ok || val != "false" {
		t.Fatalf("expected SQLite settings[%s] == false after switch click, got ok=%v val=%q err=%v",
			settings.KeyHideOnBlur, ok, val, err)
	}

	prevTraySync := h.traySyncCount
	if err := tester.Click("开机自动启动"); err != nil {
		t.Fatalf("click OpenAtLogin switch: %v", err)
	}
	tester.Frame()

	valLogin, okLogin, _ := h.st.GetSetting(settings.KeyOpenAtLogin)
	if !okLogin || valLogin != "true" {
		t.Fatalf("expected SQLite settings[%s] == true, got ok=%v val=%q", settings.KeyOpenAtLogin, okLogin, valLogin)
	}
	if h.traySyncCount <= prevTraySync {
		t.Fatal("expected toggling OpenAtLogin switch to trigger tray menu sync")
	}

	// Select "30 秒" for "失焦后自动回到首页"
	if err := tester.Click("30 秒"); err != nil {
		t.Fatalf("click 30 秒 auto-reset pill: %v", err)
	}
	tester.Frame()
	if h.settings.CurrentConfig().AutoResetSec != 30 {
		t.Fatalf("AutoResetSec = %d, want 30", h.settings.CurrentConfig().AutoResetSec)
	}

	// Hide window while on TabSettings, advance 35s, place fresh link in clipboard, and summon window!
	h.app.HandleWindowHidden()
	tester.Frame()

	h.advanceClock(35 * time.Second)
	h.clip.Set(todo.ClipboardData{
		Text: "https://www.xiaohongshu.com/explore/66aabbcc",
	})

	h.app.HandleWindowShown()
	tester.Frame()

	if h.app.tab.Peek() != TabApps {
		t.Fatalf("expected idle >30s HandleWindowShown to auto-return to TabApps, got %s", h.app.tab.Peek())
	}
	hasClipBanner := false
	for _, txt := range tester.Texts() {
		if strings.Contains(txt, "剪贴板中有链接") && strings.Contains(txt, "点击一键收藏或记待办") {
			hasClipBanner = true
			break
		}
	}
	if !h.app.clipHintVisible.Peek() || !hasClipBanner {
		t.Fatalf("expected 5-second clipboard summon hint visible, texts=%v", tester.Texts())
	}

	// Typing a single character immediately dismisses the clipboard summon hint
	tester.Type("v")
	tester.Frame()
	if h.app.clipHintVisible.Peek() {
		t.Fatal("expected typing to immediately dismiss clipboard summon hint")
	}

	assertReactiveHygiene(t, tester)
}

func TestSevenSecondLosslessUndoAndRunningPluginKeyIsolation(t *testing.T) {
	h := newTestHarness(t)

	// Create a Todo with a managed PNG screenshot attachment + a Favorite item
	td, err := h.todoSvc.Add("整理季度复盘材料", "附关键图表", "manual", "")
	if err != nil {
		t.Fatalf("Todo.Add: %v", err)
	}
	att, err := h.todoSvc.AttachImageBytes(td.ID, "chart.png", h.samplePNG)
	if err != nil {
		t.Fatalf("AttachImageBytes: %v", err)
	}
	if _, err := os.Stat(att.Target); err != nil {
		t.Fatalf("expected managed screenshot file on disk: %v", err)
	}

	_, favItems, err := h.favSvc.AddFromText("https://zhuanlan.zhihu.com/p/11223344", "深度长文", true)
	if err != nil || len(favItems) != 1 {
		t.Fatalf("Favorites.AddFromText: %v", err)
	}

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	h.app.switchTab(TabTodo)
	tester.Frame()

	// 1. While "/" slash overlay is active, Cmd+Backspace must NOT delete underlying Todo!
	h.app.query.Set("/wj")
	tester.Frame()
	tester.Key(ui.Cmd, ui.KeyBackspace)
	tester.Frame()
	if sum, _ := h.todoSvc.List(todo.StatusTodo, ""); len(sum.Items) != 1 {
		t.Fatal("Cmd+Backspace leaked through '/' slash overlay and deleted background todo!")
	}
	tester.Key(0, ui.KeyEscape) // clear "/wj"
	tester.Frame()

	// 2. Delete Todo via Cmd+Backspace, verify managed screenshot removed, then Cmd+Z restores both!
	tester.Key(ui.Cmd, ui.KeyBackspace)
	tester.Frame()
	if sum, _ := h.todoSvc.List("all", ""); len(sum.Items) != 0 {
		t.Fatal("expected Todo deleted after Cmd+Backspace")
	}
	if _, statErr := os.Stat(att.Target); !os.IsNotExist(statErr) {
		t.Fatal("expected managed screenshot file deleted upon Todo.Delete")
	}

	h.advanceClock(2 * time.Second)
	tester.Key(ui.Cmd, ui.KeyZ)
	tester.Frame()

	restoredSum, _ := h.todoSvc.List(todo.StatusTodo, "")
	if len(restoredSum.Items) != 1 || restoredSum.Items[0].ID != td.ID {
		t.Fatalf("expected Cmd+Z within 7s to restore deleted Todo, got %+v", restoredSum.Items)
	}
	restoredBytes, readErr := os.ReadFile(att.Target)
	if readErr != nil || !bytes.Equal(restoredBytes, h.samplePNG) {
		t.Fatalf("expected Cmd+Z to losslessly restore managed PNG bytes on disk, err=%v", readErr)
	}

	// 3. Toggle Todo completion via Enter, then undo via Cmd+Z
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if gotItem, _ := h.todoSvc.Get(td.ID); gotItem.Status != todo.StatusDone {
		t.Fatalf("expected Enter to toggle Todo to done, got %s", gotItem.Status)
	}
	tester.Key(ui.Cmd, ui.KeyZ)
	tester.Frame()
	if gotItem, _ := h.todoSvc.Get(td.ID); gotItem.Status != todo.StatusTodo {
		t.Fatalf("expected Cmd+Z to undo Todo toggle back to todo, got %s", gotItem.Status)
	}

	// 4. Delete Favorite via Cmd+Backspace, then undo via Cmd+Z
	h.app.switchTab(TabFavorites)
	tester.Frame()
	tester.Key(ui.Cmd, ui.KeyBackspace)
	tester.Frame()
	if fRes, _ := h.favSvc.List(favorites.ListFilter{Status: favorites.FilterStatusAll}); len(fRes.Items) != 0 {
		t.Fatal("expected Favorite deleted after Cmd+Backspace")
	}
	tester.Key(ui.Cmd, ui.KeyZ)
	tester.Frame()
	if fRes, _ := h.favSvc.List(favorites.ListFilter{Status: favorites.FilterStatusAll}); len(fRes.Items) != 1 {
		t.Fatal("expected Cmd+Z within 7s to restore deleted Favorite")
	}

	// 5. Enter quick-notes plugin and verify Backspace, Cmd+Z, and Cmd+Backspace do NOT penetrate to host
	h.app.enterPlugin("quick-notes", "quick-notes", "会议纪要第一行")
	tester.Frame()
	if h.app.runningPluginID.Peek() != "quick-notes" {
		t.Fatal("expected quick-notes running")
	}

	tester.Key(0, ui.KeyBackspace)
	tester.Key(ui.Cmd, ui.KeyZ)
	tester.Key(ui.Cmd, ui.KeyBackspace)
	tester.Frame()

	if h.app.runningPluginID.Peek() != "quick-notes" {
		t.Fatal("Backspace/Cmd+Z inside running plugin unexpectedly kicked user out of plugin!")
	}
	if sumCheck, _ := h.todoSvc.List(todo.StatusTodo, ""); len(sumCheck.Items) != 1 {
		t.Fatal("Cmd+Backspace inside running plugin leaked and deleted background Todo!")
	}

	assertReactiveHygiene(t, tester)
}

func TestFloatingEditorTwoWaySyncMusicMiniPlayerAndPostUIConcurrency(t *testing.T) {
	h := newTestHarness(t)

	// Pre-Mount concurrent postUI stress check (before any Tester mounts uiCtx!)
	var preWG sync.WaitGroup
	for g := 0; g < 6; g++ {
		preWG.Add(1)
		go func(id int) {
			defer preWG.Done()
			for k := 0; k < 15; k++ {
				h.app.RequestRefreshAll()
				h.app.HandleFilesStatusChange(filesearch.Status{
					TotalIndexed: 42 + id + k,
					Indexing:     k%2 == 0,
				})
			}
		}(g)
	}
	preWG.Wait()

	mainTester := ui.NewTester(h.app.MainView, 780, 580)
	defer mainTester.Close()
	mainTester.Frame()

	// 1. Open quick-notes & launch floating note window -> verify real-time two-way synchronization
	h.app.enterPlugin("quick-notes", "quick-notes", "")
	mainTester.Frame()

	if err := mainTester.Click("悬浮置顶"); err != nil {
		t.Fatalf("click 悬浮置顶: %v", err)
	}
	mainTester.Frame()

	driver := h.app.FloatingDriver()
	if !driver.IsOpen("quick-notes-float") {
		t.Fatal("expected quick-notes-float marked open in headless NativeFloatingDriver")
	}

	noteFloatTester := ui.NewTester(driver.EditorFloatingView("quick-notes-float"), 340, 224)
	defer noteFloatTester.Close()

	// Edit from floating window -> main panel receives update immediately
	noteFloatTester.Type("悬浮小窗写入灵感")
	noteFloatTester.Frame()
	mainTester.Frame()

	if got := h.app.pluginEditorText.Peek(); !strings.Contains(got, "悬浮小窗写入灵感") {
		t.Fatalf("expected main panel editor synced with floating note input, got %q", got)
	}

	// Edit from main panel -> floating window signal receives update immediately
	h.app.pluginEditorText.Set("主面板反向同步草稿")
	h.app.dispatchPluginEditorInput("quick-notes", "主面板反向同步草稿")
	mainTester.Frame()
	noteFloatTester.Frame()

	if got := driver.FloatingText("quick-notes-float"); got != "主面板反向同步草稿" {
		t.Fatalf("expected floating note editor signal updated to 主面板反向同步草稿, got %q", got)
	}
	if gotInput := noteFloatTester.TextInputState().Text; gotInput != "主面板反向同步草稿" {
		t.Fatalf("expected floating TextArea widget text == 主面板反向同步草稿, got %q", gotInput)
	}
	if !noteFloatTester.HasText("9 字 · 实时同步") {
		t.Fatalf("expected floating note word count header updated, texts=%v", noteFloatTester.Texts())
	}
	assertReactiveHygiene(t, noteFloatTester)

	// 2. Bilibili Mini Floating Player: compact <-> expanded queue, seek debounce, todo bridge, R-16 generation guard & close stops audio
	queueState := plugins.MusicState{
		Queue: []plugins.MusicTrack{
			{
				BVID:     "BV1xx411c7mD",
				CID:      101,
				Title:    "晴天 Live 现场版",
				Author:   "音乐UP主",
				Duration: "4:29",
			},
			{
				BVID:     "BV1yy411c7mE",
				CID:      102,
				Title:    "夜曲 纯享版",
				Author:   "古典吉他手",
				Duration: "3:46",
			},
		},
		Index:       0,
		Playing:     false,
		PositionSec: 30,
		DurationSec: 200,
		Volume:      0.8,
	}
	h.pluginSvc.MusicSync(queueState)
	h.app.handleMusicStateChanged(queueState)

	if err := driver.OpenFloating(plugins.FloatingWindowSpec{
		ID:          "bili-music-mini",
		PluginID:    "bili-music",
		Kind:        "music",
		Title:       "B 站音乐 · 迷你悬浮窗",
		Width:       MusicFloatWidth,
		Height:      MusicFloatCollapsedHeight,
		AlwaysOnTop: true,
	}); err != nil {
		t.Fatalf("OpenFloating music: %v", err)
	}

	gen1 := driver.WindowGeneration("bili-music-mini")
	_ = driver.CloseFloating("bili-music-mini")
	_ = driver.OpenFloating(plugins.FloatingWindowSpec{
		ID:          "bili-music-mini",
		PluginID:    "bili-music",
		Kind:        "music",
		AlwaysOnTop: true,
	})
	gen2 := driver.WindowGeneration("bili-music-mini")
	if gen2 <= gen1 {
		t.Fatalf("expected generation increment: gen1=%d gen2=%d", gen1, gen2)
	}

	// Simulate delayed OnClosed from old generation gen1: MUST NOT kill active gen2 window!
	driver.SimulateNativeWindowClosed("bili-music-mini", gen1)
	if !driver.IsOpen("bili-music-mini") {
		t.Fatal("R-16 regression: stale generation OnClosed killed newly opened floating window!")
	}

	musicTester := ui.NewTester(driver.MusicFloatingView("bili-music-mini"), 360, 148)
	defer musicTester.Close()

	if !musicTester.HasText("晴天 Live 现场版") {
		t.Fatalf("expected current track title in MusicFloatingView, texts=%v", musicTester.Texts())
	}

	// Click "队列 2" to expand to 360x332 queue view
	if err := musicTester.Click("队列 2"); err != nil {
		t.Fatalf("click queue expand: %v", err)
	}
	musicTester.Resize(360, 332)
	musicTester.Frame()
	if !musicTester.HasText("夜曲 纯享版") {
		t.Fatalf("expected 2nd queued track visible when expanded, texts=%v", musicTester.Texts())
	}

	// Click "加待办" in mini player
	if err := musicTester.Click("加待办"); err != nil {
		t.Fatalf("click 加待办 in mini player: %v", err)
	}
	musicTester.Frame()
	todosAfterMusic, _ := h.todoSvc.List(todo.StatusTodo, "晴天")
	if len(todosAfterMusic.Items) != 1 {
		t.Fatalf("expected mini player 加待办 to create Bilibili music todo, got %+v", todosAfterMusic.Items)
	}

	// Verify seek-bar debounce lock prevents timer bounce-back
	driver.mu.Lock()
	mRec := driver.windows["bili-music-mini"]
	driver.mu.Unlock()
	mRec.scrubPct.Set(75.0)
	driver.handleMusicSliderScrub(mRec)

	// Periodic update arriving 200ms later (< 850ms debounce) with old position 30s (15%) must NOT yank slider back
	h.advanceClock(200 * time.Millisecond)
	driver.syncScrubFromMusicState(queueState, h.currentTime())
	if gotPct := mRec.scrubPct.Peek(); gotPct != 75.0 {
		t.Fatalf("seek-bar bounce regression: slider yanked back to %.1f, want 75.0", gotPct)
	}

	// Close mini music player via "×" -> marks floating closed & clears island music state
	if err := musicTester.Click("×"); err != nil {
		t.Fatalf("click × close button on mini music player: %v", err)
	}
	musicTester.Frame()
	mainTester.Frame()
	if driver.IsOpen("bili-music-mini") {
		t.Fatal("expected bili-music-mini closed after clicking ×")
	}

	// Concurrent background callbacks while Testers are mounted
	var liveWG sync.WaitGroup
	for g := 0; g < 6; g++ {
		liveWG.Add(1)
		go func(id int) {
			defer liveWG.Done()
			for k := 0; k < 20; k++ {
				h.app.HandleFilesStatusChange(filesearch.Status{
					TotalIndexed: 100 + id*10 + k,
					Indexing:     false,
				})
				h.app.RequestRefreshAll()
			}
		}(g)
	}
	liveWG.Wait()
	mainTester.Frame()

	assertReactiveHygiene(t, musicTester)
	assertReactiveHygiene(t, mainTester)
}

func TestImageLoaderLRUAndNegativeCacheExpiry(t *testing.T) {
	h := newTestHarness(t)
	loader := h.app.imgLoader

	src, err := ui.DecodeImage(h.samplePNG)
	if err != nil || src == nil {
		t.Fatalf("DecodeImage samplePNG: %v", err)
	}

	// Fill > 512 entries and verify strict 512 LRU cap evicts oldest entry
	for i := 0; i < maxDecodedImageLRU+10; i++ {
		loader.putCached("mem://key/"+strconv.Itoa(i), src)
	}
	if loader.getCached("mem://key/0") != nil {
		t.Fatal("expected oldest LRU entry mem://key/0 evicted beyond 512 limit")
	}
	if loader.getCached("mem://key/"+strconv.Itoa(maxDecodedImageLRU+9)) == nil {
		t.Fatal("expected newest LRU entry retained")
	}

	// Verify 30-second negative cache blocks immediate retry and automatically unlocks after 30s
	badURL := "https://example.com/missing-cover.png"
	loader.markNegCached(badURL, h.currentTime())
	if !loader.isNegCached(badURL, h.currentTime()) {
		t.Fatal("expected URL marked in negative cache immediately")
	}
	h.advanceClock(31 * time.Second)
	if loader.isNegCached(badURL, h.currentTime()) {
		t.Fatal("expected 30s negative cache entry to expire after 31s")
	}

	// Verify anti-SSRF blocks private/loopback non-media image hosts
	if _, err := loader.fetchImageBytes(h.app, "http://169.254.169.254/latest/meta-data/"); err == nil {
		t.Fatal("expected SSRF link-local metadata image fetch to be rejected")
	}
}

func TestZeroHitFallbacksDrawerAutoCloseAndShortcutConflictRollback(t *testing.T) {
	h := newTestHarness(t)

	tester := ui.NewTester(h.app.MainView, 780, 580)
	defer tester.Close()

	// 1. Home zero-hit fallback rows: row 1 jumps to File Search keeping query; row 0 creates Todo
	tester.Type("不存在的神秘关键词XYZ")
	tester.Frame()
	if !tester.HasText("将「不存在的神秘关键词XYZ」记为新待办") || !tester.HasText("在本地文件中搜索「不存在的神秘关键词XYZ」") {
		t.Fatalf("expected 2 zero-hit fallback rows on Home, texts=%v", tester.Texts())
	}
	tester.Key(0, ui.KeyDown)
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	if h.app.tab.Peek() != TabFiles || h.app.query.Peek() != "不存在的神秘关键词XYZ" {
		t.Fatalf("expected fallback row 2 to jump to TabFiles preserving query, got tab=%s query=%q",
			h.app.tab.Peek(), h.app.query.Peek())
	}

	// 2. Open drawer on TabFiles, switch to TabTodo -> old drawer auto-closes; zero-hit Enter creates Todo!
	h.app.drawerFilesRoots.Set(true)
	h.app.query.Set("")
	h.app.switchTab(TabTodo)
	if h.app.drawerFilesRoots.Peek() {
		t.Fatal("expected switching tabs to automatically close previous tab's drawer")
	}
	tester.Frame()

	tester.Type("周五下午提交周报")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	todoSum, _ := h.todoSvc.List(todo.StatusTodo, "周五下午提交周报")
	if len(todoSum.Items) != 1 {
		t.Fatalf("expected zero-hit Enter on TabTodo to directly create new Todo, got %+v", todoSum.Items)
	}

	// 3. Settings shortcut conflict error displays message without resetting other preferences
	_ = h.settings.SetTheme(settings.ThemeDark)
	h.app.themeMode.Set(settings.ThemeDark)
	h.settings.SetShortcutHandler(func(_, newSC string) error {
		if newSC == "Alt+Conflict" {
			return os.ErrPermission
		}
		return nil
	})
	h.app.switchTab(TabSettings)
	tester.Frame()

	h.app.saveShortcutSetting("Alt+Conflict")
	tester.Frame()

	if h.app.shortcutConflictMsg.Peek() == "" {
		t.Fatal("expected shortcut registration conflict error message to be displayed")
	}
	if h.settings.CurrentConfig().Theme != settings.ThemeDark {
		t.Fatalf("expected failed shortcut save not to clobber Theme setting, got %s", h.settings.CurrentConfig().Theme)
	}

	assertReactiveHygiene(t, tester)
}

func TestSlowAppLaunchSpinnerNonBlockingUIAndCancelSafety(t *testing.T) {
	h := newTestHarness(t)
	exportDir := strings.TrimSpace(os.Getenv("MYBOX_EXPORT_SHOTS_DIR"))

	startedCh := make(chan struct{}, 2)
	releaseCh := make(chan struct{})

	h.appsProv.mu.Lock()
	h.appsProv.launchFn = func(_ apps.InstalledApp) error {
		startedCh <- struct{}{}
		<-releaseCh
		return nil
	}
	h.appsProv.mu.Unlock()

	tester := ui.NewTester(h.app.MainView, 750, 480)
	defer tester.Close()

	// Ensure app icons are hydrated in memory so the screenshot renders real icons cleanly.
	h.app.imgLoader.refreshMemoryIcons(h.app)
	tester.Frame()

	// 1. Search "vscode" and press Enter -> must NOT block UI thread while app is slow to respond!
	tester.Type("vscode")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()

	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async slow app launch to start")
	}
	tester.Frame()

	if h.app.launchingAppKey.Peek() == "" || h.app.launchingAppName.Peek() != "Visual Studio Code" {
		t.Fatalf("expected launching state for Visual Studio Code, got key=%q name=%q",
			h.app.launchingAppKey.Peek(), h.app.launchingAppName.Peek())
	}
	if !tester.HasText("正在打开…") || !tester.HasText("正在打开 Visual Studio Code…") || !tester.HasText("隐藏窗口") {
		t.Fatalf("expected row spinner badge, bottom island status, and Esc hide hint while launching, texts=%v",
			tester.Texts())
	}

	// Verify native GPU Spinner (RoleProgress) is mounted and accessible.
	progressSpinners := 0
	for _, info := range tester.AccessAll() {
		if info.Role == ui.RoleProgress {
			progressSpinners++
		}
	}
	if progressSpinners < 2 {
		t.Fatalf("expected >= 2 active RoleProgress native spinners (row + header/island), got %d", progressSpinners)
	}

	// Duplicate Enter while the same app is still launching must be ignored (no duplicate spawn).
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	h.appsProv.mu.Lock()
	launchCountDuringWait := len(h.appsProv.launched)
	h.appsProv.mu.Unlock()
	if launchCountDuringWait != 1 {
		t.Fatalf("expected duplicate Enter to be deduplicated while launching, got %d launches", launchCountDuringWait)
	}

	// Export Light & Dark screenshots of the live slow-launch loading animation state when requested.
	applyVisualTheme(h.app, tester, false)
	saveTesterShot(t, exportDir, "21_app_launching_spinner_light.png", tester, 750, 480)
	applyVisualTheme(h.app, tester, true)
	saveTesterShot(t, exportDir, "22_app_launching_spinner_dark.png", tester, 750, 480)

	// 2. Unblock slow app launch -> spinner clears, query resets, prefix latch saved, and auto-hide fires!
	prevHideCount := h.hideCount
	close(releaseCh)
	waitForCondition(t, tester, 2*time.Second, "slow app launch completion", func() bool {
		return h.app.launchingAppKey.Peek() == "" && h.app.query.Peek() == ""
	})

	if h.hideCount != prevHideCount+1 {
		t.Fatalf("expected auto-hide after slow app responded, hideCount=%d want %d", h.hideCount, prevHideCount+1)
	}
	latchedHits := h.appsSvc.Search("vscode", 5)
	if len(latchedHits) == 0 || latchedHits[0].Name != "Visual Studio Code" || !latchedHits[0].Latched {
		t.Fatalf("expected 'vscode' prefix latched after async launch, got %+v", latchedHits)
	}

	// 3. Cancellation race guard: if user presses Esc to hide while a second slow launch is still running,
	// and re-summons MyBox, the old background launch finishing later must NOT re-hide the fresh session!
	startedCh2 := make(chan struct{}, 1)
	releaseCh2 := make(chan struct{})
	h.appsProv.mu.Lock()
	h.appsProv.launchFn = func(_ apps.InstalledApp) error {
		startedCh2 <- struct{}{}
		<-releaseCh2
		return nil
	}
	h.appsProv.mu.Unlock()

	tester.Type("计算器")
	tester.Frame()
	tester.Key(0, ui.KeyEnter)
	tester.Frame()
	<-startedCh2

	// User presses Esc immediately while slow app is still opening -> hides once and cancels visual wait.
	hideBeforeEsc := h.hideCount
	tester.Key(0, ui.KeyEscape)
	tester.Frame()
	if h.app.launchingAppKey.Peek() != "" || h.app.query.Peek() != "" || h.hideCount != hideBeforeEsc+1 {
		t.Fatalf("expected Esc during launch to clear state and hide immediately, key=%q query=%q hide=%d",
			h.app.launchingAppKey.Peek(), h.app.query.Peek(), h.hideCount)
	}

	// User re-summons MyBox and starts typing something new; slow launch 2 finishes in the background.
	h.app.HandleWindowShown()
	tester.Type("新待办草稿")
	tester.Frame()
	hideAfterResummon := h.hideCount

	close(releaseCh2)
	time.Sleep(30 * time.Millisecond)
	tester.Frame()

	if h.hideCount != hideAfterResummon {
		t.Fatalf("stale background launch unexpectedly closed re-summoned MyBox! hideCount=%d want %d",
			h.hideCount, hideAfterResummon)
	}
	if h.app.query.Peek() != "新待办草稿" {
		t.Fatalf("stale background launch clobbered user's new input query: %q", h.app.query.Peek())
	}

	assertReactiveHygiene(t, tester)
}
