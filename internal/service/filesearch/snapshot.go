package filesearch

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/1518830942/latch/internal/pinyin"
)

const (
	snapshotFileName  = "file_index.snap"
	snapshotMagic     = "MYBXSNAP"
	snapshotVersion   = uint32(1)
	snapHeaderSize    = 40 // 8(magic) + 4(ver) + 8(cfgHash) + 8(lastIndexedAt) + 4(dirCount) + 4(entryCount) + 4(arenaLen)
	maxSnapshotBytes  = 512 << 20
	maxAltSliceCount  = 8
	flagEntryIsDir    = uint8(1 << 0)
	flagLowerEqName   = uint8(1 << 1)
	minEntryWireBytes = 64
)

var (
	crc32cTable         = crc32.MakeTable(crc32.Castagnoli)
	errSnapshotCorrupt  = errors.New("filesearch: corrupt or truncated snapshot")
	errSnapshotMismatch = errors.New("filesearch: snapshot configuration mismatch")
)

// computeConfigHash produces a deterministic 64-bit fingerprint over enabled roots, excludes, and case-folding mode.
func computeConfigHash(roots []IndexRoot, excludes []string, caseFold bool) uint64 {
	enabledKeys := make([]string, 0, len(roots))
	for _, r := range roots {
		if r.Enabled && strings.TrimSpace(r.Path) != "" {
			enabledKeys = append(enabledKeys, makePathKey(r.Path, caseFold))
		}
	}
	slices.Sort(enabledKeys)

	normExcludes := make([]string, 0, len(excludes))
	for _, ex := range excludes {
		t := strings.ToLower(strings.Trim(normalizeSlashesCollapse(strings.TrimSpace(ex)), "/"))
		if t != "" {
			normExcludes = append(normExcludes, t)
		}
	}
	slices.Sort(normExcludes)

	h := sha256.New()
	if caseFold {
		_, _ = h.Write([]byte("fold:1\n"))
	} else {
		_, _ = h.Write([]byte("fold:0\n"))
	}
	for _, rk := range enabledKeys {
		_, _ = h.Write([]byte("r:"))
		_, _ = h.Write([]byte(rk))
		_, _ = h.Write([]byte{'\n'})
	}
	for _, ex := range normExcludes {
		_, _ = h.Write([]byte("x:"))
		_, _ = h.Write([]byte(ex))
		_, _ = h.Write([]byte{'\n'})
	}
	sum := h.Sum(nil)
	return binary.LittleEndian.Uint64(sum[:8])
}

type arenaBuilder struct {
	buf    []byte
	dedup  map[string]strRef
	maxLen int
}

type strRef struct {
	off uint32
	ln  uint32
}

func newArenaBuilder(estBytes int) *arenaBuilder {
	return &arenaBuilder{
		buf:   make([]byte, 0, max(256, estBytes)),
		dedup: make(map[string]strRef, 256),
	}
}

func (a *arenaBuilder) add(s string, intern bool) strRef {
	if s == "" {
		return strRef{off: 0, ln: 0}
	}
	if intern {
		if ref, ok := a.dedup[s]; ok {
			return ref
		}
	}
	off := uint32(len(a.buf))
	a.buf = append(a.buf, s...)
	ref := strRef{off: off, ln: uint32(len(s))}
	if intern && len(a.dedup) < 65536 {
		a.dedup[s] = ref
	}
	return ref
}

func appendStrRef(dst []byte, ref strRef) []byte {
	var tmp [8]byte
	binary.LittleEndian.PutUint32(tmp[0:4], ref.off)
	binary.LittleEndian.PutUint32(tmp[4:8], ref.ln)
	return append(dst, tmp[:]...)
}

// encodeSnapshot serializes an immutable fileIndex into a compact CRC32C-protected binary buffer.
// Tombstoned entries and unreferenced directories are automatically compacted out.
func encodeSnapshot(idx *fileIndex, configHash uint64, lastIndexedAt int64) ([]byte, error) {
	if idx == nil {
		idx = newEmptyFileIndex(defaultCaseFold())
	}

	// Remap active entries and referenced directories densely.
	oldToNewDir := make([]uint32, len(idx.dirs))
	for i := range oldToNewDir {
		oldToNewDir[i] = ^uint32(0)
	}
	oldToNewEntry := make([]uint32, len(idx.entries))
	for i := range oldToNewEntry {
		oldToNewEntry[i] = ^uint32(0)
	}

	activeDirs := make([]string, 0, len(idx.dirs))
	activeEIDs := make([]uint32, 0, idx.activeCount)

	for i := range idx.entries {
		e := &idx.entries[i]
		if e.deleted {
			continue
		}
		if int(e.dirID) >= len(idx.dirs) {
			return nil, errors.New("filesearch: invalid dirID in index")
		}
		if oldToNewDir[e.dirID] == ^uint32(0) {
			oldToNewDir[e.dirID] = uint32(len(activeDirs))
			activeDirs = append(activeDirs, idx.dirs[e.dirID])
		}
		newEID := uint32(len(activeEIDs))
		oldToNewEntry[i] = newEID
		activeEIDs = append(activeEIDs, uint32(i))
	}

	arena := newArenaBuilder(len(activeDirs)*32 + len(activeEIDs)*40)

	dirRefs := make([]strRef, len(activeDirs))
	for i, d := range activeDirs {
		dirRefs[i] = arena.add(d, false)
	}

	type encodedEntry struct {
		dirID     uint32
		flags     uint8
		kind      uint8
		size      int64
		modTime   int64
		tokenMask uint64
		nameRef   strRef
		extRef    strRef
		lowerRef  strRef
		fullRef   strRef
		abbrRef   strRef
		altFulls  []strRef
		altAbbrs  []strRef
	}

	encEntries := make([]encodedEntry, len(activeEIDs))
	recordsBytes := len(activeDirs)*8 + len(activeEIDs)*(minEntryWireBytes+4)

	for newID, oldID := range activeEIDs {
		e := &idx.entries[oldID]
		var flags uint8
		if e.isDir {
			flags |= flagEntryIsDir
		}
		lowerEq := e.tokens.Lower == e.name
		if lowerEq {
			flags |= flagLowerEqName
		}

		var lowerRef strRef
		if !lowerEq {
			lowerRef = arena.add(e.tokens.Lower, false)
			recordsBytes += 8
		}

		var altFullRefs []strRef
		if n := min(len(e.tokens.AltFulls), maxAltSliceCount); n > 0 {
			altFullRefs = make([]strRef, n)
			for k := 0; k < n; k++ {
				altFullRefs[k] = arena.add(e.tokens.AltFulls[k], false)
			}
			recordsBytes += n * 8
		}

		var altAbbrRefs []strRef
		if n := min(len(e.tokens.AltAbbrs), maxAltSliceCount); n > 0 {
			altAbbrRefs = make([]strRef, n)
			for k := 0; k < n; k++ {
				altAbbrRefs[k] = arena.add(e.tokens.AltAbbrs[k], false)
			}
			recordsBytes += n * 8
		}

		encEntries[newID] = encodedEntry{
			dirID:     oldToNewDir[e.dirID],
			flags:     flags,
			kind:      uint8(e.kind),
			size:      e.size,
			modTime:   e.modTime,
			tokenMask: e.tokens.Mask,
			nameRef:   arena.add(e.name, false),
			extRef:    arena.add(e.ext, true),
			lowerRef:  lowerRef,
			fullRef:   arena.add(e.tokens.Full, false),
			abbrRef:   arena.add(e.tokens.Abbr, false),
			altFulls:  altFullRefs,
			altAbbrs:  altAbbrRefs,
		}
	}

	// Remap recentOrder densely; rebuild if counts don't match cleanly.
	remappedRecent := make([]uint32, 0, len(activeEIDs))
	for _, oldEID := range idx.recentOrder {
		if int(oldEID) < len(oldToNewEntry) {
			if mapped := oldToNewEntry[oldEID]; mapped != ^uint32(0) {
				remappedRecent = append(remappedRecent, mapped)
			}
		}
	}
	if len(remappedRecent) != len(activeEIDs) {
		remappedRecent = make([]uint32, len(activeEIDs))
		for i := range remappedRecent {
			remappedRecent[i] = uint32(i)
		}
		slices.SortFunc(remappedRecent, func(a, b uint32) int {
			ea := &encEntries[a]
			eb := &encEntries[b]
			if ea.modTime != eb.modTime {
				if ea.modTime > eb.modTime {
					return -1
				}
				return 1
			}
			return compareVirtualPath(activeDirs[ea.dirID], idx.entries[activeEIDs[a]].name, activeDirs[eb.dirID], idx.entries[activeEIDs[b]].name)
		})
	}

	totalLen := snapHeaderSize + len(arena.buf) + recordsBytes + 4
	out := make([]byte, 0, totalLen)

	// 1. Fixed 40-byte Header
	var hdr [snapHeaderSize]byte
	copy(hdr[0:8], snapshotMagic)
	binary.LittleEndian.PutUint32(hdr[8:12], snapshotVersion)
	binary.LittleEndian.PutUint64(hdr[12:20], configHash)
	binary.LittleEndian.PutUint64(hdr[20:28], uint64(lastIndexedAt))
	binary.LittleEndian.PutUint32(hdr[28:32], uint32(len(activeDirs)))
	binary.LittleEndian.PutUint32(hdr[32:36], uint32(len(encEntries)))
	binary.LittleEndian.PutUint32(hdr[36:40], uint32(len(arena.buf)))
	out = append(out, hdr[:]...)

	// 2. Contiguous String Arena
	out = append(out, arena.buf...)

	// 3. Directory Table
	for _, ref := range dirRefs {
		out = appendStrRef(out, ref)
	}

	// 4. File Entry Table
	var fixedEntry [32]byte
	for i := range encEntries {
		ee := &encEntries[i]
		binary.LittleEndian.PutUint32(fixedEntry[0:4], ee.dirID)
		fixedEntry[4] = ee.flags
		fixedEntry[5] = ee.kind
		fixedEntry[6] = uint8(len(ee.altFulls))
		fixedEntry[7] = uint8(len(ee.altAbbrs))
		binary.LittleEndian.PutUint64(fixedEntry[8:16], uint64(ee.size))
		binary.LittleEndian.PutUint64(fixedEntry[16:24], uint64(ee.modTime))
		binary.LittleEndian.PutUint64(fixedEntry[24:32], ee.tokenMask)
		out = append(out, fixedEntry[:]...)

		out = appendStrRef(out, ee.nameRef)
		out = appendStrRef(out, ee.extRef)
		if ee.flags&flagLowerEqName == 0 {
			out = appendStrRef(out, ee.lowerRef)
		}
		out = appendStrRef(out, ee.fullRef)
		out = appendStrRef(out, ee.abbrRef)
		for _, r := range ee.altFulls {
			out = appendStrRef(out, r)
		}
		for _, r := range ee.altAbbrs {
			out = appendStrRef(out, r)
		}
	}

	// 5. Pre-sorted RecentOrder Table
	var u32Buf [4]byte
	for _, eid := range remappedRecent {
		binary.LittleEndian.PutUint32(u32Buf[:], eid)
		out = append(out, u32Buf[:]...)
	}

	// 6. Hardware-accelerated CRC32C Castagnoli Trailer
	crc := crc32.Checksum(out, crc32cTable)
	binary.LittleEndian.PutUint32(u32Buf[:], crc)
	out = append(out, u32Buf[:]...)

	return out, nil
}

// decodeSnapshot validates CRC32C and every slice offset/count boundary before restoring fileIndex.
func decodeSnapshot(raw []byte, expectedConfigHash uint64, caseFold bool) (*fileIndex, int64, error) {
	if len(raw) < snapHeaderSize+4 || len(raw) > maxSnapshotBytes {
		return nil, 0, errSnapshotCorrupt
	}
	if string(raw[0:8]) != snapshotMagic {
		return nil, 0, errSnapshotCorrupt
	}
	version := binary.LittleEndian.Uint32(raw[8:12])
	if version != snapshotVersion {
		return nil, 0, errSnapshotCorrupt
	}

	payload := raw[:len(raw)-4]
	wantCRC := binary.LittleEndian.Uint32(raw[len(raw)-4:])
	gotCRC := crc32.Checksum(payload, crc32cTable)
	if gotCRC != wantCRC {
		return nil, 0, errSnapshotCorrupt
	}

	cfgHash := binary.LittleEndian.Uint64(payload[12:20])
	if cfgHash != expectedConfigHash {
		return nil, 0, errSnapshotMismatch
	}

	lastIndexedAt := int64(binary.LittleEndian.Uint64(payload[20:28]))
	dirCount := binary.LittleEndian.Uint32(payload[28:32])
	entryCount := binary.LittleEndian.Uint32(payload[32:36])
	arenaLen := binary.LittleEndian.Uint32(payload[36:40])

	if uint64(arenaLen) > uint64(len(payload)-snapHeaderSize) {
		return nil, 0, errSnapshotCorrupt
	}

	pos := snapHeaderSize + int(arenaLen)
	remAfterArena := len(payload) - pos
	minRequired := uint64(dirCount)*8 + uint64(entryCount)*(minEntryWireBytes+4)
	if minRequired > uint64(remAfterArena) {
		return nil, 0, errSnapshotCorrupt
	}
	if entryCount > 0 && dirCount == 0 {
		return nil, 0, errSnapshotCorrupt
	}

	// Single immutable string allocation backing all directory, filename, and pinyin token slices!
	arena := string(payload[snapHeaderSize:pos])

	readArenaStr := func(p int) (string, int, bool) {
		if p < 0 || p > len(payload) || len(payload)-p < 8 {
			return "", p, false
		}
		off := binary.LittleEndian.Uint32(payload[p : p+4])
		ln := binary.LittleEndian.Uint32(payload[p+4 : p+8])
		if off > arenaLen || ln > arenaLen-off {
			return "", p, false
		}
		if ln == 0 {
			return "", p + 8, true
		}
		return arena[off : off+ln], p + 8, true
	}

	dirs := make([]string, dirCount)
	dirMap := make(map[string]uint32, dirCount)
	dirInfos := make([]dirMeta, dirCount)

	for i := uint32(0); i < dirCount; i++ {
		dStr, nextPos, ok := readArenaStr(pos)
		if !ok || dStr == "" {
			return nil, 0, errSnapshotCorrupt
		}
		pos = nextPos
		dKey := makePathKey(dStr, caseFold)
		if _, dup := dirMap[dKey]; dup {
			return nil, 0, errSnapshotCorrupt
		}
		dirs[i] = dStr
		dirMap[dKey] = i
		dirInfos[i] = buildDirMeta(dStr)
	}

	entries := make([]fileEntry, entryCount)
	entryMap := make(map[entryLookupKey]uint32, entryCount)
	var dirCountItems int
	var kindCounts [kindCountMax]int

	for i := uint32(0); i < entryCount; i++ {
		if len(payload)-pos < minEntryWireBytes {
			return nil, 0, errSnapshotCorrupt
		}
		dirID := binary.LittleEndian.Uint32(payload[pos : pos+4])
		if dirID >= dirCount {
			return nil, 0, errSnapshotCorrupt
		}
		flags := payload[pos+4]
		kindByte := payload[pos+5]
		if kindByte >= uint8(kindCountMax) {
			return nil, 0, errSnapshotCorrupt
		}
		altFullCnt := int(payload[pos+6])
		altAbbrCnt := int(payload[pos+7])
		if altFullCnt > maxAltSliceCount || altAbbrCnt > maxAltSliceCount {
			return nil, 0, errSnapshotCorrupt
		}
		size := int64(binary.LittleEndian.Uint64(payload[pos+8 : pos+16]))
		if size < 0 {
			return nil, 0, errSnapshotCorrupt
		}
		modTime := int64(binary.LittleEndian.Uint64(payload[pos+16 : pos+24]))
		tokMask := binary.LittleEndian.Uint64(payload[pos+24 : pos+32])
		pos += 32

		name, nextPos, ok := readArenaStr(pos)
		if !ok || name == "" {
			return nil, 0, errSnapshotCorrupt
		}
		pos = nextPos

		ext, nextPos, ok := readArenaStr(pos)
		if !ok {
			return nil, 0, errSnapshotCorrupt
		}
		pos = nextPos

		lower := name
		if flags&flagLowerEqName == 0 {
			lower, nextPos, ok = readArenaStr(pos)
			if !ok {
				return nil, 0, errSnapshotCorrupt
			}
			pos = nextPos
		}

		full, nextPos, ok := readArenaStr(pos)
		if !ok {
			return nil, 0, errSnapshotCorrupt
		}
		pos = nextPos

		abbr, nextPos, ok := readArenaStr(pos)
		if !ok {
			return nil, 0, errSnapshotCorrupt
		}
		pos = nextPos

		var altFulls []string
		if altFullCnt > 0 {
			altFulls = make([]string, altFullCnt)
			for k := 0; k < altFullCnt; k++ {
				s, np, okStr := readArenaStr(pos)
				if !okStr {
					return nil, 0, errSnapshotCorrupt
				}
				altFulls[k] = s
				pos = np
			}
		}

		var altAbbrs []string
		if altAbbrCnt > 0 {
			altAbbrs = make([]string, altAbbrCnt)
			for k := 0; k < altAbbrCnt; k++ {
				s, np, okStr := readArenaStr(pos)
				if !okStr {
					return nil, 0, errSnapshotCorrupt
				}
				altAbbrs[k] = s
				pos = np
			}
		}

		isDir := flags&flagEntryIsDir != 0
		fk := fileKind(kindByte)
		if isDir && fk != kindDir {
			return nil, 0, errSnapshotCorrupt
		}
		if !isDir && fk == kindDir {
			return nil, 0, errSnapshotCorrupt
		}

		ekey := entryLookupKey{
			dirID:   dirID,
			nameKey: makeNameKey(name, caseFold),
		}
		if _, dup := entryMap[ekey]; dup {
			return nil, 0, errSnapshotCorrupt
		}
		entryMap[ekey] = i

		entries[i] = fileEntry{
			name: name,
			ext:  ext,
			tokens: pinyin.Tokens{
				Lower:    lower,
				Full:     full,
				Abbr:     abbr,
				AltFulls: altFulls,
				AltAbbrs: altAbbrs,
				Mask:     tokMask,
			},
			dirMask: dirInfos[dirID].mask,
			size:    size,
			modTime: modTime,
			dirID:   dirID,
			kind:    fk,
			isDir:   isDir,
			deleted: false,
		}
		dirInfos[dirID].entryIDs = append(dirInfos[dirID].entryIDs, i)
		if isDir {
			dirCountItems++
		}
		kindCounts[fk]++
	}

	// Read and validate exact recentOrder table.
	if len(payload)-pos != int(entryCount)*4 {
		return nil, 0, errSnapshotCorrupt
	}
	recentOrder := make([]uint32, entryCount)
	seenBits := make([]uint64, (int(entryCount)+63)/64)
	for i := uint32(0); i < entryCount; i++ {
		eid := binary.LittleEndian.Uint32(payload[pos : pos+4])
		pos += 4
		if eid >= entryCount {
			return nil, 0, errSnapshotCorrupt
		}
		word := eid / 64
		bit := uint64(1) << (eid % 64)
		if seenBits[word]&bit != 0 {
			return nil, 0, errSnapshotCorrupt
		}
		seenBits[word] |= bit
		recentOrder[i] = eid
	}

	idx := &fileIndex{
		caseFold:    caseFold,
		dirs:        dirs,
		dirMap:      dirMap,
		dirInfos:    dirInfos,
		entries:     entries,
		entryMap:    entryMap,
		recentOrder: recentOrder,
		activeCount: int(entryCount),
		dirCount:    dirCountItems,
		kindCounts:  kindCounts,
	}
	return idx, lastIndexedAt, nil
}

func saveSnapshotAtomic(snapPath string, idx *fileIndex, configHash uint64, lastIndexedAt int64) error {
	if strings.TrimSpace(snapPath) == "" {
		return errors.New("filesearch: empty snapshot path")
	}
	data, err := encodeSnapshot(idx, configHash, lastIndexedAt)
	if err != nil {
		return err
	}

	dir := filepath.Dir(snapPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("filesearch: ensure snapshot dir: %w", err)
	}

	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	tmpPath := filepath.Join(dir, ".file_index.snap.tmp."+hex.EncodeToString(nonce[:]))

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("filesearch: create snapshot temp: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("filesearch: write snapshot temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("filesearch: sync snapshot temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("filesearch: close snapshot temp: %w", err)
	}

	if err := os.Rename(tmpPath, snapPath); err != nil {
		return fmt.Errorf("filesearch: commit snapshot: %w", err)
	}
	cleanup = false
	return nil
}

func loadSnapshotFile(snapPath string, expectedConfigHash uint64, caseFold bool) (*fileIndex, int64, error) {
	info, err := os.Stat(snapPath)
	if err != nil {
		return nil, 0, err
	}
	if info.IsDir() || info.Size() < snapHeaderSize+4 || info.Size() > maxSnapshotBytes {
		return nil, 0, errSnapshotCorrupt
	}
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		return nil, 0, err
	}
	return decodeSnapshot(raw, expectedConfigHash, caseFold)
}
