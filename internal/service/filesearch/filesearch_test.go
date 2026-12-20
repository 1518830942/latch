package filesearch

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1518830942/mybox/internal/osopen"
	"github.com/1518830942/mybox/internal/pinyin"
	"github.com/1518830942/mybox/internal/snapcache"
	"github.com/1518830942/mybox/internal/store"
)

type mockWatcher struct {
	mu       sync.Mutex
	handlers map[string]func(WatchEvent)
	stops    int
}

func newMockWatcher() *mockWatcher {
	return &mockWatcher{
		handlers: make(map[string]func(WatchEvent)),
	}
}

func (m *mockWatcher) Watch(root string, onEvent func(WatchEvent)) (func(), error) {
	clean := filepath.Clean(root)
	m.mu.Lock()
	m.handlers[clean] = onEvent
	m.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.handlers, clean)
			m.stops++
			m.mu.Unlock()
		})
	}, nil
}

func (m *mockWatcher) emit(root string, ev WatchEvent) {
	clean := filepath.Clean(root)
	m.mu.Lock()
	fn := m.handlers[clean]
	m.mu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

func (m *mockWatcher) activeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.handlers)
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

func writeTestFile(t *testing.T, path, content string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			t.Fatalf("Chtimes(%q): %v", path, err)
		}
	}
}

func TestSearchPinyinPolyphonesModifiersAndPaths(t *testing.T) {
	st := openTestStore(t)
	root := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Use timestamps after directory creation so file ModTimes are strictly newer than parent directories.
	baseTime := time.Now().Add(10 * time.Minute)
	writeTestFile(t, filepath.Join(root, "产品部", "2026规划", "季度方案.pdf"), "pdf-1", baseTime.Add(1*time.Minute))
	writeTestFile(t, filepath.Join(root, "产品部", "2026规划", "竞品调研.docx"), "docx-1", baseTime.Add(2*time.Minute))
	writeTestFile(t, filepath.Join(root, "研发部", "方案归档", "readme.txt"), "dir-only-match", baseTime.Add(3*time.Minute))
	writeTestFile(t, filepath.Join(root, "重庆银行对账单.xlsx"), "poly-1", baseTime.Add(4*time.Minute))
	writeTestFile(t, filepath.Join(root, "音乐播放器.go"), "package main", baseTime.Add(5*time.Minute))
	writeTestFile(t, filepath.Join(root, "设计稿", "首页视觉.png"), "png-bytes", baseTime.Add(6*time.Minute))
	writeTestFile(t, filepath.Join(root, "备份包.zip"), "zip-bytes", baseTime.Add(7*time.Minute))
	writeTestFile(t, filepath.Join(root, "宣传片.mp4"), "mp4-bytes", baseTime.Add(8*time.Minute))

	svc, err := New(st, Options{
		DefaultRoots: []string{root},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// 1. Empty query orders strictly by ModTime DESC and returns exact TotalMatched.
	emptyRes := svc.Search(SearchOptions{Limit: 3})
	if emptyRes.TotalIndexed != 13 { // 5 directories + 8 files
		t.Fatalf("expected TotalIndexed=13, got %d", emptyRes.TotalIndexed)
	}
	if emptyRes.TotalMatched != 13 || len(emptyRes.Items) != 3 {
		t.Fatalf("unexpected emptyRes: matched=%d len=%d", emptyRes.TotalMatched, len(emptyRes.Items))
	}
	if emptyRes.Items[0].Name != "宣传片.mp4" {
		t.Fatalf("expected newest file first, got %q", emptyRes.Items[0].Name)
	}

	// 2. Full pinyin, space-separated pinyin, initials, and polyphones.
	for _, q := range []string{"季度方案", "jidufangan", "ji du fang an", "jdfa"} {
		res := svc.Search(SearchOptions{Query: q})
		if res.TotalMatched == 0 || res.Items[0].Name != "季度方案.pdf" {
			t.Fatalf("query %q expected top hit 季度方案.pdf, got %+v", q, res.Items)
		}
	}

	// Polyphone: 重庆银行 -> chongqingyinhang / zhongqingyinhang / cqyh / zqyh
	for _, q := range []string{"chongqingyinhang", "cqyh", "zhongqing", "yinhang", "yinxing"} {
		res := svc.Search(SearchOptions{Query: q})
		if res.TotalMatched == 0 || res.Items[0].Name != "重庆银行对账单.xlsx" {
			t.Fatalf("polyphone query %q failed, got %+v", q, res.Items)
		}
	}
	// Polyphone: 音乐 -> yinyue / yinle / yy / yl
	for _, q := range []string{"yinyue", "yinle", "yybfq"} {
		res := svc.Search(SearchOptions{Query: q})
		if res.TotalMatched == 0 || res.Items[0].Name != "音乐播放器.go" {
			t.Fatalf("polyphone query %q failed, got %+v", q, res.Items)
		}
	}

	// 3. Name match MUST rank strictly above directory-only match ("方案": 季度方案.pdf > .../方案归档/readme.txt).
	rankRes := svc.Search(SearchOptions{Query: "方案", Kind: "file"})
	if len(rankRes.Items) < 2 {
		t.Fatalf("expected >= 2 matches for 方案, got %+v", rankRes.Items)
	}
	if rankRes.Items[0].Name != "季度方案.pdf" {
		t.Fatalf("expected filename match 季度方案.pdf above directory-only match, got %+v", rankRes.Items)
	}

	// 4. Modifiers: ext:pdf, ext:.docx, bare .pdf, dir:, file:, and Kind filters.
	for _, q := range []string{"ext:pdf", "ext:.pdf", ".pdf"} {
		res := svc.Search(SearchOptions{Query: q})
		if res.TotalMatched != 1 || res.Items[0].Name != "季度方案.pdf" || res.Items[0].Ext != "pdf" {
			t.Fatalf("ext query %q failed: %+v", q, res)
		}
	}
	docxRes := svc.Search(SearchOptions{Query: "ext:.docx 竞品"})
	if docxRes.TotalMatched != 1 || docxRes.Items[0].Name != "竞品调研.docx" {
		t.Fatalf("ext:.docx query failed: %+v", docxRes)
	}

	dirRes := svc.Search(SearchOptions{Query: "dir: 产品部"})
	if dirRes.TotalMatched != 2 || dirRes.Items[0].Name != "产品部" {
		t.Fatalf("dir: modifier failed: %+v", dirRes)
	}
	for _, it := range dirRes.Items {
		if !it.IsDir || it.Kind != "dir" {
			t.Fatalf("dir: modifier returned non-directory: %+v", it)
		}
	}

	fileOnlyRes := svc.Search(SearchOptions{Query: "file:"})
	if fileOnlyRes.TotalMatched != 8 {
		t.Fatalf("expected 8 files for file:, got %d", fileOnlyRes.TotalMatched)
	}
	for _, it := range fileOnlyRes.Items {
		if it.IsDir {
			t.Fatalf("file: returned directory %+v", it)
		}
	}

	codeRes := svc.Search(SearchOptions{Kind: "code"})
	if codeRes.TotalMatched != 1 || codeRes.Items[0].Name != "音乐播放器.go" {
		t.Fatalf("Kind=code failed: %+v", codeRes)
	}
	imgRes := svc.Search(SearchOptions{Kind: "image"})
	if imgRes.TotalMatched != 1 || imgRes.Items[0].Name != "首页视觉.png" {
		t.Fatalf("Kind=image failed: %+v", imgRes)
	}

	// 5. Path fragments with '/' and '\' and pinyin path segments.
	for _, pq := range []string{"产品部/方案", `产品部\方案`, "chanpinbu/fangan", "cpb/jdfa"} {
		res := svc.Search(SearchOptions{Query: pq})
		if res.TotalMatched == 0 || res.Items[0].Name != "季度方案.pdf" {
			t.Fatalf("path query %q failed: %+v", pq, res)
		}
	}

	// 6. Windows D:\work\plan path fragment matching across drives.
	winIdx := buildFileIndex([]rawRecord{
		{dir: `D:\work\2026`, name: "plan_final.docx", size: 120, modTime: 100, isDir: false},
		{dir: `C:\work\2026`, name: "plan_other.docx", size: 120, modTime: 200, isDir: false},
	}, true)
	winItems, _, winMatched := winIdx.search(SearchOptions{Query: `D:\work\plan`})
	if winMatched != 1 || len(winItems) != 1 || winItems[0].Path != `D:\work\2026\plan_final.docx` {
		t.Fatalf("Windows drive path query failed: matched=%d items=%+v", winMatched, winItems)
	}

	// 7. QueryCache repeated keystroke must allocate 0 bytes on heap!
	warmOpts := SearchOptions{Query: "产品部/方案", Kind: "doc", Limit: 20}
	_ = svc.Search(warmOpts)
	allocs := testing.AllocsPerRun(100, func() {
		r := svc.Search(warmOpts)
		if r.TotalMatched != 1 {
			t.Fatal("unexpected cache miss result")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on cached Search hit, got %v", allocs)
	}
}

// TestWindowsAppDataLocalTempParentRootRegression verifies R-09 root-cause fix:
// when the index root itself sits inside ".../AppData/Local/Temp/my_workspace",
// relative-path exclusion NEVER inspects parent folders above root.Path, so internal
// workspace files are 100% indexed while excluded folders INSIDE the root are still skipped.
func TestWindowsAppDataLocalTempParentRootRegression(t *testing.T) {
	st := openTestStore(t)
	tempParentRoot := filepath.Join(t.TempDir(), "Users", "runner", "AppData", "Local", "Temp", "my_workspace")

	now := time.Now()
	// Valid workspace files that MUST be indexed:
	writeTestFile(t, filepath.Join(tempParentRoot, "需求规格说明书.pdf"), "spec", now)
	writeTestFile(t, filepath.Join(tempParentRoot, "src", "engine.go"), "package engine", now)
	writeTestFile(t, filepath.Join(tempParentRoot, "docs", "架构图.png"), "png", now)

	// Excluded relative sub-paths INSIDE my_workspace that MUST be skipped:
	writeTestFile(t, filepath.Join(tempParentRoot, "AppData", "Local", "Temp", "inner_temp.dat"), "skip", now)
	writeTestFile(t, filepath.Join(tempParentRoot, "Library", "Caches", "inner_cache.db"), "skip", now)
	writeTestFile(t, filepath.Join(tempParentRoot, "node_modules", "leftpad", "index.js"), "skip", now)
	writeTestFile(t, filepath.Join(tempParentRoot, ".git", "HEAD"), "ref: refs/heads/main", now)
	writeTestFile(t, filepath.Join(tempParentRoot, "build", "release", "app.exe"), "skip", now)
	writeTestFile(t, filepath.Join(tempParentRoot, ".DS_Store"), "skip", now)

	svc, err := New(st, Options{
		DefaultRoots: []string{tempParentRoot},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Expected indexed items inside my_workspace:
	// files: 需求规格说明书.pdf, src/engine.go, docs/架构图.png (3)
	// dirs: src, docs, AppData, AppData/Local, Library, build (6 non-excluded parent dirs before multi-seg match)
	// Crucially: all 3 workspace files MUST be indexed and searchable!
	status := svc.GetStatus()
	if status.TotalIndexed == 0 {
		t.Fatal("R-09 regression: workspace under AppData/Local/Temp indexed 0 items!")
	}

	for _, wantName := range []string{"需求规格说明书.pdf", "engine.go", "架构图.png"} {
		res := svc.Search(SearchOptions{Query: wantName})
		if res.TotalMatched != 1 || res.Items[0].Name != wantName {
			t.Fatalf("expected %q to be indexed under AppData/Local/Temp root, got %+v", wantName, res)
		}
	}

	allIndexed := svc.Search(SearchOptions{Limit: 100})
	for _, excludedName := range []string{"inner_temp.dat", "inner_cache.db", "index.js", "HEAD", "app.exe", ".DS_Store"} {
		for _, it := range allIndexed.Items {
			if strings.EqualFold(it.Name, excludedName) {
				t.Fatalf("expected relative excluded file %q to be skipped, got indexed item %+v", excludedName, it)
			}
		}
	}

	// Also verify simulated Windows drive + backslash root paths directly on relative path matcher.
	winRoots := []IndexRoot{{ID: "r1", Path: `C:\Users\runner\AppData\Local\Temp\my_workspace`, Enabled: true}}
	matcher := compileExcludes(DefaultExcludes())
	under1, excl1 := isPathExcludedUnderRoots(winRoots, matcher, `C:\Users\runner\AppData\Local\Temp\my_workspace\docs\plan.pdf`, true)
	if !under1 || excl1 {
		t.Fatalf("Windows backslash child under Temp root wrongly excluded: under=%v excl=%v", under1, excl1)
	}
	under2, excl2 := isPathExcludedUnderRoots(winRoots, matcher, `C:\Users\runner\AppData\Local\Temp\my_workspace\AppData\Local\Temp\junk.tmp`, true)
	if !under2 || !excl2 {
		t.Fatalf("Windows backslash relative AppData/Local/Temp inside root should be excluded: under=%v excl=%v", under2, excl2)
	}
}

func TestIncrementalFolderMoveCascadeDeleteCaseRenameAndPruning(t *testing.T) {
	st := openTestStore(t)
	mw := newMockWatcher()

	root1 := filepath.Join(t.TempDir(), "root1")
	root2 := filepath.Join(t.TempDir(), "root2")
	staging := filepath.Join(t.TempDir(), "staging")
	for _, d := range []string{root1, root2, staging} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	writeTestFile(t, filepath.Join(root1, "初始报告.pdf"), "v1", now)
	writeTestFile(t, filepath.Join(root1, "secret_dir", "密码本.txt"), "top-secret", now)
	writeTestFile(t, filepath.Join(root2, "第二目录文件.md"), "root2-doc", now)

	var statusChanges atomic.Int32
	svc, err := New(st, Options{
		DefaultRoots: []string{root1},
		Watcher:      mw,
		OnStatusChange: func(Status) {
			statusChanges.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if mw.activeCount() != 1 {
		t.Fatalf("expected 1 active watcher, got %d", mw.activeCount())
	}

	// 1. P0-08 regression: prepare a non-empty nested folder outside the watched root,
	// move it into root1 in a single atomic rename, and emit ONE directory upsert event!
	incomingSrc := filepath.Join(staging, "客户交付包")
	writeTestFile(t, filepath.Join(incomingSrc, "合同终稿.pdf"), "contract", now)
	writeTestFile(t, filepath.Join(incomingSrc, "附件", "报价明细.xlsx"), "sheet", now)
	writeTestFile(t, filepath.Join(incomingSrc, "node_modules", "ignored.js"), "ignored", now)

	incomingDst := filepath.Join(root1, "客户交付包")
	if err := os.Rename(incomingSrc, incomingDst); err != nil {
		t.Fatalf("Rename incoming folder: %v", err)
	}
	mw.emit(root1, WatchEvent{Op: WatchOpUpsert, Path: incomingDst})

	for _, mustFind := range []string{"客户交付包", "合同终稿.pdf", "报价明细.xlsx"} {
		res := svc.Search(SearchOptions{Query: mustFind})
		if res.TotalMatched == 0 || res.Items[0].Name != mustFind {
			t.Fatalf("P0-08 failure: sub-item %q not immediately searchable after directory move: %+v", mustFind, res)
		}
	}
	if res := svc.Search(SearchOptions{Query: "ignored.js"}); res.TotalMatched != 0 {
		t.Fatalf("excluded node_modules file inside moved folder should not be indexed: %+v", res)
	}

	// 2. Rename non-empty directory "客户交付包" -> "已签归档包".
	renamedDst := filepath.Join(root1, "已签归档包")
	if err := os.Rename(incomingDst, renamedDst); err != nil {
		t.Fatalf("Rename folder: %v", err)
	}
	svc.ApplyEvents([]WatchEvent{
		{Op: WatchOpRemove, Path: incomingDst},
		{Op: WatchOpUpsert, Path: renamedDst},
	})

	if res := svc.Search(SearchOptions{Query: "客户交付包"}); res.TotalMatched != 0 {
		t.Fatalf("old folder name persisted after rename: %+v", res.Items)
	}
	if res := svc.Search(SearchOptions{Query: "已签归档包/报价明细"}); res.TotalMatched != 1 {
		t.Fatalf("sub-file under renamed folder not searchable by new path: %+v", res)
	}

	// 3. Delete parent directory "已签归档包" with a single directory remove event -> cascade clear all children!
	if err := os.RemoveAll(renamedDst); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	mw.emit(root1, WatchEvent{Op: WatchOpRemove, Path: renamedDst})

	for _, gone := range []string{"已签归档包", "合同终稿.pdf", "报价明细.xlsx", "附件"} {
		if res := svc.Search(SearchOptions{Query: gone}); res.TotalMatched != 0 {
			t.Fatalf("orphan child %q survived parent directory delete: %+v", gone, res.Items)
		}
	}

	// 4. Case-only rename consistency on case-insensitive filesystems (no ghost duplicate entries!).
	ciIdx := buildFileIndex([]rawRecord{
		{dir: "/workspace/Project", name: "Readme.md", size: 10, modTime: 100, isDir: false},
	}, true)
	ciClone := ciIdx.cloneForMutation()
	updRec := rawRecord{dir: "/workspace/project", name: "README.md", size: 12, modTime: 200, isDir: false}
	hydrateRawRecord(&updRec)
	ciClone.upsertPrebuiltRecord(&updRec)
	ciClone.rebuildRecentOrder()
	// Simulate out-of-order stale remove for old case "Readme.md" while new case "README.md" exists:
	ciClone.removePathCascade("/workspace/Project/Readme.md", func(_, entryName, evBase string) bool {
		return entryName == "README.md" && evBase == "Readme.md"
	})
	ciItems, ciTotal, ciMatched := ciClone.search(SearchOptions{Query: "readme"})
	if ciTotal != 1 || ciMatched != 1 || len(ciItems) != 1 || ciItems[0].Name != "README.md" {
		t.Fatalf("case-only rename created ghost duplicate or lost entry: total=%d matched=%d items=%+v", ciTotal, ciMatched, ciItems)
	}

	// 5. AddRoot, ToggleRoot, RemoveRoot, and UpdateExcludes immediate pruning + persistence.
	stAfterAdd, err := svc.AddRoot(root2)
	if err != nil {
		t.Fatalf("AddRoot(root2): %v", err)
	}
	if len(stAfterAdd.Roots) != 2 || mw.activeCount() != 2 {
		t.Fatalf("expected 2 roots and 2 watchers, got roots=%d watchers=%d", len(stAfterAdd.Roots), mw.activeCount())
	}
	if res := svc.Search(SearchOptions{Query: "第二目录文件"}); res.TotalMatched != 1 {
		t.Fatalf("newly added root2 file not immediately searchable: %+v", res)
	}

	// ToggleRoot(false) immediately removes root2 items from memory.
	root2ID := stAfterAdd.Roots[1].ID
	if _, err := svc.ToggleRoot(root2ID, false); err != nil {
		t.Fatalf("ToggleRoot(false): %v", err)
	}
	if res := svc.Search(SearchOptions{Query: "第二目录文件"}); res.TotalMatched != 0 {
		t.Fatalf("disabled root2 file still returned: %+v", res)
	}
	// ToggleRoot(true) re-indexes root2 items.
	if _, err := svc.ToggleRoot(root2ID, true); err != nil {
		t.Fatalf("ToggleRoot(true): %v", err)
	}
	if res := svc.Search(SearchOptions{Query: "第二目录文件"}); res.TotalMatched != 1 {
		t.Fatalf("re-enabled root2 file not searchable: %+v", res)
	}

	// RemoveRoot immediately purges root2 items and stops watcher.
	if _, err := svc.RemoveRoot(root2); err != nil {
		t.Fatalf("RemoveRoot(root2): %v", err)
	}
	if res := svc.Search(SearchOptions{Query: "第二目录文件"}); res.TotalMatched != 0 {
		t.Fatalf("removed root2 file still returned: %+v", res)
	}
	if mw.activeCount() != 1 {
		t.Fatalf("expected 1 active watcher after RemoveRoot, got %d", mw.activeCount())
	}

	// UpdateExcludes immediately purges newly excluded directory "secret_dir" from memory.
	if res := svc.Search(SearchOptions{Query: "密码本.txt"}); res.TotalMatched != 1 {
		t.Fatalf("expected 密码本.txt before UpdateExcludes, got %+v", res)
	}
	newExcludes := append(DefaultExcludes(), "secret_dir")
	if _, err := svc.UpdateExcludes(newExcludes); err != nil {
		t.Fatalf("UpdateExcludes: %v", err)
	}
	if res := svc.Search(SearchOptions{Query: "密码本.txt"}); res.TotalMatched != 0 {
		t.Fatalf("UpdateExcludes did not immediately prune newly excluded items: %+v", res.Items)
	}

	if statusChanges.Load() == 0 {
		t.Fatal("expected OnStatusChange callbacks to fire")
	}
}

func TestSnapshotColdRestartAndCRC32CCorruptionSelfHealing(t *testing.T) {
	st := openTestStore(t)
	root := filepath.Join(t.TempDir(), "snap_root")
	now := time.Now().Truncate(time.Millisecond)

	writeTestFile(t, filepath.Join(root, "财务部", "年度预算表.xlsx"), "budget", now.Add(-2*time.Minute))
	writeTestFile(t, filepath.Join(root, "重磅发布稿.md"), "release", now.Add(-1*time.Minute))
	writeTestFile(t, filepath.Join(root, "架构演进.pdf"), "arch", now)

	svc1, err := New(st, Options{
		DefaultRoots: []string{root},
	})
	if err != nil {
		t.Fatalf("svc1 New: %v", err)
	}
	// Apply an incremental event before Close() to verify Close() flushes dirty snapshot state.
	lateFile := filepath.Join(root, "增量纪要.txt")
	writeTestFile(t, lateFile, "incremental", now.Add(time.Minute))
	svc1.ApplyEvents([]WatchEvent{{Op: WatchOpUpsert, Path: lateFile}})

	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}

	snapPath := filepath.Join(st.DataDir(), snapshotFileName)
	rawSnap, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("expected snapshot file %q to exist: %v", snapPath, err)
	}
	if !strings.HasPrefix(string(rawSnap), snapshotMagic) {
		t.Fatalf("snapshot missing magic %q", snapshotMagic)
	}

	// 1. Cold restart with SkipAutoScan: true must restore 100% of items (including polyphones and incremental edits)
	// directly from file_index.snap without touching disk!
	svc2, err := New(st, Options{
		SkipAutoScan: true,
	})
	if err != nil {
		t.Fatalf("svc2 cold start New: %v", err)
	}
	if st2 := svc2.GetStatus(); st2.TotalIndexed != 5 { // 1 subdir "财务部" + 4 files
		t.Fatalf("expected cold-restored TotalIndexed=5, got %d", st2.TotalIndexed)
	}
	for _, q := range []string{"caiwubu/nianduyusuan", "zhongbangfabu", "chongbangfabu", "增量纪要"} {
		res := svc2.Search(SearchOptions{Query: q})
		if res.TotalMatched == 0 {
			t.Fatalf("cold-restored snapshot search %q returned 0 matches", q)
		}
	}
	_ = svc2.Close()

	// 2. Snapshot corruption fuzzing: bit-flips, truncations, bogus huge counts with valid CRC32C, and bad offsets.
	rng := rand.New(rand.NewPCG(42, 20261220))
	for iter := 0; iter < 40; iter++ {
		corrupted := slices.Clone(rawSnap)
		switch iter % 4 {
		case 0:
			// Random byte flip anywhere in header, arena, tables, or CRC32C trailer.
			pos := rng.IntN(len(corrupted))
			corrupted[pos] ^= byte(1 + rng.IntN(255))
		case 1:
			// Random truncation across every region of the file.
			cut := rng.IntN(len(corrupted))
			corrupted = corrupted[:cut]
		case 2:
			// Crafted huge DirCount / EntryCount / ArenaLen with forged valid CRC32C to test OOM & slice bounds guards!
			if len(corrupted) >= snapHeaderSize+4 {
				binary.LittleEndian.PutUint32(corrupted[28:32], 0x7FFFFFFF) // huge dirCount
				binary.LittleEndian.PutUint32(corrupted[32:36], 0x7FFFFFFF) // huge entryCount
				crc := crc32.Checksum(corrupted[:len(corrupted)-4], crc32cTable)
				binary.LittleEndian.PutUint32(corrupted[len(corrupted)-4:], crc)
			}
		case 3:
			// Out-of-bounds string offset inside directory table with forged valid CRC32C!
			arenaLen := int(binary.LittleEndian.Uint32(corrupted[36:40]))
			dirTablePos := snapHeaderSize + arenaLen
			if dirTablePos+8 <= len(corrupted)-4 {
				binary.LittleEndian.PutUint32(corrupted[dirTablePos:dirTablePos+4], uint32(arenaLen+9999))
				crc := crc32.Checksum(corrupted[:len(corrupted)-4], crc32cTable)
				binary.LittleEndian.PutUint32(corrupted[len(corrupted)-4:], crc)
			}
		}

		if err := os.WriteFile(snapPath, corrupted, 0o600); err != nil {
			t.Fatal(err)
		}

		// Must NEVER panic; with SkipAutoScan=false it must discard bad snapshot and self-heal via RebuildIndex()!
		svcHeal, err := New(st, Options{})
		if err != nil {
			t.Fatalf("iter %d: self-healing New failed: %v", iter, err)
		}
		res := svcHeal.Search(SearchOptions{Query: "架构演进"})
		if res.TotalMatched != 1 {
			t.Fatalf("iter %d: self-healed service failed to find 架构演进.pdf: %+v", iter, res)
		}
		_ = svcHeal.Close()
	}
}

func TestDetectDefaultRootsOpenRevealAndConcurrentRebuild(t *testing.T) {
	// 1. DetectDefaultRoots with localized Chinese folders, Windows OneDrive takeover, and parent-child dedup.
	fakeHome := filepath.Join(t.TempDir(), "home")
	fakeOneDrive := filepath.Join(fakeHome, "OneDrive")
	for _, d := range []string{
		filepath.Join(fakeHome, "桌面"),
		filepath.Join(fakeHome, "Downloads"),
		filepath.Join(fakeOneDrive, "Documents"),
		filepath.Join(fakeHome, "Downloads", "SubChild"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	detected := detectDefaultRootsWithEnv(fakeHome, func(k string) string {
		if k == "OneDrive" {
			return fakeOneDrive
		}
		return ""
	})
	if len(detected) != 3 {
		t.Fatalf("expected 3 detected default roots, got %v", detected)
	}

	// Verify parent-child dedup collapses child directory into parent directory.
	merged := normalizeAndMergeParentDirs([]string{
		filepath.Join(fakeHome, "Downloads", "SubChild"),
		filepath.Join(fakeHome, "Downloads"),
	}, defaultCaseFold())
	if len(merged) != 1 || filepath.Base(merged[0]) != "Downloads" {
		t.Fatalf("expected child directory to merge into parent Downloads, got %v", merged)
	}

	// Verify empty auto-detection NEVER locks [] permanently into SQLite settings.
	emptyHome := filepath.Join(t.TempDir(), "empty_home")
	if err := os.MkdirAll(emptyHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", emptyHome)
	t.Setenv("USERPROFILE", emptyHome)
	t.Setenv("OneDrive", "")
	t.Setenv("OneDriveConsumer", "")
	t.Setenv("OneDriveCommercial", "")

	st := openTestStore(t)
	svcEmpty, err := New(st, Options{SkipAutoScan: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = svcEmpty.Close()
	if _, saved, err := st.GetSetting(settingRootsKey); err != nil || saved {
		t.Fatalf("empty auto-detected roots must not be locked into store: saved=%v err=%v", saved, err)
	}

	// 2. Open, Reveal, and SetOnOpenAction via headless osopen.SetRunner (zero GUI popup!).
	var invokedSpecs []osopen.CommandSpec
	restore := osopen.SetRunner(func(spec osopen.CommandSpec) error {
		invokedSpecs = append(invokedSpecs, spec)
		return nil
	})
	defer restore()

	rootA := filepath.Join(t.TempDir(), "rootA")
	rootB := filepath.Join(t.TempDir(), "rootB")
	targetFile := filepath.Join(rootA, "演示文稿.pptx")
	writeTestFile(t, targetFile, "slides", time.Now())
	for i := 0; i < 40; i++ {
		writeTestFile(t, filepath.Join(rootB, fmt.Sprintf("doc_%02d.txt", i)), "text", time.Now())
	}

	svc, err := New(st, Options{DefaultRoots: []string{rootA, rootB}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()

	var openCallbacks atomic.Int32
	svc.SetOnOpenAction(func() {
		openCallbacks.Add(1)
	})
	if err := svc.Open(targetFile); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := svc.Reveal(targetFile); err != nil {
		t.Fatalf("Reveal: %v", err)
	}
	if openCallbacks.Load() != 2 || len(invokedSpecs) != 2 {
		t.Fatalf("expected 2 open callbacks and 2 command specs, got callbacks=%d specs=%d", openCallbacks.Load(), len(invokedSpecs))
	}
	if err := svc.Open(filepath.Join(rootA, "non_existent.pdf")); err == nil {
		t.Fatal("expected error opening non-existent file")
	}
	if openCallbacks.Load() != 2 {
		t.Fatal("failed Open should not trigger onOpenAction")
	}

	// 3. Concurrent RebuildIndex + Search + RemoveRoot: Search never blocks and removed rootB never resurrects!
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			_ = svc.RebuildIndex()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_ = svc.Search(SearchOptions{Query: "演示"})
			_ = svc.Search(SearchOptions{})
		}
	}()
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Millisecond)
		_, _ = svc.RemoveRoot(rootB)
	}()
	wg.Wait()

	if res := svc.Search(SearchOptions{Query: "doc_"}); res.TotalMatched != 0 {
		t.Fatalf("removed rootB resurrected during concurrent RebuildIndex: %+v", res.Items)
	}
}

func TestCloseZeroGoroutineLeak(t *testing.T) {
	// Warm up shared one-time pinyin dictionary table and SQLite pool before sampling baseline goroutines.
	_ = pinyin.Build("预热字典")
	st := openTestStore(t)
	root := filepath.Join(t.TempDir(), "leak_check")
	for i := 0; i < 30; i++ {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("项目文档_%02d.md", i)), "body", time.Now())
	}

	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	for round := 0; round < 5; round++ {
		mw := newMockWatcher()
		svc, err := New(st, Options{
			DefaultRoots: []string{root},
			Watcher:      mw,
		})
		if err != nil {
			t.Fatalf("round %d New: %v", round, err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = svc.RebuildIndex()
		}()
		go func() {
			defer wg.Done()
			_ = svc.Search(SearchOptions{Query: "项目"})
		}()

		// Idempotent concurrent Close calls.
		if err := svc.Close(); err != nil {
			t.Fatalf("round %d Close: %v", round, err)
		}
		if err := svc.Close(); err != nil {
			t.Fatalf("round %d second Close: %v", round, err)
		}
		wg.Wait()
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+1 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseGoroutines+1 {
		t.Fatalf("goroutine leak detected: baseline=%d current=%d", baseGoroutines, cur)
	}
}

// --- Differential Oracle Fuzz Test: Bitmask Index + Top-K Heap + QueryCache vs Stateless Brute-Force Scan ---

func bruteForceOracleSearch(oracle map[string]FileItem, opts SearchOptions) (items []FileItem, totalIndexed int, totalMatched int) {
	totalIndexed = len(oracle)
	if totalIndexed == 0 {
		return []FileItem{}, 0, 0
	}

	pq := parseSearchQuery(opts)
	if pq.filterMode == filterImpossible {
		return []FileItem{}, totalIndexed, 0
	}

	matches := make([]FileItem, 0, len(oracle))
	for _, item := range oracle {
		fk, _ := parseKindName(item.Kind)
		if !pq.matchesEntryFilter(item.IsDir, fk, item.Ext) {
			continue
		}

		if !pq.hasKeywords {
			copied := item
			copied.Score = 0
			matches = append(matches, copied)
			continue
		}

		// Brute-force evaluation directly from raw strings without 64-bit combined bitmask shortcut,
		// without directory deduplication table, without recentOrder, and without Top-K heap!
		nameTok := pinyin.Build(item.Name)
		dm := buildDirMeta(item.Dir)
		score, ok := scoreEntryAgainstQuery(&pq, item.Ext, item.IsDir, &nameTok, &dm)
		if !ok {
			continue
		}
		copied := item
		copied.Score = score
		matches = append(matches, copied)
	}

	totalMatched = len(matches)
	if totalMatched == 0 {
		return []FileItem{}, totalIndexed, 0
	}

	if !pq.hasKeywords {
		slices.SortFunc(matches, func(a, b FileItem) int {
			if a.ModTime != b.ModTime {
				if a.ModTime > b.ModTime {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Path, b.Path)
		})
	} else {
		slices.SortFunc(matches, func(a, b FileItem) int {
			if a.Score != b.Score {
				if a.Score > b.Score {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Path, b.Path)
		})
	}

	if len(matches) > pq.limit {
		matches = matches[:pq.limit]
	}
	return matches, totalIndexed, totalMatched
}

func FuzzIndexMatchesBruteForce(f *testing.F) {
	f.Add([]byte("seed-1-chinese-pinyin-paths"), "产品部/方案", "all", 5)
	f.Add([]byte("seed-2-polyphone-cqyh"), "chongqing", "file", 10)
	f.Add([]byte("seed-3-ext-filter"), "ext:pdf", "", 80)
	f.Add([]byte("seed-4-dot-ext"), ".go", "code", 3)
	f.Add([]byte("seed-5-dir-only"), "dir: 研发", "dir", 4)
	f.Add([]byte("seed-6-empty-recent"), "", "doc", 2)
	f.Add([]byte("seed-7-windows-slash"), `研发\方案`, "", 7)
	f.Add([]byte("seed-8-multi-word"), "产品 预算", "all", 15)

	wsRoot := filepath.FromSlash("/ws")
	dirPool := []string{
		filepath.Join(wsRoot, "产品部"),
		filepath.Join(wsRoot, "产品部", "2026方案"),
		filepath.Join(wsRoot, "研发-中心"),
		filepath.Join(wsRoot, "研发.平台", "core"),
		filepath.Join(wsRoot, "财务报表", "重庆分行"),
		filepath.Join(wsRoot, "Design", "Assets"),
		filepath.Join(wsRoot, "音乐素材"),
	}
	stemPool := []string{
		"季度方案", "重庆银行账单", "音乐播放器", "架构设计", "README",
		"VSCodeConfig", "main", "预算汇总_v2", "首页海报", "接口文档",
		"---", "CaféNotes", "攻略汇总",
	}
	extPool := []string{
		".pdf", ".docx", ".xlsx", ".png", ".go", ".ts", ".zip", ".mp3", ".bin", "",
	}
	kindOptPool := []string{"", "all", "file", "dir", "doc", "image", "code", "archive", "media"}
	queryPool := []string{
		"", "方案", "fangan", "fang an", "jdfa", "chongqing", "zhongqing", "yinhang", "yinxing",
		"yinyue", "yinle", "gonglue", "gonglve", "ext:pdf", "ext:.docx", ".go", "dir:", "file:",
		"dir: 产品部", "file: 方案", "产品部/方案", `产品部\2026方案`, "chanpinbu/fangan",
		"产品 方案", "vscode", "vsc", "cafe", "--",
	}

	f.Fuzz(func(t *testing.T, entropy []byte, rawQuery string, rawKind string, rawLimit int) {
		var s1, s2 uint64 = 0x9E3779B97F4A7C15, 0xBF58476D1CE4E5B9
		for i, b := range entropy {
			if i&1 == 0 {
				s1 = (s1 ^ uint64(b)) * 0x94D049BB133111EB
			} else {
				s2 = (s2 ^ uint64(b)) * 0xD6E8FEB86659FD93
			}
		}
		rng := rand.New(rand.NewPCG(s1, s2))

		const caseFold = false // deterministic POSIX virtual tree in oracle
		oracle := make(map[string]FileItem, 48)
		var initRecs []rawRecord

		addVirtualEntry := func(dir, name string, isDir bool, size, modTime int64) rawRecord {
			rec := rawRecord{
				dir:     dir,
				name:    name,
				size:    size,
				modTime: modTime,
				isDir:   isDir,
			}
			hydrateRawRecord(&rec)
			fullPath := joinDirAndName(dir, name)
			oracle[makePathKey(fullPath, caseFold)] = FileItem{
				Path:    fullPath,
				Name:    name,
				Dir:     dir,
				Ext:     rec.ext,
				Kind:    rec.kind.String(),
				IsDir:   isDir,
				Size:    rec.size,
				ModTime: modTime,
			}
			return rec
		}

		// Register directory entries themselves plus random files.
		for _, d := range dirPool {
			if d == wsRoot {
				continue
			}
			pDir, base := splitDirAndName(d)
			if pDir != string(filepath.Separator) && pDir != "" {
				initRecs = append(initRecs, addVirtualEntry(pDir, base, true, 0, int64(1000+rng.IntN(20))))
			}
		}

		numFiles := 12 + rng.IntN(28)
		for i := 0; i < numFiles; i++ {
			dir := dirPool[rng.IntN(len(dirPool))]
			stem := stemPool[rng.IntN(len(stemPool))]
			ext := extPool[rng.IntN(len(extPool))]
			name := fmt.Sprintf("%s_%d%s", stem, rng.IntN(6), ext)
			// Intentionally use small modTime range [1000..1008] to heavily exercise tie-breaking!
			modTime := int64(1000 + rng.IntN(8))
			size := int64(rng.IntN(50000))
			initRecs = append(initRecs, addVirtualEntry(dir, name, false, size, modTime))
		}

		idx := buildFileIndex(initRecs, caseFold)
		var gen uint64 = 2
		idx.gen = gen
		qCache := snapcache.NewQueryCache[queryCacheKey, cachedQueryVal](64)

		// Apply random incremental mutations (upserts, overwrites, single file deletes, and cascading folder deletes!).
		numOps := 3 + rng.IntN(8)
		for op := 0; op < numOps; op++ {
			next := idx.cloneForMutation()
			switch rng.IntN(3) {
			case 0:
				// Upsert or overwrite file
				dir := dirPool[rng.IntN(len(dirPool))]
				name := stemPool[rng.IntN(len(stemPool))] + extPool[rng.IntN(len(extPool))]
				rec := addVirtualEntry(dir, name, false, int64(rng.IntN(9999)), int64(1000+rng.IntN(10)))
				next.upsertPrebuiltRecord(&rec)
				next.rebuildRecentOrder()
			case 1:
				// Cascading directory remove
				targetDir := dirPool[rng.IntN(len(dirPool))]
				next.removePathCascade(targetDir, nil)
				filtered := next.recentOrder[:0]
				for _, eid := range next.recentOrder {
					if !next.entries[eid].deleted {
						filtered = append(filtered, eid)
					}
				}
				next.recentOrder = filtered
				for k, it := range oracle {
					if _, under := relToRootSlash(targetDir, it.Path, caseFold); under {
						delete(oracle, k)
					}
				}
			case 2:
				// Single random existing item remove (cascading in oracle too if item is a directory)
				for _, it := range oracle {
					next.removePathCascade(it.Path, nil)
					for okKey, other := range oracle {
						if _, under := relToRootSlash(it.Path, other.Path, caseFold); under {
							delete(oracle, okKey)
						}
					}
					break
				}
				filtered := next.recentOrder[:0]
				for _, eid := range next.recentOrder {
					if !next.entries[eid].deleted {
						filtered = append(filtered, eid)
					}
				}
				next.recentOrder = filtered
			}
			gen += 2
			next.gen = gen
			idx = next
		}

		limit := rawLimit
		if limit < -2 || limit > 100 {
			limit = 1 + (int(uint(limit)) % 25)
		}

		queriesToCheck := []SearchOptions{
			{Query: rawQuery, Kind: rawKind, Limit: limit},
			{Query: queryPool[rng.IntN(len(queryPool))], Kind: kindOptPool[rng.IntN(len(kindOptPool))], Limit: 1 + rng.IntN(12)},
			{Query: "", Kind: kindOptPool[rng.IntN(len(kindOptPool))], Limit: 5},
		}

		// Verify CRC32C binary snapshot round-trip preserves 100% identical search behavior!
		snapBytes, err := encodeSnapshot(idx, 0xCAFEBABE12345678, 1700000000000)
		if err != nil {
			t.Fatalf("encodeSnapshot failed: %v", err)
		}
		restoredIdx, restoredAt, err := decodeSnapshot(snapBytes, 0xCAFEBABE12345678, caseFold)
		if err != nil {
			t.Fatalf("decodeSnapshot failed: %v", err)
		}
		if restoredAt != 1700000000000 {
			t.Fatalf("restored LastIndexedAt mismatch: %d", restoredAt)
		}

		for _, qOpts := range queriesToCheck {
			effLimit := qOpts.Limit
			if effLimit <= 0 {
				effLimit = defaultSearchLimit
			}
			ck := queryCacheKey{query: qOpts.Query, kind: qOpts.Kind, limit: effLimit}

			// Run twice to exercise both uncached bitmask+heap execution and QueryCache hit!
			for pass := 0; pass < 2; pass++ {
				var gotItems []FileItem
				var gotIndexed, gotMatched int
				if cached, ok := qCache.Get(idx.gen, ck); ok {
					gotItems = cached.items
					gotIndexed = cached.totalIndexed
					gotMatched = cached.totalMatched
				} else {
					gotItems, gotIndexed, gotMatched = idx.search(qOpts)
					qCache.Put(idx.gen, ck, cachedQueryVal{
						items:        gotItems,
						totalIndexed: gotIndexed,
						totalMatched: gotMatched,
					})
				}

				wantItems, wantIndexed, wantMatched := bruteForceOracleSearch(oracle, qOpts)

				if gotIndexed != wantIndexed {
					t.Fatalf("TotalIndexed mismatch for opts=%+v: got %d, want %d", qOpts, gotIndexed, wantIndexed)
				}
				if gotMatched != wantMatched {
					t.Fatalf("TotalMatched mismatch for opts=%+v: got %d, want %d", qOpts, gotMatched, wantMatched)
				}
				if !slices.Equal(gotItems, wantItems) {
					t.Fatalf("Items mismatch for opts=%+v (pass=%d):\ngot:  %+v\nwant: %+v", qOpts, pass, gotItems, wantItems)
				}

				if pass == 0 {
					snapItems, snapIndexed, snapMatched := restoredIdx.search(qOpts)
					if snapIndexed != wantIndexed || snapMatched != wantMatched || !slices.Equal(snapItems, wantItems) {
						t.Fatalf("Snapshot restored mismatch for opts=%+v:\ngot:  %+v\nwant: %+v", qOpts, snapItems, wantItems)
					}
				}
			}
		}
	})
}

func BenchmarkSearch100k(b *testing.B) {
	const totalFiles = 100_000
	const totalDirs = 1_000

	depts := []string{"产品部", "研发中心", "设计部", "财务部", "市场运营", "Platform", "Backend", "Frontend"}
	projs := []string{"官网改版", "桌面客户端", "年度预算", "季度方案", "搜索引擎", "DesignSystem", "CoreEngine", "DataPipeline"}
	stems := []string{
		"季度汇报方案", "接口设计规范", "重庆银行账单", "架构评审纪要", "性能优化报告",
		"service_handler", "index_snapshot", "user_dashboard", "release_bundle", "visual_mockup",
	}
	exts := []string{".pdf", ".docx", ".xlsx", ".md", ".go", ".ts", ".png", ".zip", ".mp4", ".json"}

	dirs := make([]string, totalDirs)
	for d := 0; d < totalDirs; d++ {
		dirs[d] = fmt.Sprintf("/Users/demo/%s/%s/mod_%03d", depts[d%len(depts)], projs[(d/8)%len(projs)], d)
	}

	// Use 503 unique filename templates (coprime with 1000 directories: lcm(1000, 503) = 503,000 > 100,000)
	// so all 100,000 file paths are 100% unique with authentic precomputed pinyin tokens.
	const templateCount = 503
	templates := make([]rawRecord, templateCount)
	for i := 0; i < templateCount; i++ {
		name := fmt.Sprintf("%s_%03d%s", stems[i%len(stems)], i, exts[i%len(exts)])
		rec := rawRecord{
			name:  name,
			isDir: false,
		}
		hydrateRawRecord(&rec)
		templates[i] = rec
	}

	records := make([]rawRecord, totalFiles)
	for i := 0; i < totalFiles; i++ {
		tpl := templates[i%templateCount]
		records[i] = rawRecord{
			dir:       dirs[i%totalDirs],
			name:      tpl.name,
			ext:       tpl.ext,
			size:      int64(1024 + (i%4096)*16),
			modTime:   int64(1_700_000_000_000 + i),
			isDir:     false,
			kind:      tpl.kind,
			hasTokens: true,
			tokens:    tpl.tokens,
		}
	}

	idx := buildFileIndex(records, true)
	idx.gen = 2

	svc := &Service{
		queryCache: snapcache.NewQueryCache[queryCacheKey, cachedQueryVal](queryCacheCapacity),
		caseFold:   true,
	}
	svc.idxPtr.Store(idx)

	b.Run("Build100kIndex", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cloned := slices.Clone(records)
			built := buildFileIndex(cloned, true)
			if built.activeCount != totalFiles {
				b.Fatalf("unexpected count %d", built.activeCount)
			}
		}
	})

	b.Run("UncachedKeyword100k", func(b *testing.B) {
		opts := SearchOptions{Query: "cqyhzd", Limit: 80}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			items, _, matched := idx.search(opts)
			if matched == 0 || len(items) == 0 {
				b.Fatal("expected matches")
			}
		}
	})

	b.Run("UncachedPathAndExt100k", func(b *testing.B) {
		opts := SearchOptions{Query: "ext:pdf 产品部/季度汇报", Limit: 80}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			items, _, matched := idx.search(opts)
			if matched == 0 || len(items) == 0 {
				b.Fatal("expected path+ext matches")
			}
		}
	})

	b.Run("EmptyQueryRecent100k", func(b *testing.B) {
		opts := SearchOptions{Kind: "doc", Limit: 80}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			items, _, matched := idx.search(opts)
			if matched == 0 || len(items) != 80 {
				b.Fatal("expected 80 recent docs")
			}
		}
	})

	b.Run("CachedRepeatKeystrokeZeroAlloc", func(b *testing.B) {
		opts := SearchOptions{Query: "产品部/季度汇报", Kind: "doc", Limit: 80}
		_ = svc.Search(opts)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := svc.Search(opts)
			if res.TotalMatched == 0 {
				b.Fatal("expected cached matches")
			}
		}
	})
}
