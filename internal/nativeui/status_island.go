package nativeui

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/1518830942/mybox/internal/service/plugins"
	"github.com/1518830942/mybox/internal/service/updater"
)

// Bottom status island slot kinds and timing thresholds.
const (
	IslandKindError     = "error"
	IslandKindLaunching = "launching"
	IslandKindReceipt   = "receipt"
	IslandKindUpdate    = "update"
	IslandKindIndex     = "index"
	IslandKindMusic     = "music"

	IslandToneDanger  = "danger"
	IslandToneReceipt = "receipt"
	IslandToneAccent  = "accent"
	IslandToneNeutral = "neutral"

	IslandIndexSpinDelay = 200 * time.Millisecond
	IslandMusicPauseHold = 10 * time.Second
	IslandReceiptHold    = 1800 * time.Millisecond

	wideSlotMaxRunes   = 36
	narrowSlotMaxRunes = 16
)

var (
	wideDownloadPctLabels   [101]string
	narrowDownloadPctLabels [101]string
)

func init() {
	for p := 0; p <= 100; p++ {
		num := strconv.Itoa(p)
		wideDownloadPctLabels[p] = "正在下载更新 " + num + "%"
		narrowDownloadPctLabels[p] = "更新 " + num + "%"
	}
}

// IslandInput captures a pure value snapshot of all concurrent background states for bottom-bar arbitration.
type IslandInput struct {
	ErrorText     string
	LaunchingApp  string
	ReceiptText   string
	ReceiptUntil  time.Time
	UpdateState   updater.State
	Indexing      bool
	IndexingSince time.Time
	IndexedCount  int
	Music         plugins.MusicState
	MusicPausedAt time.Time
	Now           time.Time
	Narrow        bool
}

// IslandSlot describes a single rendered capsule inside the bottom status island.
type IslandSlot struct {
	Kind      string // "error" | "receipt" | "update" | "index" | "music"
	Text      string
	Tone      string
	Clickable bool
}

// IslandOutput holds the arbitrated visible slots ("1 primary + 1 secondary + N" on wide windows,
// converging to "1 primary + N" on < 520px narrow windows).
type IslandOutput struct {
	Primary    *IslandSlot
	Secondary  *IslandSlot
	ExtraCount int
}

// TrackMusicPauseTimestamp updates pausedAt when MusicState transitions between playing and paused.
func TrackMusicPauseTimestamp(prevPausedAt time.Time, prevPlaying bool, cur plugins.MusicState, now time.Time) time.Time {
	if len(cur.Queue) == 0 || cur.Index < 0 || cur.Index >= len(cur.Queue) {
		return time.Time{}
	}
	if cur.Playing || cur.Loading {
		return time.Time{}
	}
	if prevPlaying {
		return now
	}
	return prevPausedAt
}

// ArbitrateIsland evaluates all concurrent status sources in strict priority order:
//  1. Error reminder
//  2. Unexpired 1.8s completion receipt
//  3. Software update (downloading / ready to relaunch / new version available)
//  4. File indexing (only when running >= 200ms spin-delay to prevent micro-scan flicker)
//  5. Music playback (playing/loading, or paused <= 10s; yields automatically once paused > 10s)
//
// It is immune to NaN, +/-Inf, and negative progress values, and uses fixed stack buffers.
func ArbitrateIsland(in IslandInput) IslandOutput {
	var s [2]IslandSlot
	return arbitrateIslandInto(&in, &s)
}

func arbitrateIslandInto(in *IslandInput, dst *[2]IslandSlot) IslandOutput {
	maxVisible := 2
	maxRunes := wideSlotMaxRunes
	if in.Narrow {
		maxVisible = 1
		maxRunes = narrowSlotMaxRunes
	}

	totalActive := 0
	emit := func(slot IslandSlot) {
		if totalActive < maxVisible {
			dst[totalActive] = slot
		}
		totalActive++
	}

	// 1. Error reminder
	if errText := cleanIslandText(in.ErrorText, maxRunes); errText != "" {
		emit(IslandSlot{
			Kind:      IslandKindError,
			Text:      errText,
			Tone:      IslandToneDanger,
			Clickable: true,
		})
	}

	// 2. Active application launch feedback
	if appName := strings.TrimSpace(in.LaunchingApp); appName != "" {
		prefix := "正在打开 "
		if in.Narrow {
			prefix = "打开 "
		}
		if launchText := cleanIslandText(prefix+appName+"…", maxRunes); launchText != "" {
			emit(IslandSlot{
				Kind:      IslandKindLaunching,
				Text:      launchText,
				Tone:      IslandToneAccent,
				Clickable: false,
			})
		}
	}

	// 3. Unexpired completion receipt
	if !in.ReceiptUntil.IsZero() && in.Now.Before(in.ReceiptUntil) {
		if recText := cleanIslandText(in.ReceiptText, maxRunes); recText != "" {
			emit(IslandSlot{
				Kind:      IslandKindReceipt,
				Text:      recText,
				Tone:      IslandToneReceipt,
				Clickable: false,
			})
		}
	}

	// 3. Software update (downloading / ready / available)
	if upSlot, ok := buildUpdateSlot(in.UpdateState, in.Narrow, maxRunes); ok {
		emit(upSlot)
	}

	// 4. File indexing (only when elapsed >= 200ms spin-delay)
	if in.Indexing && !in.IndexingSince.IsZero() && !in.Now.IsZero() {
		if in.Now.Sub(in.IndexingSince) >= IslandIndexSpinDelay {
			emit(IslandSlot{
				Kind:      IslandKindIndex,
				Text:      formatIndexingLabel(in.IndexedCount, in.Narrow),
				Tone:      IslandToneNeutral,
				Clickable: false,
			})
		}
	}

	// 5. Music playback (playing/loading, or paused within <= 10s)
	if musicSlot, ok := buildMusicSlot(in.Music, in.MusicPausedAt, in.Now, in.Narrow, maxRunes); ok {
		emit(musicSlot)
	}

	var out IslandOutput
	shown := totalActive
	if shown > maxVisible {
		out.ExtraCount = shown - maxVisible
		shown = maxVisible
	}
	if shown >= 1 {
		out.Primary = &dst[0]
	}
	if shown >= 2 {
		out.Secondary = &dst[1]
	}
	return out
}

func buildUpdateSlot(st updater.State, narrow bool, maxRunes int) (IslandSlot, bool) {
	switch st.Phase {
	case updater.PhaseDownloading:
		pct := SafeProgressPercent(st.ProgressPercent, st.DownloadedBytes, st.TotalBytes)
		label := wideDownloadPctLabels[pct]
		if narrow {
			label = narrowDownloadPctLabels[pct]
		}
		return IslandSlot{
			Kind:      IslandKindUpdate,
			Text:      label,
			Tone:      IslandToneAccent,
			Clickable: true,
		}, true

	case updater.PhaseReady:
		label := "新版本已就绪，点击重启更新"
		if narrow {
			label = "重启完成更新"
		}
		return IslandSlot{
			Kind:      IslandKindUpdate,
			Text:      label,
			Tone:      IslandToneAccent,
			Clickable: true,
		}, true

	case updater.PhaseAvailable:
		ver := cleanIslandText(strings.TrimLeft(strings.TrimSpace(st.LatestVersion), "vV"), 16)
		var label string
		if narrow {
			if ver != "" {
				label = cleanIslandText("新版本 v"+ver, maxRunes)
			} else {
				label = "发现新版本"
			}
		} else {
			if ver != "" {
				label = cleanIslandText("发现新版本 v"+ver, maxRunes)
			} else {
				label = "发现可用新版本"
			}
		}
		return IslandSlot{
			Kind:      IslandKindUpdate,
			Text:      label,
			Tone:      IslandToneAccent,
			Clickable: true,
		}, true

	default:
		return IslandSlot{}, false
	}
}

func formatIndexingLabel(indexedCount int, narrow bool) string {
	if narrow {
		return "索引中…"
	}
	if indexedCount <= 0 {
		return "正在索引文件…"
	}
	var buf [48]byte
	b := append(buf[:0], "正在索引文件 ("...)
	b = strconv.AppendInt(b, int64(indexedCount), 10)
	b = append(b, ')')
	return string(b)
}

func buildMusicSlot(ms plugins.MusicState, pausedAt time.Time, now time.Time, narrow bool, maxRunes int) (IslandSlot, bool) {
	if len(ms.Queue) == 0 || ms.Index < 0 || ms.Index >= len(ms.Queue) {
		return IslandSlot{}, false
	}

	// Sanitize potentially NaN/Inf position or duration floats without ever crashing.
	_ = sanitizeFiniteNonNegative(ms.PositionSec)
	_ = sanitizeFiniteNonNegative(ms.DurationSec)

	activePlay := ms.Playing || ms.Loading
	pausedRecent := false
	if !activePlay {
		if pausedAt.IsZero() || now.IsZero() {
			return IslandSlot{}, false
		}
		pausedDur := now.Sub(pausedAt)
		if pausedDur > IslandMusicPauseHold {
			return IslandSlot{}, false
		}
		if pausedDur < -time.Minute {
			return IslandSlot{}, false
		}
		pausedRecent = true
	}

	trackTitle := cleanIslandText(ms.Queue[ms.Index].Title, maxRunes)
	if trackTitle == "" {
		if pausedRecent {
			trackTitle = "音乐已暂停"
		} else {
			trackTitle = "音乐播放中"
		}
	}

	var prefix string
	switch {
	case ms.Loading:
		prefix = "♪ 缓冲 "
		if narrow {
			prefix = "♪ "
		}
	case pausedRecent:
		prefix = "⏸ "
	default:
		prefix = "♪ "
	}

	text := cleanIslandText(prefix+trackTitle, maxRunes)
	return IslandSlot{
		Kind:      IslandKindMusic,
		Text:      text,
		Tone:      IslandToneNeutral,
		Clickable: true,
	}, true
}

// SafeProgressPercent converts potentially malformed floating-point percentages (NaN, +Inf, -Inf, negative, >100)
// and byte counters into a guaranteed integer in [0, 100].
func SafeProgressPercent(pct float64, downloaded, total int64) int {
	if math.IsInf(pct, 1) {
		return 100
	}
	if math.IsNaN(pct) || math.IsInf(pct, -1) || !(pct >= 0) {
		if total > 0 && downloaded > 0 {
			if downloaded >= total {
				return 100
			}
			ratio := (float64(downloaded) * 100.0) / float64(total)
			if math.IsNaN(ratio) || !(ratio >= 0) {
				return 0
			}
			if ratio >= 100 {
				return 100
			}
			return int(ratio + 0.5)
		}
		return 0
	}
	if pct == 0 && total > 0 && downloaded > 0 {
		if downloaded >= total {
			return 100
		}
		ratio := (float64(downloaded) * 100.0) / float64(total)
		if !math.IsNaN(ratio) && ratio > 0 {
			if ratio >= 100 {
				return 100
			}
			return int(ratio + 0.5)
		}
	}
	if pct >= 100 {
		return 100
	}
	return int(pct + 0.5)
}

func sanitizeFiniteNonNegative(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || !(v >= 0) {
		return 0
	}
	return v
}

// cleanIslandText takes a zero-allocation fast path when s is already valid single-line UTF-8
// within maxRunes, only allocating when trimming, stripping control chars, or truncating with "…".
func cleanIslandText(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	if isCleanSingleLineWithinRunes(s, maxRunes) {
		return s
	}
	clean := sanitizeSingleLineUTF8(s)
	if clean == "" {
		return ""
	}
	return truncateValidRunes(clean, maxRunes)
}

func isCleanSingleLineWithinRunes(s string, maxRunes int) bool {
	if s[0] <= ' ' || s[len(s)-1] <= ' ' {
		return false
	}
	runes := 0
	prevSpace := false
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b < 0x20 || b == 0x7f {
				return false
			}
			if b == ' ' {
				if prevSpace {
					return false
				}
				prevSpace = true
			} else {
				prevSpace = false
			}
			runes++
			if runes > maxRunes {
				return false
			}
			i++
			continue
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && w == 1 {
			return false
		}
		if unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') {
			return false
		}
		prevSpace = false
		runes++
		if runes > maxRunes {
			return false
		}
		i += w
	}
	return runes > 0
}
