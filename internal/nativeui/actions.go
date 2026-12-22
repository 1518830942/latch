package nativeui

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/latch/internal/pinyin"
)

// Confirmation timing bounds for dangerous actions (e.g. plugin uninstall, project removal).
const (
	ConfirmMinHold = 300 * time.Millisecond
	ConfirmMaxWait = 4 * time.Second
)

// ActionItem describes an executable entry inside the unified filterable action panel.
type ActionItem struct {
	ID           string
	Title        string
	Subtitle     string
	Shortcut     string
	Danger       bool
	ConfirmTitle string
	Run          func() error
}

type indexedAction struct {
	item           ActionItem
	titleTokens    pinyin.Tokens
	subtitleTokens pinyin.Tokens
	idTokens       pinyin.Tokens
	order          int
}

// ActionIndex precomputes pinyin tokens for instant Chinese, English, and pinyin-initials action filtering.
type ActionIndex struct {
	snap atomic.Pointer[[]indexedAction]
}

// NewActionIndex constructs an ActionIndex pre-populated with items.
func NewActionIndex(items []ActionItem) *ActionIndex {
	idx := &ActionIndex{}
	idx.Rebuild(items)
	return idx
}

// Rebuild precomputes pinyin tokens for items and atomically updates the index.
func (idx *ActionIndex) Rebuild(items []ActionItem) {
	if idx == nil {
		return
	}
	entries := make([]indexedAction, len(items))
	for i, it := range items {
		entries[i] = indexedAction{
			item:           it,
			titleTokens:    pinyin.Build(it.Title),
			subtitleTokens: pinyin.Build(it.Subtitle),
			idTokens:       pinyin.Build(it.ID),
			order:          i,
		}
	}
	idx.snap.Store(&entries)
}

// Items returns a copy of all actions currently stored in the index.
func (idx *ActionIndex) Items() []ActionItem {
	if idx == nil {
		return nil
	}
	ptr := idx.snap.Load()
	if ptr == nil || len(*ptr) == 0 {
		return nil
	}
	src := *ptr
	out := make([]ActionItem, len(src))
	for i := range src {
		out[i] = src[i].item
	}
	return out
}

// Filter ranks and filters actions matching query across Chinese text, English substrings,
// full pinyin, and pinyin initials without rebuilding tokens on each keystroke.
func (idx *ActionIndex) Filter(query string) []ActionItem {
	if idx == nil {
		return nil
	}
	ptr := idx.snap.Load()
	if ptr == nil || len(*ptr) == 0 {
		return nil
	}
	entries := *ptr

	trimmed := strings.TrimSpace(sanitizeValidUTF8(query))
	if trimmed == "" {
		out := make([]ActionItem, len(entries))
		for i := range entries {
			out[i] = entries[i].item
		}
		return out
	}

	pq := pinyin.PrepareQuery(trimmed)
	if pq.Norm == "" {
		out := make([]ActionItem, len(entries))
		for i := range entries {
			out[i] = entries[i].item
		}
		return out
	}

	type scoredAction struct {
		entryIdx int
		score    int
	}
	var matched []scoredAction
	for i := range entries {
		sc := scoreIndexedAction(pq, &entries[i])
		if sc > 0 {
			matched = append(matched, scoredAction{
				entryIdx: i,
				score:    sc,
			})
		}
	}

	slices.SortStableFunc(matched, func(a, b scoredAction) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return entries[a.entryIdx].order - entries[b.entryIdx].order
	})

	out := make([]ActionItem, len(matched))
	for i := range matched {
		out[i] = entries[matched[i].entryIdx].item
	}
	return out
}

func scoreIndexedAction(pq pinyin.Query, e *indexedAction) int {
	best := 0
	if sc, ok := pinyin.MatchTokens(pq, e.titleTokens); ok {
		boosted := sc + 40
		if boosted > best {
			best = boosted
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, e.subtitleTokens); ok {
		if sc > best {
			best = sc
		}
	}
	if sc, ok := pinyin.MatchTokens(pq, e.idTokens); ok {
		adj := max(1, sc-20)
		if adj > best {
			best = adj
		}
	}
	return best
}

// ConfirmGuard enforces a two-stage dangerous-action confirmation strictly bound to (targetItemID, actionID)
// with a 300ms anti-bounce hold window and a 4s automatic expiration timeout.
type ConfirmGuard struct {
	mu           sync.Mutex
	armed        bool
	targetItemID string
	actionID     string
	armedAt      time.Time
}

// NewConfirmGuard creates a fresh disarmed ConfirmGuard. The zero value is also ready to use.
func NewConfirmGuard() *ConfirmGuard {
	return &ConfirmGuard{}
}

// Reset immediately clears any pending confirmation lock (e.g. when closing the action panel or pressing Esc).
func (g *ConfirmGuard) Reset() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.resetLocked()
	g.mu.Unlock()
}

// SyncTarget invalidates any pending confirmation lock if the selected target row has changed.
func (g *ConfirmGuard) SyncTarget(targetItemID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.armed && g.targetItemID != targetItemID {
		g.resetLocked()
	}
	g.mu.Unlock()
}

// IsArmedFor reports whether the guard is currently armed and unexpired for the exact (targetItemID, actionID) pair.
func (g *ConfirmGuard) IsArmedFor(targetItemID, actionID string, now time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.armed || g.targetItemID != targetItemID || g.actionID != actionID {
		return false
	}
	elapsed := now.Sub(g.armedAt)
	if elapsed > ConfirmMaxWait {
		g.resetLocked()
		return false
	}
	return true
}

// TryExecute advances the two-stage confirmation state machine for (targetItemID, actionID) at timestamp now:
//   - First press (or after target/action change, Reset, or > 4s expiry): arms lock and returns (false, true).
//   - Repeated press within < 300ms: ignores accidental key bounce, stays armed, and returns (false, true).
//   - Second press within [300ms, 4s] with identical targetItemID and actionID: resets lock and returns (true, false).
func (g *ConfirmGuard) TryExecute(targetItemID, actionID string, now time.Time) (confirmed bool, waitMore bool) {
	if g == nil {
		return false, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	if !g.armed || g.targetItemID != targetItemID || g.actionID != actionID {
		g.armLocked(targetItemID, actionID, now)
		return false, true
	}

	elapsed := now.Sub(g.armedAt)
	if elapsed > ConfirmMaxWait {
		g.armLocked(targetItemID, actionID, now)
		return false, true
	}
	if elapsed < ConfirmMinHold {
		// Anti-double-tap debounce window: keep initial armedAt without executing prematurely.
		return false, true
	}

	g.resetLocked()
	return true, false
}

func (g *ConfirmGuard) armLocked(targetItemID, actionID string, now time.Time) {
	g.armed = true
	g.targetItemID = targetItemID
	g.actionID = actionID
	g.armedAt = now
}

func (g *ConfirmGuard) resetLocked() {
	g.armed = false
	g.targetItemID = ""
	g.actionID = ""
	g.armedAt = time.Time{}
}
