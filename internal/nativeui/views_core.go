package nativeui

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/service/apps"
	"github.com/1518830942/mybox/internal/service/filesearch"
	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/settings"
	"github.com/1518830942/mybox/internal/service/updater"
	"github.com/1518830942/mybox/internal/service/vault"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

type homeEntry struct {
	id           string
	title        string
	subtitle     string
	iconURL      string
	pluginID     string
	fallbackIcon *ui.SVG
	fallbackTone string
	kindLabel    string
	badgeText    string
	badgeTone    string
	accentAvatar bool
	copyText     string
	runPrimary   func()
	runSecondary func()
	buildActions func() []ActionItem
}

func (a *App) buildHomeEntries(rawQuery string) []homeEntry {
	q := strings.TrimSpace(rawQuery)

	var appHits []apps.AppItem
	if a.svc.Apps != nil {
		appHits = a.svc.Apps.Search(q, 32)
	}

	var cmdHits []plugins.CommandMatch
	if a.svc.Plugins != nil {
		allCmds := a.svc.Plugins.SearchCommands(q)
		limit := 6
		if q == "" {
			limit = 4
		}
		if len(allCmds) > limit {
			cmdHits = allCmds[:limit]
		} else {
			cmdHits = allCmds
		}
	}

	entries := make([]homeEntry, 0, len(appHits)+len(cmdHits)+2)

	appendApp := func(item apps.AppItem) {
		appItem := item
		badgeText := ""
		badgeTone := "neutral"
		if appItem.Latched {
			badgeText = "★ 常选"
			badgeTone = "accent"
		} else if appItem.LaunchCount >= 3 {
			badgeText = "常用"
		}

		targetKey := appItem.Path
		if targetKey == "" {
			targetKey = appItem.ID
		}

		launchFn := func() {
			a.launchAppAsync(targetKey, appItem.Name, q)
		}

		revealFn := func() {
			if a.svc.Apps == nil {
				return
			}
			if err := a.svc.Apps.Reveal(targetKey); err != nil {
				a.showError(err.Error())
			}
		}

		entries = append(entries, homeEntry{
			id:           "app:" + targetKey,
			title:        appItem.Name,
			subtitle:     "",
			iconURL:      appItem.IconURL,
			kindLabel:    "应用",
			badgeText:    badgeText,
			badgeTone:    badgeTone,
			accentAvatar: false,
			copyText:     appItem.Path,
			runPrimary:   launchFn,
			runSecondary: revealFn,
			buildActions: func() []ActionItem {
				acts := []ActionItem{
					{
						ID:       "launch",
						Title:    "打开应用",
						Subtitle: appItem.Name,
						Shortcut: "↵",
						Run: func() error {
							launchFn()
							return nil
						},
					},
				}
				if !appItem.IsVirtualPath && !osopen.IsVirtualAppPath(appItem.Path) {
					acts = append(acts, ActionItem{
						ID:       "reveal",
						Title:    RevealInFolderLabel(),
						Subtitle: appItem.Path,
						Shortcut: FormatModShortcut("↵"),
						Run: func() error {
							return a.svc.Apps.Reveal(targetKey)
						},
					})
				}
				if appItem.Path != "" {
					acts = append(acts, ActionItem{
						ID:       "copy_path",
						Title:    "复制路径",
						Subtitle: appItem.Path,
						Run: func() error {
							a.writeTextToClipboard(appItem.Path)
							a.showReceipt("已复制应用路径")
							return nil
						},
					})
				}
				return acts
			},
		})
	}

	appendPluginCmd := func(cm plugins.CommandMatch) {
		match := cm
		openPluginFn := func() {
			payload := q
			a.query.Set("")
			a.enterPlugin(match.PluginID, match.FeatureCode, payload)
		}
		entries = append(entries, homeEntry{
			id:           "plugin:" + match.PluginID + ":" + match.FeatureCode,
			title:        match.PluginName,
			subtitle:     match.Explain,
			pluginID:     match.PluginID,
			kindLabel:    "@" + match.Cmd,
			badgeText:    "插件",
			badgeTone:    "accent",
			accentAvatar: true,
			copyText:     "@" + match.Cmd,
			runPrimary:   openPluginFn,
			runSecondary: openPluginFn,
			buildActions: func() []ActionItem {
				return []ActionItem{
					{
						ID:       "enter_plugin",
						Title:    "打开插件：" + match.PluginName,
						Subtitle: match.Explain,
						Shortcut: "↵",
						Run: func() error {
							openPluginFn()
							return nil
						},
					},
					{
						ID:       "manage_plugins",
						Title:    "前往插件中心",
						Subtitle: "管理插件启用状态与扩展",
						Run: func() error {
							a.query.Set("")
							a.switchTab(TabPlugins)
							return nil
						},
					},
				}
			},
		})
	}

	// Keep latched apps pinned right at index 0 when user typed a latched prefix.
	var remainingApps []apps.AppItem
	for _, ap := range appHits {
		if q != "" && ap.Latched {
			appendApp(ap)
		} else {
			remainingApps = append(remainingApps, ap)
		}
	}

	if q != "" {
		appIdx, cmdIdx := 0, 0
		for appIdx < len(remainingApps) && cmdIdx < len(cmdHits) {
			if remainingApps[appIdx].Score >= cmdHits[cmdIdx].Score {
				appendApp(remainingApps[appIdx])
				appIdx++
			} else {
				appendPluginCmd(cmdHits[cmdIdx])
				cmdIdx++
			}
		}
		for ; appIdx < len(remainingApps); appIdx++ {
			appendApp(remainingApps[appIdx])
		}
		for ; cmdIdx < len(cmdHits); cmdIdx++ {
			appendPluginCmd(cmdHits[cmdIdx])
		}
	} else {
		for _, ap := range remainingApps {
			appendApp(ap)
		}
		for _, cm := range cmdHits {
			appendPluginCmd(cm)
		}
	}

	// Zero-hit fallback actions when query is non-empty so typing never hits a dead end.
	if q != "" && len(entries) == 0 {
		createTodoFn := func() {
			if a.svc.Todo == nil {
				return
			}
			item, err := a.svc.Todo.Add(q, "", "manual", "")
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.query.Set("")
			a.switchTab(TabTodo)
			a.bumpDataRev()
			a.showReceipt("已记为新待办：" + truncateValidRunes(item.Title, 20))
		}
		searchFilesFn := func() {
			a.switchTab(TabFiles)
			// Preserve query q so File Search immediately filters by q!
		}

		entries = append(entries,
			homeEntry{
				id:           "fallback:new_todo",
				title:        fmt.Sprintf("将「%s」记为新待办", q),
				subtitle:     "",
				fallbackIcon: svgPlus,
				fallbackTone: "green",
				kindLabel:    "待办",
				badgeText:    "待办",
				badgeTone:    "accent",
				accentAvatar: true,
				copyText:     q,
				runPrimary:   createTodoFn,
				runSecondary: createTodoFn,
				buildActions: func() []ActionItem {
					return []ActionItem{
						{
							ID:       "create_todo",
							Title:    fmt.Sprintf("将「%s」记为新待办", q),
							Shortcut: "↵",
							Run: func() error {
								createTodoFn()
								return nil
							},
						},
					}
				},
			},
			homeEntry{
				id:           "fallback:search_files",
				title:        fmt.Sprintf("在本地文件中搜索「%s」", q),
				subtitle:     "",
				fallbackIcon: svgFolder,
				fallbackTone: "cyan",
				kindLabel:    "文件",
				badgeText:    "文件",
				badgeTone:    "neutral",
				accentAvatar: false,
				copyText:     q,
				runPrimary:   searchFilesFn,
				runSecondary: searchFilesFn,
				buildActions: func() []ActionItem {
					return []ActionItem{
						{
							ID:       "jump_files",
							Title:    fmt.Sprintf("在本地文件中搜索「%s」", q),
							Shortcut: "↵",
							Run: func() error {
								searchFilesFn()
								return nil
							},
						},
					}
				},
			},
		)
	}

	return entries
}

func (a *App) renderAppsHomeView(q string, sel *ui.Selector[int]) {
	entries := a.buildHomeEntries(q)
	launchingKey := a.launchingAppKey.Get()
	narrow := isCurrentWindowNarrow()
	if strings.TrimSpace(q) == "" {
		hint := "/ 切模块 · @ 调插件"
		if narrow {
			hint = ""
		}
		SectionHeader("建议", hint)
	} else {
		SectionHeader("最佳匹配", fmt.Sprintf("%d 项", len(entries)))
	}

	if len(entries) == 0 {
		EmptyStateBox("暂无已索引应用", "可直接输入文字新建待办，或输入 /wj 搜文件、@bz 听音乐")
		return
	}

	for i := range entries {
		entry := entries[i]
		rowIdx := i
		isRowLaunching := launchingKey != "" && entry.id == "app:"+launchingKey
		rowStyle := ReactiveFlatRowStyle(sel, rowIdx)
		if isRowLaunching {
			rowStyle = s.Of(rowStyle, StyleFlatRowActive)
		}

		ui.Row().Style(
			rowStyle,
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			if entry.runPrimary != nil {
				entry.runPrimary()
			}
		}).Children(func() {
			switch {
			case entry.fallbackIcon != nil:
				TintedIconTile(entry.fallbackIcon, 24, 6, 14, entry.fallbackTone)
			case entry.pluginID != "":
				PluginIconTile(entry.pluginID+" "+entry.title, true, 24)
			default:
				a.ImageOrAvatar(entry.iconURL, 24, 6, entry.title, entry.accentAvatar)
			}

			ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
				ui.Text(entry.title).Style(
					primaryRowTitleStyle(entry.title, s.Palette.Text, narrow, entry.subtitle != ""),
				)
				if !narrow && entry.subtitle != "" {
					ui.Text(entry.subtitle).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})

			if isRowLaunching {
				SpinnerPillBadge("正在打开…", "accent")
				return
			}

			if !narrow && entry.pluginID == "" && entry.fallbackIcon == nil && entry.badgeText != "" {
				PillBadge(entry.badgeText, entry.badgeTone)
			}
			if !narrow && entry.kindLabel != "" {
				ui.Text(entry.kindLabel).Style(
					s.FontSize(11.5),
					s.TextColor(colorTextSubtle),
					s.SingleLine(true),
					s.Shrink(0),
				)
			}
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) queryFileItems(q string) filesearch.SearchResult {
	if a.svc.Files == nil {
		return filesearch.SearchResult{}
	}
	return a.svc.Files.Search(filesearch.SearchOptions{
		Query: strings.TrimSpace(q),
		Kind:  a.fileKindFilter.Peek(),
		Limit: 60,
	})
}

func (a *App) renderFilesView(q string, sel *ui.Selector[int]) {
	curKind := a.fileKindFilter.Get()
	showRootsDrawer := a.drawerFilesRoots.Get()
	fStatus := a.filesStatus.Get()

	var res filesearch.SearchResult
	if a.svc.Files != nil {
		res = a.svc.Files.Search(filesearch.SearchOptions{
			Query: strings.TrimSpace(q),
			Kind:  curKind,
			Limit: 60,
		})
	}

	// Top compact category filter pills + Index Directories toggle
	categories := []struct {
		label string
		kind  string
	}{
		{"全部", ""},
		{"文件", "file"},
		{"文件夹", "dir"},
		{"文档", "doc"},
		{"图片", "image"},
		{"代码", "code"},
	}

	ui.Row().Style(
		s.Width(s.Fill),
		s.PaddingX(6),
		s.PaddingY(4),
		s.Gap(6),
		s.Wrap(true),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
	).Children(func() {
		ui.Row().Style(s.Gap(4), s.Wrap(true), s.Align(s.Center)).Children(func() {
			for _, cat := range categories {
				c := cat
				renderFilterChip(c.label, curKind == c.kind, func() {
					a.fileKindFilter.Set(c.kind)
					a.selectedIdx.Set(0)
				})
			}
		})

		renderCompactActionChip("索引目录", showRootsDrawer, func() {
			a.drawerFilesRoots.Set(!a.drawerFilesRoots.Peek())
		})
	})

	// Telemetry line
	elapsedMS := float64(res.ElapsedMicros) / 1000.0
	telemetry := fmt.Sprintf(
		"%.2f ms · 命中 %s / 索引 %s",
		elapsedMS,
		formatCountWithCommas(res.TotalMatched),
		formatCountWithCommas(res.TotalIndexed),
	)
	SectionHeader("本地文件检索", telemetry)

	// Inline Index Roots management drawer
	if showRootsDrawer {
		a.renderFilesRootsDrawer(fStatus)
	}

	if len(res.Items) == 0 {
		if res.TotalIndexed == 0 {
			EmptyStateBox("尚未索引到文件", "点击右上角「索引目录」添加需要检索的文件夹")
		} else {
			EmptyStateBox("未找到匹配文件", "尝试输入文件名片段、拼音首字母或切换上方分类")
		}
		return
	}

	narrow := isCurrentWindowNarrow()
	for i := range res.Items {
		item := res.Items[i]
		rowIdx := i
		shortDir := shortenDisplayDir(item.Dir)
		rightMeta := "文件夹"
		if !item.IsDir {
			rightMeta = formatHumanBytes(int(item.Size))
		}

		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			if a.svc.Files != nil {
				if err := a.svc.Files.Open(item.Path); err != nil {
					a.showError(err.Error())
				}
			}
		}).Children(func() {
			FileKindIconTile(item.Kind, item.Ext, item.IsDir, 24)
			ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
				ui.Text(item.Name).Style(
					primaryRowTitleStyle(item.Name, s.Palette.Text, narrow, shortDir != ""),
				)
				if !narrow && shortDir != "" {
					ui.Text(shortDir).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})
			if !narrow {
				ui.Text(rightMeta).Style(
					s.FontSize(11.5),
					s.TextColor(colorTextSubtle),
					s.SingleLine(true),
					s.Shrink(0),
				)
			}
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderFilesRootsDrawer(st filesearch.Status) {
	ui.Column().Style(
		s.Width(s.Fill),
		s.Padding(10, 12),
		s.Gap(8),
		s.Radius(10),
		s.Background(colorElevatedCard),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween)).Children(func() {
			ui.Text("索引目录管理").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
				ui.Button("重建索引").OnClick(func() {
					a.triggerAsyncRebuildIndex()
				})
				ui.Button("收起").OnClick(func() {
					a.drawerFilesRoots.Set(false)
					a.focusSuperInput()
				})
			})
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
			inp := CleanTextInput(a.newRootInput, "输入文件夹绝对路径并回车添加…").
				OnSubmit(func() {
					a.submitAddIndexRoot()
				})
			inp.Style(s.Grow(1))
			inp.OnKey(func(ev ui.KeyEvent) bool {
				if inp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})
			ui.PrimaryButton("添加目录").OnClick(func() {
				a.submitAddIndexRoot()
			})
		})

		if len(st.Roots) == 0 {
			ui.Text("当前暂无已配置的索引目录").Style(s.FontSize(11), s.TextColor(s.Palette.TextMuted))
		} else {
			for _, r := range st.Roots {
				root := r
				ui.Row().Style(
					s.Width(s.Fill),
					s.PaddingY(3),
					s.Gap(8),
					s.Align(s.Center),
				).Children(func() {
					if root.Enabled {
						PillBadge("启用", "success")
					} else {
						PillBadge("停用", "neutral")
					}
					ui.Text(root.Path).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.Text),
						s.Grow(1),
						s.SingleLine(true),
					)
					toggleLabel := "停用"
					if !root.Enabled {
						toggleLabel = "启用"
					}
					ui.Button(toggleLabel).OnClick(func() {
						a.toggleIndexRootAsync(root.ID, !root.Enabled)
					})
					ui.Button("移除").OnClick(func() {
						a.removeIndexRootAsync(root.ID)
					})
				})
			}
		}
	})
}

func (a *App) submitAddIndexRoot() {
	rawPath := strings.TrimSpace(a.newRootInput.Peek())
	if rawPath == "" || a.svc.Files == nil {
		return
	}
	a.newRootInput.Set("")
	a.runAsync(func() {
		st, err := a.svc.Files.AddRoot(rawPath)
		a.postUI(func() {
			a.filesStatus.Set(st)
			a.bumpDataRev()
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.showReceipt("已添加索引目录：" + filepath.Base(rawPath))
		})
	})
}

func (a *App) toggleIndexRootAsync(rootID string, enabled bool) {
	if a.svc.Files == nil {
		return
	}
	a.runAsync(func() {
		st, err := a.svc.Files.ToggleRoot(rootID, enabled)
		a.postUI(func() {
			a.filesStatus.Set(st)
			a.bumpDataRev()
			if err != nil {
				a.showError(err.Error())
				return
			}
			if enabled {
				a.showReceipt("已启用索引目录")
			} else {
				a.showReceipt("已停用索引目录")
			}
		})
	})
}

func (a *App) removeIndexRootAsync(rootID string) {
	if a.svc.Files == nil {
		return
	}
	a.runAsync(func() {
		st, err := a.svc.Files.RemoveRoot(rootID)
		a.postUI(func() {
			a.filesStatus.Set(st)
			a.bumpDataRev()
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.showReceipt("已移除索引目录")
		})
	})
}

func (a *App) triggerAsyncRebuildIndex() {
	if a.svc.Files == nil {
		return
	}
	a.runAsync(func() {
		err := a.svc.Files.RebuildIndex()
		st := a.svc.Files.GetStatus()
		a.postUI(func() {
			a.filesStatus.Set(st)
			a.bumpDataRev()
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.showReceipt(fmt.Sprintf("文件索引已更新（共 %d 项）", st.TotalIndexed))
		})
	})
}

func (a *App) buildFileActions(item filesearch.FileItem) []ActionItem {
	acts := []ActionItem{
		{
			ID:       "open",
			Title:    "打开",
			Subtitle: item.Name,
			Shortcut: "↵",
			Run: func() error {
				if a.svc.Files == nil {
					return nil
				}
				return a.svc.Files.Open(item.Path)
			},
		},
		{
			ID:       "reveal",
			Title:    RevealInFolderLabel(),
			Subtitle: item.Dir,
			Shortcut: FormatModShortcut("↵"),
			Run: func() error {
				if a.svc.Files == nil {
					return nil
				}
				return a.svc.Files.Reveal(item.Path)
			},
		},
	}

	if !item.IsDir {
		acts = append(acts, ActionItem{
			ID:       "archive_to_vault",
			Title:    "归档到部门项目…",
			Subtitle: "自动跳转至部门归档并预填当前文件与建议版本号",
			Run: func() error {
				a.startArchiveFileFlow(item.Path)
				return nil
			},
		})
	}

	acts = append(acts,
		ActionItem{
			ID:       "add_todo",
			Title:    "加入待办",
			Subtitle: "新建待办事项并挂载该文件",
			Run: func() error {
				if a.svc.Todo == nil {
					return nil
				}
				td, err := a.svc.Todo.AddFiles([]string{item.Path}, "", "")
				if err != nil {
					return err
				}
				a.bumpDataRev()
				a.showReceipt("已加入待办：" + truncateValidRunes(td.Title, 20))
				return nil
			},
		},
		ActionItem{
			ID:       "copy_path",
			Title:    "复制路径",
			Subtitle: item.Path,
			Run: func() error {
				a.writeTextToClipboard(item.Path)
				a.showReceipt("已复制文件路径")
				return nil
			},
		},
	)
	return acts
}

// startArchiveFileFlow jumps cleanly to Department Vault with filePath prefilled,
// clearing any previous search query so file search keywords never leak into archive notes,
// and opening the project setup drawer while retaining filePath if no vault project exists yet.
func (a *App) startArchiveFileFlow(filePath string) {
	cleanPath := strings.TrimSpace(filePath)
	a.query.Set("")
	a.vaultArchiveNote.Set("")
	a.vaultArchiveMove.Set(false)
	a.switchTab(TabVault)

	if cleanPath == "" {
		a.drawerVaultArchive.Set(true)
		return
	}

	docName, _, _ := vault.ParseVersionedFilename(filepath.Base(cleanPath))
	a.vaultArchiveSrc.Set(cleanPath)
	a.vaultArchiveDocName.Set(docName)

	var projects []vault.VaultProject
	if a.svc.Vault != nil {
		projects, _ = a.svc.Vault.ListProjects("")
	}

	if len(projects) == 0 {
		a.vaultPendingFile.Set(cleanPath)
		a.drawerVaultArchive.Set(false)
		a.drawerVaultProjects.Set(true)
		return
	}

	a.vaultPendingFile.Set("")
	targetProjID := a.vaultProjectFilter.Peek()
	validProj := false
	for _, p := range projects {
		if p.ID == targetProjID {
			validProj = true
			break
		}
	}
	if !validProj {
		targetProjID = projects[0].ID
	}

	a.vaultArchiveProjID.Set(targetProjID)
	nextVer := "1.0"
	if a.svc.Vault != nil {
		nextVer = a.svc.Vault.SuggestVersion(targetProjID, cleanPath)
	}
	a.vaultArchiveVer.Set(nextVer)
	a.drawerVaultProjects.Set(false)
	a.drawerVaultArchive.Set(true)
}

func (a *App) queryVaultDocs(q string) []vault.VaultDoc {
	if a.svc.Vault == nil {
		return nil
	}
	docs, _ := a.svc.Vault.ListDocs(a.vaultProjectFilter.Peek(), strings.TrimSpace(q))
	return docs
}

func (a *App) renderVaultView(q string, sel *ui.Selector[int]) {
	lockedProjID := a.vaultProjectFilter.Get()
	showProjDrawer := a.drawerVaultProjects.Get()
	showArchDrawer := a.drawerVaultArchive.Get()
	pendingFile := a.vaultPendingFile.Get()

	var projects []vault.VaultProject
	var docs []vault.VaultDoc
	if a.svc.Vault != nil {
		projects, _ = a.svc.Vault.ListProjects("")
		docs, _ = a.svc.Vault.ListDocs(lockedProjID, strings.TrimSpace(q))
	}

	// Project filter capsules + drawer triggers
	ui.Row().Style(
		s.Width(s.Fill),
		s.PaddingX(6),
		s.PaddingY(4),
		s.Gap(6),
		s.Wrap(true),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
	).Children(func() {
		ui.Row().Style(s.Gap(4), s.Wrap(true), s.Align(s.Center)).Children(func() {
			renderFilterChip("全部项目", lockedProjID == "", func() {
				a.vaultProjectFilter.Set("")
				a.selectedIdx.Set(0)
			})
			for _, p := range projects {
				proj := p
				lbl := formatVaultProjectLabel(proj)
				renderFilterChip(lbl, lockedProjID == proj.ID, func() {
					a.vaultProjectFilter.Set(proj.ID)
					a.selectedIdx.Set(0)
				})
			}
		})

		ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
			renderCompactActionChip("文件归档", showArchDrawer, func() {
				next := !a.drawerVaultArchive.Peek()
				if next {
					a.drawerVaultProjects.Set(false)
					if a.vaultArchiveProjID.Peek() == "" && len(projects) > 0 {
						pid := lockedProjID
						if pid == "" {
							pid = projects[0].ID
						}
						a.vaultArchiveProjID.Set(pid)
					}
				}
				a.drawerVaultArchive.Set(next)
			})
			renderCompactActionChip("管理项目", showProjDrawer, func() {
				next := !a.drawerVaultProjects.Peek()
				if next {
					a.drawerVaultArchive.Set(false)
				}
				a.drawerVaultProjects.Set(next)
			})
		})
	})

	if showProjDrawer {
		a.renderVaultProjectsDrawer(projects, pendingFile)
	}
	if showArchDrawer {
		a.renderVaultArchiveDrawer(projects)
	}

	SectionHeader("多版本归档文档", fmt.Sprintf("共 %d 份文档", len(docs)))

	if len(docs) == 0 {
		if len(projects) == 0 {
			EmptyStateBox("尚未绑定任何部门归档项目", "点击右上角「管理项目」扫描目录或绑定第一个项目文件夹")
		} else {
			EmptyStateBox("当前项目下暂无归档文档", "可直接将文件拖入顶部输入框回车归档，或点击「文件归档」")
		}
		return
	}

	narrow := isCurrentWindowNarrow()
	for i := range docs {
		doc := docs[i]
		rowIdx := i
		activeNote := ""
		for _, v := range doc.Versions {
			if v.ID == doc.ActiveVersionID && v.Note != "" {
				activeNote = v.Note
				break
			}
		}
		sub := doc.Department + "/" + doc.Project
		if activeNote != "" {
			sub += " · " + activeNote
		}

		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			if a.svc.Vault != nil && doc.ActiveVersionID != "" {
				if err := a.svc.Vault.OpenVersion(doc.ActiveVersionID); err != nil {
					a.showError(err.Error())
				}
			}
		}).Children(func() {
			FileKindIconTile("doc", doc.Ext, false, 24)
			ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(7), s.Align(s.Center)).Children(func() {
				fullDocTitle := doc.DocName + doc.Ext
				ui.Text(fullDocTitle).Style(
					primaryRowTitleStyle(fullDocTitle, s.Palette.Text, narrow, sub != ""),
				)
				PillBadge("v"+doc.ActiveVersionLabel, "accent")
				if doc.ActiveMissing {
					PillBadge("[文件已移走]", "danger")
				}
				if !narrow && sub != "" {
					ui.Text(sub).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})
			if !narrow && len(doc.Versions) > 1 {
				ui.Text(fmt.Sprintf("共 %d 版", len(doc.Versions))).Style(
					s.FontSize(11.5),
					s.TextColor(colorTextSubtle),
					s.SingleLine(true),
					s.Shrink(0),
				)
			}
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderVaultProjectsDrawer(projects []vault.VaultProject, pendingFile string) {
	ui.Column().Style(
		s.Width(s.Fill),
		s.Padding(10, 12),
		s.Gap(8),
		s.Radius(10),
		s.Background(colorElevatedCard),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween)).Children(func() {
			ui.Text("归档项目管理（扫描或绑定本地目录）").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Button("收起").OnClick(func() {
				a.drawerVaultProjects.Set(false)
				a.focusSuperInput()
			})
		})

		if pendingFile != "" {
			ui.Row().Style(
				s.Width(s.Fill),
				s.Padding(8),
				s.Radius(6),
				s.Background(colorFocusSoftBg),
			).Children(func() {
				ui.Text("待归档文件已保留："+filepath.Base(pendingFile)+"（创建或扫描项目后自动继续归档）").Style(
					s.FontSize(12),
					s.TextColor(colorFocusBlue),
				)
			})
		}

		// 1. Two-level base directory scanner
		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
			scanInp := CleanTextInput(a.vaultScanBaseInput, "一键扫描根目录（自动识别 <根目录>/<部门>/<项目>）…").
				OnSubmit(func() {
					a.submitVaultScanBaseDir()
				})
			scanInp.Style(s.Grow(1))
			scanInp.OnKey(func(ev ui.KeyEvent) bool {
				if scanInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})
			ui.Button("一键扫描").OnClick(func() {
				a.submitVaultScanBaseDir()
			})
		})

		// 2. Manual bind form
		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
			deptInp := CleanTextInput(a.vaultNewDept, "部门名称")
			deptInp.Style(s.Width(s.Px(110)))
			deptInp.OnKey(func(ev ui.KeyEvent) bool {
				if deptInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			projInp := CleanTextInput(a.vaultNewProj, "项目名称")
			projInp.Style(s.Width(s.Px(130)))
			projInp.OnKey(func(ev ui.KeyEvent) bool {
				if projInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			dirInp := CleanTextInput(a.vaultNewDir, "本地项目文件夹路径…").
				OnSubmit(func() {
					a.submitVaultAddProject()
				})
			dirInp.Style(s.Grow(1), s.MinWidth(s.Px(150)))
			dirInp.OnKey(func(ev ui.KeyEvent) bool {
				if dirInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			ui.PrimaryButton("绑定项目").OnClick(func() {
				a.submitVaultAddProject()
			})
		})

		// 3. Existing projects sync / unbind list
		if len(projects) > 0 {
			Hairline()
			for _, p := range projects {
				proj := p
				ui.Row().Style(
					s.Width(s.Fill),
					s.PaddingY(3),
					s.Gap(8),
					s.Align(s.Center),
				).Children(func() {
					PillBadge(formatVaultProjectLabel(proj), "accent")
					ui.Text(proj.DirPath).Style(
						s.FontSize(11),
						s.TextColor(s.Palette.TextMuted),
						s.Grow(1),
						s.SingleLine(true),
					)
					ui.Button("同步").OnClick(func() {
						if a.svc.Vault == nil {
							return
						}
						n, err := a.svc.Vault.SyncProject(proj.ID)
						if err != nil {
							a.showError(err.Error())
							return
						}
						a.bumpDataRev()
						a.showReceipt(fmt.Sprintf("已同步项目（新增 %d 个版本）", n))
					})
					ui.Button("移除解绑").OnClick(func() {
						if a.svc.Vault == nil {
							return
						}
						if err := a.svc.Vault.RemoveProject(proj.ID); err != nil {
							a.showError(err.Error())
							return
						}
						if a.vaultProjectFilter.Peek() == proj.ID {
							a.vaultProjectFilter.Set("")
						}
						a.rebuildAtIndexSnapshot()
						a.bumpDataRev()
						a.showReceipt("已解绑项目（磁盘原文件完好保留）")
					})
				})
			}
		}
	})
}

func (a *App) submitVaultScanBaseDir() {
	baseDir := strings.TrimSpace(a.vaultScanBaseInput.Peek())
	if baseDir == "" || a.svc.Vault == nil {
		return
	}
	addedProjs, syncedVers, err := a.svc.Vault.ScanBaseDir(baseDir)
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.vaultScanBaseInput.Set("")
	a.rebuildAtIndexSnapshot()
	a.bumpDataRev()
	a.showReceipt(fmt.Sprintf("扫描完成：新增 %d 个项目，索引 %d 个版本", addedProjs, syncedVers))
	a.resumePendingVaultArchiveIfReady("")
}

func (a *App) submitVaultAddProject() {
	dept := strings.TrimSpace(a.vaultNewDept.Peek())
	proj := strings.TrimSpace(a.vaultNewProj.Peek())
	dir := strings.TrimSpace(a.vaultNewDir.Peek())
	if a.svc.Vault == nil {
		return
	}
	vp, err := a.svc.Vault.AddProject(dept, proj, dir)
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.vaultNewDept.Set("")
	a.vaultNewProj.Set("")
	a.vaultNewDir.Set("")
	a.rebuildAtIndexSnapshot()
	a.bumpDataRev()
	a.showReceipt("已绑定项目：" + formatVaultProjectLabel(vp))
	a.resumePendingVaultArchiveIfReady(vp.ID)
}

func (a *App) resumePendingVaultArchiveIfReady(preferredProjID string) {
	pending := strings.TrimSpace(a.vaultPendingFile.Peek())
	if pending == "" || a.svc.Vault == nil {
		return
	}
	projects, _ := a.svc.Vault.ListProjects("")
	if len(projects) == 0 {
		return
	}
	projID := preferredProjID
	if projID == "" {
		projID = projects[0].ID
	}
	a.vaultPendingFile.Set("")
	a.vaultArchiveProjID.Set(projID)
	a.vaultArchiveSrc.Set(pending)
	docName, _, _ := vault.ParseVersionedFilename(filepath.Base(pending))
	a.vaultArchiveDocName.Set(docName)
	a.vaultArchiveVer.Set(a.svc.Vault.SuggestVersion(projID, pending))
	a.drawerVaultProjects.Set(false)
	a.drawerVaultArchive.Set(true)
}

func (a *App) renderVaultArchiveDrawer(projects []vault.VaultProject) {
	curProjID := a.vaultArchiveProjID.Get()
	isMove := a.vaultArchiveMove.Get()

	ui.Column().Style(
		s.Width(s.Fill),
		s.Padding(10, 12),
		s.Gap(8),
		s.Radius(10),
		s.Background(colorElevatedCard),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
	).Children(func() {
		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween)).Children(func() {
			ui.Text("文件归档入库").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Button("取消").OnClick(func() {
				a.drawerVaultArchive.Set(false)
				a.focusSuperInput()
			})
		})

		if len(projects) == 0 {
			ui.Text("请先在「管理项目」中绑定至少一个项目文件夹").Style(s.FontSize(12), s.TextColor(colorDanger))
			return
		}

		// Target project pills
		ui.Row().Style(s.Gap(4), s.Wrap(true), s.Align(s.Center)).Children(func() {
			for _, p := range projects {
				proj := p
				selected := curProjID == proj.ID || (curProjID == "" && proj.ID == projects[0].ID)
				renderFilterChip(formatVaultProjectLabel(proj), selected, func() {
					a.vaultArchiveProjID.Set(proj.ID)
					if src := strings.TrimSpace(a.vaultArchiveSrc.Peek()); src != "" && a.svc.Vault != nil {
						a.vaultArchiveVer.Set(a.svc.Vault.SuggestVersion(proj.ID, src))
					}
				})
			}
		})

		srcInp := CleanTextInput(a.vaultArchiveSrc, "源文件路径…")
		srcInp.Style(s.Width(s.Fill))
		srcInp.OnChange(func() {
			src := strings.TrimSpace(a.vaultArchiveSrc.Peek())
			if src != "" {
				docName, _, _ := vault.ParseVersionedFilename(filepath.Base(src))
				a.vaultArchiveDocName.Set(docName)
				pid := a.vaultArchiveProjID.Peek()
				if pid == "" && len(projects) > 0 {
					pid = projects[0].ID
				}
				if pid != "" && a.svc.Vault != nil {
					a.vaultArchiveVer.Set(a.svc.Vault.SuggestVersion(pid, src))
				}
			}
		})
		srcInp.OnKey(func(ev ui.KeyEvent) bool {
			if srcInp.Composing() {
				return false
			}
			return a.HandleKeyEvent(ev, keySourceDrawerInput)
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
			docInp := CleanTextInput(a.vaultArchiveDocName, "文档名")
			docInp.Style(s.Grow(1), s.MinWidth(s.Px(140)))
			docInp.OnKey(func(ev ui.KeyEvent) bool {
				if docInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			verInp := CleanTextInput(a.vaultArchiveVer, "版本号（如 1.0）")
			verInp.Style(s.Width(s.Px(110)))
			verInp.OnKey(func(ev ui.KeyEvent) bool {
				if verInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			noteInp := CleanTextInput(a.vaultArchiveNote, "版本备注（可选）…").
				OnSubmit(func() {
					a.submitVaultFileIn(projects)
				})
			noteInp.Style(s.Grow(1), s.MinWidth(s.Px(140)))
			noteInp.OnKey(func(ev ui.KeyEvent) bool {
				if noteInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})
		})

		ui.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Justify(s.SpaceBetween)).Children(func() {
			ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
				renderFilterChip("复制归档（保留原文件）", !isMove, func() {
					a.vaultArchiveMove.Set(false)
				})
				renderFilterChip("移动归档", isMove, func() {
					a.vaultArchiveMove.Set(true)
				})
			})
			ui.PrimaryButton("确认归档").OnClick(func() {
				a.submitVaultFileIn(projects)
			})
		})
	})
}

func (a *App) submitVaultFileIn(projects []vault.VaultProject) {
	if a.svc.Vault == nil {
		return
	}
	pid := strings.TrimSpace(a.vaultArchiveProjID.Peek())
	if pid == "" && len(projects) > 0 {
		pid = projects[0].ID
	}
	req := vault.FileInRequest{
		ProjectID:    pid,
		SourcePath:   strings.TrimSpace(a.vaultArchiveSrc.Peek()),
		DocName:      strings.TrimSpace(a.vaultArchiveDocName.Peek()),
		VersionLabel: strings.TrimSpace(a.vaultArchiveVer.Peek()),
		Note:         strings.TrimSpace(a.vaultArchiveNote.Peek()),
		Move:         a.vaultArchiveMove.Peek(),
	}
	a.executeVaultArchiveRequests([]vault.FileInRequest{req}, pid, "", func() {
		a.drawerVaultArchive.Set(false)
		a.vaultArchiveSrc.Set("")
		a.vaultArchiveNote.Set("")
		a.vaultProjectFilter.Set(pid)
		a.focusSuperInput()
	})
}

func (a *App) buildVaultDocActions(doc vault.VaultDoc) []ActionItem {
	var acts []ActionItem

	if doc.ActiveVersionID != "" {
		acts = append(acts,
			ActionItem{
				ID:       "open_active",
				Title:    fmt.Sprintf("打开当前选用版本 (v%s)", doc.ActiveVersionLabel),
				Subtitle: doc.ActiveFilePath,
				Shortcut: "↵",
				Run: func() error {
					if a.svc.Vault == nil {
						return nil
					}
					return a.svc.Vault.OpenVersion(doc.ActiveVersionID)
				},
			},
			ActionItem{
				ID:       "reveal_active",
				Title:    RevealInFolderLabel(),
				Subtitle: doc.ActiveFilePath,
				Shortcut: FormatModShortcut("↵"),
				Run: func() error {
					if a.svc.Vault == nil {
						return nil
					}
					return a.svc.Vault.RevealVersion(doc.ActiveVersionID)
				},
			},
			ActionItem{
				ID:       "copy_active_path",
				Title:    "复制当前选用版路径",
				Subtitle: doc.ActiveFilePath,
				Run: func() error {
					a.writeTextToClipboard(doc.ActiveFilePath)
					a.showReceipt("已复制归档文件路径")
					return nil
				},
			},
		)
	}

	// Historical versions (supports 20+ versions inside the scrollable filterable Action Panel)
	for _, ver := range doc.Versions {
		v := ver
		subParts := []string{filepath.Base(v.FilePath)}
		if v.Note != "" {
			subParts = append(subParts, v.Note)
		}
		if v.Missing {
			subParts = append(subParts, "[文件已移走]")
		}
		sub := strings.Join(subParts, " · ")

		if !v.IsActive {
			acts = append(acts, ActionItem{
				ID:       "switch_" + v.ID,
				Title:    fmt.Sprintf("切换当前选用版本为 v%s", v.VersionLabel),
				Subtitle: sub,
				Run: func() error {
					if a.svc.Vault == nil {
						return nil
					}
					if err := a.svc.Vault.SwitchActiveVersion(doc.ID, v.ID); err != nil {
						return err
					}
					a.bumpDataRev()
					a.showReceipt(fmt.Sprintf("已切换 %s 选用版为 v%s", doc.DocName, v.VersionLabel))
					return nil
				},
			})
		}

		acts = append(acts,
			ActionItem{
				ID:       "open_ver_" + v.ID,
				Title:    fmt.Sprintf("打开 v%s", v.VersionLabel),
				Subtitle: sub,
				Run: func() error {
					if a.svc.Vault == nil {
						return nil
					}
					return a.svc.Vault.OpenVersion(v.ID)
				},
			},
			ActionItem{
				ID:       "reveal_ver_" + v.ID,
				Title:    fmt.Sprintf("%s (v%s)", RevealInFolderLabel(), v.VersionLabel),
				Subtitle: v.FilePath,
				Run: func() error {
					if a.svc.Vault == nil {
						return nil
					}
					return a.svc.Vault.RevealVersion(v.ID)
				},
			},
		)
	}

	return acts
}

func (a *App) installSettingsWatchers() {
	ui.Watch(a.prefHideOnBlur.Get, func(v, _ bool) {
		if a.svc.Settings == nil || a.svc.Settings.CurrentConfig().HideOnBlur == v {
			return
		}
		if err := a.svc.Settings.SetHideOnBlur(v); err != nil {
			a.prefHideOnBlur.Set(a.svc.Settings.CurrentConfig().HideOnBlur)
			a.showError(err.Error())
		}
	})

	ui.Watch(a.prefOpenAtLogin.Get, func(v, _ bool) {
		if a.svc.Settings == nil || a.svc.Settings.CurrentConfig().OpenAtLogin == v {
			return
		}
		if err := a.svc.Settings.SetOpenAtLogin(v); err != nil {
			a.prefOpenAtLogin.Set(a.svc.Settings.CurrentConfig().OpenAtLogin)
			a.showError(err.Error())
			return
		}
		a.notifyTraySync()
	})

	ui.Watch(a.prefClipboardSense.Get, func(v, _ bool) {
		if a.svc.Settings == nil || a.svc.Settings.CurrentConfig().ClipboardSense == v {
			return
		}
		if err := a.svc.Settings.SetClipboardSense(v); err != nil {
			a.prefClipboardSense.Set(a.svc.Settings.CurrentConfig().ClipboardSense)
			a.showError(err.Error())
		}
	})

	ui.Watch(a.prefAllowAnyWebFav.Get, func(v, _ bool) {
		if a.svc.Settings == nil || a.svc.Settings.CurrentConfig().AllowAnyWebFav == v {
			return
		}
		if err := a.svc.Settings.SetAllowAnyWebFav(v); err != nil {
			a.prefAllowAnyWebFav.Set(a.svc.Settings.CurrentConfig().AllowAnyWebFav)
			a.showError(err.Error())
		}
	})
}

func (a *App) renderSettingsView() {
	upSt := a.updateState.Get()
	curTheme := a.themeMode.Get()
	curSC := a.shortcutInput.Get()
	conflictErr := a.shortcutConflictMsg.Get()
	curAutoReset := a.prefAutoResetSec.Get()
	narrow := isCurrentWindowNarrow()

	var view settings.View
	if a.svc.Settings != nil {
		view = a.svc.Settings.Get()
		if conflictErr == "" && !view.ShortcutStatus.Registered && view.ShortcutStatus.ConflictErr != "" {
			conflictErr = view.ShortcutStatus.ConflictErr
		}
	} else {
		view.PresetShortcuts = []string{"Alt+Space", "CmdOrCtrl+Shift+Space", "Alt+Q"}
	}

	renderThemeAndAutoResetCard := func() {
		renderSettingsCard("外观与自动归位", func() {
			ui.Row().Style(s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
				ui.Text("主题：").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
				themeOpts := []struct {
					label string
					val   string
				}{
					{"跟随系统", settings.ThemeSystem},
					{"浅色外观", settings.ThemeLight},
					{"深色外观", settings.ThemeDark},
				}
				for _, opt := range themeOpts {
					o := opt
					renderFilterChip(o.label, curTheme == o.val, func() {
						a.applyThemePreference(o.val)
					})
				}
			})

			ui.Row().Style(s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
				ui.Text("失焦回首页：").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
				resetOpts := []struct {
					label string
					sec   int
				}{
					{"关闭", 0},
					{"30 秒", 30},
					{"60 秒", 60},
					{"5 分钟", 300},
				}
				for _, ro := range resetOpts {
					opt := ro
					renderFilterChip(opt.label, curAutoReset == opt.sec, func() {
						a.applyAutoResetPreference(opt.sec)
					})
				}
			})
		})
	}

	renderHotkeyCard := func() {
		renderSettingsCard("全局唤起快捷键", func() {
			ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
				scInp := CleanTextInput(a.shortcutInput, ShortcutInputPlaceholder()).
					OnSubmit(func() {
						a.saveShortcutSetting(a.shortcutInput.Peek())
					})
				scInp.Style(s.Grow(1))
				ui.PrimaryButton("保存").OnClick(func() {
					a.saveShortcutSetting(a.shortcutInput.Peek())
				})
			})

			ui.Row().Style(s.Gap(5), s.Wrap(true), s.Align(s.Center)).Children(func() {
				ui.Text("预设：").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
				for _, preset := range view.PresetShortcuts {
					p := preset
					disp := FormatDisplayShortcut(p)
					renderFilterChip(disp, strings.EqualFold(strings.TrimSpace(curSC), p), func() {
						a.shortcutInput.Set(p)
						a.saveShortcutSetting(p)
					})
				}
			})

			if conflictErr != "" {
				ui.Text(sanitizeConflictMessageForOS(conflictErr)).Style(
					s.FontSize(11.5),
					s.FontWeight(s.Medium),
					s.TextColor(colorDanger),
				)
			}
		})
	}

	ui.Column().Style(s.Width(s.Fill), s.Gap(7), s.Padding(2, 4)).Children(func() {
		// 1. Pinned Top Compact Card: Software Version & Update
		a.renderUpdaterSettingsCard(upSt)

		// 2. Responsive 2-column grid on desktop (750px) so ALL settings fit without clipping!
		if narrow {
			renderThemeAndAutoResetCard()
			renderHotkeyCard()
		} else {
			ui.Row().Style(s.Width(s.Fill), s.Gap(7), s.Align(s.Stretch)).Children(func() {
				ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(renderThemeAndAutoResetCard)
				ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0))).Children(renderHotkeyCard)
			})
		}

		// 3. Behavior Switches Card (2×2 grid on desktop, strictly ui.Switch + ui.Watch!)
		renderSettingsCard("窗口与自动化偏好", func() {
			if narrow {
				ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
					ui.Switch(a.prefHideOnBlur, "失焦后自动收起窗口")
					ui.Switch(a.prefOpenAtLogin, "开机自动启动")
					ui.Switch(a.prefClipboardSense, "呼出时轻感知剪贴板内容")
					ui.Switch(a.prefAllowAnyWebFav, "收藏箱允许保存任意网页链接")
				})
			} else {
				ui.Row().Style(s.Width(s.Fill), s.Gap(12), s.Align(s.Start)).Children(func() {
					ui.Column().Style(s.Grow(1), s.Gap(6)).Children(func() {
						ui.Switch(a.prefHideOnBlur, "失焦后自动收起窗口")
						ui.Switch(a.prefClipboardSense, "呼出时轻感知剪贴板内容")
					})
					ui.Column().Style(s.Grow(1), s.Gap(6)).Children(func() {
						ui.Switch(a.prefOpenAtLogin, "开机自动启动")
						ui.Switch(a.prefAllowAnyWebFav, "收藏箱允许保存任意网页链接")
					})
				})
			}
		})
	})
}

func (a *App) renderUpdaterSettingsCard(st updater.State) {
	renderSettingsCard("版本与软件更新", func() {
		ui.Row().Style(
			s.Width(s.Fill),
			s.Align(s.Center),
			s.Justify(s.SpaceBetween),
			s.Wrap(true),
			s.Gap(8),
		).Children(func() {
			ui.Row().Style(s.Gap(8), s.Align(s.Center)).Children(func() {
				ui.Text("当前版本 v"+st.CurrentVersion).Style(
					s.FontSize(13),
					s.FontWeight(s.Semibold),
					s.TextColor(s.Palette.Text),
				)
				switch st.Phase {
				case updater.PhaseUpToDate:
					PillBadge("已是最新", "success")
				case updater.PhaseAvailable:
					PillBadge("发现新版本 v"+st.LatestVersion, "accent")
				case updater.PhaseDownloading:
					PillBadge("正在下载", "accent")
				case updater.PhaseReady:
					PillBadge("已下载就绪", "success")
				case updater.PhaseChecking:
					PillBadge("检查中…", "neutral")
				}
			})

			busy := st.Phase == updater.PhaseChecking || st.Phase == updater.PhaseDownloading
			checkLabel := "检查更新"
			if st.Phase == updater.PhaseChecking {
				checkLabel = "正在检查…"
			}

			ui.Row().Style(s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
				switch st.Phase {
				case updater.PhaseAvailable:
					if st.CanInAppInstall {
						ui.PrimaryButton("立即更新").OnClick(func() {
							a.triggerUpdateInstall()
						})
					}
				case updater.PhaseReady:
					ui.PrimaryButton("立即重启升级").OnClick(func() {
						if a.svc.Updater != nil {
							if err := a.svc.Updater.ApplyAndRelaunch(); err != nil {
								a.showError(err.Error())
							}
						}
					})
				}
				ui.Button(checkLabel).Disabled(busy).OnClick(func() {
					a.triggerManualUpdateCheck()
				})
				ui.Button("打开发布页").OnClick(func() {
					a.openUpdaterReleasePage()
				})
			})
		})

		if st.RolledBackFrom != "" {
			ui.Row().Style(
				s.Width(s.Fill),
				s.Padding(6, 8),
				s.Radius(6),
				s.Background(colorDangerSoftBg),
			).Children(func() {
				ui.Text(fmt.Sprintf("检测到上次升级 v%s 启动未完成，已自动回退至当前稳定版本", st.RolledBackFrom)).Style(
					s.FontSize(11.5),
					s.TextColor(colorDanger),
				)
			})
		}

		if st.Phase == updater.PhaseDownloading {
			pct := SafeProgressPercent(st.ProgressPercent, st.DownloadedBytes, st.TotalBytes)
			ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
				ui.ProgressBar(float64(pct) / 100.0).Style(s.Width(s.Fill))
				ui.Text(fmt.Sprintf("下载进度 %d%%", pct)).Style(
					s.FontSize(11),
					s.TextColor(s.Palette.TextMuted),
				)
			})
		}

		if strings.TrimSpace(st.ReleaseNotes) != "" &&
			(st.Phase == updater.PhaseAvailable || st.Phase == updater.PhaseDownloading || st.Phase == updater.PhaseReady) {
			ui.Text(st.ReleaseNotes).Style(
				s.FontSize(11.5),
				s.TextColor(s.Palette.TextMuted),
			)
		}

		if st.Error != "" {
			ui.Text(st.Error).Style(
				s.FontSize(11.5),
				s.TextColor(colorDanger),
			)
		}
	})
}

func (a *App) triggerManualUpdateCheck() {
	if a.svc.Updater == nil {
		return
	}
	a.runAsync(func() {
		st, err := a.svc.Updater.Check(a.bgCtx)
		a.postUI(func() {
			a.updateState.Set(st)
			if err == nil && st.Phase == updater.PhaseUpToDate {
				a.showReceipt("当前已是最新版本 v" + st.CurrentVersion)
			}
		})
	})
}

func (a *App) triggerUpdateInstall() {
	if a.svc.Updater == nil {
		return
	}
	a.runAsync(func() {
		st, err := a.svc.Updater.InstallOrOpenRelease(a.bgCtx)
		a.postUI(func() {
			a.updateState.Set(st)
			if err != nil {
				a.showError(err.Error())
			}
		})
	})
}

func (a *App) openUpdaterReleasePage() {
	if a.svc.Updater == nil {
		return
	}
	if err := a.svc.Updater.OpenReleasePage(); err != nil {
		a.showError(err.Error())
	}
}

func (a *App) applyThemePreference(mode string) {
	if a.svc.Settings != nil {
		if err := a.svc.Settings.SetTheme(mode); err != nil {
			a.showError(err.Error())
			return
		}
	}
	a.themeMode.Set(mode)
	a.notifyThemeApplied(mode)
	a.showReceipt("外观主题已切换")
}

func (a *App) saveShortcutSetting(rawShortcut string) {
	trimmed := strings.TrimSpace(rawShortcut)
	if a.svc.Settings == nil {
		return
	}
	v, err := a.svc.Settings.UpdateShortcut(trimmed)
	if err != nil {
		// Preserve all other settings states intact; only display the conflict/validation error.
		a.shortcutConflictMsg.Set(err.Error())
		return
	}
	a.shortcutInput.Set(v.Config.Shortcut)
	a.shortcutConflictMsg.Set("")
	a.notifyTraySync()
	a.showReceipt("全局快捷键已生效：" + FormatDisplayShortcut(v.Config.Shortcut))
}

func (a *App) applyAutoResetPreference(sec int) {
	if a.svc.Settings != nil {
		if err := a.svc.Settings.SetAutoResetSec(sec); err != nil {
			a.showError(err.Error())
			return
		}
	}
	a.prefAutoResetSec.Set(sec)
	a.showReceipt("自动回首页偏好已更新")
}

func renderSettingsCard(title string, content func()) {
	ui.Column().Style(
		s.Width(s.Fill),
		s.Padding(10, 12),
		s.Gap(7),
		s.Radius(10),
		s.Background(colorElevatedCard),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
	).Children(func() {
		ui.Text(title).Style(
			s.FontSize(11.5),
			s.FontWeight(s.Semibold),
			s.TextColor(s.Palette.TextMuted),
		)
		content()
	})
}

func renderFilterChip(label string, active bool, onClick func()) {
	bg := colorNeutralSoftBg
	fg := s.Palette.TextMuted
	borderCol := s.Transparent
	weight := s.Medium
	if active {
		bg = colorFocusSoftBg
		fg = colorFocusBlue
		borderCol = colorFocusSoftBg
		weight = s.Semibold
	}
	ui.Row().Style(
		s.Height(s.Px(24)),
		s.PaddingX(9),
		s.Radius(6),
		s.Background(bg),
		s.BorderWidth(1),
		s.BorderColor(borderCol),
		s.Hover(s.Background(colorRowActiveBg)),
		s.Align(s.Center),
		s.Cursor(s.CursorPointer),
		s.Shrink(0),
	).OnClick(onClick).Children(func() {
		ui.Text(label).Style(
			s.FontSize(11.5),
			s.FontWeight(weight),
			s.TextColor(fg),
			s.SingleLine(true),
		)
	})
}

func renderCompactActionChip(label string, active bool, onClick func()) {
	bg := colorNeutralSoftBg
	fg := s.Palette.Text
	borderCol := colorHairline
	if active {
		bg = colorFocusSoftBg
		fg = colorFocusBlue
		borderCol = colorFocusSoftBg
	}
	ui.Row().Style(
		s.Height(s.Px(24)),
		s.PaddingX(9),
		s.Radius(6),
		s.Background(bg),
		s.BorderWidth(1),
		s.BorderColor(borderCol),
		s.Hover(s.Background(colorRowActiveBg)),
		s.Align(s.Center),
		s.Cursor(s.CursorPointer),
		s.Shrink(0),
	).OnClick(onClick).Children(func() {
		ui.Text(label).Style(
			s.FontSize(11.5),
			s.FontWeight(s.Medium),
			s.TextColor(fg),
			s.SingleLine(true),
		)
	})
}

func shortenDisplayDir(dir string) string {
	clean := strings.TrimSpace(dir)
	if clean == "" {
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if clean == home {
			return "~"
		}
		if strings.HasPrefix(clean, home+string(filepath.Separator)) {
			clean = "~" + clean[len(home):]
		}
	}
	normalized := filepath.ToSlash(clean)
	parts := strings.Split(strings.Trim(normalized, "/"), "/")
	if !strings.HasPrefix(normalized, "~") && len(parts) > 2 {
		return "…/" + strings.Join(parts[len(parts)-2:], "/")
	}
	return normalized
}

func fileKindShortLabel(item filesearch.FileItem) string {
	if item.IsDir {
		return "夹"
	}
	ext := strings.TrimPrefix(strings.ToUpper(item.Ext), ".")
	if ext != "" {
		if len(ext) > 3 {
			return ext[:3]
		}
		return ext
	}
	return "文"
}

func formatCountWithCommas(n int) string {
	if n < 0 {
		return "0"
	}
	raw := strconv.Itoa(n)
	if len(raw) <= 3 {
		return raw
	}
	var b strings.Builder
	rem := len(raw) % 3
	if rem > 0 {
		b.WriteString(raw[:rem])
	}
	for i := rem; i < len(raw); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(raw[i : i+3])
	}
	return b.String()
}
