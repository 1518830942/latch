package netutil

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Canonical platform identifiers for Chinese content-sharing links.
const (
	PlatformDouyin      = "douyin"
	PlatformZhihu       = "zhihu"
	PlatformXiaohongshu = "xiaohongshu"
	PlatformOther       = "other"
)

// ErrInvalidHTTPURL indicates the input string is not a valid HTTP/HTTPS URL.
var ErrInvalidHTTPURL = errors.New("无效的 HTTP/HTTPS 链接")

var trackingQueryKeys = map[string]struct{}{
	"spm":                  {},
	"spm_id_from":          {},
	"vd_source":            {},
	"from_source":          {},
	"from_spmid":           {},
	"xsec_token":           {},
	"xsec_source":          {},
	"app_platform":         {},
	"app_version":          {},
	"share_source":         {},
	"share_medium":         {},
	"share_plat":           {},
	"share_from":           {},
	"share_tag":            {},
	"share_session_id":     {},
	"share_redir":          {},
	"shareredid":           {},
	"xhsshare":             {},
	"apptime":              {},
	"author_share":         {},
	"unique_k":             {},
	"is_story_h5":          {},
	"tt_from":              {},
	"u_code":               {},
	"iid":                  {},
	"fbclid":               {},
	"gclid":                {},
	"dclid":                {},
	"msclkid":              {},
	"igshid":               {},
	"_hsenc":               {},
	"_hsmi":                {},
	"mkt_tok":              {},
	"hybrid_search_source": {},
	"hybrid_search_extra":  {},
}

// DetectCNPlatform classifies rawURL into Douyin, Zhihu, Xiaohongshu, or PlatformOther
// using strict domain-boundary matching. Invalid non-HTTP(S) strings return "".
func DetectCNPlatform(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if !IsValidHTTPURL(trimmed) {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	switch {
	case MatchDomain(host, "douyin.com") || MatchDomain(host, "iesdouyin.com"):
		return PlatformDouyin
	case MatchDomain(host, "zhihu.com"):
		return PlatformZhihu
	case MatchDomain(host, "xiaohongshu.com") || MatchDomain(host, "xhslink.com"):
		return PlatformXiaohongshu
	default:
		return PlatformOther
	}
}

// IsValidHTTPURL validates that raw is a syntactically valid HTTP or HTTPS URL
// (supporting uppercase HTTP:///HTTPS:// and bracketed IPv6 hosts) while rejecting
// whitespace, control characters, unsafe schemes (javascript:, file:, etc.), and
// malformed or non-UTF-8 percent-encoded byte sequences.
func IsValidHTTPURL(raw string) bool {
	if raw == "" || !utf8.ValidString(raw) {
		return false
	}
	if !hasHTTPPrefix(raw) {
		return false
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
		if strings.ContainsRune(`"<>\^{}|`+"`", r) {
			return false
		}
	}
	if !validatePercentEncodedUTF8(raw) {
		return false
	}

	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if u.Host == "" {
		return false
	}

	if err := validateURLHostAndPort(u); err != nil {
		return false
	}

	// Verify decoded path, query parts, and fragment are valid UTF-8 with no NUL bytes.
	if strings.ContainsRune(u.Path, 0) || !utf8.ValidString(u.Path) {
		return false
	}
	if strings.ContainsRune(u.Fragment, 0) || !utf8.ValidString(u.Fragment) {
		return false
	}
	if u.RawQuery != "" {
		for _, seg := range strings.Split(u.RawQuery, "&") {
			if seg == "" {
				continue
			}
			k, v, _ := strings.Cut(seg, "=")
			dk, err1 := url.QueryUnescape(k)
			dv, err2 := url.QueryUnescape(v)
			if err1 != nil || err2 != nil {
				return false
			}
			if !utf8.ValidString(dk) || !utf8.ValidString(dv) {
				return false
			}
			if strings.ContainsRune(dk, 0) || strings.ContainsRune(dv, 0) {
				return false
			}
		}
	}

	return true
}

func hasHTTPPrefix(s string) bool {
	if len(s) >= 7 && strings.EqualFold(s[:7], "http://") {
		return true
	}
	if len(s) >= 8 && strings.EqualFold(s[:8], "https://") {
		return true
	}
	return false
}

func validateURLHostAndPort(u *url.URL) error {
	rawHost := u.Host
	var hostOnly, portStr string

	if strings.HasPrefix(rawHost, "[") {
		closeIdx := strings.IndexByte(rawHost, ']')
		if closeIdx <= 1 {
			return ErrInvalidHTTPURL
		}
		hostOnly = rawHost[1:closeIdx]
		rest := rawHost[closeIdx+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return ErrInvalidHTTPURL
			}
			portStr = rest[1:]
			if portStr == "" {
				// Allow empty trailing colon "http://[::1]:/" -> normalized away.
			}
		}
		ipPart, zone, hasZone := strings.Cut(hostOnly, "%")
		ip := net.ParseIP(ipPart)
		if ip == nil || !strings.Contains(ipPart, ":") {
			return ErrInvalidHTTPURL
		}
		if hasZone {
			if ip.To4() != nil || zone == "" || !isSafeASCIIZone(zone) {
				return ErrInvalidHTTPURL
			}
		}
	} else {
		if strings.ContainsAny(rawHost, "[]") {
			return ErrInvalidHTTPURL
		}
		if idx := strings.IndexByte(rawHost, ':'); idx >= 0 {
			hostOnly = rawHost[:idx]
			portStr = rawHost[idx+1:]
			if strings.IndexByte(portStr, ':') >= 0 {
				return ErrInvalidHTTPURL
			}
		} else {
			hostOnly = rawHost
		}

		trimmedDots := strings.TrimRight(hostOnly, ".")
		if trimmedDots == "" || strings.HasPrefix(trimmedDots, ".") || strings.Contains(trimmedDots, "..") {
			return ErrInvalidHTTPURL
		}
		for i := 0; i < len(trimmedDots); i++ {
			c := trimmedDots[i]
			if !((c >= 'a' && c <= 'z') ||
				(c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') ||
				c == '.' || c == '-' || c == '_') {
				return ErrInvalidHTTPURL
			}
		}
	}

	if portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return ErrInvalidHTTPURL
		}
	}
	return nil
}

func isSafeASCIIZone(zone string) bool {
	for i := 0; i < len(zone); i++ {
		c := zone[i]
		if !((c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func validatePercentEncodedUTF8(s string) bool {
	buf := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) {
				return false
			}
			hi, ok1 := unhex(s[i+1])
			lo, ok2 := unhex(s[i+2])
			if !ok1 || !ok2 {
				return false
			}
			b := (hi << 4) | lo
			if b == 0 {
				return false
			}
			buf = append(buf, b)
			i += 2
		} else {
			buf = append(buf, s[i])
		}
	}
	return utf8.Valid(buf)
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// ExtractURLs extracts all valid HTTP(S) URLs from arbitrary mixed Chinese/English text
// using a single-pass O(N) scanner (zero regex backtracking). It stops cleanly before
// Chinese characters, full-width CJK punctuation, quotes, angle brackets, and whitespace,
// while preserving balanced English parentheses such as Wikipedia "(disambiguation)" URLs.
func ExtractURLs(text string) []string {
	if text == "" || !utf8.ValidString(text) {
		// Sanitize invalid UTF-8 slices so surrounding valid URLs can still be scanned safely.
		text = strings.ToValidUTF8(text, "\uFFFD")
	}

	var results []string
	n := len(text)
	i := 0
	for i < n {
		start := findNextHTTPStart(text, i)
		if start < 0 {
			break
		}

		schemeLen := 7 // "http://"
		if len(text)-start >= 8 && strings.EqualFold(text[start:start+8], "https://") {
			schemeLen = 8
		}

		end := start + schemeLen
		for end < n {
			b := text[end]
			// Stop before non-ASCII bytes (all Chinese characters & full-width punctuation),
			// ASCII whitespace/control bytes, and quote/angle delimiters.
			if b <= 0x20 || b >= 0x7f || isURLStopDelimiter(b) {
				break
			}
			end++
		}

		candidate := trimTrailingURLPunctuation(text[start:end])
		if IsValidHTTPURL(candidate) {
			results = append(results, candidate)
		}

		if end > start {
			i = end
		} else {
			i = start + schemeLen
		}
	}
	return results
}

func findNextHTTPStart(s string, from int) int {
	n := len(s)
	for i := from; i <= n-7; i++ {
		c := s[i]
		if c != 'h' && c != 'H' {
			continue
		}
		if i > 0 && isASCIILetter(s[i-1]) {
			// Avoid matching custom schemes ending with "http://" such as "myhttp://".
			continue
		}
		if strings.EqualFold(s[i:i+7], "http://") {
			return i
		}
		if i <= n-8 && strings.EqualFold(s[i:i+8], "https://") {
			return i
		}
	}
	return -1
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isURLStopDelimiter(b byte) bool {
	switch b {
	case '"', '\'', '<', '>', '`', '\\', '{', '}', '|', '^':
		return true
	default:
		return false
	}
}

func trimTrailingURLPunctuation(raw string) string {
	s := raw
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case '.', ',', ';', ':', '!', '?':
			s = s[:len(s)-1]
			continue
		case ')':
			if countByte(s, ')') > countByte(s, '(') {
				s = s[:len(s)-1]
				continue
			}
		case ']':
			if countByte(s, ']') > countByte(s, '[') {
				s = s[:len(s)-1]
				continue
			}
		}
		break
	}
	return s
}

func countByte(s string, target byte) int {
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] == target {
			count++
		}
	}
	return count
}

// CanonicalizeURL normalizes an HTTP(S) URL by lowercasing scheme and host,
// stripping default ports (:80 for http, :443 for https), removing common share/analytics
// tracking query parameters, stripping URL fragments (#...), and sorting remaining query
// parameters lexicographically. Repeated calls are strictly idempotent.
func CanonicalizeURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if !IsValidHTTPURL(trimmed) {
		return "", ErrInvalidHTTPURL
	}

	u, err := url.Parse(trimmed)
	if err != nil {
		return "", ErrInvalidHTTPURL
	}

	scheme := strings.ToLower(u.Scheme)
	canonicalHost, err := canonicalizeHost(u)
	if err != nil {
		return "", err
	}

	portPart := ""
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", ErrInvalidHTTPURL
		}
		isDefault := (scheme == "http" && p == 80) || (scheme == "https" && p == 443)
		if !isDefault {
			portPart = ":" + strconv.Itoa(p)
		}
	}

	cleanQuery := url.Values{}
	if u.RawQuery != "" {
		for _, seg := range strings.Split(u.RawQuery, "&") {
			if seg == "" {
				continue
			}
			rawKey, rawVal, _ := strings.Cut(seg, "=")
			key, err1 := url.QueryUnescape(rawKey)
			val, err2 := url.QueryUnescape(rawVal)
			if err1 != nil || err2 != nil || !utf8.ValidString(key) || !utf8.ValidString(val) {
				return "", ErrInvalidHTTPURL
			}
			if key == "" || isTrackingQueryKey(key) {
				continue
			}
			cleanQuery.Add(key, val)
		}
	}

	out := &url.URL{
		Scheme:   scheme,
		Host:     canonicalHost + portPart,
		Path:     u.Path,
		RawQuery: cleanQuery.Encode(),
	}
	return out.String(), nil
}

func canonicalizeHost(u *url.URL) (string, error) {
	rawHostname := u.Hostname()
	if rawHostname == "" {
		return "", ErrInvalidHTTPURL
	}

	if strings.HasPrefix(u.Host, "[") {
		ipPart, zone, hasZone := strings.Cut(rawHostname, "%")
		ip := net.ParseIP(ipPart)
		if ip == nil || !strings.Contains(ipPart, ":") {
			return "", ErrInvalidHTTPURL
		}
		if ip4 := ip.To4(); ip4 != nil && !hasZone {
			return ip4.String(), nil
		}
		if hasZone {
			return "[" + ip.String() + "%25" + zone + "]", nil
		}
		return "[" + ip.String() + "]", nil
	}

	clean := strings.ToLower(strings.TrimRight(rawHostname, "."))
	if clean == "" {
		return "", ErrInvalidHTTPURL
	}
	if ip := net.ParseIP(clean); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4.String(), nil
		}
	}
	return clean, nil
}

func isTrackingQueryKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "utm" || strings.HasPrefix(lower, "utm_") {
		return true
	}
	_, ok := trackingQueryKeys[lower]
	return ok
}

var shareTailMarkers = []string{
	"长按复制此条消息",
	"复制此条消息",
	"复制本条信息",
	"复制后打开【小红书】",
	"复制后打开小红书",
	"打开抖音搜索，查看",
	"打开【小红书】App查看精彩内容",
	"打开【小红书】查看笔记",
}

var shareNoisePhrases = []string{
	"复制打开抖音，看看",
	"复制打开抖音,看看",
	"复制打开抖音",
	"打开抖音搜索",
	"查看TA的更多作品",
	"发布了一篇小红书笔记，快来看吧！",
	"发布了一篇小红书笔记，快来看吧",
	"快来看吧！",
	"分享自知乎",
}

// DetectCNShareCopy inspects pasted clipboard/input text for a Douyin, Zhihu, or
// Xiaohongshu link. When matched, it returns the canonicalized URL, platform identifier,
// a cleaned valid-UTF-8 title hint stripped of share-command boilerplate, and ok=true.
func DetectCNShareCopy(text string) (url string, platform string, titleHint string, ok bool) {
	if text == "" {
		return "", "", "", false
	}
	safeText := strings.ToValidUTF8(text, "")
	urls := ExtractURLs(safeText)
	if len(urls) == 0 {
		return "", "", "", false
	}

	var matchedRaw string
	var matchedPlatform string
	for _, candidate := range urls {
		p := DetectCNPlatform(candidate)
		if p == PlatformDouyin || p == PlatformZhihu || p == PlatformXiaohongshu {
			matchedRaw = candidate
			matchedPlatform = p
			break
		}
	}
	if matchedRaw == "" {
		return "", "", "", false
	}

	canon, err := CanonicalizeURL(matchedRaw)
	if err != nil {
		canon = matchedRaw
	}

	hint := cleanShareTitleHint(safeText, urls)
	return canon, matchedPlatform, hint, true
}

func cleanShareTitleHint(safeText string, urls []string) string {
	rest := safeText
	for _, u := range urls {
		rest = strings.ReplaceAll(rest, u, " ")
	}

	for _, marker := range shareTailMarkers {
		if idx := strings.Index(rest, marker); idx >= 0 {
			rest = rest[:idx]
		}
	}

	rest = stripDouyinShareCodePrefix(rest)

	for _, phrase := range shareNoisePhrases {
		rest = strings.ReplaceAll(rest, phrase, " ")
	}

	// Remove empty/generic bracket placeholders left behind by bare share templates.
	for _, placeholder := range []string{"【作品】", "【小红书】", "【知乎】", "【抖音】", "[]", "【】"} {
		rest = strings.ReplaceAll(rest, placeholder, " ")
	}

	rest = strings.Join(strings.Fields(rest), " ")
	rest = strings.Trim(rest, " \t\r\n，。！？、；：,.!?;:-—｜|\"'“”‘’")

	// Unwrap single enclosing 【...】 if the entire remaining hint is wrapped in it.
	if strings.HasPrefix(rest, "【") && strings.HasSuffix(rest, "】") {
		inner := strings.TrimPrefix(strings.TrimSuffix(rest, "】"), "【")
		if !strings.Contains(inner, "【") && !strings.Contains(inner, "】") {
			rest = strings.TrimSpace(inner)
		}
	}

	rest = strings.ToValidUTF8(rest, "")
	runes := []rune(rest)
	if len(runes) > 120 {
		rest = strings.TrimSpace(string(runes[:120]))
	}
	return rest
}

// stripDouyinShareCodePrefix strips leading Douyin/Xiaohongshu numeric & gibberish command
// prefixes such as "7.46 " or "4.89 W@S.lp 08/24 uGi:/ " before the human-readable text.
func stripDouyinShareCodePrefix(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}

	// If a short share token ending with ":/ " appears near the start (e.g. "4.89 W@S.lp 08/24 uGi:/ ..."),
	// strip up to ":/".
	if idx := strings.Index(s, ":/"); idx > 0 && idx <= 32 {
		prefix := s[:idx]
		// Ensure we didn't match a real URL scheme (URLs were already removed, double check no "http").
		if !strings.Contains(strings.ToLower(prefix), "http") {
			s = strings.TrimSpace(s[idx+2:])
		}
	}

	// Strip leading numeric score/code token like "7.46 " or "38 " when followed by Chinese copy.
	fields := strings.Fields(s)
	if len(fields) >= 2 && isShareNumericToken(fields[0]) {
		if idx := strings.Index(s, fields[0]); idx == 0 {
			s = strings.TrimSpace(s[len(fields[0]):])
		}
	}
	return s
}

func isShareNumericToken(tok string) bool {
	if tok == "" || len(tok) > 8 {
		return false
	}
	digits := 0
	dots := 0
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' {
			dots++
		} else {
			return false
		}
	}
	return digits > 0 && dots <= 1
}
