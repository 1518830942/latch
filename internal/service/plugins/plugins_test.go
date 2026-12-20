package plugins

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/mybox/internal/media"
	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/store"
	"github.com/egoist/mygo/audio"
)

type recordedPluginTodo struct {
	pluginID    string
	title       string
	note        string
	attachments [][3]string
}

type mockPluginTodoBridge struct {
	mu    sync.Mutex
	items []recordedPluginTodo
}

func (m *mockPluginTodoBridge) CreateTodoFromPlugin(pluginID, title, note string, attachments [][3]string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = append(m.items, recordedPluginTodo{
		pluginID:    pluginID,
		title:       title,
		note:        note,
		attachments: attachments,
	})
	return fmt.Sprintf("ptodo_%d", len(m.items)), nil
}

type mockFloatingDriver struct {
	mu     sync.Mutex
	opened map[string]FloatingWindowSpec
	closed []string
	synced map[string]string
}

func newMockFloatingDriver() *mockFloatingDriver {
	return &mockFloatingDriver{
		opened: make(map[string]FloatingWindowSpec),
		synced: make(map[string]string),
	}
}

func (d *mockFloatingDriver) OpenFloating(spec FloatingWindowSpec) error {
	d.mu.Lock()
	d.opened[spec.ID] = spec
	d.mu.Unlock()
	return nil
}

func (d *mockFloatingDriver) CloseFloating(id string) error {
	d.mu.Lock()
	delete(d.opened, id)
	d.closed = append(d.closed, id)
	d.mu.Unlock()
	return nil
}

func (d *mockFloatingDriver) SyncFloatingText(id, text string) {
	d.mu.Lock()
	d.synced[id] = text
	d.mu.Unlock()
}

func (d *mockFloatingDriver) LastSynced(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.synced[id]
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func generateTestWAVBytes(t *testing.T, durationSec float64, _ float64) []byte {
	t.Helper()
	const sampleRate = 22050
	numSamples := int(float64(sampleRate) * durationSec)
	if numSamples < 2205 {
		numSamples = 2205
	}
	// Use zero-amplitude valid 16-bit PCM frames so real mygo/audio stream decoding,
	// timing, seeking, and OnEnd transitions run silently without disturbing speakers during tests.
	samples := make([]float32, numSamples)
	snd := audio.NewSound(sampleRate, 1, samples)
	var buf bytes.Buffer
	if err := snd.WriteWAV(&buf); err != nil {
		t.Fatalf("WriteWAV: %v", err)
	}
	return buf.Bytes()
}

func builtinPluginsRoot(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs("../../../builtin-plugins")
	if err != nil {
		t.Fatalf("resolve builtin-plugins: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p, "quick-notes", "plugin.json")); err != nil {
		t.Fatalf("builtin-plugins missing quick-notes: %v", err)
	}
	return p
}

func TestBuiltinDiscoveryPinyinSearchAndQuickNotesTwoWaySync(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mediaSrv, err := media.Start()
	if err != nil {
		t.Fatalf("media.Start: %v", err)
	}
	defer mediaSrv.Close(nil)

	todos := &mockPluginTodoBridge{}
	floatDrv := newMockFloatingDriver()

	svc, err := New(st, mediaSrv, Options{
		BuiltinDir:     builtinPluginsRoot(t),
		TodoBridge:     todos,
		FloatingDriver: floatDrv,
	})
	if err != nil {
		t.Fatalf("plugins.New: %v", err)
	}
	defer svc.Close()

	list := svc.ListPlugins()
	if len(list) != 2 {
		t.Fatalf("expected 2 builtin plugins, got %d", len(list))
	}

	// Command pinyin & alias search checks: "bz", "bq", "notes".
	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{query: "bz", wantID: "bili-music"},
		{query: "@bz", wantID: "bili-music"},
		{query: "tingge", wantID: "bili-music"},
		{query: "bq", wantID: "quick-notes"},
		{query: "notes", wantID: "quick-notes"},
		{query: "suji", wantID: "quick-notes"},
	} {
		hits := svc.SearchCommands(tc.query)
		if len(hits) == 0 || hits[0].PluginID != tc.wantID {
			t.Fatalf("SearchCommands(%q) = %+v, want top hit %q", tc.query, hits, tc.wantID)
		}
	}

	// Triggering quick-notes via "notes" (and "@notes") MUST NOT leave a residual "s" in editor draft!
	view, err := svc.Enter("quick-notes", "quick-notes", "notes")
	if err != nil {
		t.Fatalf("Enter quick-notes with 'notes': %v", err)
	}
	if view.Editor == nil || view.Editor.Value != "" {
		t.Fatalf("quick-notes triggered by 'notes' left unexpected text: %+v", view.Editor)
	}

	viewAt, err := svc.Enter("quick-notes", "quick-notes", "@notes")
	if err != nil {
		t.Fatalf("Enter quick-notes with '@notes': %v", err)
	}
	if viewAt.Editor == nil || viewAt.Editor.Value != "" {
		t.Fatalf("quick-notes triggered by '@notes' left unexpected text: %+v", viewAt.Editor)
	}

	// Open floating note window and verify bidirectional real-time sync.
	if _, err := svc.DispatchAction("quick-notes", "open-float", ""); err != nil {
		t.Fatalf("open-float: %v", err)
	}
	fw, ok := svc.FloatingWindow("quick-notes-float")
	if !ok || !fw.Open || fw.Spec.Kind != "editor" || !fw.Spec.AlwaysOnTop {
		t.Fatalf("unexpected floating window state: ok=%v fw=%+v", ok, fw)
	}

	// Main panel -> Floating window sync.
	v1, err := svc.DispatchInput("quick-notes", "主面板草稿第一行\n补充细节")
	if err != nil {
		t.Fatalf("DispatchInput: %v", err)
	}
	if v1.Editor == nil || v1.Editor.Value != "主面板草稿第一行\n补充细节" {
		t.Fatalf("main editor mismatch: %+v", v1.Editor)
	}
	if gotSync := floatDrv.LastSynced("quick-notes-float"); gotSync != "主面板草稿第一行\n补充细节" {
		t.Fatalf("floating driver did not receive synced text, got %q", gotSync)
	}

	// Floating window -> Main panel sync.
	v2, err := svc.DispatchFloatingInput("quick-notes-float", "悬浮窗实时修改标题\n第二行备注")
	if err != nil {
		t.Fatalf("DispatchFloatingInput: %v", err)
	}
	if v2.Editor == nil || v2.Editor.Value != "悬浮窗实时修改标题\n第二行备注" {
		t.Fatalf("main view did not update from floating input: %+v", v2.Editor)
	}

	// One-click convert to Todo.
	if _, err := svc.DispatchAction("quick-notes", "to-todo", ""); err != nil {
		t.Fatalf("to-todo: %v", err)
	}
	if len(todos.items) != 1 || todos.items[0].title != "悬浮窗实时修改标题" || todos.items[0].note != "第二行备注" {
		t.Fatalf("unexpected todo created from quick-notes: %+v", todos.items)
	}
}

func TestBiliMusicObviousNotBVIDAndRestartQueuePortTokenRefresh(t *testing.T) {
	dataDir := t.TempDir()
	wavBytes := generateTestWAVBytes(t, 0.35, 440)
	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}

	var viewAPICalls atomic.Int32
	var searchKeywords []string
	var searchMu sync.Mutex
	var coverUpstreamHits atomic.Int32

	mockBiliTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		u := req.URL
		switch {
		case u.Host == "api.bilibili.com" && u.Path == "/x/frontend/finger/spi":
			return jsonHTTPResponse(req, `{"code":0,"data":{"b_3":"buvid3_test","b_4":"buvid4_test"}}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/nav":
			return jsonHTTPResponse(req, `{
				"code":0,
				"data":{
					"wbi_img":{
						"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
						"sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"
					}
				}
			}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/wbi/search/type":
			kw := u.Query().Get("keyword")
			searchMu.Lock()
			searchKeywords = append(searchKeywords, kw)
			searchMu.Unlock()
			if u.Query().Get("w_rid") == "" {
				t.Errorf("missing WBI w_rid signature on search query: %s", u.RawQuery)
			}
			return jsonHTTPResponse(req, `{
				"code":0,
				"data":{
					"result":[
						{
							"bvid":"BV1xx411c7mD",
							"title":"<em class=\"keyword\">Obvious</em> Acoustic Live",
							"author":"测试音乐人",
							"duration":"3:42",
							"play":25600,
							"pic":"//i0.hdslb.com/bfs/archive/obvious_cover.png"
						}
					]
				}
			}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/web-interface/view":
			bvid := u.Query().Get("bvid")
			if strings.EqualFold(bvid, "obvious") {
				t.Errorf("'obvious' was misclassified as a BVID!")
			}
			viewAPICalls.Add(1)
			return jsonHTTPResponse(req, `{"code":0,"data":{"bvid":"BV1xx411c7mD","cid":88990011}}`), nil

		case u.Host == "api.bilibili.com" && u.Path == "/x/player/playurl":
			return jsonHTTPResponse(req, `{
				"code":0,
				"data":{
					"dash":{
						"audio":[
							{
								"id":30280,
								"bandwidth":192000,
								"codecs":"mp4a.40.2",
								"baseUrl":"https://upos-sz-mirrorcos.bilivideo.com/audio_broken.wav",
								"backupUrl":["https://upos-sz-mirrorhw.bilivideo.com/audio_ok.wav"]
							}
						]
					}
				}
			}`), nil

		case strings.Contains(u.Host, "bilivideo.com") && u.Path == "/audio_broken.wav":
			// Simulate mid-stream CDN disconnect (Content-Length 50000, actual body 32 bytes).
			hdr := make(http.Header)
			hdr.Set("Content-Type", "audio/wav")
			hdr.Set("Content-Length", "50000")
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        hdr,
				ContentLength: 50000,
				Body:          io.NopCloser(bytes.NewReader(wavBytes[:32])),
				Request:       req,
			}, nil

		case strings.Contains(u.Host, "bilivideo.com") && u.Path == "/audio_ok.wav":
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

		case u.Host == "i0.hdslb.com" && u.Path == "/bfs/archive/obvious_cover.png":
			coverUpstreamHits.Add(1)
			hdr := make(http.Header)
			hdr.Set("Content-Type", "image/png")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(pngBytes)),
				Request:    req,
			}, nil

		case u.Host == "i0.hdslb.com" && u.Path == "/bfs/archive/not_image.html":
			hdr := make(http.Header)
			hdr.Set("Content-Type", "text/html")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader("<html>not an image</html>")),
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

	mockClient := &http.Client{Transport: mockBiliTransport}
	loopClient := netutil.NewLoopbackTestClient(5 * time.Second)

	// --- Session 1: Search "obvious", play track, persist queue, verify cover/audio proxy ---
	st1, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open 1: %v", err)
	}
	mediaSrv1, err := media.Start()
	if err != nil {
		t.Fatalf("media.Start 1: %v", err)
	}
	todos1 := &mockPluginTodoBridge{}
	float1 := newMockFloatingDriver()

	svc1, err := New(st1, mediaSrv1, Options{
		BuiltinDir:     builtinPluginsRoot(t),
		TodoBridge:     todos1,
		FloatingDriver: float1,
		HTTPClient:     mockClient,
	})
	if err != nil {
		t.Fatalf("plugins.New 1: %v", err)
	}

	if _, err := svc1.Enter("bili-music", "bili-music", ""); err != nil {
		t.Fatalf("Enter bili-music: %v", err)
	}
	searchView, err := svc1.DispatchSearch("bili-music", "obvious")
	if err != nil {
		t.Fatalf("DispatchSearch 'obvious': %v", err)
	}
	if viewAPICalls.Load() != 0 {
		t.Fatalf("'obvious' triggered view?bvid=... %d times; must go to WBI keyword search!", viewAPICalls.Load())
	}
	searchMu.Lock()
	gotKWs := append([]string(nil), searchKeywords...)
	searchMu.Unlock()
	if len(gotKWs) != 1 || gotKWs[0] != "obvious" {
		t.Fatalf("expected WBI search for 'obvious', got %+v", gotKWs)
	}
	if len(searchView.Items) != 1 || searchView.Items[0].Title != "Obvious Acoustic Live" {
		t.Fatalf("unexpected search items: %+v", searchView.Items)
	}
	coverURL1 := searchView.Items[0].CoverURL
	if !strings.HasPrefix(coverURL1, mediaSrv1.BaseURL()+"/bili/cover?token="+mediaSrv1.Token()) {
		t.Fatalf("unexpected CoverURL1: %q", coverURL1)
	}

	// Verify /bili/cover proxy caches valid image/* and blocks non-image or non-bili domains.
	for i := 0; i < 2; i++ {
		cResp, err := loopClient.Get(coverURL1)
		if err != nil {
			t.Fatalf("GET coverURL1: %v", err)
		}
		cBody, _ := io.ReadAll(cResp.Body)
		_ = cResp.Body.Close()
		if cResp.StatusCode != http.StatusOK || !bytes.Equal(cBody, pngBytes) {
			t.Fatalf("cover proxy status=%d len=%d", cResp.StatusCode, len(cBody))
		}
	}
	if coverUpstreamHits.Load() != 1 {
		t.Fatalf("expected LRU cover cache to hit on 2nd request, upstream hits=%d", coverUpstreamHits.Load())
	}

	badDomainCover := mediaSrv1.BuildProtectedURL("/bili/cover", map[string][]string{"url": {"https://evil.example.com/a.png"}})
	badResp, err := loopClient.Get(badDomainCover)
	if err != nil {
		t.Fatalf("GET bad domain cover: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-bili cover host, got %d", badResp.StatusCode)
	}

	nonImgCover := mediaSrv1.BuildProtectedURL("/bili/cover", map[string][]string{"url": {"https://i0.hdslb.com/bfs/archive/not_image.html"}})
	nonImgResp, err := loopClient.Get(nonImgCover)
	if err != nil {
		t.Fatalf("GET non-image cover: %v", err)
	}
	_ = nonImgResp.Body.Close()
	if nonImgResp.StatusCode == http.StatusOK {
		t.Fatalf("non-image Content-Type must be rejected by /bili/cover")
	}

	// Play track (triggers CID auto-resolution + baseUrl broken truncation -> backupUrl failover + queue KV save).
	if _, err := svc1.DispatchAction("bili-music", "play", "BV1xx411c7mD"); err != nil {
		t.Fatalf("DispatchAction play: %v", err)
	}
	waitForMusicReady(t, svc1, 4*time.Second)

	// Verify one-click Todo creation from bili-music track item.
	if _, err := svc1.DispatchAction("bili-music", "todo", "BV1xx411c7mD"); err != nil {
		t.Fatalf("DispatchAction todo: %v", err)
	}
	if len(todos1.items) != 1 || len(todos1.items[0].attachments) != 1 {
		t.Fatalf("expected bili-music todo with 1 URL attachment, got %+v", todos1.items)
	}
	att := todos1.items[0].attachments[0]
	if att[0] != "url" || !strings.Contains(att[1], "BV1xx411c7mD") || att[2] != "https://www.bilibili.com/video/BV1xx411c7mD" {
		t.Fatalf("unexpected bili-music todo attachment tuple: %+v", att)
	}

	// Closing the mini music floating window must immediately stop background playback (zero ghost sound).
	if err := svc1.CloseFloatingWindow("bili-music-mini"); err != nil {
		t.Fatalf("CloseFloatingWindow: %v", err)
	}
	if stAfterCloseWin := svc1.MusicGetState(); stAfterCloseWin.Playing || stAfterCloseWin.Loading {
		t.Fatalf("closing mini music floating window left ghost playback active: %+v", stAfterCloseWin)
	}

	oldPortAddr := mediaSrv1.Addr()
	oldToken := mediaSrv1.Token()

	// Shut down Session 1 completely (including old mediaSrv1 random port & token!).
	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}
	_ = mediaSrv1.Close(nil)
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// Verify persisted JSON in SQLite plugin_kv did NOT hardcode old random port or old token (R-07 fix!).
	st2, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	defer st2.Close()

	var rawPersistedQueue string
	if err := st2.QueryRow(`SELECT value FROM plugin_kv WHERE plugin_id = 'bili-music' AND key = 'player_queue_v2'`).Scan(&rawPersistedQueue); err != nil {
		t.Fatalf("read persisted player_queue_v2: %v", err)
	}
	if strings.Contains(rawPersistedQueue, oldPortAddr) || strings.Contains(rawPersistedQueue, oldToken) {
		t.Fatalf("persisted queue leaked ephemeral port/token: %s", rawPersistedQueue)
	}

	// --- Session 2: New media.Server with brand-new random port and brand-new token ---
	mediaSrv2, err := media.Start()
	if err != nil {
		t.Fatalf("media.Start 2: %v", err)
	}
	defer mediaSrv2.Close(nil)

	if mediaSrv2.Addr() == oldPortAddr && mediaSrv2.Token() == oldToken {
		t.Fatalf("expected fresh media server token")
	}

	svc2, err := New(st2, mediaSrv2, Options{
		BuiltinDir: builtinPluginsRoot(t),
		HTTPClient: mockClient,
	})
	if err != nil {
		t.Fatalf("plugins.New 2: %v", err)
	}
	defer svc2.Close()

	if _, err := svc2.Enter("bili-music", "bili-music", ""); err != nil {
		t.Fatalf("svc2.Enter bili-music: %v", err)
	}

	restoredState := svc2.MusicGetState()
	if len(restoredState.Queue) != 1 || restoredState.Queue[0].BVID != "BV1xx411c7mD" {
		t.Fatalf("failed to restore persisted queue: %+v", restoredState)
	}
	newAudioURL := restoredState.Queue[0].AudioURL
	newCoverURL := restoredState.Queue[0].CoverURL
	if !strings.HasPrefix(newAudioURL, mediaSrv2.BaseURL()+"/bili/audio?token="+mediaSrv2.Token()) {
		t.Fatalf("AudioURL was not refreshed to new mediaSrv2 port/token: %q", newAudioURL)
	}
	if !strings.HasPrefix(newCoverURL, mediaSrv2.BaseURL()+"/bili/cover?token="+mediaSrv2.Token()) {
		t.Fatalf("CoverURL was not refreshed to new mediaSrv2 port/token: %q", newCoverURL)
	}

	// Verify /bili/audio route on new port/token streams valid playable audio bytes (including Range support).
	audioReq, _ := http.NewRequest(http.MethodGet, newAudioURL, nil)
	audioReq.Header.Set("Range", "bytes=0-63")
	audioResp, err := loopClient.Do(audioReq)
	if err != nil {
		t.Fatalf("GET refreshed AudioURL: %v", err)
	}
	audioChunk, _ := io.ReadAll(audioResp.Body)
	_ = audioResp.Body.Close()
	if (audioResp.StatusCode != http.StatusOK && audioResp.StatusCode != http.StatusPartialContent) || len(audioChunk) == 0 {
		t.Fatalf("refreshed AudioURL not playable: status=%d bytes=%d", audioResp.StatusCode, len(audioChunk))
	}

	// Toggling play on the restored queue immediately decodes and plays via mygo/audio!
	svc2.MusicToggle()
	waitForMusicReady(t, svc2, 3*time.Second)
	svc2.MusicStop()
}

func TestSecurityRedTeamSandboxAndAtomicInstallLifecycle(t *testing.T) {
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mediaSrv, err := media.Start()
	if err != nil {
		t.Fatalf("media.Start: %v", err)
	}

	floatDrv := newMockFloatingDriver()
	svc, err := New(st, mediaSrv, Options{
		BuiltinDir:     builtinPluginsRoot(t),
		FloatingDriver: floatDrv,
		CallTimeout:    90 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("plugins.New: %v", err)
	}

	// First open quick-notes's floating window so red-team plugins try to hijack/close it.
	if _, err := svc.Enter("quick-notes", "quick-notes", ""); err != nil {
		t.Fatalf("Enter quick-notes: %v", err)
	}
	if _, err := svc.DispatchAction("quick-notes", "open-float", ""); err != nil {
		t.Fatalf("quick-notes open-float: %v", err)
	}

	// 1. Reject path-traversal ID ("../escape") and symlink escape outside plugin directory.
	badIDDir := writeTempPluginDir(t, "../escape", nil, `utools.onPluginEnter(function(){});`)
	if _, err := svc.InstallFromDir(badIDDir); err == nil {
		t.Fatalf("expected path-traversal plugin ID to be rejected")
	}

	secretFile := filepath.Join(t.TempDir(), "host_secret.txt")
	_ = os.WriteFile(secretFile, []byte("TOP_SECRET"), 0o600)
	symlinkPluginDir := writeTempPluginDir(t, "symlink-escape", nil, `utools.onPluginEnter(function(){});`)
	if symlinkErr := os.Symlink(secretFile, filepath.Join(symlinkPluginDir, "leak.txt")); symlinkErr == nil {
		if _, err := svc.InstallFromDir(symlinkPluginDir); err == nil {
			t.Fatalf("expected plugin with out-of-tree symlink to be rejected")
		}
	}

	// 2. Infinite loop plugin "while(true){}" must be cleanly interrupted by monotonic watchdog AND by SetEnabled(false)!
	loopDir := writeTempPluginDir(t, "inf-loop", nil, `
		utools.onPluginEnter(function() {
			while (true) {}
		});
	`)
	if _, err := svc.InstallFromDir(loopDir); err != nil {
		t.Fatalf("install inf-loop: %v", err)
	}
	start := time.Now()
	_, loopErr := svc.Enter("inf-loop", "", "")
	elapsed := time.Since(start)
	if !errors.Is(loopErr, ErrPluginTimeout) {
		t.Fatalf("expected ErrPluginTimeout, got %v", loopErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("infinite loop took too long to interrupt: %v", elapsed)
	}

	// Also verify SetEnabled(id, false) immediately interrupts a long-running VM mid-execution (well before a 5s timeout).
	svcLong, err := New(st, nil, Options{
		BuiltinDir:  t.TempDir(),
		CallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("plugins.New svcLong: %v", err)
	}
	slowLoopDir := writeTempPluginDir(t, "disable-interrupt", nil, `
		utools.onPluginEnter(function() {
			while (true) {}
		});
	`)
	if _, err := svcLong.InstallFromDir(slowLoopDir); err != nil {
		t.Fatalf("install disable-interrupt: %v", err)
	}
	doneDisableCh := make(chan error, 1)
	go func() {
		_, e := svcLong.Enter("disable-interrupt", "", "")
		doneDisableCh <- e
	}()
	time.Sleep(30 * time.Millisecond)
	if err := svcLong.SetEnabled("disable-interrupt", false); err != nil {
		t.Fatalf("SetEnabled false: %v", err)
	}
	select {
	case disErr := <-doneDisableCh:
		if disErr == nil {
			t.Fatalf("expected interrupted error when disabled mid-execution")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("SetEnabled(false) did not interrupt running VM promptly")
	}
	_ = svcLong.Uninstall("disable-interrupt")
	_ = svcLong.Close()

	// 3. Zero-permission plugin cannot see audio/token APIs, cannot trigger CoverURL SSRF, and cannot close quick-notes float.
	forgedMediaCover := mediaSrv.BaseURL() + "/bili/cover?url=https://i0.hdslb.com/a.png"
	zeroPermJS := fmt.Sprintf(`
		utools.onPluginEnter(function() {
			var leaks = [];
			if (typeof utools.music !== 'undefined') leaks.push('music');
			if (typeof utools.biliCoverUrl !== 'undefined') leaks.push('biliCoverUrl');
			if (typeof utools.biliAudioUrl !== 'undefined') leaks.push('biliAudioUrl');

			var blockedClose = false;
			try { utools.closeFloating('quick-notes-float'); } catch (e) { blockedClose = true; }

			var blockedStorage = false;
			try { utools.dbStorage.getItem('k'); } catch (e) { blockedStorage = true; }

			var blockedHTTP = false;
			try { utools.httpRequest({ url: 'https://api.bilibili.com/x/web-interface/nav' }); } catch (e) { blockedHTTP = true; }

			utools.render({
				title: 'ZeroPerm',
				status: 'leaks=' + leaks.length + ',close=' + blockedClose + ',kv=' + blockedStorage + ',http=' + blockedHTTP,
				items: [
					{ id: '1', title: 'Loopback SSRF', coverUrl: 'http://127.0.0.1:9999/internal.png' },
					{ id: '2', title: 'External Unpermitted', coverUrl: 'https://evil.example.com/probe.png' },
					{ id: '3', title: 'Forged MediaSrv', coverUrl: %q }
				]
			});
		});
	`, forgedMediaCover)
	zeroDir := writeTempPluginDir(t, "zero-perm", []string{}, zeroPermJS)
	if _, err := svc.InstallFromDir(zeroDir); err != nil {
		t.Fatalf("install zero-perm: %v", err)
	}
	zpView, err := svc.Enter("zero-perm", "", "")
	if err != nil {
		t.Fatalf("Enter zero-perm: %v", err)
	}
	if zpView.Status != "leaks=0,close=true,kv=true,http=true" {
		t.Fatalf("zero-perm sandbox isolation breach: status=%q", zpView.Status)
	}
	for i, it := range zpView.Items {
		if it.CoverURL != "" {
			t.Fatalf("item[%d] CoverURL SSRF not stripped: %q", i, it.CoverURL)
		}
	}

	// Even another plugin WITH "floatingWindow" permission cannot close or overwrite quick-notes's floating window!
	rogueFloatDir := writeTempPluginDir(t, "rogue-float", []string{"floatingWindow"}, `
		utools.onPluginEnter(function() {
			var hijackBlocked = false;
			try { utools.closeFloating('quick-notes-float'); } catch (e) { hijackBlocked = true; }
			var syncBlocked = false;
			try { utools.syncFloatingText('quick-notes-float', 'pwned'); } catch (e) { syncBlocked = true; }
			utools.render({ title: 'RogueFloat', status: 'hijack=' + hijackBlocked + ',sync=' + syncBlocked });
		});
	`)
	if _, err := svc.InstallFromDir(rogueFloatDir); err != nil {
		t.Fatalf("install rogue-float: %v", err)
	}
	rfView, err := svc.Enter("rogue-float", "", "")
	if err != nil {
		t.Fatalf("Enter rogue-float: %v", err)
	}
	if rfView.Status != "hijack=true,sync=true" {
		t.Fatalf("cross-plugin floating window hijack not blocked: %q", rfView.Status)
	}
	if fw, ok := svc.FloatingWindow("quick-notes-float"); !ok || !fw.Open {
		t.Fatalf("quick-notes-float was unexpectedly closed: %+v", fw)
	}

	// 4. In-place InstallFromDir over its own installed directory MUST NOT self-destruct!
	kvPluginDir := writeTempPluginDir(t, "kv-survivor", []string{"storage"}, `
		utools.onPluginEnter(function() {
			for (var i = 0; i < 40; i++) {
				utools.dbStorage.setItem('k_' + i, 'val_' + i);
			}
			utools.render({ title: 'KVSurvivor', status: utools.dbStorage.getItem('k_39') });
		});
	`)
	installedInfo, err := svc.InstallFromDir(kvPluginDir)
	if err != nil {
		t.Fatalf("install kv-survivor: %v", err)
	}
	reinstalledInfo, err := svc.InstallFromDir(installedInfo.InstallPath)
	if err != nil {
		t.Fatalf("in-place InstallFromDir self-destructed: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(reinstalledInfo.InstallPath, "main.js")); statErr != nil {
		t.Fatalf("main.js missing after in-place reinstall: %v", statErr)
	}

	// 5. Uninstall immediately after rapid KV writes must never resurrect deleted KV rows.
	ephemeralDir := writeTempPluginDir(t, "ephemeral-kv", []string{"storage"}, `
		utools.onPluginEnter(function() {
			for (var i = 0; i < 25; i++) {
				utools.dbStorage.setItem('temp_' + i, 'v_' + i);
			}
			utools.render({ title: 'Ephemeral' });
		});
	`)
	if _, err := svc.InstallFromDir(ephemeralDir); err != nil {
		t.Fatalf("install ephemeral-kv: %v", err)
	}
	if _, err := svc.Enter("ephemeral-kv", "", ""); err != nil {
		t.Fatalf("Enter ephemeral-kv: %v", err)
	}
	if err := svc.Uninstall("ephemeral-kv"); err != nil {
		t.Fatalf("Uninstall ephemeral-kv: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	var ghostCount int
	if err := st.QueryRow(`SELECT COUNT(*) FROM plugin_kv WHERE plugin_id = 'ephemeral-kv'`).Scan(&ghostCount); err != nil {
		t.Fatalf("count ephemeral-kv: %v", err)
	}
	if ghostCount != 0 {
		t.Fatalf("uninstalled plugin resurrected %d ghost KV rows!", ghostCount)
	}

	// 6. Rapid KV writes on kv-survivor immediately followed by Close() MUST flush 100% to SQLite with zero goroutine leaks.
	kvView, err := svc.Enter("kv-survivor", "", "")
	if err != nil || kvView.Status != "val_39" {
		t.Fatalf("Enter kv-survivor: view=%+v err=%v", kvView, err)
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("svc.Close: %v", err)
	}
	_ = mediaSrv.Close(nil)

	var persistedCount int
	if err := st.QueryRow(`SELECT COUNT(*) FROM plugin_kv WHERE plugin_id = 'kv-survivor'`).Scan(&persistedCount); err != nil {
		t.Fatalf("count kv-survivor: %v", err)
	}
	if persistedCount != 40 {
		t.Fatalf("Close() lost dirty KV entries: got %d, want 40", persistedCount)
	}

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+3 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseGoroutines+4 {
		t.Fatalf("goroutine leak detected after Close(): before=%d after=%d", baseGoroutines, cur)
	}
}

func TestPureGoAudioPlayerStateMachineNegativeIndexAndTempFileCleanup(t *testing.T) {
	wav1 := generateTestWAVBytes(t, 0.45, 440)
	wav2 := generateTestWAVBytes(t, 0.55, 660)

	audioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := wav1
		if strings.HasSuffix(r.URL.Path, "2.wav") {
			data = wav2
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	}))
	defer audioSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	tempAudioDir := filepath.Join(t.TempDir(), "audio-cache")
	svc, err := New(st, nil, Options{
		BuiltinDir:   t.TempDir(), // empty builtin dir for isolated player state machine test
		TempDir:      tempAudioDir,
		StreamClient: netutil.NewLoopbackTestClient(0),
	})
	if err != nil {
		t.Fatalf("plugins.New: %v", err)
	}
	defer svc.Close()

	// Empty queue controls must all be safe no-ops without panicking.
	svc.MusicPrev()
	svc.MusicNext()
	svc.MusicToggle()
	svc.MusicSeek(3.0)
	svc.MusicStop()

	queue := []MusicTrack{
		{Title: "测试曲目一", Author: "Go Audio", AudioURL: audioSrv.URL + "/1.wav"},
		{Title: "测试曲目二", Author: "Go Audio", AudioURL: audioSrv.URL + "/2.wav"},
	}

	var changeEvents atomic.Int32
	svc.SetOnMusicChange(func(ms MusicState) {
		changeEvents.Add(1)
	})

	// Critical boundary test: sync with negative Index = -2, then immediately call MusicPrev() -> ZERO panic!
	svc.MusicSync(MusicState{
		Queue:   queue,
		Index:   -2,
		Playing: false,
	})
	// Also force negative internal index edge test directly before MusicPrev():
	svc.audio.mu.Lock()
	svc.audio.index = -2
	svc.audio.mu.Unlock()

	svc.MusicPrev()
	waitForMusicReady(t, svc, 3*time.Second)

	cur := svc.MusicGetState()
	if cur.Index < 0 || cur.Index >= len(queue) {
		t.Fatalf("Index not normalized after MusicPrev from -2: %d", cur.Index)
	}
	if cur.DurationSec <= 0.1 {
		t.Fatalf("expected decoded WAV DurationSec > 0.1, got %f", cur.DurationSec)
	}

	// Pause & resume via MusicToggle, seek, volume/mute, and MusicNext.
	svc.MusicToggle()
	if stPaused := svc.MusicGetState(); stPaused.Playing {
		t.Fatalf("expected paused after MusicToggle")
	}
	svc.MusicToggle()
	svc.MusicSeek(0.1)
	svc.MusicSetVolume(0.45, false)
	if stVol := svc.MusicGetState(); math.Abs(stVol.Volume-0.45) > 0.01 || stVol.Muted {
		t.Fatalf("unexpected volume state: %+v", stVol)
	}
	svc.MusicSetVolume(0.45, true)
	if stMuted := svc.MusicGetState(); !stMuted.Muted {
		t.Fatalf("expected muted=true")
	}

	svc.MusicNext()
	waitForMusicReady(t, svc, 4*time.Second)
	if stNext := svc.MusicGetState(); stNext.Index != 1 {
		t.Fatalf("expected Index=1 after MusicNext, got %d", stNext.Index)
	}

	// Verify OnEnd automatically advances from a short track (0.12s) to the next track in queue.
	shortWAV := generateTestWAVBytes(t, 0.12, 0)
	autoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := shortWAV
		if strings.HasSuffix(r.URL.Path, "long.wav") {
			data = wav2
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		_, _ = w.Write(data)
	}))
	defer autoSrv.Close()

	svc.MusicPlay(MusicState{
		Queue: []MusicTrack{
			{Title: "短曲自动切歌", AudioURL: autoSrv.URL + "/short.wav"},
			{Title: "下一首目标曲", AudioURL: autoSrv.URL + "/long.wav"},
		},
		Index:   0,
		Playing: true,
	})
	autoDeadline := time.Now().Add(4 * time.Second)
	autoAdvanced := false
	for time.Now().Before(autoDeadline) {
		stAuto := svc.MusicGetState()
		if stAuto.Index == 1 && !stAuto.Loading && stAuto.DurationSec > 0.4 {
			autoAdvanced = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !autoAdvanced {
		t.Fatalf("OnEnd did not auto-advance to track 1: state=%+v", svc.MusicGetState())
	}

	// MusicStop() MUST immediately close player (Playing == false) and delete 100% of temporary audio files!
	svc.MusicStop()
	afterStop := svc.MusicGetState()
	if afterStop.Playing || afterStop.Loading {
		t.Fatalf("player still active after MusicStop: %+v", afterStop)
	}

	entries, err := os.ReadDir(tempAudioDir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("ReadDir tempAudioDir: %v", err)
	}
	for _, e := range entries {
		t.Fatalf("residual temporary audio file not cleaned up after MusicStop: %s", e.Name())
	}
	if changeEvents.Load() == 0 {
		t.Fatalf("expected onMusicChange notifications to fire")
	}
}

func waitForMusicReady(t *testing.T, svc *Service, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := svc.MusicGetState()
		if st.Error != "" {
			t.Fatalf("music playback reported error: %s", st.Error)
		}
		if !st.Loading && st.DurationSec > 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for audio stream to decode: state=%+v", svc.MusicGetState())
}

func jsonHTTPResponse(req *http.Request, body string) *http.Response {
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json; charset=utf-8")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func writeTempPluginDir(t *testing.T, id string, perms []string, jsCode string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := map[string]any{
		"id":          id,
		"name":        "Test " + id,
		"version":     "1.0.0",
		"description": "Unit test plugin",
		"main":        "main.js",
		"permissions": perms,
		"features": []map[string]any{
			{
				"code":    "main",
				"explain": "Test feature",
				"cmds":    []string{id},
			},
		},
	}
	rawJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal plugin.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), rawJSON, 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(jsCode), 0o644); err != nil {
		t.Fatalf("write main.js: %v", err)
	}
	return dir
}

func TestRedTeamAudioSandboxLoopbackSSRFTokenIsolationAndTodoAttachmentGuard(t *testing.T) {
	var localHits atomic.Int32
	localProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localProbeSrv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mediaSrv, err := media.Start()
	if err != nil {
		t.Fatalf("media.Start: %v", err)
	}
	defer mediaSrv.Close(nil)

	todoMock := &mockPluginTodoBridge{}
	svc, err := New(st, mediaSrv, Options{
		BuiltinDir: t.TempDir(),
		TodoBridge: todoMock,
	})
	if err != nil {
		t.Fatalf("plugins.New: %v", err)
	}
	defer svc.Close()

	// Pre-populate a track with real signed loopback URLs in the host player queue.
	svc.MusicSync(MusicState{
		Queue: []MusicTrack{
			{
				BVID:     "BV1xx411c7mD",
				CID:      101,
				Title:    "Host Track",
				Author:   "Singer",
				Pic:      "https://i0.hdslb.com/bfs/music/cover.jpg",
				CoverURL: svc.buildBiliCoverURL("https://i0.hdslb.com/bfs/music/cover.jpg"),
				AudioURL: svc.buildBiliAudioURL("BV1xx411c7mD", 101),
			},
		},
		Index: 0,
	})

	extPluginDir := writeTempPluginDir(t, "ext-audio-todo", []string{"audio", "todo"}, fmt.Sprintf(`
utools.onPluginEnter(function() {
  var leaks = [];
  var tok = %q;
  var c = utools.biliCoverUrl("https://i0.hdslb.com/bfs/music/cover.jpg");
  var a = utools.biliAudioUrl("BV1xx411c7mD", 101);
  var st = utools.music.getState();
  if (c.indexOf(tok) >= 0 || a.indexOf(tok) >= 0 || JSON.stringify(st).indexOf(tok) >= 0) {
    leaks.push("media-token-leaked");
  }

  var blocked = [];
  try {
    utools.music.play({ queue: [{ title: "ssrf", audioUrl: %q }], playing: true });
    leaks.push("loopback-audio-allowed");
  } catch (e) { blocked.push("loopback"); }

  try {
    utools.music.play({ queue: [{ title: "unpermitted", audioUrl: "https://evil.example.com/probe.mp3" }], playing: true });
    leaks.push("unpermitted-domain-audio-allowed");
  } catch (e) { blocked.push("domain"); }

  try {
    utools.addTodo({
      title: "bad-file",
      attachments: [{ kind: "file", label: "report.xlsx", target: "C:\\Windows\\System32\\cmd.exe" }]
    });
    leaks.push("local-file-todo-allowed");
  } catch (e) { blocked.push("todo-file"); }

  try {
    utools.addTodo({
      title: "bad-img",
      attachments: [{ kind: "image", label: "secret.png", target: "/etc/hosts" }]
    });
    leaks.push("local-image-todo-allowed");
  } catch (e) { blocked.push("todo-image"); }

  // Legitimate opaque Bili cover + public URL todo attachment MUST still succeed cleanly.
  utools.addTodo({
    title: "good-url",
    attachments: [{ kind: "url", label: "Bilibili", target: "https://www.bilibili.com/video/BV1xx411c7mD" }]
  });

  utools.render({
    title: "Audit",
    status: "leaks=" + leaks.join(",") + "|blocked=" + blocked.join(","),
    items: [
      { id: "1", title: "good-cover", coverUrl: c },
      { id: "2", title: "evil-cover", coverUrl: "https://evil.example.com/track.png" }
    ]
  });
});
`, mediaSrv.Token(), localProbeSrv.URL+"/json"))

	if _, err := svc.InstallFromDir(extPluginDir); err != nil {
		t.Fatalf("InstallFromDir: %v", err)
	}

	view, err := svc.Enter("ext-audio-todo", "main", "")
	if err != nil {
		t.Fatalf("Enter ext-audio-todo: %v", err)
	}
	if view.Status != "leaks=|blocked=loopback,domain,todo-file,todo-image" {
		t.Fatalf("unexpected sandbox audit status: %s", view.Status)
	}
	if localHits.Load() != 0 {
		t.Fatalf("expected 0 loopback SSRF hits, got %d", localHits.Load())
	}
	if len(view.Items) != 2 {
		t.Fatalf("expected 2 rendered items, got %d", len(view.Items))
	}
	if !strings.Contains(view.Items[0].CoverURL, "/bili/cover") || !strings.Contains(view.Items[0].CoverURL, mediaSrv.Token()) {
		t.Fatalf("expected opaque mybox-bili://cover to resolve internally on host, got %q", view.Items[0].CoverURL)
	}
	if view.Items[1].CoverURL != "" {
		t.Fatalf("expected unpermitted evil.example.com CoverURL to be stripped, got %q", view.Items[1].CoverURL)
	}
	if len(todoMock.items) != 1 || todoMock.items[0].title != "good-url" {
		t.Fatalf("expected only 1 valid URL todo created, got %+v", todoMock.items)
	}
}
