package nativeui

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/settings"
	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

const (
	MusicFloatWidth           = 360
	MusicFloatCollapsedHeight = 148
	MusicFloatExpandedHeight  = 332

	EditorFloatDefaultWidth  = 340
	EditorFloatDefaultHeight = 224

	scrubSeekDebounceWindow = 850 * time.Millisecond
)

type floatingWinRecord struct {
	id               string
	seq              uint64
	spec             plugins.FloatingWindowSpec
	open             bool
	rawWin           *mygo.Window
	expanded         *ui.Signal[bool]
	textSig          *ui.Signal[string]
	noticeSig        *ui.Signal[string]
	scrubPct         *ui.Signal[float64]
	scrubLockUntilNs atomic.Int64
}

// NativeFloatingDriver implements plugins.FloatingDriver with headless safety,
// generation-guarded OnClosed callbacks, seek-bar bounce protection, and audio teardown on close.
type NativeFloatingDriver struct {
	app *App

	mu        sync.Mutex
	windowSeq uint64
	windows   map[string]*floatingWinRecord
}

// NewNativeFloatingDriver creates a NativeFloatingDriver bound to app.
func NewNativeFloatingDriver(app *App) *NativeFloatingDriver {
	return &NativeFloatingDriver{
		app:     app,
		windows: make(map[string]*floatingWinRecord),
	}
}

func (d *NativeFloatingDriver) ensureRecordLocked(id string, spec plugins.FloatingWindowSpec) *floatingWinRecord {
	rec, ok := d.windows[id]
	if !ok {
		rec = &floatingWinRecord{
			id:        id,
			spec:      spec,
			expanded:  ui.NewSignal(false),
			textSig:   ui.NewSignal(spec.Text),
			noticeSig: ui.NewSignal(""),
			scrubPct:  ui.NewSignal(float64(0)),
		}
		d.windows[id] = rec
	} else {
		if spec.PluginID != "" {
			rec.spec.PluginID = spec.PluginID
		}
		if spec.Kind != "" {
			rec.spec.Kind = spec.Kind
		}
		if spec.Title != "" {
			rec.spec.Title = spec.Title
		}
		if spec.Width > 0 {
			rec.spec.Width = spec.Width
		}
		if spec.Height > 0 {
			rec.spec.Height = spec.Height
		}
		rec.spec.AlwaysOnTop = spec.AlwaysOnTop
		rec.spec.Text = spec.Text
	}
	return rec
}

// OpenFloating opens or focuses a native always-on-top mini window when MyGo is ready,
// or updates the in-memory headless window registry safely during headless UI tests.
func (d *NativeFloatingDriver) OpenFloating(spec plugins.FloatingWindowSpec) error {
	if d == nil {
		return nil
	}
	winID := strings.TrimSpace(spec.ID)
	if winID == "" {
		winID = "default-float"
		spec.ID = winID
	}
	if spec.Kind == "" {
		if strings.Contains(winID, "music") {
			spec.Kind = "music"
		} else {
			spec.Kind = "editor"
		}
	}
	if spec.Kind == "music" {
		if spec.Width <= 0 {
			spec.Width = MusicFloatWidth
		}
		if spec.Height <= 0 {
			spec.Height = MusicFloatCollapsedHeight
		}
	} else {
		if spec.Width <= 0 {
			spec.Width = EditorFloatDefaultWidth
		}
		if spec.Height <= 0 {
			spec.Height = EditorFloatDefaultHeight
		}
	}

	d.mu.Lock()
	rec := d.ensureRecordLocked(winID, spec)
	existingWin := rec.rawWin
	wasOpen := rec.open && existingWin != nil && !existingWin.IsDestroyed()
	if !wasOpen {
		d.windowSeq++
		rec.seq = d.windowSeq
	}
	mySeq := rec.seq
	rec.open = true
	textCopy := spec.Text
	textSig := rec.textSig
	isMusic := spec.Kind == "music"
	d.mu.Unlock()

	if d.app != nil {
		d.app.postUI(func() {
			if textSig.Peek() != textCopy {
				textSig.Set(textCopy)
			}
		})
	}

	if !mygo.App.IsReady() {
		return nil
	}

	if wasOpen && existingWin != nil {
		existingWin.SetAlwaysOnTop(spec.AlwaysOnTop)
		existingWin.Show()
		existingWin.Focus()
		return nil
	}

	viewFn := d.EditorFloatingView(winID)
	if isMusic {
		viewFn = d.MusicFloatingView(winID)
	}

	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           spec.Title,
		Width:           spec.Width,
		Height:          spec.Height,
		Frameless:       true,
		Transparent:     true,
		Vibrancy:        mygo.VibrancyGlass,
		AlwaysOnTop:     spec.AlwaysOnTop,
		SkipTaskbar:     true,
		CornerRadius:    14,
		BackgroundColor: "light-dark(#fafafc, #0f1115)",
		Content:         ui.View(viewFn),
	})

	win.OnClosed(func() {
		d.handleNativeWindowClosed(winID, mySeq)
	})

	d.mu.Lock()
	if cur, ok := d.windows[winID]; ok && cur.seq == mySeq && cur.open {
		cur.rawWin = win
		d.mu.Unlock()
		win.Show()
		win.Focus()
		return nil
	}
	d.mu.Unlock()

	if !win.IsDestroyed() {
		win.Destroy()
	}
	return nil
}

// CloseFloating closes the floating window identified by id without triggering stale generation kills.
func (d *NativeFloatingDriver) CloseFloating(id string) error {
	if d == nil {
		return nil
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return nil
	}

	d.mu.Lock()
	rec, ok := d.windows[cleanID]
	if !ok {
		d.mu.Unlock()
		return nil
	}
	rec.open = false
	win := rec.rawWin
	rec.rawWin = nil
	kind := rec.spec.Kind
	d.mu.Unlock()

	if kind == "music" && d.app != nil {
		d.stopMusicAndClearIsland()
	}

	if win != nil && mygo.App.IsReady() && !win.IsDestroyed() {
		win.Destroy()
	}
	return nil
}

// CloseUserInitiated handles the user clicking the "×" button inside a floating window,
// stopping audio playback immediately when closing the mini music player.
func (d *NativeFloatingDriver) CloseUserInitiated(id string) {
	if d == nil {
		return
	}
	cleanID := strings.TrimSpace(id)
	if d.app != nil && d.app.svc.Plugins != nil {
		_ = d.app.svc.Plugins.CloseFloatingWindow(cleanID)
	}
	_ = d.CloseFloating(cleanID)
}

// CloseAll destroys all active floating windows during application shutdown.
func (d *NativeFloatingDriver) CloseAll() {
	if d == nil {
		return
	}
	d.mu.Lock()
	var wins []*mygo.Window
	for _, rec := range d.windows {
		rec.open = false
		if rec.rawWin != nil {
			wins = append(wins, rec.rawWin)
			rec.rawWin = nil
		}
	}
	d.mu.Unlock()

	if mygo.App.IsReady() {
		for _, w := range wins {
			if w != nil && !w.IsDestroyed() {
				w.Destroy()
			}
		}
	}
}

// SyncFloatingText pushes updated editor text from a JS plugin into the live floating window signal via postUI.
func (d *NativeFloatingDriver) SyncFloatingText(id, text string) {
	if d == nil {
		return
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return
	}

	d.mu.Lock()
	rec, ok := d.windows[cleanID]
	if !ok {
		d.mu.Unlock()
		return
	}
	rec.spec.Text = text
	sig := rec.textSig
	d.mu.Unlock()

	if d.app != nil {
		d.app.postUI(func() {
			if sig.Peek() != text {
				sig.Set(text)
			}
		})
	}
}

// IsOpen reports whether the floating window id is currently marked open.
func (d *NativeFloatingDriver) IsOpen(id string) bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	rec, ok := d.windows[strings.TrimSpace(id)]
	open := ok && rec.open
	d.mu.Unlock()
	return open
}

// WindowGeneration returns the current ownership generation sequence number for id.
func (d *NativeFloatingDriver) WindowGeneration(id string) uint64 {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	rec, ok := d.windows[strings.TrimSpace(id)]
	var seq uint64
	if ok {
		seq = rec.seq
	}
	d.mu.Unlock()
	return seq
}

// FloatingText returns the live reactive editor text currently held by floating window id.
func (d *NativeFloatingDriver) FloatingText(id string) string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	rec, ok := d.windows[strings.TrimSpace(id)]
	var sig *ui.Signal[string]
	if ok {
		sig = rec.textSig
	}
	d.mu.Unlock()
	if sig == nil {
		return ""
	}
	return sig.Peek()
}

// SimulateNativeWindowClosed triggers the generation-guarded OnClosed handler for headless unit tests.
func (d *NativeFloatingDriver) SimulateNativeWindowClosed(id string, seq uint64) {
	d.handleNativeWindowClosed(id, seq)
}

func (d *NativeFloatingDriver) handleNativeWindowClosed(id string, closedSeq uint64) {
	if d == nil {
		return
	}
	cleanID := strings.TrimSpace(id)

	d.mu.Lock()
	rec, ok := d.windows[cleanID]
	// Generation check: ignore delayed OnClosed events from an older window replaced by a newer OpenFloating!
	if !ok || rec.seq != closedSeq || !rec.open {
		d.mu.Unlock()
		return
	}
	rec.open = false
	rec.rawWin = nil
	kind := rec.spec.Kind
	d.mu.Unlock()

	if d.app != nil && d.app.svc.Plugins != nil {
		d.app.svc.Plugins.NotifyFloatingClosed(cleanID)
	}
	if kind == "music" {
		d.stopMusicAndClearIsland()
	}
}

func (d *NativeFloatingDriver) stopMusicAndClearIsland() {
	if d == nil || d.app == nil {
		return
	}
	if d.app.svc.Plugins != nil {
		d.app.svc.Plugins.MusicStop()
	}
	d.app.postUI(func() {
		d.app.prevMusicPlaying = false
		d.app.musicPausedAt.Set(time.Time{})
		if d.app.svc.Plugins != nil {
			d.app.musicState.Set(d.app.svc.Plugins.MusicGetState())
		} else {
			d.app.musicState.Set(plugins.MusicState{})
		}
		d.app.bumpIslandTick()
	})
}

func (d *NativeFloatingDriver) syncScrubFromMusicState(ms plugins.MusicState, now time.Time) {
	if d == nil {
		return
	}
	d.mu.Lock()
	var musicRecs []*floatingWinRecord
	for _, rec := range d.windows {
		if rec.spec.Kind == "music" {
			musicRecs = append(musicRecs, rec)
		}
	}
	d.mu.Unlock()

	pct := calcMusicProgressPct(ms.PositionSec, ms.DurationSec)
	nowNs := now.UnixNano()
	for _, rec := range musicRecs {
		if nowNs < rec.scrubLockUntilNs.Load() {
			continue
		}
		if math.Abs(rec.scrubPct.Peek()-pct) >= 0.25 {
			rec.scrubPct.Set(pct)
		}
	}
}

func calcMusicProgressPct(posSec, durSec float64) float64 {
	pos := sanitizeFiniteNonNegative(posSec)
	dur := sanitizeFiniteNonNegative(durSec)
	if dur <= 0 {
		return 0
	}
	pct := (pos * 100.0) / dur
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func formatMusicClock(sec float64) string {
	clean := sanitizeFiniteNonNegative(sec)
	total := int(clean)
	mins := total / 60
	secs := total % 60
	return fmt.Sprintf("%d:%02d", mins, secs)
}

func (d *NativeFloatingDriver) mountFloatingContext(winID string) {
	if d == nil || d.app == nil {
		return
	}
	ctx := ui.Current()
	if ctx == nil {
		return
	}
	ctx.SetThemes(MyBoxLightTheme(), MyBoxDarkTheme())
	d.app.registerFloatCtx(winID, ctx)
	ui.OnCleanup(func() {
		d.app.unregisterFloatCtx(winID, ctx)
	})

	ui.Watch(d.app.themeMode.Get, func(mode, _ string) {
		c := ui.Current()
		if c == nil {
			return
		}
		switch mode {
		case settings.ThemeLight:
			c.SetTheme(MyBoxLightTheme())
		case settings.ThemeDark:
			c.SetTheme(MyBoxDarkTheme())
		default:
			c.SetTheme(nil)
		}
	})
}

// MusicFloatingView returns the standalone reactive UI view function for the Bilibili mini player
// (360×148 compact collapsed state <-> 360×332 expanded queue state).
func (d *NativeFloatingDriver) MusicFloatingView(id string) func() {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		cleanID = "bili-music-mini"
	}

	d.mu.Lock()
	rec := d.ensureRecordLocked(cleanID, plugins.FloatingWindowSpec{
		ID:          cleanID,
		PluginID:    "bili-music",
		Kind:        "music",
		Title:       "B 站音乐 · 迷你悬浮窗",
		Width:       MusicFloatWidth,
		Height:      MusicFloatCollapsedHeight,
		AlwaysOnTop: true,
	})
	d.mu.Unlock()

	return func() {
		d.mountFloatingContext(cleanID)
		var vibrant ui.Reader[bool]
		if c := ui.Current(); c != nil {
			vibrant = c.Vibrancy()
			c.Root().Style(s.Dynamic(func() s.Attr {
				if vibrant != nil && vibrant.Get() {
					return s.Background(s.Transparent)
				}
				return s.Attr{}
			}))
		}

		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Padding(11, 12),
			s.Gap(8),
			s.Radius(14),
			s.BorderWidth(1),
			s.BorderColor(colorWindowRim),
			s.Dynamic(func() s.Attr {
				if vibrant != nil && vibrant.Get() {
					return s.Background(colorVibrantCanvas)
				}
				return s.Background(s.Palette.Background)
			}),
			s.Overflow(s.Clip),
		).Children(func() {
			ui.Dynamic(func() {
				ms := d.app.musicState.Get()
				isExpanded := rec.expanded.Get()
				notice := rec.noticeSig.Get()

				hasTrack := len(ms.Queue) > 0 && ms.Index >= 0 && ms.Index < len(ms.Queue)
				var curTrack plugins.MusicTrack
				if hasTrack {
					curTrack = ms.Queue[ms.Index]
				}

				// Top row: cover + track title/author + vector close button
				ui.Row().Style(
					s.Width(s.Fill),
					s.Gap(10),
					s.Align(s.Center),
				).DragWindow().Children(func() {
					trackTitle := curTrack.Title
					trackSub := curTrack.Author
					if !hasTrack {
						trackTitle = "暂无正在播放的曲目"
						trackSub = "在主面板输入 @bz 搜索并点播放"
					} else if ms.Loading {
						trackSub = "音频流缓冲中 · " + curTrack.Author
					} else if ms.Error != "" {
						trackSub = ms.Error
					}
					if notice != "" {
						trackSub = notice
					}

					d.app.ImageOrAvatar(curTrack.CoverURL, 38, 8, trackTitle, true)

					ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(2)).Children(func() {
						ui.Text(trackTitle).Style(
							s.FontSize(13),
							s.FontWeight(s.Semibold),
							s.TextColor(s.Palette.Text),
							s.SingleLine(true),
						)
						ui.Text(trackSub).Style(
							s.FontSize(11),
							s.TextColor(s.Palette.TextMuted),
							s.SingleLine(true),
						)
					})

					// Close button (labeled "×" for screen readers & headless tests)
					renderFloatingVectorBtn(svgX, "×", false, func() {
						d.CloseUserInitiated(cleanID)
					})
				})

				// Middle row: seek progress slider + time readout
				ui.Row().Style(
					s.Width(s.Fill),
					s.Gap(6),
					s.Align(s.Center),
				).Children(func() {
					ui.Text(formatMusicClock(ms.PositionSec)).Style(
						s.FontSize(10.5),
						s.TextColor(s.Palette.TextMuted),
						s.Shrink(0),
					)

					sl := ui.Slider(rec.scrubPct, 0, 100)
					sl.Style(s.Grow(1)).Label("播放进度").OnChange(func() {
						d.handleMusicSliderScrub(rec)
					})

					durText := formatMusicClock(ms.DurationSec)
					if ms.DurationSec <= 0 && curTrack.Duration != "" {
						durText = curTrack.Duration
					}
					ui.Text(durText).Style(
						s.FontSize(10.5),
						s.TextColor(s.Palette.TextMuted),
						s.Shrink(0),
					)
				})

				// Bottom transport & utility controls row
				ui.Row().Style(
					s.Width(s.Fill),
					s.Gap(6),
					s.Align(s.Center),
					s.Justify(s.SpaceBetween),
				).Children(func() {
					// Prev / Play-Pause / Next (crisp Lucide vector icons)
					ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
						renderFloatingVectorBtn(svgSkipBack, "上一首", false, func() {
							if d.app.svc.Plugins != nil {
								d.app.svc.Plugins.MusicPrev()
							}
						})
						playSVG := svgPlay
						playLbl := "播放"
						if ms.Playing {
							playSVG = svgPause
							playLbl = "暂停"
						}
						renderFloatingVectorBtn(playSVG, playLbl, true, func() {
							if d.app.svc.Plugins != nil {
								d.app.svc.Plugins.MusicToggle()
							}
						})
						renderFloatingVectorBtn(svgSkipForward, "下一首", false, func() {
							if d.app.svc.Plugins != nil {
								d.app.svc.Plugins.MusicNext()
							}
						})
					})

					// Mute / Add Todo / Queue expand toggle
					ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
						muteSVG := svgVolume
						if ms.Muted {
							muteSVG = svgVolumeMute
						}
						renderFloatingVectorBtn(muteSVG, "静音", ms.Muted, func() {
							if d.app.svc.Plugins != nil {
								vol := ms.Volume
								if vol <= 0 {
									vol = 0.85
								}
								d.app.svc.Plugins.MusicSetVolume(vol, !ms.Muted)
							}
						})

						renderFilterChip("加待办", false, func() {
							d.addCurrentTrackToTodo(rec, curTrack, hasTrack)
						})

						queueLabel := fmt.Sprintf("队列 %d", len(ms.Queue))
						renderFilterChip(queueLabel, isExpanded, func() {
							d.toggleMusicExpanded(rec)
						})
					})
				})

				// Expanded 360×332 queue list
				if isExpanded {
					Hairline()
					ui.ScrollView().Style(
						s.Width(s.Fill),
						s.Grow(1),
						s.MinHeight(s.Px(120)),
					).Children(func() {
						ui.Column().Style(s.Width(s.Fill), s.Gap(3)).Children(func() {
							if len(ms.Queue) == 0 {
								EmptyStateBox("播放队列为空", "在 B 站音乐插件中点击「播放」或「加队列」")
								return
							}
							for qIdx := range ms.Queue {
								idx := qIdx
								tr := ms.Queue[idx]
								isCur := idx == ms.Index
								ui.Row().Style(
									FlatRowStyle(isCur),
									s.Cursor(s.CursorPointer),
								).OnClick(func() {
									if d.app.svc.Plugins != nil {
										nextState := ms
										nextState.Index = idx
										nextState.Playing = true
										d.app.svc.Plugins.MusicPlay(nextState)
									}
								}).Children(func() {
									if isCur {
										PillBadge("播放中", "accent")
									}
									ui.Column().Style(s.Grow(1), s.MinWidth(s.Px(0)), s.Gap(1)).Children(func() {
										ui.Text(tr.Title).Style(
											s.FontSize(12),
											s.FontWeight(s.Medium),
											s.TextColor(s.Palette.Text),
											s.SingleLine(true),
										)
										ui.Text(tr.Author).Style(
											s.FontSize(10),
											s.TextColor(s.Palette.TextMuted),
											s.SingleLine(true),
										)
									})
									if tr.Duration != "" {
										ui.Text(tr.Duration).Style(
											s.FontSize(10),
											s.TextColor(s.Palette.TextMuted),
											s.Shrink(0),
										)
									}
								})
							}
						})
					})
				}
			})
		})
	}
}

func (d *NativeFloatingDriver) handleMusicSliderScrub(rec *floatingWinRecord) {
	if d == nil || d.app == nil || d.app.svc.Plugins == nil {
		return
	}
	now := d.app.now()
	rec.scrubLockUntilNs.Store(now.Add(scrubSeekDebounceWindow).UnixNano())

	ms := d.app.musicState.Peek()
	dur := sanitizeFiniteNonNegative(ms.DurationSec)
	if dur <= 0 {
		return
	}
	pct := rec.scrubPct.Peek()
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	targetSec := (pct / 100.0) * dur
	d.app.svc.Plugins.MusicSeek(targetSec)
}

func (d *NativeFloatingDriver) toggleMusicExpanded(rec *floatingWinRecord) {
	next := !rec.expanded.Peek()
	rec.expanded.Set(next)

	d.mu.Lock()
	win := rec.rawWin
	d.mu.Unlock()

	if win != nil && mygo.App.IsReady() && !win.IsDestroyed() {
		targetH := MusicFloatCollapsedHeight
		if next {
			targetH = MusicFloatExpandedHeight
		}
		win.SetSize(MusicFloatWidth, targetH)
	}
}

func (d *NativeFloatingDriver) addCurrentTrackToTodo(rec *floatingWinRecord, tr plugins.MusicTrack, hasTrack bool) {
	if !hasTrack || d.app == nil || d.app.svc.Todo == nil || strings.TrimSpace(tr.BVID) == "" {
		return
	}
	biliURL := "https://www.bilibili.com/video/" + strings.TrimSpace(tr.BVID)
	title := "听歌：" + tr.Title
	note := "UP主：" + tr.Author
	if tr.Duration != "" {
		note += " · 时长 " + tr.Duration
	}
	if _, err := d.app.svc.Todo.CreateTodoWithURL(title, note, "plugin", "bili-music", "在 B 站打开 "+tr.BVID, biliURL); err != nil {
		rec.noticeSig.Set("加待办失败：" + err.Error())
		return
	}
	d.app.bumpDataRev()
	rec.noticeSig.Set("已加入待办清单")
	d.app.showReceipt("已加入待办：" + truncateValidRunes(tr.Title, 18))
}

// EditorFloatingView returns the standalone reactive UI view function for a floating note window,
// bidirectionally synchronized with the main panel's plugin editor.
func (d *NativeFloatingDriver) EditorFloatingView(id string) func() {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		cleanID = "quick-notes-float"
	}

	d.mu.Lock()
	rec := d.ensureRecordLocked(cleanID, plugins.FloatingWindowSpec{
		ID:          cleanID,
		PluginID:    "quick-notes",
		Kind:        "editor",
		Title:       "悬浮便签",
		Width:       EditorFloatDefaultWidth,
		Height:      EditorFloatDefaultHeight,
		AlwaysOnTop: true,
	})
	d.mu.Unlock()

	return func() {
		d.mountFloatingContext(cleanID)
		var vibrant ui.Reader[bool]
		if c := ui.Current(); c != nil {
			vibrant = c.Vibrancy()
			c.Root().Style(s.Dynamic(func() s.Attr {
				if vibrant != nil && vibrant.Get() {
					return s.Background(s.Transparent)
				}
				return s.Attr{}
			}))
		}

		ui.Column().Style(
			s.Width(s.Fill),
			s.Height(s.Fill),
			s.Padding(10, 12),
			s.Gap(6),
			s.Radius(14),
			s.BorderWidth(1),
			s.BorderColor(colorWindowRim),
			s.Dynamic(func() s.Attr {
				if vibrant != nil && vibrant.Get() {
					return s.Background(colorVibrantCanvas)
				}
				return s.Background(s.Palette.Background)
			}),
			s.Overflow(s.Clip),
		).Children(func() {
			// Top header bar
			ui.Row().Style(
				s.Width(s.Fill),
				s.Gap(6),
				s.Align(s.Center),
				s.Justify(s.SpaceBetween),
			).DragWindow().Children(func() {
				ui.Dynamic(func() {
					txt := rec.textSig.Get()
					notice := rec.noticeSig.Get()
					title := rec.spec.Title
					if strings.TrimSpace(title) == "" {
						title = "悬浮便签"
					}
					sub := fmt.Sprintf("%d 字 · 实时同步", utf8.RuneCountInString(txt))
					if notice != "" {
						sub = notice
					}
					ui.Row().Style(s.Gap(6), s.Align(s.Center)).Children(func() {
						VectorIcon(svgStickyNote, 13.5, colorAmber)
						ui.Text(title).Style(
							s.FontSize(12.5),
							s.FontWeight(s.Semibold),
							s.TextColor(s.Palette.Text),
						)
						ui.Text(sub).Style(
							s.FontSize(11),
							s.TextColor(s.Palette.TextMuted),
						)
					})
				})

				ui.Row().Style(s.Gap(5), s.Align(s.Center)).Children(func() {
					renderFilterChip("转待办", false, func() {
						d.convertFloatingNoteToTodo(rec)
					})
					renderFloatingVectorBtn(svgX, "×", false, func() {
						d.CloseUserInitiated(cleanID)
					})
				})
			})

			Hairline()

			// Bidirectional live-synced multi-line editor (borderless Raycast Quick Note style!)
			ta := ui.TextAreaBase(rec.textSig).
				Placeholder("随手输入想法或待办草稿，与主面板实时同步保存…")
			ta.AutoFocus()
			ta.Style(
				s.Width(s.Fill),
				s.Grow(1),
				s.Padding(4, 2),
				s.Background(s.Transparent),
				s.BorderWidth(0),
				s.FontSize(13.5),
				s.LineHeight(1.55),
				s.TextColor(s.Palette.Text),
			)
			ta.OnChange(func() {
				val := rec.textSig.Peek()
				rec.noticeSig.Set("")
				if d.app != nil && d.app.svc.Plugins != nil {
					if _, err := d.app.svc.Plugins.DispatchFloatingInput(cleanID, val); err != nil {
						rec.noticeSig.Set(err.Error())
					}
				}
			})
		})
	}
}

func (d *NativeFloatingDriver) convertFloatingNoteToTodo(rec *floatingWinRecord) {
	if d == nil || d.app == nil || d.app.svc.Todo == nil {
		return
	}
	raw := strings.TrimSpace(rec.textSig.Peek())
	if raw == "" {
		rec.noticeSig.Set("请先输入内容")
		return
	}
	lines := strings.Split(raw, "\n")
	title := strings.TrimSpace(lines[0])
	note := ""
	if len(lines) > 1 {
		note = strings.TrimSpace(strings.Join(lines[1:], "\n"))
	}
	if _, err := d.app.svc.Todo.Add(title, note, "plugin", rec.spec.PluginID); err != nil {
		rec.noticeSig.Set(err.Error())
		return
	}
	d.app.bumpDataRev()
	rec.noticeSig.Set("已转入待办")
	d.app.showReceipt("已转入待办：" + truncateValidRunes(title, 18))
}

func renderFloatingVectorBtn(svg *ui.SVG, label string, primary bool, onClick func()) {
	bg := colorNeutralSoftBg
	fg := s.Palette.TextMuted
	if primary {
		bg = colorFocusSoftBg
		fg = colorFocusBlue
	}
	ui.ButtonBase().Label(label).Style(
		s.Width(s.Px(26)),
		s.Height(s.Px(24)),
		s.Radius(6),
		s.Background(bg),
		s.Hover(s.Background(colorRowActiveBg)),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Cursor(s.CursorPointer),
		s.Shrink(0),
	).OnClick(onClick).Children(func() {
		VectorIcon(svg, 12.5, fg)
	})
}
