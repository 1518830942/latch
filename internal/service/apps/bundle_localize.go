package apps

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/pinyin"
)

const (
	maxPlistFileBytes      = 4 << 20 // 4 MiB safety ceiling for bundle localization files
	maxDesktopFileBytes    = 512 << 10
	maxBplistObjects       = 16384
	maxBplistDepth         = 16
	maxBplistContainerSize = 4096
	maxBplistStringBytes   = 1 << 18 // 256 KiB per decoded string
	maxXMLTokens           = 8192
)

var zhLocalePriority = []string{
	"zh-Hans",
	"zh_CN",
	"zh-Hans-CN",
	"zh_Hans",
	"zh-CN",
	"zh",
}

type aliasRule struct {
	keys    []string
	aliases []string
}

// Cross-platform high-frequency bilingual dictionary matching stripped stems (.app/.exe/.lnk/.desktop),
// macOS Bundle IDs, Windows AppUserModelIDs, and Linux desktop IDs.
var bilingualAliasRules = []aliasRule{
	{
		keys:    []string{"wechat", "weixin", "微信", "com.tencent.xinwechat", "tencent.wechat"},
		aliases: []string{"微信", "WeChat", "weixin", "wx"},
	},
	{
		keys:    []string{"wecom", "wxwork", "wework", "企业微信", "com.tencent.weworkmac"},
		aliases: []string{"企业微信", "WeCom", "WXWork"},
	},
	{
		keys:    []string{"feishu", "lark", "飞书", "com.electron.lark", "com.bytedance.feishu"},
		aliases: []string{"飞书", "Feishu", "Lark"},
	},
	{
		keys:    []string{"dingtalk", "dingtalklauncher", "钉钉", "com.alibaba.dingtalkmac"},
		aliases: []string{"钉钉", "DingTalk"},
	},
	{
		keys:    []string{"qq", "qqsclauncher", "腾讯qq", "com.tencent.qq"},
		aliases: []string{"QQ", "腾讯QQ"},
	},
	{
		keys:    []string{"wemeet", "wemeetapp", "tencentmeeting", "voov meeting", "腾讯会议", "com.tencent.meeting"},
		aliases: []string{"腾讯会议", "WeMeet", "TencentMeeting"},
	},
	{
		keys:    []string{"neteasemusic", "cloudmusic", "网易云音乐", "com.netease.163music"},
		aliases: []string{"网易云音乐", "NeteaseMusic", "CloudMusic"},
	},
	{
		keys:    []string{"qqmusic", "qq音乐", "com.tencent.qqmusicmac"},
		aliases: []string{"QQ音乐", "QQMusic"},
	},
	{
		keys:    []string{"baidunetdisk", "百度网盘", "com.baidu.baidunetdisk-mac"},
		aliases: []string{"百度网盘", "BaiduNetdisk"},
	},
	{
		keys:    []string{"adrive", "aliyundrive", "阿里云盘", "com.alicloud.smartdrive"},
		aliases: []string{"阿里云盘", "aDrive", "AliyunDrive"},
	},
	{
		keys:    []string{"quark", "quarkclouddrive", "夸克", "夸克网盘", "com.alibaba.quark.clouddrive"},
		aliases: []string{"夸克", "夸克网盘", "Quark", "QuarkCloudDrive"},
	},
	{
		keys:    []string{"visual studio code", "vscode", "code", "com.microsoft.vscode", "microsoft.visualstudiocode"},
		aliases: []string{"Visual Studio Code", "VS Code", "vscode", "code"},
	},
	{
		keys:    []string{"cursor", "com.todesktop.230313mzl4w4u92"},
		aliases: []string{"Cursor"},
	},
	{
		keys:    []string{"google chrome", "chrome", "谷歌浏览器", "com.google.chrome", "google.chrome"},
		aliases: []string{"Google Chrome", "Chrome", "谷歌浏览器"},
	},
	{
		keys:    []string{"safari", "safari浏览器", "com.apple.safari"},
		aliases: []string{"Safari", "Safari浏览器"},
	},
	{
		keys:    []string{"microsoft edge", "edge", "msedge", "微软浏览器", "com.microsoft.edgemac", "microsoft.edge"},
		aliases: []string{"Microsoft Edge", "Edge", "msedge", "微软浏览器"},
	},
	{
		keys:    []string{"firefox", "mozilla firefox", "火狐", "火狐浏览器", "org.mozilla.firefox", "mozilla.firefox"},
		aliases: []string{"Firefox", "火狐浏览器"},
	},
	{
		keys:    []string{"terminal", "windows terminal", "windowsterminal", "wt", "终端", "com.apple.terminal", "microsoft.windowsterminal", "org.gnome.terminal", "konsole", "xfce4-terminal"},
		aliases: []string{"终端", "Terminal", "Windows Terminal", "wt"},
	},
	{
		keys:    []string{"iterm", "iterm2", "com.googlecode.iterm2"},
		aliases: []string{"iTerm", "iTerm2", "终端"},
	},
	{
		keys:    []string{"calculator", "calculatorapp", "calc", "计算器", "com.apple.calculator", "microsoft.windowscalculator", "org.gnome.calculator"},
		aliases: []string{"计算器", "Calculator", "calc"},
	},
	{
		keys:    []string{"notes", "备忘录", "com.apple.notes"},
		aliases: []string{"备忘录", "Notes", "记事本"},
	},
	{
		keys:    []string{"notepad", "记事本", "microsoft.windowsnotepad"},
		aliases: []string{"记事本", "Notepad", "备忘录"},
	},
	{
		keys:    []string{"finder", "访达", "com.apple.finder"},
		aliases: []string{"访达", "Finder", "文件资源管理器"},
	},
	{
		keys:    []string{"explorer", "file explorer", "windows explorer", "文件资源管理器", "资源管理器", "microsoft.windows.explorer"},
		aliases: []string{"文件资源管理器", "资源管理器", "Explorer", "访达"},
	},
	{
		keys:    []string{"system settings", "system preferences", "系统设置", "系统偏好设置", "com.apple.systempreferences", "windows.immersivecontrolpanel", "ms-settings", "org.gnome.settings"},
		aliases: []string{"系统设置", "System Settings", "Control Panel", "控制面板"},
	},
	{
		keys:    []string{"control panel", "control", "控制面板"},
		aliases: []string{"控制面板", "Control Panel", "系统设置"},
	},
	{
		keys:    []string{"wechatwebdevtools", "微信开发者工具"},
		aliases: []string{"微信开发者工具", "wechatwebdevtools"},
	},
	{
		keys:    []string{"weread", "微信读书"},
		aliases: []string{"微信读书", "WeRead"},
	},
	{
		keys:    []string{"mailmaster", "网易邮箱大师"},
		aliases: []string{"网易邮箱大师", "MailMaster"},
	},
}

var (
	aliasIndexOnce = buildAliasIndex()
)

func buildAliasIndex() map[string][]string {
	idx := make(map[string][]string, len(bilingualAliasRules)*4)
	for _, rule := range bilingualAliasRules {
		for _, k := range rule.keys {
			nk := strings.ToLower(strings.TrimSpace(k))
			if nk == "" {
				continue
			}
			idx[nk] = append(idx[nk], rule.aliases...)
		}
	}
	return idx
}

// ResolveLocalizedAppName resolves the localized Simplified Chinese displayName (when present in a
// macOS .app bundle's InfoPlist.strings / InfoPlist.loctable or Linux .desktop entry) and collects
// original English names, stripped file stems, and cross-platform bilingual dictionary aliases.
func ResolveLocalizedAppName(app InstalledApp) (displayName string, aliases []string) {
	origName := strings.TrimSpace(pinyin.Normalize(app.Name))
	isVirt := osopen.IsVirtualAppPath(app.Path)
	pathStem := ""
	if !isVirt {
		pathStem = extractAppPathStem(app.Path)
	}

	var rawAliases []string
	switch {
	case origName != "":
		displayName = origName
		if pathStem != "" && !strings.EqualFold(pathStem, origName) {
			rawAliases = append(rawAliases, pathStem)
		}
	case pathStem != "":
		displayName = pathStem
	default:
		displayName = strings.TrimSpace(pinyin.Normalize(app.ID))
	}

	if !isVirt && strings.TrimSpace(app.Path) != "" {
		trimmedPath := strings.TrimRight(strings.TrimSpace(app.Path), `/\`)
		lowerPath := strings.ToLower(trimmedPath)
		switch {
		case strings.HasSuffix(lowerPath, ".app"):
			if loc := readMacBundleLocalizedName(trimmedPath); loc != "" {
				if displayName != "" && !strings.EqualFold(displayName, loc) {
					rawAliases = append(rawAliases, displayName)
				}
				displayName = loc
			}
		case strings.HasSuffix(lowerPath, ".desktop"):
			loc, fallback := readDesktopLocalizedName(trimmedPath)
			if displayName == "" && fallback != "" {
				displayName = fallback
			}
			if loc != "" {
				if displayName != "" && !strings.EqualFold(displayName, loc) {
					rawAliases = append(rawAliases, displayName)
				}
				displayName = loc
			}
		}
	}

	// Match cross-platform bilingual alias dictionary.
	lookupKeys := collectAliasLookupKeys(app, displayName, origName, pathStem, isVirt)
	for _, lk := range lookupKeys {
		if matched, ok := aliasIndexOnce[lk]; ok {
			rawAliases = append(rawAliases, matched...)
		}
	}

	if displayName == "" && len(rawAliases) > 0 {
		displayName = rawAliases[0]
	}

	aliases = deduplicateAliases(displayName, rawAliases)
	return displayName, aliases
}

func collectAliasLookupKeys(app InstalledApp, displayName, origName, pathStem string, isVirt bool) []string {
	var keys []string
	addKey := func(s string) {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" {
			return
		}
		for _, existing := range keys {
			if existing == k {
				return
			}
		}
		keys = append(keys, k)
	}

	addKey(displayName)
	addKey(origName)
	if pathStem != "" {
		addKey(pathStem)
		addKey(stripPlatformStemSuffix(pathStem))
	}
	for _, idk := range expandIDKeys(app.ID) {
		addKey(idk)
	}
	if isVirt {
		virtTarget := extractVirtualTargetID(app.Path)
		for _, idk := range expandIDKeys(virtTarget) {
			addKey(idk)
		}
	}
	return keys
}

func expandIDKeys(rawID string) []string {
	s := strings.ToLower(strings.TrimSpace(rawID))
	if s == "" {
		return nil
	}
	var out []string
	out = append(out, s)

	noDesktop := strings.TrimSuffix(s, ".desktop")
	if noDesktop != s && noDesktop != "" {
		out = append(out, noDesktop)
	}

	// Windows UWP AppUserModelID: "Microsoft.WindowsCalculator_8wekyb3d8bbwe!App"
	if bangIdx := strings.IndexByte(s, '!'); bangIdx > 0 {
		beforeBang := s[:bangIdx]
		out = append(out, beforeBang)
		if underIdx := strings.IndexByte(beforeBang, '_'); underIdx > 0 {
			out = append(out, beforeBang[:underIdx])
		}
	} else if underIdx := strings.IndexByte(s, '_'); underIdx > 0 {
		out = append(out, s[:underIdx])
	}

	if strings.HasPrefix(s, "ms-settings:") {
		out = append(out, "ms-settings")
	}
	return out
}

func extractVirtualTargetID(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{`shell:appsfolder\`, "shell:appsfolder/"} {
		if strings.HasPrefix(lower, prefix) {
			return trimmed[len(prefix):]
		}
	}
	if strings.HasPrefix(lower, "ms-settings:") {
		return "ms-settings"
	}
	return ""
}

// extractAppPathStem splits on both '/' and '\' so Windows paths work identically across all host OSes,
// then strips standard application bundle / executable / shortcut extensions.
func extractAppPathStem(rawPath string) string {
	p := strings.TrimRight(strings.TrimSpace(rawPath), `/\`)
	if p == "" {
		return ""
	}
	lastSep := strings.LastIndexAny(p, `/\`)
	base := p
	if lastSep >= 0 {
		base = p[lastSep+1:]
	}
	lower := strings.ToLower(base)
	for _, ext := range []string{".appref-ms", ".desktop", ".app", ".exe", ".lnk", ".url"} {
		if strings.HasSuffix(lower, ext) && len(base) > len(ext) {
			base = base[:len(base)-len(ext)]
			break
		}
	}
	return strings.TrimSpace(pinyin.Normalize(base))
}

func stripPlatformStemSuffix(stem string) string {
	lower := strings.ToLower(strings.TrimSpace(stem))
	for _, suf := range []string{"_mac", "-mac", "_osx", "-osx", "_win", "-win", "_x64", "-x64", "_arm64", "-arm64"} {
		if strings.HasSuffix(lower, suf) && len(lower) > len(suf) {
			return strings.TrimSpace(lower[:len(lower)-len(suf)])
		}
	}
	return lower
}

func deduplicateAliases(displayName string, candidates []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	var out []string
	for _, c := range candidates {
		norm := strings.TrimSpace(pinyin.Normalize(c))
		if norm == "" || strings.EqualFold(norm, displayName) {
			continue
		}
		dup := false
		for _, existing := range out {
			if strings.EqualFold(existing, norm) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, norm)
		}
	}
	return out
}

func readMacBundleLocalizedName(bundlePath string) string {
	resDir := filepath.Join(bundlePath, "Contents", "Resources")

	// 1. Check <locale>.lproj/InfoPlist.strings in priority order.
	for _, loc := range zhLocalePriority {
		stringsPath := filepath.Join(resDir, loc+".lproj", "InfoPlist.strings")
		data, err := readBoundedFile(stringsPath, maxPlistFileBytes)
		if err != nil || len(data) == 0 {
			continue
		}
		dict := ParseStringsData(data)
		if name := pickBundleDisplayName(dict); name != "" {
			return name
		}
	}

	// 2. Check Contents/Resources/InfoPlist.loctable (modern macOS system & Xcode 15+ bundles).
	loctablePath := filepath.Join(resDir, "InfoPlist.loctable")
	if data, err := readBoundedFile(loctablePath, maxPlistFileBytes); err == nil && len(data) > 0 {
		table := ParseLoctableData(data)
		if len(table) > 0 {
			for _, loc := range zhLocalePriority {
				if dict, ok := lookupLocaleDict(table, loc); ok {
					if name := pickBundleDisplayName(dict); name != "" {
						return name
					}
				}
			}
		}
	}

	return ""
}

func lookupLocaleDict(table map[string]map[string]string, target string) (map[string]string, bool) {
	if d, ok := table[target]; ok {
		return d, true
	}
	for k, d := range table {
		if strings.EqualFold(k, target) {
			return d, true
		}
	}
	return nil, false
}

func pickBundleDisplayName(dict map[string]string) string {
	if len(dict) == 0 {
		return ""
	}
	for _, key := range []string{"CFBundleDisplayName", "CFBundleName"} {
		if v := strings.TrimSpace(pinyin.Normalize(dict[key])); v != "" && !hasControlChars(v) {
			return v
		}
	}
	return ""
}

func readDesktopLocalizedName(desktopPath string) (zhName string, defaultName string) {
	data, err := readBoundedFile(desktopPath, maxDesktopFileBytes)
	if err != nil || len(data) == 0 {
		return "", ""
	}
	return parseDesktopEntryNames(string(data))
}

func parseDesktopEntryNames(content string) (zhName string, defaultName string) {
	inDesktopEntry := false
	entries := make(map[string]string, 8)

	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if line == "[Desktop Entry]" {
				inDesktopEntry = true
				continue
			}
			if inDesktopEntry {
				// Stop before [Desktop Action ...] subsections.
				break
			}
			continue
		}
		if !inDesktopEntry {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(pinyin.Normalize(v))
		if k != "" && v != "" && !hasControlChars(v) {
			entries[k] = v
		}
	}

	defaultName = entries["Name"]
	for _, key := range []string{
		"Name[zh_CN]",
		"Name[zh-Hans]",
		"Name[zh_Hans]",
		"Name[zh-CN]",
		"Name[zh]",
	} {
		if v := entries[key]; v != "" {
			return v, defaultName
		}
	}
	return "", defaultName
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxBytes {
		return nil, os.ErrInvalid
	}
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// ParseStringsData parses an Apple InfoPlist.strings payload in any standard format:
//   - Apple binary property list ("bplist00")
//   - XML property list (<plist><dict>...)
//   - UTF-16LE / UTF-16BE text .strings (with or without BOM)
//   - UTF-8 text .strings (with or without UTF-8 BOM)
func ParseStringsData(data []byte) map[string]string {
	if len(data) == 0 || len(data) > maxPlistFileBytes {
		return nil
	}

	// 1. Apple binary plist ("bplist00")
	if len(data) >= 40 && string(data[:8]) == "bplist00" {
		if root, ok := decodeBinaryPlist(data); ok {
			return anyToStringMap(root)
		}
		return nil
	}

	// 2. Decode text encoding (UTF-8 / UTF-16LE / UTF-16BE) into UTF-8 string.
	text, ok := decodeTextPayload(data)
	if !ok || text == "" {
		return nil
	}

	// 3. Check for XML plist payload.
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "<?xml") ||
		strings.HasPrefix(trimmed, "<!DOCTYPE") ||
		strings.HasPrefix(trimmed, "<plist") ||
		strings.HasPrefix(trimmed, "<dict") {
		if root, xmlOK := decodeXMLPlist([]byte(trimmed)); xmlOK {
			if m := anyToStringMap(root); len(m) > 0 {
				return m
			}
		}
	}

	// 4. Parse classic NeXTSTEP / Apple .strings text format.
	return parseAppleStringsText(text)
}

// ParseLoctableData parses an Apple InfoPlist.loctable payload (bplist00 or XML plist)
// into locale -> key -> localized string dictionaries, ignoring non-dict metadata keys such as LocProvenance.
func ParseLoctableData(data []byte) map[string]map[string]string {
	if len(data) == 0 || len(data) > maxPlistFileBytes {
		return nil
	}

	var root any
	var ok bool
	if len(data) >= 40 && string(data[:8]) == "bplist00" {
		root, ok = decodeBinaryPlist(data)
	} else if text, tOK := decodeTextPayload(data); tOK {
		trimmed := strings.TrimSpace(text)
		if strings.HasPrefix(trimmed, "<?xml") ||
			strings.HasPrefix(trimmed, "<!DOCTYPE") ||
			strings.HasPrefix(trimmed, "<plist") ||
			strings.HasPrefix(trimmed, "<dict") {
			root, ok = decodeXMLPlist([]byte(trimmed))
		}
	}
	if !ok {
		return nil
	}

	topMap, isMap := root.(map[string]any)
	if !isMap || len(topMap) == 0 {
		return nil
	}

	out := make(map[string]map[string]string, len(topMap))
	for locale, sub := range topMap {
		if locale == "LocProvenance" {
			continue
		}
		if subStrMap := anyToStringMap(sub); len(subStrMap) > 0 {
			out[locale] = subStrMap
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func anyToStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s, isStr := val.(string); isStr {
			out[k] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func decodeTextPayload(data []byte) (string, bool) {
	// UTF-8 BOM
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		rest := data[3:]
		if !utf8.Valid(rest) {
			return "", false
		}
		return string(rest), true
	}
	// UTF-16LE BOM
	if bytes.HasPrefix(data, []byte{0xFF, 0xFE}) {
		return decodeUTF16Bytes(data[2:], binary.LittleEndian), true
	}
	// UTF-16BE BOM
	if bytes.HasPrefix(data, []byte{0xFE, 0xFF}) {
		return decodeUTF16Bytes(data[2:], binary.BigEndian), true
	}

	// Heuristic BOM-less UTF-16 detection when even byte count contains NULs on ASCII characters.
	if len(data) >= 4 && len(data)%2 == 0 && bytes.IndexByte(data, 0) >= 0 {
		evenZeros, oddZeros := 0, 0
		samplePairs := min(len(data)/2, 64)
		for i := 0; i < samplePairs; i++ {
			if data[i*2] == 0 {
				evenZeros++
			}
			if data[i*2+1] == 0 {
				oddZeros++
			}
		}
		if oddZeros >= samplePairs/2 && evenZeros == 0 {
			return decodeUTF16Bytes(data, binary.LittleEndian), true
		}
		if evenZeros >= samplePairs/2 && oddZeros == 0 {
			return decodeUTF16Bytes(data, binary.BigEndian), true
		}
	}

	if utf8.Valid(data) {
		return string(data), true
	}
	return "", false
}

func decodeUTF16Bytes(b []byte, order binary.ByteOrder) string {
	n := len(b) / 2
	if n == 0 {
		return ""
	}
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = order.Uint16(b[i*2 : i*2+2])
	}
	return string(utf16.Decode(u16))
}

// parseAppleStringsText parses `"key" = "value";` and `key = "value";` entries,
// skipping // line comments and /* ... */ block comments.
func parseAppleStringsText(s string) map[string]string {
	out := make(map[string]string)
	i := 0
	n := len(s)

	skipSpaceAndComments := func() {
		for i < n {
			c := s[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
				i++
				continue
			}
			if c == '/' && i+1 < n {
				if s[i+1] == '/' {
					i += 2
					for i < n && s[i] != '\n' && s[i] != '\r' {
						i++
					}
					continue
				}
				if s[i+1] == '*' {
					i += 2
					for i+1 < n && !(s[i] == '*' && s[i+1] == '/') {
						i++
					}
					if i+1 < n {
						i += 2
					} else {
						i = n
					}
					continue
				}
			}
			break
		}
	}

	for {
		skipSpaceAndComments()
		if i >= n {
			break
		}

		var key string
		var ok bool
		if s[i] == '"' || s[i] == '\'' {
			key, i, ok = readQuotedStringsToken(s, i)
		} else {
			key, i, ok = readUnquotedStringsToken(s, i)
		}
		if !ok {
			break
		}

		skipSpaceAndComments()
		if i >= n {
			break
		}

		var val string
		if s[i] == '=' {
			i++
			skipSpaceAndComments()
			if i >= n {
				break
			}
			if s[i] == '"' || s[i] == '\'' {
				val, i, ok = readQuotedStringsToken(s, i)
			} else {
				val, i, ok = readUnquotedStringsToken(s, i)
			}
			if !ok {
				break
			}
		} else if s[i] == ';' {
			// NeXTSTEP shorthand `key;` implies value == key.
			val = key
		} else {
			break
		}

		skipSpaceAndComments()
		if i < n && s[i] == ';' {
			i++
		}
		out[key] = val
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func readUnquotedStringsToken(s string, start int) (string, int, bool) {
	i := start
	for i < len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '$' || c == '/' || c == ':' {
			i++
			continue
		}
		break
	}
	if i == start {
		return "", start, false
	}
	return s[start:i], i, true
}

func readQuotedStringsToken(s string, start int) (string, int, bool) {
	quote := s[start]
	i := start + 1
	var sb strings.Builder

	for i < len(s) {
		c := s[i]
		if c == quote {
			return sb.String(), i + 1, true
		}
		if c != '\\' {
			sb.WriteByte(c)
			i++
			continue
		}

		i++
		if i >= len(s) {
			return "", i, false
		}
		esc := s[i]
		i++
		switch esc {
		case 'n':
			sb.WriteByte('\n')
		case 'r':
			sb.WriteByte('\r')
		case 't':
			sb.WriteByte('\t')
		case 'a':
			sb.WriteByte('\a')
		case 'b':
			sb.WriteByte('\b')
		case 'f':
			sb.WriteByte('\f')
		case 'v':
			sb.WriteByte('\v')
		case '\\', '"', '\'':
			sb.WriteByte(esc)
		case 'U', 'u':
			u1, nextIdx, ok1 := parseHexUint16(s, i)
			if !ok1 {
				sb.WriteByte(esc)
				continue
			}
			i = nextIdx
			r := rune(u1)
			// Handle UTF-16 surrogate pair \UD83D\UDE00
			if utf16.IsSurrogate(r) && i+6 <= len(s) && s[i] == '\\' && (s[i+1] == 'U' || s[i+1] == 'u') {
				if u2, nextIdx2, ok2 := parseHexUint16(s, i+2); ok2 {
					combined := utf16.DecodeRune(r, rune(u2))
					if combined != utf8.RuneError {
						r = combined
						i = nextIdx2
					}
				}
			}
			sb.WriteRune(r)
		default:
			if esc >= '0' && esc <= '7' {
				val := rune(esc - '0')
				for k := 0; k < 2 && i < len(s) && s[i] >= '0' && s[i] <= '7'; k++ {
					val = val*8 + rune(s[i]-'0')
					i++
				}
				sb.WriteRune(val)
			} else {
				sb.WriteByte(esc)
			}
		}
	}
	return "", i, false
}

func parseHexUint16(s string, pos int) (uint16, int, bool) {
	if pos+4 > len(s) {
		return 0, pos, false
	}
	v, err := strconv.ParseUint(s[pos:pos+4], 16, 16)
	if err != nil {
		return 0, pos, false
	}
	return uint16(v), pos + 4, true
}

// decodeXMLPlist parses a property list XML document with bounded token budget and recursion depth.
func decodeXMLPlist(data []byte) (any, bool) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	tokensRead := 0

	nextToken := func() (xml.Token, error) {
		tokensRead++
		if tokensRead > maxXMLTokens {
			return nil, errors.New("xml token limit exceeded")
		}
		return dec.Token()
	}

	var parseValue func(start xml.StartElement, depth int) (any, bool)
	readCharData := func(tagName string) (string, bool) {
		var sb strings.Builder
		for {
			tok, err := nextToken()
			if err != nil {
				return "", false
			}
			switch t := tok.(type) {
			case xml.CharData:
				if sb.Len()+len(t) > maxBplistStringBytes {
					return "", false
				}
				sb.Write(t)
			case xml.EndElement:
				if t.Name.Local == tagName {
					return sb.String(), true
				}
				return "", false
			case xml.StartElement:
				if err := dec.Skip(); err != nil {
					return "", false
				}
			}
		}
	}

	parseValue = func(start xml.StartElement, depth int) (any, bool) {
		if depth > maxBplistDepth {
			return nil, false
		}
		switch start.Name.Local {
		case "string":
			return readCharData("string")
		case "true":
			_ = dec.Skip()
			return true, true
		case "false":
			_ = dec.Skip()
			return false, true
		case "dict":
			m := make(map[string]any)
			var pendingKey string
			hasKey := false
			for {
				tok, err := nextToken()
				if err != nil {
					return nil, false
				}
				switch t := tok.(type) {
				case xml.EndElement:
					if t.Name.Local == "dict" {
						return m, true
					}
					return nil, false
				case xml.StartElement:
					if t.Name.Local == "key" {
						k, ok := readCharData("key")
						if !ok {
							return nil, false
						}
						pendingKey = k
						hasKey = true
					} else {
						if !hasKey || len(m) >= maxBplistContainerSize {
							return nil, false
						}
						val, ok := parseValue(t, depth+1)
						if !ok {
							return nil, false
						}
						m[pendingKey] = val
						hasKey = false
					}
				}
			}
		default:
			if err := dec.Skip(); err != nil {
				return nil, false
			}
			return nil, true
		}
	}

	for {
		tok, err := nextToken()
		if err != nil {
			return nil, false
		}
		se, isStart := tok.(xml.StartElement)
		if !isStart {
			continue
		}
		if se.Name.Local == "plist" {
			continue
		}
		return parseValue(se, 0)
	}
}

type bplistDecoder struct {
	data          []byte
	trailerStart  uint64
	offsetSize    int
	refSize       int
	numObjects    uint64
	offsetTableAt uint64

	steps int
	memo  map[uint64]any
}

func decodeBinaryPlist(data []byte) (any, bool) {
	if len(data) < 40 || len(data) > maxPlistFileBytes || string(data[:8]) != "bplist00" {
		return nil, false
	}

	trailerStart := uint64(len(data) - 32)
	tr := data[trailerStart:]
	offsetSize := int(tr[6])
	refSize := int(tr[7])
	if !isValidIntWidth(offsetSize) || !isValidIntWidth(refSize) {
		return nil, false
	}

	numObjects := binary.BigEndian.Uint64(tr[8:16])
	topObject := binary.BigEndian.Uint64(tr[16:24])
	offsetTableAt := binary.BigEndian.Uint64(tr[24:32])

	if numObjects == 0 || numObjects > maxBplistObjects || topObject >= numObjects {
		return nil, false
	}
	tableBytes := numObjects * uint64(offsetSize)
	if offsetTableAt < 8 || offsetTableAt > trailerStart || tableBytes > trailerStart-offsetTableAt {
		return nil, false
	}

	dec := &bplistDecoder{
		data:          data,
		trailerStart:  trailerStart,
		offsetSize:    offsetSize,
		refSize:       refSize,
		numObjects:    numObjects,
		offsetTableAt: offsetTableAt,
		memo:          make(map[uint64]any, min(int(numObjects), 256)),
	}

	var stack [maxBplistDepth + 1]uint64
	return dec.decodeObject(topObject, 0, &stack)
}

func isValidIntWidth(w int) bool {
	return w == 1 || w == 2 || w == 4 || w == 8
}

func (d *bplistDecoder) readSizedUint(pos uint64, width int) (uint64, bool) {
	if pos > d.trailerStart || uint64(width) > d.trailerStart-pos {
		return 0, false
	}
	b := d.data[pos : pos+uint64(width)]
	switch width {
	case 1:
		return uint64(b[0]), true
	case 2:
		return uint64(binary.BigEndian.Uint16(b)), true
	case 4:
		return uint64(binary.BigEndian.Uint32(b)), true
	case 8:
		return binary.BigEndian.Uint64(b), true
	default:
		return 0, false
	}
}

func (d *bplistDecoder) objectOffset(objIdx uint64) (uint64, bool) {
	if objIdx >= d.numObjects {
		return 0, false
	}
	entryPos := d.offsetTableAt + objIdx*uint64(d.offsetSize)
	off, ok := d.readSizedUint(entryPos, d.offsetSize)
	if !ok || off < 8 || off >= d.offsetTableAt {
		return 0, false
	}
	return off, true
}

func (d *bplistDecoder) readCount(pos uint64, lowNibble byte) (uint64, uint64, bool) {
	if lowNibble != 0x0F {
		return uint64(lowNibble), pos, true
	}
	if pos >= d.offsetTableAt {
		return 0, 0, false
	}
	intMarker := d.data[pos]
	if (intMarker >> 4) != 0x01 {
		return 0, 0, false
	}
	shift := intMarker & 0x0F
	if shift > 3 {
		return 0, 0, false
	}
	width := 1 << shift
	val, ok := d.readSizedUint(pos+1, width)
	if !ok {
		return 0, 0, false
	}
	return val, pos + 1 + uint64(width), true
}

func (d *bplistDecoder) decodeObject(objIdx uint64, depth int, stack *[maxBplistDepth + 1]uint64) (any, bool) {
	if depth > maxBplistDepth {
		return nil, false
	}
	// Reject cyclic references in corrupted binary plists.
	for i := 0; i < depth; i++ {
		if stack[i] == objIdx {
			return nil, false
		}
	}
	if cached, exists := d.memo[objIdx]; exists {
		return cached, true
	}

	d.steps++
	if d.steps > maxBplistObjects*2 {
		return nil, false
	}

	pos, ok := d.objectOffset(objIdx)
	if !ok {
		return nil, false
	}
	marker := d.data[pos]
	kind := marker >> 4
	info := marker & 0x0F

	stack[depth] = objIdx

	var result any
	switch kind {
	case 0x0: // nil / bool / fill
		switch info {
		case 0x00, 0x0F:
			result = nil
		case 0x08:
			result = false
		case 0x09:
			result = true
		default:
			return nil, false
		}

	case 0x1: // int
		if info > 4 {
			return nil, false
		}
		byteLen := uint64(1) << info
		if pos+1 > d.offsetTableAt || byteLen > d.offsetTableAt-(pos+1) {
			return nil, false
		}
		if byteLen <= 8 {
			v, ok := d.readSizedUint(pos+1, int(byteLen))
			if !ok {
				return nil, false
			}
			result = int64(v)
		} else {
			result = int64(0)
		}

	case 0x2: // real
		if info > 3 {
			return nil, false
		}
		byteLen := uint64(1) << info
		if pos+1 > d.offsetTableAt || byteLen > d.offsetTableAt-(pos+1) {
			return nil, false
		}
		result = nil

	case 0x3: // date (8-byte float)
		if info != 0x03 || pos+1 > d.offsetTableAt || 8 > d.offsetTableAt-(pos+1) {
			return nil, false
		}
		result = nil

	case 0x4: // data
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistStringBytes || nextPos > d.offsetTableAt || count > d.offsetTableAt-nextPos {
			return nil, false
		}
		result = nil

	case 0x5: // ASCII / Latin-1 string
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistStringBytes || nextPos > d.offsetTableAt || count > d.offsetTableAt-nextPos {
			return nil, false
		}
		raw := d.data[nextPos : nextPos+count]
		if utf8.Valid(raw) {
			result = string(raw)
		} else {
			runes := make([]rune, len(raw))
			for i, b := range raw {
				runes[i] = rune(b)
			}
			result = string(runes)
		}

	case 0x6: // UTF-16BE string (count is number of UTF-16 code units)
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistStringBytes/2 {
			return nil, false
		}
		byteLen := count * 2
		if nextPos > d.offsetTableAt || byteLen > d.offsetTableAt-nextPos {
			return nil, false
		}
		result = decodeUTF16Bytes(d.data[nextPos:nextPos+byteLen], binary.BigEndian)

	case 0x7: // UTF-8 string
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistStringBytes || nextPos > d.offsetTableAt || count > d.offsetTableAt-nextPos {
			return nil, false
		}
		raw := d.data[nextPos : nextPos+count]
		if !utf8.Valid(raw) {
			return nil, false
		}
		result = string(raw)

	case 0x8: // UID
		byteLen := uint64(info) + 1
		if pos+1 > d.offsetTableAt || byteLen > d.offsetTableAt-(pos+1) {
			return nil, false
		}
		result = nil

	case 0xA, 0xB, 0xC: // Array / OrdSet / Set
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistContainerSize {
			return nil, false
		}
		refsBytes := count * uint64(d.refSize)
		if nextPos > d.offsetTableAt || refsBytes > d.offsetTableAt-nextPos {
			return nil, false
		}
		result = nil

	case 0xD: // Dictionary
		count, nextPos, ok := d.readCount(pos+1, info)
		if !ok || count > maxBplistContainerSize {
			return nil, false
		}
		pairBytes := count * 2 * uint64(d.refSize)
		if nextPos > d.offsetTableAt || pairBytes > d.offsetTableAt-nextPos {
			return nil, false
		}
		valBase := nextPos + count*uint64(d.refSize)
		dict := make(map[string]any, int(count))
		for i := uint64(0); i < count; i++ {
			kRef, ok1 := d.readSizedUint(nextPos+i*uint64(d.refSize), d.refSize)
			vRef, ok2 := d.readSizedUint(valBase+i*uint64(d.refSize), d.refSize)
			if !ok1 || !ok2 {
				return nil, false
			}
			kObj, okK := d.decodeObject(kRef, depth+1, stack)
			if !okK {
				return nil, false
			}
			kStr, isStr := kObj.(string)
			if !isStr {
				continue
			}
			vObj, okV := d.decodeObject(vRef, depth+1, stack)
			if !okV {
				return nil, false
			}
			dict[kStr] = vObj
		}
		result = dict

	default:
		return nil, false
	}

	d.memo[objIdx] = result
	return result, true
}
