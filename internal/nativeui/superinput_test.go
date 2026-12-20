package nativeui

import (
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/updater"
	"github.com/1518830942/mybox/internal/service/vault"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func TestPlatformLabelsCrossOS(t *testing.T) {
	restoreBase := SetPlatformOverride("darwin")
	defer restoreBase()

	if got := CurrentPlatform(); got != "darwin" {
		t.Fatalf("CurrentPlatform() = %q, want darwin", got)
	}
	if got := ModKeySymbol(); got != "⌘" {
		t.Fatalf("darwin ModKeySymbol() = %q, want ⌘", got)
	}
	if got := AltKeySymbol(); got != "⌥" {
		t.Fatalf("darwin AltKeySymbol() = %q, want ⌥", got)
	}
	if got := FormatModShortcut("K"); got != "⌘K" {
		t.Fatalf("darwin FormatModShortcut(K) = %q, want ⌘K", got)
	}
	if got := FormatModShortcut("↵"); got != "⌘↵" {
		t.Fatalf("darwin FormatModShortcut(↵) = %q, want ⌘↵", got)
	}
	if got := FormatModShortcut("⌫"); got != "⌘⌫" {
		t.Fatalf("darwin FormatModShortcut(⌫) = %q, want ⌘⌫", got)
	}
	if got := FormatModShortcut("z"); got != "⌘Z" {
		t.Fatalf("darwin FormatModShortcut(z) = %q, want ⌘Z", got)
	}
	if got := FormatIndexShortcut(0); got != "↵" {
		t.Fatalf("darwin FormatIndexShortcut(0) = %q, want ↵", got)
	}
	if got := FormatIndexShortcut(1); got != "⌘2" {
		t.Fatalf("darwin FormatIndexShortcut(1) = %q, want ⌘2", got)
	}
	if got := FormatIndexShortcut(8); got != "⌘9" {
		t.Fatalf("darwin FormatIndexShortcut(8) = %q, want ⌘9", got)
	}
	if got := FormatIndexShortcut(9); got != "" {
		t.Fatalf("darwin FormatIndexShortcut(9) = %q, want empty", got)
	}
	if got := FormatDisplayShortcut("Alt+Space"); got != "⌥Space" {
		t.Fatalf("darwin FormatDisplayShortcut(Alt+Space) = %q, want ⌥Space", got)
	}
	if got := FormatDisplayShortcut("CmdOrCtrl+Shift+Space"); got != "⌘⇧Space" {
		t.Fatalf("darwin FormatDisplayShortcut(CmdOrCtrl+Shift+Space) = %q, want ⌘⇧Space", got)
	}
	if got := RevealInFolderLabel(); got != "在访达中显示" {
		t.Fatalf("darwin RevealInFolderLabel() = %q", got)
	}
	if w := KeycapMinWidth(); w != 28 {
		t.Fatalf("darwin KeycapMinWidth() = %v, want 28", w)
	}

	// Verify 0-allocation index shortcut lookup.
	allocs := testing.AllocsPerRun(200, func() {
		for i := -1; i <= 10; i++ {
			_ = FormatIndexShortcut(i)
		}
	})
	if allocs != 0 {
		t.Fatalf("FormatIndexShortcut allocated %.2f times, want 0", allocs)
	}

	// Nested Windows override
	restoreWin := SetPlatformOverride("windows")
	if got := CurrentPlatform(); got != "windows" {
		t.Fatalf("CurrentPlatform() = %q, want windows", got)
	}
	if got := ModKeySymbol(); got != "Ctrl+" {
		t.Fatalf("windows ModKeySymbol() = %q, want Ctrl+", got)
	}
	if got := AltKeySymbol(); got != "Alt+" {
		t.Fatalf("windows AltKeySymbol() = %q, want Alt+", got)
	}
	if got := FormatModShortcut("K"); got != "Ctrl+K" {
		t.Fatalf("windows FormatModShortcut(K) = %q, want Ctrl+K", got)
	}
	if got := FormatModShortcut("⌫"); got != "Ctrl+⌫" {
		t.Fatalf("windows FormatModShortcut(⌫) = %q, want Ctrl+⌫", got)
	}
	if got := FormatIndexShortcut(1); got != "Ctrl+2" {
		t.Fatalf("windows FormatIndexShortcut(1) = %q, want Ctrl+2", got)
	}
	if got := FormatDisplayShortcut("Alt+Space"); got != "Alt+Space" {
		t.Fatalf("windows FormatDisplayShortcut(Alt+Space) = %q, want Alt+Space", got)
	}
	if got := FormatDisplayShortcut("CmdOrCtrl+Shift+Space"); got != "Ctrl+Shift+Space" {
		t.Fatalf("windows FormatDisplayShortcut(CmdOrCtrl+Shift+Space) = %q, want Ctrl+Shift+Space", got)
	}
	if got := RevealInFolderLabel(); got != "在资源管理器中显示" {
		t.Fatalf("windows RevealInFolderLabel() = %q", got)
	}
	if w := KeycapMinWidth(); w < 50 {
		t.Fatalf("windows KeycapMinWidth() = %v, want >= 50", w)
	}

	// Nested Linux override
	restoreLinux := SetPlatformOverride("linux")
	if got := CurrentPlatform(); got != "linux" {
		t.Fatalf("CurrentPlatform() = %q, want linux", got)
	}
	if got := RevealInFolderLabel(); got != "在文件管理器中显示" {
		t.Fatalf("linux RevealInFolderLabel() = %q", got)
	}
	if got := FormatIndexShortcut(8); got != "Ctrl+9" {
		t.Fatalf("linux FormatIndexShortcut(8) = %q, want Ctrl+9", got)
	}
	restoreLinux()
	if got := CurrentPlatform(); got != "windows" {
		t.Fatalf("after restoreLinux, CurrentPlatform() = %q, want windows", got)
	}
	restoreWin()
	if got := CurrentPlatform(); got != "darwin" {
		t.Fatalf("after restoreWin, CurrentPlatform() = %q, want darwin", got)
	}

	// Thread-safety under concurrent reads and overrides.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if id%2 == 0 {
					r := SetPlatformOverride("windows")
					_ = FormatModShortcut("K")
					_ = FormatIndexShortcut(2)
					r()
				} else {
					_ = CurrentPlatform()
					_ = FormatDisplayShortcut("CmdOrCtrl+Shift+Space")
					_ = RevealInFolderLabel()
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestThemesAndZeroRelayoutPrimitives(t *testing.T) {
	light := MyBoxLightTheme()
	dark := MyBoxDarkTheme()

	if light.Dark || light.Radius != 8 || light.FontSize != 13 {
		t.Fatalf("unexpected light theme metrics: Dark=%v Radius=%v FontSize=%v", light.Dark, light.Radius, light.FontSize)
	}
	if !dark.Dark || dark.Radius != 8 || dark.FontSize != 13 {
		t.Fatalf("unexpected dark theme metrics: Dark=%v Radius=%v FontSize=%v", dark.Dark, dark.Radius, dark.FontSize)
	}

	pureWhite := s.Hex("#FFFFFF")
	if light.Accent != s.Hex("#2563EB") || light.AccentText != pureWhite {
		t.Fatalf("light theme Accent/AccentText mismatch: Accent=%v AccentText=%v", light.Accent, light.AccentText)
	}
	if dark.Accent != s.Hex("#3B7AF5") || dark.AccentText != pureWhite {
		t.Fatalf("dark theme Accent/AccentText mismatch: Accent=%v AccentText=%v", dark.Accent, dark.AccentText)
	}

	selected := ui.NewSignal(0)
	sel := ui.NewSelector(selected)

	tester := ui.NewTester(func() {
		ui.Themed(dark).Style(s.Width(s.Fill), s.Height(s.Fill), s.Padding(12), s.Gap(4)).Children(func() {
			SectionHeader("推荐结果", "共 4 项")
			for i := 0; i < 4; i++ {
				rowIdx := i
				ui.Row().Style(ReactiveFlatRowStyle(sel, rowIdx)).Children(func() {
					DustyDot()
					ui.Text("条目").Style(s.Grow(1))
					PillBadge("状态", "receipt")
					ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
				})
			}
			Hairline()
			KeycapBadge(FormatModShortcut("K"))
			EmptyStateBox("暂无其它内容", "输入关键词开始检索")
		})
	}, 680, 460)
	defer tester.Close()

	if untracked := tester.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads during view build: %v", untracked)
	}

	before := tester.Stats()

	// Simulate ↑/↓ row selection transitions: must incur 0 DOM creations, 0 text reshapes, and 0 layout passes.
	for _, nextIdx := range []int{1, 2, 3, 0} {
		selected.Set(nextIdx)
		tester.Frame()
	}

	after := tester.Stats()
	if deltaMade := after.Made - before.Made; deltaMade != 0 {
		t.Fatalf("selection move recreated %d DOM nodes, want 0", deltaMade)
	}
	if deltaShaped := after.Shaped - before.Shaped; deltaShaped != 0 {
		t.Fatalf("selection move reshaped %d text layouts, want 0", deltaShaped)
	}
	if deltaMeasured := after.Measured - before.Measured; deltaMeasured != 0 {
		t.Fatalf("selection move re-measured %d nodes, want 0", deltaMeasured)
	}
	if deltaArranged := after.Arranged - before.Arranged; deltaArranged != 0 {
		t.Fatalf("selection move re-arranged %d containers, want 0", deltaArranged)
	}
}

func TestSlashCommandsAndChineseIMEDunhaoGuard(t *testing.T) {
	// Bare slash, full-width slash, and freshly typed Chinese dunhao open all 8 commands.
	for _, bare := range []string{"/", "／", "、", "  /"} {
		items, active := MatchSlashCommands(bare)
		if !active || len(items) != 8 {
			t.Fatalf("MatchSlashCommands(%q) = (len=%d, active=%v), want (8, true)", bare, len(items), active)
		}
	}

	// Verify all 8 built-in commands via slash and Chinese IME dunhao prefixes.
	validCases := []struct {
		input  string
		wantID string
		wantTb string
	}{
		{"/yy", "apps", TabApps},
		{"/apps", "apps", TabApps},
		{"/home", "apps", TabApps},
		{"/wj", "files", TabFiles},
		{"、wj", "files", TabFiles},
		{"／files", "files", TabFiles},
		{"/gd", "vault", TabVault},
		{"、归档", "vault", TabVault},
		{"/db", "todo", TabTodo},
		{"、待办", "todo", TabTodo},
		{"/sc", "favorites", TabFavorites},
		{"、fav", "favorites", TabFavorites},
		{"/cj", "plugins", TabPlugins},
		{"、插件", "plugins", TabPlugins},
		{"/gx", "update", TabSettings},
		{"、更新", "update", TabSettings},
		{"/sz", "settings", TabSettings},
		{"、设置", "settings", TabSettings},
	}

	for _, tc := range validCases {
		items, active := MatchSlashCommands(tc.input)
		if !active || len(items) == 0 {
			t.Fatalf("MatchSlashCommands(%q) = (len=%d, active=%v), want active match", tc.input, len(items), active)
		}
		if items[0].ID != tc.wantID || items[0].Tab != tc.wantTb {
			t.Fatalf("MatchSlashCommands(%q)[0] = (ID=%q, Tab=%q), want (ID=%q, Tab=%q)",
				tc.input, items[0].ID, items[0].Tab, tc.wantID, tc.wantTb)
		}
	}

	// Mid-sentence dunhao, unmatched leading dunhao Chinese sentences, and Unix file paths must NOT lock slash mode.
	nonSlashInputs := []string{
		"",
		"   ",
		"苹果、香蕉",
		"牛奶、面包、鸡蛋",
		"、香蕉",
		"、随便写句话",
		"、今天下午三点开会",
		"、 随便写句话",
		"/Users/a/b.txt",
		"/Users/foo/Documents/报价单_v1.0.pdf",
		"/etc/hosts",
		"／Users／foo／bar.txt",
	}
	for _, in := range nonSlashInputs {
		items, active := MatchSlashCommands(in)
		if active || len(items) != 0 {
			t.Fatalf("MatchSlashCommands(%q) = (len=%d, active=%v), want (0, false)", in, len(items), active)
		}
	}
}

func TestAtIndexPluginAndProjectMatching(t *testing.T) {
	idx := NewAtIndex()

	pluginList := []plugins.PluginInfo{
		{
			Enabled: true,
			Manifest: plugins.PluginManifest{
				ID:   "bili-music",
				Name: "B站音乐",
				Features: []plugins.PluginFeature{
					{Code: "search", Explain: "搜索并后台播放 B 站音乐", Cmds: []string{"bz", "bili", "音乐"}},
				},
			},
		},
		{
			Enabled: true,
			Manifest: plugins.PluginManifest{
				ID:   "quick-notes",
				Name: "随手便签",
				Features: []plugins.PluginFeature{
					{Code: "note", Explain: "轻量文本速记本", Cmds: []string{"bq", "notes", "便签"}},
				},
			},
		},
		{
			Enabled: false,
			Manifest: plugins.PluginManifest{
				ID:   "disabled-plugin",
				Name: "已停用插件",
				Features: []plugins.PluginFeature{
					{Code: "off", Explain: "不应出现", Cmds: []string{"off"}},
				},
			},
		},
	}

	projects := make([]vault.VaultProject, 0, 25)
	projects = append(projects, vault.VaultProject{
		ID:         "vp_official",
		Department: "市场部",
		Project:    "官网",
		DirPath:    "/tmp/vault/市场部/官网",
	})
	for i := 0; i < 24; i++ {
		projects = append(projects, vault.VaultProject{
			ID:         "vp_extra",
			Department: "研发部",
			Project:    "项目组",
			DirPath:    "/tmp/vault/研发部/项目组",
		})
	}

	idx.Rebuild(pluginList, projects)

	// 1. "@bz 晴天" splits command query and argument payload accurately.
	targets, payload, active := idx.Match("@bz 晴天")
	if !active || payload != "晴天" || len(targets) == 0 {
		t.Fatalf("Match(@bz 晴天) = (len=%d, payload=%q, active=%v)", len(targets), payload, active)
	}
	if targets[0].Kind != AtKindPlugin || targets[0].ID != "bili-music" || targets[0].FeatureCode != "search" {
		t.Fatalf("unexpected top @bz target: %+v", targets[0])
	}

	// 2. Full-width "＠官网" and macOS IME U+2006 pinyin composition "@guan\u2006wang 首页改版".
	targets, payload, active = idx.Match("＠官网")
	if !active || payload != "" || len(targets) == 0 || targets[0].ID != "vp_official" {
		t.Fatalf("Match(＠官网) failed: len=%d payload=%q top=%+v", len(targets), payload, targets)
	}

	targets, payload, active = idx.Match("@guan\u2006wang 首页改版")
	if !active || payload != "首页改版" || len(targets) == 0 || targets[0].ID != "vp_official" {
		t.Fatalf("Match(@guan\\u2006wang 首页改版) failed: len=%d payload=%q top=%+v", len(targets), payload, targets)
	}

	// 3. Bare "@" caps results to 20 items and excludes disabled plugins.
	allTargets, _, active := idx.Match("@")
	if !active || len(allTargets) != 20 {
		t.Fatalf("Match(@) len = %d, active = %v, want 20, true", len(allTargets), active)
	}
	for _, tg := range allTargets {
		if tg.ID == "disabled-plugin" {
			t.Fatalf("disabled plugin leaked into AtIndex results")
		}
	}

	// 4. Mid-string '@' (email address) does not activate '@' menu.
	if _, _, active := idx.Match("dev@example.com"); active {
		t.Fatalf("email address should not activate @ index")
	}
}

func TestBackspaceGuardTwoStageAndAutoDisarm(t *testing.T) {
	chips := []ContextChip{
		{ID: "c1", Kind: ChipKindFile, Label: "合同.pdf"},
		{ID: "c2", Kind: ChipKindURL, Label: "xiaohongshu.com"},
	}
	var guard BackspaceGuard

	// Non-empty text: Backspace edits text normally and never arms or deletes chips.
	remChips, removed, consumed := guard.HandleBackspace("备注", chips)
	if consumed || removed != nil || len(remChips) != 2 || guard.ArmedChipID != "" {
		t.Fatalf("unexpected non-empty backspace state: consumed=%v removed=%v armed=%q", consumed, removed, guard.ArmedChipID)
	}

	// 1st Backspace on empty text arms trailing chip "c2".
	remChips, removed, consumed = guard.HandleBackspace("", chips)
	if !consumed || removed != nil || len(remChips) != 2 || !guard.IsArmed("c2") {
		t.Fatalf("1st backspace should arm c2 without deleting: consumed=%v removed=%v armed=%q", consumed, removed, guard.ArmedChipID)
	}

	// Typing any character immediately disarms without deleting.
	guard.OnTextChange("新")
	if guard.IsArmed("c2") || guard.ArmedChipID != "" {
		t.Fatalf("typing should disarm guard immediately, got %q", guard.ArmedChipID)
	}

	// Next Backspace after text becomes empty again must re-arm first, NOT delete!
	remChips, removed, consumed = guard.HandleBackspace("", chips)
	if !consumed || removed != nil || len(remChips) != 2 || !guard.IsArmed("c2") {
		t.Fatalf("backspace after disarm must re-arm first")
	}

	// Cursor move and Escape also disarm safely.
	guard.OnCursorMove()
	if guard.ArmedChipID != "" {
		t.Fatalf("cursor move must disarm")
	}
	_, _, _ = guard.HandleBackspace("", chips)
	guard.OnEscape()
	if guard.ArmedChipID != "" {
		t.Fatalf("Escape must disarm")
	}

	// Two consecutive Backspaces on empty text delete "c2" and clear ArmedChipID.
	chips, removed, consumed = guard.HandleBackspace("", chips)
	if !consumed || removed != nil || !guard.IsArmed("c2") {
		t.Fatalf("expected arm on 1st consecutive press")
	}
	chips, removed, consumed = guard.HandleBackspace("", chips)
	if !consumed || removed == nil || removed.ID != "c2" || len(chips) != 1 || guard.ArmedChipID != "" {
		t.Fatalf("expected c2 deletion on 2nd consecutive press: len=%d removed=%+v armed=%q", len(chips), removed, guard.ArmedChipID)
	}
}

func TestParsePastedContentPriorityAndZeroCopyIntents(t *testing.T) {
	bigImage := make([]byte, 2*1024*1024) // 2 MiB simulated PNG buffer
	bigImage[0] = 0x89
	bigImage[len(bigImage)-1] = 0x42

	// 0. forcePlainText (⌘⇧V / Ctrl+Shift+V) bypasses chip extraction completely.
	chips, rem := ParsePastedContent("https://example.com/doc", []string{"/tmp/a.pdf"}, bigImage, true)
	if len(chips) != 0 || rem != "https://example.com/doc" {
		t.Fatalf("forcePlainText failed: chips=%d rem=%q", len(chips), rem)
	}

	// 1. Priority 1: Local files win over incidental filename text and icon bitmap.
	chips, rem = ParsePastedContent("方案.pdf", []string{"/Users/demo/方案_v1.2.pdf"}, bigImage, false)
	if len(chips) != 1 || chips[0].Kind != ChipKindFile || chips[0].Label != "方案_v1.2.pdf" || rem != "" {
		t.Fatalf("file priority failed: chips=%+v rem=%q", chips, rem)
	}

	// 2. Priority 2a: Chinese share command wins over incidental bitmap and strips boilerplate.
	xhsCopy := "48 【桌面效率工具整理】 https://www.xiaohongshu.com/explore/66aabbcc?xsec_token=abc 复制后打开【小红书】查看笔记！"
	chips, rem = ParsePastedContent(xhsCopy, nil, bigImage, false)
	if len(chips) != 1 || chips[0].Kind != ChipKindURL || chips[0].Platform != netutil.PlatformXiaohongshu || rem != "" {
		t.Fatalf("share copy detection failed: chips=%+v rem=%q", chips, rem)
	}
	if chips[0].Label != "桌面效率工具整理" || !utf8.ValidString(chips[0].Label) {
		t.Fatalf("unexpected share copy label: %q", chips[0].Label)
	}

	// 3. Priority 2b: Valid UTF-8 percent-encoded URL extracts clean decoded filename + keeps note text.
	chips, rem = ParsePastedContent("请审阅 https://example.com/files/%E8%AE%BE%E8%AE%A1%E7%A8%BF.pdf 谢谢", nil, nil, false)
	if len(chips) != 1 || chips[0].Kind != ChipKindURL || rem != "请审阅 谢谢" {
		t.Fatalf("URL extraction failed: chips=%+v rem=%q", chips, rem)
	}
	if !utf8.ValidString(chips[0].Label) || chips[0].Label != "example.com/…/设计稿.pdf" {
		t.Fatalf("unexpected decoded URL label: %q", chips[0].Label)
	}

	// 4. Malformed %ff URL and invalid UTF-8 bytes never produce non-UTF-8 garbage.
	badInput := "测试\xff\xfe https://example.com/bad%ff%fe 文本"
	chips, rem = ParsePastedContent(badInput, nil, nil, false)
	if !utf8.ValidString(rem) {
		t.Fatalf("remainText contains invalid UTF-8: %q", rem)
	}
	for _, c := range chips {
		if !utf8.ValidString(c.Label) || !utf8.ValidString(c.Subtitle) || !utf8.ValidString(c.URL) {
			t.Fatalf("chip contains invalid UTF-8: %+v", c)
		}
	}
	// Even direct helper call with raw invalid percent escape must output 100% valid UTF-8.
	directLbl := cleanURLDisplayLabel("https://example.com/path/%ff%fe%fa", "")
	if !utf8.ValidString(directLbl) {
		t.Fatalf("cleanURLDisplayLabel produced invalid UTF-8: %q", directLbl)
	}

	// 5. Priority 2c: Ordinary non-empty text with incidental rich-text bitmap stays plain text (not hijacked as screenshot).
	chips, rem = ParsePastedContent("普通会议记录文本", nil, bigImage, false)
	if len(chips) != 0 || rem != "普通会议记录文本" {
		t.Fatalf("ordinary text with bitmap should remain plain text: chips=%d rem=%q", len(chips), rem)
	}

	// 6. Priority 3: Pure screenshot (empty text + empty files) shares ImageBytes with 0 deep copy!
	imgChips, rem := ParsePastedContent("   ", nil, bigImage, false)
	if len(imgChips) != 1 || imgChips[0].Kind != ChipKindImage || rem != "" {
		t.Fatalf("pure screenshot failed: chips=%+v rem=%q", imgChips, rem)
	}
	if &imgChips[0].ImageBytes[0] != &bigImage[0] {
		t.Fatalf("ParsePastedContent deep-copied ImageBytes instead of sharing backing array")
	}

	imgIntents := BuildSmartIntents(imgChips, "修复登录按钮对齐", nil, nil)
	if len(imgIntents) != 1 || imgIntents[0].Kind != IntentTodoWithImage {
		t.Fatalf("unexpected image smart intents: %+v", imgIntents)
	}
	if &imgIntents[0].Chips[0].ImageBytes[0] != &bigImage[0] {
		t.Fatalf("BuildSmartIntents deep-copied multi-MB ImageBytes!")
	}

	// 7. File smart intents with projects vs without projects, and URL smart intents.
	fileChips := []ContextChip{{ID: "f1", Kind: ChipKindFile, Label: "预算表.xlsx", FilePath: "/tmp/预算表.xlsx"}}
	intentsNoProj := BuildSmartIntents(fileChips, "", nil, nil)
	if len(intentsNoProj) != 2 || intentsNoProj[0].Kind != IntentTodoWithFiles || intentsNoProj[1].Kind != IntentArchiveNewProject {
		t.Fatalf("unexpected file intents without projects: %+v", intentsNoProj)
	}

	projs := []vault.VaultProject{{ID: "vp1", Department: "财务部", Project: "年度预算"}}
	intentsWithProj := BuildSmartIntents(fileChips, "初稿", projs, func(projID, srcPath string) string {
		return "1.3"
	})
	if len(intentsWithProj) != 3 ||
		intentsWithProj[0].Kind != IntentArchiveCopy ||
		intentsWithProj[0].SuggestedVersion != "1.3" ||
		intentsWithProj[1].Kind != IntentArchiveMove ||
		!intentsWithProj[1].MoveSource ||
		intentsWithProj[2].Kind != IntentTodoWithFiles {
		t.Fatalf("unexpected file intents with projects: %+v", intentsWithProj)
	}

	urlChips := []ContextChip{{ID: "u1", Kind: ChipKindURL, Label: "好文", URL: "https://zhuanlan.zhihu.com/p/123", Platform: netutil.PlatformZhihu}}
	urlIntents := BuildSmartIntents(urlChips, "", nil, nil)
	if len(urlIntents) != 2 || urlIntents[0].Kind != IntentFavoriteSave || urlIntents[1].Kind != IntentTodoWithURL {
		t.Fatalf("unexpected URL intents: %+v", urlIntents)
	}
}

func TestActionIndexAndConfirmGuardTargetBinding(t *testing.T) {
	actions := NewActionIndex([]ActionItem{
		{ID: "open", Title: "打开文件", Subtitle: "使用系统默认程序打开", Shortcut: "↵"},
		{ID: "reveal", Title: "在访达中显示", Subtitle: "定位文件所在目录"},
		{ID: "uninstall", Title: "卸载插件", Subtitle: "移除已安装的第三方扩展", Danger: true, ConfirmTitle: "再次按下确认卸载"},
	})

	// Pinyin initials "xzcj" -> "卸载插件"
	res := actions.Filter("xzcj")
	if len(res) == 0 || res[0].ID != "uninstall" {
		t.Fatalf("ActionIndex.Filter(xzcj) = %+v, want uninstall first", res)
	}

	var guard ConfirmGuard
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. First press on plugin-A arms lock.
	confirmed, waitMore := guard.TryExecute("plugin-A", "uninstall", t0)
	if confirmed || !waitMore || !guard.IsArmedFor("plugin-A", "uninstall", t0) {
		t.Fatalf("expected 1st press on plugin-A to arm: confirmed=%v waitMore=%v", confirmed, waitMore)
	}

	// 2. Accidental double-tap within < 300ms (120ms & 299ms) must NOT confirm prematurely.
	if c, w := guard.TryExecute("plugin-A", "uninstall", t0.Add(120*time.Millisecond)); c || !w {
		t.Fatalf("120ms bounce should not confirm: c=%v w=%v", c, w)
	}
	if c, w := guard.TryExecute("plugin-A", "uninstall", t0.Add(299*time.Millisecond)); c || !w {
		t.Fatalf("299ms bounce should not confirm: c=%v w=%v", c, w)
	}

	// 3. CRITICAL: User moves cursor to plugin-B at 500ms and presses uninstall -> MUST NOT delete plugin-B!
	confirmedB, waitMoreB := guard.TryExecute("plugin-B", "uninstall", t0.Add(500*time.Millisecond))
	if confirmedB || !waitMoreB {
		t.Fatalf("switching from plugin-A to plugin-B must reset confirmation and never execute immediately!")
	}
	if guard.IsArmedFor("plugin-A", "uninstall", t0.Add(500*time.Millisecond)) {
		t.Fatalf("plugin-A must no longer be armed after switching to plugin-B")
	}
	if !guard.IsArmedFor("plugin-B", "uninstall", t0.Add(500*time.Millisecond)) {
		t.Fatalf("plugin-B should now be armed on its 1st press")
	}

	// 4. Switching action ID on the same target ("uninstall" -> "clear-cache") also resets confirmation.
	t1 := t0.Add(500 * time.Millisecond)
	if c, w := guard.TryExecute("plugin-B", "clear-cache", t1.Add(600*time.Millisecond)); c || !w {
		t.Fatalf("switching actionID must not confirm immediately")
	}

	// 5. Confirming same (plugin-B, clear-cache) after >= 300ms and <= 4s succeeds and resets lock.
	t2 := t1.Add(600 * time.Millisecond)
	if c, w := guard.TryExecute("plugin-B", "clear-cache", t2.Add(350*time.Millisecond)); !c || w {
		t.Fatalf("expected confirmation at 350ms for identical (target, action): c=%v w=%v", c, w)
	}
	if guard.IsArmedFor("plugin-B", "clear-cache", t2.Add(360*time.Millisecond)) {
		t.Fatalf("guard must disarm after successful confirmation")
	}

	// 6. Expiration > 4s requires fresh confirmation.
	t3 := t0.Add(10 * time.Second)
	_, _ = guard.TryExecute("plugin-B", "uninstall", t3)
	if c, w := guard.TryExecute("plugin-B", "uninstall", t3.Add(4001*time.Millisecond)); c || !w {
		t.Fatalf("lock older than 4s must expire and re-arm instead of executing")
	}

	// 7. Reset() on panel close immediately clears armed state.
	guard.Reset()
	if guard.IsArmedFor("plugin-B", "uninstall", t3.Add(4100*time.Millisecond)) {
		t.Fatalf("Reset() must clear armed state")
	}
}

func TestStatusIslandArbitrationSpinDelayPauseYieldAndNaN(t *testing.T) {
	now := time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC)

	// 1. 200ms indexing Spin-Delay prevents 5ms micro-scan bottom-bar flicker.
	microScan := ArbitrateIsland(IslandInput{
		Indexing:      true,
		IndexingSince: now.Add(-5 * time.Millisecond),
		IndexedCount:  120,
		Now:           now,
	})
	if microScan.Primary != nil || microScan.Secondary != nil || microScan.ExtraCount != 0 {
		t.Fatalf("5ms indexing scan should be suppressed by 200ms spin-delay, got %+v", microScan)
	}

	steadyScan := ArbitrateIsland(IslandInput{
		Indexing:      true,
		IndexingSince: now.Add(-200 * time.Millisecond),
		IndexedCount:  1200,
		Now:           now,
	})
	if steadyScan.Primary == nil || steadyScan.Primary.Kind != IslandKindIndex {
		t.Fatalf("200ms indexing scan should display, got %+v", steadyScan)
	}

	// 2. Music playing vs paused <= 10s vs paused > 10s auto-yield.
	track := []plugins.MusicTrack{{Title: "晴天 - 周杰伦"}}
	paused5s := ArbitrateIsland(IslandInput{
		Music:         plugins.MusicState{Queue: track, Index: 0, Playing: false, PositionSec: math.NaN(), DurationSec: math.Inf(1)},
		MusicPausedAt: now.Add(-5 * time.Second),
		Now:           now,
	})
	if paused5s.Primary == nil || paused5s.Primary.Kind != IslandKindMusic {
		t.Fatalf("music paused for 5s should still display, got %+v", paused5s)
	}

	paused11s := ArbitrateIsland(IslandInput{
		Music:         plugins.MusicState{Queue: track, Index: 0, Playing: false},
		MusicPausedAt: now.Add(-11 * time.Second),
		Now:           now,
	})
	if paused11s.Primary != nil {
		t.Fatalf("music paused > 10s must automatically yield, got %+v", paused11s.Primary)
	}

	// 3. NaN / +Inf / -Inf / negative progress immunity.
	for _, weirdPct := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -35.8, 9999.9} {
		out := ArbitrateIsland(IslandInput{
			UpdateState: updater.State{
				Phase:           updater.PhaseDownloading,
				ProgressPercent: weirdPct,
				DownloadedBytes: -10,
				TotalBytes:      0,
			},
			Now: now,
		})
		if out.Primary == nil || out.Primary.Kind != IslandKindUpdate || !utf8.ValidString(out.Primary.Text) {
			t.Fatalf("update progress failed for %v: %+v", weirdPct, out)
		}
	}

	// 4. Concurrent 5-source priority arbitration on wide vs 390px narrow screen.
	concurrentIn := IslandInput{
		ErrorText:     "网络连接超时，请检查代理配置后重试",
		ReceiptText:   "已复制归档至 财务部/年度预算_v1.3",
		ReceiptUntil:  now.Add(1500 * time.Millisecond),
		UpdateState:   updater.State{Phase: updater.PhaseDownloading, ProgressPercent: 64.2},
		Indexing:      true,
		IndexingSince: now.Add(-500 * time.Millisecond),
		Music:         plugins.MusicState{Queue: track, Index: 0, Playing: true},
		Now:           now,
		Narrow:        false,
	}

	wideOut := ArbitrateIsland(concurrentIn)
	if wideOut.Primary == nil || wideOut.Primary.Kind != IslandKindError {
		t.Fatalf("wide Primary should be error, got %+v", wideOut.Primary)
	}
	if wideOut.Secondary == nil || wideOut.Secondary.Kind != IslandKindReceipt {
		t.Fatalf("wide Secondary should be receipt, got %+v", wideOut.Secondary)
	}
	if wideOut.ExtraCount != 3 {
		t.Fatalf("wide ExtraCount = %d, want 3", wideOut.ExtraCount)
	}

	narrowIn := concurrentIn
	narrowIn.Narrow = true
	narrowOut := ArbitrateIsland(narrowIn)
	if narrowOut.Primary == nil || narrowOut.Primary.Kind != IslandKindError {
		t.Fatalf("narrow Primary should be error, got %+v", narrowOut.Primary)
	}
	if narrowOut.Secondary != nil {
		t.Fatalf("390px narrow island must converge to 1 Primary (Secondary == nil), got %+v", narrowOut.Secondary)
	}
	if narrowOut.ExtraCount != 4 {
		t.Fatalf("narrow ExtraCount = %d, want 4", narrowOut.ExtraCount)
	}
	if rc := utf8.RuneCountInString(narrowOut.Primary.Text); rc > narrowSlotMaxRunes+1 {
		t.Fatalf("narrow Primary.Text too long (%d runes): %q", rc, narrowOut.Primary.Text)
	}

	// 5. Verify zero heap allocations on hot steady-state arbitration path.
	hotIn := IslandInput{
		ErrorText:     "插件执行超时",
		ReceiptText:   "已归档",
		ReceiptUntil:  now.Add(time.Second),
		UpdateState:   updater.State{Phase: updater.PhaseDownloading, ProgressPercent: 42},
		Indexing:      true,
		IndexingSince: now.Add(-time.Second),
		Now:           now,
	}
	islandAllocs := testing.AllocsPerRun(200, func() {
		out := ArbitrateIsland(hotIn)
		if out.Primary == nil || out.Secondary == nil || out.ExtraCount != 2 {
			t.Fatal("unexpected hot output")
		}
	})
	if islandAllocs != 0 {
		t.Fatalf("ArbitrateIsland allocated %.2f times on hot path, want 0", islandAllocs)
	}
}

func FuzzParseSuperInput(f *testing.F) {
	seeds := []struct {
		text  string
		file1 string
		img   []byte
		flags uint8
		fbits uint64
	}{
		{"、wj", "", nil, 0, 0},
		{"苹果、香蕉", "", nil, 0, 0},
		{"、随便写句话", "", nil, 0, 0},
		{"/Users/a/b.txt", "", nil, 0, 0},
		{"@bz 晴天", "", nil, 0, 0},
		{"＠官网 预算", "", nil, 0, 0},
		{"48 【好物分享】 https://www.xiaohongshu.com/explore/123abc 复制后打开【小红书】", "", nil, 0, 0},
		{"看看 https://example.com/%ff%fe/test%E6%96%87%E4%BB%B6.pdf", "", nil, 0, 0},
		{"\xff\xfe\x00/wj\r\n", "/tmp/\xfftest.pdf", []byte{0x89, 0x50, 0x4e, 0x47}, 1, math.Float64bits(math.NaN())},
		{"", "", []byte{1, 2, 3, 4}, 2, math.Float64bits(math.Inf(1))},
		{"", "/Users/demo/文档_v2.0.docx", []byte{9, 9}, 4, math.Float64bits(math.Inf(-1))},
	}
	for _, sd := range seeds {
		f.Add(sd.text, sd.file1, sd.img, sd.flags, sd.fbits)
	}

	atIdx := NewAtIndex()
	atIdx.Rebuild(
		[]plugins.PluginInfo{
			{
				Enabled: true,
				Manifest: plugins.PluginManifest{
					ID:   "bili-music",
					Name: "B站音乐",
					Features: []plugins.PluginFeature{
						{Code: "search", Explain: "音乐播放", Cmds: []string{"bz", "音乐"}},
					},
				},
			},
		},
		[]vault.VaultProject{
			{ID: "vp1", Department: "市场部", Project: "官网", DirPath: "/tmp/官网"},
		},
	)
	actIdx := NewActionIndex([]ActionItem{
		{ID: "a1", Title: "卸载插件", Subtitle: "危险操作", Danger: true},
		{ID: "a2", Title: "在访达中显示", Subtitle: "定位目录"},
	})
	projects := []vault.VaultProject{{ID: "vp1", Department: "研发部", Project: "核心引擎"}}

	f.Fuzz(func(t *testing.T, text string, file1 string, img []byte, flags uint8, fbits uint64) {
		// 1. Slash command detection & Chinese IME dunhao guard
		slashItems, slashActive := MatchSlashCommands(text)
		for _, it := range slashItems {
			if !utf8.ValidString(it.Title) || !utf8.ValidString(it.Primary) {
				t.Fatalf("invalid UTF-8 in SlashCommand: %+v", it)
			}
		}
		_ = slashActive

		// 2. @ plugin & project matching
		targets, argPayload, atActive := atIdx.Match(text)
		if !utf8.ValidString(argPayload) {
			t.Fatalf("argPayload invalid UTF-8: %q", argPayload)
		}
		if len(targets) > maxAtTargets {
			t.Fatalf("AtIndex returned %d targets > %d", len(targets), maxAtTargets)
		}
		_ = atActive

		// 3. Multi-format paste parser & zero-copy smart intents
		var files []string
		if file1 != "" && (flags&1) != 0 {
			files = []string{file1}
		}
		forcePlain := (flags & 2) != 0
		chips, rem := ParsePastedContent(text, files, img, forcePlain)
		if !utf8.ValidString(rem) {
			t.Fatalf("ParsePastedContent remainText is invalid UTF-8: %q", rem)
		}
		for _, c := range chips {
			if !utf8.ValidString(c.Label) || !utf8.ValidString(c.Subtitle) || !utf8.ValidString(c.URL) || !utf8.ValidString(c.FilePath) {
				t.Fatalf("ContextChip has invalid UTF-8 field: %+v", c)
			}
		}

		var useProjs []vault.VaultProject
		if (flags & 4) != 0 {
			useProjs = projects
		}
		intents := BuildSmartIntents(chips, text, useProjs, nil)
		for _, in := range intents {
			if !utf8.ValidString(in.Title) || !utf8.ValidString(in.Subtitle) || !utf8.ValidString(in.Badge) {
				t.Fatalf("SmartIntent has invalid UTF-8: %+v", in)
			}
		}

		// 4. Two-stage Backspace guard
		var bg BackspaceGuard
		after1, _, _ := bg.HandleBackspace(rem, chips)
		if (flags & 8) != 0 {
			bg.OnTextChange(text)
		}
		_, _, _ = bg.HandleBackspace(rem, after1)

		// 5. Action filtering & target-bound ConfirmGuard
		_ = actIdx.Filter(text)
		var cg ConfirmGuard
		baseNow := time.Unix(1700000000, 0)
		_, _ = cg.TryExecute(text, file1, baseNow)
		deltaMs := int64(binary.LittleEndian.Uint16([]byte{flags, byte(fbits)}))
		confirmed, _ := cg.TryExecute(file1, text, baseNow.Add(time.Duration(deltaMs)*time.Millisecond))
		if confirmed && (text != file1 || deltaMs < 300 || deltaMs > 4000) {
			t.Fatalf("ConfirmGuard confirmed illegally: text=%q file1=%q deltaMs=%d", text, file1, deltaMs)
		}

		// 6. Status island arbitration with arbitrary float64 bits (including NaN / +/-Inf)
		weirdFloat := math.Float64frombits(fbits)
		narrow := (flags & 16) != 0
		islandOut := ArbitrateIsland(IslandInput{
			ErrorText:     text,
			ReceiptText:   file1,
			ReceiptUntil:  baseNow.Add(time.Second),
			UpdateState:   updater.State{Phase: updater.PhaseDownloading, ProgressPercent: weirdFloat, LatestVersion: text},
			Indexing:      (flags & 32) != 0,
			IndexingSince: baseNow.Add(-time.Duration(flags) * 5 * time.Millisecond),
			IndexedCount:  int(int8(flags)),
			Music: plugins.MusicState{
				Queue:       []plugins.MusicTrack{{Title: text}},
				Index:       0,
				Playing:     (flags & 64) != 0,
				PositionSec: weirdFloat,
				DurationSec: weirdFloat,
			},
			MusicPausedAt: baseNow.Add(-time.Duration(flags) * 100 * time.Millisecond),
			Now:           baseNow,
			Narrow:        narrow,
		})
		if islandOut.Primary != nil && !utf8.ValidString(islandOut.Primary.Text) {
			t.Fatalf("Primary island text invalid UTF-8: %q", islandOut.Primary.Text)
		}
		if islandOut.Secondary != nil {
			if narrow {
				t.Fatalf("narrow island must never produce Secondary slot")
			}
			if !utf8.ValidString(islandOut.Secondary.Text) {
				t.Fatalf("Secondary island text invalid UTF-8: %q", islandOut.Secondary.Text)
			}
		}
	})
}

func BenchmarkFormatIndexShortcut(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = FormatIndexShortcut(i % 10)
	}
}

func BenchmarkMatchSlashCommands(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = MatchSlashCommands("、wj")
	}
}

func BenchmarkAtIndexMatch(b *testing.B) {
	idx := NewAtIndex()
	idx.Rebuild(
		[]plugins.PluginInfo{
			{
				Enabled: true,
				Manifest: plugins.PluginManifest{
					ID:   "bili-music",
					Name: "B站音乐",
					Features: []plugins.PluginFeature{
						{Code: "search", Explain: "搜索并播放音乐", Cmds: []string{"bz", "音乐"}},
					},
				},
			},
		},
		[]vault.VaultProject{
			{ID: "vp1", Department: "市场部", Project: "官网", DirPath: "/tmp/官网"},
		},
	)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _, _ = idx.Match("@bz 晴天")
	}
}

func BenchmarkArbitrateIsland(b *testing.B) {
	now := time.Date(2026, 5, 1, 15, 0, 0, 0, time.UTC)
	in := IslandInput{
		ReceiptText:   "已归档",
		ReceiptUntil:  now.Add(time.Second),
		UpdateState:   updater.State{Phase: updater.PhaseDownloading, ProgressPercent: 68},
		Indexing:      true,
		IndexingSince: now.Add(-time.Second),
		Now:           now,
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		out := ArbitrateIsland(in)
		if out.Primary == nil {
			b.Fatal("expected primary slot")
		}
	}
}
