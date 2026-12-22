package media

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
	}
}

func TestStartLoopbackTokenAndNoWildcardCORS(t *testing.T) {
	s1, err := Start()
	if err != nil {
		t.Fatalf("Start s1: %v", err)
	}
	defer func() { _ = s1.Close(nil) }()

	s2, err := Start()
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}
	defer func() { _ = s2.Close(nil) }()

	if !strings.HasPrefix(s1.Addr(), "127.0.0.1:") {
		t.Fatalf("expected loopback bind 127.0.0.1:*, got %q", s1.Addr())
	}
	if len(s1.Token()) != 64 {
		t.Fatalf("expected 64-char hex token, got len=%d (%q)", len(s1.Token()), s1.Token())
	}
	if s1.Token() == s2.Token() {
		t.Fatalf("expected unique random tokens across instances")
	}

	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("icon-body")...)
	iconURL := s1.RegisterIcon("app/微信 WeChat", png)

	client := newTestHTTPClient()

	// Unauthorized requests (missing, short, mutated token)
	badTokenBytes := []byte(s1.Token())
	if badTokenBytes[0] == 'a' {
		badTokenBytes[0] = 'b'
	} else {
		badTokenBytes[0] = 'a'
	}
	unauthURLs := []string{
		s1.BaseURL() + "/icon?key=app%2F%E5%BE%AE%E4%BF%A1+WeChat",
		s1.BaseURL() + "/icon?token=&key=app%2F%E5%BE%AE%E4%BF%A1+WeChat",
		s1.BaseURL() + "/icon?token=short&key=app%2F%E5%BE%AE%E4%BF%A1+WeChat",
		s1.BaseURL() + "/icon?token=" + string(badTokenBytes) + "&key=app%2F%E5%BE%AE%E4%BF%A1+WeChat",
	}
	for _, u := range unauthURLs {
		resp, err := client.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s status = %d, want %d", u, resp.StatusCode, http.StatusUnauthorized)
		}
		if cors := resp.Header.Get("Access-Control-Allow-Origin"); cors != "" {
			t.Errorf("unexpected CORS header %q on unauthorized response", cors)
		}
	}

	// Authorized request
	resp, err := client.Get(iconURL)
	if err != nil {
		t.Fatalf("GET iconURL: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET iconURL status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, png) {
		t.Fatalf("icon body mismatch: got %x, want %x", body, png)
	}
	if cors := resp.Header.Get("Access-Control-Allow-Origin"); cors != "" {
		t.Fatalf("unexpected CORS header %q on authorized response", cors)
	}

	// Token verification must run with 0 heap allocations.
	rawQ := "token=" + s1.Token() + "&key=wechat"
	allocs := testing.AllocsPerRun(1000, func() {
		if !s1.verifyRawQueryToken(rawQ) {
			t.Fatal("expected valid token")
		}
	})
	if allocs != 0 {
		t.Fatalf("verifyRawQueryToken allocs = %v, want 0", allocs)
	}
}

func TestIconSliceIsolationAndConcurrentRaceSafety(t *testing.T) {
	srv, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	original := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("immutable-payload")...)
	callerBuf := bytes.Clone(original)
	u := srv.RegisterIcon("app:wechat", callerBuf)

	// Mutate caller's input slice immediately after RegisterIcon.
	for i := range callerBuf {
		callerBuf[i] = 0xFF
	}

	got, ok := srv.CachedIcon("app:wechat")
	if !ok || !bytes.Equal(got, original) {
		t.Fatalf("CachedIcon corrupted after caller mutated input slice: got=%x want=%x", got, original)
	}

	// Mutate returned slice from CachedIcon and verify internal cache stays untouched.
	for i := range got {
		got[i] = 0xAA
	}
	gotByURL, ok := srv.CachedIconByURL(u)
	if !ok || !bytes.Equal(gotByURL, original) {
		t.Fatalf("CachedIconByURL corrupted after caller mutated returned slice: got=%x want=%x", gotByURL, original)
	}

	// CachedIconByURL must reject forged origin or invalid token.
	if _, ok := srv.CachedIconByURL("http://127.0.0.1:1/icon?token=" + srv.Token() + "&key=app%3Awechat"); ok {
		t.Errorf("CachedIconByURL accepted mismatched host")
	}
	if _, ok := srv.CachedIconByURL(srv.BaseURL() + "/icon?token=bad&key=app%3Awechat"); ok {
		t.Errorf("CachedIconByURL accepted invalid token")
	}

	// High-concurrency RLock CachedIcon + RegisterIcon + HTTP GET stress under -race.
	client := newTestHTTPClient()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				buf := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, byte(id), byte(i))
				iconURL := srv.RegisterIcon("shared-icon", buf)
				buf[len(buf)-1] ^= 0x55 // mutate right after register

				if cached, ok := srv.CachedIcon("shared-icon"); ok && len(cached) > 0 {
					cached[0] ^= 0x33 // mutate returned slice
				}
				if i%15 == 0 {
					resp, err := client.Get(iconURL)
					if err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestIconUpdateETagRefreshAndUnregister(t *testing.T) {
	srv, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	client := newTestHTTPClient()
	v1 := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("version-1")...)
	v2 := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("version-2-updated")...)

	iconURL := srv.RegisterIcon("latch-updater", v1)

	resp1, err := client.Get(iconURL)
	if err != nil {
		t.Fatalf("GET v1: %v", err)
	}
	b1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	etag1 := resp1.Header.Get("ETag")
	if resp1.StatusCode != http.StatusOK || etag1 == "" || !bytes.Equal(b1, v1) {
		t.Fatalf("v1 response unexpected: status=%d etag=%q", resp1.StatusCode, etag1)
	}

	// Revalidate with matching ETag -> 304 Not Modified
	req304, _ := http.NewRequest(http.MethodGet, iconURL, nil)
	req304.Header.Set("If-None-Match", etag1)
	resp304, err := client.Do(req304)
	if err != nil {
		t.Fatalf("GET 304: %v", err)
	}
	_ = resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", resp304.StatusCode)
	}

	// Update icon -> new ETag must immediately take effect and bypass old ETag.
	_ = srv.RegisterIcon("latch-updater", v2)
	reqV2, _ := http.NewRequest(http.MethodGet, iconURL, nil)
	reqV2.Header.Set("If-None-Match", etag1)
	resp2, err := client.Do(reqV2)
	if err != nil {
		t.Fatalf("GET v2: %v", err)
	}
	b2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	etag2 := resp2.Header.Get("ETag")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK after icon update, got %d", resp2.StatusCode)
	}
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("expected refreshed ETag != %q, got %q", etag1, etag2)
	}
	if !bytes.Equal(b2, v2) {
		t.Fatalf("expected updated v2 bytes")
	}

	// UnregisterIcon -> immediate cache clear & HTTP 404.
	srv.UnregisterIcon("latch-updater")
	if _, ok := srv.CachedIcon("latch-updater"); ok {
		t.Fatalf("expected CachedIcon miss after UnregisterIcon")
	}
	resp404, err := client.Get(iconURL)
	if err != nil {
		t.Fatalf("GET after unregister: %v", err)
	}
	_ = resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after UnregisterIcon, got %d", resp404.StatusCode)
	}
}

func TestIconCapacityEviction(t *testing.T) {
	srv, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	// Verify default 512 capacity eviction.
	total := DefaultMaxIcons + 20
	for i := 0; i < total; i++ {
		key := fmt.Sprintf("icon-%04d", i)
		srv.RegisterIcon(key, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', byte(i), byte(i >> 8)})
	}
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("icon-%04d", i)
		if _, ok := srv.CachedIcon(key); ok {
			t.Fatalf("expected oldest %q to be evicted past capacity %d", key, DefaultMaxIcons)
		}
	}
	for i := 20; i < total; i++ {
		key := fmt.Sprintf("icon-%04d", i)
		if _, ok := srv.CachedIcon(key); !ok {
			t.Fatalf("expected recent %q to remain cached", key)
		}
	}

	// Verify updating an existing icon refreshes its sequence so stale queue entry does not evict it early.
	srv.SetMaxIcons(3)
	srv.RegisterIcon("a", []byte("png-a1"))
	srv.RegisterIcon("b", []byte("png-b1"))
	srv.RegisterIcon("c", []byte("png-c1"))
	srv.RegisterIcon("a", []byte("png-a2")) // refresh "a"
	srv.RegisterIcon("d", []byte("png-d1")) // should evict "b", keeping "c", "a", "d"

	if _, ok := srv.CachedIcon("b"); ok {
		t.Fatalf("expected 'b' to be evicted")
	}
	for _, k := range []string{"c", "a", "d"} {
		if _, ok := srv.CachedIcon(k); !ok {
			t.Fatalf("expected %q to stay in cache", k)
		}
	}
}

func TestWhitelistedFileHostingRangeAndNoTraversal(t *testing.T) {
	srv, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "todo-shot.bin")
	secretPath := filepath.Join(tmpDir, "secret.txt")
	content := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err := os.WriteFile(imgPath, content, 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if err := os.WriteFile(secretPath, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	fileURL := srv.RegisterFile("att/101", imgPath)
	resolved, ok := srv.FilePathByURL(fileURL)
	if !ok || resolved != filepath.Clean(imgPath) {
		t.Fatalf("FilePathByURL = (%q, %v), want %q", resolved, ok, imgPath)
	}

	client := newTestHTTPClient()

	// HTTP Range request (206 Partial Content)
	rangeReq, _ := http.NewRequest(http.MethodGet, fileURL, nil)
	rangeReq.Header.Set("Range", "bytes=10-15")
	rangeResp, err := client.Do(rangeReq)
	if err != nil {
		t.Fatalf("Range GET: %v", err)
	}
	part, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range GET status = %d, want 206", rangeResp.StatusCode)
	}
	if string(part) != "ABCDEF" {
		t.Fatalf("Range slice = %q, want \"ABCDEF\"", string(part))
	}

	// Path traversal attempts must never escape whitelist.
	traversalURLs := []string{
		srv.BuildProtectedURL("/file", url.Values{"id": {"../secret.txt"}}),
		srv.BuildProtectedURL("/file", url.Values{"id": {secretPath}}),
		srv.BaseURL() + "/file/../../secret.txt?token=" + srv.Token(),
	}
	for _, u := range traversalURLs {
		resp, err := client.Get(u)
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("traversal %s status = %d, want 404", u, resp.StatusCode)
		}
	}

	// UnregisterFile revokes access immediately.
	srv.UnregisterFile("att/101")
	if _, ok := srv.FilePathByURL(fileURL); ok {
		t.Fatalf("expected FilePathByURL miss after UnregisterFile")
	}
	respAfter, err := client.Get(fileURL)
	if err != nil {
		t.Fatalf("GET after UnregisterFile: %v", err)
	}
	_ = respAfter.Body.Close()
	if respAfter.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after UnregisterFile, got %d", respAfter.StatusCode)
	}
}

func TestHandleProtectedAndBuildProtectedURL(t *testing.T) {
	srv, err := Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	srv.HandleProtected("/bili/audio", func(w http.ResponseWriter, r *http.Request) {
		bvid, _ := extractUnescapedParam(r.URL.RawQuery, "bvid")
		w.Header().Set("Content-Type", "audio/mp4")
		_, _ = w.Write([]byte("stream:" + bvid))
	})

	callerQuery := url.Values{
		"bvid":  {"BV1xx411c7mD"},
		"token": {"spoofed-must-be-overwritten"},
	}
	protectedURL := srv.BuildProtectedURL("bili/audio", callerQuery)

	// Caller's url.Values map must not be mutated with secret token.
	if callerQuery.Get("token") != "spoofed-must-be-overwritten" {
		t.Fatalf("BuildProtectedURL mutated caller url.Values map")
	}

	client := newTestHTTPClient()

	// Missing token on custom route -> 401
	unauthResp, err := client.Get(srv.BaseURL() + "/bili/audio?bvid=BV1xx411c7mD")
	if err != nil {
		t.Fatalf("unauth GET: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("custom route without token status = %d, want 401", unauthResp.StatusCode)
	}

	// Valid BuildProtectedURL -> 200
	okResp, err := client.Get(protectedURL)
	if err != nil {
		t.Fatalf("protected GET: %v", err)
	}
	body, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || string(body) != "stream:BV1xx411c7mD" {
		t.Fatalf("custom route response = (%d, %q)", okResp.StatusCode, string(body))
	}
}

func TestCloseNilContextAndZeroGoroutineLeak(t *testing.T) {
	// Nil receiver safety
	var nilSrv *Server
	if err := nilSrv.Close(nil); err != nil {
		t.Fatalf("nil Server.Close(nil) = %v, want nil", err)
	}

	// Warm up runtime networking goroutines before measuring baseline.
	warm, err := Start()
	if err != nil {
		t.Fatalf("warm Start: %v", err)
	}
	if err := warm.Close(nil); err != nil {
		t.Fatalf("warm Close(nil): %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	runtime.GC()
	baseline := runtime.NumGoroutine()

	for i := 0; i < 10; i++ {
		srv, err := Start()
		if err != nil {
			t.Fatalf("Start #%d: %v", i, err)
		}
		_ = srv.RegisterIcon("k", []byte("png"))
		if err := srv.Close(nil); err != nil {
			t.Fatalf("Close(nil) #%d: %v", i, err)
		}
		// Repeated Close(nil) must also be safe and idempotent.
		if err := srv.Close(nil); err != nil {
			t.Fatalf("second Close(nil) #%d: %v", i, err)
		}
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+1 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: baseline=%d after=%d", baseline, runtime.NumGoroutine())
}

func BenchmarkCachedIcon(b *testing.B) {
	srv, err := Start()
	if err != nil {
		b.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	png := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, make([]byte, 256)...)
	_ = srv.RegisterIcon("app:wechat", png)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = srv.CachedIcon("app:wechat")
	}
}

func BenchmarkVerifyRawQueryToken(b *testing.B) {
	srv, err := Start()
	if err != nil {
		b.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Close(nil) }()

	rawQ := "token=" + srv.Token() + "&key=app%3Awechat"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = srv.verifyRawQueryToken(rawQ)
	}
}
