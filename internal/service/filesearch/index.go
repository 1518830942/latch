package filesearch

import (
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/1518830942/mybox/internal/pinyin"
)

const defaultSearchLimit = 80

type fileKind uint8

const (
	kindFile fileKind = iota
	kindDir
	kindDoc
	kindImage
	kindCode
	kindArchive
	kindMedia
	kindCountMax
)

var kindNames = [kindCountMax]string{
	kindFile:    "file",
	kindDir:     "dir",
	kindDoc:     "doc",
	kindImage:   "image",
	kindCode:    "code",
	kindArchive: "archive",
	kindMedia:   "media",
}

func (k fileKind) String() string {
	if k < kindCountMax {
		return kindNames[k]
	}
	return "file"
}

func parseKindName(s string) (fileKind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "file":
		return kindFile, true
	case "dir":
		return kindDir, true
	case "doc":
		return kindDoc, true
	case "image":
		return kindImage, true
	case "code":
		return kindCode, true
	case "archive":
		return kindArchive, true
	case "media":
		return kindMedia, true
	default:
		return kindFile, false
	}
}

var defaultExcludesList = []string{
	".git",
	"node_modules",
	".svn",
	".hg",
	"__pycache__",
	".DS_Store",
	"Library/Caches",
	"AppData/Local/Temp",
	".Trash",
	"$RECYCLE.BIN",
	"target",
	"build/release",
}

// DefaultExcludes returns a fresh copy of the cross-platform default relative exclusion patterns.
func DefaultExcludes() []string {
	out := make([]string, len(defaultExcludesList))
	copy(out, defaultExcludesList)
	return out
}

func defaultCaseFold() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "windows"
}

// extractExt returns the lowercase extension without leading dot (e.g. "pdf"), or "" for directories.
func extractExt(name string, isDir bool) string {
	if isDir || name == "" {
		return ""
	}
	idx := strings.LastIndexByte(name, '.')
	if idx < 0 || idx+1 >= len(name) {
		return ""
	}
	return strings.ToLower(name[idx+1:])
}

func classifyKind(name, ext string, isDir bool) fileKind {
	if isDir {
		return kindDir
	}
	switch ext {
	case "pdf", "doc", "docx", "xls", "xlsx", "csv", "ppt", "pptx",
		"txt", "md", "markdown", "rtf", "odt", "ods", "odp",
		"pages", "numbers", "key", "epub", "mobi", "wps", "ofd":
		return kindDoc
	case "png", "jpg", "jpeg", "gif", "webp", "svg", "bmp", "ico",
		"icns", "tif", "tiff", "heic", "heif", "avif", "psd", "ai",
		"sketch", "raw", "cr2", "nef", "dng":
		return kindImage
	case "go", "js", "mjs", "cjs", "ts", "cts", "jsx", "tsx",
		"py", "pyi", "java", "kt", "kts", "c", "h", "cc", "cpp", "cxx",
		"hpp", "hxx", "cs", "rs", "rb", "php", "swift", "m", "mm",
		"scala", "lua", "pl", "r", "dart", "zig", "nim", "ex", "exs",
		"erl", "hs", "clj", "sh", "bash", "zsh", "fish", "ps1", "bat",
		"cmd", "sql", "html", "htm", "css", "scss", "sass", "less",
		"vue", "svelte", "json", "jsonc", "json5", "yaml", "yml",
		"toml", "xml", "ini", "conf", "cfg", "env", "gitignore",
		"dockerignore", "dockerfile", "makefile", "cmake", "gradle",
		"proto", "graphql", "wasm":
		return kindCode
	case "zip", "rar", "7z", "tar", "gz", "tgz", "bz2", "tbz2",
		"xz", "txz", "zst", "lz4", "cab", "iso", "dmg", "pkg",
		"deb", "rpm", "apk", "ipa":
		return kindArchive
	case "mp3", "wav", "flac", "aac", "m4a", "ogg", "opus", "wma",
		"aiff", "alac", "mp4", "mkv", "mov", "avi", "wmv", "flv",
		"webm", "m4v", "mts", "m2ts", "mpg", "mpeg", "3gp":
		return kindMedia
	}

	if ext == "" {
		switch strings.ToLower(name) {
		case "makefile", "dockerfile", "jenkinsfile", "vagrantfile", "gemfile", "rakefile", "procfile":
			return kindCode
		case "readme", "license", "changelog", "copying":
			return kindDoc
		}
	}
	return kindFile
}

// excludeMatcher evaluates exclusions strictly against relative slash-normalized paths under an IndexRoot.
type excludeMatcher struct {
	segExact []string // single-segment exact lowercase matches (e.g. "node_modules", ".git")
	segGlobs []string // single-segment wildcard patterns (e.g. "*.tmp")
	subPaths []string // multi-segment relative sub-paths (e.g. "appdata/local/temp", "library/caches")
}

func compileExcludes(patterns []string) excludeMatcher {
	var m excludeMatcher
	seenExact := make(map[string]struct{}, len(patterns))
	seenGlob := make(map[string]struct{})
	seenSub := make(map[string]struct{}, len(patterns))

	for _, raw := range patterns {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		p = normalizeSlashesCollapse(p)
		p = strings.Trim(p, "/")
		if p == "" {
			continue
		}
		lower := strings.ToLower(p)
		if strings.IndexByte(lower, '/') >= 0 {
			if _, ok := seenSub[lower]; !ok {
				seenSub[lower] = struct{}{}
				m.subPaths = append(m.subPaths, lower)
			}
			continue
		}
		if strings.ContainsAny(lower, "*?[") {
			if _, ok := seenGlob[lower]; !ok {
				seenGlob[lower] = struct{}{}
				m.segGlobs = append(m.segGlobs, lower)
			}
			continue
		}
		if _, ok := seenExact[lower]; !ok {
			seenExact[lower] = struct{}{}
			m.segExact = append(m.segExact, lower)
		}
	}
	return m
}

// MatchRelSlash reports whether a slash-separated path relative to an IndexRoot matches any exclude rule.
// Callers MUST pass the relative path inside root.Path (never parent components of root.Path).
func (m excludeMatcher) MatchRelSlash(relSlash string) bool {
	if relSlash == "" || relSlash == "." {
		return false
	}
	if len(m.segExact) == 0 && len(m.segGlobs) == 0 && len(m.subPaths) == 0 {
		return false
	}

	norm := strings.Trim(normalizeSlashesCollapse(relSlash), "/")
	if norm == "" || norm == "." {
		return false
	}
	relLower := strings.ToLower(norm)

	// 1. Check single-segment exact and glob rules across each relative path component.
	if len(m.segExact) > 0 || len(m.segGlobs) > 0 {
		rem := relLower
		for rem != "" {
			var seg string
			if idx := strings.IndexByte(rem, '/'); idx >= 0 {
				seg = rem[:idx]
				rem = rem[idx+1:]
			} else {
				seg = rem
				rem = ""
			}
			if seg == "" {
				continue
			}
			for _, ex := range m.segExact {
				if seg == ex {
					return true
				}
			}
			for _, gl := range m.segGlobs {
				if matched, err := path.Match(gl, seg); err == nil && matched {
					return true
				}
			}
		}
	}

	// 2. Check multi-segment relative sub-path rules strictly on '/' segment boundaries.
	for _, sub := range m.subPaths {
		if hasSegmentSubpath(relLower, sub) {
			return true
		}
	}
	return false
}

func hasSegmentSubpath(relLower, subLower string) bool {
	if len(subLower) > len(relLower) {
		return false
	}
	if relLower == subLower {
		return true
	}
	if strings.HasPrefix(relLower, subLower) && relLower[len(subLower)] == '/' {
		return true
	}
	if strings.HasSuffix(relLower, subLower) && relLower[len(relLower)-len(subLower)-1] == '/' {
		return true
	}
	start := 0
	for {
		idx := strings.Index(relLower[start:], subLower)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(subLower)
		prevOK := pos == 0 || relLower[pos-1] == '/'
		nextOK := end == len(relLower) || relLower[end] == '/'
		if prevOK && nextOK {
			return true
		}
		start = pos + 1
		if start >= len(relLower) {
			return false
		}
	}
}

func normalizeSlashesCollapse(p string) string {
	hasBack := strings.IndexByte(p, '\\') >= 0
	hasDouble := strings.Contains(p, "//") || strings.Contains(p, `\\`)
	if !hasBack && !hasDouble {
		return p
	}
	var sb strings.Builder
	sb.Grow(len(p))
	prevSlash := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '\\' || c == '/' {
			if !prevSlash {
				sb.WriteByte('/')
				prevSlash = true
			}
			continue
		}
		prevSlash = false
		sb.WriteByte(c)
	}
	return sb.String()
}

func canonicalPathSlash(p string) string {
	if p == "" {
		return ""
	}
	s := normalizeSlashesCollapse(p)
	// Preserve root "/" or Windows drive root "C:/".
	if len(s) > 1 && s[len(s)-1] == '/' {
		if !(len(s) == 3 && isDriveLetter(s[0]) && s[1] == ':') {
			s = s[:len(s)-1]
		}
	}
	return s
}

func isDriveLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func makePathKey(p string, caseFold bool) string {
	s := canonicalPathSlash(p)
	if caseFold || (len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':') {
		return strings.ToLower(s)
	}
	return s
}

// relToRootSlash computes the relative slash-separated path of fullPath inside rootPath.
// It returns ("", true) when fullPath equals rootPath, (rel, true) when fullPath is strictly
// inside rootPath, and ("", false) when fullPath is outside rootPath.
func relToRootSlash(rootPath, fullPath string, caseFold bool) (string, bool) {
	rSlash := canonicalPathSlash(rootPath)
	fSlash := canonicalPathSlash(fullPath)
	if rSlash == "" || fSlash == "" {
		return "", false
	}

	fold := caseFold || (len(rSlash) >= 2 && isDriveLetter(rSlash[0]) && rSlash[1] == ':')
	rCmp := rSlash
	fCmp := fSlash
	if fold {
		rCmp = strings.ToLower(rSlash)
		fCmp = strings.ToLower(fSlash)
	}

	if fCmp == rCmp {
		return "", true
	}

	if rCmp == "/" {
		if strings.HasPrefix(fCmp, "/") {
			return strings.TrimPrefix(fSlash, "/"), true
		}
		return "", false
	}
	if len(rCmp) == 3 && isDriveLetter(rCmp[0]) && rCmp[1] == ':' && rCmp[2] == '/' {
		if strings.HasPrefix(fCmp, rCmp) {
			return fSlash[3:], true
		}
		return "", false
	}

	if len(fCmp) > len(rCmp) && strings.HasPrefix(fCmp, rCmp) && fCmp[len(rCmp)] == '/' {
		return fSlash[len(rSlash)+1:], true
	}
	return "", false
}

// findOwningEnabledRoot locates the deepest enabled IndexRoot containing fullPath and returns
// both the owning root and fullPath's slash-normalized relative path inside that root.
func findOwningEnabledRoot(roots []IndexRoot, fullPath string, caseFold bool) (IndexRoot, string, bool) {
	var best IndexRoot
	var bestRel string
	bestLen := -1

	for _, r := range roots {
		if !r.Enabled || r.Path == "" {
			continue
		}
		rel, ok := relToRootSlash(r.Path, fullPath, caseFold)
		if !ok {
			continue
		}
		rLen := len(canonicalPathSlash(r.Path))
		if rLen > bestLen {
			best = r
			bestRel = rel
			bestLen = rLen
		}
	}
	if bestLen < 0 {
		return IndexRoot{}, "", false
	}
	return best, bestRel, true
}

func isPathExcludedUnderRoots(roots []IndexRoot, matcher excludeMatcher, fullPath string, caseFold bool) (underEnabledRoot bool, excluded bool) {
	_, rel, ok := findOwningEnabledRoot(roots, fullPath, caseFold)
	if !ok {
		return false, true
	}
	if rel == "" {
		return true, false
	}
	return true, matcher.MatchRelSlash(rel)
}

func dirSeparatorStr(dir string) string {
	if dir == "" {
		return ""
	}
	last := dir[len(dir)-1]
	if last == '/' || last == '\\' {
		return ""
	}
	if strings.IndexByte(dir, '\\') >= 0 && strings.IndexByte(dir, '/') < 0 {
		return `\`
	}
	if dir[0] == '/' {
		return "/"
	}
	return string(filepath.Separator)
}

func joinDirAndName(dir, name string) string {
	if dir == "" {
		return name
	}
	sep := dirSeparatorStr(dir)
	if sep == "" {
		return dir + name
	}
	return dir + sep + name
}

func splitDirAndName(fullPath string) (string, string) {
	if fullPath == "" {
		return "", ""
	}
	// Support Windows backslash paths even when tested on POSIX platforms.
	if strings.IndexByte(fullPath, '\\') >= 0 && strings.IndexByte(fullPath, '/') < 0 {
		clean := strings.TrimRight(fullPath, `\`)
		idx := strings.LastIndexByte(clean, '\\')
		if idx < 0 {
			return "", clean
		}
		if idx == 2 && isDriveLetter(clean[0]) && clean[1] == ':' {
			return clean[:3], clean[3:]
		}
		return clean[:idx], clean[idx+1:]
	}
	clean := filepath.Clean(fullPath)
	return filepath.Dir(clean), filepath.Base(clean)
}

// compareVirtualPath compares joinDirAndName(dirA, nameA) with joinDirAndName(dirB, nameB)
// lexicographically with zero heap allocations.
func compareVirtualPath(dirA, nameA, dirB, nameB string) int {
	sepA := dirSeparatorStr(dirA)
	sepB := dirSeparatorStr(dirB)
	if dirA == dirB && sepA == sepB {
		return strings.Compare(nameA, nameB)
	}

	lenA := len(dirA) + len(sepA) + len(nameA)
	lenB := len(dirB) + len(sepB) + len(nameB)
	minLen := lenA
	if lenB < minLen {
		minLen = lenB
	}

	dLenA, dsLenA := len(dirA), len(dirA)+len(sepA)
	dLenB, dsLenB := len(dirB), len(dirB)+len(sepB)

	for i := 0; i < minLen; i++ {
		var ba byte
		if i < dLenA {
			ba = dirA[i]
		} else if i < dsLenA {
			ba = sepA[i-dLenA]
		} else {
			ba = nameA[i-dsLenA]
		}

		var bb byte
		if i < dLenB {
			bb = dirB[i]
		} else if i < dsLenB {
			bb = sepB[i-dLenB]
		} else {
			bb = nameB[i-dsLenB]
		}

		if ba < bb {
			return -1
		}
		if ba > bb {
			return 1
		}
	}

	if lenA < lenB {
		return -1
	}
	if lenA > lenB {
		return 1
	}
	return 0
}

type dirMeta struct {
	tokens    pinyin.Tokens
	segTokens []pinyin.Tokens
	mask      uint64
	entryIDs  []uint32
}

func buildDirMeta(dirPath string) dirMeta {
	slashDir := normalizeSlashesCollapse(dirPath)
	fullTok := pinyin.Build(slashDir)
	mask := fullTok.Mask

	rawSegs := strings.FieldsFunc(slashDir, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	var segToks []pinyin.Tokens
	if len(rawSegs) > 0 {
		segToks = make([]pinyin.Tokens, 0, len(rawSegs))
		for _, seg := range rawSegs {
			if seg == "" {
				continue
			}
			st := pinyin.Build(seg)
			mask |= st.Mask
			segToks = append(segToks, st)
		}
	}

	return dirMeta{
		tokens:    fullTok,
		segTokens: segToks,
		mask:      mask,
	}
}

type fileEntry struct {
	name    string
	ext     string
	tokens  pinyin.Tokens
	dirMask uint64
	size    int64
	modTime int64
	dirID   uint32
	kind    fileKind
	isDir   bool
	deleted bool
}

type rawRecord struct {
	dir       string
	name      string
	ext       string
	size      int64
	modTime   int64
	isDir     bool
	kind      fileKind
	hasTokens bool
	tokens    pinyin.Tokens
}

type entryLookupKey struct {
	dirID   uint32
	nameKey string
}

func makeNameKey(name string, caseFold bool) string {
	if !caseFold {
		return name
	}
	return strings.ToLower(name)
}

// fileIndex is an immutable-once-published compact directory-deduplicated in-memory file index.
type fileIndex struct {
	gen      uint64
	caseFold bool

	dirs     []string
	dirMap   map[string]uint32
	dirInfos []dirMeta

	entries      []fileEntry
	entryMap     map[entryLookupKey]uint32
	recentOrder  []uint32
	activeCount  int
	dirCount     int
	kindCounts   [kindCountMax]int
	deletedCount int
}

func newEmptyFileIndex(caseFold bool) *fileIndex {
	return &fileIndex{
		caseFold: caseFold,
		dirMap:   make(map[string]uint32),
		entryMap: make(map[entryLookupKey]uint32),
	}
}

func buildFileIndex(records []rawRecord, caseFold bool) *fileIndex {
	if len(records) == 0 {
		return newEmptyFileIndex(caseFold)
	}

	// Precompute missing tokens/ext/kind in parallel when batch is large.
	const parallelThreshold = 2048
	if len(records) >= parallelThreshold {
		workers := min(8, max(2, runtime.GOMAXPROCS(0)))
		chunk := (len(records) + workers - 1) / workers
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			start := w * chunk
			if start >= len(records) {
				break
			}
			end := min(len(records), start+chunk)
			wg.Add(1)
			go func(slice []rawRecord) {
				defer wg.Done()
				for i := range slice {
					hydrateRawRecord(&slice[i])
				}
			}(records[start:end])
		}
		wg.Wait()
	} else {
		for i := range records {
			hydrateRawRecord(&records[i])
		}
	}

	estDirs := max(16, len(records)/16)
	idx := &fileIndex{
		caseFold: caseFold,
		dirs:     make([]string, 0, estDirs),
		dirMap:   make(map[string]uint32, estDirs),
		dirInfos: make([]dirMeta, 0, estDirs),
		entries:  make([]fileEntry, 0, len(records)),
		entryMap: make(map[entryLookupKey]uint32, len(records)),
	}

	for i := range records {
		rec := &records[i]
		if rec.name == "" {
			continue
		}
		idx.upsertPrebuiltRecord(rec)
	}

	idx.rebuildRecentOrder()
	return idx
}

func hydrateRawRecord(rec *rawRecord) {
	if rec.isDir {
		rec.ext = ""
		rec.kind = kindDir
		rec.size = 0
	} else {
		if rec.ext == "" {
			rec.ext = extractExt(rec.name, false)
		}
		if rec.kind == 0 {
			rec.kind = classifyKind(rec.name, rec.ext, false)
		}
	}
	if !rec.hasTokens {
		rec.tokens = pinyin.Build(rec.name)
		rec.hasTokens = true
	}
}

func (idx *fileIndex) internDir(dirPath string, updateDisplay bool) uint32 {
	key := makePathKey(dirPath, idx.caseFold)
	if id, ok := idx.dirMap[key]; ok {
		if updateDisplay && idx.dirs[id] != dirPath {
			idx.dirs[id] = dirPath
			existingIDs := idx.dirInfos[id].entryIDs
			meta := buildDirMeta(dirPath)
			meta.entryIDs = existingIDs
			idx.dirInfos[id] = meta
			for _, eid := range existingIDs {
				if int(eid) < len(idx.entries) && !idx.entries[eid].deleted {
					idx.entries[eid].dirMask = meta.mask
				}
			}
		}
		return id
	}
	id := uint32(len(idx.dirs))
	idx.dirs = append(idx.dirs, dirPath)
	idx.dirInfos = append(idx.dirInfos, buildDirMeta(dirPath))
	idx.dirMap[key] = id
	return id
}

func (idx *fileIndex) upsertPrebuiltRecord(rec *rawRecord) {
	dirID := idx.internDir(rec.dir, true)
	dMask := idx.dirInfos[dirID].mask
	ekey := entryLookupKey{
		dirID:   dirID,
		nameKey: makeNameKey(rec.name, idx.caseFold),
	}

	if existingID, ok := idx.entryMap[ekey]; ok && int(existingID) < len(idx.entries) && !idx.entries[existingID].deleted {
		prev := &idx.entries[existingID]
		// Adjust counters for previous state.
		if prev.isDir {
			idx.dirCount--
		}
		idx.kindCounts[prev.kind]--

		oldDirID := prev.dirID
		*prev = fileEntry{
			name:    rec.name,
			ext:     rec.ext,
			tokens:  rec.tokens,
			dirMask: dMask,
			size:    rec.size,
			modTime: rec.modTime,
			dirID:   dirID,
			kind:    rec.kind,
			isDir:   rec.isDir,
			deleted: false,
		}
		if oldDirID != dirID {
			idx.dirInfos[dirID].entryIDs = append(idx.dirInfos[dirID].entryIDs, existingID)
		}

		if rec.isDir {
			idx.dirCount++
		}
		idx.kindCounts[rec.kind]++
		return
	}

	eid := uint32(len(idx.entries))
	idx.entries = append(idx.entries, fileEntry{
		name:    rec.name,
		ext:     rec.ext,
		tokens:  rec.tokens,
		dirMask: dMask,
		size:    rec.size,
		modTime: rec.modTime,
		dirID:   dirID,
		kind:    rec.kind,
		isDir:   rec.isDir,
		deleted: false,
	})
	idx.entryMap[ekey] = eid
	idx.dirInfos[dirID].entryIDs = append(idx.dirInfos[dirID].entryIDs, eid)
	idx.activeCount++
	if rec.isDir {
		idx.dirCount++
	}
	idx.kindCounts[rec.kind]++
}

func (idx *fileIndex) tombstoneEntry(eid uint32) bool {
	if int(eid) >= len(idx.entries) {
		return false
	}
	e := &idx.entries[eid]
	if e.deleted {
		return false
	}
	delete(idx.entryMap, entryLookupKey{
		dirID:   e.dirID,
		nameKey: makeNameKey(e.name, idx.caseFold),
	})

	e.deleted = true
	idx.deletedCount++
	idx.activeCount--
	if e.isDir {
		idx.dirCount--
	}
	idx.kindCounts[e.kind]--
	return true
}

// removePathCascade removes targetPath itself (O(1)) and cascades across all descendant files and subdirectories.
// When stillExistsWithDifferentCase is non-nil (on case-insensitive filesystems), a stale remove event for an old
// case name will not delete an entry that was already updated in-place to a different on-disk case.
func (idx *fileIndex) removePathCascade(targetPath string, stillExistsWithDifferentCase func(entryFullPath, entryName, eventBaseName string) bool) int {
	removed := 0
	evDir, evBase := splitDirAndName(targetPath)
	if dirID, dirOK := idx.dirMap[makePathKey(evDir, idx.caseFold)]; dirOK && evBase != "" {
		ekey := entryLookupKey{
			dirID:   dirID,
			nameKey: makeNameKey(evBase, idx.caseFold),
		}
		if eid, ok := idx.entryMap[ekey]; ok && int(eid) < len(idx.entries) && !idx.entries[eid].deleted {
			e := &idx.entries[eid]
			if idx.caseFold && stillExistsWithDifferentCase != nil && e.name != evBase {
				full := joinDirAndName(idx.dirs[e.dirID], e.name)
				if stillExistsWithDifferentCase(full, e.name, evBase) {
					return 0
				}
			}
			if idx.tombstoneEntry(eid) {
				removed++
			}
		}
	}

	// Cascade delete any indexed entries whose parent directory is targetPath or a subdirectory of targetPath.
	for dirID, dPath := range idx.dirs {
		if _, under := relToRootSlash(targetPath, dPath, idx.caseFold); !under {
			continue
		}
		for _, eid := range idx.dirInfos[dirID].entryIDs {
			if idx.tombstoneEntry(eid) {
				removed++
			}
		}
	}
	return removed
}

func (idx *fileIndex) rebuildRecentOrder() {
	order := make([]uint32, 0, idx.activeCount)
	for i := range idx.entries {
		if !idx.entries[i].deleted {
			order = append(order, uint32(i))
		}
	}
	slices.SortFunc(order, func(a, b uint32) int {
		ea := &idx.entries[a]
		eb := &idx.entries[b]
		if ea.modTime != eb.modTime {
			if ea.modTime > eb.modTime {
				return -1
			}
			return 1
		}
		return compareVirtualPath(idx.dirs[ea.dirID], ea.name, idx.dirs[eb.dirID], eb.name)
	})
	idx.recentOrder = order
}

// cloneForMutation creates a deep mutable copy of idx so published fileIndex instances remain 100% immutable.
func (idx *fileIndex) cloneForMutation() *fileIndex {
	if idx == nil {
		return newEmptyFileIndex(defaultCaseFold())
	}

	// If tombstones exceed 25% (and > 512), compact into a fresh dense index directly.
	if idx.deletedCount > 512 && idx.deletedCount*4 > len(idx.entries) {
		recs := make([]rawRecord, 0, idx.activeCount)
		for i := range idx.entries {
			e := &idx.entries[i]
			if e.deleted {
				continue
			}
			recs = append(recs, rawRecord{
				dir:       idx.dirs[e.dirID],
				name:      e.name,
				ext:       e.ext,
				size:      e.size,
				modTime:   e.modTime,
				isDir:     e.isDir,
				kind:      e.kind,
				hasTokens: true,
				tokens:    e.tokens,
			})
		}
		return buildFileIndex(recs, idx.caseFold)
	}

	dirs := make([]string, len(idx.dirs))
	copy(dirs, idx.dirs)

	dirMap := make(map[string]uint32, len(idx.dirMap))
	for k, v := range idx.dirMap {
		dirMap[k] = v
	}

	dirInfos := make([]dirMeta, len(idx.dirInfos))
	for i := range idx.dirInfos {
		src := &idx.dirInfos[i]
		ids := make([]uint32, len(src.entryIDs))
		copy(ids, src.entryIDs)
		dirInfos[i] = dirMeta{
			tokens:    src.tokens,
			segTokens: src.segTokens, // immutable after creation
			mask:      src.mask,
			entryIDs:  ids,
		}
	}

	entries := make([]fileEntry, len(idx.entries))
	copy(entries, idx.entries)

	entryMap := make(map[entryLookupKey]uint32, len(idx.entryMap))
	for k, v := range idx.entryMap {
		entryMap[k] = v
	}

	recentOrder := make([]uint32, len(idx.recentOrder))
	copy(recentOrder, idx.recentOrder)

	return &fileIndex{
		gen:          idx.gen,
		caseFold:     idx.caseFold,
		dirs:         dirs,
		dirMap:       dirMap,
		dirInfos:     dirInfos,
		entries:      entries,
		entryMap:     entryMap,
		recentOrder:  recentOrder,
		activeCount:  idx.activeCount,
		dirCount:     idx.dirCount,
		kindCounts:   idx.kindCounts,
		deletedCount: idx.deletedCount,
	}
}

// pruneByRootsAndExcludes returns a new immutable fileIndex retaining only entries that belong
// to an enabled IndexRoot and do not match the relative exclusion rules.
func (idx *fileIndex) pruneByRootsAndExcludes(roots []IndexRoot, matcher excludeMatcher) (*fileIndex, bool) {
	if idx == nil || idx.activeCount == 0 {
		return idx, false
	}

	next := idx.cloneForMutation()
	changed := false
	for i := range next.entries {
		e := &next.entries[i]
		if e.deleted {
			continue
		}
		fullPath := joinDirAndName(next.dirs[e.dirID], e.name)
		underRoot, excluded := isPathExcludedUnderRoots(roots, matcher, fullPath, next.caseFold)
		if !underRoot || excluded {
			if next.tombstoneEntry(uint32(i)) {
				changed = true
			}
		}
	}
	if !changed {
		return idx, false
	}
	// Preserve existing relative order in recentOrder by simply filtering out tombstones!
	filtered := next.recentOrder[:0]
	for _, eid := range next.recentOrder {
		if !next.entries[eid].deleted {
			filtered = append(filtered, eid)
		}
	}
	next.recentOrder = filtered
	return next, true
}

func (idx *fileIndex) materializeFileItem(eid uint32, score int) FileItem {
	e := &idx.entries[eid]
	dir := idx.dirs[e.dirID]
	return FileItem{
		Path:    joinDirAndName(dir, e.name),
		Name:    e.name,
		Dir:     dir,
		Ext:     e.ext,
		Kind:    e.kind.String(),
		IsDir:   e.isDir,
		Size:    e.size,
		ModTime: e.modTime,
		Score:   score,
	}
}

// --- Query Parsing & Scoring Engine ---

type kindFilterMode uint8

const (
	filterAll kindFilterMode = iota
	filterOnlyDir
	filterOnlyFile
	filterExactKind
	filterImpossible
)

type pathQueryTerm struct {
	segs          []pinyin.Query
	trailingSlash bool
}

type parsedQuery struct {
	limit       int
	filterMode  kindFilterMode
	exactKind   fileKind
	exts        []string
	pathTerms   []pathQueryTerm
	hasPlain    bool
	plainFullQ  pinyin.Query
	plainSubQs  []pinyin.Query
	hasKeywords bool
	totalMask   uint64
}

func parseSearchQuery(opts SearchOptions) parsedQuery {
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}

	pq := parsedQuery{
		limit:      limit,
		filterMode: filterAll,
	}

	// 1. Parse SearchOptions.Kind
	rawKind := strings.ToLower(strings.TrimSpace(opts.Kind))
	switch rawKind {
	case "", "all":
		pq.filterMode = filterAll
	case "dir":
		pq.filterMode = filterOnlyDir
	case "file":
		pq.filterMode = filterOnlyFile
	default:
		if fk, ok := parseKindName(rawKind); ok && fk != kindDir && fk != kindFile {
			pq.filterMode = filterExactKind
			pq.exactKind = fk
		} else {
			pq.filterMode = filterImpossible
		}
	}

	// 2. Tokenize query modifiers and terms
	fields := strings.Fields(strings.TrimSpace(opts.Query))
	var modOnlyDir, modOnlyFile bool
	var rawTerms []string
	var bareDotExts []string

	for _, tok := range fields {
		lower := strings.ToLower(tok)

		if lower == "dir:" {
			modOnlyDir = true
			continue
		}
		if strings.HasPrefix(lower, "dir:") {
			modOnlyDir = true
			rest := tok[4:]
			if rest != "" {
				rawTerms = append(rawTerms, rest)
			}
			continue
		}

		if lower == "file:" {
			modOnlyFile = true
			continue
		}
		if strings.HasPrefix(lower, "file:") {
			modOnlyFile = true
			rest := tok[5:]
			if rest != "" {
				rawTerms = append(rawTerms, rest)
			}
			continue
		}

		if strings.HasPrefix(lower, "ext:") {
			extPart := lower[4:]
			for _, sub := range strings.Split(extPart, ",") {
				cleanExt := strings.TrimPrefix(strings.TrimSpace(sub), ".")
				if cleanExt != "" && !slices.Contains(pq.exts, cleanExt) {
					pq.exts = append(pq.exts, cleanExt)
				}
			}
			continue
		}

		if isBareDotExtToken(tok) {
			bareDotExts = append(bareDotExts, tok)
			continue
		}

		rawTerms = append(rawTerms, tok)
	}

	// Apply dir: / file: modifiers conjunctively with SearchOptions.Kind.
	if modOnlyDir && modOnlyFile {
		pq.filterMode = filterImpossible
	} else if modOnlyDir {
		switch pq.filterMode {
		case filterAll, filterOnlyDir:
			pq.filterMode = filterOnlyDir
		default:
			pq.filterMode = filterImpossible
		}
	} else if modOnlyFile {
		switch pq.filterMode {
		case filterAll:
			pq.filterMode = filterOnlyFile
		case filterOnlyDir:
			pq.filterMode = filterImpossible
		}
	}

	// Bare ".pdf" tokens act as extension filters unless the query explicitly restricts to directories.
	for _, btok := range bareDotExts {
		if pq.filterMode == filterOnlyDir {
			rawTerms = append(rawTerms, btok)
		} else {
			cleanExt := strings.ToLower(btok[1:])
			if !slices.Contains(pq.exts, cleanExt) {
				pq.exts = append(pq.exts, cleanExt)
			}
		}
	}

	if len(pq.exts) > 0 {
		// Extension filters only match non-directory files.
		if pq.filterMode == filterOnlyDir {
			pq.filterMode = filterImpossible
		}
	}

	// 3. Classify remaining terms into path terms (containing '/' or '\') and plain words.
	var plainWords []string
	for _, term := range rawTerms {
		if strings.IndexByte(term, '/') >= 0 || strings.IndexByte(term, '\\') >= 0 {
			normSlash := normalizeSlashesCollapse(term)
			trailing := len(normSlash) > 1 && normSlash[len(normSlash)-1] == '/'
			parts := strings.Split(normSlash, "/")
			var segQs []pinyin.Query
			for _, part := range parts {
				if part == "" {
					continue
				}
				sq := pinyin.PrepareQuery(part)
				if sq.Norm != "" {
					segQs = append(segQs, sq)
					pq.totalMask |= sq.Mask
				}
			}
			if len(segQs) > 0 {
				pq.pathTerms = append(pq.pathTerms, pathQueryTerm{
					segs:          segQs,
					trailingSlash: trailing,
				})
			}
		} else {
			wq := pinyin.PrepareQuery(term)
			if wq.Norm != "" {
				plainWords = append(plainWords, term)
				pq.plainSubQs = append(pq.plainSubQs, wq)
				pq.totalMask |= wq.Mask
			}
		}
	}

	if len(plainWords) > 0 {
		fullQ := pinyin.PrepareQuery(strings.Join(plainWords, " "))
		if fullQ.Norm != "" {
			pq.hasPlain = true
			pq.plainFullQ = fullQ
			pq.totalMask |= fullQ.Mask
		}
	}

	pq.hasKeywords = len(pq.pathTerms) > 0 || pq.hasPlain
	return pq
}

func isBareDotExtToken(tok string) bool {
	if len(tok) < 2 || len(tok) > 13 || tok[0] != '.' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		b := tok[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum {
			return false
		}
	}
	return true
}

func (pq *parsedQuery) matchesEntryFilter(isDir bool, kind fileKind, ext string) bool {
	switch pq.filterMode {
	case filterImpossible:
		return false
	case filterOnlyDir:
		if !isDir {
			return false
		}
	case filterOnlyFile:
		if isDir {
			return false
		}
	case filterExactKind:
		if isDir || kind != pq.exactKind {
			return false
		}
	}

	if len(pq.exts) > 0 {
		if isDir || ext == "" {
			return false
		}
		matchedExt := false
		for _, wantExt := range pq.exts {
			if ext == wantExt {
				matchedExt = true
				break
			}
		}
		if !matchedExt {
			return false
		}
	}
	return true
}

func matchDirBest(wq pinyin.Query, dm *dirMeta) (int, bool) {
	best := 0
	matched := false
	if s, ok := pinyin.MatchTokens(wq, dm.tokens); ok {
		best = s
		matched = true
	}
	for i := range dm.segTokens {
		if s, ok := pinyin.MatchTokens(wq, dm.segTokens[i]); ok && s > best {
			best = s
			matched = true
		}
	}
	return best, matched
}

func scoreSingleWord(wq pinyin.Query, ext string, isDir bool, nameTok *pinyin.Tokens, dm *dirMeta) (int, bool) {
	ns, nOK := pinyin.MatchTokens(wq, *nameTok)
	ds, dOK := matchDirBest(wq, dm)
	if !nOK && !dOK {
		return 0, false
	}
	if nOK {
		score := ns * 2
		if !isDir && ext != "" && len(nameTok.Lower) > len(ext)+1 {
			stemLower := nameTok.Lower[:len(nameTok.Lower)-len(ext)-1]
			if stemLower == wq.Norm {
				score += 120
			}
		}
		if dOK {
			score += ds / 8
		}
		return score, true
	}
	return max(1, ds/2), true
}

func matchOrderedDirSegments(qSegs []pinyin.Query, dirSegs []pinyin.Tokens) (int, bool) {
	pLen := len(qSegs)
	mLen := len(dirSegs)
	if pLen == 0 || pLen > mLen {
		return 0, false
	}
	if pLen == 1 {
		best := 0
		okAny := false
		for j := 0; j < mLen; j++ {
			if s, ok := pinyin.MatchTokens(qSegs[0], dirSegs[j]); ok && s > best {
				best = s
				okAny = true
			}
		}
		return best, okAny
	}

	// Zero-allocation stack DP for common directory depths (<= 32 segments).
	var stackPrev [32]int
	var stackCurr [32]int
	var prev, curr []int
	if mLen <= len(stackPrev) {
		prev = stackPrev[:mLen]
		curr = stackCurr[:mLen]
	} else {
		prev = make([]int, mLen)
		curr = make([]int, mLen)
	}

	// Base row i = 0: prev[j] = best score matching qSegs[0] at any index <= j.
	bestSoFar := -1
	for j := 0; j < mLen; j++ {
		if s, ok := pinyin.MatchTokens(qSegs[0], dirSegs[j]); ok && s > bestSoFar {
			bestSoFar = s
		}
		prev[j] = bestSoFar
	}
	if prev[mLen-1] < 0 {
		return 0, false
	}

	for i := 1; i < pLen; i++ {
		for j := 0; j < i; j++ {
			curr[j] = -1
		}
		bestRow := -1
		for j := i; j < mLen; j++ {
			if prev[j-1] >= 0 {
				if s, ok := pinyin.MatchTokens(qSegs[i], dirSegs[j]); ok {
					cand := prev[j-1] + s
					if cand > bestRow {
						bestRow = cand
					}
				}
			}
			curr[j] = bestRow
		}
		if curr[mLen-1] < 0 {
			return 0, false
		}
		prev, curr = curr, prev
	}

	return prev[mLen-1], true
}

func scorePathTerm(pt *pathQueryTerm, ext string, isDir bool, nameTok *pinyin.Tokens, dm *dirMeta) (int, bool) {
	k := len(pt.segs)
	if k == 0 {
		return 0, false
	}
	if k == 1 {
		if !pt.trailingSlash {
			return scoreSingleWord(pt.segs[0], ext, isDir, nameTok, dm)
		}
		best := 0
		matched := false
		if isDir {
			if ns, ok := pinyin.MatchTokens(pt.segs[0], *nameTok); ok {
				best = ns * 2
				matched = true
			}
		}
		if ds, ok := matchOrderedDirSegments(pt.segs, dm.segTokens); ok {
			cand := max(1, ds/2)
			if cand > best {
				best = cand
			}
			matched = true
		}
		return best, matched
	}

	best := 0
	matched := false

	// Primary match: segments 0..k-2 match ordered directory segments and segment k-1 matches entry Name.
	if !pt.trailingSlash || isDir {
		if ns, nOK := pinyin.MatchTokens(pt.segs[k-1], *nameTok); nOK {
			if dirSum, dOK := matchOrderedDirSegments(pt.segs[:k-1], dm.segTokens); dOK {
				score := ns*2 + (dirSum/(k-1))/2
				if !isDir && ext != "" && len(nameTok.Lower) > len(ext)+1 {
					stemLower := nameTok.Lower[:len(nameTok.Lower)-len(ext)-1]
					if stemLower == pt.segs[k-1].Norm {
						score += 120
					}
				}
				best = score
				matched = true
			}
		}
	}

	// Container match: all segments 0..k-1 match ordered directory segments (files inside that path).
	if allDirSum, allOK := matchOrderedDirSegments(pt.segs, dm.segTokens); allOK {
		cand := max(1, (allDirSum/k)/2)
		if cand > best {
			best = cand
		}
		matched = true
	}

	return best, matched
}

func scoreEntryAgainstQuery(pq *parsedQuery, ext string, isDir bool, nameTok *pinyin.Tokens, dm *dirMeta) (int, bool) {
	totalScore := 0

	for i := range pq.pathTerms {
		s, ok := scorePathTerm(&pq.pathTerms[i], ext, isDir, nameTok, dm)
		if !ok {
			return 0, false
		}
		totalScore += s
	}

	if pq.hasPlain {
		bestPlain := 0
		matchedPlain := false

		if fs, fOK := scoreSingleWord(pq.plainFullQ, ext, isDir, nameTok, dm); fOK {
			bestPlain = fs
			matchedPlain = true
		}

		if len(pq.plainSubQs) > 1 {
			subSum := 0
			allSubOK := true
			for i := range pq.plainSubQs {
				ss, sOK := scoreSingleWord(pq.plainSubQs[i], ext, isDir, nameTok, dm)
				if !sOK {
					allSubOK = false
					break
				}
				subSum += ss
			}
			if allSubOK {
				avgSub := max(1, subSum/len(pq.plainSubQs))
				if !matchedPlain || avgSub > bestPlain {
					bestPlain = avgSub
					matchedPlain = true
				}
			}
		}

		if !matchedPlain {
			return 0, false
		}
		totalScore += bestPlain
	}

	return totalScore, true
}

// --- Top-K Min-Heap ---

type scoredCandidate struct {
	eid   uint32
	score int
}

// betterCandidate reports whether candidate a ranks strictly ahead of candidate b
// under (Score DESC, FullPath ASC) total ordering.
func (idx *fileIndex) betterCandidate(a, b scoredCandidate) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	ea := &idx.entries[a.eid]
	eb := &idx.entries[b.eid]
	return compareVirtualPath(idx.dirs[ea.dirID], ea.name, idx.dirs[eb.dirID], eb.name) < 0
}

type topKMinHeap struct {
	idx   *fileIndex
	items []scoredCandidate
}

func (h *topKMinHeap) push(c scoredCandidate, limit int) {
	if len(h.items) < limit {
		h.items = append(h.items, c)
		h.siftUp(len(h.items) - 1)
		return
	}
	// h.items[0] is the worst candidate in the Top-K set.
	if h.idx.betterCandidate(c, h.items[0]) {
		h.items[0] = c
		h.siftDown(0)
	}
}

func (h *topKMinHeap) siftUp(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		// Min-heap invariant: parent is worse than (or equal to) child, i.e. child is better than parent.
		// If h.items[i] is WORSE than h.items[parent] (meaning parent is better than child), swap them!
		if h.idx.betterCandidate(h.items[parent], h.items[i]) {
			h.items[parent], h.items[i] = h.items[i], h.items[parent]
			i = parent
		} else {
			break
		}
	}
}

func (h *topKMinHeap) siftDown(i int) {
	n := len(h.items)
	for {
		worst := i
		left := 2*i + 1
		right := 2*i + 2
		if left < n && h.idx.betterCandidate(h.items[worst], h.items[left]) {
			worst = left
		}
		if right < n && h.idx.betterCandidate(h.items[worst], h.items[right]) {
			worst = right
		}
		if worst == i {
			break
		}
		h.items[i], h.items[worst] = h.items[worst], h.items[i]
		i = worst
	}
}

// search executes a query against an immutable fileIndex.
func (idx *fileIndex) search(opts SearchOptions) (items []FileItem, totalIndexed int, totalMatched int) {
	if idx == nil || idx.activeCount == 0 {
		return []FileItem{}, 0, 0
	}
	totalIndexed = idx.activeCount
	pq := parseSearchQuery(opts)
	if pq.filterMode == filterImpossible {
		return []FileItem{}, totalIndexed, 0
	}

	// Fast Path 1: Empty keyword query -> pre-sorted recentOrder (ModTime DESC, Path ASC).
	if !pq.hasKeywords {
		if len(pq.exts) == 0 {
			// TotalMatched is O(1) from pre-maintained counters!
			switch pq.filterMode {
			case filterAll:
				totalMatched = idx.activeCount
			case filterOnlyDir:
				totalMatched = idx.dirCount
			case filterOnlyFile:
				totalMatched = idx.activeCount - idx.dirCount
			case filterExactKind:
				totalMatched = idx.kindCounts[pq.exactKind]
			}
			if totalMatched == 0 {
				return []FileItem{}, totalIndexed, 0
			}

			capHint := min(pq.limit, totalMatched)
			out := make([]FileItem, 0, capHint)
			for _, eid := range idx.recentOrder {
				e := &idx.entries[eid]
				if e.deleted || !pq.matchesEntryFilter(e.isDir, e.kind, e.ext) {
					continue
				}
				out = append(out, idx.materializeFileItem(eid, 0))
				if len(out) >= pq.limit {
					break
				}
			}
			return out, totalIndexed, totalMatched
		}

		// Extension filter with empty keywords: scan recentOrder once for exact count + first limit items.
		out := make([]FileItem, 0, min(pq.limit, 64))
		for _, eid := range idx.recentOrder {
			e := &idx.entries[eid]
			if e.deleted || !pq.matchesEntryFilter(e.isDir, e.kind, e.ext) {
				continue
			}
			totalMatched++
			if len(out) < pq.limit {
				out = append(out, idx.materializeFileItem(eid, 0))
			}
		}
		return out, totalIndexed, totalMatched
	}

	// Fast Path 2: Keyword / Path search with 64-bit bitmask pre-filter + Top-K min-heap.
	var stackHeap [defaultSearchLimit]scoredCandidate
	var heapSlice []scoredCandidate
	if pq.limit <= len(stackHeap) {
		heapSlice = stackHeap[:0]
	} else {
		heapSlice = make([]scoredCandidate, 0, pq.limit)
	}
	heap := topKMinHeap{
		idx:   idx,
		items: heapSlice,
	}

	qMask := pq.totalMask
	entries := idx.entries
	dirInfos := idx.dirInfos

	for i := range entries {
		e := &entries[i]
		if e.deleted {
			continue
		}
		// Single-instruction 64-bit character bitmask rejection before any string/slice work.
		if qMask&^(e.tokens.Mask|e.dirMask) != 0 {
			continue
		}
		if !pq.matchesEntryFilter(e.isDir, e.kind, e.ext) {
			continue
		}
		score, ok := scoreEntryAgainstQuery(&pq, e.ext, e.isDir, &e.tokens, &dirInfos[e.dirID])
		if !ok {
			continue
		}
		totalMatched++
		heap.push(scoredCandidate{eid: uint32(i), score: score}, pq.limit)
	}

	if len(heap.items) == 0 {
		return []FileItem{}, totalIndexed, 0
	}

	slices.SortFunc(heap.items, func(a, b scoredCandidate) int {
		if idx.betterCandidate(a, b) {
			return -1
		}
		if idx.betterCandidate(b, a) {
			return 1
		}
		return 0
	})

	out := make([]FileItem, len(heap.items))
	for i, c := range heap.items {
		out[i] = idx.materializeFileItem(c.eid, c.score)
	}
	return out, totalIndexed, totalMatched
}
