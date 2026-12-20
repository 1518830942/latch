package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/netproxy"
	"golang.org/x/net/http/httpproxy"
)

// DefaultUserAgent is the unified desktop browser User-Agent attached to outbound HTTP requests.
const DefaultUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

const (
	maxRedirects               = 8
	defaultDialTimeout         = 10 * time.Second
	defaultKeepAlive           = 30 * time.Second
	defaultTLSHandshakeTimeout = 10 * time.Second
	streamHeaderTimeout        = 20 * time.Second
	defaultIdleConnTimeout     = 90 * time.Second
)

var (
	// ErrDisallowedScheme indicates a non-HTTP(S) URL scheme.
	ErrDisallowedScheme = errors.New("仅支持 http 或 https 协议")
	// ErrPrivateOrInvalidHost indicates a blocked loopback, private, or invalid target host.
	ErrPrivateOrInvalidHost = errors.New("禁止访问本地回环、内网或非法主机地址")
	// ErrPrivateOrInvalidIP indicates a non-public IP address blocked by anti-SSRF policy.
	ErrPrivateOrInvalidIP = errors.New("禁止连接非公网 IP 地址")
	// ErrTooManyRedirects indicates the HTTP redirect chain exceeded maxRedirects.
	ErrTooManyRedirects = errors.New("重定向次数超过安全上限")
	// ErrNonLoopbackTarget indicates NewLoopbackTestClient attempted to dial a non-loopback address.
	ErrNonLoopbackTarget = errors.New("本地回环客户端禁止访问外部地址")
)

// domesticDomains lists mainland China domains and CDNs (plus Bilibili overseas/mirror stream CDN)
// that should always connect directly without going through an overseas proxy.
var domesticDomains = []string{
	"bilibili.com",
	"b23.tv",
	"hdslb.com",
	"biliapi.net",
	"bilivideo.com",
	"bilivideo.cn",
	"akamaized.net",
	"douyin.com",
	"iesdouyin.com",
	"douyincdn.com",
	"byteimg.com",
	"zhihu.com",
	"zhimg.com",
	"xiaohongshu.com",
	"xhscdn.com",
	"xhslink.com",
	"qq.com",
	"myqcloud.com",
	"wechat.com",
	"163.com",
	"126.net",
	"126.com",
	"127.net",
	"baidu.com",
	"bdstatic.com",
	"alicdn.com",
	"aliyun.com",
	"aliyuncs.com",
	"taobao.com",
	"tmall.com",
	"weibo.com",
	"weibocdn.com",
	"jd.com",
	"360buyimg.com",
	"gitee.com",
	"sspai.com",
	"douban.com",
	"doubanio.com",
}

var proxyEnvVars = [...]string{
	"HTTP_PROXY",
	"http_proxy",
	"HTTPS_PROXY",
	"https_proxy",
	"ALL_PROXY",
	"all_proxy",
}

var (
	hookMu                 sync.RWMutex
	systemProxyFunc        = netproxy.System
	lookupIPFunc           = defaultOSLookupIP
	directPublicLookupFunc = defaultDirectPublicLookupIP
	rawDialContextFunc     = func(ctx context.Context, dialer *net.Dialer, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, address)
	}
)

var directPublicDNSResolver = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 1200 * time.Millisecond}
		return d.DialContext(ctx, "udp", "223.5.5.5:53")
	},
}

func defaultOSLookupIP(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

func defaultDirectPublicLookupIP(ctx context.Context, host string) ([]net.IPAddr, error) {
	subCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	return directPublicDNSResolver.LookupIPAddr(subCtx, host)
}

type proxyURLContextKey struct{}

// MatchDomain reports whether host equals domain or is a subdomain of domain.
// Matching is case-insensitive, strips any port and trailing dots, and enforces
// strict label boundaries (e.g. "v.douyin.com" matches "douyin.com", whereas
// "douyin.com.evil.com" does not). If domain starts with ".", only subdomains match.
func MatchDomain(host, domain string) bool {
	cleanHost, err := stripHostPortAndTrailingDots(strings.TrimSpace(host), true)
	if err != nil || cleanHost == "" {
		return false
	}
	rawDomain := strings.TrimSpace(domain)
	if rawDomain == "" {
		return false
	}
	subdomainOnly := strings.HasPrefix(rawDomain, ".")
	cleanDomain := strings.TrimLeft(strings.TrimRight(strings.ToLower(rawDomain), "."), ".")
	if cleanDomain == "" {
		return false
	}
	cleanHost = strings.ToLower(cleanHost)
	if !subdomainOnly && cleanHost == cleanDomain {
		return true
	}
	return strings.HasSuffix(cleanHost, "."+cleanDomain)
}

// IsDomesticHost reports whether host belongs to a mainland China domain (including .cn)
// or a direct-routed media CDN.
func IsDomesticHost(host string) bool {
	cleanHost, err := stripHostPortAndTrailingDots(strings.TrimSpace(host), true)
	if err != nil || cleanHost == "" {
		return false
	}
	if MatchDomain(cleanHost, ".cn") {
		return true
	}
	for _, d := range domesticDomains {
		if MatchDomain(cleanHost, d) {
			return true
		}
	}
	return false
}

// IsDomesticURL reports whether rawURL is a valid HTTP(S) URL targeting a domestic host.
func IsDomesticURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if !IsValidHTTPURL(trimmed) {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return false
	}
	return IsDomesticHost(u.Host)
}

// ResolveOverseasProxy resolves the outbound proxy for req:
//  1. Domestic hosts and loopback hosts always connect directly (nil, nil).
//  2. When HTTP_PROXY, HTTPS_PROXY, or ALL_PROXY (or lowercase) is explicitly non-empty,
//     environment proxy rules apply (respecting NO_PROXY).
//  3. Otherwise (even when NO_PROXY is set alone in the environment), the operating
//     system proxy settings are queried via mygo/netproxy.System(req.URL).
func ResolveOverseasProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := req.URL.Host
	if host == "" {
		host = req.URL.Hostname()
	}
	if IsDomesticHost(host) || isLoopbackHost(host) {
		return nil, nil
	}

	if hasExplicitProxyEnv() {
		cfg := httpproxy.FromEnvironment()
		if allProxy := firstNonEmptyEnv("ALL_PROXY", "all_proxy"); allProxy != "" {
			if strings.TrimSpace(cfg.HTTPProxy) == "" {
				cfg.HTTPProxy = allProxy
			}
			if strings.TrimSpace(cfg.HTTPSProxy) == "" {
				cfg.HTTPSProxy = allProxy
			}
		}
		return cfg.ProxyFunc()(req.URL)
	}

	hookMu.RLock()
	sysProxy := systemProxyFunc
	hookMu.RUnlock()

	return sysProxy(req.URL), nil
}

func hasExplicitProxyEnv() bool {
	for _, key := range proxyEnvVars {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func isLoopbackHost(rawHost string) bool {
	clean, err := stripHostPortAndTrailingDots(strings.TrimSpace(rawHost), true)
	if err != nil || clean == "" {
		return false
	}
	lower := strings.ToLower(clean)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	if ip := net.ParseIP(clean); ip != nil {
		if ip4 := extractEmbeddedIPv4(ip); ip4 != nil {
			return ip4.IsLoopback()
		}
		return ip.IsLoopback()
	}
	return false
}

// ValidatePublicIP verifies that ip is a globally routable public IPv4 or IPv6 address.
// It rejects unspecified, loopback, RFC1918/ULA private, link-local / cloud metadata,
// multicast, CGNAT (100.64.0.0/10), benchmarking / Fake-IP (198.18.0.0/15), reserved,
// and IPv6 transition addresses (IPv4-mapped, IPv4-compatible, NAT64, 6to4 2002::/16,
// Teredo 2001::/32, ISATAP) that embed non-public IPv4 targets.
func ValidatePublicIP(ip net.IP) error {
	if len(ip) == 0 {
		return fmt.Errorf("%w: empty IP", ErrPrivateOrInvalidIP)
	}

	if ip4 := ip.To4(); ip4 != nil {
		return validatePublicIPv4(ip4)
	}

	ip16 := ip.To16()
	if ip16 == nil || len(ip) != net.IPv6len {
		return fmt.Errorf("%w: malformed IP %q", ErrPrivateOrInvalidIP, ip.String())
	}

	if ip16.IsUnspecified() ||
		ip16.IsLoopback() ||
		ip16.IsPrivate() ||
		ip16.IsLinkLocalUnicast() ||
		ip16.IsLinkLocalMulticast() ||
		ip16.IsInterfaceLocalMulticast() ||
		ip16.IsMulticast() {
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip16.String())
	}

	// Deprecated site-local fec0::/10.
	if ip16[0] == 0xfe && (ip16[1]&0xc0) == 0xc0 {
		return fmt.Errorf("%w: site-local %s", ErrPrivateOrInvalidIP, ip16.String())
	}
	// Discard-only prefix 100::/64 (RFC 6666).
	if ip16[0] == 0x01 && ip16[1] == 0x00 &&
		ip16[2] == 0 && ip16[3] == 0 && ip16[4] == 0 && ip16[5] == 0 && ip16[6] == 0 && ip16[7] == 0 {
		return fmt.Errorf("%w: discard prefix %s", ErrPrivateOrInvalidIP, ip16.String())
	}

	if embedded := extractEmbeddedIPv4(ip16); embedded != nil {
		if err := validatePublicIPv4(embedded); err != nil {
			return fmt.Errorf("%w: embedded IPv4 in %s", ErrPrivateOrInvalidIP, ip16.String())
		}
	}

	return nil
}

func validatePublicIPv4(ip4 net.IP) error {
	b0, b1, b2 := ip4[0], ip4[1], ip4[2]
	switch {
	case b0 == 0: // 0.0.0.0/8 ("This network" / Unspecified)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 10: // 10.0.0.0/8 (Private)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 100 && (b1&0xc0) == 64: // 100.64.0.0/10 (CGNAT)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 127: // 127.0.0.0/8 (Loopback)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 169 && b1 == 254: // 169.254.0.0/16 (Link-Local / Cloud Metadata)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 172 && (b1&0xf0) == 16: // 172.16.0.0/12 (Private)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 192 && b1 == 0 && b2 == 0: // 192.0.0.0/24 (IETF Protocol Assignments)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 192 && b1 == 168: // 192.168.0.0/16 (Private)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case b0 == 198 && (b1&0xfe) == 18: // 198.18.0.0/15 (Benchmarking / Fake-IP)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case (b0 & 0xf0) == 224: // 224.0.0.0/4 (Multicast)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	case (b0 & 0xf0) == 240: // 240.0.0.0/4 (Reserved / Broadcast 255.255.255.255)
		return fmt.Errorf("%w: %s", ErrPrivateOrInvalidIP, ip4.String())
	}
	return nil
}

// extractEmbeddedIPv4 extracts an embedded IPv4 address from IPv6 transition mechanisms.
func extractEmbeddedIPv4(ip net.IP) net.IP {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4
	}
	ip16 := ip.To16()
	if ip16 == nil {
		return nil
	}
	// IPv4-compatible IPv6 ::a.b.c.d (::/96)
	if isZeroSlice(ip16[:12]) {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]).To4()
	}
	// IPv4-translated ::ffff:0:a.b.c.d (::ffff:0:0/96)
	if isZeroSlice(ip16[:8]) && ip16[8] == 0xff && ip16[9] == 0xff && ip16[10] == 0 && ip16[11] == 0 {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]).To4()
	}
	// NAT64 well-known prefix 64:ff9b::/96 and local-use 64:ff9b:1::/48
	if ip16[0] == 0x00 && ip16[1] == 0x64 && ip16[2] == 0xff && ip16[3] == 0x9b {
		if isZeroSlice(ip16[4:12]) || (ip16[4] == 0x00 && ip16[5] == 0x01) {
			return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]).To4()
		}
	}
	// 6to4 2002::/16 (embeds IPv4 in bytes 2..5)
	if ip16[0] == 0x20 && ip16[1] == 0x02 {
		return net.IPv4(ip16[2], ip16[3], ip16[4], ip16[5]).To4()
	}
	// Teredo 2001:0000::/32 (obfuscated client IPv4 XOR 0xff in bytes 12..15)
	if ip16[0] == 0x20 && ip16[1] == 0x01 && ip16[2] == 0x00 && ip16[3] == 0x00 {
		return net.IPv4(ip16[12]^0xff, ip16[13]^0xff, ip16[14]^0xff, ip16[15]^0xff).To4()
	}
	// ISATAP ...:0000:5efe:a.b.c.d or ...:0200:5efe:a.b.c.d
	if (ip16[8]&0xfd) == 0x00 && ip16[9] == 0x00 && ip16[10] == 0x5e && ip16[11] == 0xfe {
		return net.IPv4(ip16[12], ip16[13], ip16[14], ip16[15]).To4()
	}
	return nil
}

func isZeroSlice(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// ValidatePublicHost validates a URL host (with optional port, trailing dots, or IPv6 ZoneID),
// rejecting empty hosts, localhost, *.localhost, *.local, obfuscated numeric IPs, and
// non-public literal IP addresses.
func ValidatePublicHost(rawHost string) error {
	if rawHost == "" {
		return fmt.Errorf("%w: empty host", ErrPrivateOrInvalidHost)
	}
	for _, r := range rawHost {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune(`/\@"'<>`, r) {
			return fmt.Errorf("%w: invalid character in host %q", ErrPrivateOrInvalidHost, rawHost)
		}
	}

	host, err := stripHostPortAndTrailingDots(rawHost, true)
	if err != nil || host == "" {
		return fmt.Errorf("%w: %q", ErrPrivateOrInvalidHost, rawHost)
	}

	if ip := net.ParseIP(host); ip != nil {
		return ValidatePublicIP(ip)
	}

	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") || strings.Contains(host, ":") {
		return fmt.Errorf("%w: malformed host %q", ErrPrivateOrInvalidHost, rawHost)
	}

	lower := strings.ToLower(host)
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
		lower == "local" || strings.HasSuffix(lower, ".local") {
		return fmt.Errorf("%w: local host %q", ErrPrivateOrInvalidHost, rawHost)
	}

	// Reject non-standard/obfuscated IPv4 forms (e.g. 127.1, 0177.0.0.1, 2130706433, 0x7f000001).
	// Real DNS TLDs never consist solely of digits or 0x-hex literals.
	if isObfuscatedNumericHost(lower) {
		return fmt.Errorf("%w: numeric host %q", ErrPrivateOrInvalidHost, rawHost)
	}

	return nil
}

func stripHostPortAndTrailingDots(rawHost string, stripZone bool) (string, error) {
	if rawHost == "" {
		return "", errors.New("empty host")
	}
	var host, port string
	if strings.HasPrefix(rawHost, "[") {
		if strings.HasSuffix(rawHost, "]") {
			host = rawHost[1 : len(rawHost)-1]
		} else {
			var err error
			host, port, err = net.SplitHostPort(rawHost)
			if err != nil {
				return "", err
			}
		}
	} else if strings.Count(rawHost, ":") == 1 {
		var err error
		host, port, err = net.SplitHostPort(rawHost)
		if err != nil {
			return "", err
		}
	} else {
		host = rawHost
	}

	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("invalid port")
		}
	}

	if idx := strings.IndexByte(host, '%'); idx >= 0 {
		if !stripZone {
			return "", errors.New("unexpected zone id")
		}
		candidate := host[:idx]
		if net.ParseIP(candidate) == nil {
			return "", errors.New("invalid percent character in hostname")
		}
		host = candidate
	}

	host = strings.TrimRight(host, ".")
	if host == "" {
		return "", errors.New("empty host after stripping dots")
	}
	return host, nil
}

func isObfuscatedNumericHost(lowerHost string) bool {
	lastLabel := lowerHost
	if idx := strings.LastIndexByte(lowerHost, '.'); idx >= 0 {
		lastLabel = lowerHost[idx+1:]
	}
	if lastLabel == "" {
		return true
	}
	if strings.HasPrefix(lastLabel, "0x") && len(lastLabel) > 2 {
		allHex := true
		for i := 2; i < len(lastLabel); i++ {
			c := lastLabel[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				allHex = false
				break
			}
		}
		if allHex {
			return true
		}
	}
	allDigits := true
	for i := 0; i < len(lastLabel); i++ {
		if lastLabel[i] < '0' || lastLabel[i] > '9' {
			allDigits = false
			break
		}
	}
	return allDigits
}

func isTUNFakeIPv4(ip net.IP) bool {
	if len(ip) != net.IPv4len && ip.To4() == nil {
		return false
	}
	// Reject IPv6 transition wrappers carrying 198.18.0.0/15; real Fake-IP DNS returns plain A records.
	if len(ip) == net.IPv6len && !isIPv4MappedIPv6(ip) {
		return false
	}
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 198 && (ip4[1]&0xfe) == 18
}

func isIPv4MappedIPv6(ip net.IP) bool {
	return len(ip) == net.IPv6len && isZeroSlice(ip[:10]) && ip[10] == 0xff && ip[11] == 0xff
}

// isRoutableTUNFakeIPv4 allows Clash/Surge/Mihomo Fake-IP host allocations in 198.18.0.0/15
// while strictly blocking network/TUN-gateway/DNS addresses (198.18.0.0..198.18.0.2) and broadcast.
func isRoutableTUNFakeIPv4(ip net.IP) bool {
	if !isTUNFakeIPv4(ip) {
		return false
	}
	ip4 := ip.To4()
	if ip4[1] == 18 && ip4[2] == 0 && ip4[3] <= 2 {
		return false
	}
	if ip4[1] == 19 && ip4[2] == 255 && ip4[3] == 255 {
		return false
	}
	return true
}

func validateResolvedDomainIP(ip net.IP, port string) error {
	err := ValidatePublicIP(ip)
	if err == nil {
		return nil
	}
	if (port == "80" || port == "443") && isRoutableTUNFakeIPv4(ip) {
		return nil
	}
	return err
}

func hasAnyTUNFakeIP(addrs []net.IPAddr) bool {
	for _, a := range addrs {
		if isTUNFakeIPv4(a.IP) {
			return true
		}
	}
	return false
}

func allStrictlyPublicIPs(addrs []net.IPAddr) bool {
	if len(addrs) == 0 {
		return false
	}
	for _, a := range addrs {
		if ValidatePublicIP(a.IP) != nil {
			return false
		}
	}
	return true
}

func safePublicDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	rawHost, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if err := ValidatePublicHost(rawHost); err != nil {
		return nil, err
	}
	cleanHost, err := stripHostPortAndTrailingDots(rawHost, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPrivateOrInvalidHost, err)
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultKeepAlive,
	}

	hookMu.RLock()
	lookup := lookupIPFunc
	directLookup := directPublicLookupFunc
	dialFn := rawDialContextFunc
	hookMu.RUnlock()

	if ip := net.ParseIP(cleanHost); ip != nil {
		if err := ValidatePublicIP(ip); err != nil {
			return nil, err
		}
		return dialFn(ctx, dialer, network, net.JoinHostPort(ip.String(), port))
	}

	ipAddrs, err := lookup(ctx, cleanHost)
	if err != nil {
		return nil, err
	}
	if len(ipAddrs) == 0 {
		return nil, fmt.Errorf("DNS 未返回任何地址: %s", cleanHost)
	}

	// Under Clash/Surge/Mihomo TUN + Fake-IP mode, OS DNS returns 198.18.x.x even for domestic domains.
	// Try resolving real mainland public IPs via direct public DNS first so domestic traffic connects truly directly.
	if hasAnyTUNFakeIP(ipAddrs) && IsDomesticHost(cleanHost) && directLookup != nil {
		if realAddrs, dErr := directLookup(ctx, cleanHost); dErr == nil && allStrictlyPublicIPs(realAddrs) {
			ipAddrs = realAddrs
		}
	}

	// Validate every resolved IP up front so dual-record DNS rebinding fails closed.
	for _, ipa := range ipAddrs {
		if err := validateResolvedDomainIP(ipa.IP, port); err != nil {
			return nil, err
		}
	}

	var lastErr error
	for _, ipa := range ipAddrs {
		conn, dialErr := dialFn(ctx, dialer, network, net.JoinHostPort(ipa.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func loopbackOnlyDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	rawHost, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	cleanHost, err := stripHostPortAndTrailingDots(rawHost, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrNonLoopbackTarget, addr)
	}

	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultKeepAlive,
	}

	if strings.EqualFold(cleanHost, "localhost") {
		conn, err4 := dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		if err4 == nil {
			return conn, nil
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort("::1", port))
	}

	ip := net.ParseIP(cleanHost)
	if ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("%w: %s", ErrNonLoopbackTarget, addr)
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

func validatePublicRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return ErrTooManyRedirects
	}
	if req == nil || req.URL == nil {
		return ErrPrivateOrInvalidHost
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: %s", ErrDisallowedScheme, req.URL.Scheme)
	}
	if err := ValidatePublicHost(req.URL.Host); err != nil {
		return err
	}
	if len(via) > 0 && req.Header.Get("User-Agent") == "" {
		if ua := via[0].Header.Get("User-Agent"); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
	}
	return nil
}

func validateLoopbackRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return ErrTooManyRedirects
	}
	if req == nil || req.URL == nil {
		return ErrNonLoopbackTarget
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: %s", ErrDisallowedScheme, req.URL.Scheme)
	}
	if !isLoopbackHost(req.URL.Host) {
		return fmt.Errorf("%w: %s", ErrNonLoopbackTarget, req.URL.Host)
	}
	return nil
}

type guardedRoundTripper struct {
	smart   bool
	direct  *http.Transport
	proxied *http.Transport
}

func (rt *guardedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, ErrPrivateOrInvalidHost
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: %s", ErrDisallowedScheme, req.URL.Scheme)
	}
	if err := ValidatePublicHost(req.URL.Host); err != nil {
		return nil, err
	}

	outReq := req
	if req.Header.Get("User-Agent") == "" {
		outReq = req.Clone(req.Context())
		outReq.Header.Set("User-Agent", DefaultUserAgent)
	}

	if !rt.smart {
		return rt.direct.RoundTrip(outReq)
	}

	proxyURL, err := ResolveOverseasProxy(outReq)
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		return rt.direct.RoundTrip(outReq)
	}

	ctx := context.WithValue(outReq.Context(), proxyURLContextKey{}, proxyURL)
	if outReq == req {
		outReq = req.Clone(ctx)
	} else {
		outReq = outReq.WithContext(ctx)
	}
	return rt.proxied.RoundTrip(outReq)
}

func contextProxySelector(req *http.Request) (*url.URL, error) {
	if req == nil {
		return nil, nil
	}
	if u, ok := req.Context().Value(proxyURLContextKey{}).(*url.URL); ok && u != nil {
		return u, nil
	}
	return nil, nil
}

func newDirectTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           safePublicDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       defaultIdleConnTimeout,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func newProxiedTransport(responseHeaderTimeout time.Duration) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultKeepAlive,
	}
	return &http.Transport{
		Proxy:                 contextProxySelector,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       defaultIdleConnTimeout,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

var (
	sharedDirectTransport        = newDirectTransport(0)
	sharedProxiedTransport       = newProxiedTransport(0)
	sharedStreamDirectTransport  = newDirectTransport(streamHeaderTimeout)
	sharedStreamProxiedTransport = newProxiedTransport(streamHeaderTimeout)
	sharedLoopbackTransport      = &http.Transport{
		Proxy:                 nil,
		DialContext:           loopbackOnlyDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       defaultIdleConnTimeout,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
)

// DirectClient returns an outbound HTTP client that bypasses all proxies (Proxy: nil)
// and enforces anti-SSRF IP validation on both DNS dialing and HTTP redirects.
func DirectClient(timeout time.Duration) *http.Client {
	if timeout < 0 {
		timeout = 0
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &guardedRoundTripper{
			smart:  false,
			direct: sharedDirectTransport,
		},
		CheckRedirect: validatePublicRedirect,
	}
}

// ProxyClient returns an outbound HTTP client that routes domestic domains directly,
// routes overseas domains through explicit proxy env vars or OS system proxy settings,
// supports Clash/Surge Fake-IP mode when proxied, and blocks SSRF redirects.
func ProxyClient(timeout time.Duration) *http.Client {
	if timeout < 0 {
		timeout = 0
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &guardedRoundTripper{
			smart:   true,
			direct:  sharedDirectTransport,
			proxied: sharedProxiedTransport,
		},
		CheckRedirect: validatePublicRedirect,
	}
}

// SmartClient returns the unified smart-routing HTTP client (domestic direct,
// overseas via env or OS proxy, anti-SSRF protected).
func SmartClient(timeout time.Duration) *http.Client {
	return ProxyClient(timeout)
}

// StreamClient returns a smart-routing HTTP client with Timeout: 0 (no fixed total
// transfer timeout; bounded only by 10s dial, 10s TLS handshake, and 20s response
// header timeouts), built for large update package downloads and long-lived audio streams.
func StreamClient() *http.Client {
	return &http.Client{
		Timeout: 0,
		Transport: &guardedRoundTripper{
			smart:   true,
			direct:  sharedStreamDirectTransport,
			proxied: sharedStreamProxiedTransport,
		},
		CheckRedirect: validatePublicRedirect,
	}
}

// NewLoopbackTestClient returns an HTTP client restricted exclusively to local loopback
// endpoints (127.0.0.1 / ::1 / localhost) for local media streaming and httptest servers.
func NewLoopbackTestClient(timeout time.Duration) *http.Client {
	if timeout < 0 {
		timeout = 0
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     sharedLoopbackTransport,
		CheckRedirect: validateLoopbackRedirect,
	}
}
