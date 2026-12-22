package nativeui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/1518830942/latch/internal/media"
	"github.com/1518830942/latch/internal/netutil"
	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/service/apps"
	"github.com/1518830942/latch/internal/service/favorites"
	"github.com/1518830942/latch/internal/service/filesearch"
	"github.com/1518830942/latch/internal/service/plugins"
	"github.com/1518830942/latch/internal/service/settings"
	"github.com/1518830942/latch/internal/service/todo"
	"github.com/1518830942/latch/internal/service/updater"
	"github.com/1518830942/latch/internal/service/vault"
	"github.com/1518830942/latch/internal/store"
	"github.com/egoist/mygo/audio"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

type e2eRoundTripFunc func(*http.Request) (*http.Response, error)

func (f e2eRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type e2eClock struct {
	mu  sync.Mutex
	now time.Time
}

func newE2EClock(initial time.Time) *e2eClock {
	return &e2eClock{now: initial}
}

func (c *e2eClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *e2eClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type multiIconAppsProvider struct {
	mu          sync.Mutex
	apps        []apps.InstalledApp
	iconsByPath map[string][]byte
	defaultIcon []byte
	launched    []string
}

func (p *multiIconAppsProvider) ListInstalled() ([]apps.InstalledApp, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]apps.InstalledApp, len(p.apps))
	copy(out, p.apps)
	return out, nil
}

func (p *multiIconAppsProvider) IconPNG(path string, _ int) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := p.iconsByPath[path]; ok && len(b) > 0 {
		return b, nil
	}
	return p.defaultIcon, nil
}

func (p *multiIconAppsProvider) Launch(app apps.InstalledApp) error {
	p.mu.Lock()
	p.launched = append(p.launched, app.Path)
	p.mu.Unlock()
	return nil
}

func (p *multiIconAppsProvider) LaunchedPaths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.launched))
	copy(out, p.launched)
	return out
}

type staticUpdaterBackend struct {
	release *updater.ReleaseInfo
}

func (b *staticUpdaterBackend) Enabled() bool      { return true }
func (b *staticUpdaterBackend) ConfirmStart()      {}
func (b *staticUpdaterBackend) RolledBack() string { return "" }
func (b *staticUpdaterBackend) Relaunch() error    { return nil }
func (b *staticUpdaterBackend) Check(context.Context) (*updater.ReleaseInfo, error) {
	return b.release, nil
}

func makeRichGradientPNG(t *testing.T, w, h int, top, bottom color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		ratio := float64(y) / float64(max(1, h-1))
		r := uint8(float64(top.R)*(1-ratio) + float64(bottom.R)*ratio)
		g := uint8(float64(top.G)*(1-ratio) + float64(bottom.G)*ratio)
		b := uint8(float64(top.B)*(1-ratio) + float64(bottom.B)*ratio)
		for x := 0; x < w; x++ {
			px := color.RGBA{R: r, G: g, B: b, A: 255}
			// Subtle inner highlight border & center glyph motif for crisp thumbnails
			if x == 1 || y == 1 || x == w-2 || y == h-2 {
				px = color.RGBA{
					R: uint8(min(255, int(r)+35)),
					G: uint8(min(255, int(g)+35)),
					B: uint8(min(255, int(b)+35)),
					A: 255,
				}
			} else if x >= w/3 && x <= 2*w/3 && y >= h/3 && y <= 2*h/3 && ((x+y)%5 <= 1) {
				px = color.RGBA{R: 255, G: 255, B: 255, A: 255}
			}
			img.SetRGBA(x, y, px)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode gradient png: %v", err)
	}
	return buf.Bytes()
}

func makeSilentWAVBytes(t *testing.T, durationSec float64) []byte {
	t.Helper()
	const sampleRate = 22050
	numSamples := max(2205, int(float64(sampleRate)*durationSec))
	samples := make([]float32, numSamples)
	snd := audio.NewSound(sampleRate, 1, samples)
	var buf bytes.Buffer
	if err := snd.WriteWAV(&buf); err != nil {
		t.Fatalf("encode silent wav: %v", err)
	}
	return buf.Bytes()
}

func newMockBiliHTTPClient(t *testing.T, coverPNG, wavBytes []byte) *http.Client {
	t.Helper()
	jsonResp := func(req *http.Request, body string) *http.Response {
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json; charset=utf-8")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}
	}

	transport := e2eRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		u := req.URL
		switch {
		case u.Host == "api.bilibili.com" && u.Path == "/x/frontend/finger/spi":
			return jsonResp(req, `{"code":0,"data":{"b_3":"buvid3_e2e","b_4":"buvid4_e2e"}}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/nav":
			return jsonResp(req, `{
				"code":0,
				"data":{
					"wbi_img":{
						"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"
					}
				}
			}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/wbi/search/type":
			return jsonResp(req, `{
				"code":0,
				"data":{
					"result":[
						{
							"bvid":"BV1xx411c7mD",
							"title":"<em class=\"keyword\">晴天</em> Live 现场版",
							"author":"周杰伦 Official",
							"duration":"4:29",
							"play":3280000,
							"pic":"//i0.hdslb.com/bfs/archive/qingtian_cover.png"
						},
						{
							"bvid":"BV1yy411c7mE",
							"title":"夜曲 纯享录音室版",
							"author":"华语经典歌单",
							"duration":"3:46",
							"play":1850000,
							"pic":"//i0.hdslb.com/bfs/archive/yequ_cover.png"
						},
						{
							"bvid":"BV1zz411c7mF",
							"title":"稻香 不插电木吉他版",
							"author":"独立音乐现场",
							"duration":"3:43",
							"play":964000,
							"pic":"//i0.hdslb.com/bfs/archive/daoxiang_cover.png"
						}
					]
				}
			}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/view":
			bvid := u.Query().Get("bvid")
			cid := int64(8800101)
			title := "晴天 Live 现场版"
			if bvid == "BV1yy411c7mE" {
				cid = 8800102
				title = "夜曲 纯享录音室版"
			} else if bvid == "BV1zz411c7mF" {
				cid = 8800103
				title = "稻香 不插电木吉他版"
			}
			return jsonResp(req, fmt.Sprintf(`{"code":0,"data":{"bvid":%q,"cid":%d,"title":%q,"duration":269,"owner":{"name":"音乐人"}}}`, bvid, cid, title)), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/player/playurl":
			return jsonResp(req, `{
				"code":0,
				"data":{
					"dash":{
						"audio":[
							{
								"id":30280,
								"bandwidth":192000,
								"codecs":"mp4a.40.2",
								"baseUrl":"https://upos-sz-mirrorhw.bilivideo.com/e2e_stream.wav"
							}
						]
					}
				}
			}`), nil

		case strings.Contains(u.Host, "bilivideo.com"):
			hdr := make(http.Header)
			hdr.Set("Content-Type", "audio/wav")
			hdr.Set("Content-Length", fmt.Sprintf("%d", len(wavBytes)))
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        hdr,
				ContentLength: int64(len(wavBytes)),
				Body:          io.NopCloser(bytes.NewReader(wavBytes)),
				Request:       req,
			}, nil

		case strings.HasSuffix(u.Host, "hdslb.com"):
			hdr := make(http.Header)
			hdr.Set("Content-Type", "image/png")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(coverPNG)),
				Request:    req,
			}, nil
		}

		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("not found")),
			Request:    req,
		}, nil
	})

	return &http.Client{Transport: transport}
}

func waitForCondition(t *testing.T, tester *ui.Tester, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if tester != nil {
			tester.Frame()
		}
		if cond() {
			if tester != nil {
				tester.Frame()
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout (%v) waiting for %s", timeout, desc)
		}
		time.Sleep(4 * time.Millisecond)
	}
}

func buildSimulatedAppsProvider(t *testing.T, appsRoot string) (*multiIconAppsProvider, string) {
	t.Helper()
	if err := os.MkdirAll(appsRoot, 0o755); err != nil {
		t.Fatalf("mkdir appsRoot: %v", err)
	}

	wechatPath := filepath.Join(appsRoot, "WeChat.app")
	wechatLproj := filepath.Join(wechatPath, "Contents", "Resources", "zh-Hans.lproj")
	if err := os.MkdirAll(wechatLproj, 0o755); err != nil {
		t.Fatalf("mkdir wechat lproj: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wechatLproj, "InfoPlist.strings"), []byte("\"CFBundleDisplayName\" = \"微信\";\n"), 0o644); err != nil {
		t.Fatalf("write wechat InfoPlist.strings: %v", err)
	}

	vscodePath := filepath.Join(appsRoot, "Visual Studio Code.app")
	chromePath := filepath.Join(appsRoot, "Google Chrome.app")
	itermPath := filepath.Join(appsRoot, "iTerm.app")
	calcPath := filepath.Join(appsRoot, "Calculator.app")
	calcLproj := filepath.Join(calcPath, "Contents", "Resources", "zh-Hans.lproj")
	for _, p := range []string{vscodePath, chromePath, itermPath, calcLproj} {
		_ = os.MkdirAll(p, 0o755)
	}
	_ = os.WriteFile(filepath.Join(calcLproj, "InfoPlist.strings"), []byte("\"CFBundleDisplayName\" = \"计算器\";\n"), 0o644)

	iconWeChat := makeRichGradientPNG(t, 48, 48, color.RGBA{R: 16, G: 185, B: 129, A: 255}, color.RGBA{R: 5, G: 150, B: 105, A: 255})
	iconVSCode := makeRichGradientPNG(t, 48, 48, color.RGBA{R: 59, G: 130, B: 246, A: 255}, color.RGBA{R: 29, G: 78, B: 216, A: 255})
	iconChrome := makeRichGradientPNG(t, 48, 48, color.RGBA{R: 245, G: 158, B: 11, A: 255}, color.RGBA{R: 217, G: 119, B: 6, A: 255})
	iconITerm := makeRichGradientPNG(t, 48, 48, color.RGBA{R: 139, G: 92, B: 246, A: 255}, color.RGBA{R: 109, G: 40, B: 217, A: 255})
	iconCalc := makeRichGradientPNG(t, 48, 48, color.RGBA{R: 100, G: 116, B: 139, A: 255}, color.RGBA{R: 51, G: 65, B: 85, A: 255})

	prov := &multiIconAppsProvider{
		apps: []apps.InstalledApp{
			{ID: "com.tencent.xinWeChat", Name: "WeChat", Path: wechatPath},
			{ID: "com.microsoft.VSCode", Name: "Visual Studio Code", Path: vscodePath},
			{ID: "com.google.Chrome", Name: "Google Chrome", Path: chromePath},
			{ID: "com.googlecode.iterm2", Name: "iTerm2", Path: itermPath},
			{ID: "com.apple.calculator", Name: "Calculator", Path: calcPath},
		},
		iconsByPath: map[string][]byte{
			wechatPath: iconWeChat,
			vscodePath: iconVSCode,
			chromePath: iconChrome,
			itermPath:  iconITerm,
			calcPath:   iconCalc,
		},
		defaultIcon: iconVSCode,
	}
	return prov, wechatPath
}

type e2eRuntimeStack struct {
	st          *store.Store
	mediaSrv    *media.Server
	settingsSvc *settings.Service
	appsSvc     *apps.Service
	filesSvc    *filesearch.Service
	vaultSvc    *vault.Service
	todoSvc     *todo.Service
	favSvc      *favorites.Service
	pluginSvc   *plugins.Service
	updaterSvc  *updater.Service
	uiApp       *App
}

// shutdownInMainOrder closes all services strictly in main.go's defer teardown order.
func (s *e2eRuntimeStack) shutdownInMainOrder(t *testing.T) {
	t.Helper()
	if s == nil {
		return
	}
	if s.uiApp != nil {
		if err := s.uiApp.Close(); err != nil {
			t.Fatalf("uiApp.Close: %v", err)
		}
		s.uiApp = nil
	}
	if s.pluginSvc != nil {
		if err := s.pluginSvc.Close(); err != nil {
			t.Fatalf("pluginSvc.Close: %v", err)
		}
		s.pluginSvc = nil
	}
	if s.filesSvc != nil {
		if err := s.filesSvc.Close(); err != nil {
			t.Fatalf("filesSvc.Close: %v", err)
		}
		s.filesSvc = nil
	}
	if s.appsSvc != nil {
		if err := s.appsSvc.Close(); err != nil {
			t.Fatalf("appsSvc.Close: %v", err)
		}
		s.appsSvc = nil
	}
	if s.mediaSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		err := s.mediaSrv.Close(ctx)
		cancel()
		if err != nil {
			t.Fatalf("mediaSrv.Close: %v", err)
		}
		s.mediaSrv = nil
	}
	if s.st != nil {
		if err := s.st.Close(); err != nil {
			t.Fatalf("store.Close: %v", err)
		}
		s.st = nil
	}
}

func bootE2ERuntimeStack(
	t *testing.T,
	dataDir string,
	defaultIndexRoots []string,
	skipAutoScan bool,
	avoidMediaAddr string,
	appsProv apps.Provider,
	clip *fakeClipboard,
	clock *e2eClock,
	biliHTTPClient *http.Client,
	upBackend updater.Backend,
) *e2eRuntimeStack {
	t.Helper()

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", dataDir, err)
	}

	mediaSrv, err := media.Start()
	if err != nil {
		_ = st.Close()
		t.Fatalf("media.Start: %v", err)
	}
	// Guarantee a distinct ephemeral loopback port on cold restart even if the OS kernel recycles the port immediately.
	if avoidMediaAddr != "" && mediaSrv.Addr() == avoidMediaAddr {
		altSrv, altErr := media.Start()
		_ = mediaSrv.Close(context.Background())
		if altErr != nil {
			_ = st.Close()
			t.Fatalf("media.Start alternate port: %v", altErr)
		}
		mediaSrv = altSrv
	}

	settingsSvc, err := settings.New(st, mediaSrv.BaseURL())
	if err != nil {
		_ = mediaSrv.Close(context.Background())
		_ = st.Close()
		t.Fatalf("settings.New: %v", err)
	}

	appsSvc, err := apps.New(st, mediaSrv, appsProv)
	if err != nil {
		_ = mediaSrv.Close(context.Background())
		_ = st.Close()
		t.Fatalf("apps.New: %v", err)
	}
	if err := appsSvc.Refresh(); err != nil {
		t.Fatalf("appsSvc.Refresh: %v", err)
	}

	var uiAppMu sync.RWMutex
	var uiAppRef *App

	filesSvc, err := filesearch.New(st, filesearch.Options{
		DefaultRoots: defaultIndexRoots,
		SkipAutoScan: skipAutoScan,
		OnStatusChange: func(status filesearch.Status) {
			uiAppMu.RLock()
			a := uiAppRef
			uiAppMu.RUnlock()
			if a != nil {
				a.HandleFilesStatusChange(status)
			}
		},
	})
	if err != nil {
		_ = appsSvc.Close()
		_ = mediaSrv.Close(context.Background())
		_ = st.Close()
		t.Fatalf("filesearch.New: %v", err)
	}

	vaultSvc := vault.New(st)
	todoSvc := todo.New(st, mediaSrv, clip)
	favSvc := favorites.New(st, todoSvc, favorites.Options{
		SkipRemoteFetch: true,
		Now:             clock.Now,
	})

	repoBuiltinDir := filepath.Clean(filepath.Join("..", "..", "builtin-plugins"))
	pluginSvc, err := plugins.New(st, mediaSrv, plugins.Options{
		BuiltinDir: repoBuiltinDir,
		TodoBridge: todoSvc,
		HTTPClient: biliHTTPClient,
	})
	if err != nil {
		_ = filesSvc.Close()
		_ = appsSvc.Close()
		_ = mediaSrv.Close(context.Background())
		_ = st.Close()
		t.Fatalf("plugins.New: %v", err)
	}

	upSvc := updater.New(updater.Options{
		CurrentVersion: "1.0.0",
		Backend:        upBackend,
		OpenURLFunc:    func(string) error { return nil },
	})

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
	uiApp.SetClock(clock.Now)

	uiAppMu.Lock()
	uiAppRef = uiApp
	uiAppMu.Unlock()

	return &e2eRuntimeStack{
		st:          st,
		mediaSrv:    mediaSrv,
		settingsSvc: settingsSvc,
		appsSvc:     appsSvc,
		filesSvc:    filesSvc,
		vaultSvc:    vaultSvc,
		todoSvc:     todoSvc,
		favSvc:      favSvc,
		pluginSvc:   pluginSvc,
		updaterSvc:  upSvc,
		uiApp:       uiApp,
	}
}

func TestE2EFullUserLifecycleAndColdRestart(t *testing.T) {
	restorePlatform := SetPlatformOverride("darwin")
	defer restorePlatform()

	restoreOpen := osopen.SetRunner(func(_ osopen.CommandSpec) error {
		return nil
	})
	defer restoreOpen()

	rootTmp := t.TempDir()
	dataDir := filepath.Join(rootTmp, "data")
	workspaceDir := filepath.Join(rootTmp, "workspace")
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatalf("mkdir workspaceDir: %v", err)
	}

	// Populate real workspace files: Chinese filename PDF, space + '#' file, .env, Makefile, real PNG image.
	reportPDFPath := filepath.Join(workspaceDir, "财务决算报告.pdf")
	reportV1Bytes := []byte("%PDF-1.4\n2026 年度财务决算报告 v1.0 正文数据\n%%EOF\n")
	if err := os.WriteFile(reportPDFPath, reportV1Bytes, 0o644); err != nil {
		t.Fatalf("write 财务决算报告.pdf: %v", err)
	}

	hashSpaceFilePath := filepath.Join(workspaceDir, "项目排期 #2026 Q4.md")
	hashSpaceOrigBytes := []byte("# 官网改版 Q4 排期\n- 视觉定稿\n- 灰度上线\n")
	if err := os.WriteFile(hashSpaceFilePath, hashSpaceOrigBytes, 0o644); err != nil {
		t.Fatalf("write space+# file: %v", err)
	}

	dotenvPath := filepath.Join(workspaceDir, ".env")
	if err := os.WriteFile(dotenvPath, []byte("LATCH_ENV=production\nLOG_LEVEL=info\n"), 0o644); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	makefilePath := filepath.Join(workspaceDir, "Makefile")
	if err := os.WriteFile(makefilePath, []byte(".PHONY: check\ncheck:\n\t./scripts/check.sh\n"), 0o644); err != nil {
		t.Fatalf("write Makefile: %v", err)
	}

	archPNGBytes := makeRichGradientPNG(t, 64, 64, color.RGBA{R: 14, G: 165, B: 233, A: 255}, color.RGBA{R: 37, G: 99, B: 235, A: 255})
	archPNGPath := filepath.Join(workspaceDir, "架构拓扑图.png")
	if err := os.WriteFile(archPNGPath, archPNGBytes, 0o644); err != nil {
		t.Fatalf("write 架构拓扑图.png: %v", err)
	}

	screenshotPNGBytes := makeRichGradientPNG(t, 96, 64, color.RGBA{R: 99, G: 102, B: 241, A: 255}, color.RGBA{R: 168, G: 85, B: 247, A: 255})
	biliCoverPNG := makeRichGradientPNG(t, 64, 64, color.RGBA{R: 244, G: 63, B: 94, A: 255}, color.RGBA{R: 251, G: 146, B: 60, A: 255})
	silentWAV := makeSilentWAVBytes(t, 0.4)
	mockBiliClient := newMockBiliHTTPClient(t, biliCoverPNG, silentWAV)

	appsProv, wechatPath := buildSimulatedAppsProvider(t, filepath.Join(rootTmp, "Applications"))
	clip := &fakeClipboard{}
	clock := newE2EClock(time.Date(2026, 12, 12, 9, 30, 0, 0, time.UTC))

	// =========================================================================
	// PHASE 1: First Cold Startup & Complete Workday User Simulation
	// =========================================================================
	stack1 := bootE2ERuntimeStack(
		t,
		dataDir,
		[]string{workspaceDir},
		false, // initial scan on first launch
		"",
		appsProv,
		clip,
		clock,
		mockBiliClient,
		nil,
	)
	defer func() {
		// Safe no-op if already shut down before Phase 2.
		stack1.shutdownInMainOrder(t)
	}()

	mediaAddr1 := stack1.mediaSrv.Addr()
	mediaBase1 := stack1.mediaSrv.BaseURL()

	// Seed an unread article collected 8 days before today's workday, then advance clock 8 days forward.
	if _, _, err := stack1.favSvc.AddFromText("https://zhuanlan.zhihu.com/p/20261212", "八天前收藏的深度架构长文", true); err != nil {
		t.Fatalf("seed 8-day old favorite: %v", err)
	}
	clock.Advance(8 * 24 * time.Hour)

	tester1 := ui.NewTester(stack1.uiApp.MainView, 780, 580)
	defer func() {
		if tester1 != nil {
			tester1.Close()
		}
	}()

	// Wait for initial workspace file indexing to finish cleanly.
	waitForCondition(t, tester1, 5*time.Second, "initial workspace file index ready", func() bool {
		st := stack1.filesSvc.GetStatus()
		return !st.Indexing && st.TotalIndexed >= 5
	})

	// -------------------------------------------------------------------------
	// Step 1: App search ("weixin" & "wx" -> WeChat) + Enter launch -> Alfred prefix latch "wx"
	// -------------------------------------------------------------------------
	tester1.Type("weixin")
	tester1.Frame()
	weixinEntries := stack1.uiApp.buildHomeEntries("weixin")
	if len(weixinEntries) == 0 || weixinEntries[0].title != "微信" {
		t.Fatalf("search 'weixin' top hit = %+v, want 微信", weixinEntries)
	}
	tester1.Key(0, ui.KeyEscape)
	tester1.Frame()

	tester1.Type("wx")
	tester1.Frame()
	wxEntriesBefore := stack1.uiApp.buildHomeEntries("wx")
	if len(wxEntriesBefore) == 0 || wxEntriesBefore[0].title != "微信" {
		t.Fatalf("search 'wx' top hit = %+v, want 微信", wxEntriesBefore)
	}

	// Press Enter to launch WeChat asynchronously and record prefix latch "wx" -> WeChat.
	tester1.Key(0, ui.KeyEnter)
	waitForCondition(t, tester1, 2*time.Second, "async WeChat launch and prefix latch persisted", func() bool {
		return len(appsProv.LaunchedPaths()) == 1 && stack1.uiApp.launchingAppKey.Peek() == "" && stack1.uiApp.query.Peek() == ""
	})

	launched := appsProv.LaunchedPaths()
	if len(launched) != 1 || launched[0] != wechatPath {
		t.Fatalf("expected WeChat launched once (%s), got %v", wechatPath, launched)
	}

	wxAppsAfter := stack1.appsSvc.Search("wx", 10)
	if len(wxAppsAfter) == 0 || wxAppsAfter[0].Name != "微信" || !wxAppsAfter[0].Latched {
		t.Fatalf("expected 'wx' latched to 微信 at index 0, got %+v", wxAppsAfter)
	}

	// -------------------------------------------------------------------------
	// Step 2: Chinese IME "、wj" -> File Search -> Tab Action Panel -> "归档到部门项目…"
	// with 0 projects -> onboarding drawer -> create "产品部 / 官网改版" & archive v1.0
	// -> drop revised file chip + one-Enter v1.1 -> Action Panel switch active back to v1.0
	// -------------------------------------------------------------------------
	tester1.Type("、wj")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	if gotTab := stack1.uiApp.tab.Peek(); gotTab != TabFiles {
		t.Fatalf("after typing 、wj + Enter, tab = %q, want %q", gotTab, TabFiles)
	}

	// Verify all special workspace files are searchable.
	for _, kw := range []string{"财务决算报告.pdf", "#2026 Q4", ".env", "Makefile", "架构拓扑图.png"} {
		sr := stack1.filesSvc.Search(filesearch.SearchOptions{Query: kw, Limit: 10})
		if len(sr.Items) == 0 {
			t.Fatalf("expected workspace file matching %q in index, got 0 hits", kw)
		}
	}

	// Search for "财务决算" in File Search UI, open Action Panel via Tab, and choose "归档到部门项目…"
	tester1.Type("财务决算")
	tester1.Frame()
	if !tester1.HasText("财务决算报告.pdf") {
		t.Fatalf("expected 财务决算报告.pdf visible in File Search list, texts=%v", tester1.Texts())
	}

	tester1.Key(0, ui.KeyTab)
	tester1.Frame()
	if !stack1.uiApp.actionPanelOpen.Peek() {
		t.Fatal("expected Tab to open unified Action Panel on File Search item")
	}

	tester1.Type("归档到部门项目")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	// Assert: jumped to TabVault + opened project onboarding drawer + retained pending file,
	// NEVER polluted Todo list, and NEVER leaked search query "财务决算" into archive note or query!
	if stack1.uiApp.tab.Peek() != TabVault || !stack1.uiApp.drawerVaultProjects.Peek() {
		t.Fatalf("expected jump to TabVault with project setup drawer open, got tab=%q drawer=%v",
			stack1.uiApp.tab.Peek(), stack1.uiApp.drawerVaultProjects.Peek())
	}
	if stack1.uiApp.vaultPendingFile.Peek() != reportPDFPath {
		t.Fatalf("expected pending archive file %q preserved, got %q", reportPDFPath, stack1.uiApp.vaultPendingFile.Peek())
	}
	if stack1.uiApp.query.Peek() != "" || stack1.uiApp.vaultArchiveNote.Peek() != "" {
		t.Fatalf("file search keyword leaked into query=%q or archiveNote=%q",
			stack1.uiApp.query.Peek(), stack1.uiApp.vaultArchiveNote.Peek())
	}
	if todoCheck, _ := stack1.todoSvc.List("all", ""); len(todoCheck.Items) != 0 {
		t.Fatalf("archive flow with 0 projects erroneously added item to Todo: %+v", todoCheck.Items)
	}

	// Create project "产品部 / 官网改版" inside the onboarding drawer and complete v1.0 archive.
	vaultProjDir := filepath.Join(rootTmp, "vault-storage", "产品部", "官网改版")
	stack1.uiApp.vaultNewDept.Set("产品部")
	stack1.uiApp.vaultNewProj.Set("官网改版")
	stack1.uiApp.vaultNewDir.Set(vaultProjDir)
	tester1.Frame()

	if err := tester1.Click("绑定项目"); err != nil {
		t.Fatalf("click 绑定项目: %v", err)
	}
	tester1.Frame()

	// Onboarding automatically transitions to the archive confirmation drawer with v1.0 prefilled!
	if !stack1.uiApp.drawerVaultArchive.Peek() || stack1.uiApp.vaultArchiveVer.Peek() != "1.0" {
		t.Fatalf("expected auto-transition to archive drawer with suggested version 1.0, drawer=%v ver=%q",
			stack1.uiApp.drawerVaultArchive.Peek(), stack1.uiApp.vaultArchiveVer.Peek())
	}
	if stack1.uiApp.vaultArchiveNote.Peek() != "" {
		t.Fatalf("expected clean empty archive note, got %q", stack1.uiApp.vaultArchiveNote.Peek())
	}
	stack1.uiApp.vaultArchiveNote.Set("首版财务决算定稿")
	tester1.Frame()

	if err := tester1.Click("确认归档"); err != nil {
		t.Fatalf("click 确认归档: %v", err)
	}
	tester1.Frame()

	projs, err := stack1.vaultSvc.ListProjects("")
	if err != nil || len(projs) != 1 || projs[0].Department != "产品部" || projs[0].Project != "官网改版" {
		t.Fatalf("expected 1 bound project 产品部/官网改版, got %+v err=%v", projs, err)
	}
	websiteProjID := projs[0].ID

	docsAfterV1, err := stack1.vaultSvc.ListDocs(websiteProjID, "")
	if err != nil || len(docsAfterV1) != 1 || docsAfterV1[0].ActiveVersionLabel != "1.0" {
		t.Fatalf("expected v1.0 archived document, got %+v err=%v", docsAfterV1, err)
	}

	// Simulate dragging revised 财务决算报告.pdf into Super Input -> context capsule + one-Enter auto-increment v1.1!
	revisedDir := filepath.Join(rootTmp, "incoming-revisions")
	_ = os.MkdirAll(revisedDir, 0o755)
	revisedReportPath := filepath.Join(revisedDir, "财务决算报告.pdf")
	reportV11Bytes := []byte("%PDF-1.4\n2026 年度财务决算报告 v1.1 审计修订版\n%%EOF\n")
	if err := os.WriteFile(revisedReportPath, reportV11Bytes, 0o644); err != nil {
		t.Fatalf("write revised 财务决算报告.pdf: %v", err)
	}

	stack1.uiApp.HandleFileDrop([]string{revisedReportPath})
	tester1.Frame()

	if len(stack1.uiApp.chips.Peek()) != 1 || stack1.uiApp.chips.Peek()[0].Kind != ChipKindFile {
		t.Fatalf("expected 1 dropped file context chip, got %+v", stack1.uiApp.chips.Peek())
	}
	if !tester1.HasText("建议 v1.1") {
		t.Fatalf("expected SmartIntent recommending auto-incremented v1.1, texts=%v", tester1.Texts())
	}

	tester1.Type("审计附注修订版")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	docsAfterV11, _ := stack1.vaultSvc.ListDocs(websiteProjID, "")
	if len(docsAfterV11) != 1 || docsAfterV11[0].ActiveVersionLabel != "1.1" || len(docsAfterV11[0].Versions) != 2 {
		t.Fatalf("expected auto-incremented v1.1 (2 total versions), got %+v", docsAfterV11)
	}

	// Open Action Panel and switch active version back to v1.0.
	tester1.Key(0, ui.KeyTab)
	tester1.Frame()
	if !stack1.uiApp.actionPanelOpen.Peek() {
		t.Fatal("expected Tab on Vault document to open Action Panel")
	}
	tester1.Type("切换当前选用版本为 v1.0")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	docsSwitched, _ := stack1.vaultSvc.ListDocs(websiteProjID, "")
	if len(docsSwitched) != 1 || docsSwitched[0].ActiveVersionLabel != "1.0" {
		t.Fatalf("expected active version switched back to 1.0, got %+v", docsSwitched)
	}

	// -------------------------------------------------------------------------
	// Step 3: Rich clipboard (Text + PNG bitmap) recognized as text (NOT image chip)
	// -> Pure PNG screenshot paste + one-Enter Todo -> click thumbnail opens Lightbox, Esc closes
	// -> attach external file -> ⌘⌫ delete Todo -> ⌘Z within 7s restores external & managed bytes 100%
	// -------------------------------------------------------------------------
	stack1.uiApp.focusSuperInput()
	tester1.Frame()

	richTextAndBitmap := transfer.New(transfer.NewItem(
		transfer.Bytes(transfer.Text, []byte("富文本带位图防误判段落")),
		transfer.Bytes(transfer.PNG, screenshotPNGBytes),
	))
	tester1.SetClipboardData(richTextAndBitmap)
	tester1.Key(ui.Cmd, ui.KeyV)
	tester1.Frame()

	if len(stack1.uiApp.chips.Peek()) != 0 {
		t.Fatalf("rich text + bitmap paste must NOT produce an image chip, got chips=%+v", stack1.uiApp.chips.Peek())
	}
	if gotQ := stack1.uiApp.query.Peek(); gotQ != "富文本带位图防误判段落" {
		t.Fatalf("expected rich text pasted verbatim into query, got %q", gotQ)
	}
	tester1.Key(0, ui.KeyEscape) // clear input query
	tester1.Frame()

	// Paste pure PNG screenshot -> inline image chip -> one-Enter saves Todo.
	purePNGClip := transfer.New(transfer.NewItem(
		transfer.Bytes(transfer.PNG, screenshotPNGBytes),
	))
	tester1.SetClipboardData(purePNGClip)
	tester1.Key(ui.Cmd, ui.KeyV)
	tester1.Frame()

	if len(stack1.uiApp.chips.Peek()) != 1 || stack1.uiApp.chips.Peek()[0].Kind != ChipKindImage {
		t.Fatalf("expected pure PNG paste to create 1 image chip, got %+v", stack1.uiApp.chips.Peek())
	}

	tester1.Type("核对官网改版首屏视觉截图")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	if stack1.uiApp.tab.Peek() != TabTodo {
		t.Fatalf("expected jump to TabTodo after one-Enter screenshot todo, got %q", stack1.uiApp.tab.Peek())
	}

	todoSum1, err := stack1.todoSvc.List(todo.StatusTodo, "")
	if err != nil || len(todoSum1.Items) != 1 || len(todoSum1.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 screenshot todo item, got %+v err=%v", todoSum1.Items, err)
	}
	createdTodoID := todoSum1.Items[0].ID
	managedImgAtt1 := todoSum1.Items[0].Attachments[0]
	managedImgDiskPath := managedImgAtt1.Target
	if !strings.HasPrefix(managedImgAtt1.PreviewURL, mediaBase1) {
		t.Fatalf("expected phase 1 PreviewURL %q to use mediaBase1 %q", managedImgAtt1.PreviewURL, mediaBase1)
	}

	// Click inline thumbnail to open Lightbox, then press Esc to close.
	if err := tester1.Click("剪贴板截图.png"); err != nil {
		t.Fatalf("click screenshot thumbnail: %v", err)
	}
	tester1.Frame()
	if !stack1.uiApp.lightboxOpen.Peek() {
		t.Fatal("expected Lightbox open after clicking screenshot thumbnail")
	}

	tester1.Key(0, ui.KeyEscape)
	tester1.Frame()
	if stack1.uiApp.lightboxOpen.Peek() {
		t.Fatal("expected Esc to close Lightbox")
	}

	// Attach external workspace file (项目排期 #2026 Q4.md) to the same Todo via Action Panel + Attach Drawer.
	tester1.Key(0, ui.KeyTab)
	tester1.Frame()
	tester1.Type("挂载文件或链接")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	if stack1.uiApp.drawerTodoAttachID.Peek() != createdTodoID {
		t.Fatalf("expected attach drawer open for todo %s, got %q", createdTodoID, stack1.uiApp.drawerTodoAttachID.Peek())
	}
	tester1.Type(hashSpaceFilePath)
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	todoWithBoth, err := stack1.todoSvc.Get(createdTodoID)
	if err != nil || len(todoWithBoth.Attachments) != 2 {
		t.Fatalf("expected Todo to have 2 attachments (managed PNG + external MD), got %+v err=%v", todoWithBoth, err)
	}

	// Delete Todo via ⌘⌫ -> managed PNG removed from disk, external user file MUST remain untouched!
	tester1.Key(ui.Cmd, ui.KeyBackspace)
	tester1.Frame()

	if afterDel, _ := stack1.todoSvc.List("all", ""); len(afterDel.Items) != 0 {
		t.Fatalf("expected Todo deleted after ⌘⌫, got %+v", afterDel.Items)
	}
	if _, statErr := os.Stat(managedImgDiskPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected managed screenshot deleted on Todo.Delete, statErr=%v", statErr)
	}
	extBytesDuringDelete, extReadErr := os.ReadFile(hashSpaceFilePath)
	if extReadErr != nil || !bytes.Equal(extBytesDuringDelete, hashSpaceOrigBytes) {
		t.Fatalf("external user file must remain 100%% intact when Todo is deleted, err=%v", extReadErr)
	}

	// Press ⌘Z within 7 seconds (advance clock 3s) -> lossless restore of Todo, managed screenshot bytes, and external attachment link!
	clock.Advance(3 * time.Second)
	tester1.Key(ui.Cmd, ui.KeyZ)
	tester1.Frame()

	restoredTodo, err := stack1.todoSvc.Get(createdTodoID)
	if err != nil || restoredTodo.Title != "核对官网改版首屏视觉截图" || len(restoredTodo.Attachments) != 2 {
		t.Fatalf("expected ⌘Z to losslessly restore Todo and both attachments, got %+v err=%v", restoredTodo, err)
	}
	restoredManagedBytes, mErr := os.ReadFile(managedImgDiskPath)
	if mErr != nil || !bytes.Equal(restoredManagedBytes, screenshotPNGBytes) {
		t.Fatalf("expected managed screenshot bytes 100%% restored after ⌘Z, err=%v", mErr)
	}
	restoredExternalBytes, eErr := os.ReadFile(hashSpaceFilePath)
	if eErr != nil || !bytes.Equal(restoredExternalBytes, hashSpaceOrigBytes) {
		t.Fatalf("expected external file bytes 100%% intact after ⌘Z, err=%v", eErr)
	}

	// -------------------------------------------------------------------------
	// Step 4: Paste space-free Douyin share copy + note -> one-Enter into Favorites
	// -> assert newly added item IsDusty == false (zero "已放 0 天" false badge) & 8-day unread item IsDusty == true
	// -------------------------------------------------------------------------
	stack1.uiApp.focusSuperInput()
	tester1.Frame()

	noSpaceDouyin := "8.62复制打开抖音，看看【零延迟纯原生桌面启动器交互实战】https://v.douyin.com/iRNBho6u/长按复制此条消息"
	tester1.SetClipboard(noSpaceDouyin)
	tester1.Key(ui.Cmd, ui.KeyV)
	tester1.Frame()

	if len(stack1.uiApp.chips.Peek()) != 1 ||
		stack1.uiApp.chips.Peek()[0].Kind != ChipKindURL ||
		stack1.uiApp.chips.Peek()[0].Platform != netutil.PlatformDouyin {
		t.Fatalf("expected space-free Douyin share copy converted into Douyin URL chip, got %+v", stack1.uiApp.chips.Peek())
	}

	tester1.Type("周末复盘交互细节")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	waitForCondition(t, tester1, 3*time.Second, "async Douyin favorite persisted and rendered", func() bool {
		res, lErr := stack1.favSvc.List(favorites.ListFilter{Status: favorites.StatusUnread})
		return lErr == nil && len(res.Items) == 2
	})

	favRes1, err := stack1.favSvc.List(favorites.ListFilter{Status: favorites.StatusUnread})
	if err != nil || len(favRes1.Items) != 2 {
		t.Fatalf("expected 2 unread favorites, got %+v err=%v", favRes1, err)
	}

	var freshDouyin *favorites.Item
	var dustyZhihu *favorites.Item
	for i := range favRes1.Items {
		it := &favRes1.Items[i]
		if it.Platform == netutil.PlatformDouyin {
			freshDouyin = it
		} else if it.Platform == netutil.PlatformZhihu {
			dustyZhihu = it
		}
	}
	if freshDouyin == nil || freshDouyin.Note != "周末复盘交互细节" {
		t.Fatalf("missing newly saved Douyin favorite with note, items=%+v", favRes1.Items)
	}
	if freshDouyin.IsDusty || freshDouyin.DaysIdle != 0 {
		t.Fatalf("newly added favorite must have IsDusty=false & DaysIdle=0, got IsDusty=%v DaysIdle=%d",
			freshDouyin.IsDusty, freshDouyin.DaysIdle)
	}
	if tester1.HasText("已放 0 天") {
		t.Fatalf("UI rendered false dusty indicator '已放 0 天' for freshly added favorite! texts=%v", tester1.Texts())
	}
	if dustyZhihu == nil || !dustyZhihu.IsDusty || dustyZhihu.DaysIdle != 8 {
		t.Fatalf("expected 8-day unread Zhihu item to have IsDusty=true & DaysIdle=8, got %+v", dustyZhihu)
	}
	if !tester1.HasText("已放 8 天") {
		t.Fatalf("expected UI to display '已放 8 天' dusty badge for 8-day unread item, texts=%v", tester1.Texts())
	}

	// -------------------------------------------------------------------------
	// Step 5: Type "@notes" -> quick-notes -> assert NO residual "s" in draft
	// -> type note -> open EditorFloatingView & edit -> assert real-time sync to main panel
	// -> verify Backspace / ⌘Z / ⌘⌫ inside running plugin NEVER kicks to Home or mutates host Todos
	// -------------------------------------------------------------------------
	stack1.uiApp.focusSuperInput()
	tester1.Frame()
	tester1.Type("@notes")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	if stack1.uiApp.runningPluginID.Peek() != "quick-notes" {
		t.Fatalf("expected runningPluginID == quick-notes after @notes + Enter, got %q", stack1.uiApp.runningPluginID.Peek())
	}
	if gotDraft := stack1.uiApp.pluginEditorText.Peek(); gotDraft != "" {
		t.Fatalf("entering quick-notes via @notes left residual characters in editor: %q (want empty)", gotDraft)
	}

	tester1.Type("周四产品评审纪要")
	tester1.Frame()
	if got := stack1.uiApp.pluginEditorText.Peek(); got != "周四产品评审纪要" {
		t.Fatalf("expected main quick-notes editor text updated, got %q", got)
	}

	if err := tester1.Click("悬浮置顶"); err != nil {
		t.Fatalf("click 悬浮置顶 in quick-notes: %v", err)
	}
	tester1.Frame()

	floatDrv1 := stack1.uiApp.FloatingDriver()
	if !floatDrv1.IsOpen("quick-notes-float") {
		t.Fatal("expected quick-notes-float open in NativeFloatingDriver")
	}

	noteFloatTester := ui.NewTester(floatDrv1.EditorFloatingView("quick-notes-float"), EditorFloatDefaultWidth, EditorFloatDefaultHeight)
	noteFloatTester.Frame()

	// Modify text from inside the floating note window and verify main panel syncs immediately.
	finalSyncedNote := "周四产品评审纪要\n1. 官网改版 v1.0 定稿归档\n2. 双窗实时同步持久化校验X"
	floatDrv1.windows["quick-notes-float"].textSig.Set(finalSyncedNote[:len(finalSyncedNote)-1])
	_, _ = stack1.pluginSvc.DispatchFloatingInput("quick-notes-float", finalSyncedNote[:len(finalSyncedNote)-1])
	noteFloatTester.Frame()
	tester1.Frame()

	noteFloatTester.Type("X")
	noteFloatTester.Frame()
	tester1.Frame()

	if gotMain := stack1.uiApp.pluginEditorText.Peek(); !strings.Contains(gotMain, "双窗实时同步持久化校验") {
		t.Fatalf("expected floating editor mutation synced to main panel editor in real time, got %q", gotMain)
	}

	// Press Backspace, ⌘Z, and ⌘⌫ while quick-notes is running -> must NEVER exit plugin or touch host Todo!
	tester1.Key(0, ui.KeyBackspace)
	tester1.Key(ui.Cmd, ui.KeyZ)
	tester1.Key(ui.Cmd, ui.KeyBackspace)
	tester1.Frame()

	if stack1.uiApp.runningPluginID.Peek() != "quick-notes" {
		t.Fatal("Backspace / ⌘Z inside running quick-notes plugin unexpectedly kicked user back to Home!")
	}
	if checkTodos, _ := stack1.todoSvc.List(todo.StatusTodo, ""); len(checkTodos.Items) != 1 || checkTodos.Items[0].ID != createdTodoID {
		t.Fatalf("host Todo list was unexpectedly mutated while plugin was active: %+v", checkTodos.Items)
	}

	// Lock deterministic final synced note text via floating input before exiting plugin.
	wantPersistedNote := "周四产品评审纪要：双窗实时同步最终定稿版"
	if _, err := stack1.pluginSvc.DispatchFloatingInput("quick-notes-float", wantPersistedNote); err != nil {
		t.Fatalf("DispatchFloatingInput final text: %v", err)
	}
	noteFloatTester.Frame()
	tester1.Frame()
	if stack1.uiApp.pluginEditorText.Peek() != wantPersistedNote {
		t.Fatalf("main editor text = %q, want %q", stack1.uiApp.pluginEditorText.Peek(), wantPersistedNote)
	}

	noteFloatTester.Close()
	tester1.Key(0, ui.KeyEscape) // exit quick-notes back to host
	tester1.Frame()
	if stack1.uiApp.runningPluginID.Peek() != "" {
		t.Fatalf("expected Esc to exit quick-notes, got runningPluginID=%q", stack1.uiApp.runningPluginID.Peek())
	}

	// -------------------------------------------------------------------------
	// Step 6: Type "@bz" -> bili-music -> search & write tracks to persisted queue
	// -> headless render MusicFloatingView (collapsed & expanded) -> close floating window asserts Playing == false
	// -------------------------------------------------------------------------
	stack1.uiApp.focusSuperInput()
	tester1.Frame()
	tester1.Type("@bz")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)
	tester1.Frame()

	if stack1.uiApp.runningPluginID.Peek() != "bili-music" {
		t.Fatalf("expected runningPluginID == bili-music after @bz + Enter, got %q", stack1.uiApp.runningPluginID.Peek())
	}

	tester1.Type("晴天")
	tester1.Frame()
	tester1.Key(0, ui.KeyEnter)

	waitForCondition(t, tester1, 3*time.Second, "bili-music WBI search results rendered", func() bool {
		pv := stack1.uiApp.activePluginView.Peek()
		return pv.PluginID == "bili-music" && len(pv.Items) >= 2
	})

	// Dispatch "play" on track 1 (persists queue to dbStorage + starts playback + opens mini floating window)
	// and "queue" on track 2 (appends 2nd track to persisted queue).
	stack1.uiApp.dispatchPluginAction("bili-music", "play", "BV1xx411c7mD")
	stack1.uiApp.dispatchPluginAction("bili-music", "queue", "BV1yy411c7mE")
	tester1.Frame()

	msPhase1 := stack1.pluginSvc.MusicGetState()
	if len(msPhase1.Queue) != 2 {
		t.Fatalf("expected 2 tracks in bili-music queue, got %+v", msPhase1)
	}
	for _, tr := range msPhase1.Queue {
		if !strings.HasPrefix(tr.AudioURL, mediaBase1+"/bili/audio?") || !strings.HasPrefix(tr.CoverURL, mediaBase1+"/bili/cover?") {
			t.Fatalf("expected Phase 1 track URLs bound to mediaBase1 (%s), got audio=%q cover=%q",
				mediaBase1, tr.AudioURL, tr.CoverURL)
		}
	}
	if !floatDrv1.IsOpen("bili-music-mini") {
		t.Fatal("expected bili-music-mini opened when playing track")
	}

	// Headless render MusicFloatingView in collapsed (360x148) and expanded (360x332) states.
	musicFloatTester := ui.NewTester(floatDrv1.MusicFloatingView("bili-music-mini"), MusicFloatWidth, MusicFloatCollapsedHeight)
	musicFloatTester.Frame()

	if !musicFloatTester.HasText("晴天 Live 现场版") || !musicFloatTester.HasText("队列 2") {
		t.Fatalf("expected collapsed MusicFloatingView to display active track & queue count, texts=%v", musicFloatTester.Texts())
	}
	if imgCollapsed := musicFloatTester.Image(); imgCollapsed == nil || imgCollapsed.Bounds().Dx() != MusicFloatWidth {
		t.Fatal("expected valid rendered RGBA frame for collapsed MusicFloatingView")
	}

	// Expand queue view to 360x332.
	if err := musicFloatTester.Click("队列 2"); err != nil {
		t.Fatalf("click 队列 2 to expand MusicFloatingView: %v", err)
	}
	musicFloatTester.Resize(MusicFloatWidth, MusicFloatExpandedHeight)
	musicFloatTester.Frame()

	if !musicFloatTester.HasText("夜曲 纯享录音室版") {
		t.Fatalf("expected expanded MusicFloatingView to show 2nd queued track, texts=%v", musicFloatTester.Texts())
	}
	if imgExpanded := musicFloatTester.Image(); imgExpanded == nil || imgExpanded.Bounds().Dy() != MusicFloatExpandedHeight {
		t.Fatal("expected valid rendered RGBA frame for expanded MusicFloatingView")
	}

	// Click "×" to close floating music player -> assert Playing == false immediately!
	if err := musicFloatTester.Click("×"); err != nil {
		t.Fatalf("click × on MusicFloatingView: %v", err)
	}
	musicFloatTester.Frame()
	tester1.Frame()

	if floatDrv1.IsOpen("bili-music-mini") {
		t.Fatal("expected bili-music-mini closed after clicking ×")
	}
	if msStopped := stack1.pluginSvc.MusicGetState(); msStopped.Playing {
		t.Fatalf("expected MusicGetState().Playing == false after closing mini music floating window, got %+v", msStopped)
	}

	assertReactiveHygiene(t, musicFloatTester)
	assertReactiveHygiene(t, tester1)
	musicFloatTester.Close()
	tester1.Close()
	tester1 = nil

	// =========================================================================
	// PHASE 2: Complete Shutdown & Cold Restart on New Random Loopback Port
	// =========================================================================
	stack1.shutdownInMainOrder(t)

	stack2 := bootE2ERuntimeStack(
		t,
		dataDir,
		nil,  // no default roots passed: must load persisted roots + CRC32C snapshot from dataDir!
		true, // SkipAutoScan: true (strictly verifies instant CRC32C snapshot cold recovery without disk walk!)
		mediaAddr1,
		appsProv,
		clip,
		clock,
		mockBiliClient,
		nil,
	)
	defer stack2.shutdownInMainOrder(t)

	mediaAddr2 := stack2.mediaSrv.Addr()
	mediaBase2 := stack2.mediaSrv.BaseURL()
	if mediaAddr2 == mediaAddr1 || mediaBase2 == mediaBase1 {
		t.Fatalf("expected brand-new media.Server port on cold restart: old=%s new=%s", mediaBase1, mediaBase2)
	}

	tester2 := ui.NewTester(stack2.uiApp.MainView, 780, 580)
	defer tester2.Close()
	tester2.Frame()

	// 1. Verify CRC32C File Index Snapshot instant recovery (with SkipAutoScan: true, zero disk scan!).
	for _, kw := range []string{"财务决算报告.pdf", "#2026 Q4", ".env", "Makefile", "架构拓扑图.png"} {
		sr := stack2.filesSvc.Search(filesearch.SearchOptions{Query: kw, Limit: 10})
		if len(sr.Items) == 0 {
			t.Fatalf("cold restart CRC32C snapshot failed to recover indexed file %q", kw)
		}
	}

	// 2. Verify Alfred prefix latch "wx" -> 微信 remains #1 after cold restart.
	wxRestartEntries := stack2.uiApp.buildHomeEntries("wx")
	if len(wxRestartEntries) == 0 || wxRestartEntries[0].title != "微信" || wxRestartEntries[0].badgeText != "★ 常选" {
		t.Fatalf("cold restart failed to preserve 'wx' latched #1 app 微信: %+v", wxRestartEntries)
	}

	// 3. Verify Department Vault project & v1.0 / v1.1 versions retain "1.0" active selection.
	docsRestart, err := stack2.vaultSvc.ListDocs(websiteProjID, "")
	if err != nil || len(docsRestart) != 1 || len(docsRestart[0].Versions) != 2 || docsRestart[0].ActiveVersionLabel != "1.0" {
		t.Fatalf("cold restart failed to preserve Vault v1.0/v1.1 active version selection: %+v err=%v", docsRestart, err)
	}

	// 4. Verify Todo & managed screenshot PreviewURL refreshed to new media.Server port and decodes cleanly.
	restoredTodo2, err := stack2.todoSvc.Get(createdTodoID)
	if err != nil || len(restoredTodo2.Attachments) != 2 {
		t.Fatalf("cold restart failed to load Todo attachments: %+v err=%v", restoredTodo2, err)
	}
	var refreshedImgAtt *todo.Attachment
	for i := range restoredTodo2.Attachments {
		att := &restoredTodo2.Attachments[i]
		if att.Missing {
			t.Fatalf("attachment %+v unexpectedly marked missing after cold restart", *att)
		}
		if att.Kind == todo.KindImage {
			refreshedImgAtt = att
		}
	}
	if refreshedImgAtt == nil {
		t.Fatal("missing image attachment after cold restart")
	}
	if !strings.HasPrefix(refreshedImgAtt.PreviewURL, mediaBase2+"/") || strings.Contains(refreshedImgAtt.PreviewURL, mediaAddr1) {
		t.Fatalf("Todo screenshot PreviewURL not refreshed to new media.Server! got=%q oldAddr=%s newBase=%s",
			refreshedImgAtt.PreviewURL, mediaAddr1, mediaBase2)
	}

	// Render TabTodo and open Lightbox on stack2 to verify real decoding via new mediaSrv2!
	stack2.uiApp.switchTab(TabTodo)
	tester2.Frame()
	stack2.uiApp.openLightbox(*refreshedImgAtt)
	waitForCondition(t, tester2, 3*time.Second, "cold-restarted screenshot decoded into imageLoader LRU", func() bool {
		return stack2.uiApp.imgLoader.getCached(refreshedImgAtt.PreviewURL) != nil
	})
	stack2.uiApp.closeLightbox()
	tester2.Frame()

	// 5. Verify Favorites note & dusty state preserved after cold restart.
	favRes2, err := stack2.favSvc.List(favorites.ListFilter{Status: favorites.StatusUnread})
	if err != nil || len(favRes2.Items) != 2 {
		t.Fatalf("cold restart failed to preserve 2 unread favorites: %+v err=%v", favRes2, err)
	}
	foundDouyinNote := false
	for _, it := range favRes2.Items {
		if it.Platform == netutil.PlatformDouyin && it.Note == "周末复盘交互细节" && !it.IsDusty {
			foundDouyinNote = true
		}
	}
	if !foundDouyinNote {
		t.Fatalf("cold restart lost Douyin favorite note or corrupted IsDusty: %+v", favRes2.Items)
	}

	// 6. Verify quick-notes latest dual-window synced text preserved after cold restart.
	stack2.uiApp.switchTab(TabApps)
	stack2.uiApp.focusSuperInput()
	tester2.Frame()
	tester2.Type("@notes")
	tester2.Frame()
	tester2.Key(0, ui.KeyEnter)
	tester2.Frame()

	if gotNote2 := stack2.uiApp.pluginEditorText.Peek(); gotNote2 != wantPersistedNote {
		t.Fatalf("cold restart quick-notes draft = %q, want %q", gotNote2, wantPersistedNote)
	}
	tester2.Key(0, ui.KeyEscape)
	tester2.Frame()

	// 7. Verify bili-music re-entry restores persisted queue hydrated with NEW media.Server port & NEW 32B token!
	tester2.Type("@bz")
	tester2.Frame()
	tester2.Key(0, ui.KeyEnter)
	tester2.Frame()

	msRestart := stack2.pluginSvc.MusicGetState()
	if len(msRestart.Queue) != 2 || msRestart.Queue[0].BVID != "BV1xx411c7mD" || msRestart.Queue[1].BVID != "BV1yy411c7mE" {
		t.Fatalf("cold restart bili-music failed to restore 2-track queue: %+v", msRestart)
	}

	loopClient := netutil.NewLoopbackTestClient(5 * time.Second)
	for idx, tr := range msRestart.Queue {
		if strings.Contains(tr.AudioURL, mediaAddr1) || strings.Contains(tr.CoverURL, mediaAddr1) {
			t.Fatalf("stale dead port %s leaked into restored track[%d]: audio=%q cover=%q",
				mediaAddr1, idx, tr.AudioURL, tr.CoverURL)
		}
		if !strings.HasPrefix(tr.AudioURL, mediaBase2+"/bili/audio?") || !strings.HasPrefix(tr.CoverURL, mediaBase2+"/bili/cover?") {
			t.Fatalf("restored track[%d] URLs not hydrated to new mediaBase2 (%s): audio=%q cover=%q",
				idx, mediaBase2, tr.AudioURL, tr.CoverURL)
		}

		// Perform real loopback HTTP GET against new CoverURL to prove the new 32B token passes mediaSrv2 auth!
		resp, reqErr := loopClient.Get(tr.CoverURL)
		if reqErr != nil {
			t.Fatalf("GET refreshed CoverURL %q failed: %v", tr.CoverURL, reqErr)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(bodyBytes, biliCoverPNG) {
			t.Fatalf("refreshed CoverURL %q returned status=%d len=%d, want 200 & valid PNG",
				tr.CoverURL, resp.StatusCode, len(bodyBytes))
		}
	}

	assertReactiveHygiene(t, tester2)
}

func collectAllVisibleStrings(tester *ui.Tester) []string {
	var out []string
	out = append(out, tester.Texts()...)
	for _, info := range tester.AccessAll() {
		if info.Name != "" {
			out = append(out, info.Name)
		}
		if info.Value != "" {
			out = append(out, info.Value)
		}
		if info.Description != "" {
			out = append(out, info.Description)
		}
		if info.Placeholder != "" {
			out = append(out, info.Placeholder)
		}
	}
	return out
}

func assertNoAppleSymbolLeak(t *testing.T, platformName, viewportDesc, screenDesc string, samples []string) {
	t.Helper()
	forbidden := []string{"⌘", "⌥", "访达"}
	for _, txt := range samples {
		for _, bad := range forbidden {
			if strings.Contains(txt, bad) {
				t.Fatalf("[%s %s %s] detected forbidden macOS symbol/term %q inside rendered UI text %q",
					platformName, viewportDesc, screenDesc, bad, txt)
			}
		}
	}
}

func TestE2ECrossPlatformLabelsAndMonkeyChaos(t *testing.T) {
	restoreOpen := osopen.SetRunner(func(_ osopen.CommandSpec) error {
		return nil
	})
	defer restoreOpen()

	// -------------------------------------------------------------------------
	// Part A: Host Real Smoke Probes (macOS /Applications bundle scan & Proxy env subset clean probe)
	// -------------------------------------------------------------------------
	if runtime.GOOS == "darwin" {
		probedCount := 0
		for _, sysDir := range []string{"/Applications", "/System/Applications"} {
			entries, err := os.ReadDir(sysDir)
			if err != nil {
				continue
			}
			for _, de := range entries {
				if !strings.HasSuffix(strings.ToLower(de.Name()), ".app") {
					continue
				}
				fullPath := filepath.Join(sysDir, de.Name())
				dispName, _ := apps.ResolveLocalizedAppName(apps.InstalledApp{
					ID:   de.Name(),
					Name: strings.TrimSuffix(de.Name(), ".app"),
					Path: fullPath,
				})
				if strings.TrimSpace(dispName) == "" {
					t.Fatalf("ResolveLocalizedAppName(%s) returned empty displayName", fullPath)
				}
				probedCount++
				if probedCount >= 12 {
					break
				}
			}
			if probedCount >= 12 {
				break
			}
		}
	}

	t.Run("OverseasProxyCleanEnvSubsetSmoke", func(t *testing.T) {
		for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
			t.Setenv(k, "")
		}
		t.Setenv("NO_PROXY", "localhost,127.0.0.1")

		cnReq, err := http.NewRequest(http.MethodGet, "https://api.bilibili.com/x/web-interface/nav", nil)
		if err != nil {
			t.Fatalf("new cn request: %v", err)
		}
		cnProxy, err := netutil.ResolveOverseasProxy(cnReq)
		if err != nil || cnProxy != nil {
			t.Fatalf("domestic request must bypass proxy (nil, nil), got proxy=%v err=%v", cnProxy, err)
		}

		overseasReq, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/1518830942/latch/releases/latest", nil)
		if err != nil {
			t.Fatalf("new overseas request: %v", err)
		}
		if _, err := netutil.ResolveOverseasProxy(overseasReq); err != nil {
			t.Fatalf("ResolveOverseasProxy overseas smoke returned unexpected error: %v", err)
		}
	})

	// -------------------------------------------------------------------------
	// Part B: 3-OS (windows / linux / darwin) × Dual Viewport (780x580 & 390x720)
	// across ALL 7 modules & Action Panels with strict anti-leakage audit
	// -------------------------------------------------------------------------
	h := newTestHarness(t)

	// Seed rich data across all 7 modules so every row keycap & action item (including RevealInFolderLabel) renders.
	projDir := filepath.Join(h.tmpDir, "vault", "研发部", "桌面底座")
	proj, err := h.vaultSvc.AddProject("研发部", "桌面底座", projDir)
	if err != nil {
		t.Fatalf("AddProject: %v", err)
	}
	specFile := filepath.Join(h.tmpDir, "架构规范.pdf")
	_ = os.WriteFile(specFile, []byte("%PDF-1.4 spec"), 0o644)
	if _, err := h.vaultSvc.FileIn(vault.FileInRequest{
		ProjectID:  proj.ID,
		SourcePath: specFile,
		Note:       "正式版",
	}); err != nil {
		t.Fatalf("Vault.FileIn: %v", err)
	}

	td1, err := h.todoSvc.Add("完成三平台快捷键巡检", "验证 Windows/Linux/macOS 键帽自适应", "manual", "")
	if err != nil {
		t.Fatalf("Todo.Add 1: %v", err)
	}
	_, _ = h.todoSvc.AttachImageBytes(td1.ID, "巡检截图.png", h.samplePNG)
	_, _ = h.todoSvc.Add("核对窄屏状态岛防碰撞", "390x720 视口检查", "manual", "")

	_, _, _ = h.favSvc.AddFromText("https://zhuanlan.zhihu.com/p/99887766", "跨平台设计指南", true)
	_, _, _ = h.favSvc.AddFromText("https://www.xiaohongshu.com/explore/66554433", "极简桌面美学", true)
	h.app.RequestRefreshAll()

	allTabs := []string{
		TabApps,
		TabFiles,
		TabVault,
		TabTodo,
		TabFavorites,
		TabPlugins,
		TabSettings,
	}
	viewports := []struct {
		name string
		w, h float32
	}{
		{"wide_780x580", 780, 580},
		{"narrow_390x720", 390, 720},
	}

	for _, plat := range []string{"windows", "linux", "darwin"} {
		func(targetOS string) {
			restore := SetPlatformOverride(targetOS)
			defer restore()

			sawCtrl := false
			sawRevealLabel := false
			wantRevealSubstr := "访达"
			switch targetOS {
			case "windows":
				wantRevealSubstr = "资源管理器"
			case "linux":
				wantRevealSubstr = "文件管理器"
			}

			for _, vp := range viewports {
				tester := ui.NewTester(h.app.MainView, vp.w, vp.h)
				h.app.resetDirectlyToHome()
				tester.Frame()

				for _, tabID := range allTabs {
					h.app.closeActionPanel()
					h.app.switchTab(tabID)
					tester.Frame()

					visible := collectAllVisibleStrings(tester)
					if targetOS == "windows" || targetOS == "linux" {
						assertNoAppleSymbolLeak(t, targetOS, vp.name, "tab:"+tabID, visible)
					}
					for _, s := range visible {
						if strings.Contains(s, "Ctrl+") {
							sawCtrl = true
						}
					}

					// Open Action Panel on all list-bearing tabs (Apps, Files, Vault, Todo, Favorites, Plugins).
					if tabID != TabSettings {
						h.app.openActionPanelForCurrentSelection()
						tester.Frame()
						if !h.app.actionPanelOpen.Peek() {
							tester.Close()
							t.Fatalf("[%s %s] expected Action Panel to open on tab %s", targetOS, vp.name, tabID)
						}

						panelStrings := collectAllVisibleStrings(tester)
						if targetOS == "windows" || targetOS == "linux" {
							assertNoAppleSymbolLeak(t, targetOS, vp.name, "action_panel:"+tabID, panelStrings)
						}
						for _, s := range panelStrings {
							if strings.Contains(s, "Ctrl+") {
								sawCtrl = true
							}
							if strings.Contains(s, wantRevealSubstr) {
								sawRevealLabel = true
							}
						}

						h.app.closeActionPanel()
						tester.Frame()
					}
				}

				assertReactiveHygiene(t, tester)
				tester.Close()
			}

			if (targetOS == "windows" || targetOS == "linux") && !sawCtrl {
				t.Fatalf("[%s] expected 'Ctrl+' modifier labels to appear in UI, but none found", targetOS)
			}
			if !sawRevealLabel {
				t.Fatalf("[%s] expected localized file manager label containing %q in Action Panel, but none found",
					targetOS, wantRevealSubstr)
			}
		}(plat)
	}

	// -------------------------------------------------------------------------
	// Part C: 200-Step Deterministic Monkey Chaos Stress Test
	// (Random arrow keys, Tab, ⌘K, Esc, CN/EN typing, file drops, Backspace, ⌘Z, clicks & Resize)
	// -------------------------------------------------------------------------
	restoreDarwin := SetPlatformOverride("darwin")
	defer restoreDarwin()

	chaosDropFileA := filepath.Join(h.tmpDir, "猴子压测文档A.pdf")
	chaosDropFileB := filepath.Join(h.tmpDir, "猴子压测脚本 #B.sh")
	_ = os.WriteFile(chaosDropFileA, []byte("%PDF-1.4 chaos"), 0o644)
	_ = os.WriteFile(chaosDropFileB, []byte("#!/bin/sh\necho ok\n"), 0o644)

	monkeyTester := ui.NewTester(h.app.MainView, 780, 580)
	defer monkeyTester.Close()
	monkeyTester.Frame()

	rng := rand.New(rand.NewPCG(20261220, 9901))
	sampleInputs := []string{
		"/wj", "、gd", "/db", "/sc", "/cj", "/sz", "/yy",
		"@notes", "@bz", "@桌面底座",
		"微信", "预算", "决算 #2026", "https://v.douyin.com/iRNBho6u/",
		"随手记一条待办事项", "abcXYZ123",
	}
	curW, curH := float32(780), float32(580)

	for step := 0; step < 200; step++ {
		switch rng.IntN(13) {
		case 0:
			monkeyTester.Key(0, ui.KeyDown)
		case 1:
			monkeyTester.Key(0, ui.KeyUp)
		case 2:
			monkeyTester.Key(0, ui.KeyTab)
		case 3:
			monkeyTester.Key(ui.Cmd, ui.KeyK)
		case 4:
			monkeyTester.Key(0, ui.KeyEscape)
		case 5:
			monkeyTester.Key(0, ui.KeyEnter)
		case 6:
			monkeyTester.Type(sampleInputs[rng.IntN(len(sampleInputs))])
		case 7:
			if rng.IntN(2) == 0 {
				h.app.HandleFileDrop([]string{chaosDropFileA})
			} else {
				h.app.HandleFileDrop([]string{chaosDropFileA, chaosDropFileB})
			}
		case 8:
			monkeyTester.Key(0, ui.KeyBackspace)
		case 9:
			monkeyTester.Key(ui.Cmd, ui.KeyBackspace)
		case 10:
			monkeyTester.Key(ui.Cmd, ui.KeyZ)
		case 11:
			if curW > 500 {
				curW, curH = 390, 720
			} else {
				curW, curH = 780, 580
			}
			monkeyTester.Resize(curW, curH)
			monkeyTester.SetDark(rng.IntN(2) == 1)
		case 12:
			px := float32(16 + rng.IntN(int(curW)-32))
			py := float32(16 + rng.IntN(int(curH)-32))
			monkeyTester.ClickAt(ui.Point{X: px, Y: py})
		}
		monkeyTester.Frame()
	}

	// Reset cleanly to Home after 200 chaotic steps and verify UI remains responsive & hygienic.
	monkeyTester.Key(ui.Cmd, ui.KeyEscape)
	monkeyTester.Resize(780, 580)
	monkeyTester.Frame()

	finalImg := monkeyTester.Image()
	if finalImg == nil || finalImg.Bounds().Dx() <= 0 || finalImg.Bounds().Dy() <= 0 {
		t.Fatal("expected valid rendered frame after 200-step monkey chaos test")
	}
	assertReactiveHygiene(t, monkeyTester)
}

func saveTesterShot(t *testing.T, exportDir, filename string, tester *ui.Tester, wantW, wantH int) {
	t.Helper()
	tester.Frame()
	assertReactiveHygiene(t, tester)

	img := tester.Image()
	if img == nil {
		t.Fatalf("%s: tester.Image() returned nil", filename)
	}
	gotW := img.Bounds().Dx()
	gotH := img.Bounds().Dy()
	if gotW != wantW || gotH != wantH {
		t.Fatalf("%s: rendered bounds = %dx%d, want %dx%d", filename, gotW, gotH, wantW, wantH)
	}

	if strings.TrimSpace(exportDir) == "" {
		return
	}
	if err := os.MkdirAll(exportDir, 0o755); err != nil {
		t.Fatalf("mkdir exportDir %s: %v", exportDir, err)
	}
	outPath := filepath.Join(exportDir, filename)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode %s: %v", filename, err)
	}
	if err := os.WriteFile(outPath, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	t.Logf("exported screenshot: %s (%dx%d, %d bytes)", outPath, gotW, gotH, buf.Len())
}

func applyVisualTheme(app *App, tester *ui.Tester, dark bool) {
	if dark {
		app.themeMode.Set(settings.ThemeDark)
	} else {
		app.themeMode.Set(settings.ThemeLight)
	}
	tester.SetDark(dark)
	tester.Frame()
}

func TestE2EVisualGalleryScreenshots(t *testing.T) {
	exportDir := strings.TrimSpace(os.Getenv("LATCH_EXPORT_SHOTS_DIR"))

	restorePlatform := SetPlatformOverride("darwin")
	defer restorePlatform()

	restoreOpen := osopen.SetRunner(func(_ osopen.CommandSpec) error {
		return nil
	})
	defer restoreOpen()

	rootTmp := t.TempDir()
	dataDir := filepath.Join(rootTmp, "gallery-data")
	wsDir := filepath.Join(rootTmp, "工作区文档")
	_ = os.MkdirAll(filepath.Join(wsDir, "产品设计稿"), 0o755)

	sampleFiles := map[string][]byte{
		filepath.Join(wsDir, "2026年度财务决算报告.pdf"):     []byte("%PDF-1.4 financial report content"),
		filepath.Join(wsDir, "官网改版交互规范 #Q4.md"):      []byte("# 官网改版交互设计规范\n"),
		filepath.Join(wsDir, "核心搜索引擎架构.go"):          []byte("package engine\n"),
		filepath.Join(wsDir, "Makefile"):             []byte("build:\n\tgo build ./...\n"),
		filepath.Join(wsDir, ".env"):                 []byte("APP_MODE=release\n"),
		filepath.Join(wsDir, "产品设计稿", "首页主视觉海报.png"): makeRichGradientPNG(t, 80, 60, color.RGBA{R: 37, G: 99, B: 235, A: 255}, color.RGBA{R: 124, G: 58, B: 237, A: 255}),
	}
	for p, content := range sampleFiles {
		if err := os.WriteFile(p, content, 0o644); err != nil {
			t.Fatalf("write gallery file %s: %v", p, err)
		}
	}

	biliCover := makeRichGradientPNG(t, 72, 72, color.RGBA{R: 236, G: 72, B: 153, A: 255}, color.RGBA{R: 245, G: 158, B: 11, A: 255})
	todoThumbA := makeRichGradientPNG(t, 96, 64, color.RGBA{R: 16, G: 185, B: 129, A: 255}, color.RGBA{R: 14, G: 165, B: 233, A: 255})
	todoThumbB := makeRichGradientPNG(t, 96, 64, color.RGBA{R: 99, G: 102, B: 241, A: 255}, color.RGBA{R: 236, G: 72, B: 153, A: 255})
	silentWAV := makeSilentWAVBytes(t, 0.35)
	mockBiliClient := newMockBiliHTTPClient(t, biliCover, silentWAV)

	appsProv, wechatPath := buildSimulatedAppsProvider(t, filepath.Join(rootTmp, "Applications"))
	clip := &fakeClipboard{}
	clock := newE2EClock(time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC))

	upBackend := &staticUpdaterBackend{
		release: &updater.ReleaseInfo{
			Version: "1.2.0",
			Notes:   "• 新增极速 CRC32C 文件索引冷启动秒恢复\n• 优化深色主题白字主按钮对比度与迷你音乐悬浮窗队列体验",
			URL:     "https://github.com/1518830942/latch/releases/tag/v1.3.0",
			Install: func(context.Context, func(int64, int64)) error { return nil },
		},
	}

	stack := bootE2ERuntimeStack(
		t,
		dataDir,
		[]string{wsDir},
		false,
		"",
		appsProv,
		clip,
		clock,
		mockBiliClient,
		upBackend,
	)
	defer stack.shutdownInMainOrder(t)

	// Latch WeChat & record usage so Home apps look natural and ranked.
	_ = stack.appsSvc.Launch(wechatPath, "wx")
	_ = stack.appsSvc.Launch(wechatPath, "wx")
	_ = stack.appsSvc.Launch(wechatPath, "wx")

	// Seed 3 Department Vault projects & multi-version documents.
	p1, err := stack.vaultSvc.AddProject("产品部", "官网改版", filepath.Join(rootTmp, "vault", "产品部", "官网改版"))
	if err != nil {
		t.Fatalf("AddProject p1: %v", err)
	}
	p2, _ := stack.vaultSvc.AddProject("设计部", "品牌视觉", filepath.Join(rootTmp, "vault", "设计部", "品牌视觉"))
	_, _ = stack.vaultSvc.AddProject("研发部", "核心底座", filepath.Join(rootTmp, "vault", "研发部", "核心底座"))

	for _, ver := range []struct{ v, note string }{
		{"1.0", "初版交互框架"},
		{"1.1", "补充响应式窄屏规范"},
		{"1.2", "评审定稿签发版"},
	} {
		src := filepath.Join(rootTmp, "官网视觉规范_"+ver.v+".pdf")
		_ = os.WriteFile(src, []byte("%PDF-1.4 "+ver.v), 0o644)
		_, _ = stack.vaultSvc.FileIn(vault.FileInRequest{
			ProjectID:    p1.ID,
			SourcePath:   src,
			DocName:      "官网视觉规范",
			VersionLabel: ver.v,
			Note:         ver.note,
		})
	}
	for _, ver := range []struct{ v, note string }{
		{"1.0", "色彩体系初稿"},
		{"2.0", "2026 年度焕新版"},
	} {
		src := filepath.Join(rootTmp, "品牌色彩手册_"+ver.v+".pdf")
		_ = os.WriteFile(src, []byte("%PDF-1.4 "+ver.v), 0o644)
		_, _ = stack.vaultSvc.FileIn(vault.FileInRequest{
			ProjectID:    p2.ID,
			SourcePath:   src,
			DocName:      "品牌色彩手册",
			VersionLabel: ver.v,
			Note:         ver.note,
		})
	}

	// Seed Todo items with real decoded PNG thumbnails, file attachments & URL capsule.
	tdShot1, _ := stack.todoSvc.Add("走查深浅色双主题按钮对比度与圆角细节", "确保深色模式下主操作按钮白字清晰锐利", "clipboard", "")
	attImg1, _ := stack.todoSvc.AttachImageBytes(tdShot1.ID, "设置页对比度走查.png", todoThumbA)
	_, _ = stack.todoSvc.AttachPath(tdShot1.ID, filepath.Join(wsDir, "官网改版交互规范 #Q4.md"))

	tdShot2, _ := stack.todoSvc.Add("核对窄屏 390px 底部动态岛多状态源收敛", "音乐播放与操作回执并存时自动折叠为 +1", "clipboard", "")
	attImg2, _ := stack.todoSvc.AttachImageBytes(tdShot2.ID, "窄屏动态岛实测.png", todoThumbB)

	_, _ = stack.todoSvc.CreateTodoWithURL("整理周五发版更新日志与回归报告", "同步更新跨平台构建产物校验码", "url", "https://github.com/1518830942/latch", "GitHub 仓库主页", "https://github.com/1518830942/latch")

	// Seed Favorites across time so 12-day & 8-day unread items show restrained amber dusty dot, while today's item is clean!
	_, _, _ = stack.favSvc.AddFromText("https://zhuanlan.zhihu.com/p/68012345", "纯 Go 桌面应用零 WebView 架构演进思考", true)
	clock.Advance(4 * 24 * time.Hour)
	_, _, _ = stack.favSvc.AddFromText("https://www.xiaohongshu.com/explore/67458901", "高效率键盘流桌面工作台布置灵感", true)
	clock.Advance(8 * 24 * time.Hour) // Now initial item is 12 days idle, second item is 8 days idle (both >= 7d dusty!)
	_, _, _ = stack.favSvc.AddFromText("7.41复制打开抖音，看看【极简启动器一步回车收纳术】https://v.douyin.com/iRNBho6u/长按复制此条消息", "今日刚收藏 · 零积灰误报", true)

	// Install one sample external plugin so Plugin Center displays both 内置 & 外部 badges nicely.
	extDir := filepath.Join(rootTmp, "json-formatter-ext")
	_ = os.MkdirAll(extDir, 0o755)
	_ = os.WriteFile(filepath.Join(extDir, "plugin.json"), []byte(`{
		"id": "json-pretty",
		"name": "JSON 格式化工具",
		"version": "1.1.0",
		"description": "离线快速格式化、压缩与校验剪贴板 JSON 数据结构",
		"main": "main.js",
		"features": [{"code": "json", "explain": "格式化 JSON", "cmds": ["json", "fmt"]}]
	}`), 0o644)
	_ = os.WriteFile(filepath.Join(extDir, "main.js"), []byte(`utools.onPluginEnter(function(){ utools.render({title:"JSON 格式化工具"}); });`), 0o644)
	_, _ = stack.pluginSvc.InstallFromDir(extDir)

	// Pre-run updater check so Settings top card has PhaseAvailable ("发现新版本 v1.2.0" + "立即更新").
	if _, err := stack.updaterSvc.Check(context.Background()); err != nil {
		t.Fatalf("updaterSvc.Check: %v", err)
	}
	stack.uiApp.updateState.Set(stack.updaterSvc.State())
	stack.uiApp.RequestRefreshAll()

	tester := ui.NewTester(stack.uiApp.MainView, 750, 480)
	defer tester.Close()

	// Wait for file indexing & background app icons to load into memory cache.
	waitForCondition(t, tester, 5*time.Second, "gallery file index and app icons ready", func() bool {
		st := stack.filesSvc.GetStatus()
		if st.Indexing || st.TotalIndexed < 6 {
			return false
		}
		entries := stack.uiApp.buildHomeEntries("")
		if len(entries) == 0 || entries[0].iconURL == "" {
			return false
		}
		b, ok := stack.appsSvc.CachedIconBytesByURL(entries[0].iconURL)
		return ok && len(b) > 0
	})
	stack.uiApp.imgLoader.refreshMemoryIcons(stack.uiApp)
	tester.Frame()

	// Activate music playback state for the bottom Dynamic Status Island on Home (with real memory-cached cover URL).
	registeredMusicCoverURL := stack.mediaSrv.RegisterIcon("gallery-music-cover", biliCover)
	activeMusic := plugins.MusicState{
		Queue: []plugins.MusicTrack{
			{
				BVID:     "BV1xx411c7mD",
				CID:      8800101,
				Title:    "晴天 Live 现场版",
				Author:   "周杰伦 Official",
				Duration: "4:29",
				CoverURL: registeredMusicCoverURL,
			},
			{
				BVID:     "BV1yy411c7mE",
				CID:      8800102,
				Title:    "夜曲 纯享录音室版",
				Author:   "华语经典歌单",
				Duration: "3:46",
				CoverURL: registeredMusicCoverURL,
			},
			{
				BVID:     "BV1zz411c7mF",
				CID:      8800103,
				Title:    "稻香 不插电木吉他版",
				Author:   "独立音乐现场",
				Duration: "3:43",
				CoverURL: registeredMusicCoverURL,
			},
		},
		Index:       0,
		Playing:     true,
		PositionSec: 86,
		DurationSec: 269,
		Volume:      0.85,
	}
	stack.pluginSvc.MusicSync(activeMusic)
	stack.uiApp.handleMusicStateChanged(activeMusic)
	// Clear update badge temporarily on shots 01..14 so Home dynamic island cleanly spotlights the active music pill.
	idleUpState := updater.State{Phase: updater.PhaseIdle, CurrentVersion: "1.0.0"}
	availUpState := stack.updaterSvc.State()
	stack.uiApp.updateState.Set(idleUpState)
	tester.Frame()

	// 01. 750x480 Light Home Apps + Bottom Music Dynamic Island
	applyVisualTheme(stack.uiApp, tester, false)
	saveTesterShot(t, exportDir, "01_home_apps_light.png", tester, 750, 480)

	// 02. 750x480 Dark Home Apps
	applyVisualTheme(stack.uiApp, tester, true)
	saveTesterShot(t, exportDir, "02_home_apps_dark.png", tester, 750, 480)

	// 03. 750x480 Light "/" Slash Menu
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.query.Set("/")
	stack.uiApp.overlaySelectedIdx.Set(1)
	saveTesterShot(t, exportDir, "03_slash_menu_light.png", tester, 750, 480)

	// 04. 750x480 Dark "@" Plugin & Project Overlay
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.query.Set("@")
	stack.uiApp.overlaySelectedIdx.Set(0)
	saveTesterShot(t, exportDir, "04_at_menu_dark.png", tester, 750, 480)

	// 05. 750x480 Light File Context Capsule + One-Enter SmartIntents + Purple Receipt Pill
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.query.Set("")
	dropCandidate := filepath.Join(rootTmp, "官网视觉规范.pdf")
	_ = os.WriteFile(dropCandidate, []byte("%PDF-1.4 next revision"), 0o644)
	stack.uiApp.HandleFileDrop([]string{dropCandidate})
	tester.Frame()
	stack.uiApp.vaultProjectFilter.Set(p1.ID)
	stack.uiApp.showReceipt("已归档 财务决算报告 v1.1 至 产品部/官网改版")
	saveTesterShot(t, exportDir, "05_context_chips_intents_light.png", tester, 750, 480)

	// 06. 750x480 Light Two-Stage Backspace Red Armed Highlight
	tester.Key(0, ui.KeyBackspace)
	saveTesterShot(t, exportDir, "06_chip_backspace_armed_light.png", tester, 750, 480)

	// Clear context chips & receipt before standard module views.
	stack.uiApp.clearChipsAndQuery()
	stack.uiApp.vaultProjectFilter.Set("")
	stack.uiApp.receiptUntil.Set(time.Time{})

	// 07. 750x480 Dark ⌘K Unified Action Panel
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.switchTab(TabFiles)
	tester.Frame()
	stack.uiApp.openActionPanelForCurrentSelection()
	saveTesterShot(t, exportDir, "07_action_panel_dark.png", tester, 750, 480)
	stack.uiApp.closeActionPanel()

	// 08. 750x480 Light Instant File Search Results
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.switchTab(TabFiles)
	saveTesterShot(t, exportDir, "08_filesearch_light.png", tester, 750, 480)

	// 09. 750x480 Light Department Multi-Version Vault
	stack.uiApp.switchTab(TabVault)
	saveTesterShot(t, exportDir, "09_vault_versions_light.png", tester, 750, 480)

	// 10. 750x480 Light Universal Todo with Decoded Thumbnails & Attachments
	stack.uiApp.switchTab(TabTodo)
	waitForCondition(t, tester, 3*time.Second, "todo thumbnails decoded", func() bool {
		return stack.uiApp.imgLoader.getCached(attImg1.PreviewURL) != nil &&
			stack.uiApp.imgLoader.getCached(attImg2.PreviewURL) != nil
	})
	saveTesterShot(t, exportDir, "10_todo_thumbnails_light.png", tester, 750, 480)

	// 11. 750x480 Dark Multi-Platform Favorites with >= 7d Amber Dusty Dots
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.switchTab(TabFavorites)
	saveTesterShot(t, exportDir, "11_favorites_dusty_dark.png", tester, 750, 480)

	// 12. 750x480 Light Plugins Center
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.switchTab(TabPlugins)
	saveTesterShot(t, exportDir, "12_plugins_center_light.png", tester, 750, 480)

	// 13. 750x480 Dark Bilibili Music Plugin Search List
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.enterPlugin("bili-music", "bili-music", "周杰伦 Live")
	waitForCondition(t, tester, 6*time.Second, "bili-music search list & all 3 covers decoded", func() bool {
		pv := stack.uiApp.activePluginView.Peek()
		if len(pv.Items) < 3 {
			return false
		}
		for _, it := range pv.Items {
			if it.CoverURL == "" || stack.uiApp.imgLoader.getCached(it.CoverURL) == nil {
				return false
			}
		}
		return true
	})
	// Re-apply activeMusic so the top playback banner is vividly shown above the search results!
	stack.pluginSvc.MusicSync(activeMusic)
	stack.uiApp.handleMusicStateChanged(activeMusic)
	stack.uiApp.dispatchPluginSearch("bili-music", "周杰伦 Live")
	waitForCondition(t, tester, 3*time.Second, "bili-music refreshed with active banner", func() bool {
		pv := stack.uiApp.activePluginView.Peek()
		return pv.Banner != nil && len(pv.Items) >= 3
	})
	saveTesterShot(t, exportDir, "13_plugin_bili_music_dark.png", tester, 750, 480)
	stack.uiApp.exitRunningPlugin()

	// 14. 750x480 Light Quick Notes Plugin Editor
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.enterPlugin("quick-notes", "quick-notes", "")
	noteSample := "周五产品研发同步要点\n\n1. 极速文件搜索已完成 CRC32C 快照冷启动毫秒级恢复；\n2. 部门项目归档支持平铺多版本一键切换选用版；\n3. 置顶便签悬浮小窗与主面板编辑框双向实时同步。"
	stack.uiApp.pluginEditorText.Set(noteSample)
	stack.uiApp.dispatchPluginEditorInput("quick-notes", noteSample)
	stack.uiApp.dispatchPluginAction("quick-notes", "open-float", "")
	saveTesterShot(t, exportDir, "14_plugin_quick_notes_light.png", tester, 750, 480)
	stack.uiApp.exitRunningPlugin()

	// 15. 750x480 Dark Settings with Pinned Top Update Card & Crisp White-Text Primary Buttons
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.updateState.Set(availUpState)
	stack.uiApp.switchTab(TabSettings)
	saveTesterShot(t, exportDir, "15_settings_update_dark.png", tester, 750, 480)

	// 16. 390x720 macOS Narrow Light (verify bottom status island convergence & zero collision)
	tester.Resize(390, 720)
	applyVisualTheme(stack.uiApp, tester, false)
	stack.uiApp.switchTab(TabApps)
	stack.uiApp.showReceipt("已完成归档 v1.2")
	saveTesterShot(t, exportDir, "16_narrow_macos_light.png", tester, 390, 720)

	// 17. 390x720 macOS Narrow Dark
	applyVisualTheme(stack.uiApp, tester, true)
	stack.uiApp.switchTab(TabTodo)
	saveTesterShot(t, exportDir, "17_narrow_macos_dark.png", tester, 390, 720)

	// 18. 750x480 Windows Light ("Ctrl+" widened 52px keycaps & "在资源管理器中显示" Action Panel)
	func() {
		restoreWin := SetPlatformOverride("windows")
		defer restoreWin()

		winTester := ui.NewTester(stack.uiApp.MainView, 750, 480)
		defer winTester.Close()

		applyVisualTheme(stack.uiApp, winTester, false)
		stack.uiApp.receiptUntil.Set(time.Time{})
		stack.uiApp.switchTab(TabFiles)
		winTester.Frame()
		stack.uiApp.openActionPanelForCurrentSelection()
		winTester.Frame()

		assertNoAppleSymbolLeak(t, "windows", "750x480", "18_windows_ctrl_labels_light", collectAllVisibleStrings(winTester))
		if !winTester.HasText("在资源管理器中显示") {
			t.Fatalf("expected Windows Action Panel to display 在资源管理器中显示, texts=%v", winTester.Texts())
		}
		saveTesterShot(t, exportDir, "18_windows_ctrl_labels_light.png", winTester, 750, 480)
		stack.uiApp.closeActionPanel()
	}()

	// 19. 360x332 Dark Floating Bilibili Mini Music Player (Expanded Queue State)
	floatDrv := stack.uiApp.FloatingDriver()
	_ = floatDrv.OpenFloating(plugins.FloatingWindowSpec{
		ID:          "bili-music-mini",
		PluginID:    "bili-music",
		Kind:        "music",
		Title:       "B 站音乐 · 迷你悬浮窗",
		Width:       MusicFloatWidth,
		Height:      MusicFloatExpandedHeight,
		AlwaysOnTop: true,
	})
	// Use hydrated cover URL from plugin state so cover renders inside the floating mini player!
	hydratedMS := stack.pluginSvc.MusicGetState()
	if len(hydratedMS.Queue) >= 3 {
		hydratedMS.Playing = true
		hydratedMS.PositionSec = 86
		hydratedMS.DurationSec = 269
		stack.uiApp.handleMusicStateChanged(hydratedMS)
	}
	func() {
		musicFloatTester := ui.NewTester(floatDrv.MusicFloatingView("bili-music-mini"), MusicFloatWidth, MusicFloatExpandedHeight)
		defer musicFloatTester.Close()

		applyVisualTheme(stack.uiApp, musicFloatTester, true)
		if err := musicFloatTester.Click("队列 3"); err != nil {
			t.Fatalf("expand floating music queue: %v", err)
		}
		saveTesterShot(t, exportDir, "19_floating_music_expanded_dark.png", musicFloatTester, MusicFloatWidth, MusicFloatExpandedHeight)
	}()

	// 20. 340x224 Light Always-on-Top Floating Notes Window
	func() {
		notesFloatTester := ui.NewTester(floatDrv.EditorFloatingView("quick-notes-float"), EditorFloatDefaultWidth, EditorFloatDefaultHeight)
		defer notesFloatTester.Close()

		applyVisualTheme(stack.uiApp, notesFloatTester, false)
		saveTesterShot(t, exportDir, "20_floating_notes_light.png", notesFloatTester, EditorFloatDefaultWidth, EditorFloatDefaultHeight)
	}()
}
