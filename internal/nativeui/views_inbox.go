package nativeui

import (
	"errors"
	"fmt"
	"strings"

	"github.com/1518830942/mybox/internal/netutil"
	"github.com/1518830942/mybox/internal/service/favorites"
	"github.com/1518830942/mybox/internal/service/todo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	"github.com/egoist/mygo/ui"
)

func (a *App) queryTodoSummary(q string) todo.Summary {
	if a.svc.Todo == nil {
		return todo.Summary{}
	}
	sum, _ := a.svc.Todo.List(a.todoStatusFilter.Peek(), strings.TrimSpace(q))
	return sum
}

func (a *App) toggleTodoWithUndo(todoID string) {
	if a.svc.Todo == nil || strings.TrimSpace(todoID) == "" {
		return
	}
	updated, err := a.svc.Todo.Toggle(todoID)
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.pushUndo(undoEntry{
		kind:   undoTodoToggle,
		todoID: updated.ID,
	})
	a.bumpDataRev()
	if updated.Status == todo.StatusDone {
		a.showReceipt(fmt.Sprintf("已完成待办（%s 撤销）", FormatModShortcut("Z")))
	} else {
		a.showReceipt("已标回待办")
	}
}

func (a *App) addTodoFromClipboardAction() {
	if a.svc.Todo == nil {
		return
	}
	item, err := a.svc.Todo.AddFromClipboard("")
	if errors.Is(err, todo.ErrEmptyClipboard) {
		// Fallback to UI Context clipboard when running inside headless Tester with SetClipboard/SetClipboardData.
		if ctx := a.activeUICtx(); ctx != nil {
			d := ctx.Clipboard().Data(transfer.FileList, transfer.URIList, transfer.Text, transfer.PNG)
			if files, fErr := d.Files(); fErr == nil && len(files) > 0 {
				item, err = a.svc.Todo.AddFiles(files, "", "")
			} else if txt := strings.TrimSpace(ctx.Clipboard().Text()); txt != "" {
				if netutil.IsValidHTTPURL(txt) {
					var tid string
					tid, err = a.svc.Todo.CreateTodoWithURL(txt, "", "clipboard", txt, "", txt)
					if err == nil {
						item, err = a.svc.Todo.Get(tid)
					}
				} else {
					item, err = a.svc.Todo.Add(txt, "", "clipboard", "")
				}
			} else if pngBytes, pErr := d.Read(transfer.PNG); pErr == nil && len(pngBytes) > 0 {
				item, err = a.svc.Todo.Add("剪贴板截图", "", "clipboard", "")
				if err == nil {
					_, err = a.svc.Todo.AttachImageBytes(item.ID, "剪贴板截图.png", pngBytes)
					if err == nil {
						item, _ = a.svc.Todo.Get(item.ID)
					}
				}
			}
		}
	}

	if err != nil {
		a.showError(err.Error())
		return
	}
	a.bumpDataRev()
	a.showReceipt("已从剪贴板创建待办：" + truncateValidRunes(item.Title, 20))
}

func (a *App) renderTodoView(q string, sel *ui.Selector[int]) {
	curFilter := a.todoStatusFilter.Get()
	attachTodoID := a.drawerTodoAttachID.Get()

	var sum todo.Summary
	if a.svc.Todo != nil {
		sum, _ = a.svc.Todo.List(curFilter, strings.TrimSpace(q))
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
			renderFilterChip(fmt.Sprintf("待办 (%d)", sum.TodoCount), curFilter == todo.StatusTodo, func() {
				a.todoStatusFilter.Set(todo.StatusTodo)
				a.selectedIdx.Set(0)
			})
			renderFilterChip(fmt.Sprintf("已完成 (%d)", sum.DoneCount), curFilter == todo.StatusDone, func() {
				a.todoStatusFilter.Set(todo.StatusDone)
				a.selectedIdx.Set(0)
			})
			renderFilterChip("全部", curFilter == "all" || curFilter == "", func() {
				a.todoStatusFilter.Set("all")
				a.selectedIdx.Set(0)
			})
		})

		renderCompactActionChip("从剪贴板一键加待办", false, func() {
			a.addTodoFromClipboardAction()
		})
	})

	SectionHeader("待办清单", "回车切换完成 · 支持截图预览与文件挂载")

	trimmedQ := strings.TrimSpace(q)
	if len(sum.Items) == 0 {
		if trimmedQ != "" {
			ui.Row().Style(
				ReactiveFlatRowStyle(sel, 0),
				s.Cursor(s.CursorPointer),
			).OnClick(func() {
				a.executeCurrentPrimaryAction()
			}).Children(func() {
				TintedIconTile(svgPlus, 24, 6, 14, "green")
				ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
					ui.Text(fmt.Sprintf("将「%s」新建为一条待办事项", trimmedQ)).Style(
						s.FontSize(13.5),
						s.FontWeight(s.Medium),
						s.TextColor(s.Palette.Text),
						s.SingleLine(true),
					)
				})
				ui.Text("新建").Style(
					s.FontSize(11.5),
					s.TextColor(colorTextSubtle),
					s.Shrink(0),
				)
				ReactiveKeycap(sel, 0, "↵", "↵")
			})
			return
		}
		EmptyStateBox("暂无待办事项", "在顶部输入框敲入文字按 ↵ 新建，或粘贴截图 / 拖入文件一步入库")
		return
	}

	narrow := isCurrentWindowNarrow()
	for i := range sum.Items {
		item := sum.Items[i]
		rowIdx := i
		isDone := item.Status == todo.StatusDone

		checkSVG := svgCircle
		checkColor := s.Palette.TextMuted
		titleColor := s.Palette.Text
		if isDone {
			checkSVG = svgCheckCircle
			checkColor = colorSuccess
			titleColor = s.Palette.TextMuted
		}
		hasAtts := len(item.Attachments) > 0
		note := strings.TrimSpace(item.Note)

		ui.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
			ui.Row().Style(
				ReactiveFlatRowStyle(sel, rowIdx),
				s.Cursor(s.CursorPointer),
			).OnClick(func() {
				a.selectedIdx.Set(rowIdx)
				a.toggleTodoWithUndo(item.ID)
			}).Children(func() {
				ui.Row().Style(
					s.Width(s.Px(22)),
					s.Height(s.Px(22)),
					s.Align(s.Center),
					s.Justify(s.Center),
					s.Shrink(0),
				).Children(func() {
					VectorIcon(checkSVG, 17, checkColor)
				})

				if !hasAtts {
					ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
						ui.Text(item.Title).Style(
							primaryRowTitleStyle(item.Title, titleColor, narrow, note != ""),
						)
						if !narrow && note != "" {
							ui.Text(note).Style(
								s.FontSize(12),
								s.TextColor(s.Palette.TextMuted),
								s.SingleLine(true),
							)
						}
					})
				} else {
					ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(4)).Children(func() {
						ui.Row().Style(s.Gap(8), s.Align(s.Center)).Children(func() {
							ui.Text(item.Title).Style(
								primaryRowTitleStyle(item.Title, titleColor, narrow, note != ""),
							)
							if !narrow && note != "" {
								ui.Text(note).Style(
									s.FontSize(12),
									s.TextColor(s.Palette.TextMuted),
									s.SingleLine(true),
								)
							}
						})
						a.renderTodoInlineAttachments(item)
					})
				}

				ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
			})

			if attachTodoID == item.ID {
				a.renderTodoAttachDrawer(item)
			}
		})
	}
}

func (a *App) renderTodoInlineAttachments(item todo.Item) {
	ui.Row().Style(
		s.Gap(6),
		s.Wrap(true),
		s.Align(s.Center),
	).Children(func() {
		for _, rawAtt := range item.Attachments {
			att := rawAtt
			if att.Kind == todo.KindImage && !att.Missing && att.PreviewURL != "" {
				ui.Row().Style(
					s.Padding(3),
					s.Gap(5),
					s.Radius(6),
					s.Background(colorNeutralSoftBg),
					s.Align(s.Center),
				).Children(func() {
					ui.Row().Style(
						s.Gap(5),
						s.Align(s.Center),
						s.Cursor(s.CursorPointer),
					).OnClick(func() {
						a.openLightbox(att)
					}).Children(func() {
						a.ImageOrAvatar(att.PreviewURL, 30, 5, att.Label, true)
						ui.Text(truncateValidRunes(att.Label, 18)).Style(
							s.FontSize(11),
							s.TextColor(s.Palette.Text),
							s.SingleLine(true),
						)
					})
					a.renderDetachMiniButton(item.ID, att.ID)
				})
				continue
			}

			bg := colorNeutralSoftBg
			fg := s.Palette.TextMuted
			displayLabel := truncateValidRunes(att.Label, 22)
			if att.Missing {
				bg = colorDangerSoftBg
				fg = colorDanger
				displayLabel = "[已缺失] " + displayLabel
			} else if att.Kind == todo.KindURL {
				fg = colorFocusBlue
			}

			ui.Row().Style(
				s.Height(s.Px(22)),
				s.PaddingX(7),
				s.Gap(4),
				s.Radius(6),
				s.Background(bg),
				s.Align(s.Center),
			).Children(func() {
				ui.Row().Style(s.Cursor(s.CursorPointer)).OnClick(func() {
					if a.svc.Todo == nil {
						return
					}
					if err := a.svc.Todo.OpenAttachment(att); err != nil {
						a.showError(err.Error())
					}
				}).Children(func() {
					ui.Text(displayLabel).Style(
						s.FontSize(11),
						s.FontWeight(s.Medium),
						s.TextColor(fg),
						s.SingleLine(true),
					)
				})
				a.renderDetachMiniButton(item.ID, att.ID)
			})
		}
	})
}

func (a *App) renderDetachMiniButton(todoID, attID string) {
	ui.Row().Style(
		s.PaddingX(3),
		s.Align(s.Center),
		s.Cursor(s.CursorPointer),
	).Label("移除附件").OnClick(func() {
		if a.svc.Todo == nil {
			return
		}
		if err := a.svc.Todo.RemoveAttachment(todoID, attID); err != nil {
			a.showError(err.Error())
			return
		}
		a.bumpDataRev()
		a.showReceipt("已移除附件")
	}).Children(func() {
		VectorIcon(svgX, 11, s.Palette.TextMuted)
	})
}

func (a *App) renderTodoAttachDrawer(item todo.Item) {
	ui.Row().Style(
		s.Width(s.Fill),
		s.Padding(8, 10),
		s.Gap(6),
		s.Radius(10),
		s.Background(colorElevatedCard),
		s.BorderWidth(1),
		s.BorderColor(colorHairline),
		s.Align(s.Center),
	).Children(func() {
		inp := CleanTextInput(a.todoAttachInput, "输入本地文件路径或 https:// 网页链接并回车挂载…").
			OnSubmit(func() {
				a.submitTodoAttach(item.ID)
			})
		inp.AutoFocus()
		inp.Style(s.Grow(1))
		inp.OnKey(func(ev ui.KeyEvent) bool {
			if inp.Composing() {
				return false
			}
			return a.HandleKeyEvent(ev, keySourceDrawerInput)
		})
		ui.PrimaryButton("挂载").OnClick(func() {
			a.submitTodoAttach(item.ID)
		})
		ui.Button("取消").OnClick(func() {
			a.drawerTodoAttachID.Set("")
			a.focusSuperInput()
		})
	})
}

func (a *App) submitTodoAttach(todoID string) {
	target := strings.TrimSpace(a.todoAttachInput.Peek())
	if target == "" || a.svc.Todo == nil {
		return
	}
	var err error
	if netutil.IsValidHTTPURL(target) {
		_, err = a.svc.Todo.AttachURL(todoID, "", target)
	} else {
		_, err = a.svc.Todo.AttachPath(todoID, target)
	}
	if err != nil {
		a.showError(err.Error())
		return
	}
	a.todoAttachInput.Set("")
	a.drawerTodoAttachID.Set("")
	a.bumpDataRev()
	a.showReceipt("已挂载待办附件")
	a.focusSuperInput()
}

func (a *App) buildTodoActions(item todo.Item) []ActionItem {
	toggleLabel := "标记为已完成"
	if item.Status == todo.StatusDone {
		toggleLabel = "标回待办"
	}

	acts := []ActionItem{
		{
			ID:       "toggle",
			Title:    toggleLabel,
			Subtitle: item.Title,
			Shortcut: "↵",
			Run: func() error {
				a.toggleTodoWithUndo(item.ID)
				return nil
			},
		},
	}

	for _, rawAtt := range item.Attachments {
		att := rawAtt
		if att.Kind == todo.KindImage && !att.Missing && att.PreviewURL != "" {
			acts = append(acts, ActionItem{
				ID:       "lightbox_" + att.ID,
				Title:    "查看大图：" + att.Label,
				Subtitle: att.Target,
				Run: func() error {
					a.openLightbox(att)
					return nil
				},
			})
		}
		acts = append(acts, ActionItem{
			ID:       "open_att_" + att.ID,
			Title:    "打开附件：" + att.Label,
			Subtitle: att.Target,
			Run: func() error {
				if a.svc.Todo == nil {
					return nil
				}
				return a.svc.Todo.OpenAttachment(att)
			},
		})
		if att.Kind == todo.KindFile || att.Kind == todo.KindImage {
			acts = append(acts, ActionItem{
				ID:       "reveal_att_" + att.ID,
				Title:    RevealInFolderLabel() + "：" + att.Label,
				Subtitle: att.Target,
				Run: func() error {
					if a.svc.Todo == nil {
						return nil
					}
					return a.svc.Todo.RevealAttachment(att)
				},
			})
		}
	}

	acts = append(acts,
		ActionItem{
			ID:       "attach",
			Title:    "挂载文件或链接…",
			Subtitle: "为该待办关联本地文档、图片或网页链接",
			Run: func() error {
				a.todoAttachInput.Set("")
				a.drawerTodoAttachID.Set(item.ID)
				return nil
			},
		},
		ActionItem{
			ID:       "copy_todo",
			Title:    "复制内容",
			Subtitle: item.Title,
			Run: func() error {
				txt := item.Title
				if strings.TrimSpace(item.Note) != "" {
					txt += "\n" + item.Note
				}
				a.writeTextToClipboard(txt)
				a.showReceipt("已复制待办内容")
				return nil
			},
		},
		ActionItem{
			ID:       "delete_todo",
			Title:    "删除待办",
			Subtitle: fmt.Sprintf("删除后 7 秒内可按 %s 无损恢复", FormatModShortcut("Z")),
			Shortcut: FormatModShortcut("⌫"),
			Run: func() error {
				if a.svc.Todo == nil {
					return nil
				}
				snap, err := a.svc.Todo.Delete(item.ID)
				if err != nil {
					return err
				}
				a.pushUndo(undoEntry{
					kind:     undoTodoDelete,
					todoSnap: snap,
				})
				a.bumpDataRev()
				a.showReceipt(fmt.Sprintf("已删除待办（按 %s 撤销）", FormatModShortcut("Z")))
				return nil
			},
		},
	)

	return acts
}

func (a *App) currentFavoritesFilter(q string) favorites.ListFilter {
	return favorites.ListFilter{
		Status:   a.favStatusFilter.Peek(),
		Platform: a.favPlatformFilter.Peek(),
		Query:    strings.TrimSpace(q),
	}
}

func (a *App) queryFavoritesResult(q string) favorites.ListResult {
	if a.svc.Favorites == nil {
		return favorites.ListResult{}
	}
	res, _ := a.svc.Favorites.List(a.currentFavoritesFilter(q))
	return res
}

func (a *App) renderFavoritesView(q string, sel *ui.Selector[int]) {
	curStatus := a.favStatusFilter.Get()
	curPlatform := a.favPlatformFilter.Get()
	showImportDrawer := a.drawerFavImport.Get()

	var res favorites.ListResult
	if a.svc.Favorites != nil {
		res, _ = a.svc.Favorites.List(favorites.ListFilter{
			Status:   curStatus,
			Platform: curPlatform,
			Query:    strings.TrimSpace(q),
		})
	}

	// Row 1: Status pills + Paste/Import drawer toggle
	ui.Row().Style(
		s.Width(s.Fill),
		s.PaddingX(6),
		s.PaddingY(3),
		s.Gap(6),
		s.Wrap(true),
		s.Align(s.Center),
		s.Justify(s.SpaceBetween),
	).Children(func() {
		ui.Row().Style(s.Gap(4), s.Wrap(true), s.Align(s.Center)).Children(func() {
			renderFilterChip(fmt.Sprintf("未看 (%d)", res.UnreadCount), curStatus == favorites.StatusUnread, func() {
				a.favStatusFilter.Set(favorites.StatusUnread)
				a.selectedIdx.Set(0)
			})
			renderFilterChip(fmt.Sprintf("积灰提醒 (%d)", res.DustyCount), curStatus == favorites.FilterStatusDusty, func() {
				a.favStatusFilter.Set(favorites.FilterStatusDusty)
				a.selectedIdx.Set(0)
			})
			renderFilterChip(fmt.Sprintf("已看 (%d)", res.ReadCount), curStatus == favorites.StatusRead, func() {
				a.favStatusFilter.Set(favorites.StatusRead)
				a.selectedIdx.Set(0)
			})
			renderFilterChip("全部", curStatus == favorites.FilterStatusAll || curStatus == "", func() {
				a.favStatusFilter.Set(favorites.FilterStatusAll)
				a.selectedIdx.Set(0)
			})
		})

		renderCompactActionChip("粘贴口令 / 导入书签", showImportDrawer, func() {
			a.drawerFavImport.Set(!a.drawerFavImport.Peek())
		})
	})

	// Row 2: Platform pills
	platforms := []struct {
		label string
		val   string
	}{
		{"全部平台", ""},
		{"抖音", netutil.PlatformDouyin},
		{"知乎", netutil.PlatformZhihu},
		{"小红书", netutil.PlatformXiaohongshu},
		{"其他", netutil.PlatformOther},
	}
	ui.Row().Style(
		s.Width(s.Fill),
		s.PaddingX(6),
		s.PaddingY(2),
		s.Gap(4),
		s.Wrap(true),
		s.Align(s.Center),
	).Children(func() {
		for _, pf := range platforms {
			p := pf
			renderFilterChip(p.label, curPlatform == p.val, func() {
				a.favPlatformFilter.Set(p.val)
				a.selectedIdx.Set(0)
			})
		}
	})

	if showImportDrawer {
		a.renderFavoritesImportDrawer()
	}

	SectionHeader("收藏箱", fmt.Sprintf("%d 条", len(res.Items)))

	if len(res.Items) == 0 {
		EmptyStateBox("当前筛选下暂无收藏内容", "直接将抖音、知乎、小红书分享口令粘贴到顶部输入框按回车即可入库")
		return
	}

	narrow := isCurrentWindowNarrow()
	for i := range res.Items {
		item := res.Items[i]
		rowIdx := i
		platLabel := favPlatformShortName(item.Platform)
		platTone := "neutral"
		iconTone := "neutral"
		if item.Status == favorites.StatusUnread {
			platTone = "accent"
			switch item.Platform {
			case netutil.PlatformDouyin:
				iconTone = "rose"
			case netutil.PlatformZhihu:
				iconTone = "blue"
			case netutil.PlatformXiaohongshu:
				iconTone = "rose"
			default:
				iconTone = "cyan"
			}
		}

		inlineMeta := strings.TrimSpace(item.Note)
		if inlineMeta == "" && item.Author != "" {
			inlineMeta = item.Author
		}

		ui.Row().Style(
			ReactiveFlatRowStyle(sel, rowIdx),
			s.Cursor(s.CursorPointer),
		).OnClick(func() {
			a.selectedIdx.Set(rowIdx)
			if a.svc.Favorites != nil {
				if err := a.svc.Favorites.Open(item.ID); err != nil {
					a.showError(err.Error())
					return
				}
				a.bumpDataRev()
			}
		}).Children(func() {
			TintedIconTile(svgBookmark, 24, 6, 13.5, iconTone)
			ui.Row().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(8), s.Align(s.Center)).Children(func() {
				ui.Text(item.Title).Style(
					primaryRowTitleStyle(item.Title, s.Palette.Text, narrow, inlineMeta != ""),
				)
				if !narrow && inlineMeta != "" {
					ui.Text(inlineMeta).Style(
						s.FontSize(12),
						s.TextColor(s.Palette.TextMuted),
						s.SingleLine(true),
					)
				}
			})
			// Restrained 7-day dusty indicator: shown strictly when unread >= 7 days.
			if item.IsDusty {
				PillBadge(fmt.Sprintf("已放 %d 天", item.DaysIdle), "dusty")
			}
			if !narrow {
				PillBadge(platLabel, platTone)
			}
			ReactiveKeycap(sel, rowIdx, FormatIndexShortcut(rowIdx), "↵")
		})
	}
}

func (a *App) renderFavoritesImportDrawer() {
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
			ui.Text("收藏分享口令或导入浏览器书签 HTML").Style(s.FontSize(12), s.FontWeight(s.Semibold))
			ui.Button("收起").OnClick(func() {
				a.drawerFavImport.Set(false)
				a.focusSuperInput()
			})
		})

		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Wrap(true), s.Align(s.Center)).Children(func() {
			pasteInp := CleanTextInput(a.favPasteInput, "粘贴抖音 / 知乎 / 小红书分享口令或网页链接…").
				OnSubmit(func() {
					a.submitFavoritePaste()
				})
			pasteInp.Style(s.Grow(1), s.MinWidth(s.Px(180)))
			pasteInp.OnKey(func(ev ui.KeyEvent) bool {
				if pasteInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			noteInp := CleanTextInput(a.favNoteInput, "备注（可选）").
				OnSubmit(func() {
					a.submitFavoritePaste()
				})
			noteInp.Style(s.Width(s.Px(140)))
			noteInp.OnKey(func(ev ui.KeyEvent) bool {
				if noteInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			ui.PrimaryButton("加入收藏").OnClick(func() {
				a.submitFavoritePaste()
			})
		})

		Hairline()

		ui.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
			htmlInp := CleanTextInput(a.favBookmarkPathInput, "输入浏览器导出的书签 HTML 文件本地路径…").
				OnSubmit(func() {
					a.submitFavoriteBookmarkImport()
				})
			htmlInp.Style(s.Grow(1))
			htmlInp.OnKey(func(ev ui.KeyEvent) bool {
				if htmlInp.Composing() {
					return false
				}
				return a.HandleKeyEvent(ev, keySourceDrawerInput)
			})

			ui.Button("导入书签 HTML").OnClick(func() {
				a.submitFavoriteBookmarkImport()
			})
		})
	})
}

func (a *App) submitFavoritePaste() {
	rawText := strings.TrimSpace(a.favPasteInput.Peek())
	note := strings.TrimSpace(a.favNoteInput.Peek())
	if rawText == "" || a.svc.Favorites == nil {
		return
	}
	allowOther := a.currentSettingsConfig().AllowAnyWebFav
	a.favPasteInput.Set("")
	a.favNoteInput.Set("")
	a.drawerFavImport.Set(false)

	a.runAsync(func() {
		sum, _, err := a.svc.Favorites.AddFromText(rawText, note, allowOther)
		a.postUI(func() {
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.bumpDataRev()
			a.showReceipt(fmt.Sprintf("收藏完成：新增 %d，更新 %d，去重跳过 %d", sum.Added, sum.Updated, sum.Skipped))
		})
	})
}

func (a *App) submitFavoriteBookmarkImport() {
	filePath := strings.TrimSpace(a.favBookmarkPathInput.Peek())
	if filePath == "" || a.svc.Favorites == nil {
		return
	}
	allowOther := a.currentSettingsConfig().AllowAnyWebFav
	a.favBookmarkPathInput.Set("")
	a.drawerFavImport.Set(false)

	a.runAsync(func() {
		sum, err := a.svc.Favorites.ImportBookmarksFile(filePath, allowOther)
		a.postUI(func() {
			if err != nil {
				a.showError(err.Error())
				return
			}
			a.bumpDataRev()
			a.showReceipt(fmt.Sprintf("书签导入完成：新增 %d，跳过 %d", sum.Added, sum.Skipped))
		})
	})
}

func (a *App) buildFavoriteActions(item favorites.Item) []ActionItem {
	markTitle := "标为已看"
	targetStatus := favorites.StatusRead
	if item.Status == favorites.StatusRead {
		markTitle = "标回未看"
		targetStatus = favorites.StatusUnread
	}

	return []ActionItem{
		{
			ID:       "open_read",
			Title:    "打开并标为已看",
			Subtitle: item.URL,
			Shortcut: "↵",
			Run: func() error {
				if a.svc.Favorites == nil {
					return nil
				}
				if err := a.svc.Favorites.Open(item.ID); err != nil {
					return err
				}
				a.bumpDataRev()
				return nil
			},
		},
		{
			ID:       "open_keep_unread",
			Title:    "仅打开（保留未看状态）",
			Subtitle: item.URL,
			Shortcut: FormatModShortcut("↵"),
			Run: func() error {
				if a.svc.Favorites == nil {
					return nil
				}
				return a.svc.Favorites.OpenKeepUnread(item.ID)
			},
		},
		{
			ID:       "toggle_status",
			Title:    markTitle,
			Subtitle: item.Title,
			Run: func() error {
				if a.svc.Favorites == nil {
					return nil
				}
				if err := a.svc.Favorites.MarkStatus(item.ID, targetStatus); err != nil {
					return err
				}
				a.bumpDataRev()
				a.showReceipt("已更新收藏状态")
				return nil
			},
		},
		{
			ID:       "to_todo",
			Title:    "一键转入待办",
			Subtitle: "携带原始链接转为可执行待办事项",
			Run: func() error {
				if a.svc.Favorites == nil {
					return nil
				}
				if _, err := a.svc.Favorites.ConvertToTodo(item.ID); err != nil {
					return err
				}
				a.bumpDataRev()
				a.showReceipt("已转入极简待办清单")
				return nil
			},
		},
		{
			ID:       "copy_url",
			Title:    "复制链接",
			Subtitle: item.URL,
			Run: func() error {
				a.writeTextToClipboard(item.URL)
				a.showReceipt("已复制收藏链接")
				return nil
			},
		},
		{
			ID:       "delete_fav",
			Title:    "删除收藏",
			Subtitle: fmt.Sprintf("删除后 7 秒内可按 %s 无损恢复", FormatModShortcut("Z")),
			Shortcut: FormatModShortcut("⌫"),
			Run: func() error {
				if a.svc.Favorites == nil {
					return nil
				}
				deleted, err := a.svc.Favorites.Delete(item.ID)
				if err != nil {
					return err
				}
				a.pushUndo(undoEntry{
					kind:    undoFavDelete,
					favItem: deleted,
				})
				a.bumpDataRev()
				a.showReceipt(fmt.Sprintf("已删除收藏（按 %s 撤销）", FormatModShortcut("Z")))
				return nil
			},
		},
	}
}

func favPlatformShortName(platform string) string {
	switch platform {
	case netutil.PlatformDouyin:
		return "抖音"
	case netutil.PlatformZhihu:
		return "知乎"
	case netutil.PlatformXiaohongshu:
		return "小红书"
	default:
		return "网页"
	}
}
