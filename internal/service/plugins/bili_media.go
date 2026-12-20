package plugins

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/snapcache"
)

const (
	biliRefererHeader = "https://www.bilibili.com/"
	biliOriginHeader  = "https://www.bilibili.com"

	maxBiliCoverBytes   = 4 * 1024 * 1024
	maxBiliAPIJSONBytes = 2 * 1024 * 1024
	maxCachedCovers     = 128
)

type cachedCover struct {
	data        []byte
	contentType string
}

type coverCacheItem struct {
	key   string
	entry cachedCover
}

type biliCoverCache struct {
	mu    sync.Mutex
	limit int
	ll    *list.List
	items map[string]*list.Element
}

func newBiliCoverCache(limit int) *biliCoverCache {
	if limit <= 0 {
		limit = maxCachedCovers
	}
	return &biliCoverCache{
		limit: limit,
		ll:    list.New(),
		items: make(map[string]*list.Element, limit),
	}
}

func (c *biliCoverCache) get(key string) (cachedCover, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return cachedCover{}, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(coverCacheItem).entry, true
}

func (c *biliCoverCache) put(key string, entry cachedCover) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value = coverCacheItem{key: key, entry: entry}
		c.ll.MoveToFront(el)
		return
	}
	el := c.ll.PushFront(coverCacheItem{key: key, entry: entry})
	c.items[key] = el
	for c.ll.Len() > c.limit {
		back := c.ll.Back()
		if back == nil {
			break
		}
		c.ll.Remove(back)
		delete(c.items, back.Value.(coverCacheItem).key)
	}
}

type biliMediaGateway struct {
	directClient       *http.Client
	streamClient       *http.Client
	loopClient         *http.Client
	customClient       *http.Client
	verifiedLocalAudio func(string) bool

	coverCache *biliCoverCache
	coverSF    *snapcache.SingleFlight[cachedCover]

	cidMu    sync.RWMutex
	cidCache map[string]int64
}

func newBiliMediaGateway(directClient, streamClient, customClient *http.Client) *biliMediaGateway {
	return &biliMediaGateway{
		directClient: directClient,
		streamClient: streamClient,
		loopClient:   netutil.NewLoopbackTestClient(0),
		customClient: customClient,
		coverCache:   newBiliCoverCache(maxCachedCovers),
		coverSF:      snapcache.NewSingleFlight[cachedCover](),
		cidCache:     make(map[string]int64, 64),
	}
}

func (g *biliMediaGateway) apiClient() *http.Client {
	if g.customClient != nil {
		return g.customClient
	}
	return g.directClient
}

func (g *biliMediaGateway) clientForAudioURL(rawURL string) *http.Client {
	if g.customClient != nil {
		return g.customClient
	}
	if g.verifiedLocalAudio != nil && g.verifiedLocalAudio(rawURL) {
		return g.loopClient
	}
	return g.streamClient
}

// isValidBVID strictly matches Bilibili BV1 + 9 alphanumeric characters.
func isValidBVID(bvid string) bool {
	if len(bvid) != 12 || !strings.HasPrefix(bvid, "BV1") {
		return false
	}
	for i := 3; i < 12; i++ {
		c := bvid[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			return false
		}
	}
	return true
}

func normalizeBiliCoverInput(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", false
	}
	if strings.HasPrefix(p, "//") {
		p = "https:" + p
	} else if len(p) >= 7 && strings.EqualFold(p[:7], "http://") {
		p = "https://" + p[7:]
	}
	if !netutil.IsValidHTTPURL(p) {
		return "", false
	}
	u, err := url.Parse(p)
	if err != nil || u.Host == "" {
		return "", false
	}
	if !isAllowedBiliCoverHost(u.Host) {
		return "", false
	}
	if err := netutil.ValidatePublicHost(u.Host); err != nil {
		return "", false
	}
	return p, true
}

func isAllowedBiliCoverHost(host string) bool {
	return netutil.MatchDomain(host, "hdslb.com") || netutil.MatchDomain(host, "bilibili.com")
}

func (g *biliMediaGateway) handleCover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rawTarget := strings.TrimSpace(r.URL.Query().Get("url"))
	normURL, ok := normalizeBiliCoverInput(rawTarget)
	if !ok {
		http.Error(w, "仅允许代理 B 站与 hdslb 封面图片", http.StatusForbidden)
		return
	}

	if cached, hit := g.coverCache.get(normURL); hit {
		writeCachedCover(w, r, cached)
		return
	}

	fetched, err := g.coverSF.Do(normURL, func() (cachedCover, error) {
		if cached, hit := g.coverCache.get(normURL); hit {
			return cached, nil
		}
		entry, fetchErr := g.fetchCoverRemote(r.Context(), normURL)
		if fetchErr != nil {
			return cachedCover{}, fetchErr
		}
		g.coverCache.put(normURL, entry)
		return entry, nil
	})
	if err != nil {
		http.Error(w, "封面加载失败", http.StatusBadGateway)
		return
	}
	writeCachedCover(w, r, fetched)
}

func writeCachedCover(w http.ResponseWriter, r *http.Request, entry cachedCover) {
	w.Header().Set("Content-Type", entry.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(entry.data)))
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(entry.data)
}

func (g *biliMediaGateway) fetchCoverRemote(ctx context.Context, targetURL string) (cachedCover, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return cachedCover{}, err
	}
	req.Header.Set("Referer", biliRefererHeader)
	req.Header.Set("User-Agent", netutil.DefaultUserAgent)

	clientCopy := *g.apiClient()
	prevRedirect := clientCopy.CheckRedirect
	clientCopy.CheckRedirect = func(nextReq *http.Request, via []*http.Request) error {
		if nextReq == nil || nextReq.URL == nil || !isAllowedBiliCoverHost(nextReq.URL.Host) {
			return errors.New("封面重定向超出白名单域名")
		}
		if prevRedirect != nil {
			return prevRedirect(nextReq, via)
		}
		return nil
	}

	resp, err := clientCopy.Do(req)
	if err != nil {
		return cachedCover{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return cachedCover{}, fmt.Errorf("cover status %d", resp.StatusCode)
	}

	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	if !strings.HasPrefix(ct, "image/") {
		return cachedCover{}, fmt.Errorf("disallowed cover content-type %q", ct)
	}

	if resp.ContentLength > maxBiliCoverBytes {
		return cachedCover{}, errors.New("cover exceeds 4MB limit")
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBiliCoverBytes+1))
	if err != nil {
		return cachedCover{}, err
	}
	if len(data) == 0 || len(data) > maxBiliCoverBytes {
		return cachedCover{}, errors.New("invalid cover payload size")
	}

	return cachedCover{
		data:        data,
		contentType: ct,
	}, nil
}

// resolveCID fetches the primary CID for bvid when cid <= 0.
func (g *biliMediaGateway) resolveCID(ctx context.Context, bvid string, cid int64) (int64, error) {
	if !isValidBVID(bvid) {
		return 0, errors.New("无效的 BVID")
	}
	if cid > 0 {
		return cid, nil
	}

	g.cidMu.RLock()
	cached, ok := g.cidCache[bvid]
	g.cidMu.RUnlock()
	if ok && cached > 0 {
		return cached, nil
	}

	apiURL := "https://api.bilibili.com/x/web-interface/view?bvid=" + url.QueryEscape(bvid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return 0, err
	}
	setBiliHeaders(req)

	resp, err := g.apiClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("查询 B 站视频信息失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("B 站视频信息接口返回状态 %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBiliAPIJSONBytes))
	if err != nil {
		return 0, err
	}

	var parsed struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			CID   int64 `json:"cid"`
			Pages []struct {
				CID int64 `json:"cid"`
			} `json:"pages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, fmt.Errorf("解析 B 站视频信息失败: %w", err)
	}
	if parsed.Code != 0 {
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = fmt.Sprintf("错误码 %d", parsed.Code)
		}
		return 0, fmt.Errorf("获取 B 站视频分 P 失败: %s", msg)
	}

	resolved := parsed.Data.CID
	if resolved <= 0 && len(parsed.Data.Pages) > 0 {
		resolved = parsed.Data.Pages[0].CID
	}
	if resolved <= 0 {
		return 0, errors.New("未找到视频对应的音频流 CID")
	}

	g.cidMu.Lock()
	if len(g.cidCache) >= 512 {
		clear(g.cidCache)
	}
	g.cidCache[bvid] = resolved
	g.cidMu.Unlock()
	return resolved, nil
}

type dashAudioItem struct {
	ID        int      `json:"id"`
	Bandwidth int64    `json:"bandwidth"`
	Codecs    string   `json:"codecs"`
	BaseURL   string   `json:"baseUrl"`
	BaseURL2  string   `json:"base_url"`
	BackupURL []string `json:"backupUrl"`
	Backup2   []string `json:"backup_url"`
}

// resolveAudioStreamURLs resolves ordered [baseUrl, backupUrl...] DASH audio candidates for (bvid, cid).
func (g *biliMediaGateway) resolveAudioStreamURLs(ctx context.Context, bvid string, cid int64) ([]string, int64, error) {
	resolvedCID, err := g.resolveCID(ctx, bvid, cid)
	if err != nil {
		return nil, 0, err
	}

	playURL := fmt.Sprintf(
		"https://api.bilibili.com/x/player/playurl?bvid=%s&cid=%d&fnval=16&fourk=0",
		url.QueryEscape(bvid),
		resolvedCID,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playURL, nil)
	if err != nil {
		return nil, resolvedCID, err
	}
	setBiliHeaders(req)

	resp, err := g.apiClient().Do(req)
	if err != nil {
		return nil, resolvedCID, fmt.Errorf("请求 B 站音频地址失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, resolvedCID, fmt.Errorf("B 站音频接口返回状态 %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBiliAPIJSONBytes))
	if err != nil {
		return nil, resolvedCID, err
	}

	var parsed struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Dash struct {
				Audio []dashAudioItem `json:"audio"`
			} `json:"dash"`
			Durl []struct {
				URL       string   `json:"url"`
				BackupURL []string `json:"backup_url"`
			} `json:"durl"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, resolvedCID, fmt.Errorf("解析 B 站音频地址失败: %w", err)
	}
	if parsed.Code != 0 {
		msg := strings.TrimSpace(parsed.Message)
		if msg == "" {
			msg = fmt.Sprintf("错误码 %d", parsed.Code)
		}
		return nil, resolvedCID, fmt.Errorf("无法获取 B 站音频流: %s", msg)
	}

	audios := slices.Clone(parsed.Data.Dash.Audio)
	slices.SortStableFunc(audios, func(a, b dashAudioItem) int {
		aUnsupported := isUnsupportedAudioCodec(a)
		bUnsupported := isUnsupportedAudioCodec(b)
		if aUnsupported != bUnsupported {
			if !aUnsupported {
				return -1
			}
			return 1
		}
		if a.Bandwidth != b.Bandwidth {
			if a.Bandwidth > b.Bandwidth {
				return -1
			}
			return 1
		}
		if a.ID != b.ID {
			if a.ID > b.ID {
				return -1
			}
			return 1
		}
		return 0
	})

	var out []string
	seen := make(map[string]struct{}, 8)
	addCandidate := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" || !netutil.IsValidHTTPURL(u) {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}

	for _, item := range audios {
		addCandidate(item.BaseURL)
		addCandidate(item.BaseURL2)
		for _, bk := range item.BackupURL {
			addCandidate(bk)
		}
		for _, bk := range item.Backup2 {
			addCandidate(bk)
		}
	}

	for _, d := range parsed.Data.Durl {
		addCandidate(d.URL)
		for _, bk := range d.BackupURL {
			addCandidate(bk)
		}
	}

	if len(out) == 0 {
		return nil, resolvedCID, errors.New("未提取到可用的 B 站音频流地址")
	}
	return out, resolvedCID, nil
}

func isUnsupportedAudioCodec(item dashAudioItem) bool {
	// Deprioritize Dolby E-AC-3 (30250 / ec-3) so pure-Go AAC/MP4/FLAC/MP3 decoders always win.
	if item.ID == 30250 {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(item.Codecs))
	return strings.HasPrefix(lower, "ec-3") || strings.HasPrefix(lower, "ac-3")
}

func setBiliHeaders(req *http.Request) {
	req.Header.Set("Referer", biliRefererHeader)
	req.Header.Set("Origin", biliOriginHeader)
	req.Header.Set("User-Agent", netutil.DefaultUserAgent)
}

func (g *biliMediaGateway) handleAudioStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	bvid := strings.TrimSpace(r.URL.Query().Get("bvid"))
	if !isValidBVID(bvid) {
		http.Error(w, "无效的 BVID", http.StatusBadRequest)
		return
	}
	var cid int64
	if rawCID := strings.TrimSpace(r.URL.Query().Get("cid")); rawCID != "" {
		if n, err := strconv.ParseInt(rawCID, 10, 64); err == nil && n > 0 {
			cid = n
		}
	}

	candidates, _, err := g.resolveAudioStreamURLs(r.Context(), bvid, cid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	var lastErr error

	for _, streamURL := range candidates {
		req, reqErr := http.NewRequestWithContext(r.Context(), r.Method, streamURL, nil)
		if reqErr != nil {
			lastErr = reqErr
			continue
		}
		setBiliHeaders(req)
		if rangeHdr != "" {
			req.Header.Set("Range", rangeHdr)
		}

		resp, doErr := g.clientForAudioURL(streamURL).Do(req)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			lastErr = fmt.Errorf("upstream status %d", resp.StatusCode)
			_ = resp.Body.Close()
			continue
		}

		for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
			if v := resp.Header.Get(h); v != "" {
				w.Header().Set(h, v)
			}
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "audio/mp4")
		}
		w.Header().Set("Cache-Control", "private, no-store")
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
		_ = resp.Body.Close()
		return
	}

	msg := "音频流上游暂时不可用"
	if lastErr != nil {
		msg = lastErr.Error()
	}
	http.Error(w, msg, http.StatusBadGateway)
}
