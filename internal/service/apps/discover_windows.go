//go:build windows

package apps

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	winCoinitApartmentThreaded = 0x2
	winMaxShortcutsPerGroup    = 2000
	winMaxStartMenuDepth       = 5
	winMaxDesktopDepth         = 1
)

type comUnknown struct {
	vtbl *[16]uintptr
}

var (
	winModOle32             = syscall.NewLazyDLL("ole32.dll")
	winProcCoInitializeEx   = winModOle32.NewProc("CoInitializeEx")
	winProcCoUninitialize   = winModOle32.NewProc("CoUninitialize")
	winProcCoCreateInstance = winModOle32.NewProc("CoCreateInstance")

	// Shell Link COM CLSID / IIDs
	clsidShellLinkW = windows.GUID{Data1: 0x00021401, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIShellLinkW  = windows.GUID{Data1: 0x000214F9, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	iidIPersistFile = windows.GUID{Data1: 0x0000010B, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
)

// supplementPlatformApps enriches Windows shell:AppsFolder results with Start Menu shortcuts,
// Desktop / Public Desktop / Taskbar-pinned app shortcuts, Registry App Paths, and 64/32-bit Uninstall entries.
func supplementPlatformApps(base []InstalledApp) []InstalledApp {
	startMenuDirs := collectWindowsStartMenuDirs()
	desktopDirs := collectWindowsDesktopDirs()
	taskbarDirs := collectWindowsTaskbarDirs()

	var startLinks, deskLinks, taskLinks []winShortcutMeta
	runInWinSTA(func() {
		startLinks = scanWindowsShortcutDirs(startMenuDirs, winMaxStartMenuDepth)
		deskLinks = scanWindowsShortcutDirs(desktopDirs, winMaxDesktopDepth)
		taskLinks = scanWindowsShortcutDirs(taskbarDirs, 0)
	})

	appPaths := readWindowsRegistryAppPaths()
	uninstalls := readWindowsRegistryUninstalls()

	return mergeWindowsApps(
		base,
		startLinks,
		deskLinks,
		taskLinks,
		appPaths,
		uninstalls,
		os.Getenv,
		winFileExists,
		winListDirNames,
	)
}

func runInWinSTA(fn func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := winProcCoInitializeEx.Call(0, winCoinitApartmentThreaded)
	if hr == 0 || hr == 1 {
		defer winProcCoUninitialize.Call()
	}
	fn()
}

func dedupExistingDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	seen := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		clean := strings.TrimSpace(d)
		if clean == "" {
			continue
		}
		clean = filepath.Clean(clean)
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			continue
		}
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func collectWindowsStartMenuDirs() []string {
	var cands []string
	if p, err := windows.KnownFolderPath(windows.FOLDERID_CommonPrograms, 0); err == nil && p != "" {
		cands = append(cands, p)
	}
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Programs, 0); err == nil && p != "" {
		cands = append(cands, p)
	}
	if pd := strings.TrimSpace(os.Getenv("ProgramData")); pd != "" {
		cands = append(cands, filepath.Join(pd, "Microsoft", "Windows", "Start Menu", "Programs"))
	}
	if ad := strings.TrimSpace(os.Getenv("APPDATA")); ad != "" {
		cands = append(cands, filepath.Join(ad, "Microsoft", "Windows", "Start Menu", "Programs"))
	}
	return dedupExistingDirs(cands)
}

func collectWindowsDesktopDirs() []string {
	var cands []string
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Desktop, 0); err == nil && p != "" {
		cands = append(cands, p)
	}
	if p, err := windows.KnownFolderPath(windows.FOLDERID_PublicDesktop, 0); err == nil && p != "" {
		cands = append(cands, p)
	}
	if up := strings.TrimSpace(os.Getenv("USERPROFILE")); up != "" {
		cands = append(cands, filepath.Join(up, "Desktop"), filepath.Join(up, "桌面"))
	}
	for _, envKey := range []string{"OneDrive", "OneDriveCommercial", "OneDriveConsumer"} {
		if od := strings.TrimSpace(os.Getenv(envKey)); od != "" {
			cands = append(cands, filepath.Join(od, "Desktop"), filepath.Join(od, "桌面"))
		}
	}
	if pub := strings.TrimSpace(os.Getenv("PUBLIC")); pub != "" {
		cands = append(cands, filepath.Join(pub, "Desktop"))
	}
	return dedupExistingDirs(cands)
}

func collectWindowsTaskbarDirs() []string {
	var cands []string
	if ad := strings.TrimSpace(os.Getenv("APPDATA")); ad != "" {
		cands = append(cands, filepath.Join(ad, "Microsoft", "Internet Explorer", "Quick Launch", "User Pinned", "TaskBar"))
	}
	return dedupExistingDirs(cands)
}

func scanWindowsShortcutDirs(roots []string, maxDepth int) []winShortcutMeta {
	if len(roots) == 0 {
		return nil
	}
	out := make([]winShortcutMeta, 0, 64)
	for _, root := range roots {
		rootClean := filepath.Clean(root)
		_ = filepath.WalkDir(rootClean, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if len(out) >= winMaxShortcutsPerGroup {
				return fs.SkipAll
			}
			if path == rootClean {
				return nil
			}
			rel, relErr := filepath.Rel(rootClean, path)
			if relErr != nil {
				return nil
			}
			depth := strings.Count(rel, string(os.PathSeparator))
			if d.IsDir() {
				if depth > maxDepth {
					return filepath.SkipDir
				}
				return nil
			}
			if depth > maxDepth {
				return nil
			}

			lower := strings.ToLower(d.Name())
			if !strings.HasSuffix(lower, ".lnk") && !strings.HasSuffix(lower, ".appref-ms") {
				return nil
			}

			meta := winShortcutMeta{
				LinkPath: path,
				Name:     d.Name(),
			}
			if strings.HasSuffix(lower, ".lnk") {
				meta.TargetPath, meta.Arguments = resolveWindowsLnkCOM(path)
			}
			out = append(out, meta)
			return nil
		})
	}
	return out
}

// resolveWindowsLnkCOM resolves a Windows .lnk file's target path and arguments via IShellLinkW.
// Must be invoked inside an initialized STA COM apartment.
func resolveWindowsLnkCOM(lnkPath string) (targetPath, args string) {
	const clsctxInprocServer = 0x1
	var linkObj *comUnknown
	r, _, _ := winProcCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidShellLinkW)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIShellLinkW)),
		uintptr(unsafe.Pointer(&linkObj)),
	)
	if int32(r) < 0 || linkObj == nil {
		return "", ""
	}
	defer comRelease(linkObj)

	var persistObj *comUnknown
	// IUnknown::QueryInterface is vtable slot 0
	if hr := comVCall(linkObj, 0, uintptr(unsafe.Pointer(&iidIPersistFile)), uintptr(unsafe.Pointer(&persistObj))); int32(hr) < 0 || persistObj == nil {
		return "", ""
	}
	defer comRelease(persistObj)

	pathU16, err := syscall.UTF16PtrFromString(lnkPath)
	if err != nil {
		return "", ""
	}
	// IPersistFile::Load is vtable slot 5 (STGM_READ = 0)
	if hr := comVCall(persistObj, 5, uintptr(unsafe.Pointer(pathU16)), 0); int32(hr) < 0 {
		return "", ""
	}
	runtime.KeepAlive(pathU16)

	var targetBuf [syscall.MAX_PATH * 2]uint16
	// IShellLinkW::GetPath is vtable slot 3 (SLGP_RAWPATH = 4 first, fallback to 0)
	if hr := comVCall(linkObj, 3, uintptr(unsafe.Pointer(&targetBuf[0])), uintptr(len(targetBuf)), 0, 4); int32(hr) >= 0 {
		targetPath = strings.TrimSpace(syscall.UTF16ToString(targetBuf[:]))
	}
	if targetPath == "" {
		if hr := comVCall(linkObj, 3, uintptr(unsafe.Pointer(&targetBuf[0])), uintptr(len(targetBuf)), 0, 0); int32(hr) >= 0 {
			targetPath = strings.TrimSpace(syscall.UTF16ToString(targetBuf[:]))
		}
	}

	var argsBuf [1024]uint16
	// IShellLinkW::GetArguments is vtable slot 10
	if hr := comVCall(linkObj, 10, uintptr(unsafe.Pointer(&argsBuf[0])), uintptr(len(argsBuf))); int32(hr) >= 0 {
		args = strings.TrimSpace(syscall.UTF16ToString(argsBuf[:]))
	}

	return targetPath, args
}

func comRelease(obj *comUnknown) {
	if obj != nil {
		// IUnknown::Release is vtable slot 2
		_ = comVCall(obj, 2)
	}
}

func comVCall(obj *comUnknown, slot int, args ...uintptr) uintptr {
	fn := obj.vtbl[slot]
	var callArgs [8]uintptr
	callArgs[0] = uintptr(unsafe.Pointer(obj))
	n := copy(callArgs[1:], args)
	r, _, _ := syscall.SyscallN(fn, callArgs[:1+n]...)
	return r
}

func readWindowsRegistryAppPaths() []winAppPathEntry {
	const subPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths`
	var out []winAppPathEntry
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		k, err := registry.OpenKey(root, subPath, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		names, err := k.ReadSubKeyNames(-1)
		_ = k.Close()
		if err != nil {
			continue
		}
		for _, subName := range names {
			sk, err := registry.OpenKey(root, subPath+`\`+subName, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			exePath, _, valErr := sk.GetStringValue("")
			_ = sk.Close()
			if valErr != nil || strings.TrimSpace(exePath) == "" {
				continue
			}
			out = append(out, winAppPathEntry{
				KeyName: subName,
				ExePath: exePath,
			})
		}
	}
	return out
}

func readWindowsRegistryUninstalls() []winUninstallEntry {
	sources := []struct {
		root registry.Key
		path string
	}{
		{registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`},
		{registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
	}

	var out []winUninstallEntry
	for _, src := range sources {
		k, err := registry.OpenKey(src.root, src.path, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		names, err := k.ReadSubKeyNames(-1)
		_ = k.Close()
		if err != nil {
			continue
		}
		for _, subName := range names {
			sk, err := registry.OpenKey(src.root, src.path+`\`+subName, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			dispName, _, _ := sk.GetStringValue("DisplayName")
			dispIcon, _, _ := sk.GetStringValue("DisplayIcon")
			instLoc, _, _ := sk.GetStringValue("InstallLocation")
			parentKey, _, _ := sk.GetStringValue("ParentKeyName")
			relType, _, _ := sk.GetStringValue("ReleaseType")
			sysComp, _, _ := sk.GetIntegerValue("SystemComponent")
			_ = sk.Close()

			if strings.TrimSpace(dispName) == "" {
				continue
			}
			out = append(out, winUninstallEntry{
				DisplayName:     dispName,
				DisplayIcon:     dispIcon,
				InstallLocation: instLoc,
				SystemComponent: sysComp == 1,
				ParentKeyName:   parentKey,
				ReleaseType:     relType,
			})
		}
	}
	return out
}

func winFileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func winListDirNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}
