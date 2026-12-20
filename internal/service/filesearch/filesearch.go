package filesearch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/snapcache"
	"github.com/1518830942/mybox/internal/store"
)

const (
	settingRootsKey    = "filesearch.roots"
	settingExcludesKey = "filesearch.excludes"
	queryCacheCapacity = 256
)

var (
	// ErrInvalidRoot indicates an empty, non-existent, or non-directory index root path.
	ErrInvalidRoot = errors.New("索引目录不存在或不是有效文件夹")
	// ErrRootNotFound indicates the target index root ID or path does not exist in configuration.
	ErrRootNotFound = errors.New("未找到指定的索引目录")
	// ErrServiceClosed indicates an operation was invoked after Close.
	ErrServiceClosed = errors.New("文件搜索服务已关闭")
)

// FileItem represents a single indexed file or folder returned by Search.
type FileItem struct {
	Path    string `json:"path"`
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Ext     string `json:"ext"`
	Kind    string `json:"kind"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
	Score   int    `json:"score"`
}

// IndexRoot represents a configured directory tree included in file indexing.
type IndexRoot struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
}

// SearchOptions configures a file search query.
type SearchOptions struct {
	Query string `json:"query"`
	Kind  string `json:"kind"`
	Limit int    `json:"limit"`
}

// SearchResult holds ranked search matches and index telemetry.
type SearchResult struct {
	Items         []FileItem `json:"items"`
	TotalIndexed  int        `json:"totalIndexed"`
	TotalMatched  int        `json:"totalMatched"`
	ElapsedMicros int64      `json:"elapsedMicros"`
	Indexing      bool       `json:"indexing"`
}

// Status reports current index roots, exclusion patterns, item counts, and indexing progress.
type Status struct {
	Roots         []IndexRoot `json:"roots"`
	Excludes      []string    `json:"excludes"`
	TotalIndexed  int         `json:"totalIndexed"`
	Indexing      bool        `json:"indexing"`
	LastIndexedAt int64       `json:"lastIndexedAt"`
}

// Options configures Service initialization.
type Options struct {
	DefaultRoots   []string
	Watcher        Watcher
	SkipAutoScan   bool
	OnStatusChange func(Status)
}

type queryCacheKey struct {
	query string
	kind  string
	limit int
}

type cachedQueryVal struct {
	items        []FileItem
	totalIndexed int
	totalMatched int
}

type activeWatchHandle struct {
	stop        func()
	mygoPending bool // true when MyGoWatcher returned a no-op because mygo.App was not ready yet
}

// Service provides Everything-style pure-Go instant local file indexing and search.
type Service struct {
	st       *store.Store
	opts     Options
	watcher  Watcher
	snapPath string
	caseFold bool

	idxPtr       atomic.Pointer[fileIndex]
	indexingFlag atomic.Bool
	queryCache   *snapcache.QueryCache[queryCacheKey, cachedQueryVal]

	bgCtx    context.Context
	bgCancel context.CancelFunc
	wg       sync.WaitGroup

	mu               sync.Mutex
	genSeq           uint64
	roots            []IndexRoot
	excludes         []string
	matcher          excludeMatcher
	lastIndexedAt    int64
	scanningCount    int
	configEpoch      uint64
	nextScanSeq      uint64
	committedScanSeq uint64
	inflightEvents   []WatchEvent
	snapDirty        bool
	flushedGen       uint64
	closed           bool
	onOpenAction     func()
	watches          map[string]activeWatchHandle

	snapMu    sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// DetectDefaultRoots probes cross-platform user Desktop, Documents, and Downloads folders
// (including Chinese localized folder names and Windows 11 OneDrive takeover folders),
// keeping only existing directories and merging child directories into existing parent directories.
func DetectDefaultRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		home = os.Getenv("HOME")
		if home == "" {
			home = os.Getenv("USERPROFILE")
		}
	}
	return detectDefaultRootsWithEnv(home, os.Getenv)
}

func detectDefaultRootsWithEnv(homeDir string, getenv func(string) string) []string {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	var candidates []string
	trimmedHome := strings.TrimSpace(homeDir)
	if trimmedHome != "" {
		for _, sub := range []string{"Desktop", "桌面", "Documents", "文档", "Downloads", "下载"} {
			candidates = append(candidates, filepath.Join(trimmedHome, sub))
		}
	}

	for _, envKey := range []string{"OneDrive", "OneDriveConsumer", "OneDriveCommercial"} {
		od := strings.TrimSpace(getenv(envKey))
		if od == "" {
			continue
		}
		for _, sub := range []string{"Desktop", "桌面", "Documents", "文档"} {
			candidates = append(candidates, filepath.Join(od, sub))
		}
	}

	return normalizeAndMergeParentDirs(candidates, defaultCaseFold())
}

// normalizeAndMergeParentDirs filters for real existing directories, resolves canonical paths,
// deduplicates symlink aliases, and collapses child directories when a parent directory is also present.
func normalizeAndMergeParentDirs(candidates []string, caseFold bool) []string {
	type validCandidate struct {
		clean string
		real  string
	}

	var valid []validCandidate
	seenClean := make(map[string]struct{}, len(candidates))
	seenReal := make(map[string]struct{}, len(candidates))

	for _, raw := range candidates {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		clean := filepath.Clean(abs)
		info, err := os.Stat(clean)
		if err != nil || !info.IsDir() {
			continue
		}

		cKey := makePathKey(clean, caseFold)
		if _, ok := seenClean[cKey]; ok {
			continue
		}
		realPath := clean
		if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
			realPath = filepath.Clean(resolved)
		}
		rKey := makePathKey(realPath, caseFold)
		if _, ok := seenReal[rKey]; ok {
			continue
		}

		seenClean[cKey] = struct{}{}
		seenReal[rKey] = struct{}{}
		valid = append(valid, validCandidate{clean: clean, real: realPath})
	}

	if len(valid) <= 1 {
		if len(valid) == 0 {
			return []string{}
		}
		return []string{valid[0].clean}
	}

	out := make([]string, 0, len(valid))
	for i := range valid {
		isChild := false
		for j := range valid {
			if i == j {
				continue
			}
			if rel, under := relToRootSlash(valid[j].clean, valid[i].clean, caseFold); under && rel != "" {
				isChild = true
				break
			}
			if rel, under := relToRootSlash(valid[j].real, valid[i].real, caseFold); under && rel != "" {
				isChild = true
				break
			}
		}
		if !isChild {
			out = append(out, valid[i].clean)
		}
	}
	return out
}

func makeRootID(cleanPath string, caseFold bool) string {
	sum := sha256.Sum256([]byte(makePathKey(cleanPath, caseFold)))
	return "root_" + hex.EncodeToString(sum[:8])
}

// New initializes the file search service, restores a valid CRC32C snapshot in milliseconds when available,
// starts directory watchers, and triggers an initial index build when needed (unless SkipAutoScan is set).
func New(st *store.Store, opts Options) (*Service, error) {
	if st == nil {
		return nil, errors.New("filesearch: store must not be nil")
	}

	caseFold := defaultCaseFold()
	bgCtx, bgCancel := context.WithCancel(context.Background())

	s := &Service{
		st:         st,
		opts:       opts,
		snapPath:   filepath.Join(st.DataDir(), snapshotFileName),
		caseFold:   caseFold,
		queryCache: snapcache.NewQueryCache[queryCacheKey, cachedQueryVal](queryCacheCapacity),
		bgCtx:      bgCtx,
		bgCancel:   bgCancel,
		genSeq:     2,
		watches:    make(map[string]activeWatchHandle),
	}

	if opts.Watcher != nil {
		s.watcher = opts.Watcher
	} else {
		mgw := NewMyGoWatcher()
		mgw.Ignore = s.shouldIgnoreWatchRel
		s.watcher = mgw
	}

	emptyIdx := newEmptyFileIndex(caseFold)
	emptyIdx.gen = s.genSeq
	s.idxPtr.Store(emptyIdx)

	if err := s.loadInitialSettings(); err != nil {
		bgCancel()
		return nil, err
	}

	cfgHash := computeConfigHash(s.roots, s.excludes, s.caseFold)
	snapLoaded := false
	if loadedIdx, lastAt, err := loadSnapshotFile(s.snapPath, cfgHash, s.caseFold); err == nil && loadedIdx != nil {
		s.genSeq += 2
		loadedIdx.gen = s.genSeq
		s.idxPtr.Store(loadedIdx)
		s.lastIndexedAt = lastAt
		s.flushedGen = loadedIdx.gen
		snapLoaded = true
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Safely discard corrupted, truncated, out-of-bounds, or stale snapshots.
		_ = os.Remove(s.snapPath)
	}

	s.syncWatchers()

	if !opts.SkipAutoScan && !snapLoaded {
		if err := s.RebuildIndex(); err != nil && !errors.Is(err, ErrServiceClosed) {
			// Keep service operational even if a root directory is temporarily inaccessible.
		}
	}

	return s, nil
}

func (s *Service) shouldIgnoreWatchRel(root, relSlash string, _ bool) bool {
	s.mu.Lock()
	matcher := s.matcher
	s.mu.Unlock()
	return matcher.MatchRelSlash(relSlash)
}

func (s *Service) loadInitialSettings() error {
	// 1. Excludes
	var excludes []string
	if rawEx, ok, err := s.st.GetSetting(settingExcludesKey); err != nil {
		return fmt.Errorf("filesearch: read excludes setting: %w", err)
	} else if ok {
		var parsed []string
		if jsonErr := json.Unmarshal([]byte(rawEx), &parsed); jsonErr == nil {
			excludes = sanitizeExcludesList(parsed)
		} else {
			excludes = DefaultExcludes()
		}
	} else {
		excludes = DefaultExcludes()
	}
	s.excludes = excludes
	s.matcher = compileExcludes(excludes)

	// 2. Roots
	rawRoots, hasSavedRoots, err := s.st.GetSetting(settingRootsKey)
	if err != nil {
		return fmt.Errorf("filesearch: read roots setting: %w", err)
	}

	if hasSavedRoots {
		var parsed []IndexRoot
		if jsonErr := json.Unmarshal([]byte(rawRoots), &parsed); jsonErr == nil {
			s.roots = sanitizeIndexRoots(parsed, s.caseFold)
			return nil
		}
	}

	// No valid persisted roots in store yet.
	if len(s.opts.DefaultRoots) > 0 {
		merged := normalizeAndMergeParentDirs(s.opts.DefaultRoots, s.caseFold)
		roots := make([]IndexRoot, 0, len(merged))
		for _, p := range merged {
			roots = append(roots, IndexRoot{
				ID:      makeRootID(p, s.caseFold),
				Path:    p,
				Enabled: true,
			})
		}
		s.roots = roots
		// Never lock an empty list into store during automatic initialization.
		if len(roots) > 0 {
			_ = s.persistRoots(roots)
		}
		return nil
	}

	detected := DetectDefaultRoots()
	roots := make([]IndexRoot, 0, len(detected))
	for _, p := range detected {
		roots = append(roots, IndexRoot{
			ID:      makeRootID(p, s.caseFold),
			Path:    p,
			Enabled: true,
		})
	}
	s.roots = roots
	// Intentionally do not write an empty auto-detected list into store so temporary
	// unmounted/empty home directories never permanently lock roots to [].
	return nil
}

func sanitizeExcludesList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(strings.Trim(normalizeSlashesCollapse(trimmed), "/"))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func sanitizeIndexRoots(in []IndexRoot, caseFold bool) []IndexRoot {
	out := make([]IndexRoot, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, r := range in {
		trimmed := strings.TrimSpace(r.Path)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		clean := filepath.Clean(abs)
		key := makePathKey(clean, caseFold)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		id := strings.TrimSpace(r.ID)
		if id == "" {
			id = makeRootID(clean, caseFold)
		}
		out = append(out, IndexRoot{
			ID:      id,
			Path:    clean,
			Enabled: r.Enabled,
		})
	}
	return out
}

func (s *Service) persistRoots(roots []IndexRoot) error {
	payload, err := json.Marshal(roots)
	if err != nil {
		return err
	}
	return s.st.SetSetting(settingRootsKey, string(payload))
}

func (s *Service) persistExcludes(excludes []string) error {
	payload, err := json.Marshal(excludes)
	if err != nil {
		return err
	}
	return s.st.SetSetting(settingExcludesKey, string(payload))
}

func (s *Service) allocGenLocked() uint64 {
	s.genSeq += 2
	return s.genSeq
}

func (s *Service) statusSnapshotLocked() Status {
	rootsCopy := make([]IndexRoot, len(s.roots))
	copy(rootsCopy, s.roots)

	excludesCopy := make([]string, len(s.excludes))
	copy(excludesCopy, s.excludes)

	idx := s.idxPtr.Load()
	total := 0
	if idx != nil {
		total = idx.activeCount
	}

	return Status{
		Roots:         rootsCopy,
		Excludes:      excludesCopy,
		TotalIndexed:  total,
		Indexing:      s.scanningCount > 0,
		LastIndexedAt: s.lastIndexedAt,
	}
}

func (s *Service) notifyStatusChange() {
	if s.opts.OnStatusChange == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	st := s.statusSnapshotLocked()
	s.mu.Unlock()
	s.opts.OnStatusChange(st)
}

// GetStatus returns a thread-safe snapshot of current index configuration and progress.
func (s *Service) GetStatus() Status {
	s.mu.Lock()
	st := s.statusSnapshotLocked()
	s.mu.Unlock()
	return st
}

// Search queries the in-memory 64-bit bitmask index lock-free, hitting the generation-scoped
// QueryCache with zero heap allocations on repeated/backspaced keystrokes.
func (s *Service) Search(opts SearchOptions) SearchResult {
	start := time.Now()
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	idx := s.idxPtr.Load()
	indexing := s.indexingFlag.Load()
	if idx == nil {
		return SearchResult{
			Items:         []FileItem{},
			TotalIndexed:  0,
			TotalMatched:  0,
			ElapsedMicros: time.Since(start).Microseconds(),
			Indexing:      indexing,
		}
	}

	gen := idx.gen
	cacheKey := queryCacheKey{
		query: opts.Query,
		kind:  opts.Kind,
		limit: limit,
	}
	if cached, ok := s.queryCache.Get(gen, cacheKey); ok {
		return SearchResult{
			Items:         cached.items,
			TotalIndexed:  cached.totalIndexed,
			TotalMatched:  cached.totalMatched,
			ElapsedMicros: time.Since(start).Microseconds(),
			Indexing:      indexing,
		}
	}

	items, totalIndexed, totalMatched := idx.search(opts)
	s.queryCache.Put(gen, cacheKey, cachedQueryVal{
		items:        items,
		totalIndexed: totalIndexed,
		totalMatched: totalMatched,
	})

	return SearchResult{
		Items:         items,
		TotalIndexed:  totalIndexed,
		TotalMatched:  totalMatched,
		ElapsedMicros: time.Since(start).Microseconds(),
		Indexing:      indexing,
	}
}

// AddRoot validates, persists, watches, and indexes a directory root.
func (s *Service) AddRoot(rawPath string) (Status, error) {
	clean, err := validateRootDir(rawPath)
	if err != nil {
		return s.GetStatus(), err
	}

	s.mu.Lock()
	if s.closed {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrServiceClosed
	}

	targetKey := makePathKey(clean, s.caseFold)
	needScan := false
	rootsNext := make([]IndexRoot, len(s.roots))
	copy(rootsNext, s.roots)

	foundIdx := -1
	for i := range rootsNext {
		if makePathKey(rootsNext[i].Path, s.caseFold) == targetKey {
			foundIdx = i
			break
		}
	}

	if foundIdx >= 0 {
		if rootsNext[foundIdx].Enabled {
			st := s.statusSnapshotLocked()
			s.mu.Unlock()
			return st, nil
		}
		rootsNext[foundIdx].Enabled = true
		needScan = true
	} else {
		rootsNext = append(rootsNext, IndexRoot{
			ID:      makeRootID(clean, s.caseFold),
			Path:    clean,
			Enabled: true,
		})
		needScan = true
	}

	if err := s.persistRoots(rootsNext); err != nil {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, err
	}

	s.roots = rootsNext
	s.configEpoch++
	s.snapDirty = true
	matcher := s.matcher
	s.mu.Unlock()

	s.syncWatchers()
	if needScan {
		s.scanAndMergeSingleRoot(clean, matcher)
	}
	s.notifyStatusChange()
	return s.GetStatus(), nil
}

// RemoveRoot removes an index root by ID or path, stops its watcher, and immediately purges
// all entries no longer covered by any remaining enabled root.
func (s *Service) RemoveRoot(idOrPath string) (Status, error) {
	trimmed := strings.TrimSpace(idOrPath)
	if trimmed == "" {
		return s.GetStatus(), ErrRootNotFound
	}

	var normKey string
	if abs, err := filepath.Abs(trimmed); err == nil {
		normKey = makePathKey(filepath.Clean(abs), s.caseFold)
	} else {
		normKey = makePathKey(trimmed, s.caseFold)
	}

	s.mu.Lock()
	if s.closed {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrServiceClosed
	}

	removeIdx := -1
	for i, r := range s.roots {
		if r.ID == trimmed || makePathKey(r.Path, s.caseFold) == normKey {
			removeIdx = i
			break
		}
	}
	if removeIdx < 0 {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrRootNotFound
	}

	rootsNext := make([]IndexRoot, 0, len(s.roots)-1)
	rootsNext = append(rootsNext, s.roots[:removeIdx]...)
	rootsNext = append(rootsNext, s.roots[removeIdx+1:]...)

	if err := s.persistRoots(rootsNext); err != nil {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, err
	}

	s.roots = rootsNext
	s.configEpoch++
	if pruned, changed := s.idxPtr.Load().pruneByRootsAndExcludes(s.roots, s.matcher); changed {
		pruned.gen = s.allocGenLocked()
		s.idxPtr.Store(pruned)
	}
	s.snapDirty = true
	s.mu.Unlock()

	s.syncWatchers()
	s.notifyStatusChange()
	return s.GetStatus(), nil
}

// ToggleRoot enables or disables an existing index root by ID (or path), immediately pruning
// items when disabled or scanning items when enabled.
func (s *Service) ToggleRoot(id string, enabled bool) (Status, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return s.GetStatus(), ErrRootNotFound
	}

	var normKey string
	if abs, err := filepath.Abs(trimmed); err == nil {
		normKey = makePathKey(filepath.Clean(abs), s.caseFold)
	} else {
		normKey = makePathKey(trimmed, s.caseFold)
	}

	s.mu.Lock()
	if s.closed {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrServiceClosed
	}

	targetIdx := -1
	for i, r := range s.roots {
		if r.ID == trimmed || makePathKey(r.Path, s.caseFold) == normKey {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrRootNotFound
	}

	if s.roots[targetIdx].Enabled == enabled {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, nil
	}

	rootsNext := make([]IndexRoot, len(s.roots))
	copy(rootsNext, s.roots)
	rootsNext[targetIdx].Enabled = enabled
	rootPath := rootsNext[targetIdx].Path

	if err := s.persistRoots(rootsNext); err != nil {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, err
	}

	s.roots = rootsNext
	s.configEpoch++
	matcher := s.matcher
	if !enabled {
		if pruned, changed := s.idxPtr.Load().pruneByRootsAndExcludes(s.roots, s.matcher); changed {
			pruned.gen = s.allocGenLocked()
			s.idxPtr.Store(pruned)
		}
	}
	s.snapDirty = true
	s.mu.Unlock()

	s.syncWatchers()
	if enabled {
		s.scanAndMergeSingleRoot(rootPath, matcher)
	}
	s.notifyStatusChange()
	return s.GetStatus(), nil
}

// UpdateExcludes persists new relative exclusion rules and immediately purges newly excluded items from memory.
func (s *Service) UpdateExcludes(excludes []string) (Status, error) {
	cleaned := sanitizeExcludesList(excludes)
	newMatcher := compileExcludes(cleaned)

	s.mu.Lock()
	if s.closed {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, ErrServiceClosed
	}

	if err := s.persistExcludes(cleaned); err != nil {
		st := s.statusSnapshotLocked()
		s.mu.Unlock()
		return st, err
	}

	s.excludes = cleaned
	s.matcher = newMatcher
	s.configEpoch++
	if pruned, changed := s.idxPtr.Load().pruneByRootsAndExcludes(s.roots, s.matcher); changed {
		pruned.gen = s.allocGenLocked()
		s.idxPtr.Store(pruned)
	}
	s.snapDirty = true
	s.mu.Unlock()

	s.notifyStatusChange()
	return s.GetStatus(), nil
}

// RebuildIndex walks all enabled roots in parallel outside the global lock, builds a fresh compact
// 64-bit bitmask index, atomically swaps the index pointer, and writes an updated CRC32C snapshot.
// Concurrent Search() calls never block during scanning, and concurrent RemoveRoot/UpdateExcludes/Close
// actions never allow deleted roots or excluded files to resurrect.
func (s *Service) RebuildIndex() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrServiceClosed
	}
	s.wg.Add(1)
	defer s.wg.Done()

	s.nextScanSeq++
	myScanSeq := s.nextScanSeq
	startEpoch := s.configEpoch
	eventStartIdx := len(s.inflightEvents)

	enabledRoots := make([]IndexRoot, 0, len(s.roots))
	scannedRootKeys := make(map[string]struct{}, len(s.roots))
	for _, r := range s.roots {
		if r.Enabled && strings.TrimSpace(r.Path) != "" {
			enabledRoots = append(enabledRoots, r)
			scannedRootKeys[makePathKey(r.Path, s.caseFold)] = struct{}{}
		}
	}
	matcherSnap := s.matcher
	scanCtx := s.bgCtx

	s.scanningCount++
	s.indexingFlag.Store(true)
	s.mu.Unlock()

	s.syncWatchers()
	s.notifyStatusChange()

	var scanCompleted bool
	defer func() {
		if !scanCompleted {
			s.mu.Lock()
			s.scanningCount--
			if s.scanningCount <= 0 {
				s.scanningCount = 0
				s.indexingFlag.Store(false)
				s.inflightEvents = nil
			}
			s.mu.Unlock()
			s.notifyStatusChange()
		}
	}()

	// 1. Parallel disk crawl and pinyin token building completely outside s.mu!
	records, scanErr := crawlRootsParallel(scanCtx, enabledRoots, matcherSnap, s.caseFold)
	if scanErr != nil {
		return scanErr
	}
	builtIdx := buildFileIndex(records, s.caseFold)
	if scanCtx.Err() != nil {
		return scanCtx.Err()
	}

	// 2. Drain any WatchEvents that arrived while crawl was running (resolving disk stats strictly outside s.mu!).
	// When no unconsumed events remain, keep s.mu locked for the microsecond atomic pointer swap.
	for {
		s.mu.Lock()
		if s.closed {
			s.scanningCount--
			if s.scanningCount <= 0 {
				s.scanningCount = 0
				s.indexingFlag.Store(false)
				s.inflightEvents = nil
			}
			s.mu.Unlock()
			scanCompleted = true
			return ErrServiceClosed
		}
		if len(s.inflightEvents) <= eventStartIdx {
			break
		}
		deltaEvents := make([]WatchEvent, len(s.inflightEvents)-eventStartIdx)
		copy(deltaEvents, s.inflightEvents[eventStartIdx:])
		eventStartIdx = len(s.inflightEvents)
		rootsNow := make([]IndexRoot, len(s.roots))
		copy(rootsNow, s.roots)
		matcherNow := s.matcher
		s.mu.Unlock()

		muts := s.resolveWatchMutations(deltaEvents, rootsNow, matcherNow)
		if len(muts) > 0 {
			s.applyMutationsInPlace(builtIdx, muts)
		}
	}

	// 3. Microsecond atomic commit under s.mu (already locked with all inflightEvents drained!),
	// guarding against stale scans and concurrent RemoveRoot/AddRoot/UpdateExcludes!
	if myScanSeq >= s.committedScanSeq {
		// Reconcile if configuration changed while scanning (e.g. RemoveRoot, ToggleRoot, AddRoot, UpdateExcludes).
		if s.configEpoch != startEpoch {
			// Preserve entries belonging to any new root enabled AFTER our scan started.
			curIdx := s.idxPtr.Load()
			addedMerged := false
			for _, r := range s.roots {
				if !r.Enabled {
					continue
				}
				rKey := makePathKey(r.Path, s.caseFold)
				if _, wasScanned := scannedRootKeys[rKey]; wasScanned {
					continue
				}
				if curIdx != nil {
					for i := range curIdx.entries {
						ce := &curIdx.entries[i]
						if ce.deleted {
							continue
						}
						fp := joinDirAndName(curIdx.dirs[ce.dirID], ce.name)
						if _, under := relToRootSlash(r.Path, fp, s.caseFold); under {
							rec := rawRecord{
								dir:       curIdx.dirs[ce.dirID],
								name:      ce.name,
								ext:       ce.ext,
								size:      ce.size,
								modTime:   ce.modTime,
								isDir:     ce.isDir,
								kind:      ce.kind,
								hasTokens: true,
								tokens:    ce.tokens,
							}
							builtIdx.upsertPrebuiltRecord(&rec)
							addedMerged = true
						}
					}
				}
			}
			if addedMerged {
				builtIdx.rebuildRecentOrder()
			}
			// Strictly prune anything belonging to removed/disabled roots or newly excluded rules!
			if pruned, changed := builtIdx.pruneByRootsAndExcludes(s.roots, s.matcher); changed {
				builtIdx = pruned
			}
		}

		s.committedScanSeq = myScanSeq
		builtIdx.gen = s.allocGenLocked()
		s.idxPtr.Store(builtIdx)
		s.lastIndexedAt = time.Now().UnixMilli()
		s.snapDirty = true
	}

	s.scanningCount--
	if s.scanningCount <= 0 {
		s.scanningCount = 0
		s.indexingFlag.Store(false)
		s.inflightEvents = nil
	}
	scanCompleted = true
	s.mu.Unlock()

	s.notifyStatusChange()
	_ = s.flushSnapshotIfNeeded(false)
	return nil
}

func (s *Service) scanAndMergeSingleRoot(rootPath string, matcher excludeMatcher) {
	if s.bgCtx.Err() != nil {
		return
	}
	recs := walkSubtreeRecords(s.bgCtx, rootPath, rootPath, matcher, s.caseFold)
	for i := range recs {
		hydrateRawRecord(&recs[i])
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	// Verify rootPath is STILL an enabled root before merging!
	stillEnabled := false
	for _, r := range s.roots {
		if r.Enabled && makePathKey(r.Path, s.caseFold) == makePathKey(rootPath, s.caseFold) {
			stillEnabled = true
			break
		}
	}
	if !stillEnabled {
		s.mu.Unlock()
		return
	}

	next := s.idxPtr.Load().cloneForMutation()
	for i := range recs {
		fp := joinDirAndName(recs[i].dir, recs[i].name)
		under, excluded := isPathExcludedUnderRoots(s.roots, s.matcher, fp, s.caseFold)
		if !under || excluded {
			continue
		}
		next.upsertPrebuiltRecord(&recs[i])
	}
	next.rebuildRecentOrder()
	next.gen = s.allocGenLocked()
	s.idxPtr.Store(next)
	if s.lastIndexedAt == 0 {
		s.lastIndexedAt = time.Now().UnixMilli()
	}
	s.snapDirty = true
	s.mu.Unlock()
}

type resolvedMutation struct {
	isRemove           bool
	isFileUpsert       bool
	isDirSubtreeUpsert bool
	path               string
	fileRec            rawRecord
	subtreeRecs        []rawRecord
}

// ApplyEvents incrementally updates the in-memory index for a batch of filesystem events:
// - Single file deletion uses O(1) tombstoning; directory deletion cascades to all sub-files and sub-directories.
// - Upsert on an existing directory recursively crawls its existing sub-files and sub-directories (P0-08 fix).
// - Case-only renames on case-insensitive filesystems update entries in-place without ghost duplicates.
func (s *Service) ApplyEvents(events []WatchEvent) {
	if len(events) == 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	rootsSnap := make([]IndexRoot, len(s.roots))
	copy(rootsSnap, s.roots)
	matcherSnap := s.matcher
	s.mu.Unlock()

	muts := s.resolveWatchMutations(events, rootsSnap, matcherSnap)
	if len(muts) == 0 {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.scanningCount > 0 {
		s.inflightEvents = append(s.inflightEvents, events...)
	}

	next := s.idxPtr.Load().cloneForMutation()
	// Re-filter against authoritative roots/matcher in case RemoveRoot or UpdateExcludes raced with disk stat.
	changed := s.applyMutationsWithFilter(next, muts, s.roots, s.matcher)
	if changed {
		next.gen = s.allocGenLocked()
		s.idxPtr.Store(next)
		s.snapDirty = true
	}
	s.mu.Unlock()

	if changed {
		s.notifyStatusChange()
	}
}

func (s *Service) resolveWatchMutations(events []WatchEvent, roots []IndexRoot, matcher excludeMatcher) []resolvedMutation {
	muts := make([]resolvedMutation, 0, len(events))
	for _, ev := range events {
		rawPath := strings.TrimSpace(ev.Path)
		if rawPath == "" {
			continue
		}
		cleanPath := cleanWatchInputPath(rawPath)
		op := strings.ToLower(strings.TrimSpace(ev.Op))

		switch op {
		case WatchOpRemove:
			muts = append(muts, resolvedMutation{
				isRemove: true,
				path:     cleanPath,
			})
		case WatchOpUpsert:
			ownRoot, relSlash, underRoot := findOwningEnabledRoot(roots, cleanPath, s.caseFold)
			if !underRoot || (relSlash != "" && matcher.MatchRelSlash(relSlash)) {
				muts = append(muts, resolvedMutation{
					isRemove: true,
					path:     cleanPath,
				})
				continue
			}

			info, err := os.Lstat(cleanPath)
			if err != nil {
				muts = append(muts, resolvedMutation{
					isRemove: true,
					path:     cleanPath,
				})
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}

			if !info.IsDir() {
				dir, name := splitDirAndName(cleanPath)
				rec := rawRecord{
					dir:     dir,
					name:    name,
					size:    info.Size(),
					modTime: info.ModTime().UnixMilli(),
					isDir:   false,
				}
				hydrateRawRecord(&rec)
				muts = append(muts, resolvedMutation{
					isFileUpsert: true,
					path:         cleanPath,
					fileRec:      rec,
				})
				continue
			}

			// Directory upsert: index the directory itself (unless it is the root container)
			// AND recursively crawl all existing child directories and files inside it.
			var subtree []rawRecord
			if relSlash != "" {
				dir, name := splitDirAndName(cleanPath)
				dRec := rawRecord{
					dir:     dir,
					name:    name,
					size:    0,
					modTime: info.ModTime().UnixMilli(),
					isDir:   true,
				}
				hydrateRawRecord(&dRec)
				subtree = append(subtree, dRec)
			}
			children := walkSubtreeRecords(s.bgCtx, ownRoot.Path, cleanPath, matcher, s.caseFold)
			for i := range children {
				hydrateRawRecord(&children[i])
			}
			subtree = append(subtree, children...)
			muts = append(muts, resolvedMutation{
				isDirSubtreeUpsert: true,
				path:               cleanPath,
				subtreeRecs:        subtree,
			})
		}
	}
	return muts
}

func (s *Service) applyMutationsInPlace(target *fileIndex, muts []resolvedMutation) {
	s.applyMutationsWithFilter(target, muts, nil, excludeMatcher{})
}

func (s *Service) applyMutationsWithFilter(target *fileIndex, muts []resolvedMutation, authRoots []IndexRoot, authMatcher excludeMatcher) bool {
	hasUpsert := false
	hasRemove := false

	caseExistsCheck := func(entryFullPath, _, _ string) bool {
		_, err := os.Lstat(entryFullPath)
		return err == nil
	}

	for i := range muts {
		m := &muts[i]
		if m.isRemove {
			if target.removePathCascade(m.path, caseExistsCheck) > 0 {
				hasRemove = true
			}
			continue
		}

		if m.isFileUpsert {
			if authRoots != nil {
				under, excluded := isPathExcludedUnderRoots(authRoots, authMatcher, m.path, target.caseFold)
				if !under || excluded {
					if target.removePathCascade(m.path, nil) > 0 {
						hasRemove = true
					}
					continue
				}
			}
			// If path used to be a directory with children, clear any stale descendants under m.path.
			for dirID, dPath := range target.dirs {
				if _, under := relToRootSlash(m.path, dPath, target.caseFold); under {
					for _, eid := range target.dirInfos[dirID].entryIDs {
						if target.tombstoneEntry(eid) {
							hasRemove = true
						}
					}
				}
			}
			target.upsertPrebuiltRecord(&m.fileRec)
			hasUpsert = true
			continue
		}

		if m.isDirSubtreeUpsert {
			visited := make(map[string]struct{}, len(m.subtreeRecs))
			for k := range m.subtreeRecs {
				rec := &m.subtreeRecs[k]
				fp := joinDirAndName(rec.dir, rec.name)
				if authRoots != nil {
					under, excluded := isPathExcludedUnderRoots(authRoots, authMatcher, fp, target.caseFold)
					if !under || excluded {
						continue
					}
				}
				visited[makePathKey(fp, target.caseFold)] = struct{}{}
			}

			// Reconcile any vanished descendants inside m.path.
			for dirID, dPath := range target.dirs {
				if _, under := relToRootSlash(m.path, dPath, target.caseFold); !under {
					continue
				}
				for _, eid := range target.dirInfos[dirID].entryIDs {
					if target.entries[eid].deleted {
						continue
					}
					fp := joinDirAndName(target.dirs[target.entries[eid].dirID], target.entries[eid].name)
					if _, keep := visited[makePathKey(fp, target.caseFold)]; !keep {
						if target.tombstoneEntry(eid) {
							hasRemove = true
						}
					}
				}
			}

			for k := range m.subtreeRecs {
				rec := &m.subtreeRecs[k]
				fp := joinDirAndName(rec.dir, rec.name)
				if _, keep := visited[makePathKey(fp, target.caseFold)]; !keep {
					continue
				}
				target.upsertPrebuiltRecord(rec)
				hasUpsert = true
			}
		}
	}

	if hasUpsert {
		target.rebuildRecentOrder()
	} else if hasRemove {
		filtered := target.recentOrder[:0]
		for _, eid := range target.recentOrder {
			if !target.entries[eid].deleted {
				filtered = append(filtered, eid)
			}
		}
		target.recentOrder = filtered
	}
	return hasUpsert || hasRemove
}

func cleanWatchInputPath(rawPath string) string {
	if strings.IndexByte(rawPath, '\\') >= 0 && strings.IndexByte(rawPath, '/') < 0 && runtime.GOOS != "windows" {
		return strings.TrimRight(rawPath, `\`)
	}
	if abs, err := filepath.Abs(rawPath); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(rawPath)
}

func validateRootDir(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", ErrInvalidRoot
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidRoot, err)
	}
	clean := filepath.Clean(abs)
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", ErrInvalidRoot
	}
	return clean, nil
}

// syncWatchers reconciles active directory watchers with currently enabled IndexRoots outside s.mu.
func (s *Service) syncWatchers() {
	if s.watcher == nil {
		return
	}

	mgw, isMyGo := s.watcher.(*MyGoWatcher)
	mygoReady := isMyGo && mgw.IsReady()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}

	desired := make(map[string]string, len(s.roots))
	for _, r := range s.roots {
		if r.Enabled && strings.TrimSpace(r.Path) != "" {
			desired[makePathKey(r.Path, s.caseFold)] = r.Path
		}
	}

	var toStop []func()
	for key, handle := range s.watches {
		_, keep := desired[key]
		// If MyGo runtime transitioned from unready -> ready, replace the placeholder no-op watch!
		upgradePending := keep && handle.mygoPending && mygoReady
		if !keep || upgradePending {
			if handle.stop != nil {
				toStop = append(toStop, handle.stop)
			}
			delete(s.watches, key)
		}
	}

	var toStart []struct {
		key  string
		path string
	}
	for key, rootPath := range desired {
		if _, exists := s.watches[key]; !exists {
			toStart = append(toStart, struct {
				key  string
				path string
			}{key: key, path: rootPath})
		}
	}
	s.mu.Unlock()

	for _, stopFn := range toStop {
		stopFn()
	}

	for _, item := range toStart {
		info, err := os.Stat(item.path)
		if err != nil || !info.IsDir() {
			continue
		}
		wasPending := isMyGo && !mgw.IsReady()
		stopFn, err := s.watcher.Watch(item.path, func(ev WatchEvent) {
			s.ApplyEvents([]WatchEvent{ev})
		})
		if err != nil || stopFn == nil {
			continue
		}

		s.mu.Lock()
		// Verify service wasn't closed and root wasn't removed while Watch() was starting!
		stillWanted := false
		if !s.closed {
			for _, r := range s.roots {
				if r.Enabled && makePathKey(r.Path, s.caseFold) == item.key {
					stillWanted = true
					break
				}
			}
		}
		if stillWanted {
			if prev, exists := s.watches[item.key]; exists {
				s.mu.Unlock()
				stopFn()
				_ = prev
				continue
			}
			s.watches[item.key] = activeWatchHandle{
				stop:        stopFn,
				mygoPending: wasPending,
			}
			s.mu.Unlock()
		} else {
			s.mu.Unlock()
			stopFn()
		}
	}
}

func (s *Service) flushSnapshotIfNeeded(forceOnClose bool) error {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()

	s.mu.Lock()
	if !forceOnClose && s.closed {
		s.mu.Unlock()
		return nil
	}
	idx := s.idxPtr.Load()
	if idx == nil || (!s.snapDirty && idx.gen == s.flushedGen) {
		s.mu.Unlock()
		return nil
	}
	cfgHash := computeConfigHash(s.roots, s.excludes, s.caseFold)
	lastAt := s.lastIndexedAt
	if lastAt == 0 {
		lastAt = time.Now().UnixMilli()
	}
	gen := idx.gen
	s.mu.Unlock()

	if err := saveSnapshotAtomic(s.snapPath, idx, cfgHash, lastAt); err != nil {
		return err
	}

	s.mu.Lock()
	s.flushedGen = gen
	if cur := s.idxPtr.Load(); cur != nil && cur.gen == gen {
		s.snapDirty = false
	}
	s.mu.Unlock()
	return nil
}

// Open opens an existing local file or directory via osopen.OpenPath and invokes the registered open action callback.
func (s *Service) Open(targetPath string) error {
	if err := osopen.OpenPath(targetPath); err != nil {
		return err
	}
	s.fireOnOpenAction()
	return nil
}

// Reveal highlights an existing local file or directory in the OS file manager via osopen.RevealPath
// and invokes the registered open action callback.
func (s *Service) Reveal(targetPath string) error {
	if err := osopen.RevealPath(targetPath); err != nil {
		return err
	}
	s.fireOnOpenAction()
	return nil
}

// SetOnOpenAction registers a callback executed after Open or Reveal succeeds (e.g. hiding the launcher window).
func (s *Service) SetOnOpenAction(fn func()) {
	s.mu.Lock()
	s.onOpenAction = fn
	s.mu.Unlock()
}

func (s *Service) fireOnOpenAction() {
	s.mu.Lock()
	fn := s.onOpenAction
	closed := s.closed
	s.mu.Unlock()
	if !closed && fn != nil {
		fn()
	}
}

// Close cancels in-flight scans, stops all directory watchers, flushes the latest CRC32C snapshot,
// and waits for all background goroutines to drain cleanly. Safe and idempotent.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.bgCancel()
		stops := make([]func(), 0, len(s.watches))
		for k, h := range s.watches {
			if h.stop != nil {
				stops = append(stops, h.stop)
			}
			delete(s.watches, k)
		}
		s.mu.Unlock()

		for _, stopFn := range stops {
			stopFn()
		}
		s.wg.Wait()
		s.queryCache.Clear()

		// Persist latest index state to file_index.snap if DataDir still exists.
		if info, err := os.Stat(s.st.DataDir()); err == nil && info.IsDir() {
			if err := s.flushSnapshotIfNeeded(true); err != nil {
				s.closeErr = err
			}
		}
	})
	return s.closeErr
}

// crawlRootsParallel walks all enabled roots concurrently while strictly evaluating exclusions
// relative to each root's own path and deduplicating overlapping root entries.
func crawlRootsParallel(ctx context.Context, roots []IndexRoot, matcher excludeMatcher, caseFold bool) ([]rawRecord, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(roots) == 1 {
		recs := walkSubtreeRecords(ctx, roots[0].Path, roots[0].Path, matcher, caseFold)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return recs, nil
	}

	perRoot := make([][]rawRecord, len(roots))
	workers := min(len(roots), max(2, runtime.GOMAXPROCS(0)))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup

	for i := range roots {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, rootPath string) {
			defer wg.Done()
			defer func() { <-sem }()
			perRoot[idx] = walkSubtreeRecords(ctx, rootPath, rootPath, matcher, caseFold)
		}(i, roots[i].Path)
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	totalEst := 0
	for _, list := range perRoot {
		totalEst += len(list)
	}
	merged := make([]rawRecord, 0, totalEst)
	seen := make(map[string]struct{}, totalEst)

	for _, list := range perRoot {
		for i := range list {
			rec := &list[i]
			fp := joinDirAndName(rec.dir, rec.name)
			// Verify against deepest owning enabled root in case of nested roots.
			under, excluded := isPathExcludedUnderRoots(roots, matcher, fp, caseFold)
			if !under || excluded {
				continue
			}
			pkey := makePathKey(fp, caseFold)
			if _, dup := seen[pkey]; dup {
				continue
			}
			seen[pkey] = struct{}{}
			merged = append(merged, *rec)
		}
	}
	return merged, nil
}

// walkSubtreeRecords traverses startDir inside rootPath, checking exclusions strictly against
// the relative path under rootPath (NEVER inspecting parent folders above rootPath!).
func walkSubtreeRecords(ctx context.Context, rootPath, startDir string, matcher excludeMatcher, caseFold bool) []rawRecord {
	cleanRoot := filepath.Clean(rootPath)
	cleanStart := filepath.Clean(startDir)

	info, err := os.Lstat(cleanStart)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil
	}

	var out []rawRecord
	step := 0

	_ = filepath.WalkDir(cleanStart, func(curPath string, d fs.DirEntry, walkErr error) error {
		step++
		if step&0x3FF == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if d != nil && d.IsDir() && curPath != cleanStart {
				return filepath.SkipDir
			}
			return nil
		}

		// Never follow symlinks (files or directories) to avoid infinite loops and out-of-root escapes.
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Skip the startDir container itself (root container is not an item; directory upsert adds startDir before calling walkSubtreeRecords).
		if curPath == cleanStart || makePathKey(curPath, caseFold) == makePathKey(cleanStart, caseFold) {
			return nil
		}

		relSlash, under := relToRootSlash(cleanRoot, curPath, caseFold)
		if !under || relSlash == "" {
			return nil
		}

		if matcher.MatchRelSlash(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		fi, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}

		isDir := d.IsDir()
		size := fi.Size()
		if isDir {
			size = 0
		}

		out = append(out, rawRecord{
			dir:     filepath.Dir(curPath),
			name:    d.Name(),
			size:    size,
			modTime: fi.ModTime().UnixMilli(),
			isDir:   isDir,
		})
		return nil
	})

	return out
}
