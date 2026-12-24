package apps

import (
	"strings"
	"testing"
)

func TestMergeWindowsApps_DiscoversXshellAndDeduplicatesCleanly(t *testing.T) {
	env := map[string]string{
		"ProgramFiles":      `C:\Program Files`,
		"ProgramFiles(x86)": `C:\Program Files (x86)`,
		"SystemRoot":        `C:\Windows`,
	}
	getenv := func(k string) string { return env[k] }

	existingFiles := map[string]bool{
		`c:/program files/7-zip/7zfm.exe`:                         true,
		`c:/program files (x86)/netsarang/xshell 7/xshell.exe`:    true,
		`d:/tools/xftp/xftp.exe`:                                  true,
		`d:/tools/finalshell/finalshell.exe`:                      true,
		`c:/users/alice/appdata/local/postman/update.exe`:         true,
		`d:/tools/navicat/navicat.exe`:                            true,
		`d:/tools/navicat/unins000.exe`:                           true,
		`c:/program files (x86)/netsarang/xshell 7/nsuninst.exe`:  true,
		`d:/docs/quarterly_report.docx`:                           true,
		`c:/program files/mobaxterm/mobaxterm.exe`:                true,
		`c:/program files/another-redis/another-redis.exe`:        true,
		`c:/program files/vc-runtime/vcredist_x64.exe`:            true,
		`c:/program files/custom-ide/customide.exe`:               true,
		`c:/program files/custom-ide/customide-crashreporter.exe`: true,
		`c:/program files/custom-ide/uninstall.exe`:               true,
	}
	existsFn := func(p string) bool {
		return existingFiles[normalizeWinPathKey(p)]
	}
	dirEntries := map[string][]string{
		`c:/program files/custom-ide`: {
			"uninstall.exe",
			"customide-crashreporter.exe",
			"CustomIDE.exe",
			"readme.txt",
		},
	}
	listDirFn := func(dir string) []string {
		return dirEntries[normalizeWinPathKey(dir)]
	}

	// Base apps returned by mygo.Shell.InstalledApps() (FOLDERID_AppsFolder): Xshell is missing!
	base := []InstalledApp{
		{
			ID:   `{6D809377-6AF0-444B-8957-A3773F02200E}\7-Zip\7zFM.exe`,
			Name: "7-Zip File Manager",
			Path: `shell:AppsFolder\{6D809377-6AF0-444B-8957-A3773F02200E}\7-Zip\7zFM.exe`,
		},
		{
			ID:   `AnotherRedisDesktopManager`,
			Name: "Another Redis Desktop Manager",
			Path: `shell:AppsFolder\AnotherRedisDesktopManager`,
		},
	}

	startMenuLinks := []winShortcutMeta{
		// Duplicate of 7-Zip already present in AppsFolder (different shortcut name, same target exe via KnownFolder GUID!)
		{
			LinkPath:   `C:\ProgramData\Microsoft\Windows\Start Menu\Programs\7-Zip\7-Zip.lnk`,
			TargetPath: `C:\Program Files\7-Zip\7zFM.exe`,
			Name:       "7-Zip.lnk",
		},
		// Uninstaller shortcut in Start Menu -> must be filtered out
		{
			LinkPath:   `C:\ProgramData\Microsoft\Windows\Start Menu\Programs\NetSarang\Uninstall Xshell 7.lnk`,
			TargetPath: `C:\Program Files (x86)\NetSarang\Xshell 7\nsuninst.exe`,
			Name:       "Uninstall Xshell 7.lnk",
		},
		// Electron Squirrel shortcut using Update.exe --processStart -> must be kept!
		{
			LinkPath:   `C:\Users\Alice\AppData\Roaming\Microsoft\Windows\Start Menu\Programs\Postman\Postman.lnk`,
			TargetPath: `C:\Users\Alice\AppData\Local\Postman\Update.exe`,
			Arguments:  `--processStart "Postman.exe"`,
			Name:       "Postman.lnk",
		},
	}

	desktopLinks := []winShortcutMeta{
		// Portable Xftp on Desktop with Chinese shortcut suffix -> must be kept & suffix stripped
		{
			LinkPath:   `D:\Desktop\Xftp - 快捷方式.lnk`,
			TargetPath: `D:\Tools\Xftp\Xftp.exe`,
			Name:       "Xftp - 快捷方式.lnk",
		},
		// Desktop shortcut to a Word document -> must NOT pollute app launcher
		{
			LinkPath:   `D:\Desktop\季度汇报.lnk`,
			TargetPath: `D:\Docs\quarterly_report.docx`,
			Name:       "季度汇报.lnk",
		},
		// Desktop shortcut to broken/deleted target -> must be skipped
		{
			LinkPath:   `D:\Desktop\DeletedTool.lnk`,
			TargetPath: `D:\Tools\Gone\DeletedTool.exe`,
			Name:       "DeletedTool.lnk",
		},
	}

	taskbarLinks := []winShortcutMeta{
		// Taskbar-pinned FinalShell -> must be kept
		{
			LinkPath:   `C:\Users\Alice\AppData\Roaming\Microsoft\Internet Explorer\Quick Launch\User Pinned\TaskBar\FinalShell.lnk`,
			TargetPath: `D:\Tools\FinalShell\FinalShell.exe`,
			Name:       "FinalShell.lnk",
		},
		// Duplicate Xftp also pinned to Taskbar -> must be deduped by target exe
		{
			LinkPath:   `C:\Users\Alice\AppData\Roaming\Microsoft\Internet Explorer\Quick Launch\User Pinned\TaskBar\Xftp 7.lnk`,
			TargetPath: `D:\Tools\Xftp\Xftp.exe`,
			Name:       "Xftp 7.lnk",
		},
	}

	appPaths := []winAppPathEntry{
		// MobaXterm registered in App Paths -> must be kept
		{
			KeyName: "MobaXterm.exe",
			ExePath: `"C:\Program Files\MobaXterm\MobaXterm.exe"`,
		},
	}

	uninstalls := []winUninstallEntry{
		// NetSarang Xshell 7 in WOW6432Node\Uninstall with quoted DisplayIcon + ",0" -> MUST BE DISCOVERED!
		{
			DisplayName:     "Xshell 7",
			DisplayIcon:     `"%ProgramFiles(x86)%\NetSarang\Xshell 7\Xshell.exe",0`,
			InstallLocation: `%ProgramFiles(x86)%\NetSarang\Xshell 7\`,
		},
		// Navicat with unquoted DisplayIcon + ",0" -> must be discovered
		{
			DisplayName: "Navicat Premium 16",
			DisplayIcon: `D:\Tools\Navicat\navicat.exe,0`,
		},
		// App without DisplayIcon but with InstallLocation -> pick matching exe, skip uninstall/crashreporter
		{
			DisplayName:     "CustomIDE 2026",
			DisplayIcon:     "",
			InstallLocation: `C:\Program Files\Custom-IDE`,
		},
		// Visual C++ runtime -> must be filtered out
		{
			DisplayName: "Microsoft Visual C++ 2015-2022 Redistributable (x64)",
			DisplayIcon: `C:\Program Files\vc-runtime\vcredist_x64.exe`,
		},
		// SystemComponent / Hotfix -> must be filtered out
		{
			DisplayName:     "Internal Security Update",
			DisplayIcon:     `D:\Tools\Navicat\navicat.exe`,
			SystemComponent: true,
		},
		// Duplicate Another Redis Desktop Manager -> must be deduped by normalized name
		{
			DisplayName: "Another Redis Desktop Manager",
			DisplayIcon: `C:\Program Files\Another-Redis\another-redis.exe`,
		},
	}

	merged := mergeWindowsApps(
		base,
		startMenuLinks,
		desktopLinks,
		taskbarLinks,
		appPaths,
		uninstalls,
		getenv,
		existsFn,
		listDirFn,
	)

	byName := make(map[string]InstalledApp, len(merged))
	for _, a := range merged {
		if _, dup := byName[a.Name]; dup {
			t.Fatalf("duplicate app entry found for %q: %+v", a.Name, merged)
		}
		byName[a.Name] = a
	}

	// Verify all expected real apps are discovered.
	wantApps := map[string]string{
		"7-Zip File Manager":            `shell:AppsFolder\{6D809377-6AF0-444B-8957-A3773F02200E}\7-Zip\7zFM.exe`,
		"Another Redis Desktop Manager": `shell:AppsFolder\AnotherRedisDesktopManager`,
		"Postman":                       `C:\Users\Alice\AppData\Roaming\Microsoft\Windows\Start Menu\Programs\Postman\Postman.lnk`,
		"Xftp":                          `D:\Desktop\Xftp - 快捷方式.lnk`,
		"FinalShell":                    `C:\Users\Alice\AppData\Roaming\Microsoft\Internet Explorer\Quick Launch\User Pinned\TaskBar\FinalShell.lnk`,
		"MobaXterm":                     `C:\Program Files\MobaXterm\MobaXterm.exe`,
		"Xshell 7":                      `C:\Program Files (x86)\NetSarang\Xshell 7\Xshell.exe`,
		"Navicat Premium 16":            `D:\Tools\Navicat\navicat.exe`,
		"CustomIDE 2026":                `C:\Program Files\Custom-IDE\CustomIDE.exe`,
	}
	if len(merged) != len(wantApps) {
		t.Fatalf("merged app count = %d, want %d; got=%+v", len(merged), len(wantApps), merged)
	}
	for name, wantPath := range wantApps {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("expected app %q to be discovered, got=%+v", name, merged)
		}
		if got.Path != wantPath {
			t.Fatalf("app %q path = %q, want %q", name, got.Path, wantPath)
		}
	}

	// End-to-end search check through apps.Service: typing "Xshell" or "xs" MUST rank Xshell 7 #1!
	st, ms := openAppsTestDeps(t)
	svc, err := New(st, ms, &stubProvider{apps: merged})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer svc.Close()
	if err := svc.Refresh(); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	for _, q := range []string{"Xshell", "xshell", "xs", "xftp", "finalshell", "mobaxterm"} {
		hits := svc.Search(q, 5)
		if len(hits) == 0 {
			t.Fatalf("Search(%q) returned 0 hits", q)
		}
		if !strings.HasPrefix(strings.ToLower(hits[0].Name), strings.ToLower(q[:2])) {
			t.Fatalf("Search(%q) top hit = %q, unexpected", q, hits[0].Name)
		}
	}
	if hits := svc.Search("Xshell", 5); len(hits) == 0 || hits[0].Name != "Xshell 7" {
		t.Fatalf("Search('Xshell') top hit = %+v, want 'Xshell 7'", hits)
	}
}

func TestParseWindowsDisplayIconExe(t *testing.T) {
	getenv := func(k string) string {
		if k == "ProgramFiles(x86)" {
			return `C:\Program Files (x86)`
		}
		return ""
	}
	cases := []struct {
		raw  string
		want string
	}{
		{`"%ProgramFiles(x86)%\NetSarang\Xshell 7\Xshell.exe",0`, `C:\Program Files (x86)\NetSarang\Xshell 7\Xshell.exe`},
		{`C:\Tools\Xshell 8\Xshell.exe,0`, `C:\Tools\Xshell 8\Xshell.exe`},
		{`C:\Tools\Xshell 8\Xshell.exe,-101`, `C:\Tools\Xshell 8\Xshell.exe`},
		{`"C:\Tools\App, Inc\MyApp.exe",1`, `C:\Tools\App, Inc\MyApp.exe`},
		{`C:\Tools\App\icon.ico`, ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := parseWindowsDisplayIconExe(tc.raw, getenv); got != tc.want {
			t.Errorf("parseWindowsDisplayIconExe(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestMergeWindowsApps_MSIInstallerIconStubFallsBackToRealXshellExe(t *testing.T) {
	existing := map[string]bool{
		`c:/windows/installer/{12345678-aaaa-bbbb-cccc-1234567890ab}/arpproducticon.exe`: true,
		`c:/program files (x86)/netsarang/xshell 7/xshell.exe`:                           true,
		`c:/program files (x86)/netsarang/xshell 7/xshellcore.exe`:                       true,
		`c:/program files (x86)/netsarang/xshell 7/xagent.exe`:                           true,
		`c:/program files (x86)/netsarang/xshell 7/nsuninst.exe`:                         true,
	}
	existsFn := func(p string) bool { return existing[normalizeWinPathKey(p)] }
	listDirFn := func(dir string) []string {
		if normalizeWinPathKey(dir) == `c:/program files (x86)/netsarang/xshell 7` {
			return []string{"nsuninst.exe", "Xagent.exe", "XshellCore.exe", "Xshell.exe"}
		}
		return nil
	}

	uninstalls := []winUninstallEntry{
		{
			DisplayName:     "NetSarang Xshell 7",
			DisplayIcon:     `C:\Windows\Installer\{12345678-AAAA-BBBB-CCCC-1234567890AB}\ARPPRODUCTICON.exe`,
			InstallLocation: `C:\Program Files (x86)\NetSarang\Xshell 7\`,
		},
	}

	merged := mergeWindowsApps(nil, nil, nil, nil, nil, uninstalls, nil, existsFn, listDirFn)
	if len(merged) != 1 {
		t.Fatalf("expected 1 app, got %+v", merged)
	}
	wantExe := `C:\Program Files (x86)\NetSarang\Xshell 7\Xshell.exe`
	if merged[0].Path != wantExe {
		t.Fatalf("expected MSI DisplayIcon stub to fall back to real %q, got %q", wantExe, merged[0].Path)
	}
}
