package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/1518830942/mybox/internal/store"
)

func TestMainRunCheckInitWithPSNAndDeferFlush(t *testing.T) {
	tmpDir := t.TempDir()
	dataDir := filepath.Join(tmpDir, "mybox-data")
	sampleRoot := filepath.Join(tmpDir, "sample-docs")
	if err := os.MkdirAll(sampleRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll sampleRoot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sampleRoot, "readme.md"), []byte("# MyBox"), 0o644); err != nil {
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
		"mybox.db",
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
