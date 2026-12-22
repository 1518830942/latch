package netutil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/netproxy"
)

func clearAllProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"HTTP_PROXY", "http_proxy",
		"HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy",
		"NO_PROXY", "no_proxy",
	} {
		t.Setenv(k, "")
	}
}

func withSystemProxyHook(t *testing.T, fn func(*url.URL) *url.URL) {
	t.Helper()
	hookMu.Lock()
	prev := systemProxyFunc
	systemProxyFunc = fn
	hookMu.Unlock()
	t.Cleanup(func() {
		hookMu.Lock()
		systemProxyFunc = prev
		hookMu.Unlock()
	})
}

func withLookupIPHook(t *testing.T, fn func(context.Context, string) ([]net.IPAddr, error)) {
	t.Helper()
	hookMu.Lock()
	prev := lookupIPFunc
	lookupIPFunc = fn
	hookMu.Unlock()
	t.Cleanup(func() {
		hookMu.Lock()
		lookupIPFunc = prev
		hookMu.Unlock()
		sharedDirectTransport.CloseIdleConnections()
		sharedStreamDirectTransport.CloseIdleConnections()
	})
}

func TestMatchDomainAndDomesticRouting(t *testing.T) {
	cases := []struct {
		host   string
		domain string
		want   bool
	}{
		{"douyin.com", "douyin.com", true},
		{"v.douyin.com", "douyin.com", true},
		{"V.DOUYIN.COM:443", "douyin.com", true},
		{"v.douyin.com.", "douyin.com.", true},
		{"douyin.com.evil.com", "douyin.com", false},
		{"notdouyin.com", "douyin.com", false},
		{"evil-douyin.com", "douyin.com", false},
		{"example.cn", ".cn", true},
		{"sub.gov.cn:8443", ".cn", true},
		{"cn", ".cn", false},
		{"", "douyin.com", false},
		{"douyin.com", "", false},
	}
	for _, tc := range cases {
		if got := MatchDomain(tc.host, tc.domain); got != tc.want {
			t.Errorf("MatchDomain(%q, %q) = %v, want %v", tc.host, tc.domain, got, tc.want)
		}
	}

	domesticURLs := []string{
		"https://www.bilibili.com/video/BV1xx411c7mD",
		"https://b23.tv/abcdef",
		"https://i0.hdslb.com/bfs/music/1.jpg",
		"https://upos-sz-mirrorcos.bilivideo.com/upgcxcode/stream.m4s",
		"https://xy123.mcdn.bilivideo.cn:4483/stream.m4s",
		"https://upos-hz-mirrorakam.akamaized.net/upgcxcode/stream.m4s",
		"https://v.douyin.com/iYabc12/",
		"https://www.iesdouyin.com/share/video/123/",
		"https://zhuanlan.zhihu.com/p/123456",
		"https://pic1.zhimg.com/v2-abc.jpg",
		"https://www.xiaohongshu.com/explore/66aabb",
		"http://xhslink.com/a/AbCdEf",
		"https://sns-img-bd.xhscdn.com/1.webp",
		"https://music.163.com/song?id=1",
		"https://www.gov.cn/index.htm",
	}
	for _, u := range domesticURLs {
		if !IsDomesticURL(u) {
			t.Errorf("IsDomesticURL(%q) = false, want true", u)
		}
	}

	overseasOrInvalid := []string{
		"https://api.github.com/repos/1518830942/latch/releases/latest",
		"https://douyin.com.evil.com/phish",
		"https://bilibili.com.attacker.org/video",
		"javascript:alert(1)",
		"not-a-url",
	}
	for _, u := range overseasOrInvalid {
		if IsDomesticURL(u) {
			t.Errorf("IsDomesticURL(%q) = true, want false", u)
		}
	}
}

func TestResolveOverseasProxy_SystemFallbackWithNoProxySet(t *testing.T) {
	clearAllProxyEnv(t)
	// Reproduce GUI double-click launch environment where HTTP(S)_PROXY is absent
	// while NO_PROXY=localhost exists in the environment.
	t.Setenv("NO_PROXY", "localhost,127.0.0.1")

	var systemCalls atomic.Int32
	fakeSysProxy, err := url.Parse("http://127.0.0.1:7897")
	if err != nil {
		t.Fatal(err)
	}
	withSystemProxyHook(t, func(target *url.URL) *url.URL {
		systemCalls.Add(1)
		// Also invoke real netproxy.System to ensure zero panic/error on real OS API.
		_ = netproxy.System(target)
		return fakeSysProxy
	})

	// 1. Overseas request MUST invoke netproxy.System even though NO_PROXY is set.
	overseasReq, err := http.NewRequest(http.MethodGet, "https://api.github.com/releases/latest", nil)
	if err != nil {
		t.Fatal(err)
	}
	gotProxy, err := ResolveOverseasProxy(overseasReq)
	if err != nil {
		t.Fatalf("ResolveOverseasProxy overseas error: %v", err)
	}
	if gotProxy == nil || gotProxy.String() != fakeSysProxy.String() {
		t.Fatalf("ResolveOverseasProxy overseas = %v, want %v", gotProxy, fakeSysProxy)
	}
	if systemCalls.Load() != 1 {
		t.Fatalf("systemProxyFunc call count = %d, want 1", systemCalls.Load())
	}

	// 2. Domestic request MUST bypass proxy (return nil) even when system proxy is active.
	cnReq, err := http.NewRequest(http.MethodGet, "https://api.bilibili.com/x/web-interface/nav", nil)
	if err != nil {
		t.Fatal(err)
	}
	cnProxy, err := ResolveOverseasProxy(cnReq)
	if err != nil || cnProxy != nil {
		t.Fatalf("ResolveOverseasProxy domestic = (%v, %v), want (nil, nil)", cnProxy, err)
	}

	// 3. Explicit HTTPS_PROXY environment variable overrides system proxy and respects NO_PROXY.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:10809")
	t.Setenv("NO_PROXY", "internal.example.org")

	envProxy, err := ResolveOverseasProxy(overseasReq)
	if err != nil || envProxy == nil || envProxy.String() != "http://127.0.0.1:10809" {
		t.Fatalf("ResolveOverseasProxy explicit env = (%v, %v), want http://127.0.0.1:10809", envProxy, err)
	}
	bypassReq, _ := http.NewRequest(http.MethodGet, "https://api.internal.example.org/v1", nil)
	bypassed, err := ResolveOverseasProxy(bypassReq)
	if err != nil || bypassed != nil {
		t.Fatalf("ResolveOverseasProxy NO_PROXY match = (%v, %v), want (nil, nil)", bypassed, err)
	}

	// 4. ALL_PROXY fallback when HTTP_PROXY / HTTPS_PROXY are unset.
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:7897")
	allProxyURL, err := ResolveOverseasProxy(overseasReq)
	if err != nil || allProxyURL == nil || allProxyURL.String() != "socks5://127.0.0.1:7897" {
		t.Fatalf("ResolveOverseasProxy ALL_PROXY = (%v, %v), want socks5://127.0.0.1:7897", allProxyURL, err)
	}
}

func TestValidatePublicIPAndHost(t *testing.T) {
	blockedIPs := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.255",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
		"198.18.0.1",
		"198.19.255.254",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::127.0.0.1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
		"64:ff9b::127.0.0.1",
		"2002:7f00:0001::1", // 6to4 embedding 127.0.0.1
		"2002:0a00:0001::1", // 6to4 embedding 10.0.0.1
		"2002:a9fe:a9fe::1", // 6to4 embedding 169.254.169.254
		"fc00::1",
		"fd00::1234",
		"fe80::1",
		"fec0::1",
		"ff02::1",
	}
	for _, raw := range blockedIPs {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", raw)
		}
		if err := ValidatePublicIP(ip); err == nil {
			t.Errorf("ValidatePublicIP(%q) = nil, want non-nil SSRF block error", raw)
		}
	}

	allowedIPs := []string{
		"1.1.1.1",
		"8.8.8.8",
		"223.5.5.5",
		"172.15.255.254",
		"172.32.0.1",
		"198.17.255.254",
		"198.20.0.1",
		"2606:4700:4700::1111",
		"2002:0808:0808::1", // 6to4 embedding 8.8.8.8
	}
	for _, raw := range allowedIPs {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("failed to parse test IP %q", raw)
		}
		if err := ValidatePublicIP(ip); err != nil {
			t.Errorf("ValidatePublicIP(%q) = %v, want nil", raw, err)
		}
	}

	blockedHosts := []string{
		"",
		".",
		"localhost",
		"LOCALHOST:8080",
		"api.localhost",
		"api.localhost.",
		"nas.local",
		"nas.local:5000",
		"127.0.0.1",
		"127.0.0.1.",
		"127.0.0.1.:8080",
		"127.1",
		"0177.0.0.1",
		"2130706433",
		"0x7f000001",
		"[::1]",
		"[::1]:8080",
		"fe80::1%lo0",
		"[fe80::1%lo0]:80",
		"[2002:7f00:0001::1]:443",
		"169.254.169.254",
		"198.18.0.10",
	}
	for _, h := range blockedHosts {
		if err := ValidatePublicHost(h); err == nil {
			t.Errorf("ValidatePublicHost(%q) = nil, want error", h)
		}
	}

	allowedHosts := []string{
		"github.com",
		"api.github.com:443",
		"v.douyin.com.",
		"music.163.com",
		"8.8.8.8:443",
		"[2606:4700:4700::1111]:443",
	}
	for _, h := range allowedHosts {
		if err := ValidatePublicHost(h); err != nil {
			t.Errorf("ValidatePublicHost(%q) = %v, want nil", h, err)
		}
	}
}

func TestSSRFDirectRebindingAndFakeIPProxyCompatibility(t *testing.T) {
	clearAllProxyEnv(t)

	// 1. DirectClient blocks DNS rebinding when domain resolves to loopback or dual-record private IP.
	withLookupIPHook(t, func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "rebind.attacker.example" {
			return []net.IPAddr{
				{IP: net.ParseIP("8.8.8.8")},
				{IP: net.ParseIP("127.0.0.1")},
			}, nil
		}
		// Simulate Clash Fake-IP local DNS returning 198.18.0.25 for overseas hosts.
		return []net.IPAddr{{IP: net.ParseIP("198.18.0.25")}}, nil
	})

	direct := DirectClient(3 * time.Second)
	if _, err := direct.Get("http://rebind.attacker.example/secret"); !errors.Is(err, ErrPrivateOrInvalidIP) {
		t.Fatalf("DirectClient DNS rebinding err = %v, want ErrPrivateOrInvalidIP", err)
	}
	if _, err := direct.Get("http://127.0.0.1.:8080/secret"); !errors.Is(err, ErrPrivateOrInvalidHost) && !errors.Is(err, ErrPrivateOrInvalidIP) {
		t.Fatalf("DirectClient trailing-dot loopback err = %v, want SSRF block", err)
	}

	// 2. Spin up a local HTTP proxy server (simulating Clash/Surge at 127.0.0.1:7897).
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotUA := r.Header.Get("User-Agent"); gotUA != DefaultUserAgent {
			t.Errorf("User-Agent = %q, want %q", gotUA, DefaultUserAgent)
		}
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "proxied-overseas-ok")
		case "/redirect-loopback":
			http.Redirect(w, r, "http://127.0.0.1:9999/internal-admin", http.StatusFound)
		case "/redirect-trailing-dot":
			http.Redirect(w, r, "http://127.0.0.1.:9999/internal-admin", http.StatusFound)
		case "/redirect-file":
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		case "/redirect-chain":
			step := r.URL.Query().Get("n")
			next := fmt.Sprintf("http://overseas.example.org/redirect-chain?n=%s1", step)
			http.Redirect(w, r, next, http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)

	smart := SmartClient(5 * time.Second)

	// Fake-IP local DNS (198.18.0.25) MUST NOT block overseas request routed via proxy!
	resp, err := smart.Get("http://overseas.example.org/ok")
	if err != nil {
		t.Fatalf("SmartClient overseas via Fake-IP proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "proxied-overseas-ok" {
		t.Fatalf("SmartClient body = %q, want proxied-overseas-ok", string(body))
	}

	// StreamClient MUST have Timeout == 0 and also succeed via proxy.
	stream := StreamClient()
	if stream.Timeout != 0 {
		t.Fatalf("StreamClient().Timeout = %v, want 0", stream.Timeout)
	}
	streamResp, err := stream.Get("http://overseas.example.org/ok")
	if err != nil {
		t.Fatalf("StreamClient overseas request failed: %v", err)
	}
	_ = streamResp.Body.Close()

	// 302 redirect from public overseas URL to http://127.0.0.1:9999 MUST be blocked!
	if _, err := smart.Get("http://overseas.example.org/redirect-loopback"); err == nil {
		t.Fatal("SmartClient 302 redirect to 127.0.0.1 succeeded, want SSRF error")
	}
	if _, err := smart.Get("http://overseas.example.org/redirect-trailing-dot"); err == nil {
		t.Fatal("SmartClient 302 redirect to 127.0.0.1. succeeded, want SSRF error")
	}
	if _, err := smart.Get("http://overseas.example.org/redirect-file"); !errors.Is(err, ErrDisallowedScheme) {
		t.Fatalf("SmartClient 302 redirect to file:// err = %v, want ErrDisallowedScheme", err)
	}
	if _, err := smart.Get("http://overseas.example.org/redirect-chain?n=1"); !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("SmartClient >8 redirects err = %v, want ErrTooManyRedirects", err)
	}

	// Even with HTTP_PROXY set, direct literal requests to localhost / private IPs MUST fail immediately.
	if _, err := smart.Get("http://localhost:8080/admin"); err == nil {
		t.Fatal("SmartClient allowed localhost request through proxy")
	}
	if _, err := smart.Get("http://192.168.1.1/router"); err == nil {
		t.Fatal("SmartClient allowed private IP request through proxy")
	}
}

func TestLoopbackTestClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/escape" {
			http.Redirect(w, r, "https://example.com/", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "local-media-ok")
	}))
	defer srv.Close()

	client := NewLoopbackTestClient(3 * time.Second)
	resp, err := client.Get(srv.URL + "/icon.png")
	if err != nil {
		t.Fatalf("NewLoopbackTestClient local request failed: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(data) != "local-media-ok" {
		t.Fatalf("loopback body = %q, want local-media-ok", string(data))
	}

	if _, err := client.Get("http://8.8.8.8/"); !errors.Is(err, ErrNonLoopbackTarget) {
		t.Fatalf("NewLoopbackTestClient external IP err = %v, want ErrNonLoopbackTarget", err)
	}
	if _, err := client.Get(srv.URL + "/escape"); !errors.Is(err, ErrNonLoopbackTarget) {
		t.Fatalf("NewLoopbackTestClient external redirect err = %v, want ErrNonLoopbackTarget", err)
	}
}

func TestShareURLParsingAndCanonicalization(t *testing.T) {
	// 1. Zero-space Douyin share command
	douyinCopy := "7.46 复制打开抖音，看看【作品】https://v.douyin.com/iYabc12/长按复制此条消息"
	urls := ExtractURLs(douyinCopy)
	if len(urls) != 1 || urls[0] != "https://v.douyin.com/iYabc12/" {
		t.Fatalf("ExtractURLs(douyinCopy) = %#v, want [\"https://v.douyin.com/iYabc12/\"]", urls)
	}
	gotURL, platform, hint, ok := DetectCNShareCopy(douyinCopy)
	if !ok || platform != PlatformDouyin || gotURL != "https://v.douyin.com/iYabc12/" {
		t.Fatalf("DetectCNShareCopy(douyinCopy) = (%q, %q, %q, %v)", gotURL, platform, hint, ok)
	}
	if !utf8.ValidString(hint) || strings.Contains(hint, "长按复制") || strings.Contains(hint, "复制打开抖音") {
		t.Fatalf("DetectCNShareCopy hint retained boilerplate: %q", hint)
	}

	// 2. Rich Douyin share copy with title
	douyinTitled := "4.89 W@S.lp 08/24 uGi:/ 复制打开抖音，看看【架构师老王的作品】Go 并发性能调优实战 https://v.douyin.com/iYxyz99/?vd_source=abc#top 长按复制此条消息，打开抖音搜索，查看TA的更多作品。"
	u2, p2, h2, ok2 := DetectCNShareCopy(douyinTitled)
	if !ok2 || p2 != PlatformDouyin || u2 != "https://v.douyin.com/iYxyz99/" {
		t.Fatalf("DetectCNShareCopy(douyinTitled) = (%q, %q, %q, %v)", u2, p2, h2, ok2)
	}
	if !strings.Contains(h2, "Go 并发性能调优实战") || strings.Contains(h2, "长按复制") {
		t.Fatalf("unexpected cleaned Douyin titleHint: %q", h2)
	}

	// 3. Xiaohongshu & Zhihu
	xhsCopy := "周末徒步攻略｜莫干山冷门路线 http://xhslink.com/a/AbCdEfGh，复制本条信息，打开【小红书】App查看精彩内容！"
	u3, p3, h3, ok3 := DetectCNShareCopy(xhsCopy)
	if !ok3 || p3 != PlatformXiaohongshu || u3 != "http://xhslink.com/a/AbCdEfGh" || !strings.Contains(h3, "莫干山") {
		t.Fatalf("DetectCNShareCopy(xhs) = (%q, %q, %q, %v)", u3, p3, h3, ok3)
	}

	zhihuCopy := "深入剖析 SQLite WAL 机制 https://zhuanlan.zhihu.com/p/987654?utm_source=wechat_session&utm_medium=social#section1 分享自知乎"
	u4, p4, h4, ok4 := DetectCNShareCopy(zhihuCopy)
	if !ok4 || p4 != PlatformZhihu || u4 != "https://zhuanlan.zhihu.com/p/987654" || !strings.Contains(h4, "SQLite WAL") {
		t.Fatalf("DetectCNShareCopy(zhihu) = (%q, %q, %q, %v)", u4, p4, h4, ok4)
	}

	// 4. Spoofed domain rejection (douyin.com.evil.com)
	spoofCopy := "7.46 复制打开抖音 https://douyin.com.evil.com/iYabc12/长按复制此条消息"
	if got := DetectCNPlatform("https://douyin.com.evil.com/iYabc12/"); got != PlatformOther {
		t.Fatalf("DetectCNPlatform(spoof) = %q, want %q", got, PlatformOther)
	}
	if _, _, _, spoofOK := DetectCNShareCopy(spoofCopy); spoofOK {
		t.Fatal("DetectCNShareCopy accepted spoofed domain douyin.com.evil.com")
	}

	// 5. Wikipedia balanced parentheses inside surrounding parens & Chinese punctuation
	wikiText := "详见条目 (https://en.wikipedia.org/wiki/Go_(programming_language))，以及 https://en.wikipedia.org/wiki/Fork_(system_call)。"
	wikiURLs := ExtractURLs(wikiText)
	if len(wikiURLs) != 2 ||
		wikiURLs[0] != "https://en.wikipedia.org/wiki/Go_(programming_language)" ||
		wikiURLs[1] != "https://en.wikipedia.org/wiki/Fork_(system_call)" {
		t.Fatalf("ExtractURLs(wikiText) = %#v", wikiURLs)
	}

	// 6. IsValidHTTPURL edge cases
	validURLs := []string{
		"HTTPS://Example.COM:443/path?a=1",
		"HTTP://[2001:db8::1]:8080/test",
		"https://example.com/hello%20world/%E4%B8%AD%E6%96%87",
	}
	for _, v := range validURLs {
		if !IsValidHTTPURL(v) {
			t.Errorf("IsValidHTTPURL(%q) = false, want true", v)
		}
	}

	invalidURLs := []string{
		"",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"ftp://example.com/file",
		"https://example.com/has space",
		"https://example.com/line\nbreak",
		"https://example.com/bad%ZZhex",
		"https://example.com/nonutf8/%FF%FE",
		"https://example.com/truncated/%E4%B8",
		"https://example.com/nul/%00byte",
		"http:///missing-host",
	}
	for _, inv := range invalidURLs {
		if IsValidHTTPURL(inv) {
			t.Errorf("IsValidHTTPURL(%q) = true, want false", inv)
		}
	}

	// 7. CanonicalizeURL tracking removal, query sorting, and idempotency
	dirty := "HTTPS://WWW.XiaoHongShu.COM.:443/explore/66aabb?z=9&utm_source=copy&xsec_token=sec123&xsec_source=pc&a=1&xhsshare=CopyLink&spm_id_from=333.999&app_platform=ios&share_source=wechat&from_source=web#comments"
	c1, err := CanonicalizeURL(dirty)
	if err != nil {
		t.Fatalf("CanonicalizeURL error: %v", err)
	}
	wantCanon := "https://www.xiaohongshu.com/explore/66aabb?a=1&z=9"
	if c1 != wantCanon {
		t.Fatalf("CanonicalizeURL = %q, want %q", c1, wantCanon)
	}
	c2, err := CanonicalizeURL(c1)
	if err != nil || c2 != c1 {
		t.Fatalf("CanonicalizeURL not idempotent: c1=%q, c2=%q, err=%v", c1, c2, err)
	}
}

func FuzzExtractAndCanonicalizeURL(f *testing.F) {
	seeds := []string{
		"7.46 复制打开抖音，看看【作品】https://v.douyin.com/iYabc12/长按复制此条消息",
		"https://douyin.com.evil.com/fake?utm_source=1&b=2&a=1#frag",
		"(see https://en.wikipedia.org/wiki/Go_(programming_language))",
		"HTTP://[2001:0DB8::1]:080/a%20b?z=1&a=2&spm=1.2#hash",
		"http://[::ffff:8.8.8.8]:80/test%27s",
		"https://example.com/%FF%FE",
		"https://example.com/%E4%B8%AD?q=%E6%96%87&vd_source=xyz",
		"javascript:https://zhihu.com/p/123",
		"http://xhslink.com/a/123\"<>'长按复制",
		"http://example.com.:8080//double//slash?a=2&a=1&utm_campaign=x",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		urls := ExtractURLs(input)
		for _, u := range urls {
			if !utf8.ValidString(u) {
				t.Fatalf("ExtractURLs returned invalid UTF-8: %q", u)
			}
			if !IsValidHTTPURL(u) {
				t.Fatalf("ExtractURLs returned URL rejected by IsValidHTTPURL: %q", u)
			}
			c1, err := CanonicalizeURL(u)
			if err != nil {
				t.Fatalf("CanonicalizeURL failed on extracted valid URL %q: %v", u, err)
			}
			if !utf8.ValidString(c1) || !IsValidHTTPURL(c1) {
				t.Fatalf("CanonicalizeURL produced invalid URL %q from %q", c1, u)
			}
			c2, err := CanonicalizeURL(c1)
			if err != nil {
				t.Fatalf("second CanonicalizeURL failed on %q: %v", c1, err)
			}
			if c1 != c2 {
				t.Fatalf("CanonicalizeURL idempotency violation: c1=%q != c2=%q (from %q)", c1, c2, u)
			}
		}

		if c1, err := CanonicalizeURL(input); err == nil {
			if !utf8.ValidString(c1) || !IsValidHTTPURL(c1) {
				t.Fatalf("CanonicalizeURL accepted raw input %q into invalid %q", input, c1)
			}
			c2, err2 := CanonicalizeURL(c1)
			if err2 != nil || c1 != c2 {
				t.Fatalf("direct CanonicalizeURL idempotency violation: c1=%q, c2=%q, err=%v", c1, c2, err2)
			}
		}

		gotURL, platform, hint, ok := DetectCNShareCopy(input)
		if !utf8.ValidString(gotURL) || !utf8.ValidString(hint) {
			t.Fatalf("DetectCNShareCopy returned non-UTF-8 strings: url=%q hint=%q", gotURL, hint)
		}
		if ok {
			if platform != PlatformDouyin && platform != PlatformZhihu && platform != PlatformXiaohongshu {
				t.Fatalf("DetectCNShareCopy returned unexpected platform %q", platform)
			}
			if !IsValidHTTPURL(gotURL) {
				t.Fatalf("DetectCNShareCopy returned invalid URL %q", gotURL)
			}
		}
	})
}

func TestTUNFakeIPDomesticDirectDNSBypassAndPureTUNCompatibility(t *testing.T) {
	clearAllProxyEnv(t)
	withSystemProxyHook(t, func(*url.URL) *url.URL { return nil }) // pure TUN mode (no HTTP system proxy)

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "host="+r.Host)
	}))
	defer targetSrv.Close()
	srvAddr := strings.TrimPrefix(targetSrv.URL, "http://")

	var dialedAddrs []string
	hookMu.Lock()
	prevDirectLookup := directPublicLookupFunc
	prevDial := rawDialContextFunc
	directPublicLookupFunc = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "api.bilibili.com" {
			return []net.IPAddr{{IP: net.ParseIP("119.29.29.29")}}, nil
		}
		// Simulate UDP :53 also intercepted by TUN returning Fake-IP
		return []net.IPAddr{{IP: net.ParseIP("198.18.0.66")}}, nil
	}
	rawDialContextFunc = func(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
		dialedAddrs = append(dialedAddrs, address)
		return d.DialContext(ctx, network, srvAddr)
	}
	hookMu.Unlock()
	t.Cleanup(func() {
		hookMu.Lock()
		directPublicLookupFunc = prevDirectLookup
		rawDialContextFunc = prevDial
		hookMu.Unlock()
		sharedDirectTransport.CloseIdleConnections()
	})

	withLookupIPHook(t, func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "tun-gateway.attacker.example":
			return []net.IPAddr{{IP: net.ParseIP("198.18.0.1")}}, nil
		default:
			return []net.IPAddr{{IP: net.ParseIP("198.18.0.42")}}, nil
		}
	})

	smart := SmartClient(4 * time.Second)

	// 1. Domestic domain under Fake-IP OS DNS resolves true mainland public IP via directPublicLookupFunc.
	resp, err := smart.Get("http://api.bilibili.com/x/web-interface/nav")
	if err != nil {
		t.Fatalf("domestic request under TUN Fake-IP failed: %v", err)
	}
	_ = resp.Body.Close()
	if len(dialedAddrs) == 0 || dialedAddrs[len(dialedAddrs)-1] != "119.29.29.29:80" {
		t.Fatalf("expected true direct public IP dial 119.29.29.29:80, got %v", dialedAddrs)
	}

	// 2. Domestic domain when UDP :53 is also TUN-intercepted AND overseas domain in pure-TUN mode succeed on port 80/443.
	for _, u := range []string{"http://v.douyin.com/iRNBho6u/", "http://api.github.com/repos/1518830942/latch/releases/latest"} {
		r2, err2 := smart.Get(u)
		if err2 != nil {
			t.Fatalf("pure-TUN Fake-IP request %s failed: %v", u, err2)
		}
		_ = r2.Body.Close()
	}

	// 3. Security invariants: literal Fake-IP URL, TUN gateway 198.18.0.1, and non-web port :9090 MUST all fail closed!
	if _, err := smart.Get("http://198.18.0.42/secret"); err == nil {
		t.Fatal("literal http://198.18.0.42/ URL must be rejected")
	}
	if _, err := smart.Get("http://tun-gateway.attacker.example/dns-admin"); !errors.Is(err, ErrPrivateOrInvalidIP) {
		t.Fatalf("TUN gateway 198.18.0.1 must be blocked, got err=%v", err)
	}
	if _, err := smart.Get("http://api.github.com:9090/clash-controller"); !errors.Is(err, ErrPrivateOrInvalidIP) {
		t.Fatalf("Fake-IP on non-standard port :9090 must be blocked, got err=%v", err)
	}
}
