package nativeui

import (
	"container/list"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/netutil"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	maxDecodedImageLRU   = 512
	maxNegativeImageKeys = 512
	imageNegCacheTTL     = 30 * time.Second
	maxImagePayloadBytes = 12 << 20 // 12 MiB upper bound for decoded image payloads
	maxImageFetchWorkers = 4
)

type lruImageEntry struct {
	key string
	src ui.ImageSource
}

type asyncImageSlot struct {
	ready    *ui.Signal[bool]
	inflight bool
}

// imageLoader manages a zero-blocking 512-entry decoded ImageSource LRU cache,
// a 30-second bounded negative cache, and background disk/network fetching.
type imageLoader struct {
	mu       sync.Mutex
	lru      *list.List
	entries  map[string]*list.Element
	negUntil map[string]time.Time
	slots    map[string]*asyncImageSlot

	sem            chan struct{}
	loopbackClient *http.Client
	publicClient   *http.Client
}

func newImageLoader() *imageLoader {
	return &imageLoader{
		lru:            list.New(),
		entries:        make(map[string]*list.Element, 128),
		negUntil:       make(map[string]time.Time, 32),
		slots:          make(map[string]*asyncImageSlot, 128),
		sem:            make(chan struct{}, maxImageFetchWorkers),
		loopbackClient: netutil.NewLoopbackTestClient(8 * time.Second),
		publicClient:   netutil.ProxyClient(10 * time.Second),
	}
}

func (l *imageLoader) closeIdle() {
	if l == nil {
		return
	}
	if l.loopbackClient != nil {
		l.loopbackClient.CloseIdleConnections()
	}
	if l.publicClient != nil {
		l.publicClient.CloseIdleConnections()
	}
}

func (l *imageLoader) getCached(key string) ui.ImageSource {
	if l == nil || key == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if el, ok := l.entries[key]; ok {
		l.lru.MoveToFront(el)
		return el.Value.(lruImageEntry).src
	}
	return nil
}

func (l *imageLoader) putCached(key string, src ui.ImageSource) {
	if l == nil || key == "" || src == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	delete(l.negUntil, key)
	if el, ok := l.entries[key]; ok {
		el.Value = lruImageEntry{key: key, src: src}
		l.lru.MoveToFront(el)
		return
	}

	el := l.lru.PushFront(lruImageEntry{key: key, src: src})
	l.entries[key] = el

	for l.lru.Len() > maxDecodedImageLRU {
		back := l.lru.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(lruImageEntry)
		l.lru.Remove(back)
		delete(l.entries, evicted.key)
		if slot, hasSlot := l.slots[evicted.key]; hasSlot && !slot.inflight {
			delete(l.slots, evicted.key)
		}
	}
}

func (l *imageLoader) isNegCached(key string, now time.Time) bool {
	if l == nil || key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	exp, ok := l.negUntil[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(l.negUntil, key)
		return false
	}
	return true
}

func (l *imageLoader) markNegCached(key string, now time.Time) {
	if l == nil || key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.negUntil) >= maxNegativeImageKeys {
		for k, exp := range l.negUntil {
			if !now.Before(exp) {
				delete(l.negUntil, k)
			}
		}
		if len(l.negUntil) >= maxNegativeImageKeys {
			for k := range l.negUntil {
				delete(l.negUntil, k)
				break
			}
		}
	}
	l.negUntil[key] = now.Add(imageNegCacheTTL)
}

// refreshMemoryIcons checks any pending /icon slots against the in-memory icon cache.
// Must be called on the UI thread (inside a.postUI).
func (l *imageLoader) refreshMemoryIcons(a *App) {
	if l == nil || a == nil {
		return
	}
	l.mu.Lock()
	var pendingKeys []string
	for k, slot := range l.slots {
		if !slot.inflight && !slot.ready.Peek() && a.isLocalIconURL(k) {
			pendingKeys = append(pendingKeys, k)
		}
	}
	l.mu.Unlock()

	for _, k := range pendingKeys {
		raw, ok := a.lookupMemoryIconBytes(k)
		if !ok || len(raw) == 0 {
			continue
		}
		src, err := ui.DecodeImage(raw)
		if err != nil || src == nil {
			continue
		}
		l.putCached(k, src)
		l.mu.Lock()
		slot := l.slots[k]
		l.mu.Unlock()
		if slot != nil {
			slot.ready.Set(true)
		}
	}
}

func (l *imageLoader) ensureAsyncSlot(a *App, urlStr string) *ui.Signal[bool] {
	now := a.now()
	l.mu.Lock()
	slot, ok := l.slots[urlStr]
	if !ok {
		slot = &asyncImageSlot{
			ready: ui.NewSignal(false),
		}
		l.slots[urlStr] = slot
	}
	if slot.inflight {
		sig := slot.ready
		l.mu.Unlock()
		return sig
	}
	if exp, neg := l.negUntil[urlStr]; neg && now.Before(exp) {
		sig := slot.ready
		l.mu.Unlock()
		return sig
	}

	// Local /icon URLs are populated asynchronously by apps.Service into memory and notified
	// via SetOnIconsUpdated; no loopback HTTP round-trip is needed when not in memory yet.
	if a.isLocalIconURL(urlStr) {
		sig := slot.ready
		l.mu.Unlock()
		return sig
	}

	if a == nil || a.closed.Load() {
		sig := slot.ready
		l.mu.Unlock()
		return sig
	}

	slot.inflight = true
	sig := slot.ready
	l.mu.Unlock()

	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		l.loadInBackground(a, urlStr, slot)
	}()
	return sig
}

func (l *imageLoader) loadInBackground(a *App, urlStr string, slot *asyncImageSlot) {
	if a == nil || a.closed.Load() {
		l.finishInflight(slot)
		return
	}

	select {
	case l.sem <- struct{}{}:
		defer func() { <-l.sem }()
	case <-a.bgDone:
		l.finishInflight(slot)
		return
	}

	data, err := l.fetchImageBytes(a, urlStr)
	if err != nil || len(data) == 0 {
		l.markNegCached(urlStr, a.now())
		l.finishInflight(slot)
		return
	}

	src, decErr := ui.DecodeImage(data)
	if decErr != nil || src == nil {
		l.markNegCached(urlStr, a.now())
		l.finishInflight(slot)
		return
	}

	l.putCached(urlStr, src)
	l.finishInflight(slot)

	a.postUI(func() {
		slot.ready.Set(true)
	})
}

func (l *imageLoader) finishInflight(slot *asyncImageSlot) {
	l.mu.Lock()
	slot.inflight = false
	l.mu.Unlock()
}

func (l *imageLoader) fetchImageBytes(a *App, urlStr string) ([]byte, error) {
	// 1. Re-check zero-lock memory icon cache.
	if b, ok := a.lookupMemoryIconBytes(urlStr); ok && len(b) > 0 {
		return b, nil
	}

	// 2. Whitelisted local file registered on media.Server (e.g. todo screenshot/image preview).
	if a.svc.Media != nil {
		if fp, ok := a.svc.Media.FilePathByURL(urlStr); ok && fp != "" {
			return readBoundedFile(fp, maxImagePayloadBytes)
		}
	}

	// 3. Parse HTTP(S) URL.
	if !netutil.IsValidHTTPURL(urlStr) {
		return nil, errors.New("unsupported image url")
	}
	u, err := url.Parse(urlStr)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid image url")
	}

	// 4. Loopback media proxy route (e.g. protected /bili/cover on 127.0.0.1).
	if a.isMediaServerURL(u) {
		return fetchBytesWithClient(a, l.loopbackClient, urlStr)
	}

	// 5. Public remote image: enforce strict public host anti-SSRF validation.
	if err := netutil.ValidatePublicHost(u.Host); err != nil {
		return nil, err
	}
	return fetchBytesWithClient(a, l.publicClient, urlStr)
}

func fetchBytesWithClient(a *App, client *http.Client, rawURL string) ([]byte, error) {
	if client == nil {
		return nil, errors.New("nil http client")
	}
	req, err := http.NewRequestWithContext(a.bgCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", netutil.DefaultUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, errors.New("non-200 image response")
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxImagePayloadBytes))
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, errors.New("invalid image file")
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func (a *App) lookupMemoryIconBytes(urlStr string) ([]byte, bool) {
	if urlStr == "" {
		return nil, false
	}
	if a.svc.Apps != nil {
		if b, ok := a.svc.Apps.CachedIconBytesByURL(urlStr); ok && len(b) > 0 {
			return b, true
		}
	}
	if a.svc.Media != nil {
		if b, ok := a.svc.Media.CachedIconByURL(urlStr); ok && len(b) > 0 {
			return b, true
		}
	}
	return nil, false
}

func (a *App) isMediaServerURL(u *url.URL) bool {
	if a == nil || a.svc.Media == nil || u == nil {
		return false
	}
	return u.Scheme == "http" && u.Host == a.svc.Media.Addr()
}

func (a *App) isLocalIconURL(urlStr string) bool {
	if a == nil || a.svc.Media == nil || urlStr == "" {
		return false
	}
	prefix := a.svc.Media.BaseURL() + "/icon?"
	return strings.HasPrefix(urlStr, prefix)
}

// ImageOrAvatar renders a decoded icon/cover image with zero blocking on frame 0 when cached in memory,
// or falls back to a crisp rounded initial avatar while decoding asynchronously in the background.
func (a *App) ImageOrAvatar(urlStr string, size, radius float32, fallbackLabel string, accent bool) ui.Element {
	trimmed := strings.TrimSpace(urlStr)
	if trimmed == "" || a == nil || a.imgLoader == nil {
		return renderFallbackAvatar(size, radius, fallbackLabel, accent)
	}

	// Fast path 1a: already decoded in 512-entry LRU.
	if src := a.imgLoader.getCached(trimmed); src != nil {
		return renderDecodedImageBox(src, size, radius)
	}

	// Fast path 1b: raw icon PNG bytes already present in media.Server memory cache.
	if memBytes, ok := a.lookupMemoryIconBytes(trimmed); ok && len(memBytes) > 0 {
		if src, err := ui.DecodeImage(memBytes); err == nil && src != nil {
			a.imgLoader.putCached(trimmed, src)
			return renderDecodedImageBox(src, size, radius)
		}
	}

	// Fast path 2: check 30s negative cache or schedule background decode.
	if a.imgLoader.isNegCached(trimmed, a.now()) {
		return renderFallbackAvatar(size, radius, fallbackLabel, accent)
	}

	readySig := a.imgLoader.ensureAsyncSlot(a, trimmed)
	return ui.Box().Style(
		s.Width(s.Px(size)),
		s.Height(s.Px(size)),
		s.Shrink(0),
	).Children(func() {
		ui.Dynamic(func() {
			if readySig.Get() {
				if src := a.imgLoader.getCached(trimmed); src != nil {
					renderDecodedImageBox(src, size, radius)
					return
				}
			}
			renderFallbackAvatar(size, radius, fallbackLabel, accent)
		})
	})
}

func renderDecodedImageBox(src ui.ImageSource, size, radius float32) ui.Element {
	return ui.Box().Style(
		s.Width(s.Px(size)),
		s.Height(s.Px(size)),
		s.Radius(radius),
		s.Overflow(s.Clip),
		s.Shrink(0),
	).Children(func() {
		ui.Image(func() ui.ImageSource { return src }).Fit(ui.Cover).Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
		)
	})
}

func renderFallbackAvatar(size, radius float32, label string, accent bool) ui.Element {
	lower := strings.ToLower(strings.TrimSpace(label))
	iconSz := max(float32(12), size*0.56)
	switch {
	case strings.Contains(lower, "音乐") || strings.Contains(lower, "music") || strings.Contains(lower, "bili"):
		return TintedIconTile(svgMusic, size, radius, iconSz, "rose")
	case strings.Contains(lower, "便签") || strings.Contains(lower, "速记") || strings.Contains(lower, "note"):
		return TintedIconTile(svgStickyNote, size, radius, iconSz, "amber")
	case strings.Contains(lower, "json") || strings.Contains(lower, "fmt"):
		return TintedIconTile(svgBraces, size, radius, iconSz, "purple")
	}
	if accent {
		return TintedIconTile(svgPuzzle, size, radius, iconSz, "blue")
	}
	return TintedIconTile(svgAppGrid, size, radius, iconSz, "neutral")
}

func extractAvatarInitial(label string) string {
	clean := strings.TrimSpace(sanitizeValidUTF8(label))
	if clean == "" {
		return "M"
	}
	for _, r := range clean {
		if r <= ' ' {
			continue
		}
		if r >= 'a' && r <= 'z' {
			r -= 'a' - 'A'
		}
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], r)
		return string(buf[:n])
	}
	return "M"
}
