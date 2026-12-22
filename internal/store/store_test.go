package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/1518830942/latch/internal/snapcache"
)

func TestSQLiteFileURIEscapingAndWindowsPaths(t *testing.T) {
	cases := []struct {
		name  string
		path  string
		query string
		want  string
	}{
		{
			name:  "posix_special_chars",
			path:  "/tmp/dir #1?foo=bar%20%ab/latch.db",
			query: "_busy_timeout=5000",
			want:  "file:///tmp/dir%20%231%3Ffoo%3Dbar%2520%25ab/latch.db?_busy_timeout=5000",
		},
		{
			name:  "windows_drive_backslash_and_special",
			path:  `C:\Users\Alice#1?2%ab\AppData\Local\Latch\latch.db`,
			query: "_query_only=on",
			want:  "file:///C:/Users/Alice%231%3F2%25ab/AppData/Local/Latch/latch.db?_query_only=on",
		},
		{
			name:  "windows_extended_drive",
			path:  `\\?\D:\Latch#Data%1\latch.db`,
			query: "",
			want:  "file:///D:/Latch%23Data%251/latch.db",
		},
		{
			name:  "windows_unc_path",
			path:  `\\nas01\share#dept\latch.db`,
			query: "_txlock=immediate",
			want:  "file:////nas01/share%23dept/latch.db?_txlock=immediate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sqliteFileURI(tc.path, tc.query)
			if got != tc.want {
				t.Fatalf("sqliteFileURI(%q, %q)\n got: %s\nwant: %s", tc.path, tc.query, got, tc.want)
			}
		})
	}
}

func TestOpenSpecialCharDirectoryAndPersistence(t *testing.T) {
	parent := t.TempDir()
	folderName := "latch #1 %25 %ab 空间 数据"
	if runtime.GOOS != "windows" {
		folderName += " ?query&param=1"
	}
	specialDir := filepath.Join(parent, folderName)

	st, err := Open(specialDir)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", specialDir, err)
	}

	// Verify subdirectories and database file are created strictly inside specialDir.
	for _, dir := range []string{st.DataDir(), st.AttachmentsDir(), st.PluginsDir()} {
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected directory %q to exist, err=%v", dir, statErr)
		}
	}
	dbFile := filepath.Join(specialDir, DBFileName)
	if _, err := os.Stat(dbFile); err != nil {
		t.Fatalf("expected latch.db inside specialDir (%q): %v", dbFile, err)
	}

	// Ensure no truncated stray files were created outside specialDir in parent.
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("ReadDir(parent) failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != folderName {
		t.Fatalf("unexpected stray files created outside specialDir in parent: %+v", entries)
	}

	if err := st.SetSetting("hotkey", "Alt+Space"); err != nil {
		t.Fatalf("SetSetting failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Cold reopen on the exact same special-character directory.
	st2, err := Open(specialDir)
	if err != nil {
		t.Fatalf("reopen Open(%q) failed: %v", specialDir, err)
	}
	defer st2.Close()

	got, ok, err := st2.GetSetting("hotkey")
	if err != nil || !ok || got != "Alt+Space" {
		t.Fatalf("persisted setting mismatch after reopen: got=%q ok=%v err=%v", got, ok, err)
	}
}

func TestReadWritePoolPragmasAndForeignKeys(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	// Check multiple simultaneous pooled connections on readDB to guarantee DSN pragmas
	// apply to every connection in the pool, not just the first connection.
	func() {
		ctx := context.Background()
		conns := make([]*sql.Conn, 4)
		defer func() {
			for _, c := range conns {
				if c != nil {
					_ = c.Close()
				}
			}
		}()
		for i := range conns {
			c, err := st.ReadDB().Conn(ctx)
			if err != nil {
				t.Fatalf("checkout readDB conn %d: %v", i, err)
			}
			conns[i] = c
		}

		for i, c := range conns {
			var queryOnly, fk, busyTimeout, tempStore int
			if err := c.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != 1 {
				t.Fatalf("conn %d query_only=%d err=%v, want 1", i, queryOnly, err)
			}
			if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
				t.Fatalf("conn %d foreign_keys=%d err=%v, want 1", i, fk, err)
			}
			if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil || busyTimeout != 5000 {
				t.Fatalf("conn %d busy_timeout=%d err=%v, want 5000", i, busyTimeout, err)
			}
			if err := c.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore); err != nil || tempStore != 2 {
				t.Fatalf("conn %d temp_store=%d err=%v, want 2 (MEMORY)", i, tempStore, err)
			}
			if _, err := c.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at) VALUES ('x', 'y', 1)`); err == nil {
				t.Fatalf("conn %d on readDB must reject write operations", i)
			}
		}
	}()

	// Verify WAL journal mode and ON DELETE CASCADE on writeDB.
	var journalMode string
	if err := st.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("read journal_mode: %v", err)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", journalMode)
	}

	err = st.WithTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO vault_projects (id, department, project, dir_path, created_at) VALUES ('p1', '产品部', '官网改版', '/tmp/p1', 100)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO vault_docs (id, project_id, doc_name, ext, active_version_id, updated_at) VALUES ('d1', 'p1', 'PRD', '.md', 'v1', 100)`); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO vault_versions (id, doc_id, version_label, file_path, note, file_size, created_at) VALUES ('v1', 'd1', 'v1.0', '/tmp/p1/PRD_v1.md', '', 128, 100)`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed cascade entities: %v", err)
	}

	if _, err := st.ExecWrite(`DELETE FROM vault_projects WHERE id = 'p1'`); err != nil {
		t.Fatalf("delete parent project: %v", err)
	}

	var docCount, verCount int
	if err := st.QueryRow(`SELECT COUNT(*) FROM vault_docs`).Scan(&docCount); err != nil || docCount != 0 {
		t.Fatalf("expected cascade delete on vault_docs, count=%d err=%v", docCount, err)
	}
	if err := st.QueryRow(`SELECT COUNT(*) FROM vault_versions`).Scan(&verCount); err != nil || verCount != 0 {
		t.Fatalf("expected cascade delete on vault_versions, count=%d err=%v", verCount, err)
	}
}

func TestSettingsCRUDAndSeqlockProgression(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	if g := st.CommitGen(); g != 2 {
		t.Fatalf("expected initial CommitGen=2, got %d", g)
	}

	// Empty state.
	if val, ok, err := st.GetSetting("missing"); err != nil || ok || val != "" {
		t.Fatalf("expected missing setting ('', false, nil), got (%q, %v, %v)", val, ok, err)
	}
	all, err := st.GetAllSettings()
	if err != nil || all == nil || len(all) != 0 {
		t.Fatalf("expected empty non-nil settings map, got %v err=%v", all, err)
	}

	// Insert & update settings advance CommitGen by +2 each.
	if err := st.SetSetting("theme", "light"); err != nil {
		t.Fatalf("SetSetting(theme=light): %v", err)
	}
	if g := st.CommitGen(); g != 4 {
		t.Fatalf("expected CommitGen=4 after SetSetting, got %d", g)
	}

	if err := st.SetSetting("theme", "dark"); err != nil {
		t.Fatalf("SetSetting(theme=dark): %v", err)
	}
	if err := st.SetSetting("reset_idle_sec", "60"); err != nil {
		t.Fatalf("SetSetting(reset_idle_sec): %v", err)
	}

	val, ok, err := st.GetSetting("theme")
	if err != nil || !ok || val != "dark" {
		t.Fatalf("GetSetting(theme) got (%q, %v, %v), want ('dark', true, nil)", val, ok, err)
	}

	all, err = st.GetAllSettings()
	if err != nil || len(all) != 2 || all["theme"] != "dark" || all["reset_idle_sec"] != "60" {
		t.Fatalf("GetAllSettings mismatch: %+v err=%v", all, err)
	}

	// Verify odd parity inside WithTx and clean recovery to even parity on rollback error.
	preTxGen := st.CommitGen()
	var inTxGen uint64
	sentinelErr := errors.New("intentional rollback")
	err = st.WithTx(func(tx *sql.Tx) error {
		inTxGen = st.CommitGen()
		if _, execErr := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('rolled_back', '1', 1)`); execErr != nil {
			return execErr
		}
		return sentinelErr
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("expected sentinelErr, got %v", err)
	}
	if inTxGen&1 != 1 || inTxGen != preTxGen+1 {
		t.Fatalf("expected odd CommitGen (%d) inside WithTx, got %d", preTxGen+1, inTxGen)
	}
	if postTxGen := st.CommitGen(); postTxGen&1 != 0 || postTxGen != preTxGen+2 {
		t.Fatalf("expected even CommitGen (%d) after rolled-back WithTx, got %d", preTxGen+2, postTxGen)
	}
	if _, ok, err := st.GetSetting("rolled_back"); err != nil || ok {
		t.Fatalf("rolled_back row must not persist: ok=%v err=%v", ok, err)
	}

	beforeBump := st.CommitGen()
	st.BumpGen()
	if got := st.CommitGen(); got != beforeBump+2 {
		t.Fatalf("expected BumpGen to advance +2 (%d -> %d), got %d", beforeBump, beforeBump+2, got)
	}
}

func TestConcurrentSeqlockWithRealSQLiteAndMirror(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	mirror := snapcache.NewMirror[int](
		st.CommitGen,
		func() (int, error) {
			var cnt int
			if err := st.QueryRow(`SELECT COUNT(*) FROM todos`).Scan(&cnt); err != nil {
				return 0, err
			}
			return cnt, nil
		},
	)
	qcache := snapcache.NewQueryCache[string, int](64)

	const writers = 4
	const perWriter = 40
	const readers = 10

	stopReaders := make(chan struct{})
	errCh := make(chan error, readers+writers)

	var readerWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					cnt, gen, err := mirror.Load()
					if err != nil {
						errCh <- err
						return
					}
					if cached, ok := qcache.Get(gen, "count"); ok && cached != cnt {
						errCh <- fmt.Errorf("query cache mismatch at gen %d: cached=%d mirror=%d", gen, cached, cnt)
						return
					}
					qcache.Put(gen, "count", cnt)
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(worker int) {
			defer writerWG.Done()
			for i := 0; i < perWriter; i++ {
				id := fmt.Sprintf("todo-%d-%d", worker, i)
				now := time.Now().UnixMilli()
				var writeErr error
				if i%2 == 0 {
					writeErr = st.WithTx(func(tx *sql.Tx) error {
						_, err := tx.Exec(
							`INSERT INTO todos (id, title, created_at) VALUES (?, ?, ?)`,
							id, "Title "+id, now,
						)
						return err
					})
				} else {
					_, writeErr = st.ExecWrite(
						`INSERT INTO todos (id, title, created_at) VALUES (?, ?, ?)`,
						id, "Title "+id, now,
					)
				}
				if writeErr != nil {
					errCh <- writeErr
					return
				}
			}
		}(w)
	}

	writerWG.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for e := range errCh {
		t.Fatalf("concurrent read/write error: %v", e)
	}

	wantTotal := writers * perWriter
	gotTotal, gotGen, err := mirror.Load()
	if err != nil {
		t.Fatalf("final mirror.Load failed: %v", err)
	}
	if gotGen&1 != 0 {
		t.Fatalf("final CommitGen must be even, got %d", gotGen)
	}
	if gotTotal != wantTotal {
		t.Fatalf("R-15 stale snapshot detected! mirror returned %d todos at gen %d, want %d", gotTotal, gotGen, wantTotal)
	}
}

func TestConcurrentColdStartMigration(t *testing.T) {
	dir := t.TempDir()
	const openers = 8

	stores := make([]*Store, openers)
	errs := make([]error, openers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			stores[idx], errs[idx] = Open(dir)
		}(i)
	}
	close(start)
	wg.Wait()

	defer func() {
		for _, s := range stores {
			if s != nil {
				_ = s.Close()
			}
		}
	}()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Open[%d] failed: %v", i, err)
		}
	}

	var versions int
	if err := stores[0].QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 1`).Scan(&versions); err != nil || versions != 1 {
		t.Fatalf("expected exactly 1 migration row for version=1, got count=%d err=%v", versions, err)
	}
}

func TestSchemaTablesAndExplainQueryPlanZeroTempBTree(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	requiredTables := []string{
		"schema_migrations",
		"settings",
		"app_usage",
		"app_latch",
		"vault_projects",
		"vault_docs",
		"vault_versions",
		"todos",
		"todo_attachments",
		"favorites",
		"plugins_state",
		"plugin_kv",
	}
	for _, tbl := range requiredTables {
		var name string
		if err := st.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&name); err != nil {
			t.Fatalf("missing required table %q: %v", tbl, err)
		}
	}

	queryPlans := []struct {
		name      string
		sql       string
		args      []any
		wantIndex string
	}{
		{
			name:      "vault_projects_by_dept_proj",
			sql:       `SELECT id, department, project, dir_path FROM vault_projects WHERE department = ? ORDER BY project ASC`,
			args:      []any{"技术部"},
			wantIndex: "idx_vault_projects_dept_proj",
		},
		{
			name:      "vault_docs_by_project_updated",
			sql:       `SELECT id, doc_name, ext, updated_at FROM vault_docs WHERE project_id = ? ORDER BY updated_at DESC`,
			args:      []any{"proj-1"},
			wantIndex: "idx_vault_docs_project_updated",
		},
		{
			name:      "vault_versions_by_doc_created",
			sql:       `SELECT id, version_label, file_path FROM vault_versions WHERE doc_id = ? ORDER BY created_at DESC`,
			args:      []any{"doc-1"},
			wantIndex: "idx_vault_versions_doc_created",
		},
		{
			name:      "todos_by_status_created",
			sql:       `SELECT id, title, created_at FROM todos WHERE status = ? ORDER BY created_at DESC`,
			args:      []any{"todo"},
			wantIndex: "idx_todos_status_created",
		},
		{
			name:      "todos_all_ordered",
			sql:       `SELECT id, title, created_at FROM todos ORDER BY created_at DESC`,
			args:      nil,
			wantIndex: "idx_todos_created",
		},
		{
			name:      "todo_attachments_by_todo_created",
			sql:       `SELECT id, kind, label, target FROM todo_attachments WHERE todo_id = ? ORDER BY created_at ASC`,
			args:      []any{"todo-1"},
			wantIndex: "idx_todo_attachments_todo_created",
		},
		{
			name:      "favorites_by_status_collected",
			sql:       `SELECT id, title, url FROM favorites WHERE status = ? ORDER BY collected_at DESC`,
			args:      []any{"unread"},
			wantIndex: "idx_favorites_status_collected",
		},
		{
			name:      "favorites_by_platform_collected",
			sql:       `SELECT id, title, url FROM favorites WHERE platform = ? ORDER BY collected_at DESC`,
			args:      []any{"zhihu"},
			wantIndex: "idx_favorites_platform_collected",
		},
		{
			name:      "favorites_all_ordered",
			sql:       `SELECT id, title, url FROM favorites ORDER BY collected_at DESC`,
			args:      nil,
			wantIndex: "idx_favorites_collected",
		},
		{
			name:      "plugin_kv_by_plugin",
			sql:       `SELECT key, value FROM plugin_kv WHERE plugin_id = ? ORDER BY key ASC`,
			args:      []any{"quick-notes"},
			wantIndex: "sqlite_autoindex_plugin_kv_1",
		},
	}

	for _, tc := range queryPlans {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.Query("EXPLAIN QUERY PLAN "+tc.sql, tc.args...)
			if err != nil {
				t.Fatalf("EXPLAIN QUERY PLAN failed: %v", err)
			}
			defer rows.Close()

			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatalf("scan EQP row: %v", err)
				}
				details = append(details, detail)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("EQP rows err: %v", err)
			}

			plan := strings.Join(details, " | ")
			if strings.Contains(strings.ToUpper(plan), "TEMP B-TREE") {
				t.Fatalf("unexpected TEMP B-TREE in query plan for %s: %s", tc.name, plan)
			}
			if !strings.Contains(plan, tc.wantIndex) {
				t.Fatalf("expected index %q in plan for %s, got: %s", tc.wantIndex, tc.name, plan)
			}
		})
	}
}

func TestCloseIdempotentAndZeroGoroutineLeak(t *testing.T) {
	// Warm up SQLite driver once before measuring baseline goroutines.
	warm, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("warm Open failed: %v", err)
	}
	_ = warm.Close()
	time.Sleep(20 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	if err := st.SetSetting("k", "v"); err != nil {
		t.Fatalf("SetSetting failed: %v", err)
	}
	if _, _, err := st.GetSetting("k"); err != nil {
		t.Fatalf("GetSetting failed: %v", err)
	}

	// Concurrent Close calls must all succeed idempotently.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := st.Close(); err != nil {
				t.Errorf("concurrent Close returned error: %v", err)
			}
		}()
	}
	wg.Wait()

	// Repeated sequential Close + nil receiver safety.
	if err := st.Close(); err != nil {
		t.Fatalf("second Close returned error: %v", err)
	}
	var nilStore *Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil Store.Close returned error: %v", err)
	}

	// Writes after Close must fail cleanly without leaving CommitGen odd.
	if err := st.WithTx(func(tx *sql.Tx) error { return nil }); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("expected sql.ErrConnDone after Close, got %v", err)
	}
	if _, err := st.ExecWrite(`DELETE FROM settings`); !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("expected sql.ErrConnDone from ExecWrite after Close, got %v", err)
	}
	if g := st.CommitGen(); g&1 != 0 {
		t.Fatalf("CommitGen must remain even after closed write rejection, got %d", g)
	}

	// Allow database/sql pool cleaner goroutines to settle and verify zero leak.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline+1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseline+1 {
		t.Fatalf("goroutine leak detected after Close(): baseline=%d current=%d", baseline, cur)
	}
}

func TestOpenMigratesLegacyMyBoxDBInPlace(t *testing.T) {
	dir := t.TempDir()

	// Create a store, write data, close it, then rename latch.db -> mybox.db to simulate an existing dataDir.
	s1, err := Open(dir)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if err := s1.SetSetting("shortcut", "Alt+Q"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close s1: %v", err)
	}

	if err := os.Rename(filepath.Join(dir, DBFileName), filepath.Join(dir, LegacyDBFileName)); err != nil {
		t.Fatalf("rename to legacy mybox.db: %v", err)
	}

	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open with legacy mybox.db: %v", err)
	}
	defer s2.Close()

	if _, err := os.Stat(filepath.Join(dir, DBFileName)); err != nil {
		t.Fatalf("expected latch.db after in-place migration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, LegacyDBFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected mybox.db renamed away after in-place migration, err=%v", err)
	}

	got, ok, err := s2.GetSetting("shortcut")
	if err != nil || !ok || got != "Alt+Q" {
		t.Fatalf("expected migrated shortcut 'Alt+Q', got (%q, %v, %v)", got, ok, err)
	}
}
