package apps

import (
	"path/filepath"
	"strings"
)

type winShortcutMeta struct {
	LinkPath   string
	TargetPath string
	Arguments  string
	Name       string
}

type winAppPathEntry struct {
	KeyName string
	ExePath string
}

type winUninstallEntry struct {
	DisplayName     string
	DisplayIcon     string
	InstallLocation string
	SystemComponent bool
	ParentKeyName   string
	ReleaseType     string
}

// KnownFolder GUID prefixes used by Windows shell:AppsFolder IDs for classic Win32 desktop apps.
var winKnownFolderGUIDEnv = map[string]struct {
	envKey   string
	fallback string
}{
	"{6d809377-6af0-444b-8957-a3773f02200e}": {envKey: "ProgramFiles", fallback: `C:\Program Files`},
	"{7c5a40ef-a0fb-4bfc-874a-c0f2e0b9fa8e}": {envKey: "ProgramFiles(x86)", fallback: `C:\Program Files (x86)`},
	"{905e63b6-c1bf-494e-b29c-65b732d3d21a}": {envKey: "ProgramFiles", fallback: `C:\Program Files`},
	"{1ac14e77-02e7-4e5d-b744-2eb1ae5198b7}": {envKey: "SystemRoot", fallback: `C:\Windows\System32`},
	"{d65231b0-b2f1-4857-a4ce-a8e7c6ea7d27}": {envKey: "SystemRoot", fallback: `C:\Windows\SysWOW64`},
	"{f38bf404-1d43-42f2-9305-67de0b28fc23}": {envKey: "SystemRoot", fallback: `C:\Windows`},
}

// mergeWindowsApps supplements mygo's shell:AppsFolder list with Start Menu shortcuts,
// Desktop / Taskbar-pinned app shortcuts, Registry App Paths, and 64/32-bit Uninstall entries,
// deduplicating cleanly by both normalized display name and resolved executable target path.
func mergeWindowsApps(
	base []InstalledApp,
	startMenuLinks []winShortcutMeta,
	desktopLinks []winShortcutMeta,
	taskbarLinks []winShortcutMeta,
	appPaths []winAppPathEntry,
	uninstalls []winUninstallEntry,
	getenv func(string) string,
	existsFn func(string) bool,
	listDirFn func(string) []string,
) []InstalledApp {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if existsFn == nil {
		existsFn = func(string) bool { return false }
	}
	if listDirFn == nil {
		listDirFn = func(string) []string { return nil }
	}

	out := make([]InstalledApp, 0, len(base)+len(startMenuLinks)+len(desktopLinks)+len(appPaths))
	seenNames := make(map[string]struct{}, len(base)*2)
	seenPaths := make(map[string]struct{}, len(base)*2)
	seenExes := make(map[string]struct{}, len(base)*2)

	recordBase := func(a InstalledApp) {
		out = append(out, a)
		if nk := normalizeWinAppNameKey(a.Name); nk != "" {
			seenNames[nk] = struct{}{}
		}
		if pk := normalizeWinPathKey(a.Path); pk != "" {
			seenPaths[pk] = struct{}{}
		}
		if exeKey := extractAppsFolderExeKey(a.ID, a.Path, getenv); exeKey != "" {
			seenExes[exeKey] = struct{}{}
		}
	}

	for _, a := range base {
		recordBase(a)
	}

	addShortcut := func(sc winShortcutMeta) {
		linkPath := strings.TrimSpace(sc.LinkPath)
		if linkPath == "" {
			return
		}
		linkKey := normalizeWinPathKey(linkPath)
		if _, dup := seenPaths[linkKey]; dup {
			return
		}

		lowerLink := strings.ToLower(linkPath)
		isAppRef := strings.HasSuffix(lowerLink, ".appref-ms")

		displayName := cleanWindowsAppDisplayName(sc.Name, linkPath)
		if displayName == "" || isIgnoredWinAppName(displayName) {
			return
		}

		var targetExeKey string
		if !isAppRef {
			target := expandWindowsEnv(strings.TrimSpace(sc.TargetPath), getenv)
			if target == "" || !existsFn(target) {
				return
			}
			if !isAllowedWinShortcutTarget(target, sc.Arguments, displayName) {
				return
			}
			// For Electron Squirrel shortcuts (`Update.exe --processStart Foo.exe`),
			// build a unique target key using the processStart executable so distinct Squirrel apps don't collide.
			if procName := extractSquirrelProcessStart(target, sc.Arguments); procName != "" {
				targetExeKey = normalizeWinPathKey(filepath.Join(winPathDir(target), procName))
			} else {
				targetExeKey = normalizeWinPathKey(target)
			}
		}

		nameKey := normalizeWinAppNameKey(displayName)
		if nameKey != "" {
			if _, dup := seenNames[nameKey]; dup {
				return
			}
		}
		if targetExeKey != "" {
			if _, dup := seenExes[targetExeKey]; dup {
				return
			}
		}

		seenPaths[linkKey] = struct{}{}
		if nameKey != "" {
			seenNames[nameKey] = struct{}{}
		}
		if targetExeKey != "" {
			seenExes[targetExeKey] = struct{}{}
		}

		out = append(out, InstalledApp{
			ID:   linkPath,
			Name: displayName,
			Path: linkPath,
		})
	}

	// 1. Start Menu shortcuts (highest fidelity: preserves exact shortcut name, icon & arguments).
	for _, sc := range startMenuLinks {
		addShortcut(sc)
	}
	// 2. Desktop & Public Desktop app shortcuts (catches portable/green tools & desktop-only installs).
	for _, sc := range desktopLinks {
		addShortcut(sc)
	}
	// 3. Taskbar-pinned app shortcuts.
	for _, sc := range taskbarLinks {
		addShortcut(sc)
	}

	addDirectExe := func(displayName, rawExe string) {
		exe := expandWindowsEnv(stripWinQuotes(rawExe), getenv)
		if exe == "" || !strings.HasSuffix(strings.ToLower(exe), ".exe") {
			return
		}
		if !existsFn(exe) {
			return
		}
		name := cleanWindowsAppDisplayName(displayName, exe)
		if name == "" || isIgnoredWinAppName(name) {
			return
		}
		if !isAllowedWinDirectExe(exe, name) {
			return
		}

		exeKey := normalizeWinPathKey(exe)
		nameKey := normalizeWinAppNameKey(name)
		if _, dup := seenExes[exeKey]; dup {
			return
		}
		if _, dup := seenPaths[exeKey]; dup {
			return
		}
		if nameKey != "" {
			if _, dup := seenNames[nameKey]; dup {
				return
			}
		}

		seenExes[exeKey] = struct{}{}
		seenPaths[exeKey] = struct{}{}
		if nameKey != "" {
			seenNames[nameKey] = struct{}{}
		}

		out = append(out, InstalledApp{
			ID:   exe,
			Name: name,
			Path: exe,
		})
	}

	// 4. Registry App Paths (e.g. Xshell.exe, WinRAR.exe, chrome.exe, notepad++.exe).
	for _, ap := range appPaths {
		stem := cleanWindowsAppDisplayName(ap.KeyName, ap.ExePath)
		addDirectExe(stem, ap.ExePath)
	}

	// 5. Registry Uninstall entries (64-bit HKLM, 32-bit WOW6432Node HKLM, and HKCU).
	for _, u := range uninstalls {
		if u.SystemComponent || strings.TrimSpace(u.ParentKeyName) != "" {
			continue
		}
		relLower := strings.ToLower(strings.TrimSpace(u.ReleaseType))
		if strings.Contains(relLower, "update") || strings.Contains(relLower, "hotfix") {
			continue
		}
		name := cleanWindowsAppDisplayName(u.DisplayName, "")
		if name == "" || isIgnoredWinAppName(name) || isIgnoredUninstallRuntime(name) {
			continue
		}

		exe := parseWindowsDisplayIconExe(u.DisplayIcon, getenv)
		if exe != "" && (!existsFn(exe) || !isAllowedWinDirectExe(exe, name)) {
			exe = ""
		}
		if exe == "" {
			installDir := expandWindowsEnv(stripWinQuotes(u.InstallLocation), getenv)
			if installDir != "" {
				exe = pickExeFromInstallDir(name, installDir, listDirFn(installDir), existsFn)
			}
		}
		if exe == "" {
			continue
		}
		addDirectExe(name, exe)
	}

	return out
}

func normalizeWinPathKey(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, `\`, "/")
	for strings.Contains(s, "//") && !strings.HasPrefix(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	s = strings.TrimRight(s, "/")
	return strings.ToLower(s)
}

func normalizeWinAppNameKey(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false
	for _, r := range s {
		if r == ' ' || r == '\t' || r == '\u3000' {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func extractAppsFolderExeKey(id, path string, getenv func(string) string) string {
	cand := strings.TrimSpace(id)
	if cand == "" {
		lower := strings.ToLower(strings.TrimSpace(path))
		if strings.HasPrefix(lower, `shell:appsfolder\`) {
			cand = strings.TrimSpace(path[len(`shell:appsfolder\`):])
		}
	}
	if cand == "" || !strings.HasSuffix(strings.ToLower(cand), ".exe") {
		return ""
	}

	// Expand Windows KnownFolder GUID prefix (e.g. "{6D809377-...}\7-Zip\7zFM.exe").
	if strings.HasPrefix(cand, "{") {
		if closeIdx := strings.IndexByte(cand, '}'); closeIdx > 0 && closeIdx+1 < len(cand) {
			guidKey := strings.ToLower(cand[:closeIdx+1])
			rest := strings.TrimLeft(cand[closeIdx+1:], `\/`)
			if info, ok := winKnownFolderGUIDEnv[guidKey]; ok {
				base := strings.TrimSpace(getenv(info.envKey))
				if base == "" {
					base = info.fallback
				} else if guidKey == "{1ac14e77-02e7-4e5d-b744-2eb1ae5198b7}" {
					base = base + `\System32`
				} else if guidKey == "{d65231b0-b2f1-4857-a4ce-a8e7c6ea7d27}" {
					base = base + `\SysWOW64`
				}
				return normalizeWinPathKey(base + `\` + rest)
			}
		}
	}

	// Direct absolute drive path inside ID (e.g. "C:\Tools\Xshell\Xshell.exe").
	if len(cand) >= 3 && cand[1] == ':' && (cand[2] == '\\' || cand[2] == '/') {
		return normalizeWinPathKey(cand)
	}
	return ""
}

func cleanWindowsAppDisplayName(rawName, fallbackPath string) string {
	s := strings.TrimSpace(rawName)
	if s == "" && fallbackPath != "" {
		s = winPathBase(fallbackPath)
	}
	lower := strings.ToLower(s)
	for _, ext := range []string{".appref-ms", ".lnk", ".exe", ".url"} {
		if strings.HasSuffix(lower, ext) && len(s) > len(ext) {
			s = s[:len(s)-len(ext)]
			lower = strings.ToLower(s)
			break
		}
	}
	for _, suf := range []string{" - shortcut", " - 快捷方式", " - 捷径", "（快捷方式）", "(快捷方式)"} {
		if strings.HasSuffix(lower, suf) && len(s) > len(suf) {
			s = strings.TrimSpace(s[:len(s)-len(suf)])
			lower = strings.ToLower(s)
		}
	}
	return strings.TrimSpace(s)
}

func stripWinQuotes(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' {
		if end := strings.IndexByte(s[1:], '"'); end >= 0 {
			return strings.TrimSpace(s[1 : 1+end])
		}
	}
	return strings.Trim(s, `"`)
}

// expandWindowsEnv expands Windows %VAR% references cleanly across all platforms.
func expandWindowsEnv(raw string, getenv func(string) string) string {
	if raw == "" || !strings.ContainsRune(raw, '%') || getenv == nil {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '%' {
			end := strings.IndexByte(raw[i+1:], '%')
			if end > 0 {
				varName := raw[i+1 : i+1+end]
				if val := getenv(varName); val != "" {
					b.WriteString(val)
					i += end + 2
					continue
				}
			}
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String()
}

func parseWindowsDisplayIconExe(raw string, getenv func(string) string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Handle quoted form: `"C:\Program Files (x86)\NetSarang\Xshell 7\Xshell.exe",0`
	if strings.HasPrefix(s, `"`) {
		s = stripWinQuotes(s)
	} else if commaIdx := strings.LastIndexByte(s, ','); commaIdx > 0 {
		// Unquoted form with trailing icon resource index: `C:\...\Xshell.exe,0` or `,-101`
		tail := strings.TrimSpace(s[commaIdx+1:])
		if isSignedDigits(tail) {
			s = strings.TrimSpace(s[:commaIdx])
		}
	}
	s = expandWindowsEnv(strings.TrimSpace(s), getenv)
	if !strings.HasSuffix(strings.ToLower(s), ".exe") {
		return ""
	}
	return s
}

func isSignedDigits(s string) bool {
	if s == "" {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isIgnoredWinAppName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	for _, kw := range []string{
		"uninstall",
		"uninst",
		"卸载",
		"删除程序",
		"readme",
		"自述",
		"license",
		"许可协议",
		"release notes",
		"更新日志",
		"发行说明",
		"官方网站",
		"visit website",
		"homepage",
		"用户手册",
		"documentation",
		"online help",
		"帮助文档",
		"修复工具",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isIgnoredUninstallRuntime(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, kw := range []string{
		"microsoft visual c++",
		"redistributable",
		"windows sdk",
		"windows software development kit",
		".net runtime",
		".net desktop runtime",
		"asp.net core",
		"webview2 runtime",
		"microsoft edge webview2",
		"update for ",
		"security update",
		"hotfix for ",
		"driver package",
		"vulkan run time",
		"directx ",
		"nvidia graphics driver",
		"intel(r) ",
		"realtek ",
		"bonjour",
		"apple mobile device support",
		"apple application support",
		"python launcher",
		"clickonce bootstrapper",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func isAllowedWinShortcutTarget(targetPath, args, displayName string) bool {
	lower := strings.ToLower(strings.TrimSpace(targetPath))
	if !strings.HasSuffix(lower, ".exe") && !strings.HasSuffix(lower, ".msc") && !strings.HasSuffix(lower, ".appref-ms") {
		return false
	}
	if extractSquirrelProcessStart(targetPath, args) != "" {
		return true
	}
	// MSI advertised shortcuts in Start Menu often resolve GetPath() to C:\Windows\Installer\{GUID}\*.exe;
	// launching the .lnk file itself via ShellExecuteExW invokes Windows Installer cleanly.
	if isWindowsInstallerStubPath(targetPath) {
		return !isIgnoredWinAppName(displayName)
	}
	return isAllowedWinDirectExe(targetPath, displayName)
}

func isWindowsInstallerStubPath(p string) bool {
	norm := normalizeWinPathKey(p)
	return strings.Contains(norm, "/windows/installer/")
}

func extractSquirrelProcessStart(targetPath, args string) string {
	base := strings.ToLower(winPathBase(targetPath))
	if base != "update.exe" && base != "squirrel.exe" {
		return ""
	}
	fields := strings.Fields(args)
	for i := 0; i < len(fields)-1; i++ {
		if strings.EqualFold(fields[i], "--processStart") {
			proc := strings.Trim(fields[i+1], `"'`)
			if strings.HasSuffix(strings.ToLower(proc), ".exe") {
				return proc
			}
		}
	}
	return ""
}

func isAllowedWinDirectExe(exePath, displayName string) bool {
	if isWindowsInstallerStubPath(exePath) {
		return false
	}
	base := strings.ToLower(winPathBase(exePath))
	if base == "" {
		return false
	}
	// Exact system/helper binaries that shouldn't appear as standalone apps unless explicitly named.
	switch base {
	case "msiexec.exe", "rundll32.exe", "regsvr32.exe", "wscript.exe", "cscript.exe",
		"update.exe", "squirrel.exe", "elevate.exe", "crashpad_handler.exe",
		"crashreporter.exe", "createdump.exe", "installer.exe", "setup.exe",
		"uninst.exe", "uninstall.exe", "unins000.exe", "unins001.exe", "unins002.exe",
		"nsuninst.exe", "au_.exe", "maintenancetool.exe", "vcredist_x64.exe", "vcredist_x86.exe":
		return false
	case "cmd.exe":
		dl := strings.ToLower(displayName)
		return strings.Contains(dl, "command prompt") || strings.Contains(dl, "命令提示符")
	}

	stem := strings.TrimSuffix(base, ".exe")
	for _, badSub := range []string{
		"unins",
		"uninstall",
		"crashreport",
		"crashpad",
		"bugreport",
		"updater",
		"autoupdate",
		"vc_redist",
		"helper",
		"daemon",
		"service",
		"repair",
	} {
		if strings.Contains(stem, badSub) {
			return false
		}
	}
	return true
}

func pickExeFromInstallDir(displayName, installDir string, entries []string, existsFn func(string) bool) string {
	if len(entries) == 0 {
		return ""
	}
	tokens := extractAlphaNumTokens(displayName)
	bestPath := ""
	bestScore := 0

	for _, entry := range entries {
		if !strings.HasSuffix(strings.ToLower(entry), ".exe") {
			continue
		}
		fullPath := joinWinPath(installDir, entry)
		if !isAllowedWinDirectExe(fullPath, displayName) {
			continue
		}
		if existsFn != nil && !existsFn(fullPath) {
			continue
		}

		stem := strings.ToLower(strings.TrimSuffix(winPathBase(entry), ".exe"))
		if stem == "" {
			continue
		}
		score := scoreExeNameMatch(stem, tokens)
		if score > bestScore {
			bestScore = score
			bestPath = fullPath
		}
	}
	return bestPath
}

func scoreExeNameMatch(exeStem string, displayTokens []string) int {
	if len(displayTokens) == 0 {
		return 0
	}
	joined := strings.Join(displayTokens, "")
	if exeStem == joined {
		return 100
	}
	if exeStem == displayTokens[0] {
		return 95
	}
	if len(displayTokens[0]) >= 3 && strings.HasPrefix(exeStem, displayTokens[0]) {
		return 85
	}
	if len(exeStem) >= 3 && strings.HasPrefix(joined, exeStem) {
		return 80
	}
	best := 0
	for _, tok := range displayTokens {
		if len(tok) < 3 {
			continue
		}
		if exeStem == tok {
			if 92 > best {
				best = 92
			}
		} else if strings.Contains(exeStem, tok) || strings.Contains(tok, exeStem) {
			if 70 > best {
				best = 70
			}
		}
	}
	return best
}

func extractAlphaNumTokens(s string) []string {
	lower := strings.ToLower(strings.TrimSpace(s))
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func winPathBase(p string) string {
	clean := strings.TrimRight(strings.TrimSpace(p), `\/`)
	if i := strings.LastIndexAny(clean, `\/`); i >= 0 {
		return clean[i+1:]
	}
	return clean
}

func winPathDir(p string) string {
	clean := strings.TrimRight(strings.TrimSpace(p), `\/`)
	if i := strings.LastIndexAny(clean, `\/`); i >= 0 {
		return clean[:i]
	}
	return ""
}

func joinWinPath(dir, elem string) string {
	d := strings.TrimRight(strings.TrimSpace(dir), `\/`)
	if d == "" {
		return elem
	}
	sep := `\`
	if strings.Contains(d, "/") && !strings.Contains(d, `\`) {
		sep = "/"
	}
	return d + sep + elem
}
