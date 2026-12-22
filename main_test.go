package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/1518830942/latch/internal/store"
)

func TestMainRunCheckInitWithPSNAndDeferFlush(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "latch-data")
	sampleRoot := filepath.Join(tmpDir, "sample-docs")
	if err := os.MkdirAll(sampleRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll sampleRoot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sampleRoot, "readme.md"), []byte("# Latch"), 0o644); err != nil {
		t.Fatalf("WriteFile sample doc: %v", err)
	}

	args := []string{
		"-psn_0_12345",
		"-data-dir", dataDir,
		"-index-roots", sampleRoot,
		"-check-init",
	}
	if err := run(args); err != nil {
		t.Fatalf("run(%v) failed: %v", args, err)
	}

	// Verify embedded builtin plugins were extracted cleanly.
	for _, rel := range []string{
		filepath.Join("builtin-plugins", "bili-music", "plugin.json"),
		filepath.Join("builtin-plugins", "bili-music", "main.js"),
		filepath.Join("builtin-plugins", "quick-notes", "plugin.json"),
		filepath.Join("builtin-plugins", "quick-notes", "main.js"),
		store.DBFileName,
	} {
		p := filepath.Join(dataDir, rel)
		if info, err := os.Stat(p); err != nil || info.IsDir() || info.Size() == 0 {
			t.Fatalf("expected non-empty extracted/persisted file %s, err=%v", p, err)
		}
	}

	// Re-open store to verify all defer flushes completed cleanly without lingering locks
	// and both builtin plugins were persisted in plugins_state.
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("re-open store after run() teardown: %v", err)
	}
	defer st.Close()

	var builtinCount int
	if err := st.QueryRow(`SELECT COUNT(*) FROM plugins_state WHERE is_builtin = 1`).Scan(&builtinCount); err != nil {
		t.Fatalf("query plugins_state: %v", err)
	}
	if builtinCount < 2 {
		t.Fatalf("persisted builtin plugin count = %d, want >= 2", builtinCount)
	}
}

func TestMainRunInvalidFlagReturnsCleanError(t *testing.T) {
	if err := run([]string{"-psn_0_999", "-definitely-invalid-flag"}); err == nil {
		t.Fatal("expected error for unknown CLI flag, got nil")
	}
}

func TestMigrateLegacyMyBoxDataDir(t *testing.T) {
	base := t.TempDir()
	legacyDir := filepath.Join(base, "MyBox")
	targetDir := filepath.Join(base, "Latch")

	// Seed a legacy MyBox store and rename its db back to mybox.db to simulate an existing v1.1.x install.
	legacyStore, err := store.Open(legacyDir)
	if err != nil {
		t.Fatalf("seed legacy store: %v", err)
	}
	if err := legacyStore.SetSetting("theme", "dark"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	legacyShot := filepath.Join(legacyStore.AttachmentsDir(), "shot_01.png")
	if err := os.WriteFile(legacyShot, []byte("fake-png-bytes"), 0o644); err != nil {
		t.Fatalf("write legacy screenshot: %v", err)
	}
	if _, err := legacyStore.ExecWrite(`INSERT INTO todos (id, title, note, status, source_type, source_ref, created_at) VALUES ('t1', '迁移测试', '', 'todo', 'manual', '', 1000)`); err != nil {
		t.Fatalf("insert todo: %v", err)
	}
	if _, err := legacyStore.ExecWrite(`INSERT INTO todo_attachments (id, todo_id, kind, label, target, managed, created_at) VALUES ('a1', 't1', 'image', 'shot_01.png', ?, 1, 1000)`, legacyShot); err != nil {
		t.Fatalf("insert managed attachment: %v", err)
	}
	legacyPluginPath := filepath.Join(legacyStore.PluginsDir(), "custom-plug")
	if err := os.MkdirAll(legacyPluginPath, 0o755); err != nil {
		t.Fatalf("mkdir legacy plugin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyPluginPath, "plugin.json"), []byte(`{"id":"custom-plug"}`), 0o644); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	if _, err := legacyStore.ExecWrite(`INSERT INTO plugins_state (plugin_id, enabled, install_path, is_builtin, installed_at) VALUES ('custom-plug', 1, ?, 0, 1000)`, legacyPluginPath); err != nil {
		t.Fatalf("insert plugin state: %v", err)
	}
	if err := legacyStore.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}

	if err := os.Rename(filepath.Join(legacyDir, store.DBFileName), filepath.Join(legacyDir, store.LegacyDBFileName)); err != nil {
		t.Fatalf("rename to legacy mybox.db: %v", err)
	}

	migrated, err := migrateLegacyDataDirIfNeeded(legacyDir, targetDir)
	if err != nil || !migrated {
		t.Fatalf("migrateLegacyDataDirIfNeeded: migrated=%v err=%v", migrated, err)
	}

	// Legacy directory must remain intact as a non-destructive backup.
	if _, err := os.Stat(filepath.Join(legacyDir, store.LegacyDBFileName)); err != nil {
		t.Fatalf("expected legacy mybox.db to remain intact: %v", err)
	}

	// Second migration call must be an idempotent no-op.
	migratedAgain, err := migrateLegacyDataDirIfNeeded(legacyDir, targetDir)
	if err != nil || migratedAgain {
		t.Fatalf("expected second migration to be no-op: migrated=%v err=%v", migratedAgain, err)
	}

	// Open migrated Latch store and rewrite internal managed paths.
	st, err := store.Open(targetDir)
	if err != nil {
		t.Fatalf("open migrated latch store: %v", err)
	}
	defer st.Close()
	if err := st.MigrateManagedPaths(legacyDir); err != nil {
		t.Fatalf("MigrateManagedPaths: %v", err)
	}

	theme, ok, err := st.GetSetting("theme")
	if err != nil || !ok || theme != "dark" {
		t.Fatalf("migrated setting theme = (%q, %v, %v), want ('dark', true, nil)", theme, ok, err)
	}

	var gotTarget string
	if err := st.QueryRow(`SELECT target FROM todo_attachments WHERE id = 'a1'`).Scan(&gotTarget); err != nil {
		t.Fatalf("query migrated attachment: %v", err)
	}
	wantTarget := filepath.Join(st.AttachmentsDir(), "shot_01.png")
	if gotTarget != wantTarget {
		t.Fatalf("migrated managed attachment target = %q, want %q", gotTarget, wantTarget)
	}
	if _, err := os.Stat(gotTarget); err != nil {
		t.Fatalf("expected migrated screenshot file at %q: %v", gotTarget, err)
	}

	var gotPluginPath string
	if err := st.QueryRow(`SELECT install_path FROM plugins_state WHERE plugin_id = 'custom-plug'`).Scan(&gotPluginPath); err != nil {
		t.Fatalf("query migrated plugin path: %v", err)
	}
	wantPluginPath := filepath.Join(st.PluginsDir(), "custom-plug")
	if gotPluginPath != wantPluginPath {
		t.Fatalf("migrated plugin install_path = %q, want %q", gotPluginPath, wantPluginPath)
	}
}
