package apps

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/latch/internal/media"
	"github.com/1518830942/latch/internal/osopen"
	"github.com/1518830942/latch/internal/pinyin"
	"github.com/1518830942/latch/internal/snapcache"
	"github.com/1518830942/latch/internal/store"
	"github.com/egoist/mygo"
)

const (
	defaultSearchLimit   = 20
	maxSearchLimit       = 200
	defaultIconSizePx    = 64
	iconWorkerParallel   = 2
	iconNotifyBatchCount = 8
	maxLatchPrefixLen    = 64
	virtualDisplayLabel  = "系统应用"
)

// InstalledApp describes a raw OS application entry discovered by a Provider.
type InstalledApp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Provider supplies installed applications, asynchronous icon extraction, and launching.
type Provider interface {
	ListInstalled() ([]InstalledApp, error)
	IconPNG(path string, size int) ([]byte, error)
	Launch(app InstalledApp) error
}

// MyGoProvider bridges MyGo's native Shell APIs while strictly guarding IsReady()
// so pre-Run cold startup never panics (R-01 defense).
type MyGoProvider struct{}

// NewMyGoProvider returns a production MyGoProvider.
func NewMyGoProvider() *MyGoProvider {
	return &MyGoProvider{}
}

// ListInstalled enumerates installed applications when MyGo's event loop is ready;
// returns (nil, nil) safely before App.Run() enters ready state.
func (MyGoProvider) ListInstalled() ([]InstalledApp, error) {
	if !mygo.App.IsReady() {
		return nil, nil
	}
	found, err := mygo.Shell.InstalledApps()
	if err != nil {
		return nil, err
	}
	out := make([]InstalledApp, len(found))
	for i, a := range found {
		out[i] = InstalledApp{
			ID:   a.ID,
			Name: a.Name,
			Path: a.Path,
		}
	}
	return supplementPlatformApps(out), nil
}

// IconPNG extracts an application's PNG icon when MyGo's event loop is ready;
// returns (nil, nil) safely before App.Run() enters ready state.
func (MyGoProvider) IconPNG(path string, size int) ([]byte, error) {
	if !mygo.App.IsReady() {
		return nil, nil
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, nil
	}
	if size <= 0 {
		size = defaultIconSizePx
	}
	return mygo.Shell.FileIcon(trimmed, size)
}

// Launch starts app off the UI main thread via osopen.LaunchAppBackground so slow OS shell
// or antivirus activations never freeze the UI animation loop.
func (MyGoProvider) Launch(app InstalledApp) error {
	return osopen.LaunchAppBackground(app.ID, app.Name, app.Path)
}

// AppItem is a UI-ready application entry returned by Search.
type AppItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	DisplayPath   string `json:"displayPath"`
	Path          string `json:"path"`
	IsVirtualPath bool   `json:"isVirtualPath"`
	IconURL       string `json:"iconURL"`
	LaunchCount   int    `json:"launchCount"`
	LastUsedAt    int64  `json:"lastUsedAt"`
	Latched       bool   `json:"latched"`
	Score         int    `json:"score"`
}

type catalogEntry struct {
	rawID         string
	rawName       string
	modTimeNano   int64
	baseItem      AppItem
	primaryTokens pinyin.Tokens
	aliasTokens   []pinyin.Tokens
	combinedMask  uint64
}

type appCatalog struct {
	entries []catalogEntry
	byPath  map[string]int
	byID    map[string]int
}

type mergedEntry struct {
	item          AppItem
	primaryTokens pinyin.Tokens
	aliasTokens   []pinyin.Tokens
	combinedMask  uint64
}

type mergedSnapshot struct {
	builtAtMilli int64
	entries      []mergedEntry
	defaultOrder []AppItem
	latches      map[string]string
}

type usageStats struct {
	launchCount int
	lastUsedAt  int64
}

// Service indexes installed desktop applications with bilingual pinyin tokens, Alfred prefix latching,
// MRU ranking, and a zero-blocking pure-memory icon pipeline (R-02 defense).
type Service struct {
	st       *store.Store
	mediaSrv *media.Server
	provider Provider

	catalogPtr   atomic.Pointer[appCatalog]
	mergedMirror *snapcache.Mirror[mergedSnapshot]

	refreshMu sync.Mutex
	locCache  map[string]catalogEntry

	cbMu           sync.RWMutex
	onIconsUpdated func()
	onLaunch       func()

	ctx       context.Context
	cancel    context.CancelFunc
	iconReqCh chan []string
	wg        sync.WaitGroup
	closed    atomic.Bool
}

// New constructs an application search Service and starts its bounded background icon coordinator.
func New(st *store.Store, mediaSrv *media.Server, provider Provider) (*Service, error) {
	if st == nil {
		return nil, errors.New("存储实例不能为空")
	}
	if provider == nil {
		provider = NewMyGoProvider()
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		st:        st,
		mediaSrv:  mediaSrv,
		provider:  provider,
		locCache:  make(map[string]catalogEntry, 128),
		ctx:       ctx,
		cancel:    cancel,
		iconReqCh: make(chan []string, 1),
	}

	emptyCat := &appCatalog{
		byPath: make(map[string]int),
		byID:   make(map[string]int),
	}
	s.catalogPtr.Store(emptyCat)
	s.mergedMirror = snapcache.NewMirror(st.CommitGen, s.buildMergedSnapshot)

	s.wg.Add(1)
	go s.iconCoordinatorLoop()

	return s, nil
}

// Count returns the number of currently indexed applications in O(1).
func (s *Service) Count() int {
	if s == nil {
		return 0
	}
	cat := s.catalogPtr.Load()
	if cat == nil {
		return 0
	}
	return len(cat.entries)
}

// SetOnIconsUpdated registers an optional callback invoked after background icon batches register into memory.
func (s *Service) SetOnIconsUpdated(fn func()) {
	if s == nil {
		return
	}
	s.cbMu.Lock()
	s.onIconsUpdated = fn
	s.cbMu.Unlock()
}

// SetOnLaunch registers an optional callback invoked after Launch succeeds.
func (s *Service) SetOnLaunch(fn func()) {
	if s == nil {
		return
	}
	s.cbMu.Lock()
	s.onLaunch = fn
	s.cbMu.Unlock()
}

func (s *Service) getOnIconsUpdated() func() {
	s.cbMu.RLock()
	fn := s.onIconsUpdated
	s.cbMu.RUnlock()
	return fn
}

func (s *Service) getOnLaunch() func() {
	s.cbMu.RLock()
	fn := s.onLaunch
	s.cbMu.RUnlock()
	return fn
}

// CachedIconBytes performs a strictly non-blocking O(1) pure-memory lookup in media.Server.
// It never waits on background locks and never calls Provider.IconPNG.
func (s *Service) CachedIconBytes(appPath string) ([]byte, bool) {
	if s == nil || s.mediaSrv == nil || appPath == "" {
		return nil, false
	}
	return s.mediaSrv.CachedIcon(appPath)
}

// CachedIconBytesByURL resolves a protected /icon loopback URL strictly from in-memory cache in O(1).
func (s *Service) CachedIconBytesByURL(iconURL string) ([]byte, bool) {
	if s == nil || s.mediaSrv == nil || iconURL == "" {
		return nil, false
	}
	return s.mediaSrv.CachedIconByURL(iconURL)
}

// Refresh scans installed applications, invalidates stale icons when .app bundles change ModTime on disk,
// atomically publishes the searchable index immediately, and queues missing icons asynchronously.
func (s *Service) Refresh() error {
	if s == nil || s.closed.Load() {
		return nil
	}

	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	if s.closed.Load() {
		return nil
	}

	installed, err := s.provider.ListInstalled()
	if err != nil {
		return err
	}

	entries := make([]catalogEntry, 0, len(installed))
	byPath := make(map[string]int, len(installed))
	byID := make(map[string]int, len(installed))
	nextLocCache := make(map[string]catalogEntry, len(installed))
	var missingIcons []string

	for _, rawApp := range installed {
		cleanPath := strings.TrimSpace(rawApp.Path)
		cleanID := strings.TrimSpace(rawApp.ID)
		if cleanPath == "" && cleanID == "" && strings.TrimSpace(rawApp.Name) == "" {
			continue
		}

		dedupKey := cleanPath
		if dedupKey != "" {
			if _, dup := byPath[dedupKey]; dup {
				continue
			}
		} else if cleanID != "" {
			if _, dup := byID[cleanID]; dup {
				continue
			}
		}

		isVirt := osopen.IsVirtualAppPath(cleanPath)
		modNano := statBundleModTimeNano(cleanPath, isVirt)

		var entry catalogEntry
		cached, hadPrev := s.locCache[cleanPath]
		if cleanPath != "" && hadPrev && !isVirt && cached.modTimeNano != 0 && modNano != 0 && cached.modTimeNano != modNano {
			// Bundle was modified in-place on disk; purge stale icon from memory cache.
			if s.mediaSrv != nil {
				s.mediaSrv.UnregisterIcon(cleanPath)
			}
			hadPrev = false
		}

		if cleanPath != "" && hadPrev &&
			cached.rawID == cleanID &&
			cached.rawName == rawApp.Name &&
			cached.modTimeNano == modNano {
			entry = cached
			if s.mediaSrv != nil {
				entry.baseItem.IconURL = s.mediaSrv.BuildProtectedURL("/icon", url.Values{"key": {cleanPath}})
			}
		} else {
			normApp := InstalledApp{
				ID:   cleanID,
				Name: rawApp.Name,
				Path: cleanPath,
			}
			displayName, aliases := ResolveLocalizedAppName(normApp)
			primaryTok := pinyin.Build(displayName)
			mask := primaryTok.Mask
			aliasToks := make([]pinyin.Tokens, 0, len(aliases))
			for _, al := range aliases {
				tok := pinyin.Build(al)
				if tok.Lower == "" {
					continue
				}
				aliasToks = append(aliasToks, tok)
				mask |= tok.Mask
			}

			displayPath := cleanPath
			if isVirt {
				displayPath = virtualDisplayLabel
			}

			iconURL := ""
			if s.mediaSrv != nil && cleanPath != "" {
				iconURL = s.mediaSrv.BuildProtectedURL("/icon", url.Values{"key": {cleanPath}})
			}

			entry = catalogEntry{
				rawID:       cleanID,
				rawName:     rawApp.Name,
				modTimeNano: modNano,
				baseItem: AppItem{
					ID:            cleanID,
					Name:          displayName,
					DisplayPath:   displayPath,
					Path:          cleanPath,
					IsVirtualPath: isVirt,
					IconURL:       iconURL,
				},
				primaryTokens: primaryTok,
				aliasTokens:   aliasToks,
				combinedMask:  mask,
			}
		}

		idx := len(entries)
		entries = append(entries, entry)
		if cleanPath != "" {
			byPath[cleanPath] = idx
			nextLocCache[cleanPath] = entry
			if s.mediaSrv != nil {
				if _, ok := s.mediaSrv.CachedIcon(cleanPath); !ok {
					missingIcons = append(missingIcons, cleanPath)
				}
			}
		}
		if cleanID != "" {
			if _, exists := byID[cleanID]; !exists {
				byID[cleanID] = idx
			}
		}
	}

	s.locCache = nextLocCache
	s.catalogPtr.Store(&appCatalog{
		entries: entries,
		byPath:  byPath,
		byID:    byID,
	})
	s.mergedMirror.Invalidate()

	if s.mediaSrv != nil && len(missingIcons) > 0 && !s.closed.Load() {
		s.enqueueIconBatch(missingIcons)
	}
	return nil
}

func statBundleModTimeNano(path string, isVirt bool) int64 {
	if path == "" || isVirt {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	mt := info.ModTime().UnixNano()
	if info.IsDir() && strings.HasSuffix(strings.ToLower(path), ".app") {
		if plistInfo, pErr := os.Stat(filepath.Join(path, "Contents", "Info.plist")); pErr == nil {
			if pmt := plistInfo.ModTime().UnixNano(); pmt > mt {
				mt = pmt
			}
		}
	}
	return mt
}

func (s *Service) enqueueIconBatch(paths []string) {
	// Drain any unstarted older batch so the freshest Refresh snapshot takes priority without blocking.
	select {
	case <-s.iconReqCh:
	default:
	}
	select {
	case s.iconReqCh <- paths:
	case <-s.ctx.Done():
	default:
	}
}

func (s *Service) iconCoordinatorLoop() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case batch := <-s.iconReqCh:
			if len(batch) == 0 || s.mediaSrv == nil {
				continue
			}
			s.extractIconBatch(batch)
		}
	}
}

func (s *Service) extractIconBatch(batch []string) {
	var idx atomic.Int64
	var pendingNotify atomic.Int32
	var totalUpdated atomic.Int32

	workers := min(iconWorkerParallel, len(batch))
	var batchWG sync.WaitGroup
	batchWG.Add(workers)

	for w := 0; w < workers; w++ {
		go func() {
			defer batchWG.Done()
			for {
				if s.ctx.Err() != nil {
					return
				}
				i := int(idx.Add(1) - 1)
				if i >= len(batch) {
					return
				}
				path := batch[i]
				if path == "" {
					continue
				}
				if _, ok := s.mediaSrv.CachedIcon(path); ok {
					continue
				}
				png, err := s.provider.IconPNG(path, defaultIconSizePx)
				if s.ctx.Err() != nil {
					return
				}
				if err != nil || len(png) == 0 {
					continue
				}
				s.mediaSrv.RegisterIcon(path, png)
				totalUpdated.Add(1)

				if n := pendingNotify.Add(1); n >= iconNotifyBatchCount {
					if pendingNotify.CompareAndSwap(n, 0) {
						if fn := s.getOnIconsUpdated(); fn != nil {
							fn()
						}
					}
				}
			}
		}()
	}

	batchWG.Wait()
	if s.ctx.Err() == nil && totalUpdated.Load() > 0 && pendingNotify.Swap(0) > 0 {
		if fn := s.getOnIconsUpdated(); fn != nil {
			fn()
		}
	}
}

func (s *Service) buildMergedSnapshot() (mergedSnapshot, error) {
	nowMilli := time.Now().UnixMilli()
	cat := s.catalogPtr.Load()
	if cat == nil {
		return mergedSnapshot{builtAtMilli: nowMilli}, nil
	}

	usageMap, latchMap, err := s.queryUsageAndLatches()
	if err != nil {
		// Degrade gracefully without usage stats if store is closing.
		usageMap = nil
		latchMap = nil
	}

	merged := make([]mergedEntry, len(cat.entries))
	defaultList := make([]AppItem, len(cat.entries))

	for i := range cat.entries {
		ce := &cat.entries[i]
		item := ce.baseItem
		if u, ok := usageMap[item.Path]; ok {
			item.LaunchCount = u.launchCount
			item.LastUsedAt = u.lastUsedAt
			item.Score = emptyQueryMRUScore(u.launchCount, u.lastUsedAt, nowMilli)
		}
		merged[i] = mergedEntry{
			item:          item,
			primaryTokens: ce.primaryTokens,
			aliasTokens:   ce.aliasTokens,
			combinedMask:  ce.combinedMask,
		}
		defaultList[i] = item
	}

	slices.SortFunc(defaultList, func(a, b AppItem) int {
		aUsed := a.LaunchCount > 0 || a.LastUsedAt > 0
		bUsed := b.LaunchCount > 0 || b.LastUsedAt > 0
		if aUsed != bUsed {
			if aUsed {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LastUsedAt, a.LastUsedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.LaunchCount, a.LaunchCount); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})

	return mergedSnapshot{
		builtAtMilli: nowMilli,
		entries:      merged,
		defaultOrder: defaultList,
		latches:      latchMap,
	}, nil
}

func (s *Service) queryUsageAndLatches() (map[string]usageStats, map[string]string, error) {
	uRows, err := s.st.Query(`SELECT app_path, launch_count, last_used_at FROM app_usage`)
	if err != nil {
		return nil, nil, err
	}
	defer uRows.Close()

	usageMap := make(map[string]usageStats, 32)
	for uRows.Next() {
		var path string
		var cnt int
		var last int64
		if err := uRows.Scan(&path, &cnt, &last); err != nil {
			return nil, nil, err
		}
		usageMap[path] = usageStats{
			launchCount: cnt,
			lastUsedAt:  last,
		}
	}
	if err := uRows.Err(); err != nil {
		return nil, nil, err
	}

	lRows, err := s.st.Query(`SELECT query_prefix, app_path FROM app_latch`)
	if err != nil {
		return nil, nil, err
	}
	defer lRows.Close()

	latchMap := make(map[string]string, 32)
	for lRows.Next() {
		var prefix, path string
		if err := lRows.Scan(&prefix, &path); err != nil {
			return nil, nil, err
		}
		latchMap[prefix] = path
	}
	if err := lRows.Err(); err != nil {
		return nil, nil, err
	}

	return usageMap, latchMap, nil
}

func emptyQueryMRUScore(launchCount int, lastUsedAt, nowMilli int64) int {
	if launchCount <= 0 && lastUsedAt <= 0 {
		return 0
	}
	freq := min(launchCount, 10000) * 100
	recency := 10
	if lastUsedAt > 0 && nowMilli >= lastUsedAt {
		ageHours := (nowMilli - lastUsedAt) / 3_600_000
		switch {
		case ageHours < 1:
			recency = 350
		case ageHours < 24:
			recency = 240 - int(ageHours)*4
		case ageHours < 168:
			recency = 140 - int(ageHours)/2
		case ageHours < 720:
			recency = 50
		default:
			recency = 10
		}
	}
	return freq + recency
}

// smallMRUBonus returns 0..9 points so frequent/recent apps win ties within the same match tier
// while strictly preserving pinyin's stratified ladder (e.g. fuzzy <= 750 + 9 = 759 < 760 substrFull).
func smallMRUBonus(launchCount int, lastUsedAt, nowMilli int64) int {
	if launchCount <= 0 && lastUsedAt <= 0 {
		return 0
	}
	freqBonus := min(6, 1+launchCount/3)
	recBonus := 1
	if lastUsedAt > 0 && nowMilli >= lastUsedAt {
		ageHours := (nowMilli - lastUsedAt) / 3_600_000
		switch {
		case ageHours < 24:
			recBonus = 3
		case ageHours < 168:
			recBonus = 2
		default:
			recBonus = 1
		}
	}
	return freqBonus + recBonus
}

func normalizeLatchKey(rawQuery string) string {
	q := pinyin.PrepareQuery(rawQuery)
	key := q.Norm
	if q.Compact != "" {
		key = q.Compact
	}
	if len(key) > maxLatchPrefixLen {
		key = key[:maxLatchPrefixLen]
	}
	return key
}

type scoredCandidate struct {
	idx     int
	score   int
	latched bool
}

// Search matches installed applications by localized name, English name, bilingual aliases,
// full/abbreviated pinyin, Alfred prefix latch, and MRU usage without touching any icon lock.
func (s *Service) Search(query string, limit int) []AppItem {
	if s == nil {
		return nil
	}
	if limit <= 0 {
		limit = defaultSearchLimit
	} else if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	snap, _, err := s.mergedMirror.Load()
	if err != nil || len(snap.entries) == 0 {
		return nil
	}

	q := pinyin.PrepareQuery(query)
	if q.Norm == "" {
		n := min(limit, len(snap.defaultOrder))
		return slices.Clone(snap.defaultOrder[:n])
	}

	latchKey := q.Norm
	if q.Compact != "" {
		latchKey = q.Compact
	}
	if len(latchKey) > maxLatchPrefixLen {
		latchKey = latchKey[:maxLatchPrefixLen]
	}

	latchedPath := ""
	if len(snap.latches) > 0 {
		if p, ok := snap.latches[latchKey]; ok {
			latchedPath = p
		} else if q.Norm != latchKey {
			if p2, ok2 := snap.latches[q.Norm]; ok2 {
				latchedPath = p2
			}
		}
	}

	var stackTop [32]scoredCandidate
	var top []scoredCandidate
	if limit <= len(stackTop) {
		top = stackTop[:0]
	} else {
		top = make([]scoredCandidate, 0, limit)
	}

	isBetter := func(a, b scoredCandidate) bool {
		if a.latched != b.latched {
			return a.latched
		}
		if a.score != b.score {
			return a.score > b.score
		}
		ea := &snap.entries[a.idx].item
		eb := &snap.entries[b.idx].item
		if ea.LaunchCount != eb.LaunchCount {
			return ea.LaunchCount > eb.LaunchCount
		}
		if ea.LastUsedAt != eb.LastUsedAt {
			return ea.LastUsedAt > eb.LastUsedAt
		}
		if len(ea.Name) != len(eb.Name) {
			return len(ea.Name) < len(eb.Name)
		}
		return ea.Name < eb.Name
	}

	for i := range snap.entries {
		e := &snap.entries[i]
		isLatched := latchedPath != "" && e.item.Path == latchedPath

		matchScore := 0
		if q.Mask&^e.combinedMask == 0 {
			if s1, ok := pinyin.MatchTokens(q, e.primaryTokens); ok {
				matchScore = s1
			}
			for j := range e.aliasTokens {
				if sa, ok := pinyin.MatchTokens(q, e.aliasTokens[j]); ok {
					adj := max(1, sa-5)
					if adj > matchScore {
						matchScore = adj
					}
				}
			}
		}

		if !isLatched && matchScore == 0 {
			continue
		}

		totalScore := matchScore + smallMRUBonus(e.item.LaunchCount, e.item.LastUsedAt, snap.builtAtMilli)
		if isLatched && totalScore < 2500 {
			totalScore = 2500
		}

		cand := scoredCandidate{
			idx:     i,
			score:   totalScore,
			latched: isLatched,
		}

		if len(top) == limit && !isBetter(cand, top[len(top)-1]) {
			continue
		}

		insertAt := len(top)
		for insertAt > 0 && isBetter(cand, top[insertAt-1]) {
			insertAt--
		}
		if len(top) < limit {
			top = append(top, scoredCandidate{})
		}
		copy(top[insertAt+1:], top[insertAt:len(top)-1])
		top[insertAt] = cand
	}

	if len(top) == 0 {
		return nil
	}

	out := make([]AppItem, len(top))
	for i, c := range top {
		item := snap.entries[c.idx].item
		item.Latched = c.latched
		item.Score = c.score
		out[i] = item
	}
	return out
}

// RecordLaunch atomically increments MRU usage statistics and binds queryPrefix in app_latch (when non-empty).
func (s *Service) RecordLaunch(appPath, queryPrefix string) error {
	if s == nil {
		return errors.New("应用服务未初始化")
	}
	cleanPath := strings.TrimSpace(appPath)
	if cleanPath == "" {
		return errors.New("应用路径不能为空")
	}

	now := time.Now().UnixMilli()
	latchKey := normalizeLatchKey(queryPrefix)

	return s.st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO app_usage (app_path, launch_count, last_used_at)
			 VALUES (?, 1, ?)
			 ON CONFLICT(app_path) DO UPDATE SET
				launch_count = app_usage.launch_count + 1,
				last_used_at = excluded.last_used_at`,
			cleanPath,
			now,
		); err != nil {
			return err
		}

		if latchKey != "" {
			if _, err := tx.Exec(
				`INSERT INTO app_latch (query_prefix, app_path, updated_at)
				 VALUES (?, ?, ?)
				 ON CONFLICT(query_prefix) DO UPDATE SET
					app_path = excluded.app_path,
					updated_at = excluded.updated_at`,
				latchKey,
				cleanPath,
				now,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) resolveApp(idOrPath string) (InstalledApp, bool) {
	target := strings.TrimSpace(idOrPath)
	if target == "" {
		return InstalledApp{}, false
	}

	if cat := s.catalogPtr.Load(); cat != nil {
		if idx, ok := cat.byPath[target]; ok {
			ce := &cat.entries[idx]
			return InstalledApp{
				ID:   ce.rawID,
				Name: ce.baseItem.Name,
				Path: ce.baseItem.Path,
			}, true
		}
		if idx, ok := cat.byID[target]; ok {
			ce := &cat.entries[idx]
			return InstalledApp{
				ID:   ce.rawID,
				Name: ce.baseItem.Name,
				Path: ce.baseItem.Path,
			}, true
		}
		for i := range cat.entries {
			ce := &cat.entries[i]
			if strings.EqualFold(ce.baseItem.Path, target) || (ce.rawID != "" && strings.EqualFold(ce.rawID, target)) {
				return InstalledApp{
					ID:   ce.rawID,
					Name: ce.baseItem.Name,
					Path: ce.baseItem.Path,
				}, true
			}
		}
	}

	if osopen.IsVirtualAppPath(target) {
		return InstalledApp{Path: target}, true
	}
	if _, err := os.Stat(target); err == nil {
		return InstalledApp{Path: target}, true
	}
	return InstalledApp{}, false
}

// LaunchManaged resolves idOrPath, invokes Provider.Launch, and records MRU + Alfred prefix latch
// without firing OnLaunch so async UI callers can coordinate post-launch auto-hide with generation guards.
func (s *Service) LaunchManaged(idOrPath, queryPrefix string) error {
	if s == nil {
		return errors.New("应用服务未初始化")
	}
	app, ok := s.resolveApp(idOrPath)
	if !ok {
		return errors.New("未找到目标应用，请刷新应用列表后重试")
	}
	if err := s.provider.Launch(app); err != nil {
		return err
	}
	if app.Path != "" {
		if err := s.RecordLaunch(app.Path, queryPrefix); err != nil {
			return err
		}
	}
	return nil
}

// Launch resolves idOrPath, invokes Provider.Launch, records MRU + Alfred prefix latch, and fires OnLaunch.
func (s *Service) Launch(idOrPath, queryPrefix string) error {
	if err := s.LaunchManaged(idOrPath, queryPrefix); err != nil {
		return err
	}
	if fn := s.getOnLaunch(); fn != nil {
		fn()
	}
	return nil
}

// Reveal highlights the application's bundle or executable in Finder / Explorer / file manager.
// Virtual shell paths return a user-friendly Chinese error without spawning explorer on an invalid directory.
func (s *Service) Reveal(idOrPath string) error {
	if s == nil {
		return errors.New("应用服务未初始化")
	}
	trimmed := strings.TrimSpace(idOrPath)
	if trimmed == "" {
		return osopen.ErrInvalidPath
	}
	if osopen.IsVirtualAppPath(trimmed) {
		return osopen.ErrVirtualAppPath
	}
	if app, ok := s.resolveApp(trimmed); ok && app.Path != "" {
		if osopen.IsVirtualAppPath(app.Path) {
			return osopen.ErrVirtualAppPath
		}
		return osopen.RevealPath(app.Path)
	}
	return osopen.RevealPath(trimmed)
}

// Close cancels background icon workers and waits for all background goroutines to exit cleanly.
// Invoke Close() after App.Run() returns so no AppKit main-thread icon dispatch is blocked.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	if !s.closed.Swap(true) {
		s.cancel()
	}
	s.wg.Wait()
	return nil
}
