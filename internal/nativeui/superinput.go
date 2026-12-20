package nativeui

import (
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/pinyin"
	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/vault"
)

// Canonical module tab identifiers.
const (
	TabApps      = "apps"
	TabFiles     = "files"
	TabVault     = "vault"
	TabTodo      = "todo"
	TabFavorites = "favorites"
	TabPlugins   = "plugins"
	TabSettings  = "settings"
)

// Target kinds for @ invocation.
const (
	AtKindPlugin  = "plugin"
	AtKindProject = "project"
)

// Context chip kinds attached inline inside Super Input.
const (
	ChipKindFile  = "file"
	ChipKindImage = "image"
	ChipKindURL   = "url"
)

// Smart intent kinds for one-Enter zero-modal actions.
const (
	IntentArchiveCopy       = "archive_copy"
	IntentArchiveMove       = "archive_move"
	IntentArchiveNewProject = "archive_new_project"
	IntentTodoWithFiles     = "todo_with_files"
	IntentTodoWithImage     = "todo_with_image"
	IntentFavoriteSave      = "favorite_save"
	IntentTodoWithURL       = "todo_with_url"
)

const (
	maxAtTargets = 20
	// Minimum non-fuzzy pinyin score (strictly above fuzzyMaxScore == 750 in internal/pinyin)
	// so slash commands only match real alias/title prefixes, substrings, full pinyin, or initials.
	minSlashMatchScore = 760
)

// SlashCommand describes a built-in "/" navigation or action command.
type SlashCommand struct {
	ID            string
	Tab           string
	Title         string
	Subtitle      string
	Primary       string
	Aliases       []string
	IsUpdateCheck bool

	titleTokens   pinyin.Tokens
	keywordTokens pinyin.Tokens
	aliasTokens   []pinyin.Tokens
}

var (
	slashOnce    sync.Once
	slashCatalog []SlashCommand
)

func getSlashCatalog() []SlashCommand {
	slashOnce.Do(initSlashCatalog)
	return slashCatalog
}

func initSlashCatalog() {
	defs := []struct {
		id       string
		tab      string
		title    string
		subtitle string
		aliases  []string
		keywords string
		isUpdate bool
	}{
		{
			id:       "apps",
			tab:      TabApps,
			title:    "应用与混搜",
			subtitle: "搜索本机应用、快捷功能与跨模块内容",
			aliases:  []string{"/yy", "/apps", "/home"},
			keywords: "应用搜索 混搜 首页 启动",
		},
		{
			id:       "files",
			tab:      TabFiles,
			title:    "文件搜索",
			subtitle: "按文件名、拼音缩写或扩展名秒搜本地文件",
			aliases:  []string{"/wj", "/files", "/find"},
			keywords: "本地文件 查找文档 文件夹",
		},
		{
			id:       "vault",
			tab:      TabVault,
			title:    "部门项目归档",
			subtitle: "扁平多版本文件归档与历史版本切换",
			aliases:  []string{"/gd", "/vault", "/archive"},
			keywords: "项目归档 部门归档 版本管理",
		},
		{
			id:       "todo",
			tab:      TabTodo,
			title:    "极简待办",
			subtitle: "管理待办事项、截图备忘与挂载附件",
			aliases:  []string{"/db", "/todo"},
			keywords: "待办事项 任务 清单",
		},
		{
			id:       "favorites",
			tab:      TabFavorites,
			title:    "三端收藏箱",
			subtitle: "集中收纳抖音、知乎、小红书与网页链接",
			aliases:  []string{"/sc", "/fav", "/favorites"},
			keywords: "收藏夹 网页收藏 分享链接",
		},
		{
			id:       "plugins",
			tab:      TabPlugins,
			title:    "插件中心",
			subtitle: "管理内置与已安装插件、开启或卸载扩展",
			aliases:  []string{"/cj", "/plugins"},
			keywords: "扩展中心 插件管理",
		},
		{
			id:       "update",
			tab:      TabSettings,
			title:    "检查软件更新",
			subtitle: "立即检查新版本或查看当前版本状态",
			aliases:  []string{"/gx", "/update"},
			keywords: "检查更新 软件升级 版本更新",
			isUpdate: true,
		},
		{
			id:       "settings",
			tab:      TabSettings,
			title:    "偏好设置",
			subtitle: "配置全局快捷键、索引目录、外观主题与开机自启",
			aliases:  []string{"/sz", "/settings"},
			keywords: "系统设置 选项 配置",
		},
	}

	built := make([]SlashCommand, len(defs))
	for i, d := range defs {
		aliasToks := make([]pinyin.Tokens, 0, len(d.aliases))
		for _, a := range d.aliases {
			bare := strings.TrimPrefix(a, "/")
			aliasToks = append(aliasToks, pinyin.Build(bare))
		}
		built[i] = SlashCommand{
			ID:            d.id,
			Tab:           d.tab,
			Title:         d.title,
			Subtitle:      d.subtitle,
			Primary:       d.aliases[0],
			Aliases:       d.aliases,
			IsUpdateCheck: d.isUpdate,
			titleTokens:   pinyin.Build(d.title),
			keywordTokens: pinyin.Build(d.keywords),
			aliasTokens:   aliasToks,
		}
	}
	slashCatalog = built
}

// SlashCommands returns a copy of all built-in slash commands.
func SlashCommands() []SlashCommand {
	src := getSlashCatalog()
	out := make([]SlashCommand, len(src))
	copy(out, src)
	return out
}

// MatchSlashCommands detects and filters "/" commands while preventing Chinese IME "、"
// sentence punctuation false triggers and Unix file path ("/Users/...") deadlocks.
func MatchSlashCommands(rawInput string) (items []SlashCommand, active bool) {
	if rawInput == "" {
		return nil, false
	}
	safe := sanitizeValidUTF8(rawInput)
	trimmedLead := strings.TrimLeftFunc(safe, unicode.IsSpace)
	if trimmedLead == "" {
		return nil, false
	}

	firstRune, firstWidth := utf8.DecodeRuneInString(trimmedLead)
	if firstRune != '/' && firstRune != '／' && firstRune != '、' {
		return nil, false
	}

	rest := trimmedLead[firstWidth:]
	catalog := getSlashCatalog()

	// Bare trigger ("/", "／", or freshly typed "、") opens the full command catalog.
	if rest == "" {
		out := make([]SlashCommand, len(catalog))
		copy(out, catalog)
		return out, true
	}

	// Leading space right after "、" or newlines/path separators cannot match any slash command.
	if firstRune == '、' && strings.IndexFunc(rest, unicode.IsSpace) == 0 {
		return nil, false
	}
	if strings.ContainsAny(rest, "\r\n") {
		return nil, false
	}

	hasSecondSlash := strings.ContainsAny(rest, "/／\\")
	queryBody := strings.TrimRight(rest, " \t")

	// Slash commands are single tokens without internal spaces or path slashes.
	if hasSecondSlash || queryBody == "" || containsCommandSplitSpace(queryBody) {
		if firstRune == '、' || hasSecondSlash {
			return nil, false
		}
		return nil, true
	}

	pq := pinyin.PrepareQuery(queryBody)
	if pq.Norm == "" {
		if firstRune == '、' {
			return nil, false
		}
		return nil, true
	}

	type scoredCmd struct {
		cmd   SlashCommand
		score int
		order int
	}
	var matched []scoredCmd
	for idx := range catalog {
		sc := scoreSlashCommand(pq, &catalog[idx])
		if sc >= minSlashMatchScore {
			matched = append(matched, scoredCmd{
				cmd:   catalog[idx],
				score: sc,
				order: idx,
			})
		}
	}

	if len(matched) == 0 {
		// If started with Chinese "、" and does not match any command (e.g. "、香蕉", "、随便写句话"),
		// or contains a second "/" like "/Users/foo/bar.pdf", immediately exit slash mode.
		if firstRune == '、' || hasSecondSlash {
			return nil, false
		}
		return nil, true
	}

	slices.SortStableFunc(matched, func(a, b scoredCmd) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return a.order - b.order
	})

	out := make([]SlashCommand, len(matched))
	for i := range matched {
		out[i] = matched[i].cmd
	}
	return out, true
}

func scoreSlashCommand(pq pinyin.Query, c *SlashCommand) int {
	best := 0
	for _, at := range c.aliasTokens {
		if sc, ok := pinyin.MatchTokens(pq, at); ok && sc >= minSlashMatchScore {
			// Prioritize exact or prefix alias matches (e.g. "/wj", "/gd", "/db").
			boosted := sc + 80
			if boosted > best {
				best = boosted
			}
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, c.titleTokens); ok && sc >= minSlashMatchScore {
		if sc > best {
			best = sc
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, c.keywordTokens); ok && sc >= minSlashMatchScore {
		adj := sc - 20
		if adj < minSlashMatchScore {
			adj = minSlashMatchScore
		}
		if adj > best {
			best = adj
		}
	}
	return best
}

// AtTarget represents a plugin feature or vault project invokable via "@".
type AtTarget struct {
	Kind        string // "plugin" | "project"
	ID          string
	FeatureCode string
	Title       string
	Subtitle    string
	CmdHint     string
	tokens      pinyin.Tokens
}

type atEntry struct {
	target     AtTarget
	cmdTokens  []pinyin.Tokens
	nameTokens pinyin.Tokens
	subTokens  pinyin.Tokens
	order      int
}

// AtIndex maintains precomputed pinyin tokens for instant "@" plugin and project lookup.
type AtIndex struct {
	snap atomic.Pointer[[]atEntry]
}

// NewAtIndex creates an empty thread-safe AtIndex.
func NewAtIndex() *AtIndex {
	idx := &AtIndex{}
	empty := make([]atEntry, 0)
	idx.snap.Store(&empty)
	return idx
}

// Rebuild precomputes pinyin tokens for all enabled plugins and bound vault projects.
func (idx *AtIndex) Rebuild(pluginList []plugins.PluginInfo, projects []vault.VaultProject) {
	if idx == nil {
		return
	}
	entries := make([]atEntry, 0, len(pluginList)*2+len(projects))
	order := 0

	for _, p := range pluginList {
		if !p.Enabled || strings.TrimSpace(p.Manifest.ID) == "" {
			continue
		}
		pluginName := strings.TrimSpace(p.Manifest.Name)
		if pluginName == "" {
			pluginName = p.Manifest.ID
		}
		nameTok := pinyin.Build(pluginName)

		if len(p.Manifest.Features) == 0 {
			hint := "@" + p.Manifest.ID
			combined := pinyin.Build(pluginName + " " + p.Manifest.ID + " " + p.Manifest.Description)
			entries = append(entries, atEntry{
				target: AtTarget{
					Kind:     AtKindPlugin,
					ID:       p.Manifest.ID,
					Title:    pluginName,
					Subtitle: strings.TrimSpace(p.Manifest.Description),
					CmdHint:  hint,
					tokens:   combined,
				},
				cmdTokens:  []pinyin.Tokens{pinyin.Build(p.Manifest.ID)},
				nameTokens: nameTok,
				subTokens:  pinyin.Build(p.Manifest.Description),
				order:      order,
			})
			order++
			continue
		}

		for _, feat := range p.Manifest.Features {
			cmdToks := make([]pinyin.Tokens, 0, len(feat.Cmds))
			primaryCmd := ""
			var allCmdsBuilder strings.Builder
			for _, rawCmd := range feat.Cmds {
				c := strings.TrimSpace(rawCmd)
				if c == "" {
					continue
				}
				if primaryCmd == "" {
					primaryCmd = c
				}
				cmdToks = append(cmdToks, pinyin.Build(c))
				allCmdsBuilder.WriteString(c)
				allCmdsBuilder.WriteByte(' ')
			}
			if primaryCmd == "" {
				primaryCmd = p.Manifest.ID
				cmdToks = append(cmdToks, pinyin.Build(primaryCmd))
			}

			sub := strings.TrimSpace(feat.Explain)
			if sub == "" {
				sub = strings.TrimSpace(p.Manifest.Description)
			}

			combined := pinyin.Build(allCmdsBuilder.String() + " " + pluginName + " " + sub)
			entries = append(entries, atEntry{
				target: AtTarget{
					Kind:        AtKindPlugin,
					ID:          p.Manifest.ID,
					FeatureCode: feat.Code,
					Title:       pluginName,
					Subtitle:    sub,
					CmdHint:     "@" + primaryCmd,
					tokens:      combined,
				},
				cmdTokens:  cmdToks,
				nameTokens: nameTok,
				subTokens:  pinyin.Build(sub),
				order:      order,
			})
			order++
		}
	}

	for _, proj := range projects {
		projName := strings.TrimSpace(proj.Project)
		deptName := strings.TrimSpace(proj.Department)
		if proj.ID == "" && projName == "" {
			continue
		}
		title := projName
		if deptName != "" && projName != "" {
			title = deptName + " / " + projName
		} else if title == "" {
			title = deptName
		}
		sub := strings.TrimSpace(proj.DirPath)
		hintName := projName
		if hintName == "" {
			hintName = title
		}

		var cmdToks []pinyin.Tokens
		if projName != "" {
			cmdToks = append(cmdToks, pinyin.Build(projName))
		}
		if deptName != "" {
			cmdToks = append(cmdToks, pinyin.Build(deptName))
		}

		combined := pinyin.Build(deptName + " " + projName)
		entries = append(entries, atEntry{
			target: AtTarget{
				Kind:     AtKindProject,
				ID:       proj.ID,
				Title:    title,
				Subtitle: sub,
				CmdHint:  "@" + hintName,
				tokens:   combined,
			},
			cmdTokens:  cmdToks,
			nameTokens: combined,
			subTokens:  pinyin.Build(filepath.Base(proj.DirPath)),
			order:      order,
		})
		order++
	}

	idx.snap.Store(&entries)
}

// Match parses "@<targetQuery> <argPayload>" (supporting half-width "@" and full-width "＠")
// and returns up to 20 ranked AtTarget candidates without recomputing pinyin tokens.
func (idx *AtIndex) Match(rawInput string) (targets []AtTarget, argPayload string, active bool) {
	if rawInput == "" {
		return nil, "", false
	}
	safe := sanitizeValidUTF8(rawInput)
	trimmedLead := strings.TrimLeftFunc(safe, unicode.IsSpace)
	if trimmedLead == "" {
		return nil, "", false
	}

	firstRune, firstWidth := utf8.DecodeRuneInString(trimmedLead)
	if firstRune != '@' && firstRune != '＠' {
		return nil, "", false
	}

	afterAt := trimmedLead[firstWidth:]
	targetQuery, payload := splitAtQueryAndPayload(afterAt)

	var entries []atEntry
	if idx != nil {
		if ptr := idx.snap.Load(); ptr != nil {
			entries = *ptr
		}
	}

	if len(entries) == 0 {
		return nil, payload, true
	}

	if targetQuery == "" {
		limit := min(len(entries), maxAtTargets)
		out := make([]AtTarget, limit)
		for i := 0; i < limit; i++ {
			out[i] = entries[i].target
		}
		return out, payload, true
	}

	pq := pinyin.PrepareQuery(targetQuery)
	if pq.Norm == "" {
		limit := min(len(entries), maxAtTargets)
		out := make([]AtTarget, limit)
		for i := 0; i < limit; i++ {
			out[i] = entries[i].target
		}
		return out, payload, true
	}

	type scoredTarget struct {
		entryIdx int
		score    int
	}
	var matched []scoredTarget
	for i := range entries {
		sc := scoreAtEntry(pq, &entries[i])
		if sc > 0 {
			matched = append(matched, scoredTarget{
				entryIdx: i,
				score:    sc,
			})
		}
	}

	slices.SortStableFunc(matched, func(a, b scoredTarget) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return entries[a.entryIdx].order - entries[b.entryIdx].order
	})

	limit := min(len(matched), maxAtTargets)
	out := make([]AtTarget, limit)
	for i := 0; i < limit; i++ {
		out[i] = entries[matched[i].entryIdx].target
	}
	return out, payload, true
}

func splitAtQueryAndPayload(afterAt string) (targetQuery string, argPayload string) {
	// Split on real user delimiter spaces (ASCII whitespace or full-width ideographic space \u3000),
	// preserving macOS Chinese IME U+2006 syllable separators inside targetQuery during composition.
	splitIdx := -1
	splitWidth := 0
	for i := 0; i < len(afterAt); {
		r, w := utf8.DecodeRuneInString(afterAt[i:])
		if isCommandDelimiterSpace(r) {
			splitIdx = i
			splitWidth = w
			break
		}
		i += w
	}
	if splitIdx < 0 {
		return strings.TrimSpace(afterAt), ""
	}
	return strings.TrimSpace(afterAt[:splitIdx]), strings.TrimSpace(afterAt[splitIdx+splitWidth:])
}

func isCommandDelimiterSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\r', '\v', '\f', '\u3000':
		return true
	default:
		return false
	}
}

func containsCommandSplitSpace(s string) bool {
	for _, r := range s {
		if isCommandDelimiterSpace(r) {
			return true
		}
	}
	return false
}

func scoreAtEntry(pq pinyin.Query, e *atEntry) int {
	best := 0
	for _, ct := range e.cmdTokens {
		if sc, ok := pinyin.MatchTokens(pq, ct); ok {
			boosted := sc + 60
			if boosted > best {
				best = boosted
			}
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, e.nameTokens); ok {
		boosted := sc + 20
		if boosted > best {
			best = boosted
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, e.target.tokens); ok {
		if sc > best {
			best = sc
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, e.subTokens); ok {
		adj := max(1, sc-30)
		if adj > best {
			best = adj
		}
	}
	return best
}

// ContextChip represents an inline file, screenshot, or link capsule inside Super Input.
// ImageBytes shares the underlying byte slice header directly so building intents never copies multi-MB buffers.
type ContextChip struct {
	ID         string
	Kind       string
	Label      string
	Subtitle   string
	FilePath   string
	URL        string
	Platform   string
	ImageBytes []byte
}

// BackspaceGuard implements a two-stage Backspace state machine to prevent accidental deletion of context chips.
type BackspaceGuard struct {
	ArmedChipID string
}

// IsArmed reports whether chipID is currently highlighted for second-press removal.
func (g *BackspaceGuard) IsArmed(chipID string) bool {
	return g != nil && g.ArmedChipID != "" && g.ArmedChipID == chipID
}

// Disarm cancels any pending chip deletion state (called on typing, cursor movement, or Escape).
func (g *BackspaceGuard) Disarm() {
	if g != nil {
		g.ArmedChipID = ""
	}
}

// OnTextChange cancels any armed chip deletion whenever the user types or modifies input text.
func (g *BackspaceGuard) OnTextChange(_ string) {
	g.Disarm()
}

// OnCursorMove cancels any armed chip deletion when the user moves the caret.
func (g *BackspaceGuard) OnCursorMove() {
	g.Disarm()
}

// OnEscape cancels any armed chip deletion when Escape is pressed.
func (g *BackspaceGuard) OnEscape() {
	g.Disarm()
}

// HandleBackspace processes a Backspace key press against currentText and chips.
// When currentText is empty and chips exist:
//   - 1st press arms the trailing chip (sets ArmedChipID, consumed=true, removed=nil);
//   - 2nd consecutive press removes the trailing chip and clears ArmedChipID.
//
// When currentText is non-empty, ArmedChipID is cleared and consumed=false so normal text editing proceeds.
func (g *BackspaceGuard) HandleBackspace(currentText string, chips []ContextChip) (updated []ContextChip, removed *ContextChip, consumed bool) {
	if g == nil {
		return chips, nil, false
	}
	if currentText != "" || len(chips) == 0 {
		g.ArmedChipID = ""
		return chips, nil, false
	}

	lastIdx := len(chips) - 1
	last := chips[lastIdx]
	targetID := last.ID
	if targetID == "" {
		targetID = "__chip_" + strconv.Itoa(lastIdx)
	}

	if g.ArmedChipID != "" && g.ArmedChipID == targetID {
		g.ArmedChipID = ""
		remCopy := last
		return chips[:lastIdx], &remCopy, true
	}

	g.ArmedChipID = targetID
	return chips, nil, true
}

var chipSeq atomic.Uint64

func nextChipID(prefix string) string {
	n := chipSeq.Add(1)
	return prefix + "_" + strconv.FormatUint(n, 10)
}

// ParsePastedContent converts multi-format clipboard payloads into inline ContextChips and remaining input text.
// Priority when forcePlainText is false:
//  1. Local file list (files)
//  2. Non-empty text containing share copy or valid HTTP(S) links (otherwise kept as plain text even if imagePNG exists)
//  3. Pure screenshot image (only when files is empty and text is empty/whitespace)
func ParsePastedContent(text string, files []string, imagePNG []byte, forcePlainText bool) (chips []ContextChip, remainText string) {
	safeText := sanitizeValidUTF8(text)
	if forcePlainText {
		return nil, safeText
	}

	// 1. Local file list takes top priority (Finder/Explorer often places filename text + icon bitmap alongside files).
	var fileChips []ContextChip
	for _, rawPath := range files {
		cleanPath := cleanPastedFilePath(rawPath)
		if cleanPath == "" {
			continue
		}
		label := extractCleanFileLabel(cleanPath)
		sub := sanitizeSingleLineUTF8(filepath.Dir(cleanPath))
		fileChips = append(fileChips, ContextChip{
			ID:       nextChipID("file"),
			Kind:     ChipKindFile,
			Label:    label,
			Subtitle: sub,
			FilePath: cleanPath,
		})
	}
	if len(fileChips) > 0 {
		return fileChips, ""
	}

	// 2. Non-empty text: detect Chinese platform share copy first, then valid HTTP(S) URLs, else keep plain text.
	if strings.TrimSpace(safeText) != "" {
		if canonURL, platform, titleHint, ok := netutil.DetectCNShareCopy(safeText); ok {
			label := sanitizeSingleLineUTF8(titleHint)
			if label == "" {
				label = cleanURLDisplayLabel(canonURL, platform)
			} else {
				label = truncateValidRunes(label, 56)
			}
			return []ContextChip{
				{
					ID:       nextChipID("url"),
					Kind:     ChipKindURL,
					Label:    label,
					Subtitle: platformSubtitle(canonURL, platform),
					URL:      canonURL,
					Platform: platform,
				},
			}, ""
		}

		rawURLs := netutil.ExtractURLs(safeText)
		if len(rawURLs) > 0 {
			seen := make(map[string]struct{}, len(rawURLs))
			urlChips := make([]ContextChip, 0, len(rawURLs))
			rem := safeText

			for _, rawU := range rawURLs {
				rem = strings.ReplaceAll(rem, rawU, " ")
				canon, err := netutil.CanonicalizeURL(rawU)
				if err != nil || !utf8.ValidString(canon) {
					canon = sanitizeSingleLineUTF8(rawU)
				}
				if canon == "" {
					continue
				}
				if _, exists := seen[canon]; exists {
					continue
				}
				seen[canon] = struct{}{}

				plat := netutil.DetectCNPlatform(canon)
				urlChips = append(urlChips, ContextChip{
					ID:       nextChipID("url"),
					Kind:     ChipKindURL,
					Label:    cleanURLDisplayLabel(canon, plat),
					Subtitle: platformSubtitle(canon, plat),
					URL:      canon,
					Platform: plat,
				})
			}

			if len(urlChips) > 0 {
				rem = collapseInlineSpaces(rem)
				return urlChips, rem
			}
		}

		// Non-empty ordinary text is preserved verbatim; any incidental clipboard bitmap is ignored.
		return nil, safeText
	}

	// 3. Pure screenshot (only when both files and text are empty).
	if len(imagePNG) > 0 {
		return []ContextChip{
			{
				ID:         nextChipID("img"),
				Kind:       ChipKindImage,
				Label:      "剪贴板截图",
				Subtitle:   formatHumanBytes(len(imagePNG)),
				ImageBytes: imagePNG, // Zero-copy slice reference.
			},
		}, ""
	}

	return nil, safeText
}

// SmartIntent describes a recommended one-Enter action synthesized from active ContextChips.
type SmartIntent struct {
	ID               string
	Kind             string
	Title            string
	Subtitle         string
	Badge            string
	TargetTab        string
	ProjectID        string
	ProjectName      string
	SuggestedVersion string
	MoveSource       bool
	NoteText         string
	Chips            []ContextChip
}

// BuildSmartIntents generates zero-modal one-Enter recommended actions from attached ContextChips.
// Underlying ImageBytes buffers are shared by slice header reference without any deep copying.
func BuildSmartIntents(
	chips []ContextChip,
	noteText string,
	projects []vault.VaultProject,
	suggestVerFn func(projID, srcPath string) string,
) []SmartIntent {
	if len(chips) == 0 {
		return nil
	}

	cleanNote := sanitizeSingleLineUTF8(noteText)

	var fileChips []ContextChip
	var imageChips []ContextChip
	var urlChips []ContextChip

	for i := range chips {
		switch chips[i].Kind {
		case ChipKindFile:
			fileChips = append(fileChips, chips[i])
		case ChipKindImage:
			imageChips = append(imageChips, chips[i])
		case ChipKindURL:
			urlChips = append(urlChips, chips[i])
		}
	}

	var intents []SmartIntent

	if len(fileChips) > 0 {
		if len(projects) > 0 {
			proj := projects[0]
			projName := formatVaultProjectLabel(proj)
			ver := resolveSuggestedVersion(proj.ID, fileChips[0].FilePath, suggestVerFn)

			copyTitle := fmt.Sprintf("复制归档到「%s」（建议 v%s）", projName, ver)
			copySub := buildArchivePreviewSubtitle(fileChips, ver, cleanNote, false)
			if len(fileChips) > 1 {
				copyTitle = fmt.Sprintf("批量复制归档 %d 个文件到「%s」", len(fileChips), projName)
			}

			intents = append(intents,
				SmartIntent{
					ID:               "intent_archive_copy",
					Kind:             IntentArchiveCopy,
					Title:            copyTitle,
					Subtitle:         copySub,
					Badge:            "v" + ver,
					TargetTab:        TabVault,
					ProjectID:        proj.ID,
					ProjectName:      projName,
					SuggestedVersion: ver,
					MoveSource:       false,
					NoteText:         cleanNote,
					Chips:            fileChips,
				},
				SmartIntent{
					ID:               "intent_archive_move",
					Kind:             IntentArchiveMove,
					Title:            fmt.Sprintf("移动归档到「%s」", projName),
					Subtitle:         buildArchivePreviewSubtitle(fileChips, ver, cleanNote, true),
					Badge:            "移动",
					TargetTab:        TabVault,
					ProjectID:        proj.ID,
					ProjectName:      projName,
					SuggestedVersion: ver,
					MoveSource:       true,
					NoteText:         cleanNote,
					Chips:            fileChips,
				},
				SmartIntent{
					ID:        "intent_todo_files",
					Kind:      IntentTodoWithFiles,
					Title:     "加入待办并挂载文件",
					Subtitle:  buildTodoSubtitle(cleanNote, fmt.Sprintf("创建待办事项并关联 %d 个本地文件", len(fileChips))),
					Badge:     "待办",
					TargetTab: TabTodo,
					NoteText:  cleanNote,
					Chips:     fileChips,
				},
			)
		} else {
			intents = append(intents,
				SmartIntent{
					ID:        "intent_todo_files",
					Kind:      IntentTodoWithFiles,
					Title:     "加入待办并挂载文件",
					Subtitle:  buildTodoSubtitle(cleanNote, fmt.Sprintf("创建待办事项并关联 %d 个本地文件", len(fileChips))),
					Badge:     "待办",
					TargetTab: TabTodo,
					NoteText:  cleanNote,
					Chips:     fileChips,
				},
				SmartIntent{
					ID:        "intent_archive_new_proj",
					Kind:      IntentArchiveNewProject,
					Title:     "先新建归档项目并归档",
					Subtitle:  "绑定部门项目文件夹后自动归档当前文件",
					Badge:     "归档",
					TargetTab: TabVault,
					NoteText:  cleanNote,
					Chips:     fileChips,
				},
			)
		}
	}

	if len(imageChips) > 0 {
		intents = append(intents, SmartIntent{
			ID:        "intent_todo_image",
			Kind:      IntentTodoWithImage,
			Title:     "存为带截图的待办（回车即存）",
			Subtitle:  buildTodoSubtitle(cleanNote, "直接回车一步保存截图待办，可继续输入补充说明"),
			Badge:     "截图待办",
			TargetTab: TabTodo,
			NoteText:  cleanNote,
			Chips:     imageChips,
		})
	}

	if len(urlChips) > 0 {
		badge := platformBadgeName(urlChips[0].Platform)
		sub := urlChips[0].Label
		if cleanNote != "" {
			sub = cleanNote + " · " + sub
		}
		intents = append(intents,
			SmartIntent{
				ID:        "intent_fav_save",
				Kind:      IntentFavoriteSave,
				Title:     "收入三端收藏箱（平台自动识别去重）",
				Subtitle:  sub,
				Badge:     badge,
				TargetTab: TabFavorites,
				NoteText:  cleanNote,
				Chips:     urlChips,
			},
			SmartIntent{
				ID:        "intent_todo_url",
				Kind:      IntentTodoWithURL,
				Title:     "记为待办并附链接",
				Subtitle:  buildTodoSubtitle(cleanNote, "创建待办事项并附上当前链接"),
				Badge:     "待办",
				TargetTab: TabTodo,
				NoteText:  cleanNote,
				Chips:     urlChips,
			},
		)
	}

	return intents
}

func resolveSuggestedVersion(projID, srcPath string, fn func(projID, srcPath string) string) string {
	if fn != nil {
		v := sanitizeSingleLineUTF8(fn(projID, srcPath))
		v = strings.TrimLeft(strings.TrimSpace(v), "vV")
		if v != "" {
			return v
		}
	}
	_, parsedVer, _ := vault.ParseVersionedFilename(filepath.Base(srcPath))
	if parsedVer != "" {
		return parsedVer
	}
	return "1.0"
}

func formatVaultProjectLabel(p vault.VaultProject) string {
	dept := sanitizeSingleLineUTF8(p.Department)
	proj := sanitizeSingleLineUTF8(p.Project)
	if dept != "" && proj != "" {
		return dept + "/" + proj
	}
	if proj != "" {
		return proj
	}
	if dept != "" {
		return dept
	}
	return "默认项目"
}

func buildArchivePreviewSubtitle(fileChips []ContextChip, ver string, note string, move bool) string {
	if len(fileChips) == 1 {
		docName, _, ext := vault.ParseVersionedFilename(filepath.Base(fileChips[0].FilePath))
		targetName := vault.FormatVersionedFilename(docName, ver, ext)
		prefix := "生成 " + targetName
		if move {
			prefix = "归档为 " + targetName + " 并移除原文件"
		}
		if note != "" {
			return prefix + " · 备注：" + note
		}
		return prefix
	}
	if move {
		return fmt.Sprintf("批量归档 %d 个文件并在校验落盘后移除原文件", len(fileChips))
	}
	return fmt.Sprintf("批量归档 %d 个文件并按各自文档自动递增版本号", len(fileChips))
}

func buildTodoSubtitle(note, fallback string) string {
	if note != "" {
		return "待办标题：" + note
	}
	return fallback
}

func sanitizeValidUTF8(s string) string {
	if s == "" || utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "")
}

func sanitizeSingleLineUTF8(s string) string {
	if s == "" {
		return ""
	}
	valid := sanitizeValidUTF8(s)
	var b strings.Builder
	b.Grow(len(valid))
	lastSpace := false
	for _, r := range valid {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

func collapseInlineSpaces(s string) string {
	return sanitizeSingleLineUTF8(s)
}

func cleanPastedFilePath(raw string) string {
	if raw == "" {
		return ""
	}
	valid := sanitizeValidUTF8(raw)
	trimmed := strings.TrimSpace(valid)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return ""
		}
	}
	return filepath.Clean(trimmed)
}

func extractCleanFileLabel(cleanPath string) string {
	trimmed := strings.TrimRight(cleanPath, "/\\")
	if idx := strings.LastIndexAny(trimmed, "/\\"); idx >= 0 && idx+1 < len(trimmed) {
		base := sanitizeSingleLineUTF8(trimmed[idx+1:])
		if base != "" {
			return base
		}
	}
	base := sanitizeSingleLineUTF8(filepath.Base(cleanPath))
	if base == "" || base == "." {
		return sanitizeSingleLineUTF8(cleanPath)
	}
	return base
}

func cleanURLDisplayLabel(rawURL, platform string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return truncateValidRunes(sanitizeSingleLineUTF8(rawURL), 48)
	}

	host := sanitizeSingleLineUTF8(strings.TrimPrefix(strings.ToLower(u.Hostname()), "www."))
	rawPath := strings.Trim(u.Path, "/")
	if rawPath == "" {
		if pName := platformDisplayName(platform); pName != "" {
			return pName + " · " + host
		}
		return host
	}

	lastSeg := rawPath
	if idx := strings.LastIndexByte(rawPath, '/'); idx >= 0 {
		lastSeg = rawPath[idx+1:]
	}

	decodedSeg := ""
	if unescaped, uErr := url.PathUnescape(lastSeg); uErr == nil && utf8.ValidString(unescaped) {
		decodedSeg = sanitizeSingleLineUTF8(unescaped)
	}
	if decodedSeg == "" {
		decodedSeg = sanitizeSingleLineUTF8(lastSeg)
	}

	var label string
	if strings.Contains(rawPath, "/") && decodedSeg != "" {
		label = host + "/…/" + decodedSeg
	} else if decodedSeg != "" {
		label = host + "/" + decodedSeg
	} else {
		label = host
	}
	return truncateValidRunes(label, 52)
}

func platformSubtitle(canonURL, platform string) string {
	pName := platformDisplayName(platform)
	u, err := url.Parse(canonURL)
	host := ""
	if err == nil {
		host = sanitizeSingleLineUTF8(strings.ToLower(u.Hostname()))
	}
	if pName != "" && host != "" {
		return pName + " · " + host
	}
	if pName != "" {
		return pName
	}
	if host != "" {
		return host
	}
	return "网页链接"
}

func platformDisplayName(platform string) string {
	switch platform {
	case netutil.PlatformDouyin:
		return "抖音分享"
	case netutil.PlatformZhihu:
		return "知乎内容"
	case netutil.PlatformXiaohongshu:
		return "小红书笔记"
	default:
		return ""
	}
}

func platformBadgeName(platform string) string {
	switch platform {
	case netutil.PlatformDouyin:
		return "抖音"
	case netutil.PlatformZhihu:
		return "知乎"
	case netutil.PlatformXiaohongshu:
		return "小红书"
	default:
		return "收藏"
	}
}

func truncateValidRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	valid := sanitizeValidUTF8(s)
	count := 0
	for i := range valid {
		if count == maxRunes {
			return strings.TrimSpace(valid[:i]) + "…"
		}
		count++
	}
	return valid
}

func formatHumanBytes(n int) string {
	if n <= 0 {
		return "0 B"
	}
	if n < 1024 {
		return strconv.Itoa(n) + " B"
	}
	kb := float64(n) / 1024.0
	if kb < 1024 {
		return fmt.Sprintf("%.1f KB", kb)
	}
	mb := kb / 1024.0
	return fmt.Sprintf("%.2f MB", mb)
}
