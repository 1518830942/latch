package nativeui

import (
	"fmt"
	"strings"

	"github.com/1518830942/latch/internal/pinyin"
	"github.com/1518830942/latch/internal/service/plugins"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (a *App) queryFilteredPlugins(rawQuery string) []plugins.PluginInfo {
	if a.svc.Plugins == nil {
		return nil
	}
	all := a.svc.Plugins.ListPlugins()
	trimmed := strings.TrimSpace(rawQuery)
	if trimmed == "" {
		return all
	}

	pq := pinyin.PrepareQuery(trimmed)
	if pq.Norm == "" {
		return all
	}

	out := make([]plugins.PluginInfo, 0, len(all))
	for _, p := range all {
		var combined strings.Builder
		combined.WriteString(p.Manifest.Name)
		combined.WriteByte(' ')
		combined.WriteString(p.Manifest.ID)
		combined.WriteByte(' ')
		combined.WriteString(p.Manifest.Description)
		for _, f := range p.Manifest.Features {
			combined.WriteByte(' ')
			combined.WriteString(f.Explain)
			for _, c := range f.Cmds {
				combined.WriteByte(' ')
				combined.WriteString(c)
			}
		}
		tok := pinyin.Build(combined.String())
		if _, ok := pinyin.MatchTokens(pq, tok); ok {
			out = append(out, p)
		}
	}
	return out
}

func (a *App) renderPluginsCenterView(q string, sel *ui.Selector[int]) {
	showInstallDrawer := a.drawerPluginInstall.Get()
	list := a.queryFilteredPlugins(q)

	ui.Row().Style(
		s.Width(s.Fill),
		s.PaddingX(6),
		s.PaddingY(4),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
	).Children(func() {
		ui.Text(fmt.Sprintf("已发现 %d 个插件扩展", len(list))).Style(
			s.FontSize(12),
			s.TextColor(s.Palette.TextMuted),
		)
		renderCompactActionChip("导入本地插件", showInstallDrawer, func() {
			a.drawerPluginInstall.Set(!a.drawerPluginInstall.Peek())
		})
	})

	if showInstallDrawer {
		a.renderPluginInstallDrawer()
	}

	SectionHeader("插件扩展", "回车打开已启用插件 · 动作面板支持启停与卸载")

	if len(list) == 0 {
		EmptyStateBox("未找到匹配的插件", "尝试更换关键词，或点击右上角「导入本地插件」安装新扩展")
		return
	}

	narrow := isCurrentWindowNarrow()
	for i := range list {
		p := list[i]
		rowIdx := i

		var cmdTriggers []string
		for _, f := range p.Manifest.Features {
			for _, c := range f.Cmds {
				if len(cmdTriggers) < 2 {
					cmdTriggers = append(cmdTriggers, "@"+c)
				}
			}
		}
		cmdHint := strings.Join(cmdTriggers, " ")

		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			a.executeListPrimaryAtIndex(rowIdx)
		}).Children(func() {
			PluginIconTile(p.Manifest.ID+" "+p.Manifest.Name, p.Enabled, 24)
			ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
				ui.Text(p.Manifest.Name).Style(
					primaryRowTitleStyle(p.Manifest.Name, s.Palette.Text, narrow, p.Manifest.Description != ""),
				)
				if !narrow && p.Manifest.Description != "" {
					ui.Text(p.Manifest.Description).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})
			if !narrow && cmdHint != "" {
				ui.Text(cmdHint).Style(
					s.FontSize(11.5),
					s.TextColor(colorTextSubtle),
					s.SingleLine(true),
					s.Shrink(0),
				)
			}
			if !p.IsBuiltin {
				PillBadge("外部", "receipt")
			}
			if !p.Enabled {
				PillBadge("已停用", "neutral")
			} else if !narrow {
				PillBadge("已启用", "success")
			}
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderPluginInstallDrawer() {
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
			ui.Text("导入本地插件目录（包含 plugin.json 与入口脚本）").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Button("取消").OnClick(func() {
				a.drawerPluginInstall.Set(false)
				a.focusSuperInput()
			})
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
			inp := CleanTextInput(a.pluginInstallDirInput, "输入本地插件目录路径并回车安装…").
				OnSubmit(func() {
					a.submitPluginInstall()
				})
			inp.AutoFocus()
			inp.Style(s.Grow(1))
			inp.OnKey(func(ev ui.KeyEvent) bool {
				if inp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})
			ui.PrimaryButton("安装插件").OnClick(func() {
				a.submitPluginInstall()
			})
		})
	})
}

func (a *App) submitPluginInstall() {
	srcDir := strings.TrimSpace(a.pluginInstallDirInput.Peek())
	if srcDir == "" || a.svc.Plugins == nil {
		return
	}
	info, err := a.svc.Plugins.InstallFromDir(srcDir)
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.pluginInstallDirInput.Set("")
	a.drawerPluginInstall.Set(false)
	a.rebuildAtIndexSnapshot()
	a.bumpDataRev()
	a.showReceipt("已安装插件：" + info.Manifest.Name)
	a.focusSuperInput()
}

func (a *App) buildPluginCenterActions(p plugins.PluginInfo) []ActionItem {
	var acts []ActionItem

	if p.Enabled {
		acts = append(acts,
			ActionItem{
				ID:       "open_plugin",
				Title:    "打开插件",
				Subtitle: p.Manifest.Name,
				Shortcut: "↵",
				Run: func() error {
					a.query.Set("")
					a.enterPlugin(p.Manifest.ID, "", "")
					return nil
				},
			},
			ActionItem{
				ID:       "reload_plugin",
				Title:    "重载插件",
				Subtitle: "重启插件沙箱实例并保留本地存储数据",
				Shortcut: FormatModShortcut("↵"),
				Run: func() error {
					if a.svc.Plugins == nil {
						return nil
					}
					_ = a.svc.Plugins.SetEnabled(p.Manifest.ID, false)
					if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, true); err != nil {
						return err
					}
					a.rebuildAtIndexSnapshot()
					a.bumpDataRev()
					a.showReceipt("已重载插件：" + p.Manifest.Name)
					return nil
				},
			},
			ActionItem{
				ID:       "disable_plugin",
				Title:    "停用插件",
				Subtitle: "暂停该插件命令响应并关闭其悬浮窗",
				Run: func() error {
					if a.svc.Plugins == nil {
						return nil
					}
					if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, false); err != nil {
						return err
					}
					a.rebuildAtIndexSnapshot()
					a.bumpDataRev()
					a.showReceipt("已停用插件：" + p.Manifest.Name)
					return nil
				},
			},
		)
	} else {
		acts = append(acts, ActionItem{
			ID:       "enable_plugin",
			Title:    "启用插件",
			Subtitle: p.Manifest.Name,
			Shortcut: "↵",
			Run: func() error {
				if a.svc.Plugins == nil {
					return nil
				}
				if err := a.svc.Plugins.SetEnabled(p.Manifest.ID, true); err != nil {
					return err
				}
				a.rebuildAtIndexSnapshot()
				a.bumpDataRev()
				a.showReceipt("已启用插件：" + p.Manifest.Name)
				return nil
			},
		})
	}

	if !p.IsBuiltin {
		acts = append(acts, ActionItem{
			ID:           "uninstall_plugin",
			Title:        "卸载外部插件",
			Subtitle:     "彻底删除该外部插件的安装文件与专属数据",
			Danger:       true,
			ConfirmTitle: "再按一次确认卸载",
			Run: func() error {
				if a.svc.Plugins == nil {
					return nil
				}
				if err := a.svc.Plugins.Uninstall(p.Manifest.ID); err != nil {
					return err
				}
				a.rebuildAtIndexSnapshot()
				a.bumpDataRev()
				a.showReceipt("已卸载插件：" + p.Manifest.Name)
				return nil
			},
		})
	}

	return acts
}

func (a *App) renderRunningPluginView(pSel *ui.Selector[int]) {
	runPID := a.runningPluginID.Get()
	pv := a.activePluginView.Get()

	title := strings.TrimSpace(pv.Title)
	if title == "" {
		title = runPID
	}

	ui.Column().Style(
		s.Width(s.Fill),
		s.Gap(8),
		s.Padding(4, 6),
	).Children(func() {
		// 1. Sleek plugin toolbar with leading vector badge, status, and compact action chips
		ui.Row().Style(
			s.Width(s.Fill),
			s.Gap(8),
			s.Wrap(true),
			s.Align(s.Center),
			s.Justify(s.SpaceBetween),
		).Children(func() {
			ui.Row().Style(s.Gap(8), s.Align(s.Center), s.Grow(1), s.MinWidth(s.Px(0))).Children(func() {
				PluginIconTile(runPID+" "+title, true, 24)
				ui.Text(title).Style(
					s.FontSize(13.5),
					s.FontWeight(s.Semibold),
					s.TextColor(s.Palette.Text),
					s.SingleLine(true),
				)
				if strings.TrimSpace(pv.Status) != "" {
					ui.Text(pv.Status).Style(
						s.FontSize(11.5),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})

			if len(pv.Actions) > 0 {
				ui.Row().Style(s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
					for _, rawAct := range pv.Actions {
						act := rawAct
						renderCompactActionChip(act.Label, act.Primary, func() {
							a.dispatchPluginAction(runPID, act.ID, "")
						})
					}
				})
			}
		})

		// 2. Optional top Banner (e.g. active Bilibili music playback queue strip)
		if pv.Banner != nil && strings.TrimSpace(pv.Banner.Text) != "" {
			banner := *pv.Banner
			ui.Row().Style(
				s.Width(s.Fill),
				s.Padding(6, 10),
				s.Gap(8),
				s.Radius(8),
				s.Background(colorFocusSoftBg),
				s.Align(s.Center),
				s.Justify(s.SpaceBetween),
			).Children(func() {
				VectorIcon(svgMusic, 13.5, colorFocusBlue)
				ui.Text(banner.Text).Style(
					s.FontSize(12),
					s.FontWeight(s.Medium),
					s.TextColor(colorFocusBlue),
					s.Grow(1),
					s.SingleLine(true),
				)
				if banner.ActionID != "" && banner.ActionLabel != "" {
					renderCompactActionChip(banner.ActionLabel, false, func() {
						a.dispatchPluginAction(runPID, banner.ActionID, "")
					})
				}
			})
		}

		// 3. Optional plugin Search bar & hot-word capsules (zero browser blue box!)
		if pv.Search != nil {
			spec := *pv.Search
			btnLabel := strings.TrimSpace(spec.ButtonLabel)
			if btnLabel == "" {
				btnLabel = "搜索"
			}
			ui.Column().Style(s.Width(s.Fill), s.Gap(6)).Children(func() {
				ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
					ui.Row().Style(
						s.Grow(1),
						s.MinHeight(s.Px(32)),
						s.PaddingX(10),
						s.Gap(8),
						s.Radius(8),
						s.Background(colorInputSurface),
						s.BorderWidth(1),
						s.BorderColor(colorHairline),
						s.Align(s.Center),
					).Children(func() {
						VectorIcon(svgSearch, 14, s.Palette.TextMuted)
						sInp := ui.TextInputBase(a.pluginSearchText).
							Placeholder(spec.Placeholder).
							OnSubmit(func() {
								a.dispatchPluginSearch(runPID, a.pluginSearchText.Peek())
							})
						sInp.AutoFocus()
						sInp.Style(
							s.Grow(1),
							s.FontSize(13),
							s.TextColor(s.Palette.Text),
							s.Background(s.Transparent),
						)
						sInp.OnKey(func(ev ui.KeyEvent) bool {
							if sInp.Composing() {
								return false
							}
							return a.HandleKeyEvent(ev, keySourcePluginInput)
						})
					})
					ui.PrimaryButton(btnLabel).OnClick(func() {
						a.dispatchPluginSearch(runPID, a.pluginSearchText.Peek())
					})
				})

				if len(spec.Chips) > 0 {
					ui.Row().Style(s.Gap(5), s.Wrap(true), s.Align(s.Center)).Children(func() {
						for _, rawChip := range spec.Chips {
							kw := rawChip
							renderFilterChip(kw, false, func() {
								a.pluginSearchText.Set(kw)
								a.dispatchPluginSearch(runPID, kw)
							})
						}
					})
				}
			})
		}

		// 4. Optional multi-line note Editor (borderless Raycast Quick Note pad, zero bright blue box!)
		if pv.Editor != nil {
			edSpec := *pv.Editor
			ta := ui.TextAreaBase(a.pluginEditorText).
				Placeholder(edSpec.Placeholder).
				Lines(10, 16)
			ta.AutoFocus()
			ta.Style(
				s.Width(s.Fill),
				s.Padding(10, 12),
				s.Radius(9),
				s.Background(colorInputSurface),
				s.BorderWidth(1),
				s.BorderColor(colorHairline),
				s.Focused(s.BorderColor(s.Palette.BorderStrong)),
				s.FontSize(13.5),
				s.LineHeight(1.55),
				s.TextColor(s.Palette.Text),
			)
			ta.OnChange(func() {
				a.dispatchPluginEditorInput(runPID, a.pluginEditorText.Peek())
			})
			ta.OnKey(func(ev ui.KeyEvent) bool {
				if ta.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourcePluginInput)
			})
		}

		// 5. Plugin structured list items
		if len(pv.Items) > 0 {
			for i := range pv.Items {
				it := pv.Items[i]
				rowIdx := i
				ui.Row().Style(
					ReactiveFlatRowStyle(pSel, rowIdx),
					s.Gap(10),
					s.Align(s.Center),
				).Children(func() {
					a.ImageOrAvatar(it.CoverURL, 34, 6, it.Title, false)
					ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
						ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
							ui.Text(it.Title).Style(
								s.FontSize(13),
								s.FontWeight(s.Medium),
								s.TextColor(s.Palette.Text),
								s.SingleLine(true),
							)
							if it.Badge != "" {
								PillBadge(it.Badge, "neutral")
							}
						})
						if it.Subtitle != "" {
							ui.Text(it.Subtitle).Style(
								s.FontSize(11.5),
								s.TextColor(s.Palette.TextMuted),
								s.SingleLine(true),
							)
						}
					})

					if len(it.Actions) > 0 {
						ui.Row().Style(s.Gap(5), s.Shrink(0), s.Align(s.Center)).Children(func() {
							for _, rawAct := range it.Actions {
								act := rawAct
								renderCompactActionChip(act.Label, act.Primary, func() {
									a.dispatchPluginAction(runPID, act.ID, it.ID)
								})
							}
						})
					}
				})
			}
		} else if pv.Editor == nil {
			emptyTitle := pv.EmptyTitle
			if strings.TrimSpace(emptyTitle) == "" {
				emptyTitle = "暂无内容"
			}
			EmptyStateBox(emptyTitle, pv.EmptySub)
		}
	})
}

func (a *App) dispatchPluginSearch(pluginID, kw string) {
	if a.svc.Plugins == nil || pluginID == "" {
		return
	}
	a.runAsync(func() {
		v, err := a.svc.Plugins.DispatchSearch(pluginID, kw)
		a.postUI(func() {
			if err != nil {
				a.showError(err.Error())
				return
			}
			if a.runningPluginID.Peek() == pluginID {
				a.applyPluginViewToSignals(v)
			}
		})
	})
}

func (a *App) dispatchPluginEditorInput(pluginID, val string) {
	if a.svc.Plugins == nil || pluginID == "" {
		return
	}
	v, err := a.svc.Plugins.DispatchInput(pluginID, val)
	if err != nil {
		a.showError(err.Error())
		return
	}
	if a.runningPluginID.Peek() == pluginID && v.Status != "" {
		cur := a.activePluginView.Peek()
		cur.Status = v.Status
		if cur.Editor != nil {
			edCopy := *cur.Editor
			edCopy.Value = val
			cur.Editor = &edCopy
		}
		a.activePluginView.Set(cur)
	}
}

func (a *App) dispatchPluginAction(pluginID, actionID, itemID string) {
	if a.svc.Plugins == nil || pluginID == "" || actionID == "" {
		return
	}
	v, err := a.svc.Plugins.DispatchAction(pluginID, actionID, itemID)
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.bumpDataRev()
	if a.runningPluginID.Peek() == pluginID {
		a.applyPluginViewToSignals(v)
	}
}
